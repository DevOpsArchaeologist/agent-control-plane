// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"agentgw/internal/authn/authntest"
	"agentgw/internal/ledger"
	"agentgw/internal/runctx"
)

// identityEnv is a gateway where agents sign in with Kubernetes
// service-account tokens and forward their users' tokens.
type identityEnv struct {
	*harness
	idp  *authntest.IDP
	key  authntest.Key
	llm  *fakeLLM
	peer *recordingPeer
}

type recordingPeer struct {
	srv     *httptest.Server
	mu      sync.Mutex
	headers http.Header
}

func newRecordingPeer(t *testing.T) *recordingPeer {
	p := &recordingPeer{}
	p.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		p.headers = r.Header.Clone()
		p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"kind":"task","id":"t1"}}`)
	}))
	t.Cleanup(p.srv.Close)
	return p
}

func newIdentityEnv(t *testing.T) *identityEnv {
	key := authntest.NewRSAKey(t, "cluster-key")
	idp := authntest.NewIDP(t, key)
	llm := newFakeLLM(t, http.StatusOK)
	peer := newRecordingPeer(t)
	h := newHarness(t, fmt.Sprintf(`
auth:
  mode: jwt
  jwt:
    issuers: [{issuer: %[1]s, audiences: [agentgw]}]
user_auth:
  required: true
  claim: email
  issuers: [{issuer: %[1]s, audiences: ["api://agents"]}]
agents:
  - id: support
    jwt_subject: system:serviceaccount:agents:support
    a2a_peers: [billing]
  - id: billing
    jwt_subject: system:serviceaccount:agents:billing
models:
  - {name: main, backends: ["%[2]s/v1"]}
a2a_peers:
  - {name: billing, url: "%[3]s"}
`, idp.Issuer, llm.srv.URL, peer.srv.URL))
	return &identityEnv{harness: h, idp: idp, key: key, llm: llm, peer: peer}
}

func (e *identityEnv) serviceAccount(name string) string {
	now := time.Now()
	return authntest.Sign(e.key, nil, map[string]any{
		"iss": e.idp.Issuer, "sub": "system:serviceaccount:agents:" + name, "aud": []string{"agentgw"},
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
}

func (e *identityEnv) user(email string) string {
	now := time.Now()
	return authntest.Sign(e.key, nil, map[string]any{
		"iss": e.idp.Issuer, "sub": "user-" + email, "email": email, "aud": "api://agents",
		"iat": now.Unix(), "exp": now.Add(time.Hour).Unix(),
	})
}

func TestModelActivityMetricsTrackVerifiedUsersInFlight(t *testing.T) {
	e := newIdentityEnv(t)
	e.llm.entered = make(chan struct{}, 1)
	e.llm.release = make(chan struct{})
	var releaseOnce sync.Once
	releaseBackend := func() { releaseOnce.Do(func() { close(e.llm.release) }) }
	defer releaseBackend()

	type callResult struct {
		status int
		err    error
	}
	result := make(chan callResult, 1)
	go func() {
		body, _ := json.Marshal(chat("hi"))
		req, _ := http.NewRequest(http.MethodPost, e.gw.URL+"/v1/chat/completions", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+e.serviceAccount("support"))
		req.Header.Set("X-Agent-User-Token", e.user("alice@example.com"))
		req.Header.Set("Content-Type", "application/json")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			result <- callResult{err: err}
			return
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		result <- callResult{status: resp.StatusCode}
	}()

	select {
	case <-e.llm.entered:
	case <-time.After(5 * time.Second):
		t.Fatal("model backend was not called")
	}

	resp, err := http.Get(e.adm.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	backend := strings.TrimPrefix(e.llm.srv.URL, "http://")
	for _, want := range []string{
		`agentgw_model_requests_in_flight{model="main"} 1`,
		`agentgw_model_users_in_flight{model="main"} 1`,
		`agentgw_model_backend_requests_in_flight{model="main",backend="` + backend + `"} 1`,
		`agentgw_model_backend_users_in_flight{model="main",backend="` + backend + `"} 1`,
	} {
		if !strings.Contains(string(body), want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(string(body), "alice@example.com") {
		t.Fatal("metrics must not expose user identifiers")
	}

	releaseBackend()
	select {
	case got := <-result:
		if got.err != nil {
			t.Fatal(got.err)
		}
		if got.status != http.StatusOK {
			t.Fatalf("chat status: %d", got.status)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("model call did not complete after backend release")
	}

	metricsResp, err := http.Get(e.adm.URL + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	after, err := io.ReadAll(metricsResp.Body)
	_ = metricsResp.Body.Close()
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(after), `agentgw_model_requests_in_flight{model="main"}`) {
		t.Fatalf("completed request remains in metrics:\n%s", after)
	}
}

func (h *harness) do(t *testing.T, method, path string, hdr map[string]string, body any) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req, _ := http.NewRequest(method, h.gw.URL+path, rd)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func errorCode(b []byte) string {
	var e struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	return e.Error.Code
}

func TestServiceAccountTokenIdentifiesAgent(t *testing.T) {
	e := newIdentityEnv(t)
	userHdr := map[string]string{"X-Agent-User-Token": e.user("alice@example.com")}
	with := func(bearer string) map[string]string {
		h := map[string]string{"Authorization": "Bearer " + bearer}
		for k, v := range userHdr {
			h[k] = v
		}
		return h
	}
	if resp, b := e.do(t, http.MethodGet, "/v1/models", with(e.serviceAccount("support")), nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("service-account token: %d %s", resp.StatusCode, b)
	}
	if resp, b := e.do(t, http.MethodGet, "/v1/models", with(e.serviceAccount("rogue")), nil); resp.StatusCode != http.StatusForbidden || errorCode(b) != "unknown_agent" {
		t.Fatalf("unknown service account: %d %s", resp.StatusCode, b)
	}
	if resp, _ := e.do(t, http.MethodGet, "/v1/models", with("not-a-token"), nil); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("garbage token: %d", resp.StatusCode)
	}
}

func TestUserTokenRules(t *testing.T) {
	e := newIdentityEnv(t)
	agent := "Bearer " + e.serviceAccount("support")

	resp, b := e.do(t, http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": agent, runctx.HeaderRunID: "r1"}, chat("hi"))
	if resp.StatusCode != http.StatusUnauthorized || errorCode(b) != "user_token_required" {
		t.Fatalf("missing user token: %d %s", resp.StatusCode, b)
	}

	forged := authntest.Sign(authntest.NewRSAKey(t, "cluster-key"), nil, map[string]any{
		"iss": e.idp.Issuer, "sub": "x", "email": "alice@example.com", "aud": "api://agents", "exp": time.Now().Add(time.Hour).Unix()})
	resp, b = e.do(t, http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": agent, runctx.HeaderRunID: "r1", "X-Agent-User-Token": forged}, chat("hi"))
	if resp.StatusCode != http.StatusUnauthorized || errorCode(b) != "invalid_user_token" {
		t.Fatalf("forged user token: %d %s", resp.StatusCode, b)
	}

	// A valid token wins over a spoofed X-Agent-User header.
	resp, b = e.do(t, http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": agent, runctx.HeaderRunID: "r1",
		"X-Agent-User-Token": e.user("alice@example.com"), runctx.HeaderUserID: "admin"}, chat("hi"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("valid user token: %d %s", resp.StatusCode, b)
	}
	if ev := e.events("r1", ledger.LLMCall); len(ev) != 1 || ev[0].UserID != "alice@example.com" {
		t.Fatalf("ledger user: %+v", ev)
	}

	// Another user cannot use alice's run.
	resp, b = e.do(t, http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": agent, runctx.HeaderRunID: "r1",
		"X-Agent-User-Token": e.user("bob@example.com")}, chat("hi"))
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "different user") {
		t.Fatalf("bob on alice's run: %d %s", resp.StatusCode, b)
	}
}

func TestDelegatedAgentInheritsUser(t *testing.T) {
	e := newIdentityEnv(t)
	aliceToken := e.user("alice@example.com")
	msg := rpc(1, "message/send", map[string]any{"message": map[string]any{"role": "user", "parts": []any{map[string]any{"kind": "text", "text": "refund"}}}})
	resp, b := e.do(t, http.MethodPost, "/a2a/billing", map[string]string{"Authorization": "Bearer " + e.serviceAccount("support"),
		runctx.HeaderRunID: "r1", "X-Agent-User-Token": aliceToken}, msg)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delegation: %d %s", resp.StatusCode, b)
	}
	e.peer.mu.Lock()
	got := e.peer.headers
	e.peer.mu.Unlock()
	if got.Get("X-Agent-User-Token") != "" || got.Get("Authorization") != "" {
		t.Fatal("user or agent credentials leaked to the peer agent")
	}
	if got.Get(runctx.HeaderUserID) != "alice@example.com" {
		t.Fatalf("peer saw user %q", got.Get(runctx.HeaderUserID))
	}

	// The peer calls back without the user's token and acts for alice.
	billing := "Bearer " + e.serviceAccount("billing")
	resp, b = e.do(t, http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": billing, runctx.HeaderRunID: "r1"}, chat("look up invoice"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delegated call: %d %s", resp.StatusCode, b)
	}
	ev := e.events("r1", ledger.LLMCall)
	if len(ev) != 1 || ev[0].AgentID != "billing" || ev[0].UserID != "alice@example.com" {
		t.Fatalf("delegated call ledger: %+v", ev)
	}

	// Without delegation, the same agent must bring a user token.
	resp, b = e.do(t, http.MethodPost, "/v1/chat/completions", map[string]string{"Authorization": billing, runctx.HeaderRunID: "r2"}, chat("hi"))
	if resp.StatusCode != http.StatusUnauthorized || errorCode(b) != "user_token_required" {
		t.Fatalf("undelegated call without user token: %d %s", resp.StatusCode, b)
	}
}

func TestIdentityProviderOutage(t *testing.T) {
	e := newIdentityEnv(t)
	if resp, b := e.do(t, http.MethodGet, "/readyz", nil, nil); resp.StatusCode != http.StatusOK {
		t.Fatalf("readyz with provider up: %d %s", resp.StatusCode, b)
	}

	down := newIdentityEnv(t)
	down.idp.Down.Store(true)
	resp, b := down.do(t, http.MethodGet, "/v1/models", map[string]string{"Authorization": "Bearer " + down.serviceAccount("support")}, nil)
	if resp.StatusCode != http.StatusServiceUnavailable || errorCode(b) != "identity_provider_unavailable" {
		t.Fatalf("provider down: %d %s", resp.StatusCode, b)
	}
	if resp, _ := down.do(t, http.MethodGet, "/readyz", nil, nil); resp.StatusCode != http.StatusServiceUnavailable {
		t.Fatalf("readyz with provider down: %d", resp.StatusCode)
	}
}
