// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package guardrails

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"agentgw/internal/config"
	"agentgw/internal/policy"
)

// Stage is a point in a call where checks run.
type Stage string

// Stages a check can run at.
const (
	LLMInput   Stage = "llm_input"   // the prompt, before it reaches the model
	LLMOutput  Stage = "llm_output"  // a non-streaming model response
	ToolArgs   Stage = "tool_args"   // MCP tool arguments, before the call
	ToolResult Stage = "tool_result" // MCP tool results, before the agent sees them
)

// Verdict says that a check fired. Reasons never quote the checked text.
type Verdict struct {
	Check  string `json:"check"`
	Stage  Stage  `json:"stage"`
	Action string `json:"action"` // deny or log
	Reason string `json:"reason"`
}

type check struct {
	cfg      config.GuardrailCheck
	re       *regexp.Regexp
	contains []string // lowercased
}

// Engine runs the configured checks. It is safe for concurrent use.
type Engine struct {
	checks []check
	client *http.Client
}

// New compiles checks; config validation has already accepted them. A nil
// client uses http.DefaultClient.
func New(cfgs []config.GuardrailCheck, client *http.Client) *Engine {
	if client == nil {
		client = http.DefaultClient
	}
	e := &Engine{client: client}
	for _, c := range cfgs {
		ch := check{cfg: c}
		if c.Regex != "" {
			ch.re = regexp.MustCompile(c.Regex)
		}
		for _, w := range c.Contains {
			ch.contains = append(ch.contains, strings.ToLower(w))
		}
		e.checks = append(e.checks, ch)
	}
	return e
}

func (c check) applies(stage Stage, agent string) bool {
	return slices.Contains(c.cfg.Stages, string(stage)) && (len(c.cfg.Agents) == 0 || policy.Match(c.cfg.Agents, agent))
}

// Applies reports whether any check runs at stage for agent, so callers
// can skip extracting text when none does.
func (e *Engine) Applies(stage Stage, agent string) bool {
	return e != nil && slices.ContainsFunc(e.checks, func(c check) bool { return c.applies(stage, agent) })
}

// Evaluate runs every check for stage and agent over text and returns the
// ones that fired, in config order.
func (e *Engine) Evaluate(ctx context.Context, stage Stage, agent, runID, text string) []Verdict {
	if e == nil {
		return nil
	}
	var out []Verdict
	for _, c := range e.checks {
		if !c.applies(stage, agent) {
			continue
		}
		if reason, fired := e.run(ctx, c, stage, agent, runID, text); fired {
			out = append(out, Verdict{Check: c.cfg.Name, Stage: stage, Action: c.cfg.Action, Reason: reason})
		}
	}
	return out
}

// Denied returns the first verdict that denies, or nil.
func Denied(vs []Verdict) *Verdict {
	for i := range vs {
		if vs[i].Action == "deny" {
			return &vs[i]
		}
	}
	return nil
}

func (e *Engine) run(ctx context.Context, c check, stage Stage, agent, runID, text string) (string, bool) {
	if c.re != nil && c.re.MatchString(text) {
		return "matched pattern", true
	}
	if c.cfg.Detector == "prompt_injection" && PromptInjection(text) {
		return "possible prompt injection", true
	}
	if len(c.contains) > 0 {
		lower := strings.ToLower(text)
		for i, w := range c.contains {
			if strings.Contains(lower, w) {
				return "contains " + strconv.Quote(c.cfg.Contains[i]), true
			}
		}
	}
	if c.cfg.Webhook == nil {
		return "", false
	}
	allow, reason, err := e.ask(ctx, c, stage, agent, runID, text)
	if err != nil {
		if c.cfg.Webhook.OnError == "allow" {
			return "", false
		}
		return "guardrail service failed: " + err.Error(), true
	}
	if allow {
		return "", false
	}
	if reason == "" {
		reason = "denied by guardrail service"
	}
	return reason, true
}

// webhookRequest is what a guardrail service receives.
type webhookRequest struct {
	Check string `json:"check"`
	Stage Stage  `json:"stage"`
	Agent string `json:"agent"`
	RunID string `json:"run_id"`
	Text  string `json:"text"`
}

func (e *Engine) ask(ctx context.Context, c check, stage Stage, agent, runID, text string) (bool, string, error) {
	w := c.cfg.Webhook
	ctx, cancel := context.WithTimeout(ctx, w.Timeout.Duration)
	defer cancel()
	body, _ := json.Marshal(webhookRequest{Check: c.cfg.Name, Stage: stage, Agent: agent, RunID: runID, Text: text})
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, w.URL, bytes.NewReader(body))
	if err != nil {
		return false, "", err
	}
	req.Header.Set("Content-Type", "application/json")
	if w.AuthHeaderEnv != "" {
		if v := os.Getenv(w.AuthHeaderEnv); v != "" {
			req.Header.Set("Authorization", v)
		}
	}
	resp, err := e.client.Do(req)
	if err != nil {
		return false, "", fmt.Errorf("request failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return false, "", fmt.Errorf("status %d", resp.StatusCode)
	}
	var out struct {
		Allow  *bool  `json:"allow"`
		Reason string `json:"reason"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(&out); err != nil || out.Allow == nil {
		return false, "", fmt.Errorf("invalid response")
	}
	return *out.Allow, out.Reason, nil
}

// ChatInputText joins the text of every message in a chat request: plain
// string content and the text parts of multi-part content.
func ChatInputText(req map[string]any) string {
	var b strings.Builder
	msgs, _ := req["messages"].([]any)
	for _, m := range msgs {
		mm, _ := m.(map[string]any)
		switch c := mm["content"].(type) {
		case string:
			b.WriteString(c)
			b.WriteByte('\n')
		case []any:
			for _, p := range c {
				if pm, _ := p.(map[string]any); pm["type"] == "text" {
					t, _ := pm["text"].(string)
					b.WriteString(t)
					b.WriteByte('\n')
				}
			}
		}
	}
	return b.String()
}

// ChatOutputText joins the content and tool-call arguments of every choice
// in a non-streaming chat response.
func ChatOutputText(resp []byte) string {
	var r struct {
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					Function struct {
						Arguments string `json:"arguments"`
					} `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(resp, &r) != nil {
		return string(resp)
	}
	var b strings.Builder
	for _, c := range r.Choices {
		b.WriteString(c.Message.Content)
		b.WriteByte('\n')
		for _, tc := range c.Message.ToolCalls {
			b.WriteString(tc.Function.Arguments)
			b.WriteByte('\n')
		}
	}
	return b.String()
}

// ToolResultText returns the text items of an MCP tool result, or the raw
// message when it has none.
func ToolResultText(msg []byte) string {
	var m struct {
		Result struct {
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
		} `json:"result"`
	}
	if json.Unmarshal(msg, &m) != nil || len(m.Result.Content) == 0 {
		return string(msg)
	}
	var b strings.Builder
	for _, c := range m.Result.Content {
		if c.Type == "text" {
			b.WriteString(c.Text)
			b.WriteByte('\n')
		}
	}
	return b.String()
}
