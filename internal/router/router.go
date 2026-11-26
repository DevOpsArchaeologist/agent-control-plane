// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package router picks model backends. With affinity "run", every call in a
// run goes to the same backend (rendezvous hashing), so a self-hosted vLLM
// pod keeps the run's growing prompt prefix warm in its KV cache. Backends
// that fail are moved to the end of the candidate list for a cooldown.
package router

import (
	"context"
	"hash/fnv"
	"log/slog"
	"math/rand/v2"
	"net"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agentgw/internal/config"
)

// Cooldown is how long a failed backend is deprioritised.
const Cooldown = 30 * time.Second

type model struct {
	cfg      config.Model
	mu       sync.RWMutex
	backends []string
	down     map[string]time.Time
	rr       atomic.Uint64
}

// Router holds backend state for every configured chat model and service.
// The two live in separate namespaces, so a service can never be requested
// as a chat model or the reverse.
type Router struct {
	models   map[string]*model
	services map[string]*model
	routes   map[string][]config.Target
	now      func() time.Time
	lookup   func(ctx context.Context, host string) ([]string, error)
}

// New builds a router from config. Static backends are used until DNS
// discovery (if configured) returns results.
func New(cfg *config.Config) *Router {
	r := &Router{models: map[string]*model{}, services: map[string]*model{}, routes: map[string][]config.Target{},
		now: time.Now, lookup: net.DefaultResolver.LookupHost}
	for _, m := range cfg.Models {
		r.models[m.Name] = newEntry(m, m.Backends)
		if m.Routed() {
			r.routes[m.Name] = m.Targets
		}
	}
	for _, sv := range cfg.Services {
		r.services[sv.Name] = newEntry(config.Model{
			Name: sv.Name, Affinity: sv.Affinity, Discovery: sv.Discovery,
		}, sv.Backends)
	}
	return r
}

func newEntry(cfg config.Model, backends []string) *model {
	return &model{cfg: cfg, backends: trimAll(backends), down: map[string]time.Time{}}
}

func trimAll(in []string) []string {
	out := make([]string, len(in))
	for i, b := range in {
		out[i] = strings.TrimRight(b, "/")
	}
	return out
}

// Start runs DNS discovery loops until ctx is canceled.
func (r *Router) Start(ctx context.Context, log *slog.Logger) {
	all := make([]*model, 0, len(r.models)+len(r.services))
	for _, m := range r.models {
		all = append(all, m)
	}
	for _, m := range r.services {
		all = append(all, m)
	}
	for _, m := range all {
		if m.cfg.Discovery == nil {
			continue
		}
		go func(m *model) {
			t := time.NewTicker(m.cfg.Discovery.Refresh.Duration)
			defer t.Stop()
			for {
				if err := r.refresh(ctx, m); err != nil {
					log.Warn("backend discovery failed", "model", m.cfg.Name, "err", err)
				}
				select {
				case <-ctx.Done():
					return
				case <-t.C:
				}
			}
		}(m)
	}
}

func (r *Router) refresh(ctx context.Context, m *model) error {
	d := m.cfg.Discovery
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	ips, err := r.lookup(ctx, d.DNS)
	if err != nil {
		return err
	}
	if len(ips) == 0 {
		return nil // keep the last known set (fail static)
	}
	sort.Strings(ips)
	bs := make([]string, len(ips))
	for i, ip := range ips {
		bs[i] = d.Scheme + "://" + net.JoinHostPort(ip, strconv.Itoa(d.Port)) + strings.TrimRight(d.Path, "/")
	}
	m.mu.Lock()
	m.backends = bs
	m.mu.Unlock()
	return nil
}

// Model returns a model's config.
func (r *Router) Model(name string) (config.Model, bool) {
	m, ok := r.models[name]
	if !ok {
		return config.Model{}, false
	}
	return m.cfg, true
}

// Pick resolves a routed model to one of its targets. With affinity "run"
// (the default) a run always gets the same target, so a task never changes
// models halfway; with "none" each call is drawn afresh. Targets are chosen
// in proportion to their weights. For a model without targets, Pick returns
// the name unchanged and false.
func (r *Router) Pick(name, runID string) (string, bool) {
	targets, ok := r.routes[name]
	if !ok {
		return name, false
	}
	total := 0
	for _, t := range targets {
		total += t.Weight
	}
	var x uint64
	if r.models[name].cfg.Affinity == "none" {
		x = rand.Uint64() //nolint:gosec // G404: load spreading, not security
	} else {
		x = score(runID, name)
	}
	n := int(x % uint64(total)) //nolint:gosec // G115: total > 0 by validation
	for _, t := range targets {
		if n < t.Weight {
			return t.Model, true
		}
		n -= t.Weight
	}
	return targets[len(targets)-1].Model, true
}

// Candidates returns a chat model's backend base URLs, in the order to try
// them for a run.
func (r *Router) Candidates(name, runID string) []string {
	return r.candidates(r.models[name], runID)
}

// ServiceCandidates returns a service's backend base URLs, in the order to
// try them for a run.
func (r *Router) ServiceCandidates(name, runID string) []string {
	return r.candidates(r.services[name], runID)
}

func (r *Router) candidates(m *model, runID string) []string {
	if m == nil {
		return nil
	}
	m.mu.RLock()
	bs := append([]string(nil), m.backends...)
	down := make(map[string]bool, len(m.down))
	now := r.now()
	for b, until := range m.down {
		if now.Before(until) {
			down[b] = true
		}
	}
	m.mu.RUnlock()
	if len(bs) == 0 {
		return nil
	}
	if m.cfg.Affinity == "run" {
		sort.SliceStable(bs, func(i, j int) bool { return score(runID, bs[i]) > score(runID, bs[j]) })
	} else {
		off := int(m.rr.Add(1) % uint64(len(bs))) //nolint:gosec // G115: result < len(bs)
		bs = append(bs[off:], bs[:off]...)
	}
	sort.SliceStable(bs, func(i, j int) bool { return !down[bs[i]] && down[bs[j]] })
	return bs
}

// MarkDown deprioritises a chat model backend for Cooldown.
func (r *Router) MarkDown(name, backend string) { r.markDown(r.models[name], backend) }

// MarkServiceDown deprioritises a service backend for Cooldown.
func (r *Router) MarkServiceDown(name, backend string) { r.markDown(r.services[name], backend) }

func (r *Router) markDown(m *model, backend string) {
	if m == nil {
		return
	}
	m.mu.Lock()
	m.down[backend] = r.now().Add(Cooldown)
	m.mu.Unlock()
}

func score(key, backend string) uint64 {
	h := fnv.New64a()
	_, _ = h.Write([]byte(key))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(backend))
	return h.Sum64()
}
