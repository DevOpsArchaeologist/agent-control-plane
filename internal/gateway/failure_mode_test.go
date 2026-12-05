// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/router"
	"agentgw/internal/runctx"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

// newSharedStateHarness runs a gateway whose run state, quotas and rate
// limits all live in Redis, and returns the Redis server so a test can
// take it down.
func newSharedStateHarness(t *testing.T, yaml string) (*harness, *miniredis.Miniredis) {
	t.Helper()
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	return newSharedStateHarnessWithClient(t, yaml, client), server
}

func newSharedStateHarnessWithClient(t *testing.T, yaml string, client redis.UniversalClient) *harness {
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
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	h := &harness{gov: governor.NewRedis(cfg, client, log), led: ledger.New(nil)}
	h.srv, err = NewWithRedis(cfg, auth, h.gov, h.led, router.New(cfg), log, client)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.srv.Close)
	h.gw = httptest.NewServer(h.srv.Handler())
	t.Cleanup(h.gw.Close)
	return h
}

type failFirstWatchClient struct {
	redis.UniversalClient
	once sync.Once
}

func (c *failFirstWatchClient) Watch(ctx context.Context, fn func(*redis.Tx) error, keys ...string) error {
	failed := false
	c.once.Do(func() { failed = true })
	if failed {
		return errors.New("injected transient Redis outage")
	}
	return c.UniversalClient.Watch(ctx, fn, keys...)
}

func (h *harness) ready(t *testing.T) (int, string) {
	t.Helper()
	resp, err := http.Get(h.gw.URL + "/readyz")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

// Without any setting, a Redis outage refuses calls and readiness fails,
// exactly as before.
func TestStateDownFailsClosedByDefault(t *testing.T) {
	llm, mcp := newFakeLLM(t, 200), newFakeMCP(t)
	h, redisServer := newSharedStateHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL))
	if resp, b := h.post(t, "/v1/chat/completions", "key-a", "c1", chat("hi")); resp.StatusCode != http.StatusOK {
		t.Fatalf("with Redis up: %d %s", resp.StatusCode, b)
	}
	redisServer.Close()
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "c2", chat("hi"))
	if resp.StatusCode != http.StatusServiceUnavailable || errType(b) != "state_unavailable" {
		t.Fatalf("want 503 state_unavailable, got %d %s", resp.StatusCode, b)
	}
	if code, _ := h.ready(t); code != http.StatusServiceUnavailable {
		t.Fatalf("readiness must fail when nothing fails open, got %d", code)
	}
}

func TestStateDownFailsOpenEverywhere(t *testing.T) {
	llm, mcp := newFakeLLM(t, 200), newFakeMCP(t)
	h, redisServer := newSharedStateHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL)+`
state: {on_unavailable: open}
quotas:
  - {name: a-day, scope: agent, period: day, agents: ["a"], max_requests: 100}
rate_limits:
  - {name: a-rpm, scope: agent, agents: [a], requests_per_minute: 100}
`)
	redisServer.Close()
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "o1", chat("hi"))
	if resp.StatusCode != http.StatusOK || resp.Header.Get(HeaderDegraded) != "shared-state" {
		t.Fatalf("an open route goes ahead and says so: %d %q %s", resp.StatusCode, resp.Header.Get(HeaderDegraded), b)
	}
	if ev := h.events("o1", ledger.StateUnavailable); len(ev) != 1 || ev[0].Target != "main" {
		t.Fatalf("the unguarded call is recorded once: %+v", ev)
	}
	if ev := h.events("o1", ledger.LLMCall); len(ev) != 1 || ev[0].CostUSD <= 0 {
		t.Fatalf("the call and its cost are still in the ledger: %+v", ev)
	}
	if code, body := h.ready(t); code != http.StatusOK || !strings.Contains(body, "shared state unavailable") {
		t.Fatalf("readiness stays up when routes fail open: %d %q", code, body)
	}
}

// Routes choose: a chat model fails open while a tool server stays closed.
func TestStateDownPerRoute(t *testing.T) {
	llm, mcp := newFakeLLM(t, 200), newFakeMCP(t)
	yaml := strings.Replace(baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL),
		"    price_output_per_m: 2\n", "    price_output_per_m: 2\n    on_state_unavailable: open\n", 1)
	h, redisServer := newSharedStateHarness(t, yaml)
	redisServer.Close()
	if resp, b := h.post(t, "/v1/chat/completions", "key-a", "p1", chat("hi")); resp.StatusCode != http.StatusOK ||
		resp.Header.Get(HeaderDegraded) != "shared-state" {
		t.Fatalf("the open model goes ahead: %d %s", resp.StatusCode, b)
	}
	resp, b := h.post(t, "/mcp/crm", "key-a", "p2", toolCall(1, "get_issue", nil))
	if resp.StatusCode != http.StatusServiceUnavailable || errType(b) != "state_unavailable" {
		t.Fatalf("the closed tool server refuses: %d %s", resp.StatusCode, b)
	}
}

// Failing open never skips a human approval or the replay check that keeps
// a side-effecting tool from running twice: both need shared state.
func TestStateDownNeverSkipsApprovalOrReplay(t *testing.T) {
	llm, mcp := newFakeLLM(t, 200), newFakeMCP(t)
	h, redisServer := newSharedStateHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL)+`
state: {on_unavailable: open}
`)
	redisServer.Close()
	if resp, b := h.post(t, "/mcp/crm", "key-a", "s1", toolCall(1, "get_issue", nil)); resp.StatusCode != http.StatusOK ||
		resp.Header.Get(HeaderDegraded) != "shared-state" {
		t.Fatalf("a read-only tool goes ahead: %d %s", resp.StatusCode, b)
	}
	before := mcp.calls.Load()
	// Agent a needs approval for crm/send_*.
	if resp, b := h.post(t, "/mcp/crm", "key-a", "s2", toolCall(2, "send_email", nil)); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("an approval cannot be checked, so the call is refused: %d %s", resp.StatusCode, b)
	}
	// Agent b may call send_* without approval, but it has side effects.
	if resp, b := h.post(t, "/mcp/crm", "key-b", "s3", toolCall(3, "send_email", nil)); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("replay cannot be checked, so the side effect is refused: %d %s", resp.StatusCode, b)
	}
	if mcp.calls.Load() != before {
		t.Fatal("neither refused call may reach the tool server")
	}
}

func TestTransientEnterFailureFailsOpenWithoutCreatingRun(t *testing.T) {
	llm, mcp := newFakeLLM(t, 200), newFakeMCP(t)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	wrapped := &failFirstWatchClient{UniversalClient: client}
	yaml := baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL) + `
state: {on_unavailable: open}
quotas:
  - {name: a-day, scope: agent, period: day, agents: ["a"], max_requests: 100}
rate_limits:
  - {name: a-rpm, scope: agent, agents: [a], requests_per_minute: 100}
`
	h := newSharedStateHarnessWithClient(t, yaml, wrapped)

	resp, body := h.post(t, "/v1/chat/completions", "key-a", "transient", chat("hi"))
	if resp.StatusCode != http.StatusOK || resp.Header.Get(HeaderDegraded) != "shared-state" {
		t.Fatalf("transient state failure should fail open: %d %q %s", resp.StatusCode, resp.Header.Get(HeaderDegraded), body)
	}
	if snap, ok, err := h.gov.Snapshot("transient"); err != nil || ok {
		t.Fatalf("failed Enter must not be followed by a stateful Begin: snapshot=%+v ok=%t err=%v", snap, ok, err)
	}
	if events := h.events("transient", ledger.StateUnavailable); len(events) != 1 {
		t.Fatalf("record one state failure: %+v", events)
	}
}

func TestTransientEnterFailureNeverRunsSideEffect(t *testing.T) {
	llm, mcp := newFakeLLM(t, 200), newFakeMCP(t)
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	wrapped := &failFirstWatchClient{UniversalClient: client}
	h := newSharedStateHarnessWithClient(t, baseYAML(llm.srv.URL, llm.srv.URL, mcp.srv.URL)+`
state: {on_unavailable: open}
`, wrapped)

	resp, body := h.post(t, "/mcp/crm", "key-b", "transient-effect", toolCall(1, "send_email", nil))
	if resp.StatusCode != http.StatusServiceUnavailable || errType(body) != "state_unavailable" {
		t.Fatalf("side-effect tool must fail closed after state loss: %d %s", resp.StatusCode, body)
	}
	if got := mcp.calls.Load(); got != 0 {
		t.Fatalf("side-effect tool reached upstream after shared state loss: %d calls", got)
	}
}

func TestFailureModeConfig(t *testing.T) {
	cfg, err := config.Parse([]byte(`{auth: {mode: header}, state: {on_unavailable: closed},
models: [{name: a, backends: ["http://a"], on_state_unavailable: open}, {name: b, backends: ["http://b"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if !cfg.FailOpen("open") || cfg.FailOpen("closed") || cfg.FailOpen("") || !cfg.AnyFailOpen() {
		t.Fatalf("route settings override the default: %+v", cfg.State)
	}
	for want, y := range map[string]string{
		"state.on_unavailable must be open or closed":     `{auth: {mode: header}, state: {on_unavailable: maybe}, models: [{name: a, backends: ["http://a"]}]}`,
		`model "a": on_state_unavailable must be open or`: `{auth: {mode: header}, models: [{name: a, backends: ["http://a"], on_state_unavailable: yes}]}`,
	} {
		if _, err := config.Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}
