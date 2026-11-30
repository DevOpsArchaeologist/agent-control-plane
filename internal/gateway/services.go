// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/policy"
	"agentgw/internal/retry"
)

// handleService governs a call to a non-chat inference service, such as an
// NVIDIA NIM for OCR (/v1/ocr), document parsing (/v1/parse, multipart),
// page and table detection, embeddings or reranking. The request body is
// forwarded unchanged; the call counts toward the run's steps, budget and
// loop detection, and is recorded in the ledger.
func (s *Server) handleService(w http.ResponseWriter, r *http.Request) {
	c := s.identify(w, r)
	if c == nil {
		return
	}
	name := r.PathValue("name")
	svc, ok := s.cfg.Service(name)
	if !ok {
		httpError(w, http.StatusNotFound, "unknown_service", "unknown service "+strconv.Quote(name))
		return
	}
	path := "/" + r.PathValue("path")
	if !cleanPath(path) {
		httpError(w, http.StatusBadRequest, "invalid_path", "path traversal is not allowed")
		return
	}
	if !policy.Service(c.agent, name) &&
		s.deny(w, c, "policy", ledger.Event{Type: ledger.PolicyDeny, Target: name, Reason: "service not allowed"}) {
		httpError(w, http.StatusForbidden, "policy_denied", "agent "+c.agent.ID+" may not use service "+name)
		return
	}
	if !policy.Match(svc.Paths, path) &&
		s.deny(w, c, "policy", ledger.Event{Type: ledger.PolicyDeny, Target: name, Reason: "path not allowed", Detail: map[string]any{"path": path}}) {
		httpError(w, http.StatusForbidden, "policy_denied", "path "+path+" is not allowed on service "+name)
		return
	}
	body, err := readBody(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	sum := sha256.Sum256(body)
	fp := governor.Fingerprint("service", name, path, hex.EncodeToString(sum[:]))
	if s.overQuota(w, c, name, svc.OnStateUnavailable, nil) {
		return
	}
	step, warn := 0, ""
	if !c.failedOpen {
		step, warn, err = s.gov.Begin(c.rc.RunID, governor.Service, fp)
		if errors.Is(err, governor.ErrStateUnavailable) {
			if !s.stateUnavailable(w, c, name, svc.OnStateUnavailable, "shared run state") {
				return
			}
			step, warn, err = 0, "", nil
		}
	}
	if err != nil {
		if s.halted(c, err, name) {
			httpError(w, http.StatusTooManyRequests, "run_halted", err.Error())
		} else {
			httpError(w, http.StatusInternalServerError, "governor_error", err.Error())
		}
		return
	}
	w.Header().Set(HeaderStep, strconv.Itoa(step))
	if warn != "" {
		w.Header().Set(HeaderWarning, warn)
		s.record(c, ledger.Event{Type: ledger.LoopWarn, Step: step, Target: name, Reason: warn})
	}

	start := time.Now()
	round := -1
	served := s.retryRounds(r.Context(), retryPolicy(svc.Retry), func() (bool, int, time.Duration) {
		round++
		status, after := -1, time.Duration(0) // -1: no backends, nothing to retry
		for _, backend := range s.rt.ServiceCandidates(name, c.rc.RunID) {
			resp, err := s.serviceUpstream(r, c, svc, backend+path, body)
			if err != nil || resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
				status, after = 0, 0
				if resp != nil {
					status = resp.StatusCode
					after = retry.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
					_ = resp.Body.Close()
				}
				s.rt.MarkServiceDown(name, backend)
				continue
			}
			out, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResp))
			_ = resp.Body.Close()
			copyResponseHeaders(w.Header(), resp.Header)
			w.WriteHeader(resp.StatusCode)
			_, _ = w.Write(out)

			var parsed struct {
				Usage usage `json:"usage"`
			}
			_ = json.Unmarshal(out, &parsed)
			failed := resp.StatusCode >= 400
			usd := 0.0
			if !failed {
				usd = svc.PricePerCall
			}
			s.record(c, ledger.Event{Type: ledger.ServiceCall, Step: step, Target: name, Backend: backend,
				Fingerprint: fp, TokensIn: parsed.Usage.PromptTokens, CostUSD: usd,
				LatencyMS: time.Since(start).Milliseconds(), Status: strconv.Itoa(resp.StatusCode),
				Detail: serviceDetail(path, body, round)})
			s.complete(c, governor.Usage{TokensIn: parsed.Usage.PromptTokens, CostUSD: usd}, failed)
			return true, 0, 0
		}
		return false, status, after
	})
	if served {
		return
	}
	s.record(c, ledger.Event{Type: ledger.ServiceCall, Step: step, Target: name, Fingerprint: fp,
		LatencyMS: time.Since(start).Milliseconds(), Status: "error", Reason: "all backends failed",
		Detail: serviceDetail(path, body, round)})
	s.complete(c, governor.Usage{}, true)
	httpError(w, http.StatusBadGateway, "upstream_unavailable", "all backends for service "+name+" failed")
}

func serviceDetail(path string, body []byte, retries int) map[string]any {
	d := map[string]any{"path": path, "bytes_in": len(body)}
	if retries > 0 {
		d["retries"] = retries
	}
	return d
}

// serviceUpstream forwards the body unchanged with the client's content
// type (multipart boundaries included). The agent's credentials are
// replaced by the service's own key, if one is configured.
func (s *Server) serviceUpstream(r *http.Request, c *call, svc *config.Service, url string, body []byte) (*http.Response, error) {
	ctx, cancel := context.WithTimeout(r.Context(), svc.Timeout.Duration)
	if r.URL.RawQuery != "" {
		url += "?" + r.URL.RawQuery
	}
	// The host is operator config; the path passed cleanPath and the
	// service's allow-list.
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body)) //nolint:gosec // G704: see above
	if err != nil {
		cancel()
		return nil, err
	}
	out.Header = outboundHeaders(r.Header)
	if key := envHeader(svc.APIKeyEnv); key != "" {
		out.Header.Set("Authorization", "Bearer "+key)
	}
	c.rc.Propagate(out.Header)
	resp, err := s.client.Do(out) //nolint:gosec // G704: service URL comes from operator config; the path is allow-listed
	if err != nil {
		cancel()
		return nil, err
	}
	resp.Body = cancelOnClose{resp.Body, cancel}
	return resp, nil
}

// cleanPath rejects "." and ".." segments, so a request cannot climb out of
// the paths a service allows.
func cleanPath(p string) bool {
	for _, seg := range strings.Split(p, "/") {
		if seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
