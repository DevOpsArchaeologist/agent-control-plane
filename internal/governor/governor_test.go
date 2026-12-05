// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package governor

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/runctx"
)

func testCfg(t *testing.T, y string) *config.Config {
	t.Helper()
	c, err := config.Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	return c
}

const base = `
auth: {mode: header}
run_idle_ttl: 1m
defaults: {max_steps: 5, max_cost_usd: 1.0, max_delegation_depth: 1}
loop_detection: {window: 8, repeat_threshold: 3, cycle_repeats: 3, max_consecutive_errors: 3}
agents: [{id: a}, {id: b}, {id: c}]
`

func rc(run, agent string) runctx.Context { return runctx.Context{RunID: run, AgentID: agent} }

func isHalt(err error) bool {
	var h *HaltError
	return errors.As(err, &h)
}

func TestMaxStepsHalts(t *testing.T) {
	g := New(testCfg(t, base))
	if _, err := g.Enter(rc("r1", "a")); err != nil {
		t.Fatal(err)
	}
	for i := 1; i <= 5; i++ {
		step, _, err := g.Begin("r1", LLM, string(rune('a'+i)))
		if err != nil || step != i {
			t.Fatalf("step %d: got %d %v", i, step, err)
		}
	}
	if _, _, err := g.Begin("r1", LLM, "z"); !isHalt(err) {
		t.Fatalf("want halt, got %v", err)
	}
}

func TestCostBudgetHaltsNextCall(t *testing.T) {
	g := New(testCfg(t, base))
	_, _ = g.Enter(rc("r1", "a"))
	_, _, _ = g.Begin("r1", LLM, "x")
	if reason, err := g.Complete("r1", Usage{CostUSD: 1.5}, false); err != nil || reason != "max_cost_usd exceeded" {
		t.Fatalf("reason = %q, err=%v", reason, err)
	}
	if _, _, err := g.Begin("r1", LLM, "y"); !isHalt(err) {
		t.Fatalf("want halt, got %v", err)
	}
}

func TestRepeatLoopHalts(t *testing.T) {
	g := New(testCfg(t, base))
	_, _ = g.Enter(rc("r1", "a"))
	for i := 0; i < 2; i++ {
		if _, _, err := g.Begin("r1", Tool, "same"); err != nil {
			t.Fatal(err)
		}
	}
	_, _, err := g.Begin("r1", Tool, "same")
	if !isHalt(err) {
		t.Fatalf("third identical call should halt, got %v", err)
	}
	s, ok, err := g.Snapshot("r1")
	if err != nil || !ok {
		t.Fatalf("snapshot: ok=%t err=%v", ok, err)
	}
	if s.Steps != 2 || s.ToolCalls != 2 {
		t.Fatalf("looping call must not be counted: %+v", s)
	}
}

func TestCycleLoopHalts(t *testing.T) {
	cfg := testCfg(t, base+"\n")
	cfg.Loop.RepeatThreshold = 10 // isolate the cycle detector
	cfg.Defaults.MaxSteps = 0
	g := New(cfg)
	_, _ = g.Enter(rc("r1", "a"))
	seq := []string{"A", "B", "A", "B", "A"}
	for _, f := range seq {
		if _, _, err := g.Begin("r1", Tool, f); err != nil {
			t.Fatalf("%s: %v", f, err)
		}
	}
	if _, _, err := g.Begin("r1", Tool, "B"); !isHalt(err) {
		t.Fatalf("A,B x3 should halt, got %v", err)
	}
}

func TestLLMAndToolHistoriesAreSeparate(t *testing.T) {
	g := New(testCfg(t, base))
	_, _ = g.Enter(rc("r1", "a"))
	// tool, llm, tool, llm: two identical tool calls, no loop yet
	for _, k := range []Kind{Tool, LLM, Tool, LLM} {
		fp := "t"
		if k == LLM {
			fp = "l" + time.Now().String()
		}
		if _, _, err := g.Begin("r1", k, fp); err != nil {
			t.Fatal(err)
		}
	}
}

func TestWarnMode(t *testing.T) {
	cfg := testCfg(t, base)
	cfg.Loop.Action = "warn"
	g := New(cfg)
	_, _ = g.Enter(rc("r1", "a"))
	_, _, _ = g.Begin("r1", Tool, "x")
	_, _, _ = g.Begin("r1", Tool, "x")
	_, warn, err := g.Begin("r1", Tool, "x")
	if err != nil || warn == "" {
		t.Fatalf("want warning without halt, got %q %v", warn, err)
	}
}

func TestLoopDetectionCanBeDisabled(t *testing.T) {
	cfg := testCfg(t, base)
	off := false
	cfg.Loop.Enabled = &off
	g := New(cfg)
	_, _ = g.Enter(rc("r1", "a"))
	for i := 0; i < 4; i++ {
		if _, _, err := g.Begin("r1", Tool, "x"); err != nil {
			t.Fatal(err)
		}
	}
}

func TestConsecutiveErrorsHalt(t *testing.T) {
	g := New(testCfg(t, base))
	_, _ = g.Enter(rc("r1", "a"))
	for i := 0; i < 2; i++ {
		if r, err := g.Complete("r1", Usage{}, true); err != nil || r != "" {
			t.Fatalf("early halt %q err=%v", r, err)
		}
	}
	if r, err := g.Complete("r1", Usage{}, true); err != nil || r == "" {
		t.Fatalf("want halt after 3 consecutive errors, got %q err=%v", r, err)
	}
}

func TestMembershipAndDelegation(t *testing.T) {
	g := New(testCfg(t, base))
	_, _ = g.Enter(rc("r1", "a"))
	if _, err := g.Enter(rc("r1", "b")); !errors.Is(err, ErrNotMember) {
		t.Fatalf("undelegated agent must be rejected, got %v", err)
	}
	if err := g.Delegate("r1", "a", "b", 1); err != nil {
		t.Fatal(err)
	}
	e, err := g.Enter(rc("r1", "b"))
	if err != nil || e.Depth != 1 {
		t.Fatalf("delegated agent: depth %d err %v", e.Depth, err)
	}
	if err := g.Delegate("r1", "b", "c", 2); err != nil {
		t.Fatal(err)
	}
	if _, err := g.Enter(rc("r1", "c")); !errors.Is(err, ErrDepth) {
		t.Fatalf("depth 2 > max 1 must be rejected, got %v", err)
	}
}

func TestApprovalIsSingleUse(t *testing.T) {
	g := New(testCfg(t, base))
	_, _ = g.Enter(rc("r1", "a"))
	fp := Fingerprint("tool", "x/y", nil)
	id, ok, err := g.RequestApproval("r1", "x/y", fp)
	if err != nil {
		t.Fatal(err)
	}
	if ok || id == "" {
		t.Fatal("first request must be pending")
	}
	if err := g.Approve("r1", id); err != nil {
		t.Fatal(err)
	}
	if _, ok, err := g.RequestApproval("r1", "x/y", fp); err != nil || !ok {
		t.Fatal("approved call must pass")
	}
	if _, ok, err := g.RequestApproval("r1", "x/y", fp); err != nil || ok {
		t.Fatal("approval must be consumed")
	}
}

func TestSweep(t *testing.T) {
	g := New(testCfg(t, base))
	now := time.Now()
	g.now = func() time.Time { return now }
	_, _ = g.Enter(rc("r1", "a"))
	g.now = func() time.Time { return now.Add(2 * time.Minute) }
	if gone, err := g.Sweep(); err != nil || len(gone) != 1 || gone[0] != "r1" {
		t.Fatalf("gone = %v err=%v", gone, err)
	}
}

func TestFingerprintCanonical(t *testing.T) {
	a := Fingerprint("t", json.RawMessage(`{"b":1,"a":[1,2]}`))
	b := Fingerprint("t", json.RawMessage(`{ "a":[1,2], "b":1 }`))
	if a != b {
		t.Fatal("key order and whitespace must not change the fingerprint")
	}
}
