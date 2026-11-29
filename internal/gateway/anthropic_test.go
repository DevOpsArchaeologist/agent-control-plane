// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"agentgw/internal/config"
	"agentgw/internal/ledger"
	"agentgw/internal/runctx"

	"pgregory.net/rapid"
)

func translate(t *testing.T, m config.Model, req map[string]any) (map[string]any, []string) {
	t.Helper()
	b, _ := json.Marshal(req)
	out, dropped, err := toAnthropic(b, m)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return got, dropped
}

func jsonOf(v any) string { b, _ := json.Marshal(v); return string(b) }

func TestToAnthropicMessagesAndTools(t *testing.T) {
	got, dropped := translate(t, config.Model{}, map[string]any{
		"model": "claude-opus-5-5", "temperature": 0.2, "top_p": 0.9, "stop": "END",
		"messages": []any{
			map[string]any{"role": "system", "content": "Be brief."},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "What is in this image?"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png;base64,iVBORw0K"}},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "https://example.com/a.png"}},
			}},
			map[string]any{"role": "assistant", "content": nil, "tool_calls": []any{
				map[string]any{"id": "call_1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": `{"q":"a"}`}},
				map[string]any{"id": "call_2", "type": "function", "function": map[string]any{"name": "lookup", "arguments": `{"q":"b"}`}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "call_1", "content": "result a"},
			map[string]any{"role": "tool", "tool_call_id": "call_2", "content": "result b"},
			map[string]any{"role": "developer", "content": "Cite sources."},
		},
		"tools": []any{map[string]any{"type": "function", "function": map[string]any{
			"name": "lookup", "description": "Look something up", "strict": true,
			"parameters": map[string]any{"type": "object", "properties": map[string]any{"q": map[string]any{"type": "string"}}}}}},
		"tool_choice":         "required",
		"parallel_tool_calls": false,
	})
	if jsonOf(dropped) != `["temperature","top_p"]` {
		t.Fatalf("dropped %v", dropped)
	}
	for _, k := range []string{"temperature", "top_p"} {
		if _, ok := got[k]; ok {
			t.Fatalf("%s must not be sent", k)
		}
	}
	if jsonOf(got["system"]) != `[{"text":"Be brief.","type":"text"},{"text":"Cite sources.","type":"text"}]` {
		t.Fatalf("system: %s", jsonOf(got["system"]))
	}
	if got["max_tokens"].(float64) != anthropicMaxTokens || jsonOf(got["stop_sequences"]) != `["END"]` {
		t.Fatalf("max_tokens %v stop %v", got["max_tokens"], got["stop_sequences"])
	}
	msgs := got["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("want user, assistant, user (tool results joined): %s", jsonOf(msgs))
	}
	user := jsonOf(msgs[0])
	if !strings.Contains(user, `"source":{"data":"iVBORw0K","media_type":"image/png","type":"base64"}`) ||
		!strings.Contains(user, `"source":{"type":"url","url":"https://example.com/a.png"}`) {
		t.Fatalf("images: %s", user)
	}
	if jsonOf(msgs[1]) != `{"content":[{"id":"call_1","input":{"q":"a"},"name":"lookup","type":"tool_use"},{"id":"call_2","input":{"q":"b"},"name":"lookup","type":"tool_use"}],"role":"assistant"}` {
		t.Fatalf("assistant: %s", jsonOf(msgs[1]))
	}
	if jsonOf(msgs[2]) != `{"content":[{"content":"result a","tool_use_id":"call_1","type":"tool_result"},{"content":"result b","tool_use_id":"call_2","type":"tool_result"}],"role":"user"}` {
		t.Fatalf("tool results in one user message: %s", jsonOf(msgs[2]))
	}
	if jsonOf(got["tools"]) != `[{"description":"Look something up","input_schema":{"properties":{"q":{"type":"string"}},"type":"object"},"name":"lookup","strict":true}]` {
		t.Fatalf("tools: %s", jsonOf(got["tools"]))
	}
	if jsonOf(got["tool_choice"]) != `{"disable_parallel_tool_use":true,"type":"any"}` {
		t.Fatalf("tool_choice: %s", jsonOf(got["tool_choice"]))
	}
	if _, ok := got["cache_control"]; ok {
		t.Fatal("no caching unless prompt_cache is on")
	}
}

func TestToAnthropicOptions(t *testing.T) {
	cached, _ := translate(t, config.Model{PromptCache: true}, map[string]any{
		"model": "m", "stream": true,
		"messages": []any{map[string]any{"role": "system", "content": "S"}, map[string]any{"role": "user", "content": "hi"}},
	})
	if jsonOf(cached["cache_control"]) != `{"type":"ephemeral"}` ||
		jsonOf(cached["system"]) != `[{"cache_control":{"type":"ephemeral"},"text":"S","type":"text"}]` {
		t.Fatalf("prompt_cache marks the system prompt and the conversation: %s", jsonOf(cached))
	}
	if cached["max_tokens"].(float64) != anthropicMaxTokensStream || cached["stream"] != true {
		t.Fatalf("streaming default: %v", cached["max_tokens"])
	}

	opts, _ := translate(t, config.Model{}, map[string]any{
		"model": "m", "max_tokens": 50, "max_completion_tokens": 900, "reasoning_effort": "minimal",
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{"name": "o", "schema": map[string]any{"type": "object"}}},
		"tool_choice":     map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}},
		"tools":           []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup"}}},
		"messages":        []any{map[string]any{"role": "user", "content": "hi"}},
	})
	if opts["max_tokens"].(float64) != 900 {
		t.Fatalf("max_completion_tokens wins: %v", opts["max_tokens"])
	}
	if jsonOf(opts["output_config"]) != `{"effort":"low","format":{"schema":{"type":"object"},"type":"json_schema"}}` {
		t.Fatalf("output_config: %s", jsonOf(opts["output_config"]))
	}
	if jsonOf(opts["tool_choice"]) != `{"name":"lookup","type":"tool"}` {
		t.Fatalf("named tool: %s", jsonOf(opts["tool_choice"]))
	}
	if jsonOf(opts["tools"]) != `[{"input_schema":{"properties":{},"type":"object"},"name":"lookup"}]` {
		t.Fatalf("a tool without parameters gets an empty object schema: %s", jsonOf(opts["tools"]))
	}
}

func TestToAnthropicRefusesWhatItCannotExpress(t *testing.T) {
	user := []any{map[string]any{"role": "user", "content": "hi"}}
	cases := map[string]map[string]any{
		"n must be 1":            {"n": 2, "messages": user},
		"use json_schema":        {"response_format": map[string]any{"type": "json_object"}, "messages": user},
		`"input_audio" is not`:   {"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "input_audio"}}}}},
		"must be base64-encoded": {"messages": []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/png,abc"}}}}}},
		"not a JSON object":      {"messages": []any{map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "c", "function": map[string]any{"name": "f", "arguments": "[1"}}}}}},
		"only function tools":    {"tools": []any{map[string]any{"type": "web_search"}}, "messages": user},
		`role "function"`:        {"messages": []any{map[string]any{"role": "function", "content": "x"}}},
	}
	for want, req := range cases {
		req["model"] = "m"
		b, _ := json.Marshal(req)
		_, _, err := toAnthropic(b, config.Model{})
		var ue *unsupportedError
		if !errors.As(err, &ue) || !strings.Contains(ue.msg, want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

// Whatever mix of messages an agent sends, the result alternates roles,
// starts no message empty, and keeps system text out of messages.
func TestToAnthropicMessageShapeProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		roles := []string{"system", "developer", "user", "assistant", "tool"}
		var msgs []any
		for i := rapid.IntRange(0, 12).Draw(t, "n"); i > 0; i-- {
			role := rapid.SampledFrom(roles).Draw(t, "role")
			text := rapid.SampledFrom([]string{"", "x", "hello"}).Draw(t, "text")
			msg := map[string]any{"role": role, "content": text}
			switch role {
			case "tool":
				msg["tool_call_id"] = "call"
			case "assistant":
				if rapid.Bool().Draw(t, "calls") {
					msg["tool_calls"] = []any{map[string]any{"id": "call", "function": map[string]any{"name": "f", "arguments": "{}"}}}
				}
			}
			msgs = append(msgs, msg)
		}
		b, _ := json.Marshal(map[string]any{"model": "m", "messages": msgs})
		out, _, err := toAnthropic(b, config.Model{})
		if err != nil {
			t.Fatalf("translate: %v", err)
		}
		var got struct {
			Messages []struct {
				Role    string           `json:"role"`
				Content []map[string]any `json:"content"`
			} `json:"messages"`
		}
		_ = json.Unmarshal(out, &got)
		for i, m := range got.Messages {
			if m.Role != "user" && m.Role != "assistant" {
				t.Fatalf("message %d has role %q", i, m.Role)
			}
			if i > 0 && got.Messages[i-1].Role == m.Role {
				t.Fatalf("messages %d and %d are both %s", i-1, i, m.Role)
			}
			if len(m.Content) == 0 {
				t.Fatalf("message %d is empty", i)
			}
			for _, block := range m.Content {
				if block["type"] == "text" && block["text"] == "" {
					t.Fatalf("message %d has an empty text block", i)
				}
			}
		}
	})
}

func TestFromAnthropic(t *testing.T) {
	out, u, err := fromAnthropic([]byte(`{"id":"msg_1","model":"claude-opus-5-5","stop_reason":"tool_use",
		"content":[{"type":"thinking","thinking":""},{"type":"text","text":"Checking."},
		{"type":"tool_use","id":"toolu_1","name":"lookup","input":{"q":"a"}}],
		"usage":{"input_tokens":100,"output_tokens":40,"cache_creation_input_tokens":200,"cache_read_input_tokens":3000}}`))
	if err != nil {
		t.Fatal(err)
	}
	if u.PromptTokens != 3300 || u.CompletionTokens != 40 || u.CacheWriteTokens != 200 || u.CacheReadTokens != 3000 {
		t.Fatalf("usage: %+v", u)
	}
	var r struct {
		Object  string `json:"object"`
		Choices []struct {
			Message struct {
				Content   string `json:"content"`
				ToolCalls []struct {
					ID       string                           `json:"id"`
					Function struct{ Name, Arguments string } `json:"function"`
				} `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage struct {
			PromptTokens        int64 `json:"prompt_tokens"`
			PromptTokensDetails struct {
				CachedTokens int64 `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal(out, &r); err != nil {
		t.Fatal(err)
	}
	c := r.Choices[0]
	if r.Object != "chat.completion" || c.Message.Content != "Checking." || c.FinishReason != "tool_calls" ||
		len(c.Message.ToolCalls) != 1 || c.Message.ToolCalls[0].ID != "toolu_1" || c.Message.ToolCalls[0].Function.Arguments != `{"q":"a"}` {
		t.Fatalf("translated response: %s", out)
	}
	if r.Usage.PromptTokens != 3300 || r.Usage.PromptTokensDetails.CachedTokens != 3000 {
		t.Fatalf("usage in the response: %s", out)
	}
	for stop, want := range map[string]string{"end_turn": "stop", "stop_sequence": "stop", "max_tokens": "length", "refusal": "content_filter"} {
		if got := finishReason(stop); got != want {
			t.Errorf("finishReason(%q) = %q, want %q", stop, got, want)
		}
	}
}

func TestCostWithPromptCache(t *testing.T) {
	m := config.Model{PriceInputPerM: 4, PriceOutputPerM: 20}
	u := usage{PromptTokens: 1_000_000 + 2_000_000 + 10_000_000, CompletionTokens: 1_000_000,
		CacheWriteTokens: 2_000_000, CacheReadTokens: 10_000_000}
	// 1M uncached x $4 + 2M written x $5 (1.25x) + 10M read x $0.40 (0.1x) + 1M out x $20
	if got := cost(m, u); math.Abs(got-38) > 1e-9 {
		t.Fatalf("default cache prices: got %v, want 38", got)
	}
	m.PriceCacheReadPerM, m.PriceCacheWritePerM = 0.2, 5
	if got := cost(m, u); math.Abs(got-36) > 1e-9 { // reads at $0.20
		t.Fatalf("configured cache prices: got %v, want 36", got)
	}
	if got := cost(m, usage{PromptTokens: 1_000_000, CompletionTokens: 1_000_000}); got != 24 {
		t.Fatalf("no cache: got %v, want 24", got)
	}
}

// fakeAnthropic stands in for the Messages API: it checks the headers and
// keeps the last request body.
type fakeAnthropic struct {
	srv  *httptest.Server
	mu   sync.Mutex
	body map[string]any
	hdr  http.Header
}

func newFakeAnthropic(t *testing.T, reply func(w http.ResponseWriter, stream bool)) *fakeAnthropic {
	t.Helper()
	f := &fakeAnthropic{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.body, f.hdr = body, r.Header.Clone()
		f.mu.Unlock()
		switch {
		case r.URL.Path != "/v1/messages":
			http.Error(w, "wrong path "+r.URL.Path, http.StatusNotFound)
		case r.Header.Get("x-api-key") != "sk-ant-test" || r.Header.Get("anthropic-version") != anthropicVersion:
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = io.WriteString(w, `{"type":"error","error":{"type":"authentication_error","message":"bad key or version"}}`)
		default:
			stream, _ := body["stream"].(bool)
			reply(w, stream)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func anthropicYAML(url string) string {
	return providerAgents + fmt.Sprintf(`
models:
  - name: claude
    upstream_model: claude-opus-5-5
    api: anthropic
    prompt_cache: true
    backends: ["%s/v1"]
    api_key_env: ANTHROPIC_KEY
    external: true
    price_input_per_m: 4
    price_output_per_m: 20
    price_cache_read_per_m: 0.2
    price_cache_write_per_m: 5
`, url)
}

func TestAnthropicModelEndToEnd(t *testing.T) {
	t.Setenv("ANTHROPIC_KEY", "sk-ant-test")
	an := newFakeAnthropic(t, func(w http.ResponseWriter, _ bool) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5",
			"content":[{"type":"text","text":"Order 8812 shipped."}],"stop_reason":"end_turn",
			"usage":{"input_tokens":1000,"output_tokens":500,"cache_creation_input_tokens":0,"cache_read_input_tokens":20000}}`)
	})
	h := newHarness(t, anthropicYAML(an.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "an-e2e", map[string]any{
		"model": "claude", "temperature": 0.3,
		"messages": []any{map[string]any{"role": "system", "content": "You are support."}, map[string]any{"role": "user", "content": "Where is 8812?"}}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var r struct {
		Choices []struct {
			Message struct{ Content string } `json:"message"`
		} `json:"choices"`
	}
	if json.Unmarshal(b, &r) != nil || len(r.Choices) != 1 || r.Choices[0].Message.Content != "Order 8812 shipped." {
		t.Fatalf("agent must get an OpenAI response: %s", b)
	}
	if resp.Header.Get(HeaderDroppedParams) != "temperature" {
		t.Fatalf("dropped params header: %q", resp.Header.Get(HeaderDroppedParams))
	}
	an.mu.Lock()
	body, hdr := an.body, an.hdr
	an.mu.Unlock()
	if body["model"] != "claude-opus-5-5" || body["temperature"] != nil || body["cache_control"] == nil || body["system"] == nil {
		t.Fatalf("translated request: %s", jsonOf(body))
	}
	if hdr.Get("Authorization") != "" || hdr.Get(runctx.HeaderRunID) != "" {
		t.Fatalf("an external Anthropic model gets x-api-key only, and no run headers: %v", hdr)
	}
	ev := h.events("an-e2e", ledger.LLMCall)
	if len(ev) != 1 {
		t.Fatalf("ledger: %+v", ev)
	}
	// 1,000 uncached x $4 + 20,000 cached x $0.20 + 500 out x $20, per million
	if want := (1000*4.0 + 20000*0.2 + 500*20.0) / 1e6; math.Abs(ev[0].CostUSD-want) > 1e-12 || ev[0].TokensIn != 21000 {
		t.Fatalf("cost %v tokens %d, want %v and 21000", ev[0].CostUSD, ev[0].TokensIn, want)
	}
	if fmt.Sprint(ev[0].Detail["cache_read_tokens"]) != "20000" || jsonOf(ev[0].Detail["dropped_params"]) != `["temperature"]` {
		t.Fatalf("ledger detail: %v", ev[0].Detail)
	}
}

func TestAnthropicModelStreaming(t *testing.T) {
	t.Setenv("ANTHROPIC_KEY", "sk-ant-test")
	events := []string{
		`{"type":"message_start","message":{"id":"msg_2","model":"claude-opus-5-5","usage":{"input_tokens":50,"output_tokens":1,"cache_read_input_tokens":4000}}}`,
		`{"type":"content_block_start","index":0,"content_block":{"type":"thinking","thinking":""}}`,
		`{"type":"content_block_delta","index":0,"delta":{"type":"thinking_delta","thinking":""}}`,
		`{"type":"content_block_start","index":1,"content_block":{"type":"text","text":""}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"Let me "}}`,
		`{"type":"content_block_delta","index":1,"delta":{"type":"text_delta","text":"check."}}`,
		`{"type":"content_block_start","index":2,"content_block":{"type":"tool_use","id":"toolu_9","name":"lookup","input":{}}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"{\"q\":"}}`,
		`{"type":"content_block_delta","index":2,"delta":{"type":"input_json_delta","partial_json":"\"8812\"}"}}`,
		`{"type":"message_delta","delta":{"stop_reason":"tool_use"},"usage":{"output_tokens":30}}`,
		`{"type":"message_stop"}`,
	}
	an := newFakeAnthropic(t, func(w http.ResponseWriter, stream bool) {
		if !stream {
			http.Error(w, "expected a streaming request", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range events {
			var ev struct{ Type string }
			_ = json.Unmarshal([]byte(e), &ev)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", ev.Type, e)
		}
	})
	h := newHarness(t, anthropicYAML(an.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "an-stream", map[string]any{
		"model": "claude", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "Where is 8812?"}}})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	var text, args, finish, toolID string
	var promptTokens, completionTokens int64
	done := false
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		data, ok := strings.CutPrefix(sc.Text(), "data: ")
		if !ok {
			continue
		}
		if data == "[DONE]" {
			done = true
			continue
		}
		var c struct {
			Object  string `json:"object"`
			Choices []struct {
				Delta struct {
					Content   string `json:"content"`
					ToolCalls []struct {
						ID       string                     `json:"id"`
						Function struct{ Arguments string } `json:"function"`
					} `json:"tool_calls"`
				} `json:"delta"`
				FinishReason *string `json:"finish_reason"`
			} `json:"choices"`
			Usage *struct {
				PromptTokens     int64 `json:"prompt_tokens"`
				CompletionTokens int64 `json:"completion_tokens"`
			} `json:"usage"`
		}
		if err := json.Unmarshal([]byte(data), &c); err != nil || c.Object != "chat.completion.chunk" {
			t.Fatalf("bad chunk %q: %v", data, err)
		}
		for _, ch := range c.Choices {
			text += ch.Delta.Content
			for _, tc := range ch.Delta.ToolCalls {
				if tc.ID != "" {
					toolID = tc.ID
				}
				args += tc.Function.Arguments
			}
			if ch.FinishReason != nil {
				finish = *ch.FinishReason
			}
		}
		if c.Usage != nil {
			promptTokens, completionTokens = c.Usage.PromptTokens, c.Usage.CompletionTokens
		}
	}
	if text != "Let me check." || toolID != "toolu_9" || args != `{"q":"8812"}` || finish != "tool_calls" || !done {
		t.Fatalf("stream: text %q tool %q args %q finish %q done %v\n%s", text, toolID, args, finish, done, b)
	}
	if promptTokens != 4050 || completionTokens != 30 {
		t.Fatalf("usage chunk: prompt %d completion %d", promptTokens, completionTokens)
	}
	if ev := h.events("an-stream", ledger.LLMCall); len(ev) != 1 || ev[0].TokensIn != 4050 || ev[0].TokensOut != 30 {
		t.Fatalf("ledger: %+v", ev)
	}
}

func TestAnthropicTranslationErrorIsA400(t *testing.T) {
	t.Setenv("ANTHROPIC_KEY", "sk-ant-test")
	an := newFakeAnthropic(t, func(w http.ResponseWriter, _ bool) { t.Error("the request must not reach the model") })
	h := newHarness(t, anthropicYAML(an.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "an-bad", map[string]any{
		"model": "claude", "response_format": map[string]any{"type": "json_object"},
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if resp.StatusCode != http.StatusBadRequest || errType(b) != "invalid_request" || !strings.Contains(string(b), "json_schema") {
		t.Fatalf("want 400 invalid_request, got %d %s", resp.StatusCode, b)
	}
}

func TestAnthropicErrorsPassThrough(t *testing.T) {
	t.Setenv("ANTHROPIC_KEY", "wrong-key")
	an := newFakeAnthropic(t, func(w http.ResponseWriter, _ bool) {})
	h := newHarness(t, anthropicYAML(an.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "an-401", map[string]any{
		"model": "claude", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if resp.StatusCode != http.StatusUnauthorized || !strings.Contains(string(b), "authentication_error") {
		t.Fatalf("the provider's error reaches the agent: %d %s", resp.StatusCode, b)
	}
}
