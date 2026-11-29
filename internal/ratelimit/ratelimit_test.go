// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package ratelimit

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
	"pgregory.net/rapid"
)

type clock struct{ t time.Time }

func (c *clock) now() time.Time { return c.t }

func newClock() *clock { return &clock{t: time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)} }

type builder func(rules []Rule, now func() time.Time) *Limiter

// eachBackend runs a test against in-memory buckets and against buckets
// shared through Redis, which must behave the same. Every build starts
// from an empty Redis.
func eachBackend(t *testing.T, test func(t *testing.T, build builder)) {
	t.Run("memory", func(t *testing.T) { test(t, New) })
	t.Run("redis", func(t *testing.T) {
		server := miniredis.RunT(t)
		client := redis.NewClient(&redis.Options{Addr: server.Addr()})
		t.Cleanup(func() { _ = client.Close() })
		test(t, func(rules []Rule, now func() time.Time) *Limiter {
			server.FlushAll()
			return NewRedis(rules, now, client)
		})
	})
}

type fataler interface{ Fatalf(string, ...any) }

func mustAdd(t fataler, l *Limiter, agent, user string, tokens int64) {
	if err := l.Add(agent, user, tokens); err != nil {
		t.Fatalf("add tokens: %v", err)
	}
}

// Over any stretch of time T, a request limit lets through at most a full
// bucket plus what refills in T.
func TestRequestsNeverExceedBucketPlusRefill(t *testing.T) {
	eachBackend(t, func(t *testing.T, build builder) {
		rapid.Check(t, func(t *rapid.T) {
			rpm := rapid.Int64Range(1, 120).Draw(t, "rpm")
			c := newClock()
			l := build([]Rule{{Name: "r", Scope: ScopeAgent, RequestsPerMinute: rpm}}, c.now)
			start := c.t
			allowed := int64(0)
			for i := rapid.IntRange(1, 300).Draw(t, "calls"); i > 0; i-- {
				c.t = c.t.Add(time.Duration(rapid.Int64Range(0, 3000).Draw(t, "gap_ms")) * time.Millisecond)
				if l.Allow("a", "") == nil {
					allowed++
				}
			}
			elapsed := c.t.Sub(start).Minutes()
			if limit := float64(rpm) + float64(rpm)*elapsed; float64(allowed) > limit+1e-9 {
				t.Fatalf("rpm %d over %.2f min: allowed %d, at most %.2f", rpm, elapsed, allowed, limit)
			}
		})
	})
}

// Calls spaced at the refill rate are never refused.
func TestSteadyTrafficIsNeverRefused(t *testing.T) {
	eachBackend(t, func(t *testing.T, build builder) {
		rapid.Check(t, func(t *rapid.T) {
			rpm := rapid.Int64Range(1, 600).Draw(t, "rpm")
			c := newClock()
			l := build([]Rule{{Name: "r", Scope: ScopeAgent, RequestsPerMinute: rpm}}, c.now)
			gap := time.Minute / time.Duration(rpm)
			for i := 0; i < 3*int(rpm); i++ {
				if err := l.Allow("a", ""); err != nil {
					t.Fatalf("call %d at the refill rate refused: %v", i, err)
				}
				c.t = c.t.Add(gap)
			}
		})
	})
}

// A refusal says when to come back, and coming back then works.
func TestRetryAfterIsAccurate(t *testing.T) {
	eachBackend(t, func(t *testing.T, build builder) {
		rapid.Check(t, func(t *rapid.T) {
			rpm := rapid.Int64Range(1, 60).Draw(t, "rpm")
			tpm := rapid.Int64Range(100, 10000).Draw(t, "tpm")
			c := newClock()
			l := build([]Rule{{Name: "r", Scope: ScopeUser, RequestsPerMinute: rpm, TokensPerMinute: tpm}}, c.now)
			for i := rapid.IntRange(1, 50).Draw(t, "calls"); i > 0; i-- {
				err := l.Allow("a", "alice")
				var lim *Limited
				if err == nil {
					mustAdd(t, l, "a", "alice", rapid.Int64Range(0, 2*tpm).Draw(t, "tokens"))
					continue
				}
				if !errors.As(err, &lim) || lim.RetryAfter <= 0 || lim.Rule != "r" {
					t.Fatalf("refusal must be *Limited with a wait: %#v", err)
				}
				c.t = c.t.Add(lim.RetryAfter)
				if err := l.Allow("a", "alice"); err != nil {
					t.Fatalf("still refused after waiting %v: %v", lim.RetryAfter, err)
				}
				mustAdd(t, l, "a", "alice", 0)
			}
		})
	})
}

// Token limits are charged after the call, when usage is known: a call that
// overdraws the bucket blocks the next one until it refills.
func TestTokensChargedAfterTheCall(t *testing.T) {
	eachBackend(t, func(t *testing.T, build builder) {
		c := newClock()
		l := build([]Rule{{Name: "t", Scope: ScopeAgent, TokensPerMinute: 1000}}, c.now)
		if l.Allow("a", "") != nil {
			t.Fatal("first call allowed")
		}
		mustAdd(t, l, "a", "", 1600) // 600 over
		var lim *Limited
		if !errors.As(l.Allow("a", ""), &lim) || lim.Kind != "tokens" {
			t.Fatal("overdrawn bucket must refuse")
		}
		if lim.RetryAfter < 36*time.Second || lim.RetryAfter > 37*time.Second {
			t.Fatalf("600 tokens at 1000/min refill in 36s, got %v", lim.RetryAfter)
		}
	})
}

// A refused call does not use up another rule's allowance.
func TestRefusalConsumesNothing(t *testing.T) {
	eachBackend(t, func(t *testing.T, build builder) {
		c := newClock()
		l := build([]Rule{
			{Name: "wide", Scope: ScopeAgent, RequestsPerMinute: 100},
			{Name: "narrow", Scope: ScopeUser, RequestsPerMinute: 1},
		}, c.now)
		_ = l.Allow("a", "alice")
		for i := 0; i < 50; i++ {
			_ = l.Allow("a", "alice") // refused by narrow
		}
		for i := 0; i < 99; i++ {
			if err := l.Allow("a", fmt.Sprintf("user-%d", i)); err != nil {
				t.Fatalf("call %d: alice's refusals must not drain the agent rule: %v", i, err)
			}
		}
	})
}

func TestScopesAndAgentsAreIsolated(t *testing.T) {
	eachBackend(t, func(t *testing.T, build builder) {
		c := newClock()
		l := build([]Rule{{Name: "u", Scope: ScopeUser, Agents: []string{"support-*"}, RequestsPerMinute: 1}}, c.now)
		if l.Allow("support-a", "alice") != nil || l.Allow("support-a", "alice") == nil {
			t.Fatal("alice gets one call")
		}
		if l.Allow("support-b", "bob") != nil {
			t.Fatal("bob has his own bucket")
		}
		for i := 0; i < 5; i++ {
			if l.Allow("billing", "alice") != nil {
				t.Fatal("rule does not cover billing")
			}
		}
	})
}
