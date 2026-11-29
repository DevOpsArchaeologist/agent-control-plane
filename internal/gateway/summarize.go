// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/guardrails"
	"agentgw/internal/ledger"
)

const (
	// summaryReserve is the most prompt space kept for the summary note;
	// small windows keep a quarter of their budget instead.
	summaryReserve = 1000
	// summaryMaxTokens caps the summarizer's reply.
	summaryMaxTokens = 600
	summarizePrompt  = "You compress the earlier part of an AI agent's conversation so the agent can continue. " +
		"Keep facts, decisions, tool results, identifiers (IDs, numbers, names, dates) and open questions. " +
		"Do not add anything that is not in the conversation. Write plain prose, at most 300 words."
)

// summarizeToFit replaces the oldest turns with a summary written by the
// model's summarizer. It returns false, leaving req unchanged, when there is
// nothing to summarize or the summarizer fails; the caller then trims.
func (s *Server) summarizeToFit(ctx context.Context, cc *chatCall, mm config.Model, req map[string]any, budget, window, est int) bool {
	if estimateTokens(req) <= budget {
		return true
	}
	reserve := min(summaryReserve, budget/4)
	plan, ok := planTrim(req, budget, reserve)
	if !ok || len(plan.dropped) == 0 {
		return false
	}
	sm, ok := s.rt.Model(mm.Summarizer)
	if !ok {
		return false
	}
	summary, u, backend, err := s.summarize(ctx, cc, sm, plan.dropped)
	if err != nil {
		s.log.Warn("summarizer failed; trimming instead", "summarizer", sm.Name, "err", err)
		return false
	}
	req["messages"] = plan.with(summaryNote(len(plan.dropped), summary, reserve))
	cc.trimmed = len(plan.dropped)
	usd := cost(sm, u)
	s.record(cc.call, ledger.Event{Type: ledger.ContextSummary, Step: cc.step, Target: sm.Name, Backend: backend,
		TokensIn: u.PromptTokens, TokensOut: u.CompletionTokens, CostUSD: usd,
		Detail: map[string]any{
			"summarized_messages": len(plan.dropped), "for_model": mm.Name, "context_window": window,
			"estimated_tokens_before": est, "estimated_tokens_after": estimateTokens(req),
		}})
	s.complete(cc.call, governor.Usage{TokensIn: u.PromptTokens, TokensOut: u.CompletionTokens, CostUSD: usd}, false)
	return true
}

// summarize asks the summarizer model to compress msgs.
func (s *Server) summarize(ctx context.Context, cc *chatCall, sm config.Model, msgs []any) (string, usage, string, error) {
	text := transcript(msgs)
	if sm.ContextWindow > 0 {
		// Keep the most recent part of the transcript that fits the summarizer.
		if limit := (promptBudget(sm.ContextWindow, map[string]any{"max_tokens": float64(summaryMaxTokens)}) - 200) * charsPerToken; limit > 0 && len(text) > limit {
			text = strings.ToValidUTF8(text[len(text)-limit:], "")
		}
	}
	if sm.External && s.cfg.Guardrails.RedactPII {
		text, _ = guardrails.RedactText(text)
	}
	upstream := sm.Name
	if sm.UpstreamModel != "" {
		upstream = sm.UpstreamModel
	}
	body, _ := json.Marshal(map[string]any{
		"model": upstream, "max_tokens": summaryMaxTokens, "temperature": 0,
		"messages": []any{
			map[string]any{"role": "system", "content": summarizePrompt},
			map[string]any{"role": "user", "content": text},
		},
	})
	for _, backend := range s.rt.Candidates(sm.Name, cc.rc.RunID) {
		status, out, err := s.postJSON(ctx, cc, sm, modelURL(sm, backend, false), body)
		if err != nil || status >= 500 || status == http.StatusTooManyRequests {
			s.rt.MarkDown(sm.Name, backend)
			continue
		}
		if status >= 400 {
			return "", usage{}, backend, fmt.Errorf("summarizer returned status %d", status)
		}
		var r struct {
			Choices []struct {
				Message struct {
					Content string `json:"content"`
				} `json:"message"`
			} `json:"choices"`
			Usage usage `json:"usage"`
		}
		if json.Unmarshal(out, &r) != nil || len(r.Choices) == 0 || strings.TrimSpace(r.Choices[0].Message.Content) == "" {
			return "", usage{}, backend, errors.New("summarizer returned no summary")
		}
		return r.Choices[0].Message.Content, r.Usage, backend, nil
	}
	return "", usage{}, "", errors.New("no summarizer backend available")
}

// transcript renders messages as "role: content" lines for the summarizer.
func transcript(msgs []any) string {
	var b strings.Builder
	for _, m := range msgs {
		msg, _ := m.(map[string]any)
		b.WriteString(role(m))
		b.WriteString(": ")
		switch c := msg["content"].(type) {
		case string:
			b.WriteString(c)
		case []any:
			for _, p := range c {
				if part, ok := p.(map[string]any); ok {
					if t, ok := part["text"].(string); ok {
						b.WriteString(t)
					}
				}
			}
		}
		if calls, ok := msg["tool_calls"]; ok {
			j, _ := json.Marshal(calls)
			b.WriteString(" [tool calls: ")
			b.Write(j)
			b.WriteString("]")
		}
		b.WriteString("\n")
	}
	return b.String()
}

// summaryNote wraps a summary in a system message no larger than reserve.
func summaryNote(n int, summary string, reserve int) map[string]any {
	text := fmt.Sprintf("[agentgw] Summary of %d earlier messages, written to fit the model's context window:\n%s",
		n, strings.TrimSpace(summary))
	note := map[string]any{"role": "system", "content": text}
	for messageTokens(note) > reserve && len(text) > 0 {
		text = strings.ToValidUTF8(text[:len(text)*9/10], "")
		note["content"] = text
	}
	return note
}

// postJSON sends a JSON request to a model backend and returns the reply.
func (s *Server) postJSON(ctx context.Context, cc *chatCall, m config.Model, url string, body []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, m.Timeout.Duration)
	defer cancel()
	body, _, err := toNative(m, body)
	if err != nil {
		return 0, nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	setModelHeaders(req.Header, m, cc.rc)
	if err := s.signModelRequest(ctx, req, m, url, body); err != nil {
		return 0, nil, err
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	out, err := io.ReadAll(io.LimitReader(resp.Body, maxBufferedResp))
	if err == nil && resp.StatusCode < 400 {
		out, _, err = fromNative(m, out)
	}
	return resp.StatusCode, out, err
}
