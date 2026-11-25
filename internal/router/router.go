// Package router picks model backends. With affinity "run", every call in a
// run goes to the same backend (rendezvous hashing), so a self-hosted vLLM
// pod keeps the run's growing prompt prefix warm in its KV cache. Backends
// that fail are moved to the end of the candidate list for a cooldown.
package router

import (
	"context"
	"hash/fnv"
	"log/slog"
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

// Router holds backend state for every configured model.
type Router struct {
	models map[string]*model
	now    func() time.Time
	lookup func(ctx context.Context, host string) ([]string, error)
}

// New builds a router from config. Static backends are used until DNS
// discovery (if configured) returns results.
func New(cfg *config.Config) *Router {
	r := &Router{models: map[string]*model{}, now: time.Now, lookup: net.DefaultResolver.LookupHost}
	for _, m := range cfg.Models {
		r.models[m.Name] = &model{
			cfg:      m,
			backends: trimAll(m.Backends),
			down:     map[string]time.Time{},
		}
	}
	return r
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
	for _, m := range r.models {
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

// Candidates returns backend base URLs to try in order for a run.
func (r *Router) Candidates(name, runID string) []string {
	m, ok := r.models[name]
	if !ok {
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

// MarkDown deprioritises a backend for Cooldown.
func (r *Router) MarkDown(name, backend string) {
	m, ok := r.models[name]
	if !ok {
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
