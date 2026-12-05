// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/policy"
	"agentgw/internal/runctx"
)

// a2aGoverned are the A2A methods that start work on the peer. Polling and
// cancellation (tasks/get, tasks/cancel, ...) are forwarded but not counted
// as steps, so polling does not trip loop detection.
var a2aGoverned = map[string]bool{"message/send": true, "message/stream": true}

// handleA2A proxies a call to a peer agent. Governed calls admit the peer
// into the caller's run one level deeper, so the peer's own LLM and tool
// calls through the gateway share the run's budget and audit trail.
func (s *Server) handleA2A(w http.ResponseWriter, r *http.Request) {
	c := s.identify(w, r)
	if c == nil {
		return
	}
	name := r.PathValue("peer")
	peer, ok := s.peers[name]
	if !ok {
		httpError(w, http.StatusNotFound, "unknown_peer", "unknown A2A peer "+strconv.Quote(name))
		return
	}
	if !s.authz.Enabled() && !policy.Peer(c.agent, name) &&
		s.deny(w, c, "policy", ledger.Event{Type: ledger.PolicyDeny, Target: name, Reason: "a2a peer not allowed"}) {
		httpError(w, http.StatusForbidden, "policy_denied", "agent "+c.agent.ID+" may not delegate to "+name)
		return
	}

	var body []byte
	var req rpcRequest
	governed := false
	if r.Method == http.MethodPost {
		var err error
		if body, err = readBody(r); err != nil {
			httpError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		if err := json.Unmarshal(body, &req); err != nil && s.authz.Enabled() {
			httpError(w, http.StatusBadRequest, "invalid_request", "body is not a valid JSON-RPC message")
			return
		}
		if req.Method != "" && a2aGoverned[req.Method] {
			governed = true
		}
	}
	if s.authz.Enabled() {
		method := req.Method
		if method == "" {
			method = "http:" + r.Method
		}
		decision, err := s.authorizeA2A(r.Context(), c, name, method, req.Params)
		if err != nil {
			s.record(c, ledger.Event{Type: ledger.AuthorizationDeny, Target: name,
				Reason: "authorization policy evaluation failed", PolicyVersion: decision.policyVersion})
			s.log.Error("authorization policy evaluation failed", "err", err, "target", name, "run_id", c.rc.RunID)
			httpError(w, http.StatusServiceUnavailable, "authorization_unavailable", "authorization policy could not be evaluated")
			return
		}
		if !decision.allowed {
			s.record(c, ledger.Event{Type: ledger.AuthorizationDeny, Target: name,
				DecisionID: decision.decisionID, PolicyVersion: decision.policyVersion, Reason: decision.reason,
				Detail: map[string]any{"authorities": decision.authorities, "method": method}})
			if r.Method == http.MethodPost {
				rpcError(w, req.ID, rpcPolicyDenied, "authorization denied: "+decision.reason, nil)
			} else {
				httpError(w, http.StatusForbidden, "authorization_denied", "authorization denied")
			}
			return
		}
		if err := s.recordChecked(c, ledger.Event{Type: ledger.AuthorizationAllow, Target: name,
			DecisionID: decision.decisionID, PolicyVersion: decision.policyVersion,
			Detail: map[string]any{"authorities": decision.authorities, "method": method}}); err != nil {
			httpError(w, http.StatusServiceUnavailable, "audit_unavailable", "authorization decision could not be recorded")
			return
		}
	}

	depth := c.depth + 1
	step := 0
	fp := ""
	if governed {
		if s.overQuota(w, c, name, "closed", rpcID(req.ID)) {
			return
		}
		lim, err := s.gov.Limits(c.rc.RunID)
		if errors.Is(err, governor.ErrStateUnavailable) {
			httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
			return
		}
		if err != nil {
			rpcError(w, req.ID, -32603, err.Error(), nil)
			return
		}
		if lim.MaxDelegationDepth > 0 && depth > lim.MaxDelegationDepth {
			s.record(c, ledger.Event{Type: ledger.PolicyDeny, Target: name, Reason: "delegation depth limit",
				Detail: map[string]any{"depth": depth, "max": lim.MaxDelegationDepth}})
			rpcError(w, req.ID, rpcPolicyDenied, "delegation depth limit exceeded", map[string]any{"depth": depth})
			return
		}
		fp = governor.Fingerprint("a2a", name, req.Method, req.Params)
		var warn string
		step, warn, err = s.gov.Begin(c.rc.RunID, governor.A2A, fp)
		if err != nil {
			if errors.Is(err, governor.ErrStateUnavailable) {
				httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
				return
			}
			if s.halted(c, err, name) {
				rpcError(w, req.ID, rpcRunHalted, err.Error(), map[string]any{"run_id": c.rc.RunID})
			} else {
				rpcError(w, req.ID, -32603, err.Error(), nil)
			}
			return
		}
		w.Header().Set(HeaderStep, strconv.Itoa(step))
		if warn != "" {
			w.Header().Set(HeaderWarning, warn)
			s.record(c, ledger.Event{Type: ledger.LoopWarn, Step: step, Target: name, Reason: warn})
		}
		if err := s.gov.Delegate(c.rc.RunID, c.rc.AgentID, name, depth); err != nil {
			switch {
			case errors.Is(err, governor.ErrStateUnavailable):
				httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
			case errors.Is(err, governor.ErrDelegationCycle) ||
				errors.Is(err, governor.ErrDelegationConflict) ||
				errors.Is(err, governor.ErrDelegationLineage) ||
				errors.Is(err, governor.ErrTenantMismatch):
				s.record(c, ledger.Event{Type: ledger.PolicyDeny, Target: name, Reason: err.Error()})
				rpcError(w, req.ID, rpcPolicyDenied, err.Error(), nil)
			default:
				rpcError(w, req.ID, -32603, err.Error(), nil)
			}
			return
		}
	}

	// Host and scheme come from operator config. The client controls only
	// the path suffix, which may not climb out of the peer's base path.
	u := strings.TrimRight(peer.URL, "/")
	if rest := r.PathValue("rest"); rest != "" {
		for _, seg := range strings.Split(rest, "/") {
			if seg == ".." || seg == "." {
				httpError(w, http.StatusBadRequest, "invalid_path", "path traversal is not allowed")
				return
			}
		}
		u += "/" + (&url.URL{Path: rest}).EscapedPath()
	}
	if r.URL.RawQuery != "" {
		u += "?" + r.URL.RawQuery
	}
	var rd io.Reader
	if body != nil {
		rd = bytes.NewReader(body)
	}
	out, err := http.NewRequestWithContext(r.Context(), r.Method, u, rd) //nolint:gosec // G704: host from config, path checked above
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	out.Header = outboundHeaders(r.Header)
	if v := envHeader(peer.AuthHeaderEnv); v != "" {
		out.Header.Set("Authorization", v)
	}
	c.rc.Propagate(out.Header)
	out.Header.Set(runctx.HeaderDepth, strconv.Itoa(depth))
	out.Header.Set(runctx.HeaderParentAgent, c.agent.ID)

	start := time.Now()
	resp, err := s.client.Do(out) //nolint:gosec // G704: host from config, path checked above
	if err != nil {
		if governed {
			s.record(c, ledger.Event{Type: ledger.A2ACall, Step: step, Target: name, Fingerprint: fp,
				LatencyMS: time.Since(start).Milliseconds(), Status: "error", Reason: err.Error()})
			s.complete(c, governor.Usage{}, true)
		}
		rpcError(w, req.ID, rpcUpstreamError, "peer agent unreachable", nil)
		return
	}
	defer resp.Body.Close()
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_ = stream(w, resp.Body)
	if governed {
		s.record(c, ledger.Event{Type: ledger.A2ACall, Step: step, Target: name, Fingerprint: fp,
			LatencyMS: time.Since(start).Milliseconds(), Status: strconv.Itoa(resp.StatusCode),
			Detail: map[string]any{"method": req.Method, "depth": depth}})
		s.complete(c, governor.Usage{}, resp.StatusCode >= 400)
	}
}
