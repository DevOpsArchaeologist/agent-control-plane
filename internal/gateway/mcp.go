// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/guardrails"
	"agentgw/internal/ledger"
	"agentgw/internal/policy"
	"agentgw/internal/toolpin"
)

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

// handleMCP proxies the MCP Streamable HTTP transport for one upstream
// server. tools/call is governed; tools/list is filtered by policy; other
// messages (initialize, notifications, GET streams, DELETE) pass through.
func (s *Server) handleMCP(w http.ResponseWriter, r *http.Request) {
	c := s.identify(w, r)
	if c == nil {
		return
	}
	srv, ok := s.mcp[r.PathValue("server")]
	if !ok {
		httpError(w, http.StatusNotFound, "unknown_mcp_server", "unknown MCP server "+strconv.Quote(r.PathValue("server")))
		return
	}
	if r.Method != http.MethodPost {
		s.mcpPassthrough(w, r, c, srv, nil)
		return
	}
	body, err := readBody(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if t := bytes.TrimSpace(body); len(t) > 0 && t[0] == '[' {
		httpError(w, http.StatusBadRequest, "batch_unsupported", "JSON-RPC batches are not supported; send one message per request")
		return
	}
	var req rpcRequest
	if err := json.Unmarshal(body, &req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid_request", "body is not a JSON-RPC message")
		return
	}
	switch req.Method {
	case "tools/call":
		s.mcpToolCall(w, r, c, srv, req, body)
	case "tools/list":
		s.mcpToolsList(w, r, c, srv, req, body)
	default:
		s.mcpPassthrough(w, r, c, srv, body)
	}
}

func (s *Server) mcpToolCall(w http.ResponseWriter, r *http.Request, c *call, srv config.MCPServer, req rpcRequest, body []byte) {
	var p struct {
		Name      string          `json:"name"`
		Arguments json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(req.Params, &p); err != nil || p.Name == "" {
		rpcError(w, req.ID, -32602, "invalid tools/call params", nil)
		return
	}
	target := srv.Name + "/" + p.Name
	fp := governor.Fingerprint("tool", target, p.Arguments)
	var detail map[string]any
	if s.cfg.Ledger.StorePayloads {
		detail = map[string]any{"arguments": governor.Canonical(p.Arguments)}
	}

	if st := s.pins[srv.Name].Callable(p.Name); st != toolpin.Trusted {
		reason := "tool definition changed since it was approved"
		if st == toolpin.Unpinned {
			reason = "tool definition is not pinned"
		}
		if s.deny(w, c, "tool_pinning", ledger.Event{Type: ledger.PolicyDeny, Target: target, Fingerprint: fp, Reason: reason}) {
			rpcError(w, req.ID, rpcToolChanged, target+": "+reason+"; an operator must approve it",
				map[string]any{"tool_status": st.String()})
			return
		}
	}

	requireApproval := false
	if s.authz.Enabled() {
		decision, err := s.authorizeTool(r.Context(), c, srv.Name, p.Name, p.Arguments)
		if err != nil {
			s.record(c, ledger.Event{Type: ledger.AuthorizationDeny, Target: target, Fingerprint: fp,
				Reason: "authorization policy evaluation failed", PolicyVersion: decision.policyVersion})
			s.log.Error("authorization policy evaluation failed", "err", err, "target", target, "run_id", c.rc.RunID)
			httpError(w, http.StatusServiceUnavailable, "authorization_unavailable", "authorization policy could not be evaluated")
			return
		}
		if !decision.allowed {
			s.record(c, ledger.Event{Type: ledger.AuthorizationDeny, Target: target, Fingerprint: fp,
				DecisionID: decision.decisionID, PolicyVersion: decision.policyVersion, Reason: decision.reason,
				Detail: map[string]any{"authorities": decision.authorities}})
			rpcError(w, req.ID, rpcPolicyDenied, "authorization denied: "+decision.reason, nil)
			return
		}
		if err := s.recordChecked(c, ledger.Event{Type: ledger.AuthorizationAllow, Target: target, Fingerprint: fp,
			DecisionID: decision.decisionID, PolicyVersion: decision.policyVersion,
			Detail: map[string]any{"authorities": decision.authorities}}); err != nil {
			httpError(w, http.StatusServiceUnavailable, "audit_unavailable", "authorization decision could not be recorded")
			return
		}
		requireApproval = decision.requireApproval
	} else {
		switch policy.Tool(c.agent, target) {
		case policy.Deny:
			if s.deny(w, c, "policy", ledger.Event{Type: ledger.PolicyDeny, Target: target, Fingerprint: fp, Reason: "tool not allowed"}) {
				rpcError(w, req.ID, rpcPolicyDenied, "policy denied: agent "+c.agent.ID+" may not call "+target, nil)
				return
			}
		case policy.RequireApproval:
			requireApproval = true
		}
	}

	if requireApproval {
		if !s.authz.Enabled() && s.cfg.Enforcement.Audits("policy") {
			s.deny(w, c, "policy", ledger.Event{Type: ledger.ApprovalRequired, Target: target, Fingerprint: fp})
		} else {
			id, approved, err := s.gov.RequestApproval(c.rc.RunID, target, fp)
			if err != nil {
				if errors.Is(err, governor.ErrStateUnavailable) {
					httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
				} else {
					rpcError(w, req.ID, -32603, err.Error(), nil)
				}
				return
			}
			if !approved {
				s.record(c, ledger.Event{Type: ledger.ApprovalRequired, Target: target, Fingerprint: fp,
					Detail: map[string]any{"approval_id": id}})
				rpcError(w, req.ID, rpcApprovalRequired,
					"human approval required for "+target+"; retry the identical call after approval",
					map[string]any{"approval_id": id, "run_id": c.rc.RunID})
				return
			}
		}
	}

	if v := s.guard(r.Context(), w, c, guardrails.ToolArgs, 0, target, func() string { return string(p.Arguments) }); v != nil {
		rpcError(w, req.ID, rpcGuardrailDenied, guardrailMessage(v), map[string]any{"check": v.Check})
		return
	}
	if s.overQuota(w, c, target, srv.OnStateUnavailable, rpcID(req.ID)) {
		return
	}
	step, warn := 0, ""
	var err error
	if !c.failedOpen {
		step, warn, err = s.gov.Begin(c.rc.RunID, governor.Tool, fp)
		if errors.Is(err, governor.ErrStateUnavailable) {
			if !s.stateUnavailable(w, c, target, srv.OnStateUnavailable, "shared run state") {
				return
			}
			step, warn, err = 0, "", nil
		}
	}
	if err != nil {
		if s.halted(c, err, target) {
			rpcError(w, req.ID, rpcRunHalted, err.Error(), map[string]any{"run_id": c.rc.RunID})
		} else {
			rpcError(w, req.ID, -32603, err.Error(), nil)
		}
		return
	}
	w.Header().Set(HeaderStep, strconv.Itoa(step))
	if warn != "" {
		w.Header().Set(HeaderWarning, warn)
		s.record(c, ledger.Event{Type: ledger.LoopWarn, Step: step, Target: target, Reason: warn})
	}

	sideEffect := policy.Match(srv.SideEffectTools, p.Name)
	if sideEffect {
		if c.failedOpen {
			httpError(w, http.StatusServiceUnavailable, "state_unavailable", "side-effect replay state cannot be accessed")
			return
		}
		cachedMsg, _, ok, err := s.gov.Cached(c.rc.RunID, fp)
		if err != nil {
			httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
			return
		}
		if ok {
			if s.toolResultDenied(w, r, c, req, step, target, cachedMsg) {
				s.complete(c, governor.Usage{}, true)
				return
			}
			out := withID(cachedMsg, req.ID)
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set(HeaderDedup, "hit")
			_, _ = w.Write(out) //nolint:gosec // G705: JSON-RPC body served as application/json
			s.record(c, ledger.Event{Type: ledger.ToolDedup, Step: step, Target: target, Fingerprint: fp, Detail: detail})
			s.complete(c, governor.Usage{}, false)
			return
		}
	}

	start := time.Now()
	resp, err := s.mcpUpstream(r, c, srv, body)
	if err != nil {
		s.record(c, ledger.Event{Type: ledger.ToolCall, Step: step, Target: target, Fingerprint: fp,
			LatencyMS: time.Since(start).Milliseconds(), Status: "error", Reason: err.Error(), Detail: detail})
		s.complete(c, governor.Usage{}, true)
		rpcError(w, req.ID, rpcUpstreamError, "upstream MCP server error", nil)
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResp))
	msg := rpcResponse(resp.Header.Get("Content-Type"), b, req.ID)
	failed := resp.StatusCode >= 400 || toolFailed(msg)
	if sideEffect && !failed && msg != nil {
		if err := s.gov.Remember(c.rc.RunID, fp, msg, "application/json"); err != nil {
			s.log.Error("persist MCP side-effect replay result", "err", err, "run_id", c.rc.RunID, "target", target)
			w.Header().Set(HeaderDedup, "write_failed")
		}
	}
	if s.toolResultDenied(w, r, c, req, step, target, msg) {
		s.record(c, ledger.Event{Type: ledger.ToolCall, Step: step, Target: target, Fingerprint: fp,
			LatencyMS: time.Since(start).Milliseconds(), Status: "guardrail_denied", Detail: detail})
		s.complete(c, governor.Usage{}, true)
		return
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(b)

	status := strconv.Itoa(resp.StatusCode)
	if failed {
		status = "tool_error"
	}
	s.record(c, ledger.Event{Type: ledger.ToolCall, Step: step, Target: target, Fingerprint: fp,
		LatencyMS: time.Since(start).Milliseconds(), Status: status, Detail: detail})
	s.complete(c, governor.Usage{}, failed)
}

// toolResultDenied runs tool_result checks and, on a denial, answers with
// a JSON-RPC error instead of the result. The tool has already run.
func (s *Server) toolResultDenied(w http.ResponseWriter, r *http.Request, c *call, req rpcRequest, step int, target string, msg []byte) bool {
	v := s.guard(r.Context(), w, c, guardrails.ToolResult, step, target, func() string { return guardrails.ToolResultText(msg) })
	if v == nil {
		return false
	}
	rpcError(w, req.ID, rpcGuardrailDenied, guardrailMessage(v), map[string]any{"check": v.Check})
	return true
}

// mcpToolsList hides tools the agent may not call.
func (s *Server) mcpToolsList(w http.ResponseWriter, r *http.Request, c *call, srv config.MCPServer, req rpcRequest, body []byte) {
	resp, err := s.mcpUpstream(r, c, srv, body)
	if err != nil {
		rpcError(w, req.ID, rpcUpstreamError, "upstream MCP server error", nil)
		return
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResp))
	mismatch := func(name, hash string, st toolpin.Status) {
		s.record(c, ledger.Event{Type: ledger.ToolPinMismatch, Target: srv.Name + "/" + name,
			Reason: st.String(), Detail: map[string]any{"seen": hash}})
	}
	hide := hiding{policy: !s.cfg.Enforcement.Audits("policy"), pins: !s.cfg.Enforcement.Audits("tool_pinning")}
	filter := func(msg []byte) []byte { return filterTools(c.agent, srv.Name, s.pins[srv.Name], hide, msg, mismatch) }
	if isSSE(resp.Header.Get("Content-Type")) {
		b = mapSSEData(b, filter)
	} else {
		b = filter(b)
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(b)
}

func (s *Server) mcpPassthrough(w http.ResponseWriter, r *http.Request, c *call, srv config.MCPServer, body []byte) {
	resp, err := s.mcpUpstream(r, c, srv, body)
	if err != nil {
		httpError(w, http.StatusBadGateway, "upstream_unavailable", "upstream MCP server error")
		return
	}
	defer resp.Body.Close()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_ = stream(w, resp.Body)
}

func (s *Server) mcpUpstream(r *http.Request, c *call, srv config.MCPServer, body []byte) (*http.Response, error) {
	ctx, cancel := r.Context(), context.CancelFunc(func() {})
	if r.Method == http.MethodPost {
		// GET opens a long-lived server stream, so only POSTs get a timeout.
		ctx, cancel = context.WithTimeout(ctx, srv.Timeout.Duration)
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	} else if r.Method != http.MethodGet && r.Method != http.MethodDelete {
		rd = r.Body
	}
	u := srv.URL
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	// The upstream URL comes from operator config, never from the client.
	out, err := http.NewRequestWithContext(ctx, r.Method, u, rd) //nolint:gosec // G704: see above
	if err != nil {
		cancel()
		return nil, err
	}
	out.Header = outboundHeaders(r.Header)
	if v := envHeader(srv.AuthHeaderEnv); v != "" {
		out.Header.Set("Authorization", v)
	}
	c.rc.Propagate(out.Header)
	resp, err := s.client.Do(out) //nolint:gosec // G704: URL from operator config
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

// cancelOnClose releases a request context when the body is closed.
type cancelOnClose struct {
	io.ReadCloser
	cancel context.CancelFunc
}

func (b cancelOnClose) Close() error {
	err := b.ReadCloser.Close()
	b.cancel()
	return err
}

func isSSE(ctype string) bool { return strings.HasPrefix(strings.ToLower(ctype), "text/event-stream") }

// rpcResponse extracts the JSON-RPC response for id from a JSON or SSE body.
func rpcResponse(ctype string, b []byte, id json.RawMessage) []byte {
	if !isSSE(ctype) {
		return bytes.TrimSpace(b)
	}
	var found []byte
	mapSSEData(b, func(data []byte) []byte {
		var m struct {
			ID     json.RawMessage `json:"id"`
			Result json.RawMessage `json:"result"`
			Error  json.RawMessage `json:"error"`
		}
		if json.Unmarshal(data, &m) == nil && sameID(m.ID, id) && (m.Result != nil || m.Error != nil) {
			found = append([]byte(nil), data...)
		}
		return data
	})
	return found
}

func sameID(a, b json.RawMessage) bool {
	var x, y any
	if json.Unmarshal(a, &x) != nil || json.Unmarshal(b, &y) != nil {
		return false
	}
	xb, _ := json.Marshal(x)
	yb, _ := json.Marshal(y)
	return bytes.Equal(xb, yb)
}

// toolFailed reports a JSON-RPC error or an MCP tool result with isError.
func toolFailed(msg []byte) bool {
	if msg == nil {
		return true
	}
	var m struct {
		Error  json.RawMessage `json:"error"`
		Result struct {
			IsError bool `json:"isError"`
		} `json:"result"`
	}
	if json.Unmarshal(msg, &m) != nil {
		return true
	}
	return m.Error != nil || m.Result.IsError
}

// withID rewrites the id of a JSON-RPC message.
func withID(msg []byte, id json.RawMessage) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(msg, &m) != nil {
		return msg
	}
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	m["id"] = id
	out, _ := json.Marshal(m)
	return out
}

// mapSSEData applies fn to the payload of every single-line "data:" field.
func mapSSEData(b []byte, fn func([]byte) []byte) []byte {
	lines := bytes.SplitAfter(b, []byte("\n"))
	var out bytes.Buffer
	for _, line := range lines {
		content := bytes.TrimRight(line, "\r\n")
		data, ok := bytes.CutPrefix(content, []byte("data:"))
		if !ok {
			out.Write(line)
			continue
		}
		data = bytes.TrimSpace(data)
		out.WriteString("data: ")
		out.Write(fn(data))
		out.Write(line[len(content):])
	}
	return out.Bytes()
}

// filterTools removes tools the agent is denied, and tools whose definition
// does not match its pin, from a tools/list result. Every listed definition
// is recorded in pins, and onMismatch is called for each untrusted one. It
// fails open on unexpected shapes: tools/call is enforced regardless.
// hiding says which reasons hide a tool; audit-only areas hide nothing.
type hiding struct{ policy, pins bool }

func filterTools(a *config.Agent, server string, pins *toolpin.Set, hide hiding, msg []byte,
	onMismatch func(name, hash string, st toolpin.Status)) []byte {
	var m map[string]json.RawMessage
	if json.Unmarshal(msg, &m) != nil || m["result"] == nil {
		return msg
	}
	var res map[string]json.RawMessage
	if json.Unmarshal(m["result"], &res) != nil {
		return msg
	}
	var tools []map[string]json.RawMessage
	if json.Unmarshal(res["tools"], &tools) != nil {
		return msg
	}
	kept := tools[:0]
	for _, t := range tools {
		var name string
		_ = json.Unmarshal(t["name"], &name)
		def, _ := json.Marshal(t)
		hash, err := toolpin.Hash(def)
		if err != nil {
			continue
		}
		if st := pins.Observe(name, hash); st != toolpin.Trusted {
			onMismatch(name, hash, st)
			if hide.pins {
				continue
			}
		}
		if !hide.policy || policy.Tool(a, server+"/"+name) != policy.Deny {
			kept = append(kept, t)
		}
	}
	res["tools"], _ = json.Marshal(kept)
	m["result"], _ = json.Marshal(res)
	out, err := json.Marshal(m)
	if err != nil {
		return msg
	}
	return out
}

// rpcID returns id, or JSON null for a notification, so it is never nil.
func rpcID(id json.RawMessage) json.RawMessage {
	if len(id) == 0 {
		return json.RawMessage("null")
	}
	return id
}
