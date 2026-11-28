// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package quota enforces usage limits per agent or per user over calendar
// windows (minute, hour, day, month in UTC): requests, tokens and dollars.
//
// Run budgets cap one task. Quotas cap everything an agent, or a person,
// does over time, the way LLM gateways meter keys and users. State is in
// memory by default or shared through Redis when configured.
package quota

import (
	"fmt"
	"sort"
	"sync"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/policy"

	"github.com/redis/go-redis/v9"
)

// Period is the length of a quota window.
type Period string

// Scope says whose usage a rule counts.
type Scope string

// Quota periods and scopes.
const (
	Minute Period = "minute"
	Hour   Period = "hour"
	Day    Period = "day"
	Month  Period = "month"

	// ScopeAgent counts usage per agent ID.
	ScopeAgent Scope = "agent"
	// ScopeUser counts usage per end user. Calls with no user share one
	// bucket with an empty key.
	ScopeUser Scope = "user"
)

// Rule is one quota. A zero limit is not enforced.
type Rule struct {
	Name        string
	Scope       Scope
	Period      Period
	Agents      []string // agent ID globs the rule applies to; empty means all
	MaxRequests int64
	MaxTokens   int64
	MaxCostUSD  float64
}

// Usage is what one key used in one window.
type Usage struct {
	Requests int64   `json:"requests"`
	Tokens   int64   `json:"tokens"`
	CostUSD  float64 `json:"cost_usd"`
}

// Exceeded is returned by Check when a quota is used up.
type Exceeded struct {
	Rule    string
	Scope   Scope
	Key     string
	Limit   string
	Period  Period
	ResetAt time.Time
}

func (e *Exceeded) Error() string {
	key := e.Key
	if key == "" {
		key = "(none)"
	}
	return fmt.Sprintf("quota %s exceeded for %s %s: %s per %s; resets at %s",
		e.Rule, e.Scope, key, e.Limit, e.Period, e.ResetAt.Format(time.RFC3339))
}

// Entry describes one key's usage in the current window.
type Entry struct {
	Rule    string    `json:"rule"`
	Scope   Scope     `json:"scope"`
	Key     string    `json:"key"`
	Used    Usage     `json:"used"`
	ResetAt time.Time `json:"reset_at"`
}

// Window returns the UTC calendar window of period p that contains t.
func Window(p Period, t time.Time) (start, end time.Time) {
	t = t.UTC()
	switch p {
	case Minute:
		start = t.Truncate(time.Minute)
		end = start.Add(time.Minute)
	case Hour:
		start = t.Truncate(time.Hour)
		end = start.Add(time.Hour)
	case Month:
		start = time.Date(t.Year(), t.Month(), 1, 0, 0, 0, 0, time.UTC)
		end = start.AddDate(0, 1, 0)
	default: // Day
		start = time.Date(t.Year(), t.Month(), t.Day(), 0, 0, 0, 0, time.UTC)
		end = start.AddDate(0, 0, 1)
	}
	return start, end
}

type bucketKey struct {
	rule  int
	key   string
	start time.Time
}

type bucket struct {
	used Usage
	end  time.Time
}

// Tracker counts usage against rules. It is safe for concurrent use.
type Tracker struct {
	rules  []Rule
	now    func() time.Time
	client redis.UniversalClient
	mu     sync.Mutex
	used   map[bucketKey]*bucket
}

// New builds a tracker. now is the clock; pass time.Now in production.
func New(rules []Rule, now func() time.Time) *Tracker {
	return &Tracker{rules: rules, now: now, used: map[bucketKey]*bucket{}}
}

func (t *Tracker) key(i int, agent, user string, at time.Time) (bucketKey, time.Time, bool) {
	r := t.rules[i]
	if len(r.Agents) > 0 && !policy.Match(r.Agents, agent) {
		return bucketKey{}, time.Time{}, false
	}
	k := agent
	if r.Scope == ScopeUser {
		k = user
	}
	start, end := Window(r.Period, at)
	return bucketKey{rule: i, key: k, start: start}, end, true
}

// Check returns *Exceeded if any rule that applies to this agent and user
// has used up a limit in the current window.
func (t *Tracker) Check(agent, user string) error {
	if t.client != nil {
		return t.checkRedis(agent, user)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	return t.checkLocked(agent, user, now)
}

func (t *Tracker) checkLocked(agent, user string, now time.Time) error {
	for i, r := range t.rules {
		k, end, ok := t.key(i, agent, user, now)
		if !ok {
			continue
		}
		b := t.used[k]
		if b == nil {
			continue
		}
		var limit string
		switch {
		case r.MaxRequests > 0 && b.used.Requests >= r.MaxRequests:
			limit = fmt.Sprintf("%d requests", r.MaxRequests)
		case r.MaxTokens > 0 && b.used.Tokens >= r.MaxTokens:
			limit = fmt.Sprintf("%d tokens", r.MaxTokens)
		case r.MaxCostUSD > 0 && b.used.CostUSD >= r.MaxCostUSD:
			limit = fmt.Sprintf("$%.2f", r.MaxCostUSD)
		default:
			continue
		}
		return &Exceeded{Rule: r.Name, Scope: r.Scope, Key: k.key, Limit: limit, Period: r.Period, ResetAt: end}
	}
	return nil
}

// Reserve atomically records one request against all matching quota rules.
// In audit-only mode it records requests even when a rule is already over
// limit and returns the exceeded rule for logging.
func (t *Tracker) Reserve(agent, user string, auditOnly bool) ([]Change, error) {
	if t.client != nil {
		return t.reserveRedis(agent, user, auditOnly)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.expireLocked(now)
	exceeded := t.checkLocked(agent, user, now)
	if exceeded != nil && !auditOnly {
		return nil, exceeded
	}
	changes := t.addRequestsLocked(agent, user, now)
	return changes, exceeded
}

func (t *Tracker) expireLocked(now time.Time) {
	for k, b := range t.used {
		if !now.Before(b.end) {
			delete(t.used, k)
		}
	}
}

func (t *Tracker) addRequestsLocked(agent, user string, now time.Time) []Change {
	var changes []Change
	for i := range t.rules {
		k, end, ok := t.key(i, agent, user, now)
		if !ok {
			continue
		}
		b := t.used[k]
		if b == nil {
			b = &bucket{end: end}
			t.used[k] = b
		}
		before := b.used
		b.used.Requests++
		changes = append(changes, Change{Rule: t.rules[i], Key: k.key, Before: before, After: b.used})
	}
	return changes
}

// AddUsage records token and cost usage after the request completes. Request
// counts are reserved before forwarding so replicas cannot admit in parallel.
func (t *Tracker) AddUsage(agent, user string, tokens int64, costUSD float64) ([]Change, error) {
	if t.client != nil {
		return t.addUsageRedis(agent, user, tokens, costUSD)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.expireLocked(now)
	var changes []Change
	for i := range t.rules {
		k, end, ok := t.key(i, agent, user, now)
		if !ok {
			continue
		}
		b := t.used[k]
		if b == nil {
			b = &bucket{end: end}
			t.used[k] = b
		}
		before := b.used
		b.used.Tokens += tokens
		b.used.CostUSD += costUSD
		changes = append(changes, Change{Rule: t.rules[i], Key: k.key, Before: before, After: b.used})
	}
	return changes, nil
}

// Change is one rule's usage before and after a request was added.
type Change struct {
	Rule          Rule
	Key           string
	Before, After Usage
}

// Add records one completed request and what it used, and returns how
// each matching rule's usage changed, for alerting.
func (t *Tracker) Add(agent, user string, tokens int64, costUSD float64) ([]Change, error) {
	if t.client != nil {
		return t.addRedis(agent, user, tokens, costUSD)
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	t.expireLocked(now)
	var changes []Change
	for i := range t.rules {
		k, end, ok := t.key(i, agent, user, now)
		if !ok {
			continue
		}
		b := t.used[k]
		if b == nil {
			b = &bucket{end: end}
			t.used[k] = b
		}
		before := b.used
		b.used.Requests++
		b.used.Tokens += tokens
		b.used.CostUSD += costUSD
		changes = append(changes, Change{Rule: t.rules[i], Key: k.key, Before: before, After: b.used})
	}
	return changes, nil
}

// Entries lists usage in the current windows, sorted by rule then key.
// Entries lists current quota usage and returns backend errors.
func (t *Tracker) Entries() ([]Entry, error) {
	if t.client != nil {
		return t.entriesRedis()
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	now := t.now()
	out := make([]Entry, 0, len(t.used))
	for k, b := range t.used {
		if !now.Before(b.end) {
			continue
		}
		r := t.rules[k.rule]
		out = append(out, Entry{Rule: r.Name, Scope: r.Scope, Key: k.key, Used: b.used, ResetAt: b.end})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Rule != out[j].Rule {
			return out[i].Rule < out[j].Rule
		}
		return out[i].Key < out[j].Key
	})
	return out, nil
}

// FromConfig builds a tracker from the configured quotas.
func FromConfig(qs []config.Quota, now func() time.Time) *Tracker {
	rules := make([]Rule, len(qs))
	for i, q := range qs {
		rules[i] = Rule{Name: q.Name, Scope: Scope(q.Scope), Period: Period(q.Period), Agents: q.Agents,
			MaxRequests: q.MaxRequests, MaxTokens: q.MaxTokens, MaxCostUSD: q.MaxCostUSD}
	}
	return New(rules, now)
}
