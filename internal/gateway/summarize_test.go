// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"pgregory.net/rapid"

	"agentgw/internal/ledger"
)

// Property: for any conversation and budget, trimming keeps the leading
// system messages and the latest message, never leaves a tool result
// without its call, leaves the request untouched when it cannot fit, and
// fits the budget when it succeeds.
func TestPropertyTrimInvariants(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var msgs []any
		nSys := rapid.IntRange(0, 2).Draw(t, "systemMessages")
		for i := 0; i < nSys; i++ {
			msgs = append(msgs, map[string]any{"role": "system", "content": fmt.Sprintf("rules %d", i)})
		}
		for i, n := 0, rapid.IntRange(1, 20).Draw(t, "turns"); i < n; i++ {
			size := rapid.IntRange(1, 600).Draw(t, "size")
			switch rapid.SampledFrom([]string{"user", "assistant", "tool-call"}).Draw(t, "kind") {
			case "tool-call":
				id := fmt.Sprintf("call_%d", i)
				msgs = append(msgs,
					map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{"id": id, "type": "function"}}},
					map[string]any{"role": "tool", "tool_call_id": id, "content": strings.Repeat("r", size)})
			case "user":
				msgs = append(msgs, map[string]any{"role": "user", "content": strings.Repeat("u", size)})
			default:
				msgs = append(msgs, map[string]any{"role": "assistant", "content": strings.Repeat("a", size)})
			}
		}
		original := append([]any(nil), msgs...)
		req := map[string]any{"messages": msgs}
		budget := rapid.IntRange(40, 3000).Draw(t, "budget")

		removed, ok := trimToFit(req, budget)
		out := req["messages"].([]any)
		if !ok {
			if !reflect.DeepEqual(out, original) {
				t.Fatal("a failed trim must leave the request unchanged")
			}
			return
		}
		if got := estimateTokens(req); got > budget {
			t.Fatalf("trimmed request is %d tokens, budget %d", got, budget)
		}
		if !reflect.DeepEqual(out[:nSys], original[:nSys]) || !reflect.DeepEqual(out[len(out)-1], original[len(original)-1]) {
			t.Fatal("system messages and the latest message must be kept")
		}
		if removed > 0 {
			if role(out[nSys]) != "system" || !strings.Contains(out[nSys].(map[string]any)["content"].(string), "removed") {
				t.Fatalf("missing trim note at %d: %v", nSys, out[nSys])
			}
			if first := nSys + 1; first < len(out)-1 && role(out[first]) == "tool" {
				t.Fatal("kept history starts with an orphaned tool result")
			}
		}
	})
}

func summarizeYAML(main, summarizer string) string {
	return fmt.Sprintf(`
agents: [{id: a, api_key_env: KEY_A}]
models:
  - name: small
    backends: ["%s/v1"]
    context_window: 1000
    context_overflow: summarize
    summarizer: lightning
    price_input_per_m: 1
  - name: lightning
    backends: ["%s/v1"]
    price_input_per_m: 1
    price_output_per_m: 2
`, main, summarizer)
}

func TestSummarizeReplacesOldTurnsWithASummary(t *testing.T) {
	main := newFakeLLM(t, http.StatusOK)
	sum := newFakeLLM(t, http.StatusOK)
	sum.reply = "The user asked about invoice 4471; the lookup tool said it was paid."
	h := newHarness(t, summarizeYAML(main.srv.URL, sum.srv.URL))

	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", longChat("small", 10, 400))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	msgs := main.last()["messages"].([]any)
	if msgs[0].(map[string]any)["content"] != "You are a support agent." {
		t.Fatalf("system prompt must stay first: %v", msgs[0])
	}
	note, _ := msgs[1].(map[string]any)["content"].(string)
	if role(msgs[1]) != "system" || !strings.Contains(note, "invoice 4471") {
		t.Fatalf("summary note missing: %v", msgs[1])
	}
	if msgs[len(msgs)-1].(map[string]any)["content"] != "latest question" || role(msgs[2]) == "tool" {
		t.Fatalf("bad kept history: first kept %v", msgs[2])
	}
	sreq := sum.last()["messages"].([]any)
	transcript, _ := sreq[len(sreq)-1].(map[string]any)["content"].(string)
	if !strings.Contains(transcript, "question 0") || strings.Contains(transcript, "latest question") {
		t.Fatalf("summarizer should see only the removed turns: %.200s", transcript)
	}
	ev := h.events("r1", ledger.ContextSummary)
	if len(ev) != 1 || ev[0].CostUSD <= 0 || ev[0].Target != "lightning" {
		t.Fatalf("summary ledger event: %+v", ev)
	}
	if snap, ok, err := h.gov.Snapshot("r1"); err != nil || !ok || snap.CostUSD <= ev[0].CostUSD {
		t.Fatalf("run cost %v must include the summary and the call", snap.CostUSD)
	}
}

func TestSummarizeFallsBackToTrimming(t *testing.T) {
	main := newFakeLLM(t, http.StatusOK)
	sum := newFakeLLM(t, http.StatusServiceUnavailable)
	h := newHarness(t, summarizeYAML(main.srv.URL, sum.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", longChat("small", 10, 400))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	assertTrimmed(t, main.last()["messages"].([]any))
}
