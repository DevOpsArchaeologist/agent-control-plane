// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package governor

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"testing"

	"agentgw/internal/runctx"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestRedisGovernorsShareAtomicRunState(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cfg := testCfg(t, base)
	cfg.Defaults.MaxSteps = 1
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	first := NewRedis(cfg, client, log)
	second := NewRedis(cfg, client, log)
	if _, err := first.Enter(runctx.Context{RunID: "shared", AgentID: "a"}); err != nil {
		t.Fatal(err)
	}

	if step, _, err := first.Begin("shared", LLM, "first"); err != nil || step != 1 {
		t.Fatalf("first begin: step=%d err=%v", step, err)
	}
	if _, _, err := second.Begin("shared", LLM, "second"); !isHalt(err) {
		t.Fatalf("second governor must observe the shared budget, got %v", err)
	}
	if snap, ok, err := second.Snapshot("shared"); err != nil || !ok || snap.Steps != 1 {
		t.Fatalf("shared snapshot: %+v, ok=%t, err=%v", snap, ok, err)
	}
}

func TestRedisApprovalAndDedupStateSurviveGovernorReplacement(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cfg := testCfg(t, base)
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	first := NewRedis(cfg, client, log)
	second := NewRedis(cfg, client, log)
	_, _ = first.Enter(rc("shared", "a"))

	id, approved, err := first.RequestApproval("shared", "mcp/tool", "0123456789abcdef0123")
	if err != nil {
		t.Fatal(err)
	}
	if approved {
		t.Fatal("new approval unexpectedly granted")
	}
	if err := second.Approve("shared", id); err != nil {
		t.Fatal(err)
	}
	if gotID, approved, err := first.RequestApproval("shared", "mcp/tool", "0123456789abcdef0123"); err != nil || gotID != id || !approved {
		t.Fatalf("approval grant was not shared and consumed: %q, %t err=%v", gotID, approved, err)
	}

	if err := first.Remember("shared", "dedup-key", []byte(`{"result":"saved"}`), "application/json"); err != nil {
		t.Fatal(err)
	}
	body, ctype, ok, err := second.Cached("shared", "dedup-key")
	if err != nil {
		t.Fatal(err)
	}
	if !ok || string(body) != `{"result":"saved"}` || ctype != "application/json" {
		t.Fatalf("dedup result was not shared: %q %q %t", body, ctype, ok)
	}
}

func TestRedisRunStepBudgetIsAtomicAcrossGovernors(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cfg := testCfg(t, base)
	cfg.Defaults.MaxSteps = 1
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	govs := []*Governor{NewRedis(cfg, client, log), NewRedis(cfg, client, log)}
	_, _ = govs[0].Enter(rc("shared", "a"))

	results := make(chan error, 2)
	for i := range govs {
		go func(g *Governor, fp string) {
			_, _, err := g.Begin("shared", LLM, fp)
			results <- err
		}(govs[i], string(rune('a'+i)))
	}

	var admitted, halted int
	for range govs {
		err := <-results
		switch {
		case err == nil:
			admitted++
		case isHalt(err):
			halted++
		default:
			t.Fatalf("unexpected Redis update error: %v", err)
		}
	}
	if admitted != 1 || halted != 1 {
		t.Fatalf("expected one admitted step and one halt; got admitted=%d halted=%d", admitted, halted)
	}
}

func TestRedisPreservesDelegationLineageAndVerifiedIdentity(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cfg := testCfg(t, base)
	first := NewRedis(cfg, client, slog.New(slog.NewTextHandler(io.Discard, nil)))
	second := NewRedis(cfg, client, slog.New(slog.NewTextHandler(io.Discard, nil)))
	root := runctx.Context{
		RunID: "lineage", AgentID: "a", TenantID: "tenant-a", ApplicationID: "app-a",
		UserID: "alice", UserIssuer: "https://idp.example", UserSubject: "sub-alice", UserVerified: true,
	}
	if _, err := first.Enter(root); err != nil {
		t.Fatal(err)
	}
	if err := first.Delegate("lineage", "a", "b", 1); err != nil {
		t.Fatal(err)
	}
	entry, err := second.Enter(runctx.Context{RunID: "lineage", AgentID: "b", TenantID: "tenant-a"})
	if err != nil {
		t.Fatal(err)
	}
	if !entry.LineageKnown || entry.ParentAgentID != "a" || entry.UserIssuer != "https://idp.example" ||
		entry.UserSubject != "sub-alice" || !entry.UserVerified || entry.RootApplicationID != "app-a" {
		t.Fatalf("Redis-restored entry: %+v", entry)
	}
}

func TestRedisStateFailuresFailClosed(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })

	cfg := testCfg(t, base)
	gov := NewRedis(cfg, client, slog.New(slog.NewTextHandler(io.Discard, nil)))
	server.Close()

	if err := gov.Ready(context.Background()); !errors.Is(err, ErrStateUnavailable) {
		t.Fatalf("readiness should fail when Redis is unavailable, got %v", err)
	}
	if _, err := gov.Enter(rc("shared", "a")); !errors.Is(err, ErrStateUnavailable) {
		t.Fatalf("run admission should fail closed when Redis is unavailable, got %v", err)
	}
}
