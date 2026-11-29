// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"agentgw/internal/config"
	"agentgw/internal/ledger"
	"agentgw/internal/runctx"
)

// fakeProvider stands in for a hosted model API. It answers only requests
// on path that pass check, and keeps the headers of the last request.
type fakeProvider struct {
	srv  *httptest.Server
	mu   sync.Mutex
	last http.Header
}

func newFakeProvider(t *testing.T, path string, check func(http.Header) string) *fakeProvider {
	t.Helper()
	f := &fakeProvider{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		f.mu.Lock()
		f.last = r.Header.Clone()
		f.mu.Unlock()
		if r.URL.Path != path {
			http.Error(w, "wrong path "+r.URL.Path, http.StatusNotFound)
			return
		}
		if msg := check(r.Header); msg != "" {
			http.Error(w, msg, http.StatusUnauthorized)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"x","object":"chat.completion","choices":[{"index":0,"finish_reason":"stop","message":{"role":"assistant","content":"hi"}}],"usage":{"prompt_tokens":1000,"completion_tokens":500,"total_tokens":1500}}`)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeProvider) header(k string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.last.Get(k)
}

const providerAgents = `
agents:
  - {id: a, api_key_env: KEY_A}
`

// Azure OpenAI takes API keys in an api-key header, not as a bearer token.
func TestAzureStyleAPIKeyHeader(t *testing.T) {
	t.Setenv("AZURE_KEY", "az-secret")
	az := newFakeProvider(t, "/openai/v1/chat/completions", func(h http.Header) string {
		if h.Get("api-key") != "az-secret" {
			return "missing api-key"
		}
		if h.Get("Authorization") != "" {
			return "unexpected Authorization"
		}
		return ""
	})
	h := newHarness(t, providerAgents+fmt.Sprintf(`
models:
  - name: main
    upstream_model: gpt-5-mini
    backends: ["%s/openai/v1/"]
    api_key_env: AZURE_KEY
    api_key_header: api-key
    external: true
    price_input_per_m: 1
    price_output_per_m: 2
`, az.srv.URL))
	if resp, b := h.post(t, "/v1/chat/completions", "key-a", "az1", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if ev := h.events("az1", ledger.LLMCall); len(ev) != 1 || ev[0].CostUSD <= 0 {
		t.Fatalf("the call must be recorded with its cost: %+v", ev)
	}
}

// Anthropic's OpenAI-compatible endpoint takes a bearer key, and some keys
// also need anthropic-workspace-id. Its base URL ends in a slash.
func TestAnthropicStyleExtraHeaderAndTrailingSlash(t *testing.T) {
	t.Setenv("ANTHROPIC_KEY", "sk-ant-secret")
	an := newFakeProvider(t, "/v1/chat/completions", func(h http.Header) string {
		if h.Get("Authorization") != "Bearer sk-ant-secret" {
			return "missing bearer key"
		}
		if h.Get("anthropic-workspace-id") != "wrkspc_01" {
			return "missing workspace"
		}
		return ""
	})
	h := newHarness(t, providerAgents+fmt.Sprintf(`
models:
  - name: claude
    upstream_model: claude-opus-5-5
    backends: ["%s/v1/"]
    api_key_env: ANTHROPIC_KEY
    headers: {anthropic-workspace-id: wrkspc_01}
    external: true
`, an.srv.URL))
	if resp, b := h.post(t, "/v1/chat/completions", "key-a", "an1", map[string]any{
		"model": "claude", "messages": []any{map[string]any{"role": "user", "content": "hi"}}}); resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
}

// Run, agent and user IDs go to models inside the trust boundary only.
func TestRunHeadersStayInside(t *testing.T) {
	inside := newFakeProvider(t, "/v1/chat/completions", func(http.Header) string { return "" })
	outside := newFakeProvider(t, "/v1/chat/completions", func(http.Header) string { return "" })
	h := newHarness(t, providerAgents+fmt.Sprintf(`
models:
  - {name: inside, backends: ["%s/v1"]}
  - {name: outside, backends: ["%s/v1"], external: true}
`, inside.srv.URL, outside.srv.URL))
	for _, model := range []string{"inside", "outside"} {
		if resp, b := h.post(t, "/v1/chat/completions", "key-a", "rh-"+model, map[string]any{
			"model": model, "messages": []any{map[string]any{"role": "user", "content": "hi"}}}); resp.StatusCode != http.StatusOK {
			t.Fatalf("%s: status %d: %s", model, resp.StatusCode, b)
		}
	}
	if inside.header(runctx.HeaderRunID) != "rh-inside" || inside.header(runctx.HeaderAgentID) != "a" {
		t.Fatalf("an internal model gets the run headers: run %q agent %q",
			inside.header(runctx.HeaderRunID), inside.header(runctx.HeaderAgentID))
	}
	for _, k := range []string{runctx.HeaderRunID, runctx.HeaderAgentID, runctx.HeaderUserID} {
		if v := outside.header(k); v != "" {
			t.Fatalf("an external model must not get %s, got %q", k, v)
		}
	}
	if outside.header(runctx.HeaderTraceParent) == "" {
		t.Fatal("an external model still gets the trace context")
	}
}

func TestSetModelHeaders(t *testing.T) {
	t.Setenv("K", "secret")
	rc := runctx.Context{RunID: "r1", AgentID: "a", UserID: "alice@example.com", TraceParent: "00-0af7651916cd43dd8448eb211c80319c-b7ad6b7169203331-01"}
	cases := []struct {
		name  string
		model config.Model
		want  map[string]string
	}{
		{"bearer by default", config.Model{APIKeyEnv: "K"},
			map[string]string{"Authorization": "Bearer secret", runctx.HeaderUserID: "alice@example.com"}},
		{"Authorization named explicitly", config.Model{APIKeyEnv: "K", APIKeyHeader: "authorization"},
			map[string]string{"Authorization": "Bearer secret"}},
		{"custom key header", config.Model{APIKeyEnv: "K", APIKeyHeader: "api-key"},
			map[string]string{"Api-Key": "secret", "Authorization": ""}},
		{"no key configured", config.Model{},
			map[string]string{"Authorization": ""}},
		{"external drops run headers", config.Model{APIKeyEnv: "K", External: true, Headers: map[string]string{"anthropic-workspace-id": "w"}},
			map[string]string{"Authorization": "Bearer secret", "Anthropic-Workspace-Id": "w",
				runctx.HeaderUserID: "", runctx.HeaderRunID: "", runctx.HeaderAgentID: "", runctx.HeaderTraceParent: rc.TraceParent}},
	}
	for _, c := range cases {
		h := http.Header{}
		setModelHeaders(h, c.model, rc)
		for k, v := range c.want {
			if got := h.Get(k); got != v {
				t.Errorf("%s: %s = %q, want %q", c.name, k, got, v)
			}
		}
	}
}

func TestModelURL(t *testing.T) {
	for in, want := range map[string]string{
		"http://m/v1":                           "http://m/v1/chat/completions",
		"https://api.anthropic.com/v1/":         "https://api.anthropic.com/v1/chat/completions",
		"https://r.openai.azure.com/openai/v1/": "https://r.openai.azure.com/openai/v1/chat/completions",
	} {
		if got := modelURL(config.Model{}, in, false); got != want || strings.Contains(got[strings.Index(got, "://")+3:], "//") {
			t.Errorf("modelURL(%q) = %q, want %q", in, got, want)
		}
	}
	if got := modelURL(config.Model{API: "anthropic"}, "https://api.anthropic.com/v1/", false); got != "https://api.anthropic.com/v1/messages" {
		t.Errorf("anthropic models use the Messages endpoint, got %q", got)
	}
}
