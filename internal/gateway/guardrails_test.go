// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"net/http"
	"strings"
	"testing"

	"agentgw/internal/ledger"
)

const checksYAML = `
guardrails:
  checks:
    - {name: no-sql-drops, stages: [llm_input, tool_args], contains: ["drop table"]}
    - {name: watch-passwords, stages: [llm_input], contains: ["password"], action: log}
    - {name: no-secrets-out, stages: [llm_output, tool_result], regex: "(?i)secret"}
`

// withChecks replaces the base config's guardrails block.
func withChecks(base, checks string) string {
	return strings.Replace(base, "guardrails: {redact_pii: true}\n", "", 1) + checks
}

func TestPromptBlockedBeforeTheModel(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, withChecks(baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"), checksYAML))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "g1", chat("please DROP TABLE users"))
	if resp.StatusCode != http.StatusBadRequest || errType(b) != "guardrail_denied" || !strings.Contains(string(b), "no-sql-drops") {
		t.Fatalf("prompt must be blocked: %d %s", resp.StatusCode, b)
	}
	llm.mu.Lock()
	reached := len(llm.bodies)
	llm.mu.Unlock()
	if reached != 0 {
		t.Fatal("a blocked prompt must not reach the model")
	}
	ev := h.events("g1", ledger.GuardrailBlocked)
	if len(ev) != 1 || detail(ev[0], "check") != "no-sql-drops" || detail(ev[0], "stage") != "llm_input" {
		t.Fatalf("ledger: %+v", ev)
	}
	if strings.Contains(strings.ToLower(ev[0].Reason), "users") {
		t.Fatal("the ledger must not copy the checked text")
	}
}

func TestLogActionFlagsWithoutBlocking(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, withChecks(baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"), checksYAML))
	if resp, b := h.post(t, "/v1/chat/completions", "key-a", "g2", chat("reset my password")); resp.StatusCode != http.StatusOK {
		t.Fatalf("log action must not block: %d %s", resp.StatusCode, b)
	}
	if ev := h.events("g2", ledger.GuardrailFlagged); len(ev) != 1 || detail(ev[0], "check") != "watch-passwords" {
		t.Fatalf("flag must be recorded: %+v", ev)
	}
}

// A response that fails a check is withheld, but the call still cost
// money, so the cost is recorded.
func TestModelOutputBlocked(t *testing.T) {
	llm := newFakeLLM(t, 200)
	llm.reply = "the secret is 42"
	h := newHarness(t, withChecks(baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"), checksYAML))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "g3", chat("hi"))
	if resp.StatusCode != http.StatusBadRequest || errType(b) != "guardrail_denied" || strings.Contains(string(b), "42") {
		t.Fatalf("output must be withheld: %d %s", resp.StatusCode, b)
	}
	if snap, ok, err := h.gov.Snapshot("g3"); err != nil || !ok || snap.CostUSD == 0 {
		t.Fatal("the model call must still be charged")
	}
}

func TestToolArgumentsBlocked(t *testing.T) {
	mcp := newFakeMCP(t)
	h := newHarness(t, withChecks(baseYAML("http://unused", "http://unused", mcp.srv.URL), checksYAML))
	_, b := h.post(t, "/mcp/crm", "key-a", "g4", toolCall(1, "get_issue", map[string]any{"q": "1; DROP TABLE issues"}))
	if rpcErrCode(t, b) != rpcGuardrailDenied || mcp.calls.Load() != 0 {
		t.Fatalf("tool call must be blocked before the server: %s (calls %d)", b, mcp.calls.Load())
	}
}

func TestToolResultBlocked(t *testing.T) {
	mcp := newFakeMCP(t)
	h := newHarness(t, withChecks(baseYAML("http://unused", "http://unused", mcp.srv.URL), `
guardrails:
  checks:
    - {name: no-done, stages: [tool_result], contains: ["done"]}
`))
	_, b := h.post(t, "/mcp/crm", "key-a", "g5", toolCall(1, "get_issue", nil))
	if rpcErrCode(t, b) != rpcGuardrailDenied || strings.Contains(string(b), "done 1") || mcp.calls.Load() != 1 {
		t.Fatalf("tool result must be withheld: %s", b)
	}
	if ev := h.events("g5", ledger.GuardrailBlocked); len(ev) != 1 || detail(ev[0], "stage") != "tool_result" {
		t.Fatalf("ledger: %+v", ev)
	}
}
