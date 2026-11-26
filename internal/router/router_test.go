// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package router

import (
	"context"
	"fmt"
	"testing"

	"pgregory.net/rapid"

	"agentgw/internal/config"
)

func newRouter(t *testing.T, y string) *Router {
	t.Helper()
	c, err := config.Parse([]byte(y))
	if err != nil {
		t.Fatal(err)
	}
	return New(c)
}

const cfg = `
auth: {mode: header}
models:
  - name: m
    backends: [http://a/v1, http://b/v1, http://c/v1]
`

func TestRunAffinityIsStable(t *testing.T) {
	r := newRouter(t, cfg)
	first := r.Candidates("m", "run_1")[0]
	for i := 0; i < 20; i++ {
		if got := r.Candidates("m", "run_1")[0]; got != first {
			t.Fatalf("affinity broke: %s vs %s", got, first)
		}
	}
	spread := map[string]bool{}
	for i := 0; i < 50; i++ {
		spread[r.Candidates("m", "run_"+string(rune('A'+i)))[0]] = true
	}
	if len(spread) < 2 {
		t.Fatal("runs should spread across backends")
	}
}

func TestMarkDownMovesBackendLast(t *testing.T) {
	r := newRouter(t, cfg)
	first := r.Candidates("m", "run_1")[0]
	r.MarkDown("m", first)
	c := r.Candidates("m", "run_1")
	if c[0] == first || c[len(c)-1] != first {
		t.Fatalf("down backend should be last: %v", c)
	}
}

func TestDiscovery(t *testing.T) {
	r := newRouter(t, `
auth: {mode: header}
models:
  - name: m
    discovery: {dns: vllm-headless, port: 8000, path: /v1}
`)
	r.lookup = func(context.Context, string) ([]string, error) { return []string{"10.0.0.2", "fd00::1"}, nil }
	if err := r.refresh(context.Background(), r.models["m"]); err != nil {
		t.Fatal(err)
	}
	got := r.Candidates("m", "x")
	want := map[string]bool{"http://10.0.0.2:8000/v1": true, "http://[fd00::1]:8000/v1": true}
	if len(got) != 2 || !want[got[0]] || !want[got[1]] {
		t.Fatalf("got %v", got)
	}
}

func TestServicesAreRoutedSeparatelyFromChatModels(t *testing.T) {
	r := newRouter(t, `
auth: {mode: header}
models: [{name: m, backends: ["http://a/v1"]}]
services:
  - {name: ocr, backends: ["http://ocr-1:8000/", "http://ocr-2:8000"], paths: [/v1/ocr]}
`)
	if _, ok := r.Model("ocr"); ok {
		t.Fatal("a service must not be usable as a chat model")
	}
	got := r.ServiceCandidates("ocr", "run-1")
	want := map[string]bool{"http://ocr-1:8000": true, "http://ocr-2:8000": true}
	if len(got) != 2 || !want[got[0]] || !want[got[1]] {
		t.Fatalf("service candidates: %v", got)
	}
	r.MarkServiceDown("ocr", got[0])
	if again := r.ServiceCandidates("ocr", "run-1"); again[len(again)-1] != got[0] {
		t.Fatalf("down service backend should be last: %v", again)
	}
	if len(r.ServiceCandidates("m", "run-1")) != 0 {
		t.Fatal("a chat model must not be usable as a service")
	}
}

const routedCfg = `
auth: {mode: header}
models:
  - {name: big, backends: [http://big/v1]}
  - {name: small, backends: [http://small/v1]}
  - {name: off, backends: [http://off/v1]}
  - name: planner
    targets: [{model: big, weight: %d}, {model: small, weight: %d}, {model: off, weight: 0}]
`

// A run always gets the same target, a target with weight 0 never gets a
// run, and each target's share of runs follows its weight.
func TestPickFollowsWeightsAndSticksToRun(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		wb := rapid.IntRange(0, 100).Draw(t, "big")
		ws := rapid.IntRange(0, 100).Draw(t, "small")
		if wb+ws == 0 {
			ws = 1
		}
		c, err := config.Parse([]byte(fmt.Sprintf(routedCfg, wb, ws)))
		if err != nil {
			t.Fatal(err)
		}
		r := New(c)
		const runs = 2000
		got := map[string]int{}
		for i := 0; i < runs; i++ {
			run := fmt.Sprintf("run_%d", i)
			m, ok := r.Pick("planner", run)
			if !ok {
				t.Fatal("planner is routed")
			}
			if again, _ := r.Pick("planner", run); again != m {
				t.Fatalf("run %s moved from %s to %s", run, m, again)
			}
			got[m]++
		}
		if got["off"] > 0 {
			t.Fatalf("weight-0 target got %d runs", got["off"])
		}
		share := float64(got["big"]) / runs
		want := float64(wb) / float64(wb+ws)
		if share < want-0.05 || share > want+0.05 {
			t.Fatalf("big got %.3f of runs, weight says %.3f", share, want)
		}
	})
}

func TestPickPassesThroughPlainModels(t *testing.T) {
	r := newRouter(t, fmt.Sprintf(routedCfg, 1, 1))
	if m, ok := r.Pick("big", "run_1"); ok || m != "big" {
		t.Fatalf("plain model: %s %v", m, ok)
	}
}
