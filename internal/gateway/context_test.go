// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"net/http"
	"strings"
	"testing"

	"agentgw/internal/ledger"
)

// longChat builds a conversation of n turns, each about size bytes, that
// includes a tool call and its result in the oldest turn.
func longChat(model string, n, size int) map[string]any {
	pad := strings.Repeat("x", size)
	msgs := []any{
		map[string]any{"role": "system", "content": "You are a support agent."},
		map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{map[string]any{
			"id": "call_1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": "{}"},
		}}},
		map[string]any{"role": "tool", "tool_call_id": "call_1", "content": pad},
	}
	for i := 0; i < n; i++ {
		msgs = append(msgs,
			map[string]any{"role": "user", "content": fmt.Sprintf("question %d %s", i, pad)},
			map[string]any{"role": "assistant", "content": fmt.Sprintf("answer %d %s", i, pad)})
	}
	msgs = append(msgs, map[string]any{"role": "user", "content": "latest question"})
	return map[string]any{"model": model, "messages": msgs}
}

func contextYAML(primary, fallback string, extra string) string {
	return fmt.Sprintf(`
loop_detection: {max_consecutive_errors: 3}
agents: [{id: a, api_key_env: KEY_A}]
models:
  - name: small
    backends: [%s/v1]
    %s
  - name: big
    backends: [%s/v1]
`, primary, extra, fallback)
}

func TestContextOverflowFallsBackToLargerModel(t *testing.T) {
	small := newFakeLLM(t, http.StatusOK)
	small.maxContext = 500
	big := newFakeLLM(t, http.StatusOK)
	h := newHarness(t, contextYAML(small.srv.URL, big.srv.URL, "fallback: big"))

	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", longChat("small", 10, 400))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("want fallback success, got %d %s", resp.StatusCode, b)
	}
	ev := h.events("r1", ledger.LLMCall)
	if len(ev) != 1 || ev[0].Target != "big" || ev[0].Detail["fallback_from"] != "small" {
		t.Fatalf("ledger: %+v", ev)
	}
}

func TestContextOverflowReturnsStandardErrorAndKeepsRunAlive(t *testing.T) {
	small := newFakeLLM(t, http.StatusOK)
	small.maxContext = 500
	h := newHarness(t, contextYAML(small.srv.URL, "http://unused", ""))

	// More overflows than max_consecutive_errors: the run must stay usable.
	for i := 0; i < 5; i++ {
		resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", longChat("small", 10+i, 400))
		if resp.StatusCode != http.StatusBadRequest || !strings.Contains(string(b), `"context_length_exceeded"`) {
			t.Fatalf("call %d: want 400 context_length_exceeded, got %d %s", i, resp.StatusCode, b)
		}
	}
	if snap, ok, err := h.gov.Snapshot("r1"); err != nil || !ok || snap.Halted {
		t.Fatalf("context overflow must not halt the run: %s", snap.HaltReason)
	}
	// The agent compacts its history and carries on in the same run.
	compacted := chat("short summary")
	compacted["model"] = "small"
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", compacted)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("after compaction: %d %s", resp.StatusCode, b)
	}
	if n := len(h.events("r1", ledger.ContextOverflow)); n != 5 {
		t.Fatalf("want 5 overflow events, got %d", n)
	}
}

func TestTrimBeforeSendingWhenWindowKnown(t *testing.T) {
	small := newFakeLLM(t, http.StatusOK)
	h := newHarness(t, contextYAML(small.srv.URL, "http://unused",
		"context_window: 1000\n    context_overflow: trim"))

	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", longChat("small", 10, 400))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if resp.Header.Get(HeaderContextTrimmed) == "" {
		t.Fatal("missing trimmed header")
	}
	assertTrimmed(t, small.last()["messages"].([]any))
	if len(h.events("r1", ledger.ContextTrimmed)) != 1 {
		t.Fatal("missing trim event")
	}
}

func TestTrimUsesLimitReportedByBackend(t *testing.T) {
	small := newFakeLLM(t, http.StatusOK)
	small.maxContext = 1000
	h := newHarness(t, contextYAML(small.srv.URL, "http://unused", "context_overflow: trim"))

	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", longChat("small", 10, 400))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	assertTrimmed(t, small.last()["messages"].([]any))
}

func assertTrimmed(t *testing.T, msgs []any) {
	t.Helper()
	first := msgs[0].(map[string]any)
	note := msgs[1].(map[string]any)
	last := msgs[len(msgs)-1].(map[string]any)
	if first["content"] != "You are a support agent." {
		t.Fatalf("system prompt must stay first: %v", first)
	}
	if note["role"] != "system" || !strings.Contains(note["content"].(string), "removed") {
		t.Fatalf("missing trim note: %v", note)
	}
	if last["content"] != "latest question" {
		t.Fatalf("latest message must be kept: %v", last)
	}
	if role(msgs[2]) == "tool" {
		t.Fatal("tool result left without its tool call")
	}
}

func TestContextOverflowDetection(t *testing.T) {
	cases := []struct {
		status    int
		body      string
		want      bool
		wantLimit int
	}{
		{400, `{"message":"This model's maximum context length is 8192 tokens."}`, true, 8192},
		{400, `{"error":{"code":"context_length_exceeded"}}`, true, 0},
		{400, `{"error":{"message":"prompt is too long: 210000 tokens > 200000 maximum"}}`, true, 200000},
		{400, `{"error":{"message":"temperature must be <= 2"}}`, false, 0},
		{500, `{"message":"maximum context length is 10"}`, false, 0},
	}
	for _, c := range cases {
		got, limit := contextOverflow(c.status, []byte(c.body))
		if got != c.want || limit != c.wantLimit {
			t.Errorf("%d %s: got %v %d", c.status, c.body, got, limit)
		}
	}
}

func TestTrimToFitCannotDropLatestMessage(t *testing.T) {
	req := map[string]any{"messages": []any{
		map[string]any{"role": "user", "content": strings.Repeat("y", 9000)},
	}}
	if _, ok := trimToFit(req, 100); ok {
		t.Fatal("a single oversized message cannot be trimmed to fit")
	}
}
