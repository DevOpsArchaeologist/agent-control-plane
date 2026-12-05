// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"agentgw/internal/admin"
	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/router"
	"agentgw/internal/runctx"
)

// fakeLLM is an OpenAI-compatible backend that records request bodies.
type fakeLLM struct {
	srv    *httptest.Server
	status int
	// maxContext, when set, makes the backend reject prompts larger than
	// this many tokens (estimated as message JSON bytes / 4) the way vLLM does.
	maxContext int
	// reply is the assistant message content (default "ok").
	reply   string
	entered chan struct{}
	release chan struct{}
	mu      sync.Mutex
	bodies  []map[string]any
}

func newFakeLLM(t *testing.T, status int) *fakeLLM {
	f := &fakeLLM{status: status}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.bodies = append(f.bodies, body)
		f.mu.Unlock()
		if f.entered != nil {
			f.entered <- struct{}{}
			<-f.release
		}
		if f.status != http.StatusOK {
			w.WriteHeader(f.status)
			return
		}
		if f.maxContext > 0 {
			if m, _ := json.Marshal(body["messages"]); len(m)/4 > f.maxContext {
				w.WriteHeader(http.StatusBadRequest)
				fmt.Fprintf(w, `{"object":"error","message":"This model's maximum context length is %d tokens. However, your request has %d input tokens.","type":"BadRequestError","code":400}`, f.maxContext, len(m)/4)
				return
			}
		}
		if s, _ := body["stream"].(bool); s {
			w.Header().Set("Content-Type", "text/event-stream")
			fmt.Fprint(w, "data: {\"choices\":[{\"delta\":{\"content\":\"hi\"}}]}\n\n")
			fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":7,\"completion_tokens\":3}}\n\n")
			fmt.Fprint(w, "data: [DONE]\n\n")
			return
		}
		w.Header().Set("Content-Type", "application/json")
		reply := f.reply
		if reply == "" {
			reply = "ok"
		}
		out, _ := json.Marshal(map[string]any{"model": body["model"],
			"choices": []any{map[string]any{"message": map[string]any{"role": "assistant", "content": reply}}},
			"usage":   map[string]any{"prompt_tokens": 1000, "completion_tokens": 500}})
		_, _ = w.Write(out)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeLLM) last() map[string]any {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.bodies[len(f.bodies)-1]
}

// fakeMCP answers tools/list and tools/call over SSE and counts calls.
type fakeMCP struct {
	srv   *httptest.Server
	calls atomic.Int32
	auth  atomic.Value
	tools atomic.Value // string: the tools/list result
}

func newFakeMCP(t *testing.T) *fakeMCP {
	f := &fakeMCP{}
	f.tools.Store(`{"tools":[{"name":"get_issue"},{"name":"send_email"},{"name":"drop_db"}]}`)
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		f.auth.Store(r.Header.Get("Authorization"))
		var req rpcRequest
		_ = json.NewDecoder(r.Body).Decode(&req)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Mcp-Session-Id", "sess-1")
		var result string
		switch req.Method {
		case "tools/list":
			result = f.tools.Load().(string)
		case "tools/call":
			n := f.calls.Add(1)
			result = fmt.Sprintf(`{"content":[{"type":"text","text":"done %d"}]}`, n)
		default:
			result = `{}`
		}
		fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"id\":%s,\"result\":%s}\n\n", req.ID, result)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

type harness struct {
	srv     *Server
	gw, adm *httptest.Server
	gov     *governor.Governor
	led     *ledger.Ledger
}

func newHarness(t *testing.T, yaml string) *harness {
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
	gw, err := New(cfg, auth, h.gov, h.led, router.New(cfg), log)
	if err != nil {
		t.Fatal(err)
	}
	h.srv = gw
	t.Cleanup(gw.Close)
	h.gw = httptest.NewServer(gw.Handler())
	h.adm = httptest.NewServer(admin.New(h.gov, h.led, "").WithToolPins(gw.ToolPins()).
		WithQuotas(gw.Quotas()).WithModelActivity(gw.ModelActivity()).
		WithAuthorization(gw.Authorization()).Handler())
	t.Cleanup(h.gw.Close)
	t.Cleanup(h.adm.Close)
	return h
}

// close stops background work, such as alert delivery, and waits for it.
func (h *harness) close() { h.srv.Close() }

func (h *harness) post(t *testing.T, path, key, run string, body any) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.gw.URL+path, bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer "+key)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	if run != "" {
		req.Header.Set(runctx.HeaderRunID, run)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func (h *harness) events(run, typ string) []ledger.Event {
	var out []ledger.Event
	for _, e := range h.led.Tail(run) {
		if e.Type == typ {
			out = append(out, e)
		}
	}
	return out
}

func chat(content string) map[string]any {
	return map[string]any{"model": "main", "messages": []any{map[string]any{"role": "user", "content": content}}}
}

func TestBackendLabelOmitsCredentialsAndPath(t *testing.T) {
	if got := backendLabel("https://agent:secret@nim.inference.svc:8000/v1?token=hidden"); got != "nim.inference.svc:8000" {
		t.Fatalf("backend label exposed non-host data: %q", got)
	}
}

func baseYAML(llm, fallback, mcp string) string {
	return fmt.Sprintf(`
defaults: {max_steps: 4, max_cost_usd: 100, max_delegation_depth: 2}
guardrails: {redact_pii: true}
agents:
  - id: a
    api_key_env: KEY_A
    a2a_peers: [b]
    tools:
      allow: ["crm/get_*", "crm/send_*"]
      require_approval: ["crm/send_*"]
      deny: ["crm/drop_*"]
  - id: b
    api_key_env: KEY_B
    tools: {allow: ["crm/*"]}
models:
  - name: main
    upstream_model: gpt-oss-120b
    backends: [%s/v1]
    fallback: cloud
    price_input_per_m: 1
    price_output_per_m: 2
  - name: cloud
    backends: [%s/v1]
    external: true
    price_input_per_m: 10
    price_output_per_m: 20
mcp_servers:
  - name: crm
    url: %s
    auth_header_env: MCP_AUTH
    side_effect_tools: ["send_*"]
`, llm, fallback, mcp)
}

func TestChatRecordsCostAndRun(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"))
	resp, body := h.post(t, "/v1/chat/completions", "key-a", "", chat("hello"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	run := resp.Header.Get(runctx.HeaderRunID)
	if run == "" || resp.Header.Get(HeaderStep) != "1" {
		t.Fatalf("missing run headers: %v", resp.Header)
	}
	if got := llm.last()["model"]; got != "gpt-oss-120b" {
		t.Fatalf("upstream model = %v", got)
	}
	ev := h.events(run, ledger.LLMCall)
	if len(ev) != 1 || ev[0].TokensIn != 1000 || ev[0].CostUSD != 0.002 {
		t.Fatalf("ledger: %+v", ev)
	}
	snap, _, err := h.gov.Snapshot(run)
	if err != nil {
		t.Fatal(err)
	}
	if snap.CostUSD != 0.002 || snap.Steps != 1 {
		t.Fatalf("snapshot: %+v", snap)
	}
}

func TestFallbackAndPIIRedaction(t *testing.T) {
	bad := newFakeLLM(t, 503)
	cloud := newFakeLLM(t, 200)
	h := newHarness(t, baseYAML(bad.srv.URL, cloud.srv.URL, "http://unused"))
	resp, body := h.post(t, "/v1/chat/completions", "key-a", "r1", chat("email me at jo@corp.com"))
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, body)
	}
	msgs := cloud.last()["messages"].([]any)
	if c := msgs[0].(map[string]any)["content"].(string); strings.Contains(c, "jo@corp.com") {
		t.Fatalf("PII sent to external model: %s", c)
	}
	if len(h.events("r1", ledger.PIIRedacted)) != 1 {
		t.Fatal("missing pii event")
	}
	ev := h.events("r1", ledger.LLMCall)
	if len(ev) != 1 || ev[0].Target != "cloud" || ev[0].Detail["fallback_from"] != "main" || ev[0].CostUSD != 0.02 {
		t.Fatalf("ledger: %+v", ev)
	}
}

func TestStepBudgetHalts(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"))
	for i := 0; i < 4; i++ {
		if resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", chat(fmt.Sprint("turn ", i))); resp.StatusCode != http.StatusOK {
			t.Fatalf("call %d: %d %s", i, resp.StatusCode, b)
		}
	}
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", chat("one more"))
	if resp.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), "max_steps") {
		t.Fatalf("want 429 max_steps, got %d %s", resp.StatusCode, b)
	}
}

func TestStreamingUsage(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"))
	req := chat("hi")
	req["stream"] = true
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", req)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "[DONE]") {
		t.Fatalf("stream: %d %s", resp.StatusCode, b)
	}
	so := llm.last()["stream_options"].(map[string]any)
	if so["include_usage"] != true {
		t.Fatal("include_usage not injected")
	}
	if ev := h.events("r1", ledger.LLMCall); ev[0].TokensIn != 7 || ev[0].TokensOut != 3 {
		t.Fatalf("usage: %+v", ev[0])
	}
}

func rpc(id int, method string, params any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}
}

func toolCall(id int, name string, args map[string]any) map[string]any {
	return rpc(id, "tools/call", map[string]any{"name": name, "arguments": args})
}

func rpcErrCode(t *testing.T, b []byte) int {
	t.Helper()
	var m struct {
		Error *struct {
			Code int `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &m)
	if m.Error == nil {
		return 0
	}
	return m.Error.Code
}

func TestMCPPolicyListAndCredentials(t *testing.T) {
	mcp := newFakeMCP(t)
	h := newHarness(t, baseYAML("http://unused", "http://unused", mcp.srv.URL))

	_, b := h.post(t, "/mcp/crm", "key-a", "r1", rpc(1, "tools/list", map[string]any{}))
	if strings.Contains(string(b), "drop_db") || !strings.Contains(string(b), "get_issue") {
		t.Fatalf("tools/list not filtered: %s", b)
	}
	_, b = h.post(t, "/mcp/crm", "key-a", "r1", toolCall(2, "drop_db", nil))
	if rpcErrCode(t, b) != rpcPolicyDenied || mcp.calls.Load() != 0 {
		t.Fatalf("drop_db must be denied: %s", b)
	}
	resp, b := h.post(t, "/mcp/crm", "key-a", "r1", toolCall(3, "get_issue", map[string]any{"id": 1}))
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "done 1") {
		t.Fatalf("get_issue: %s", b)
	}
	if got := mcp.auth.Load(); got != "Bearer upstream-secret" {
		t.Fatalf("upstream auth = %v (agent key must not leak)", got)
	}
	if resp.Header.Get("Mcp-Session-Id") != "sess-1" {
		t.Fatal("session header not relayed")
	}
}

func TestMCPApprovalThenDedup(t *testing.T) {
	mcp := newFakeMCP(t)
	h := newHarness(t, baseYAML("http://unused", "http://unused", mcp.srv.URL))
	args := map[string]any{"to": "x@y.z", "body": "hi"}

	_, b := h.post(t, "/mcp/crm", "key-a", "r1", toolCall(1, "send_email", args))
	if rpcErrCode(t, b) != rpcApprovalRequired {
		t.Fatalf("want approval required: %s", b)
	}
	var e struct {
		Error struct {
			Data struct {
				ApprovalID string `json:"approval_id"`
			} `json:"data"`
		} `json:"error"`
	}
	_ = json.Unmarshal(b, &e)
	resp, err := http.Post(h.adm.URL+"/runs/r1/approvals/"+e.Error.Data.ApprovalID, "application/json", nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("approve: %v %v", err, resp.StatusCode)
	}

	_, b = h.post(t, "/mcp/crm", "key-a", "r1", toolCall(2, "send_email", args))
	if !strings.Contains(string(b), "done 1") {
		t.Fatalf("approved call: %s", b)
	}
	// The agent crashes and retries the same side-effecting call: it must
	// get the stored result without the email being sent twice. Approval
	// was single-use, so grant it again first.
	_, b = h.post(t, "/mcp/crm", "key-a", "r1", toolCall(3, "send_email", args))
	_ = json.Unmarshal(b, &e)
	_, _ = http.Post(h.adm.URL+"/runs/r1/approvals/"+e.Error.Data.ApprovalID, "application/json", nil)
	resp2, b := h.post(t, "/mcp/crm", "key-a", "r1", toolCall(4, "send_email", args))
	if resp2.Header.Get(HeaderDedup) != "hit" || mcp.calls.Load() != 1 {
		t.Fatalf("want dedup hit and 1 upstream call, got %q %d: %s", resp2.Header.Get(HeaderDedup), mcp.calls.Load(), b)
	}
	if !strings.Contains(string(b), `"id":4`) {
		t.Fatalf("dedup response must carry the new request id: %s", b)
	}
}

func TestMCPLoopHalts(t *testing.T) {
	mcp := newFakeMCP(t)
	h := newHarness(t, baseYAML("http://unused", "http://unused", mcp.srv.URL))
	args := map[string]any{"id": 7}
	for i := 1; i <= 2; i++ {
		_, b := h.post(t, "/mcp/crm", "key-a", "r1", toolCall(i, "get_issue", args))
		if rpcErrCode(t, b) != 0 {
			t.Fatalf("call %d: %s", i, b)
		}
	}
	_, b := h.post(t, "/mcp/crm", "key-a", "r1", toolCall(3, "get_issue", args))
	if rpcErrCode(t, b) != rpcRunHalted || mcp.calls.Load() != 2 {
		t.Fatalf("want halt on third identical call: %s", b)
	}
	if len(h.events("r1", ledger.GovernorHalt)) != 1 {
		t.Fatal("missing halt event")
	}
}

func TestRunHijackRejected(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"))
	h.post(t, "/v1/chat/completions", "key-a", "r1", chat("hi"))
	resp, _ := h.post(t, "/v1/chat/completions", "key-b", "r1", chat("hi"))
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("agent b must not join a's run without delegation, got %d", resp.StatusCode)
	}
}

func TestA2ADelegationSharesRun(t *testing.T) {
	llm := newFakeLLM(t, 200)
	var gotDepth, gotParent, gotRun string
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotDepth = r.Header.Get(runctx.HeaderDepth)
		gotParent = r.Header.Get(runctx.HeaderParentAgent)
		gotRun = r.Header.Get(runctx.HeaderRunID)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"jsonrpc":"2.0","id":1,"result":{"kind":"task","id":"t1"}}`)
	}))
	t.Cleanup(peer.Close)
	y := baseYAML(llm.srv.URL, llm.srv.URL, "http://unused") + fmt.Sprintf(`
a2a_peers:
  - name: b
    url: %s
`, peer.URL)
	h := newHarness(t, y)

	msg := rpc(1, "message/send", map[string]any{"message": map[string]any{"role": "user", "parts": []any{map[string]any{"kind": "text", "text": "do it"}}}})
	resp, b := h.post(t, "/a2a/b", "key-a", "r1", msg)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), "t1") {
		t.Fatalf("a2a: %d %s", resp.StatusCode, b)
	}
	if gotDepth != "1" || gotParent != "a" || gotRun != "r1" {
		t.Fatalf("propagation: depth=%s parent=%s run=%s", gotDepth, gotParent, gotRun)
	}
	// The peer now calls the LLM in the same run and shares its budget.
	resp, _ = h.post(t, "/v1/chat/completions", "key-b", "r1", chat("sub-task"))
	if resp.StatusCode != http.StatusOK || resp.Header.Get(HeaderStep) != "2" {
		t.Fatalf("delegated agent should join run at step 2, got %d step=%s", resp.StatusCode, resp.Header.Get(HeaderStep))
	}
	// b is not allowed to delegate further.
	resp, _ = h.post(t, "/a2a/b", "key-b", "r1", msg)
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("b has no a2a_peers, want 403, got %d", resp.StatusCode)
	}
}

func TestAdminHalt(t *testing.T) {
	llm := newFakeLLM(t, 200)
	h := newHarness(t, baseYAML(llm.srv.URL, llm.srv.URL, "http://unused"))
	h.post(t, "/v1/chat/completions", "key-a", "r1", chat("hi"))
	resp, err := http.Post(h.adm.URL+"/runs/r1/halt", "application/json", strings.NewReader(`{"reason":"runaway"}`))
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("halt: %v", err)
	}
	r2, b := h.post(t, "/v1/chat/completions", "key-a", "r1", chat("again"))
	if r2.StatusCode != http.StatusTooManyRequests || !strings.Contains(string(b), "runaway") {
		t.Fatalf("want halted, got %d %s", r2.StatusCode, b)
	}
	m, _ := http.Get(h.adm.URL + "/metrics")
	mb, _ := io.ReadAll(m.Body)
	if !strings.Contains(string(mb), `agentgw_events_total{type="admin.halt"} 1`) {
		t.Fatalf("metrics: %s", mb)
	}
}
