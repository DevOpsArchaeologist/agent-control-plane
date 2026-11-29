// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package ratelimit

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func newRedis(t *testing.T) (*miniredis.Miniredis, redis.UniversalClient) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return server, client
}

// Two replicas count against one limit.
func TestRedisReplicasShareRequestLimits(t *testing.T) {
	_, client := newRedis(t)
	c := newClock()
	rules := []Rule{{Name: "r", Scope: ScopeAgent, RequestsPerMinute: 2}}
	a, b := NewRedis(rules, c.now, client), NewRedis(rules, c.now, client)
	if a.Allow("agent", "") != nil || b.Allow("agent", "") != nil {
		t.Fatal("two calls fit the limit")
	}
	for _, l := range []*Limiter{a, b} {
		var lim *Limited
		if !errors.As(l.Allow("agent", ""), &lim) || lim.Rule != "r" || lim.Kind != "requests" || lim.Key != "agent" {
			t.Fatalf("third call on either replica must be refused, got %#v", lim)
		}
	}
	c.t = c.t.Add(30 * time.Second)
	if a.Allow("agent", "") != nil {
		t.Fatal("half a minute refills one request")
	}
	if b.Allow("agent", "") == nil {
		t.Fatal("the refilled request was used on the other replica")
	}
}

// Tokens charged on one replica hold back calls on another.
func TestRedisReplicasShareTokenLimits(t *testing.T) {
	_, client := newRedis(t)
	c := newClock()
	rules := []Rule{{Name: "t", Scope: ScopeUser, TokensPerMinute: 1000}}
	a, b := NewRedis(rules, c.now, client), NewRedis(rules, c.now, client)
	if a.Allow("agent", "alice") != nil {
		t.Fatal("first call allowed")
	}
	mustAdd(t, a, "agent", "alice", 1600)
	var lim *Limited
	if !errors.As(b.Allow("agent", "alice"), &lim) || lim.Kind != "tokens" {
		t.Fatalf("the other replica must see the overdrawn bucket, got %v", lim)
	}
	if lim.RetryAfter < 36*time.Second || lim.RetryAfter > 37*time.Second {
		t.Fatalf("600 tokens at 1000/min refill in 36s, got %v", lim.RetryAfter)
	}
	if b.Allow("agent", "bob") != nil {
		t.Fatal("bob has his own bucket")
	}
}

// Concurrent calls across replicas never admit more than the bucket holds.
func TestRedisConcurrentReplicasAdmitOnlyTheLimit(t *testing.T) {
	_, client := newRedis(t)
	c := newClock()
	rules := []Rule{{Name: "r", Scope: ScopeAgent, RequestsPerMinute: 5}}
	replicas := []*Limiter{NewRedis(rules, c.now, client), NewRedis(rules, c.now, client), NewRedis(rules, c.now, client)}
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted, refused := 0, 0
	for i := 0; i < 30; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			err := replicas[i%len(replicas)].Allow("agent", "")
			mu.Lock()
			defer mu.Unlock()
			var lim *Limited
			switch {
			case err == nil:
				admitted++
			case errors.As(err, &lim):
				refused++
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}(i)
	}
	wg.Wait()
	if admitted != 5 || refused != 25 {
		t.Fatalf("admitted %d and refused %d, want 5 and 25", admitted, refused)
	}
}

// When Redis is down the limiter says so instead of allowing or refusing,
// so the gateway can fail closed with state_unavailable.
func TestRedisUnavailableIsAnErrorNotADecision(t *testing.T) {
	server, client := newRedis(t)
	c := newClock()
	l := NewRedis([]Rule{{Name: "r", Scope: ScopeAgent, RequestsPerMinute: 5, TokensPerMinute: 100}}, c.now, client)
	server.Close()
	err := l.Allow("agent", "")
	var lim *Limited
	if err == nil || errors.As(err, &lim) {
		t.Fatalf("want a state error, got %v", err)
	}
	if err := l.Add("agent", "", 10); err == nil {
		t.Fatal("add must report the state error")
	}
}

// A bucket expires once it would have refilled, so idle users cost nothing.
func TestRedisBucketsExpireWhenFull(t *testing.T) {
	server, client := newRedis(t)
	c := newClock()
	l := NewRedis([]Rule{{Name: "r", Scope: ScopeUser, RequestsPerMinute: 60, TokensPerMinute: 1000}}, c.now, client)
	if l.Allow("agent", "alice") != nil {
		t.Fatal("first call allowed")
	}
	mustAdd(t, l, "agent", "alice", 3000) // two minutes overdrawn
	keys := server.Keys()
	if len(keys) != 2 {
		t.Fatalf("want a request and a token bucket, got %v", keys)
	}
	for _, k := range keys {
		ttl := server.TTL(k)
		if ttl <= 0 || ttl > 4*time.Minute {
			t.Fatalf("%s: ttl %v must cover the refill and nothing more", k, ttl)
		}
	}
	server.FastForward(4 * time.Minute)
	if got := server.Keys(); len(got) != 0 {
		t.Fatalf("refilled buckets must expire, still have %v", got)
	}
}

// A replica whose clock is behind does not refill a bucket backwards.
func TestRedisClockSkewDoesNotRefill(t *testing.T) {
	_, client := newRedis(t)
	ahead, behind := newClock(), newClock()
	behind.t = behind.t.Add(-10 * time.Second)
	rules := []Rule{{Name: "r", Scope: ScopeAgent, RequestsPerMinute: 1}}
	a, b := NewRedis(rules, ahead.now, client), NewRedis(rules, behind.now, client)
	if a.Allow("agent", "") != nil {
		t.Fatal("first call allowed")
	}
	if b.Allow("agent", "") == nil {
		t.Fatal("a replica with a slow clock must not get a fresh request")
	}
	ahead.t = ahead.t.Add(time.Minute)
	if a.Allow("agent", "") != nil {
		t.Fatal("a full minute later the request is back")
	}
}
