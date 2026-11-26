// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strconv"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/guardrails"
	"agentgw/internal/ledger"
	"agentgw/internal/policy"
	"agentgw/internal/runctx"
)

// HeaderContextTrimmed reports how many messages the gateway removed to fit
// the model's context window.
const HeaderContextTrimmed = "X-Agent-Context-Trimmed"

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
}

func cost(m config.Model, u usage) float64 {
	return float64(u.PromptTokens)*m.PriceInputPerM/1e6 + float64(u.CompletionTokens)*m.PriceOutputPerM/1e6
}

// handleModels lists the logical models the agent may use.
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	c := s.identify(w, r)
	if c == nil {
		return
	}
	data := []map[string]any{}
	for _, m := range s.cfg.Models {
		if policy.Model(c.agent, m.Name) {
			data = append(data, map[string]any{"id": m.Name, "object": "model", "owned_by": "agentgw"})
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"object": "list", "data": data})
}

// chatCall is one governed chat completion moving through the model chain.
type chatCall struct {
	*call
	raw       []byte
	requested string
	fp        string
	step      int
	streaming bool
	start     time.Time
	trimmed   int // messages removed for the model being tried
}

type outcome int

const (
	served      outcome = iota // a response was written to the client
	overflow                   // the prompt does not fit this model
	unavailable                // every backend failed
)

// handleChat proxies an OpenAI-compatible chat completion.
func (s *Server) handleChat(w http.ResponseWriter, r *http.Request) {
	c := s.identify(w, r)
	if c == nil {
		return
	}
	raw, err := readBody(r)
	if err != nil {
		httpError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	var req map[string]any
	if err := json.Unmarshal(raw, &req); err != nil {
		httpError(w, http.StatusBadRequest, "invalid_request", "body is not a JSON object")
		return
	}
	name, _ := req["model"].(string)
	m, ok := s.rt.Model(name)
	if !ok {
		httpError(w, http.StatusNotFound, "model_not_found", "unknown model "+strconv.Quote(name))
		return
	}
	if !policy.Model(c.agent, name) {
		s.record(c, ledger.Event{Type: ledger.PolicyDeny, Target: name, Reason: "model not allowed"})
		httpError(w, http.StatusForbidden, "policy_denied", "agent may not use model "+name)
		return
	}

	if s.overQuota(w, c, name, nil) {
		return
	}
	fp := governor.Fingerprint("llm", name, req["messages"], req["tools"])
	step, warn, err := s.gov.Begin(c.rc.RunID, governor.LLM, fp)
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

	streaming, _ := req["stream"].(bool)
	cc := &chatCall{call: c, raw: raw, requested: name, fp: fp, step: step, streaming: streaming, start: time.Now()}
	overflowed, est := false, 0
	for _, mm := range s.modelChain(m) {
		out, e := s.chatModel(w, r.Context(), cc, mm)
		switch out {
		case served:
			return
		case overflow:
			overflowed, est = true, e
		case unavailable:
		}
	}

	latency := time.Since(cc.start).Milliseconds()
	if overflowed {
		// The agent can fix this by compacting its history, so it does not
		// count toward the consecutive-error limit that halts a run.
		s.record(c, ledger.Event{Type: ledger.ContextOverflow, Step: step, Target: name, Fingerprint: fp,
			LatencyMS: latency, Status: "400", Detail: map[string]any{"estimated_tokens": est}})
		s.complete(c, governor.Usage{}, false)
		contextError(w, est)
		return
	}
	s.record(c, ledger.Event{Type: ledger.LLMCall, Step: step, Target: name, Fingerprint: fp,
		LatencyMS: latency, Status: "error", Reason: "all backends failed"})
	s.complete(c, governor.Usage{}, true)
	httpError(w, http.StatusBadGateway, "upstream_unavailable", "all backends for "+name+" failed")
}

// chatModel tries one model of the chain across its backends.
func (s *Server) chatModel(w http.ResponseWriter, ctx context.Context, cc *chatCall, mm config.Model) (outcome, int) {
	cc.trimmed = 0
	req := s.buildRequest(cc, mm)
	est := estimateTokens(req)
	trimmed := false
	if mm.ContextWindow > 0 && est > promptBudget(mm.ContextWindow, req) {
		if !s.fitContext(ctx, cc, mm, req, mm.ContextWindow, est) {
			return overflow, est
		}
		trimmed = true
	}
	s.redact(cc, mm, req)
	body, _ := json.Marshal(req)

	for _, backend := range s.rt.Candidates(mm.Name, cc.rc.RunID) {
		res := s.tryChat(w, ctx, cc, mm, backend, body)
		if res.overflow {
			// Trim once using the limit the backend reported, then give up
			// on this model.
			if trimmed || mm.ContextOverflow == "fallback" || res.limit == 0 ||
				!s.fitContext(ctx, cc, mm, req, res.limit, est) {
				return overflow, est
			}
			trimmed = true
			body, _ = json.Marshal(req)
			if res = s.tryChat(w, ctx, cc, mm, backend, body); res.overflow {
				return overflow, est
			}
		}
		if !res.done {
			s.rt.MarkDown(mm.Name, backend)
			continue
		}
		usd := cost(mm, res.usage)
		s.record(cc.call, ledger.Event{
			Type: ledger.LLMCall, Step: cc.step, Target: mm.Name, Backend: backend, Fingerprint: cc.fp,
			TokensIn: res.usage.PromptTokens, TokensOut: res.usage.CompletionTokens, CostUSD: usd,
			LatencyMS: time.Since(cc.start).Milliseconds(), Status: strconv.Itoa(res.status),
			Detail: fallbackDetail(cc.requested, mm.Name),
		})
		s.complete(cc.call, governor.Usage{
			TokensIn: res.usage.PromptTokens, TokensOut: res.usage.CompletionTokens, CostUSD: usd,
		}, res.status >= 400)
		return served, est
	}
	return unavailable, est
}

// buildRequest decodes a fresh copy of the client body for one model.
func (s *Server) buildRequest(cc *chatCall, mm config.Model) map[string]any {
	var req map[string]any
	_ = json.Unmarshal(cc.raw, &req) // validated by handleChat
	if mm.UpstreamModel != "" {
		req["model"] = mm.UpstreamModel
	} else {
		req["model"] = mm.Name
	}
	if cc.streaming {
		so, _ := req["stream_options"].(map[string]any)
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		req["stream_options"] = so
	}
	return req
}

// fitContext makes req fit window when the model allows it: by summarizing
// the oldest turns ("summarize", falling back to trimming if the summarizer
// fails) or by trimming them ("trim").
func (s *Server) fitContext(ctx context.Context, cc *chatCall, mm config.Model, req map[string]any, window, est int) bool {
	budget := promptBudget(window, req)
	switch mm.ContextOverflow {
	case "summarize":
		if s.summarizeToFit(ctx, cc, mm, req, budget, window, est) {
			return true
		}
	case "trim":
	default:
		return false
	}
	removed, ok := trimToFit(req, budget)
	if !ok {
		return false
	}
	if removed > 0 {
		cc.trimmed = removed
		s.record(cc.call, ledger.Event{Type: ledger.ContextTrimmed, Step: cc.step, Target: mm.Name,
			Detail: map[string]any{
				"removed_messages": removed, "estimated_tokens_before": est,
				"estimated_tokens_after": estimateTokens(req), "context_window": window,
			}})
	}
	return true
}

func (s *Server) redact(cc *chatCall, mm config.Model, req map[string]any) {
	if !mm.External || !s.cfg.Guardrails.RedactPII {
		return
	}
	if n := guardrails.RedactChat(req); n > 0 {
		s.record(cc.call, ledger.Event{Type: ledger.PIIRedacted, Step: cc.step, Target: mm.Name,
			Detail: map[string]any{"replacements": n}})
	}
}

func fallbackDetail(requested, served string) map[string]any {
	if requested == served {
		return nil
	}
	return map[string]any{"fallback_from": requested}
}

// complete reports usage to the governor and records a halt if a budget
// was crossed.
func (s *Server) complete(c *call, u governor.Usage, failed bool) {
	s.quotas.Add(c.rc.AgentID, c.rc.UserID, u.TokensIn+u.TokensOut, u.CostUSD)
	if reason := s.gov.Complete(c.rc.RunID, u, failed); reason != "" {
		s.record(c, ledger.Event{Type: ledger.GovernorHalt, Reason: reason})
	}
}

// modelChain returns m followed by its fallbacks, without cycles.
func (s *Server) modelChain(m config.Model) []config.Model {
	chain := []config.Model{m}
	seen := map[string]bool{m.Name: true}
	for cur := m; cur.Fallback != "" && !seen[cur.Fallback]; {
		next, ok := s.rt.Model(cur.Fallback)
		if !ok {
			break
		}
		seen[next.Name] = true
		chain = append(chain, next)
		cur = next
	}
	return chain
}

type chatResult struct {
	done     bool // a response was written to the client
	overflow bool // the backend rejected the prompt as too long
	limit    int  // the context limit the backend reported, if any
	usage    usage
	status   int
}

// tryChat sends the request to one backend. Unless done is set, nothing
// was written to the client and the caller may retry elsewhere.
func (s *Server) tryChat(w http.ResponseWriter, ctx context.Context, cc *chatCall, m config.Model,
	backend string, body []byte) chatResult {
	ctx, cancel := context.WithTimeout(ctx, m.Timeout.Duration)
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, backend+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return chatResult{}
	}
	out.Header.Set("Content-Type", "application/json")
	if cc.streaming {
		out.Header.Set("Accept", "text/event-stream")
	}
	if key := envHeader(m.APIKeyEnv); key != "" {
		out.Header.Set("Authorization", "Bearer "+key)
	}
	cc.rc.Propagate(out.Header)
	out.Header.Set(runctx.HeaderAgentID, cc.rc.AgentID)

	resp, err := s.client.Do(out)
	if err != nil {
		s.log.Warn("backend error", "model", m.Name, "backend", backend, "err", err)
		return chatResult{}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		s.log.Warn("backend status", "model", m.Name, "backend", backend, "status", resp.StatusCode)
		return chatResult{status: resp.StatusCode}
	}
	if resp.StatusCode >= 400 {
		b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
		if ok, limit := contextOverflow(resp.StatusCode, b); ok {
			return chatResult{overflow: true, limit: limit, status: resp.StatusCode}
		}
		copyResponseHeaders(w.Header(), resp.Header)
		w.WriteHeader(resp.StatusCode)
		_, _ = w.Write(b)
		return chatResult{done: true, status: resp.StatusCode}
	}

	if cc.trimmed > 0 {
		w.Header().Set(HeaderContextTrimmed, strconv.Itoa(cc.trimmed))
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if cc.streaming {
		return chatResult{done: true, usage: relaySSE(w, resp.Body), status: resp.StatusCode}
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResp))
	_, _ = w.Write(b)
	var parsed struct {
		Usage usage `json:"usage"`
	}
	_ = json.Unmarshal(b, &parsed)
	return chatResult{done: true, usage: parsed.Usage, status: resp.StatusCode}
}

// relaySSE streams server-sent events to the client and extracts the usage
// object that OpenAI-compatible servers send in the final chunk when
// stream_options.include_usage is set.
func relaySSE(w http.ResponseWriter, body io.Reader) usage {
	var u usage
	fl, _ := w.(http.Flusher)
	br := bufio.NewReaderSize(body, 64*1024)
	for {
		line, err := br.ReadBytes('\n')
		if len(line) > 0 {
			_, _ = w.Write(line)
			if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
				data = bytes.TrimSpace(data)
				if bytes.Contains(data, []byte(`"usage"`)) {
					var chunk struct {
						Usage *usage `json:"usage"`
					}
					if json.Unmarshal(data, &chunk) == nil && chunk.Usage != nil {
						u = *chunk.Usage
					}
				}
			}
			if fl != nil && len(bytes.TrimSpace(line)) == 0 {
				fl.Flush()
			}
		}
		if err != nil {
			if fl != nil {
				fl.Flush()
			}
			return u
		}
	}
}
