// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"agentgw/internal/cache"
	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/guardrails"
	"agentgw/internal/ledger"
	"agentgw/internal/policy"
	"agentgw/internal/retry"
)

// HeaderContextTrimmed reports how many messages the gateway removed to fit
// the model's context window.
const HeaderContextTrimmed = "X-Agent-Context-Trimmed"

type usage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	// Parts of PromptTokens written to or read from a prompt cache.
	CacheWriteTokens int64 `json:"-"`
	CacheReadTokens  int64 `json:"-"`
}

// cost prices a call. Cached prompt tokens use the cache prices, which
// default to 1.25x input for writes and 0.1x input for reads.
func cost(m config.Model, u usage) float64 {
	uncached := u.PromptTokens - u.CacheWriteTokens - u.CacheReadTokens
	usd := float64(uncached)*m.PriceInputPerM/1e6 + float64(u.CompletionTokens)*m.PriceOutputPerM/1e6
	if u.CacheWriteTokens > 0 || u.CacheReadTokens > 0 {
		write, read := m.PriceCacheWritePerM, m.PriceCacheReadPerM
		if write == 0 {
			write = 1.25 * m.PriceInputPerM
		}
		if read == 0 {
			read = 0.1 * m.PriceInputPerM
		}
		usd += float64(u.CacheWriteTokens)*write/1e6 + float64(u.CacheReadTokens)*read/1e6
	}
	return usd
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
	// routedFrom is the routed model name the agent asked for, and target
	// the model the run was routed to; both empty without routing.
	routedFrom, target string
	// cacheRead and cacheWrite follow the client's Cache-Control.
	cacheRead, cacheWrite bool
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
	if !policy.Model(c.agent, name) &&
		s.deny(w, c, "policy", ledger.Event{Type: ledger.PolicyDeny, Target: name, Reason: "model not allowed"}) {
		httpError(w, http.StatusForbidden, "policy_denied", "agent may not use model "+name)
		return
	}

	if v := s.guard(r.Context(), w, c, guardrails.LLMInput, 0, name, func() string { return guardrails.ChatInputText(req) }); v != nil {
		httpError(w, http.StatusBadRequest, "guardrail_denied", guardrailMessage(v))
		return
	}
	if s.overQuota(w, c, name, m.OnStateUnavailable, nil) {
		return
	}
	fp := governor.Fingerprint("llm", name, req["messages"], req["tools"])
	step, warn := 0, ""
	if !c.failedOpen {
		step, warn, err = s.gov.Begin(c.rc.RunID, governor.LLM, fp)
		if errors.Is(err, governor.ErrStateUnavailable) {
			if !s.stateUnavailable(w, c, name, m.OnStateUnavailable, "shared run state") {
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

	streaming, _ := req["stream"].(bool)
	cacheCtl := strings.ToLower(r.Header.Get("Cache-Control"))
	cc := &chatCall{call: c, raw: raw, requested: name, fp: fp, step: step, streaming: streaming, start: time.Now(),
		cacheRead:  !strings.Contains(cacheCtl, "no-cache") && !strings.Contains(cacheCtl, "no-store"),
		cacheWrite: !strings.Contains(cacheCtl, "no-store")}
	if target, routed := s.rt.Pick(name, c.rc.RunID); routed {
		m, _ = s.rt.Model(target)
		cc.routedFrom, cc.target = name, target
	}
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

	key := ""
	if ch := s.caches[mm.Name]; ch != nil && !cc.streaming {
		key = cache.Key([]byte(cc.agent.ID), []byte(mm.Name), body)
		if cached, ok := ch.Get(key); ok && cc.cacheRead {
			s.serveCached(w, cc, mm, cached)
			return served, est
		}
		w.Header().Set(HeaderCache, "miss")
	}

	out, round := unavailable, -1
	s.retryRounds(ctx, retryPolicy(mm.Retry), func() (bool, int, time.Duration) {
		round++
		status, after := -1, time.Duration(0) // -1: no backends, nothing to retry
		for _, backend := range s.rt.Candidates(mm.Name, cc.rc.RunID) {
			res := s.tryChat(w, ctx, cc, mm, backend, body)
			if res.overflow {
				// Trim once using the limit the backend reported, then give up
				// on this model.
				if trimmed || mm.ContextOverflow == "fallback" || res.limit == 0 ||
					!s.fitContext(ctx, cc, mm, req, res.limit, est) {
					out = overflow
					return true, 0, 0
				}
				trimmed = true
				body, _ = json.Marshal(req)
				if res = s.tryChat(w, ctx, cc, mm, backend, body); res.overflow {
					out = overflow
					return true, 0, 0
				}
			}
			if !res.done {
				s.rt.MarkDown(mm.Name, backend)
				status, after = res.status, res.retryAfter
				continue
			}
			usd := cost(mm, res.usage)
			detail := cc.detail(mm.Name, round, false)
			if extra := callDetail(res); len(extra) > 0 {
				if detail == nil {
					detail = map[string]any{}
				}
				maps.Copy(detail, extra)
			}
			s.record(cc.call, ledger.Event{
				Type: ledger.LLMCall, Step: cc.step, Target: mm.Name, Backend: backend, Fingerprint: cc.fp,
				TokensIn: res.usage.PromptTokens, TokensOut: res.usage.CompletionTokens, CostUSD: usd,
				LatencyMS: time.Since(cc.start).Milliseconds(), Status: strconv.Itoa(res.status),
				Detail: detail,
			})
			s.complete(cc.call, governor.Usage{
				TokensIn: res.usage.PromptTokens, TokensOut: res.usage.CompletionTokens, CostUSD: usd,
			}, res.status >= 400)
			if key != "" && cc.cacheWrite && res.status == http.StatusOK && res.body != nil {
				s.caches[mm.Name].Put(key, res.body)
			}
			out = served
			return true, 0, 0
		}
		return false, status, after
	})
	return out, est
}

// serveCached answers from the response cache. The call still counts as a
// step, so loop detection sees it, but it costs nothing.
func (s *Server) serveCached(w http.ResponseWriter, cc *chatCall, mm config.Model, body []byte) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set(HeaderCache, "hit")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(body)
	s.record(cc.call, ledger.Event{Type: ledger.LLMCall, Step: cc.step, Target: mm.Name, Backend: "cache",
		Fingerprint: cc.fp, LatencyMS: time.Since(cc.start).Milliseconds(), Status: "200",
		Detail: cc.detail(mm.Name, 0, true)})
	s.complete(cc.call, governor.Usage{}, false)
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

// detail describes how a call was served: the route, any fallback, the
// number of retries and a cache hit.
func (cc *chatCall) detail(served string, retries int, cacheHit bool) map[string]any {
	d := map[string]any{}
	switch {
	case cc.routedFrom != "":
		d["routed_from"] = cc.routedFrom
		if served != cc.target {
			d["fallback_from"] = cc.target
		}
	case served != cc.requested:
		d["fallback_from"] = cc.requested
	}
	if retries > 0 {
		d["retries"] = retries
	}
	if cacheHit {
		d["cache"] = "hit"
	}
	if len(d) == 0 {
		return nil
	}
	return d
}

// callDetail is what a model call adds to its ledger event: request fields
// the backend's API could not take, and prompt cache use.
func callDetail(res chatResult) map[string]any {
	d := map[string]any{}
	if len(res.dropped) > 0 {
		d["dropped_params"] = res.dropped
	}
	if res.usage.CacheReadTokens > 0 || res.usage.CacheWriteTokens > 0 {
		d["cache_read_tokens"] = res.usage.CacheReadTokens
		d["cache_write_tokens"] = res.usage.CacheWriteTokens
	}
	return d
}

// complete reports usage to the governor and records a halt if a budget
// was crossed.
func (s *Server) complete(c *call, u governor.Usage, failed bool) {
	if c.failedOpen {
		return // shared state is down; the ledger still has the call
	}
	tokens := u.TokensIn + u.TokensOut
	changes, err := s.quotas.AddUsage(c.rc.AgentID, c.rc.UserID, tokens, u.CostUSD)
	if err != nil {
		s.log.Error("record quota usage", "err", err, "run_id", c.rc.RunID)
	}
	if err := s.limits.Add(c.rc.AgentID, c.rc.UserID, tokens); err != nil {
		s.log.Error("record rate limit usage", "err", err, "run_id", c.rc.RunID)
	}
	reason, err := s.gov.Complete(c.rc.RunID, u, failed)
	if err != nil {
		s.log.Error("complete run usage", "err", err, "run_id", c.rc.RunID)
	}
	if reason != "" {
		s.record(c, ledger.Event{Type: ledger.GovernorHalt, Reason: reason})
	}
	s.alert(c, u, changes)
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
	// retryAfter is the backend's Retry-After on a 429 or 5xx.
	retryAfter time.Duration
	// body is the full non-streaming response that was relayed, if any.
	body []byte
	// dropped lists request fields the backend's API cannot take.
	dropped []string
}

// tryChat sends the request to one backend. Unless done is set, nothing
// was written to the client and the caller may retry elsewhere.
func (s *Server) tryChat(w http.ResponseWriter, ctx context.Context, cc *chatCall, m config.Model,
	backend string, body []byte) chatResult {
	ctx, cancel := context.WithTimeout(ctx, m.Timeout.Duration)
	defer cancel()
	body, dropped, err := toNative(m, body)
	if err != nil {
		msg := "the request cannot be translated for this model's API"
		var ue *unsupportedError
		if errors.As(err, &ue) {
			msg = ue.msg
		}
		httpError(w, http.StatusBadRequest, "invalid_request", msg)
		return chatResult{done: true, status: http.StatusBadRequest}
	}
	if len(dropped) > 0 {
		w.Header().Set(HeaderDroppedParams, strings.Join(dropped, ","))
	}
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, modelURL(m, backend, cc.streaming), bytes.NewReader(body))
	if err != nil {
		return chatResult{}
	}
	out.Header.Set("Content-Type", "application/json")
	if cc.streaming {
		out.Header.Set("Accept", "text/event-stream")
	}
	setModelHeaders(out.Header, m, cc.rc)
	if err := s.signModelRequest(ctx, out, m, backend, body); err != nil {
		s.log.Error("AWS credentials unavailable", "model", m.Name, "err", err)
		httpError(w, http.StatusServiceUnavailable, "credentials_unavailable", "AWS credentials for model "+m.Name+" are not available")
		return chatResult{done: true, status: http.StatusServiceUnavailable}
	}

	userID := ""
	if cc.rc.UserVerified {
		userID = cc.rc.UserID
	}
	endActivity := s.activity.Start(m.Name, backendLabel(backend), userID)
	defer endActivity()

	resp, err := s.client.Do(out)
	if err != nil {
		s.log.Warn("backend error", "model", m.Name, "backend", backend, "err", err)
		return chatResult{}
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		s.log.Warn("backend status", "model", m.Name, "backend", backend, "status", resp.StatusCode)
		return chatResult{status: resp.StatusCode, retryAfter: retry.ParseRetryAfter(resp.Header.Get("Retry-After"), time.Now())}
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
	if cc.streaming {
		copyResponseHeaders(w.Header(), resp.Header)
		var u usage
		switch m.API {
		case "anthropic":
			w.WriteHeader(resp.StatusCode)
			u = relayAnthropicSSE(w, resp.Body)
		case "bedrock":
			// Bedrock streams AWS event-stream frames; the agent gets SSE.
			w.Header().Set("Content-Type", "text/event-stream")
			w.WriteHeader(resp.StatusCode)
			u = relayBedrockStream(w, resp.Body, upstreamName(m))
		default:
			w.WriteHeader(resp.StatusCode)
			u = relaySSE(w, resp.Body)
		}
		return chatResult{done: true, usage: u, status: resp.StatusCode, dropped: dropped}
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResp))
	var parsed struct {
		Usage usage
	}
	translated, u, err := fromNative(m, b)
	if err != nil {
		s.log.Warn("unreadable model response", "model", m.Name, "backend", backend, "err", err)
		httpError(w, http.StatusBadGateway, "upstream_invalid_response", "the model returned a response agentgw could not read")
		return chatResult{done: true, status: http.StatusBadGateway}
	}
	b, parsed.Usage = translated, u
	if m.API != "" && m.API != "openai" {
		resp.Header.Set("Content-Type", "application/json")
	}
	// Output checks need the whole response, so they run on non-streaming
	// calls only. A withheld response was still paid for.
	if v := s.guard(ctx, w, cc.call, guardrails.LLMOutput, cc.step, m.Name, func() string { return guardrails.ChatOutputText(b) }); v != nil {
		httpError(w, http.StatusBadRequest, "guardrail_denied", guardrailMessage(v))
		return chatResult{done: true, usage: parsed.Usage, status: http.StatusBadRequest}
	}
	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	_, _ = w.Write(b)
	return chatResult{done: true, usage: parsed.Usage, status: resp.StatusCode, body: b, dropped: dropped}
}

func backendLabel(backend string) string {
	u, err := url.Parse(backend)
	if err != nil || u.Host == "" {
		return "unknown"
	}
	return u.Host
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
