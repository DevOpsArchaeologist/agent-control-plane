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
	start := time.Now()
	for _, mm := range s.modelChain(m) {
		for _, backend := range s.rt.Candidates(mm.Name, c.rc.RunID) {
			done, u, status := s.tryChat(w, r.Context(), c, mm, backend, raw, streaming, step)
			if !done {
				s.rt.MarkDown(mm.Name, backend)
				continue
			}
			failed := status >= 400
			usd := cost(mm, u)
			s.record(c, ledger.Event{
				Type: ledger.LLMCall, Step: step, Target: mm.Name, Backend: backend, Fingerprint: fp,
				TokensIn: u.PromptTokens, TokensOut: u.CompletionTokens, CostUSD: usd,
				LatencyMS: time.Since(start).Milliseconds(), Status: strconv.Itoa(status),
				Detail: fallbackDetail(name, mm.Name),
			})
			s.complete(c, governor.Usage{TokensIn: u.PromptTokens, TokensOut: u.CompletionTokens, CostUSD: usd}, failed)
			return
		}
	}
	s.record(c, ledger.Event{Type: ledger.LLMCall, Step: step, Target: name, Fingerprint: fp,
		LatencyMS: time.Since(start).Milliseconds(), Status: "error", Reason: "all backends failed"})
	s.complete(c, governor.Usage{}, true)
	httpError(w, http.StatusBadGateway, "upstream_unavailable", "all backends for "+name+" failed")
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

// tryChat sends the request to one backend. done=false means the backend
// failed before anything was written to the client, so the caller may
// retry elsewhere.
func (s *Server) tryChat(w http.ResponseWriter, ctx context.Context, c *call, m config.Model,
	backend string, raw []byte, streaming bool, step int) (done bool, u usage, status int) {
	var req map[string]any
	_ = json.Unmarshal(raw, &req) // fresh copy per attempt; validated by caller
	if m.UpstreamModel != "" {
		req["model"] = m.UpstreamModel
	} else {
		req["model"] = m.Name
	}
	if streaming {
		so, _ := req["stream_options"].(map[string]any)
		if so == nil {
			so = map[string]any{}
		}
		so["include_usage"] = true
		req["stream_options"] = so
	}
	if m.External && s.cfg.Guardrails.RedactPII {
		if n := guardrails.RedactChat(req); n > 0 {
			s.record(c, ledger.Event{Type: ledger.PIIRedacted, Step: step, Target: m.Name,
				Detail: map[string]any{"replacements": n}})
		}
	}
	body, _ := json.Marshal(req)

	ctx, cancel := context.WithTimeout(ctx, m.Timeout.Duration)
	defer cancel()
	out, err := http.NewRequestWithContext(ctx, http.MethodPost, backend+"/chat/completions", bytes.NewReader(body))
	if err != nil {
		return false, u, 0
	}
	out.Header.Set("Content-Type", "application/json")
	if streaming {
		out.Header.Set("Accept", "text/event-stream")
	}
	if key := envHeader(m.APIKeyEnv); key != "" {
		out.Header.Set("Authorization", "Bearer "+key)
	}
	c.rc.Propagate(out.Header)
	out.Header.Set(runctx.HeaderAgentID, c.rc.AgentID)

	resp, err := s.client.Do(out)
	if err != nil {
		s.log.Warn("backend error", "model", m.Name, "backend", backend, "err", err)
		return false, u, 0
	}
	defer resp.Body.Close()
	if resp.StatusCode >= 500 || resp.StatusCode == http.StatusTooManyRequests {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
		s.log.Warn("backend status", "model", m.Name, "backend", backend, "status", resp.StatusCode)
		return false, u, resp.StatusCode
	}

	copyResponseHeaders(w.Header(), resp.Header)
	w.WriteHeader(resp.StatusCode)
	if streaming && resp.StatusCode == http.StatusOK {
		u = relaySSE(w, resp.Body)
		return true, u, resp.StatusCode
	}
	b, _ := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResp))
	_, _ = w.Write(b)
	var parsed struct {
		Usage usage `json:"usage"`
	}
	_ = json.Unmarshal(b, &parsed)
	return true, parsed.Usage, resp.StatusCode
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
