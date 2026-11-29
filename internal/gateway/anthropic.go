// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"agentgw/internal/config"
)

// Models with api: anthropic are called through the Anthropic Messages API.
// Agents keep sending OpenAI chat completions; agentgw translates the
// request, the response and the stream, so budgets, guardrails, the cache
// and the ledger work unchanged.

const anthropicVersion = "2026-10-21"

// The Messages API requires max_tokens. These apply when the agent sends
// none: lower without streaming, so a long answer stays inside HTTP timeouts.
const (
	anthropicMaxTokens       = 16000
	anthropicMaxTokensStream = 64000
)

// unsupportedError is a request the Messages API cannot express. The agent
// gets a 400 with this message.
type unsupportedError struct{ msg string }

func (e *unsupportedError) Error() string { return e.msg }

func unsupported(format string, args ...any) error {
	return &unsupportedError{msg: fmt.Sprintf(format, args...)}
}

// toAnthropic translates an OpenAI chat completion request into a Messages
// API request. It also returns the sampling parameters it dropped: API
// version 2026-10-21 rejects temperature, top_p and top_k on every model.
func toAnthropic(body []byte, m config.Model) ([]byte, []string, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, nil, unsupported("request body is not a JSON object")
	}
	out := map[string]any{"model": req["model"]}
	stream, _ := req["stream"].(bool)
	maxTokens := anthropicMaxTokens
	if stream {
		out["stream"] = true
		maxTokens = anthropicMaxTokensStream
	}
	if v, ok := req["max_completion_tokens"].(float64); ok && v > 0 {
		maxTokens = int(v)
	} else if v, ok := req["max_tokens"].(float64); ok && v > 0 {
		maxTokens = int(v)
	}
	out["max_tokens"] = maxTokens

	var dropped []string
	for _, k := range []string{"temperature", "top_p", "top_k"} {
		if _, ok := req[k]; ok {
			dropped = append(dropped, k)
		}
	}
	if n, ok := req["n"].(float64); ok && n != 1 {
		return nil, nil, unsupported("n must be 1 for an Anthropic model")
	}
	switch v := req["stop"].(type) {
	case string:
		out["stop_sequences"] = []string{v}
	case []any:
		out["stop_sequences"] = v
	}

	system, msgs, err := anthropicMessages(req["messages"])
	if err != nil {
		return nil, nil, err
	}
	if len(system) > 0 {
		if m.PromptCache {
			// A fixed read point on the system prompt survives whatever
			// happens later in the conversation.
			system[len(system)-1]["cache_control"] = map[string]any{"type": "ephemeral"}
		}
		out["system"] = system
	}
	out["messages"] = msgs
	if m.PromptCache {
		// Automatic caching moves a second breakpoint to the end of the
		// conversation as it grows.
		out["cache_control"] = map[string]any{"type": "ephemeral"}
	}

	if err := anthropicTools(req, out); err != nil {
		return nil, nil, err
	}
	oc, err := anthropicOutputConfig(req)
	if err != nil {
		return nil, nil, err
	}
	if len(oc) > 0 {
		out["output_config"] = oc
	}
	if th, ok := req["thinking"]; ok {
		out["thinking"] = th
	}
	b, err := json.Marshal(out)
	return b, dropped, err
}

// anthropicMessages splits OpenAI messages into Anthropic system blocks and
// messages. System and developer messages are hoisted, tool results become
// tool_result blocks, and consecutive messages of one role are joined, so
// parallel tool results arrive in a single user message.
func anthropicMessages(raw any) ([]map[string]any, []map[string]any, error) {
	list, _ := raw.([]any)
	var system, out []map[string]any
	add := func(role string, blocks []any) {
		if len(blocks) == 0 {
			return
		}
		if n := len(out); n > 0 && out[n-1]["role"] == role {
			out[n-1]["content"] = append(out[n-1]["content"].([]any), blocks...)
			return
		}
		out = append(out, map[string]any{"role": role, "content": blocks})
	}
	for i, item := range list {
		msg, _ := item.(map[string]any)
		role, _ := msg["role"].(string)
		switch role {
		case "system", "developer":
			texts, err := textParts(msg["content"])
			if err != nil {
				return nil, nil, unsupported("messages[%d]: %v", i, err)
			}
			for _, t := range texts {
				system = append(system, map[string]any{"type": "text", "text": t})
			}
		case "user":
			blocks, err := userBlocks(msg["content"])
			if err != nil {
				return nil, nil, unsupported("messages[%d]: %v", i, err)
			}
			add("user", blocks)
		case "assistant":
			texts, err := textParts(msg["content"])
			if err != nil {
				return nil, nil, unsupported("messages[%d]: %v", i, err)
			}
			var blocks []any
			for _, t := range texts {
				blocks = append(blocks, map[string]any{"type": "text", "text": t})
			}
			calls, _ := msg["tool_calls"].([]any)
			for _, c := range calls {
				call, _ := c.(map[string]any)
				fn, _ := call["function"].(map[string]any)
				input := map[string]any{}
				if args, _ := fn["arguments"].(string); strings.TrimSpace(args) != "" {
					if err := json.Unmarshal([]byte(args), &input); err != nil {
						return nil, nil, unsupported("messages[%d]: tool call arguments are not a JSON object", i)
					}
				}
				blocks = append(blocks, map[string]any{"type": "tool_use", "id": call["id"], "name": fn["name"], "input": input})
			}
			add("assistant", blocks)
		case "tool":
			texts, err := textParts(msg["content"])
			if err != nil {
				return nil, nil, unsupported("messages[%d]: %v", i, err)
			}
			result := map[string]any{"type": "tool_result", "tool_use_id": msg["tool_call_id"]}
			if len(texts) > 0 {
				result["content"] = strings.Join(texts, "\n")
			}
			add("user", []any{result})
		default:
			return nil, nil, unsupported("messages[%d]: role %q is not supported for an Anthropic model", i, role)
		}
	}
	return system, out, nil
}

// textParts returns the non-empty text of a string or of an array of text
// parts. The Messages API rejects empty text blocks.
func textParts(content any) ([]string, error) {
	switch c := content.(type) {
	case nil:
		return nil, nil
	case string:
		if c == "" {
			return nil, nil
		}
		return []string{c}, nil
	case []any:
		var out []string
		for _, p := range c {
			part, _ := p.(map[string]any)
			if part["type"] != "text" {
				return nil, fmt.Errorf("content part %q is not supported here", part["type"])
			}
			if t, _ := part["text"].(string); t != "" {
				out = append(out, t)
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("content must be a string or an array of parts")
}

// userBlocks translates user content: text, and images as base64 data URLs
// or plain URLs.
func userBlocks(content any) ([]any, error) {
	parts, ok := content.([]any)
	if !ok {
		texts, err := textParts(content)
		var out []any
		for _, t := range texts {
			out = append(out, map[string]any{"type": "text", "text": t})
		}
		return out, err
	}
	var out []any
	for _, p := range parts {
		part, _ := p.(map[string]any)
		switch part["type"] {
		case "text":
			if t, _ := part["text"].(string); t != "" {
				out = append(out, map[string]any{"type": "text", "text": t})
			}
		case "image_url":
			img, _ := part["image_url"].(map[string]any)
			url, _ := img["url"].(string)
			source, err := imageSource(url)
			if err != nil {
				return nil, err
			}
			out = append(out, map[string]any{"type": "image", "source": source})
		default:
			return nil, fmt.Errorf("content part %q is not supported for an Anthropic model", part["type"])
		}
	}
	return out, nil
}

func imageSource(url string) (map[string]any, error) {
	rest, ok := strings.CutPrefix(url, "data:")
	if !ok {
		if url == "" {
			return nil, fmt.Errorf("image_url has no url")
		}
		return map[string]any{"type": "url", "url": url}, nil
	}
	mediaType, data, ok := strings.Cut(rest, ";base64,")
	if !ok || mediaType == "" || data == "" {
		return nil, fmt.Errorf("image data URL must be base64-encoded")
	}
	return map[string]any{"type": "base64", "media_type": mediaType, "data": data}, nil
}

// anthropicTools translates function tools, tool_choice and
// parallel_tool_calls into out.
func anthropicTools(req, out map[string]any) error {
	list, _ := req["tools"].([]any)
	var tools []any
	for i, t := range list {
		tool, _ := t.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if tool["type"] != "function" || fn == nil {
			return unsupported("tools[%d]: only function tools are supported for an Anthropic model", i)
		}
		schema := fn["parameters"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		def := map[string]any{"name": fn["name"], "input_schema": schema}
		if d, _ := fn["description"].(string); d != "" {
			def["description"] = d
		}
		if strict, _ := fn["strict"].(bool); strict {
			def["strict"] = true
		}
		tools = append(tools, def)
	}
	if len(tools) == 0 {
		return nil
	}
	out["tools"] = tools

	var choice map[string]any
	switch v := req["tool_choice"].(type) {
	case string:
		switch v {
		case "auto":
			choice = map[string]any{"type": "auto"}
		case "none":
			choice = map[string]any{"type": "none"}
		case "required":
			choice = map[string]any{"type": "any"}
		}
	case map[string]any:
		if fn, ok := v["function"].(map[string]any); ok {
			choice = map[string]any{"type": "tool", "name": fn["name"]}
		}
	}
	if parallel, ok := req["parallel_tool_calls"].(bool); ok && !parallel {
		if choice == nil {
			choice = map[string]any{"type": "auto"}
		}
		if choice["type"] != "none" {
			choice["disable_parallel_tool_use"] = true
		}
	}
	if choice != nil {
		out["tool_choice"] = choice
	}
	return nil
}

// anthropicOutputConfig maps reasoning_effort and a JSON schema
// response_format into output_config, keeping any output_config the agent
// sent itself.
func anthropicOutputConfig(req map[string]any) (map[string]any, error) {
	oc := map[string]any{}
	if v, ok := req["output_config"].(map[string]any); ok {
		for k, x := range v {
			oc[k] = x
		}
	}
	if e, _ := req["reasoning_effort"].(string); e != "" {
		if _, set := oc["effort"]; !set {
			if e == "minimal" || e == "none" {
				e = "low"
			}
			oc["effort"] = e
		}
	}
	if rf, ok := req["response_format"].(map[string]any); ok {
		switch rf["type"] {
		case "json_schema":
			js, _ := rf["json_schema"].(map[string]any)
			if js["schema"] == nil {
				return nil, unsupported("response_format json_schema needs a schema")
			}
			oc["format"] = map[string]any{"type": "json_schema", "schema": js["schema"]}
		case "text", nil:
		default:
			return nil, unsupported("response_format %v is not supported for an Anthropic model; use json_schema", rf["type"])
		}
	}
	return oc, nil
}

type anthropicUsage struct {
	InputTokens   int64 `json:"input_tokens"`
	OutputTokens  int64 `json:"output_tokens"`
	CacheCreation int64 `json:"cache_creation_input_tokens"`
	CacheRead     int64 `json:"cache_read_input_tokens"`
}

// usage converts Anthropic usage, where input_tokens is only the uncached
// part, into a total prompt count with the cached parts broken out.
func (u anthropicUsage) usage() usage {
	return usage{
		PromptTokens:     u.InputTokens + u.CacheCreation + u.CacheRead,
		CompletionTokens: u.OutputTokens,
		CacheWriteTokens: u.CacheCreation,
		CacheReadTokens:  u.CacheRead,
	}
}

func openAIUsage(u usage) map[string]any {
	return map[string]any{
		"prompt_tokens":         u.PromptTokens,
		"completion_tokens":     u.CompletionTokens,
		"total_tokens":          u.PromptTokens + u.CompletionTokens,
		"prompt_tokens_details": map[string]any{"cached_tokens": u.CacheReadTokens},
	}
}

func finishReason(stop string) string {
	switch stop {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "refusal":
		return "content_filter"
	default: // end_turn, stop_sequence, pause_turn
		return "stop"
	}
}

// fromAnthropic translates a Messages API response into a chat completion.
// Thinking blocks are not part of the OpenAI format and are left out.
func fromAnthropic(b []byte) ([]byte, usage, error) {
	var r struct {
		ID      string `json:"id"`
		Model   string `json:"model"`
		Content []struct {
			Type  string          `json:"type"`
			Text  string          `json:"text"`
			ID    string          `json:"id"`
			Name  string          `json:"name"`
			Input json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string         `json:"stop_reason"`
		Usage      anthropicUsage `json:"usage"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, usage{}, err
	}
	var text strings.Builder
	var calls []any
	for _, c := range r.Content {
		switch c.Type {
		case "text":
			text.WriteString(c.Text)
		case "tool_use":
			args := string(c.Input)
			if strings.TrimSpace(args) == "" || args == "null" {
				args = "{}"
			}
			calls = append(calls, map[string]any{"id": c.ID, "type": "function",
				"function": map[string]any{"name": c.Name, "arguments": args}})
		}
	}
	msg := map[string]any{"role": "assistant", "content": nil}
	if text.Len() > 0 {
		msg["content"] = text.String()
	}
	if len(calls) > 0 {
		msg["tool_calls"] = calls
	}
	u := r.Usage.usage()
	out, err := json.Marshal(map[string]any{
		"id": r.ID, "object": "chat.completion", "created": time.Now().Unix(), "model": r.Model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": finishReason(r.StopReason)}},
		"usage":   openAIUsage(u),
	})
	return out, u, err
}

// relayAnthropicSSE translates a Messages API event stream into chat
// completion chunks as it arrives, ending with a usage chunk and [DONE] as
// OpenAI does with stream_options.include_usage. It returns the usage.
func relayAnthropicSSE(w http.ResponseWriter, body io.Reader) usage {
	fl, _ := w.(http.Flusher)
	br := bufio.NewReaderSize(body, 64*1024)
	created := time.Now().Unix()
	var id, model string
	var u anthropicUsage
	toolIndex := map[int]int{} // content block index -> tool call index
	emit := func(v any) {
		b, _ := json.Marshal(v)
		_, _ = fmt.Fprintf(w, "data: %s\n\n", b)
		if fl != nil {
			fl.Flush()
		}
	}
	chunk := func(delta map[string]any, finish any) map[string]any {
		return map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
			"choices": []any{map[string]any{"index": 0, "delta": delta, "finish_reason": finish}}}
	}
	for {
		line, err := br.ReadBytes('\n')
		if data, ok := bytes.CutPrefix(bytes.TrimSpace(line), []byte("data:")); ok {
			var ev struct {
				Type    string `json:"type"`
				Index   int    `json:"index"`
				Message struct {
					ID    string         `json:"id"`
					Model string         `json:"model"`
					Usage anthropicUsage `json:"usage"`
				} `json:"message"`
				ContentBlock struct {
					Type string `json:"type"`
					ID   string `json:"id"`
					Name string `json:"name"`
				} `json:"content_block"`
				Delta struct {
					Type        string `json:"type"`
					Text        string `json:"text"`
					PartialJSON string `json:"partial_json"`
					StopReason  string `json:"stop_reason"`
				} `json:"delta"`
				Usage *anthropicUsage `json:"usage"`
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(bytes.TrimSpace(data), &ev) == nil {
				switch ev.Type {
				case "message_start":
					id, model, u = ev.Message.ID, ev.Message.Model, ev.Message.Usage
					emit(chunk(map[string]any{"role": "assistant", "content": ""}, nil))
				case "content_block_start":
					if ev.ContentBlock.Type == "tool_use" {
						i := len(toolIndex)
						toolIndex[ev.Index] = i
						emit(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": ev.ContentBlock.ID,
							"type": "function", "function": map[string]any{"name": ev.ContentBlock.Name, "arguments": ""}}}}, nil))
					}
				case "content_block_delta":
					switch ev.Delta.Type {
					case "text_delta":
						if ev.Delta.Text != "" {
							emit(chunk(map[string]any{"content": ev.Delta.Text}, nil))
						}
					case "input_json_delta":
						if i, ok := toolIndex[ev.Index]; ok && ev.Delta.PartialJSON != "" {
							emit(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i,
								"function": map[string]any{"arguments": ev.Delta.PartialJSON}}}}, nil))
						}
					}
				case "message_delta":
					if ev.Usage != nil {
						u.OutputTokens = ev.Usage.OutputTokens
						if ev.Usage.InputTokens > 0 || ev.Usage.CacheCreation > 0 || ev.Usage.CacheRead > 0 {
							u.InputTokens, u.CacheCreation, u.CacheRead = ev.Usage.InputTokens, ev.Usage.CacheCreation, ev.Usage.CacheRead
						}
					}
					emit(chunk(map[string]any{}, finishReason(ev.Delta.StopReason)))
				case "message_stop":
					emit(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
						"choices": []any{}, "usage": openAIUsage(u.usage())})
					_, _ = io.WriteString(w, "data: [DONE]\n\n")
					if fl != nil {
						fl.Flush()
					}
					return u.usage()
				case "error":
					emit(map[string]any{"error": ev.Error})
					return u.usage()
				}
			}
		}
		if err != nil {
			return u.usage()
		}
	}
}
