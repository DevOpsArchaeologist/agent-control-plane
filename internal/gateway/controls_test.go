// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"agentgw/internal/ledger"
)

func TestRequestsPerMinute(t *testing.T) {
	llm := newFakeLLM(t, 200)
	mcp := newFakeMCP(t)
	h := newHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL)+`
rate_limits:
  - {name: a-rpm, scope: agent, agents: [a], requests_per_minute: 2}
`)
	for i := 0; i < 2; i++ {
		if resp, b := h.post(t, "/v1/chat/completions", "key-a", "rl1", chat("hi")); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d within limit: %d %s", i+1, resp.StatusCode, b)
		}
	}
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "rl1", chat("hi"))
	if resp.StatusCode != http.StatusTooManyRequests || errType(b) != "rate_limited" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("third call must be rate limited: %d %s", resp.StatusCode, b)
	}
	if ev := h.events("rl1", ledger.RateLimited); len(ev) != 1 || detail(ev[0], "rate_limit") != "a-rpm" {
		t.Fatalf("ledger: %+v", ev)
	}
	if _, b := h.post(t, "/mcp/crm", "key-a", "rl2", toolCall(1, "get_issue", nil)); rpcErrCode(t, b) != rpcRateLimited {
		t.Fatalf("tool calls share the limit: %s", b)
	}
	if resp, _ := h.post(t, "/v1/chat/completions", "key-b", "rl3", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatal("agent b is not covered")
	}
}

// Tokens are charged when the call finishes; the fake model uses 1500.
func TestTokensPerMinute(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, "http://unused")+`
rate_limits:
  - {name: tpm, scope: user, tokens_per_minute: 1000}
`)
	if resp, _ := h.postAs(t, "/v1/chat/completions", "key-a", "t1", "alice", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatal("first call allowed")
	}
	if resp, b := h.postAs(t, "/v1/chat/completions", "key-a", "t2", "alice", chat("hi")); resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), "tokens per minute") {
		t.Fatalf("alice overdrew her tokens: %d %s", resp.StatusCode, b)
	}
	if resp, _ := h.postAs(t, "/v1/chat/completions", "key-a", "t3", "bob", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatal("bob has his own bucket")
	}
}

// In audit-only mode nothing is refused, and every refusal that would have
// happened is recorded and reported in a header.
func TestAuditOnlyRecordsInsteadOfDenying(t *testing.T) {
	llm := newFakeLLM(t, 200)
	mcp := newFakeMCP(t)
	h := newHarness(t, withChecks(baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL), checksYAML)+`
enforcement: {audit_only: [all]}
rate_limits:
  - {name: tight, scope: agent, requests_per_minute: 1}
`)
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "au1", chat("please DROP TABLE users"))
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get(HeaderWouldDeny), "guardrails") {
		t.Fatalf("guardrail must only record: %d %q %s", resp.StatusCode, resp.Header.Get(HeaderWouldDeny), b)
	}
	resp, _ = h.post(t, "/v1/chat/completions", "key-a", "au1", chat("hello"))
	if resp.StatusCode != http.StatusOK || !strings.Contains(resp.Header.Get(HeaderWouldDeny), "rate_limits") {
		t.Fatalf("rate limit must only record: %d %q", resp.StatusCode, resp.Header.Get(HeaderWouldDeny))
	}
	_, b = h.post(t, "/mcp/crm", "key-a", "au2", toolCall(1, "drop_db", nil))
	if strings.Contains(string(b), `"error"`) || mcp.calls.Load() != 1 {
		t.Fatalf("denied tool must go through in audit mode: %s", b)
	}
	deny := h.events("au2", ledger.PolicyDeny)
	if len(deny) != 1 || detail(deny[0], "audit_only") != "true" {
		t.Fatalf("would-be denial must be recorded as audit_only: %+v", deny)
	}
	_, b = h.post(t, "/mcp/crm", "key-a", "au3", map[string]any{"jsonrpc": "2.0", "id": 2, "method": "tools/list"})
	if !strings.Contains(string(b), "drop_db") {
		t.Fatalf("audit mode must not hide tools: %s", b)
	}
}

// Only the named areas are audit-only; the rest still enforce.
func TestAuditOnlyIsPerArea(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, withChecks(baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"), checksYAML)+`
enforcement: {audit_only: [policy]}
`)
	if resp, b := h.post(t, "/v1/chat/completions", "key-a", "ap1", chat("DROP TABLE x")); resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("guardrails still enforce: %d %s", resp.StatusCode, b)
	}
}

type alertSink struct {
	srv *httptest.Server
	mu  sync.Mutex
	got []map[string]any
}

func newAlertSink(t *testing.T) *alertSink {
	a := &alertSink{}
	a.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		a.mu.Lock()
		a.got = append(a.got, m)
		a.mu.Unlock()
	}))
	t.Cleanup(a.srv.Close)
	return a
}

// Each call costs $0.002 against a $0.005 run budget: the second call
// crosses 50%, the third crosses 100%.
func TestBudgetAlerts(t *testing.T) {
	llm := newFakeLLM(t, 200)
	sink := newAlertSink(t)
	y := strings.Replace(baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"), "max_cost_usd: 100", "max_cost_usd: 0.005", 1) + `
alerts:
  thresholds: [0.5, 1]
  webhook: {url: "` + sink.srv.URL + `"}
quotas:
  - {name: daily-requests, scope: agent, period: day, max_requests: 10}
`
	h := newHarness(t, y)
	for i := 0; i < 3; i++ {
		h.post(t, "/v1/chat/completions", "key-a", "b1", chat("step "+string(rune('a'+i))))
	}
	ev := h.events("b1", ledger.BudgetAlert)
	var run []string
	for _, e := range ev {
		if detail(e, "kind") == "run_budget" {
			run = append(run, detail(e, "threshold"))
		}
	}
	if strings.Join(run, ",") != "0.5,1" {
		t.Fatalf("run budget alerts: %v (all: %+v)", run, ev)
	}
	for i := 0; i < 3; i++ {
		h.post(t, "/v1/chat/completions", "key-a", "b2", chat("more "+string(rune('a'+i))))
	}
	var quotaAlerts []ledger.Event
	for _, e := range h.events("b2", ledger.BudgetAlert) {
		if detail(e, "kind") == "quota" {
			quotaAlerts = append(quotaAlerts, e)
		}
	}
	if len(quotaAlerts) != 1 || detail(quotaAlerts[0], "name") != "daily-requests" || detail(quotaAlerts[0], "threshold") != "0.5" {
		t.Fatalf("quota alert at 5 of 10 requests: %+v", quotaAlerts)
	}
	h.close()
	sink.mu.Lock()
	defer sink.mu.Unlock()
	if len(sink.got) != 5 { // 2 per run budget, 1 quota
		t.Fatalf("webhook got %d alerts, want 5: %+v", len(sink.got), sink.got)
	}
}
