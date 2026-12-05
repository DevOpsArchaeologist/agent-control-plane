// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentgw/internal/ledger"
)

func authorizationYAML(t *testing.T, llmURL, mcpURL, peerURL, policyText string) string {
	t.Helper()
	yaml := baseYAML(llmURL, llmURL, mcpURL)
	yaml = strings.Replace(yaml, "  - id: a\n", "  - id: a\n    tenant_id: tenant-a\n    application_id: app-a\n", 1)
	yaml = strings.Replace(yaml, "  - id: b\n", "  - id: b\n    tenant_id: tenant-a\n    application_id: app-b\n", 1)
	if peerURL != "" {
		yaml += fmt.Sprintf("\na2a_peers:\n  - name: b\n    url: %q\n", peerURL)
	}
	yaml += "\nauthorization:\n  policy: |\n"
	for _, line := range strings.Split(strings.TrimSpace(policyText), "\n") {
		yaml += "    " + line + "\n"
	}
	return yaml
}

func callTool(t *testing.T, h *harness, key, run, args string) (*http.Response, []byte) {
	t.Helper()
	body := map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": "get_issue", "arguments": map[string]any{"classification": args}},
	}
	return h.post(t, "/mcp/crm", key, run, body)
}

func TestAuthorizationPolicyBlocksBeforeMCPAndRecordsDecision(t *testing.T) {
	llm := newFakeLLM(t, http.StatusOK)
	mcp := newFakeMCP(t)
	rego := `
package agentgw.authz
import rego.v1

default allow := false

allow if {
	input.action == "mcp:call"
	input.principal.agent.id == "a"
	input.principal.agent.tenant_id == "tenant-a"
	input.resource.server == "crm"
	input.resource.tool == "get_issue"
	input.resource.arguments.classification == "public"
}
`
	h := newHarness(t, authorizationYAML(t, llm.srv.URL, mcp.srv.URL, "", rego))

	resp, body := callTool(t, h, "key-a", "authz-run", "restricted")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "authorization denied") {
		t.Fatalf("restricted call: status=%d body=%s", resp.StatusCode, body)
	}
	if mcp.calls.Load() != 0 {
		t.Fatal("denied tool call reached the MCP server")
	}

	resp, body = callTool(t, h, "key-a", "authz-run", "public")
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), `"error"`) {
		t.Fatalf("authorized call: status=%d body=%s", resp.StatusCode, body)
	}
	if mcp.calls.Load() != 1 {
		t.Fatalf("MCP server calls = %d, want 1", mcp.calls.Load())
	}
	denied := h.events("authz-run", ledger.AuthorizationDeny)
	allowed := h.events("authz-run", ledger.AuthorizationAllow)
	if len(denied) != 1 || len(allowed) != 1 || denied[0].PolicyVersion == "" || allowed[0].DecisionID == "" {
		t.Fatalf("authorization ledger: denied=%+v allowed=%+v", denied, allowed)
	}
	if _, ok := allowed[0].Detail["authorities"]; !ok {
		t.Fatalf("decision omitted evaluated authority chain: %+v", allowed[0])
	}
}

func TestAuthorizationAllowsOnlyAfterAuditWrite(t *testing.T) {
	llm := newFakeLLM(t, http.StatusOK)
	mcp := newFakeMCP(t)
	rego := `
package agentgw.authz
import rego.v1
default allow := false
allow if input.action == "mcp:call"
`
	h := newHarness(t, authorizationYAML(t, llm.srv.URL, mcp.srv.URL, "", rego))
	h.srv.led = ledger.New(failingAuthorizationSink{})

	resp, body := callTool(t, h, "key-a", "audit-failure-run", "public")
	if resp.StatusCode != http.StatusServiceUnavailable || !strings.Contains(string(body), "audit_unavailable") {
		t.Fatalf("audit failure response: status=%d body=%s", resp.StatusCode, body)
	}
	if mcp.calls.Load() != 0 {
		t.Fatal("MCP server was called without a persisted authorization decision")
	}
}

type failingAuthorizationSink struct{}

func (failingAuthorizationSink) Write(ledger.Event) error { return errors.New("audit unavailable") }
func (failingAuthorizationSink) Close() error             { return nil }

func TestDelegatedAgentCannotWidenParentToolPermissions(t *testing.T) {
	llm := newFakeLLM(t, http.StatusOK)
	mcp := newFakeMCP(t)
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{}}`))
	}))
	t.Cleanup(peer.Close)
	rego := `
package agentgw.authz
import rego.v1

default allow := false

allow if {
	input.action == "a2a:invoke"
	input.principal.agent.id == "a"
	input.resource.tool == "b"
}

allow if {
	input.action == "mcp:call"
	input.principal.agent.id == "b"
	input.resource.server == "crm"
	input.resource.tool == "get_issue"
	input.resource.arguments.classification == "public"
}
`
	h := newHarness(t, authorizationYAML(t, llm.srv.URL, mcp.srv.URL, peer.URL, rego))
	run := "delegated-authz"

	resp, body := h.post(t, "/a2a/b", "key-a", run, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "message/send", "params": map[string]any{},
	})
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), `"error"`) {
		t.Fatalf("delegation request: status=%d body=%s", resp.StatusCode, body)
	}

	resp, body = callTool(t, h, "key-b", run, "public")
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(body), "authorization denied") {
		t.Fatalf("delegated tool call: status=%d body=%s", resp.StatusCode, body)
	}
	if mcp.calls.Load() != 0 {
		t.Fatal("delegated call exceeded its parent authority")
	}
	denied := h.events(run, ledger.AuthorizationDeny)
	if len(denied) != 1 || denied[0].ParentAgentID != "a" {
		t.Fatalf("delegation denial was not attributed to the parent: %+v", denied)
	}
}

func TestAgentRevocationBlocksNewRequestsAndCanBeRestored(t *testing.T) {
	llm := newFakeLLM(t, http.StatusOK)
	mcp := newFakeMCP(t)
	rego := `
package agentgw.authz
import rego.v1
default allow := false
allow if {
	input.action == "mcp:call"
	input.resource.tool == "get_issue"
}
`
	h := newHarness(t, authorizationYAML(t, llm.srv.URL, mcp.srv.URL, "", rego))

	req, err := http.NewRequest(http.MethodPost, h.adm.URL+"/agents/a/revoke", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("revoke status = %d", resp.StatusCode)
	}
	resp, body := callTool(t, h, "key-a", "revoked-run", "public")
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(body), "agent_revoked") {
		t.Fatalf("revoked agent request: status=%d body=%s", resp.StatusCode, body)
	}
	if mcp.calls.Load() != 0 {
		t.Fatal("revoked agent reached the MCP server")
	}

	req, err = http.NewRequest(http.MethodPost, h.adm.URL+"/agents/a/restore", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err = http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("restore status = %d", resp.StatusCode)
	}
	resp, body = callTool(t, h, "key-a", "revoked-run", "public")
	if resp.StatusCode != http.StatusOK || strings.Contains(string(body), `"error"`) {
		t.Fatalf("restored agent request: status=%d body=%s", resp.StatusCode, body)
	}
}
