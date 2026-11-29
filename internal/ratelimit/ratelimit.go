// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package ratelimit limits requests and tokens per minute, per agent or per
// end user, with token buckets. A bucket holds one minute's allowance and
// refills continuously, so short bursts are allowed and steady traffic at
// the limit is never refused.
//
// Quotas (package quota) cap usage per calendar period; rate limits smooth
// it out over seconds. Token counts are known only after a call, so a call
// is allowed while the token bucket is above zero and its tokens are
// charged afterwards; a call that overdraws the bucket delays the next one.
//
// Buckets live in memory, one set per replica, unless the limiter is built
// with NewRedis; then every replica shares them.
package ratelimit

import (
	"fmt"
	"math"
	"sync"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/policy"

	"github.com/redis/go-redis/v9"
)

// Scope says whose traffic a rule counts.
type Scope string

// Scopes.
const (
	ScopeAgent Scope = "agent"
	ScopeUser  Scope = "user"
)

// Rule is one rate limit. A zero limit is not enforced.
type Rule struct {
	Name              string
	Scope             Scope
	Agents            []string // agent ID globs; empty means all
	RequestsPerMinute int64
	TokensPerMinute   int64
}

// Limited is returned by Allow when a call must wait.
type Limited struct {
	Rule       string
	Scope      Scope
	Key        string
	Kind       string // requests or tokens
	Limit      int64
	RetryAfter time.Duration
}

func (e *Limited) Error() string {
	key := e.Key
	if key == "" {
		key = "(none)"
	}
	return fmt.Sprintf("rate limit %s reached for %s %s: %d %s per minute; retry in %s",
		e.Rule, e.Scope, key, e.Limit, e.Kind, e.RetryAfter.Round(time.Millisecond))
}

type bucket struct {
	level float64
	last  time.Time
}

// refill tops the bucket up for the time since it was last touched.
func (b *bucket) refill(perMinute int64, now time.Time) {
	capacity := float64(perMinute)
	b.level = math.Min(capacity, b.level+capacity*now.Sub(b.last).Minutes())
	b.last = now
}

// wait returns how long until the bucket holds at least need.
func wait(level, need float64, perMinute int64) time.Duration {
	ms := math.Ceil((need - level) / float64(perMinute) * 60000)
	return time.Duration(ms+1) * time.Millisecond
}

type key struct {
	rule int
	key  string
}

// Limiter is safe for concurrent use.
type Limiter struct {
	rules  []Rule
	now    func() time.Time
	mu     sync.Mutex
	reqs   map[key]*bucket
	tokens map[key]*bucket
	pruned time.Time
	client redis.UniversalClient // nil keeps buckets in memory
}

// New builds a limiter. now is the clock; pass time.Now in production.
func New(rules []Rule, now func() time.Time) *Limiter {
	return &Limiter{rules: rules, now: now, reqs: map[key]*bucket{}, tokens: map[key]*bucket{}, pruned: now()}
}

func (l *Limiter) keyFor(i int, agent, user string) (key, bool) {
	r := l.rules[i]
	if len(r.Agents) > 0 && !policy.Match(r.Agents, agent) {
		return key{}, false
	}
	if r.Scope == ScopeUser {
		return key{i, user}, true
	}
	return key{i, agent}, true
}

func (l *Limiter) get(m map[key]*bucket, k key, perMinute int64, now time.Time) *bucket {
	b := m[k]
	if b == nil {
		b = &bucket{level: float64(perMinute), last: now}
		m[k] = b
	}
	b.refill(perMinute, now)
	return b
}

// Allow reports whether a call by agent for user may start now. When any
// rule says to wait, it returns *Limited for the rule with the longest wait,
// so waiting RetryAfter is enough. A refused call uses up nothing. With
// shared state, any other error means Redis could not be reached.
func (l *Limiter) Allow(agent, user string) error {
	if l.client != nil {
		return l.allowRedis(agent, user)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	var take []*bucket
	var worst *Limited
	refuse := func(lim *Limited) {
		if worst == nil || lim.RetryAfter > worst.RetryAfter {
			worst = lim
		}
	}
	for i, r := range l.rules {
		k, ok := l.keyFor(i, agent, user)
		if !ok {
			continue
		}
		if r.RequestsPerMinute > 0 {
			b := l.get(l.reqs, k, r.RequestsPerMinute, now)
			if b.level < 1 {
				refuse(&Limited{Rule: r.Name, Scope: r.Scope, Key: k.key, Kind: "requests",
					Limit: r.RequestsPerMinute, RetryAfter: wait(b.level, 1, r.RequestsPerMinute)})
			}
			take = append(take, b)
		}
		if r.TokensPerMinute > 0 {
			if b := l.get(l.tokens, k, r.TokensPerMinute, now); b.level <= 0 {
				refuse(&Limited{Rule: r.Name, Scope: r.Scope, Key: k.key, Kind: "tokens",
					Limit: r.TokensPerMinute, RetryAfter: wait(b.level, 0, r.TokensPerMinute)})
			}
		}
	}
	if worst != nil {
		return worst
	}
	for _, b := range take {
		b.level--
	}
	return nil
}

// Add charges the tokens a finished call used. It fails only when shared
// state cannot be reached.
func (l *Limiter) Add(agent, user string, tokens int64) error {
	if l.client != nil {
		return l.addRedis(agent, user, tokens)
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	for i, r := range l.rules {
		if r.TokensPerMinute <= 0 {
			continue
		}
		if k, ok := l.keyFor(i, agent, user); ok {
			l.get(l.tokens, k, r.TokensPerMinute, now).level -= float64(tokens)
		}
	}
	l.prune(now)
	return nil
}

// prune drops buckets that have refilled completely, about once a minute,
// so the maps do not grow with every user ever seen.
func (l *Limiter) prune(now time.Time) {
	if now.Sub(l.pruned) < time.Minute {
		return
	}
	l.pruned = now
	full := func(m map[key]*bucket, limit func(Rule) int64) {
		for k, b := range m {
			idle := now.Sub(b.last)
			if n := limit(l.rules[k.rule]); idle >= time.Minute && b.level+float64(n)*idle.Minutes() >= float64(n) {
				delete(m, k)
			}
		}
	}
	full(l.reqs, func(r Rule) int64 { return r.RequestsPerMinute })
	full(l.tokens, func(r Rule) int64 { return r.TokensPerMinute })
}

// FromConfig builds a limiter from the configured rate limits.
func FromConfig(rs []config.RateLimit, now func() time.Time) *Limiter {
	rules := make([]Rule, len(rs))
	for i, r := range rs {
		rules[i] = Rule{Name: r.Name, Scope: Scope(r.Scope), Agents: r.Agents,
			RequestsPerMinute: r.RequestsPerMinute, TokensPerMinute: r.TokensPerMinute}
	}
	return New(rules, now)
}
