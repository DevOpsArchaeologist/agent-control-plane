// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRedisQuotaReservationsAreSharedAndAtomic(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	rules := []Rule{{Name: "agent-day", Scope: ScopeAgent, Period: Day, MaxRequests: 1}}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	first := NewRedis(rules, func() time.Time { return now }, client)
	second := NewRedis(rules, func() time.Time { return now }, client)
	changes, err := first.Reserve("agent-a", "user-a", false)
	if err != nil || len(changes) != 1 || changes[0].After.Requests != 1 {
		t.Fatalf("first reservation: changes=%+v err=%v", changes, err)
	}
	if _, err := second.Reserve("agent-a", "user-a", false); err == nil {
		t.Fatal("second tracker must see the shared request limit")
	} else {
		var exceeded *Exceeded
		if !errors.As(err, &exceeded) {
			t.Fatalf("want quota exceeded, got %T: %v", err, err)
		}
	}

	if _, err := first.AddUsage("agent-a", "user-a", 120, 0.125); err != nil {
		t.Fatal(err)
	}
	entries, err := second.Entries()
	if err != nil || len(entries) != 1 {
		t.Fatalf("shared entries: %+v err=%v", entries, err)
	}
	if got := entries[0].Used; got.Requests != 1 || got.Tokens != 120 || got.CostUSD != 0.125 {
		t.Fatalf("shared usage: %+v", got)
	}
}

func TestRedisQuotaConcurrentReservationsAdmitOnlyWithinLimit(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	rules := []Rule{{Name: "agent-minute", Scope: ScopeAgent, Period: Minute, MaxRequests: 3}}
	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	trackers := []*Tracker{
		NewRedis(rules, func() time.Time { return now }, client),
		NewRedis(rules, func() time.Time { return now }, client),
	}
	var wg sync.WaitGroup
	var mu sync.Mutex
	admitted, rejected := 0, 0
	for i := 0; i < 12; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			_, err := trackers[i%len(trackers)].Reserve("agent-a", "", false)
			mu.Lock()
			defer mu.Unlock()
			if err == nil {
				admitted++
				return
			}
			var exceeded *Exceeded
			if errors.As(err, &exceeded) {
				rejected++
				return
			}
			t.Errorf("unexpected reservation error: %v", err)
		}(i)
	}
	wg.Wait()
	if admitted != 3 || rejected != 9 {
		t.Fatalf("admitted=%d rejected=%d, want 3 and 9", admitted, rejected)
	}
}

func TestRedisQuotaAuditReservationRecordsExceededRequests(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	tracker := NewRedis([]Rule{{Name: "r", Scope: ScopeUser, Period: Day, MaxRequests: 1}}, time.Now, client)
	if _, err := tracker.Reserve("agent-a", "user-a", true); err != nil {
		t.Fatalf("first audit reservation: %v", err)
	}

	changes, err := tracker.Reserve("agent-a", "user-a", true)
	var exceeded *Exceeded
	if !errors.As(err, &exceeded) || len(changes) != 1 || changes[0].After.Requests != 2 {
		t.Fatalf("audit reservation did not record and report over-limit usage: %+v %v", changes, err)
	}
}

func TestRedisQuotaFailuresAreReturned(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	tracker := NewRedis([]Rule{{Name: "r", Scope: ScopeAgent, Period: Minute, MaxRequests: 1}}, time.Now, client)
	server.Close()

	if _, err := tracker.Reserve("agent-a", "user-a", false); err == nil {
		t.Fatal("quota reservation should fail when Redis is unavailable")
	}
	if _, err := tracker.Entries(); err == nil {
		t.Fatal("quota listing should fail when Redis is unavailable")
	}
}

func TestRedisQuotaStateSurvivesRuleReordering(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	now := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	agentRule := Rule{Name: "agent-quota", Scope: ScopeAgent, Period: Day, MaxRequests: 2}
	userRule := Rule{Name: "user-quota", Scope: ScopeUser, Period: Day, MaxRequests: 2}
	first := NewRedis([]Rule{agentRule, userRule}, func() time.Time { return now }, client)
	second := NewRedis([]Rule{userRule, agentRule}, func() time.Time { return now }, client)

	if _, err := first.Reserve("agent-a", "user-a", false); err != nil {
		t.Fatal(err)
	}
	entries, err := second.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].Rule != "agent-quota" || entries[0].Scope != ScopeAgent ||
		entries[0].Key != "agent-a" || entries[1].Rule != "user-quota" ||
		entries[1].Scope != ScopeUser || entries[1].Key != "user-a" {
		t.Fatalf("reordered rules changed shared quota identity: %+v", entries)
	}
}
