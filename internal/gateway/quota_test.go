// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"

	"agentgw/internal/quota"
	"agentgw/internal/runctx"
)

func (h *harness) postAs(t *testing.T, path, key, run, user string, body any) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.gw.URL+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set(runctx.HeaderRunID, run)
	req.Header.Set(runctx.HeaderUserID, user)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func errType(b []byte) string {
	var m struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &m)
	return m.Error.Type
}

// An agent quota counts requests across runs; once used up, model and tool
// calls are refused with a reset time, and the refusal is recorded.
func TestAgentQuotaSpansRuns(t *testing.T) {
	llm := newFakeLLM(t, 200)
	mcp := newFakeMCP(t)
	y := baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL) + `
quotas:
  - {name: a-per-minute, scope: agent, period: minute, agents: ["a"], max_requests: 2}
`
	h := newHarness(t, y)
	for i, run := range []string{"q1", "q2"} {
		if resp, b := h.post(t, "/v1/chat/completions", "key-a", run, chat("hi")); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d within quota: %d %s", i+1, resp.StatusCode, b)
		}
	}
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "q3", chat("hi"))
	if resp.StatusCode != http.StatusTooManyRequests || errType(b) != "quota_exceeded" || resp.Header.Get("Retry-After") == "" {
		t.Fatalf("third call must hit the quota: %d %s retry-after=%q", resp.StatusCode, b, resp.Header.Get("Retry-After"))
	}
	if !strings.Contains(string(b), "a-per-minute") {
		t.Fatalf("message must name the quota: %s", b)
	}
	if ev := h.events("q3", "quota.exceeded"); len(ev) != 1 {
		t.Fatalf("want one quota.exceeded event, got %+v", ev)
	}
	_, b = h.post(t, "/mcp/crm", "key-a", "q4", toolCall(1, "get_issue", nil))
	if rpcErrCode(t, b) != rpcQuotaExceeded {
		t.Fatalf("tool calls must also be refused: %s", b)
	}
	if resp, b := h.post(t, "/v1/chat/completions", "key-b", "q5", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("agent b is not covered by the quota: %d %s", resp.StatusCode, b)
	}
}

// A user quota counts tokens per person, whichever agent spends them.
func TestUserQuotaIsPerPerson(t *testing.T) {
	llm := newFakeLLM(t, 200)
	y := baseYAML(llm.srv.URL, llm.srv.URL, "http://unused") + `
quotas:
  - {name: tokens-per-user, scope: user, period: day, max_tokens: 2000}
`
	h := newHarness(t, y)
	h.postAs(t, "/v1/chat/completions", "key-a", "u1", "alice", chat("hi")) // 1500 tokens
	h.postAs(t, "/v1/chat/completions", "key-b", "u2", "alice", chat("hi")) // 3000 tokens
	resp, b := h.postAs(t, "/v1/chat/completions", "key-a", "u3", "alice", chat("hi"))
	if resp.StatusCode != http.StatusTooManyRequests || errType(b) != "quota_exceeded" {
		t.Fatalf("alice is over her token quota: %d %s", resp.StatusCode, b)
	}
	if resp, b := h.postAs(t, "/v1/chat/completions", "key-a", "u4", "bob", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("bob has his own quota: %d %s", resp.StatusCode, b)
	}

	r, err := http.Get(h.adm.URL + "/quotas")
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(r.Body)
	_ = r.Body.Close()
	var entries []quota.Entry
	if err := json.Unmarshal(body, &entries); err != nil {
		t.Fatalf("admin /quotas: %s", body)
	}
	var alice *quota.Entry
	for i := range entries {
		if entries[i].Key == "alice" {
			alice = &entries[i]
		}
	}
	if alice == nil || alice.Used.Tokens != 3000 || alice.Used.Requests != 2 {
		t.Fatalf("admin must report alice's usage: %s", body)
	}
}
