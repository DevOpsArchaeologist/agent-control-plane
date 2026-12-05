// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/router"
	"agentgw/internal/runctx"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newReplica starts one gateway replica whose rate limits and quotas are
// shared through client.
func newReplica(t *testing.T, yaml string, client redis.UniversalClient) *harness {
	t.Helper()
	t.Setenv("KEY_A", "key-a")
	t.Setenv("KEY_B", "key-b")
	t.Setenv("MCP_AUTH", "Bearer upstream-secret")
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		t.Fatal(err)
	}
	auth, err := runctx.NewAuthenticator(cfg)
	if err != nil {
		t.Fatal(err)
	}
	h := &harness{gov: governor.New(cfg), led: ledger.New(nil)}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h.srv, err = NewWithRedis(cfg, auth, h.gov, h.led, router.New(cfg), log, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.srv.Close)
	h.gw = httptest.NewServer(h.srv.Handler())
	t.Cleanup(h.gw.Close)
	return h
}

func TestRateLimitsAreSharedAcrossReplicas(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	llm := newFakeLLM(t, 200)
	mcp := newFakeMCP(t)
	yaml := baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL) + `
rate_limits:
  - {name: a-rpm, scope: agent, agents: [a], requests_per_minute: 2}
`
	one, two := newReplica(t, yaml, client), newReplica(t, yaml, client)

	if resp, b := one.post(t, "/v1/chat/completions", "key-a", "r1", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("first call: %d %s", resp.StatusCode, b)
	}
	if resp, b := two.post(t, "/v1/chat/completions", "key-a", "r2", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("second call, other replica: %d %s", resp.StatusCode, b)
	}
	for name, h := range map[string]*harness{"one": one, "two": two} {
		resp, b := h.post(t, "/v1/chat/completions", "key-a", "r3-"+name, chat("hi"))
		if resp.StatusCode != http.StatusTooManyRequests || errType(b) != "rate_limited" || resp.Header.Get("Retry-After") == "" {
			t.Fatalf("replica %s: third call must be rate limited: %d %s", name, resp.StatusCode, b)
		}
	}
	if ev := two.events("r3-two", ledger.RateLimited); len(ev) != 1 || detail(ev[0], "rate_limit") != "a-rpm" {
		t.Fatalf("ledger: %+v", ev)
	}
}

// Without shared state the gateway cannot know the limit, so it refuses
// with 503 state_unavailable instead of letting traffic through.
func TestRateLimitStateUnavailableFailsClosed(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	llm := newFakeLLM(t, 200)
	mcp := newFakeMCP(t)
	h := newReplica(t, baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL)+`
rate_limits:
  - {name: a-rpm, scope: agent, agents: [a], requests_per_minute: 100}
`, client)
	server.Close()
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "down", chat("hi"))
	if resp.StatusCode != http.StatusServiceUnavailable || errType(b) != "state_unavailable" ||
		!strings.Contains(string(b), "rate limit state cannot be accessed") {
		t.Fatalf("want 503 state_unavailable, got %d %s", resp.StatusCode, b)
	}
}
