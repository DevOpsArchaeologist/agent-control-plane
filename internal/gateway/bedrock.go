// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/runctx"
)

// Models with api: bedrock are called through the Amazon Bedrock Converse
// API, which works the same way for every model family on Bedrock. Agents
// keep sending OpenAI chat completions; agentgw translates the request, the
// response and the event stream. Authentication is a Bedrock API key sent
// as a bearer token.

// bedrockURL is the Converse endpoint for a model. Model IDs can be ARNs,
// which contain slashes, so the ID is escaped as one path segment.
func bedrockURL(backend, modelID string, stream bool) string {
	op := "/converse"
	if stream {
		op = "/converse-stream"
	}
	return strings.TrimRight(backend, "/") + "/model/" + url.PathEscape(modelID) + op
}

// toBedrock translates an OpenAI chat completion request into a Converse
// request, and returns the model ID and the request fields it dropped.
func toBedrock(body []byte, m config.Model) ([]byte, string, []string, error) {
	var req map[string]any
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, "", nil, unsupported("request body is not a JSON object")
	}
	modelID, _ := req["model"].(string)
	out := map[string]any{}
	var dropped []string
	if n, ok := req["n"].(float64); ok && n != 1 {
		return nil, "", nil, unsupported("n must be 1 for a Bedrock model")
	}

	inference := map[string]any{}
	if v, ok := req["max_completion_tokens"].(float64); ok && v > 0 {
		inference["maxTokens"] = int(v)
	} else if v, ok := req["max_tokens"].(float64); ok && v > 0 {
		inference["maxTokens"] = int(v)
	}
	if v, ok := req["temperature"].(float64); ok {
		inference["temperature"] = v
	}
	if v, ok := req["top_p"].(float64); ok {
		inference["topP"] = v
	}
	if _, ok := req["top_k"]; ok {
		dropped = append(dropped, "top_k") // model-specific on Bedrock
	}
	switch v := req["stop"].(type) {
	case string:
		inference["stopSequences"] = []string{v}
	case []any:
		inference["stopSequences"] = v
	}
	if len(inference) > 0 {
		out["inferenceConfig"] = inference
	}

	system, msgs, hasToolBlocks, err := bedrockMessages(req["messages"])
	if err != nil {
		return nil, "", nil, err
	}
	if m.PromptCache {
		// One read point after the system prompt, one at the end of the
		// conversation so far.
		if len(system) > 0 {
			system = append(system, cachePoint())
		}
		if n := len(msgs); n > 0 {
			last := msgs[n-1]
			last["content"] = append(last["content"].([]any), cachePoint())
		}
	}
	if len(system) > 0 {
		out["system"] = system
	}
	out["messages"] = msgs

	toolsDropped, err := bedrockTools(req, out, hasToolBlocks)
	if err != nil {
		return nil, "", nil, err
	}
	dropped = append(dropped, toolsDropped...)

	oc, err := bedrockOutputConfig(req)
	if err != nil {
		return nil, "", nil, err
	}
	if len(oc) > 0 {
		out["outputConfig"] = oc
	}
	if th, ok := req["thinking"]; ok {
		out["additionalModelRequestFields"] = map[string]any{"thinking": th}
	}
	b, err := json.Marshal(out)
	return b, modelID, dropped, err
}

func cachePoint() map[string]any {
	return map[string]any{"cachePoint": map[string]any{"type": "default"}}
}

// bedrockMessages splits OpenAI messages into Converse system blocks and
// messages, joining consecutive messages of one role. It also reports
// whether the conversation holds tool blocks, since Converse then needs a
// tool configuration.
func bedrockMessages(raw any) ([]any, []map[string]any, bool, error) {
	list, _ := raw.([]any)
	var system []any
	var out []map[string]any
	hasTools := false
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
				return nil, nil, false, unsupported("messages[%d]: %v", i, err)
			}
			for _, t := range texts {
				system = append(system, map[string]any{"text": t})
			}
		case "user":
			blocks, err := bedrockUserBlocks(msg["content"])
			if err != nil {
				return nil, nil, false, unsupported("messages[%d]: %v", i, err)
			}
			add("user", blocks)
		case "assistant":
			texts, err := textParts(msg["content"])
			if err != nil {
				return nil, nil, false, unsupported("messages[%d]: %v", i, err)
			}
			var blocks []any
			for _, t := range texts {
				blocks = append(blocks, map[string]any{"text": t})
			}
			calls, _ := msg["tool_calls"].([]any)
			for _, c := range calls {
				call, _ := c.(map[string]any)
				fn, _ := call["function"].(map[string]any)
				input := map[string]any{}
				if args, _ := fn["arguments"].(string); strings.TrimSpace(args) != "" {
					if err := json.Unmarshal([]byte(args), &input); err != nil {
						return nil, nil, false, unsupported("messages[%d]: tool call arguments are not a JSON object", i)
					}
				}
				blocks = append(blocks, map[string]any{"toolUse": map[string]any{"toolUseId": call["id"], "name": fn["name"], "input": input}})
				hasTools = true
			}
			add("assistant", blocks)
		case "tool":
			texts, err := textParts(msg["content"])
			if err != nil {
				return nil, nil, false, unsupported("messages[%d]: %v", i, err)
			}
			content := []any{map[string]any{"json": map[string]any{}}} // a result must have content
			if len(texts) > 0 {
				content = []any{map[string]any{"text": strings.Join(texts, "\n")}}
			}
			add("user", []any{map[string]any{"toolResult": map[string]any{"toolUseId": msg["tool_call_id"], "content": content}}})
			hasTools = true
		default:
			return nil, nil, false, unsupported("messages[%d]: role %q is not supported for a Bedrock model", i, role)
		}
	}
	return system, out, hasTools, nil
}

var bedrockImageFormats = map[string]bool{"png": true, "jpeg": true, "gif": true, "webp": true}

// bedrockUserBlocks translates user content. Converse takes images as
// bytes, so an image must be a base64 data URL.
func bedrockUserBlocks(content any) ([]any, error) {
	parts, ok := content.([]any)
	if !ok {
		texts, err := textParts(content)
		var out []any
		for _, t := range texts {
			out = append(out, map[string]any{"text": t})
		}
		return out, err
	}
	var out []any
	for _, p := range parts {
		part, _ := p.(map[string]any)
		switch part["type"] {
		case "text":
			if t, _ := part["text"].(string); t != "" {
				out = append(out, map[string]any{"text": t})
			}
		case "image_url":
			img, _ := part["image_url"].(map[string]any)
			u, _ := img["url"].(string)
			src, err := imageSource(u)
			if err != nil {
				return nil, err
			}
			if src["type"] != "base64" {
				return nil, errors.New("images must be base64 data URLs for a Bedrock model, not links")
			}
			mediaType, _ := src["media_type"].(string)
			format, ok := strings.CutPrefix(mediaType, "image/")
			if !ok || !bedrockImageFormats[format] {
				return nil, fmt.Errorf("image type %q is not supported; use png, jpeg, gif or webp", mediaType)
			}
			out = append(out, map[string]any{"image": map[string]any{"format": format, "source": map[string]any{"bytes": src["data"]}}})
		default:
			return nil, fmt.Errorf("content part %q is not supported for a Bedrock model", part["type"])
		}
	}
	return out, nil
}

// bedrockTools translates function tools and tool_choice. Converse has no
// "none" choice: without tool blocks in the conversation the tools are left
// out, which has the same effect; with them, Converse needs the tools, so
// the choice is dropped. parallel_tool_calls has no Converse equivalent.
func bedrockTools(req, out map[string]any, hasToolBlocks bool) ([]string, error) {
	list, _ := req["tools"].([]any)
	var tools []any
	for i, t := range list {
		tool, _ := t.(map[string]any)
		fn, _ := tool["function"].(map[string]any)
		if tool["type"] != "function" || fn == nil {
			return nil, unsupported("tools[%d]: only function tools are supported for a Bedrock model", i)
		}
		schema := fn["parameters"]
		if schema == nil {
			schema = map[string]any{"type": "object", "properties": map[string]any{}}
		}
		spec := map[string]any{"name": fn["name"], "inputSchema": map[string]any{"json": schema}}
		if d, _ := fn["description"].(string); d != "" {
			spec["description"] = d
		}
		if strict, _ := fn["strict"].(bool); strict {
			spec["strict"] = true
		}
		tools = append(tools, map[string]any{"toolSpec": spec})
	}
	var dropped []string
	if _, ok := req["parallel_tool_calls"]; ok && len(tools) > 0 {
		dropped = append(dropped, "parallel_tool_calls")
	}
	if len(tools) == 0 {
		return dropped, nil
	}
	cfg := map[string]any{"tools": tools}
	switch v := req["tool_choice"].(type) {
	case string:
		switch v {
		case "auto":
			cfg["toolChoice"] = map[string]any{"auto": map[string]any{}}
		case "required":
			cfg["toolChoice"] = map[string]any{"any": map[string]any{}}
		case "none":
			if !hasToolBlocks {
				return dropped, nil
			}
			dropped = append(dropped, "tool_choice")
		}
	case map[string]any:
		if fn, ok := v["function"].(map[string]any); ok {
			cfg["toolChoice"] = map[string]any{"tool": map[string]any{"name": fn["name"]}}
		}
	}
	out["toolConfig"] = cfg
	return dropped, nil
}

// bedrockOutputConfig maps reasoning_effort and a JSON schema
// response_format. Converse takes the schema as a JSON string.
func bedrockOutputConfig(req map[string]any) (map[string]any, error) {
	oc := map[string]any{}
	if e, _ := req["reasoning_effort"].(string); e != "" {
		if e == "minimal" || e == "none" {
			e = "low"
		}
		oc["effort"] = e
	}
	if rf, ok := req["response_format"].(map[string]any); ok {
		switch rf["type"] {
		case "json_schema":
			js, _ := rf["json_schema"].(map[string]any)
			if js["schema"] == nil {
				return nil, unsupported("response_format json_schema needs a schema")
			}
			schema, _ := json.Marshal(js["schema"])
			def := map[string]any{"schema": string(schema)}
			if name, _ := js["name"].(string); name != "" {
				def["name"] = name
			}
			oc["textFormat"] = map[string]any{"type": "json_schema", "structure": map[string]any{"jsonSchema": def}}
		case "text", nil:
		default:
			return nil, unsupported("response_format %v is not supported for a Bedrock model; use json_schema", rf["type"])
		}
	}
	return oc, nil
}

type bedrockUsage struct {
	InputTokens  int64 `json:"inputTokens"`
	OutputTokens int64 `json:"outputTokens"`
	CacheRead    int64 `json:"cacheReadInputTokens"`
	CacheWrite   int64 `json:"cacheWriteInputTokens"`
}

// usage converts Bedrock usage, where inputTokens excludes cached tokens
// when caching is on, into a total prompt count.
func (u bedrockUsage) usage() usage {
	return usage{
		PromptTokens:     u.InputTokens + u.CacheRead + u.CacheWrite,
		CompletionTokens: u.OutputTokens,
		CacheWriteTokens: u.CacheWrite,
		CacheReadTokens:  u.CacheRead,
	}
}

func bedrockFinishReason(stop string) string {
	switch stop {
	case "max_tokens", "model_context_window_exceeded":
		return "length"
	case "tool_use":
		return "tool_calls"
	case "guardrail_intervened", "content_filtered":
		return "content_filter"
	default: // end_turn, stop_sequence, malformed_*
		return "stop"
	}
}

// fromBedrock translates a Converse response into a chat completion.
// Reasoning blocks are not part of the OpenAI format and are left out.
func fromBedrock(b []byte, model string) ([]byte, usage, error) {
	var r struct {
		Output struct {
			Message struct {
				Content []struct {
					Text    *string `json:"text"`
					ToolUse *struct {
						ToolUseID string          `json:"toolUseId"`
						Name      string          `json:"name"`
						Input     json.RawMessage `json:"input"`
					} `json:"toolUse"`
				} `json:"content"`
			} `json:"message"`
		} `json:"output"`
		StopReason string       `json:"stopReason"`
		Usage      bedrockUsage `json:"usage"`
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return nil, usage{}, err
	}
	var text strings.Builder
	var calls []any
	for _, c := range r.Output.Message.Content {
		switch {
		case c.Text != nil:
			text.WriteString(*c.Text)
		case c.ToolUse != nil:
			args := string(c.ToolUse.Input)
			if strings.TrimSpace(args) == "" || args == "null" {
				args = "{}"
			}
			calls = append(calls, map[string]any{"id": c.ToolUse.ToolUseID, "type": "function",
				"function": map[string]any{"name": c.ToolUse.Name, "arguments": args}})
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
		"id": runctx.NewID("chatcmpl-"), "object": "chat.completion", "created": time.Now().Unix(), "model": model,
		"choices": []any{map[string]any{"index": 0, "message": msg, "finish_reason": bedrockFinishReason(r.StopReason)}},
		"usage":   openAIUsage(u),
	})
	return out, u, err
}

// eventMessage is one decoded AWS event-stream message.
type eventMessage struct {
	headers map[string]string // string-valued headers only
	payload []byte
}

var errEventCRC = errors.New("event stream checksum mismatch")

// maxEventSize bounds one event-stream message; Bedrock events are small.
const maxEventSize = 16 << 20

// readEvent reads one message in the AWS event-stream encoding: a prelude
// with the total and header lengths and its CRC32, headers, the payload,
// and a CRC32 of the whole message.
func readEvent(r io.Reader) (eventMessage, error) {
	var prelude [12]byte
	if _, err := io.ReadFull(r, prelude[:]); err != nil {
		return eventMessage{}, err
	}
	total := binary.BigEndian.Uint32(prelude[0:4])
	headersLen := binary.BigEndian.Uint32(prelude[4:8])
	if crc32.ChecksumIEEE(prelude[:8]) != binary.BigEndian.Uint32(prelude[8:12]) {
		return eventMessage{}, errEventCRC
	}
	if total < 16 || total > maxEventSize || headersLen > total-16 {
		return eventMessage{}, fmt.Errorf("event stream message of %d bytes with %d header bytes is invalid", total, headersLen)
	}
	rest := make([]byte, total-12)
	if _, err := io.ReadFull(r, rest); err != nil {
		return eventMessage{}, err
	}
	crc := crc32.NewIEEE()
	crc.Write(prelude[:])
	crc.Write(rest[:len(rest)-4])
	if crc.Sum32() != binary.BigEndian.Uint32(rest[len(rest)-4:]) {
		return eventMessage{}, errEventCRC
	}
	headers, err := parseEventHeaders(rest[:headersLen])
	if err != nil {
		return eventMessage{}, err
	}
	return eventMessage{headers: headers, payload: rest[headersLen : len(rest)-4]}, nil
}

// parseEventHeaders keeps string headers and skips the other value types.
func parseEventHeaders(b []byte) (map[string]string, error) {
	out := map[string]string{}
	short := errors.New("event stream header is truncated")
	for len(b) > 0 {
		n := int(b[0])
		if len(b) < 1+n+1 {
			return nil, short
		}
		name := string(b[1 : 1+n])
		typ := b[1+n]
		b = b[2+n:]
		var size int
		switch typ {
		case 0, 1: // true, false
			size = 0
		case 2: // byte
			size = 1
		case 3: // int16
			size = 2
		case 4: // int32
			size = 4
		case 5, 8: // int64, timestamp
			size = 8
		case 9: // uuid
			size = 16
		case 6, 7: // bytes, string: uint16 length first
			if len(b) < 2 {
				return nil, short
			}
			size = int(binary.BigEndian.Uint16(b[:2]))
			b = b[2:]
		default:
			return nil, fmt.Errorf("event stream header type %d is unknown", typ)
		}
		if len(b) < size {
			return nil, short
		}
		if typ == 7 {
			out[name] = string(b[:size])
		}
		b = b[size:]
	}
	return out, nil
}

// relayBedrockStream translates a ConverseStream event stream into chat
// completion chunks as it arrives. Usage comes in the metadata event after
// messageStop; the usage chunk and [DONE] follow it.
func relayBedrockStream(w http.ResponseWriter, body io.Reader, model string) usage {
	fl, _ := w.(http.Flusher)
	br := bufio.NewReaderSize(body, 64*1024)
	created := time.Now().Unix()
	id := runctx.NewID("chatcmpl-")
	var u bedrockUsage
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
	done := func() usage {
		_, _ = io.WriteString(w, "data: [DONE]\n\n")
		if fl != nil {
			fl.Flush()
		}
		return u.usage()
	}
	for {
		msg, err := readEvent(br)
		if err != nil {
			if !errors.Is(err, io.EOF) {
				emit(map[string]any{"error": map[string]any{"type": "upstream_stream_error", "message": err.Error()}})
			}
			return done()
		}
		if msg.headers[":message-type"] != "event" {
			var e struct {
				Message string `json:"message"`
			}
			_ = json.Unmarshal(msg.payload, &e)
			typ := msg.headers[":exception-type"]
			if typ == "" {
				typ = msg.headers[":error-code"]
			}
			emit(map[string]any{"error": map[string]any{"type": typ, "message": e.Message}})
			return done()
		}
		var ev struct {
			ContentBlockIndex int `json:"contentBlockIndex"`
			Start             struct {
				ToolUse *struct {
					ToolUseID string `json:"toolUseId"`
					Name      string `json:"name"`
				} `json:"toolUse"`
			} `json:"start"`
			Delta struct {
				Text    *string `json:"text"`
				ToolUse *struct {
					Input string `json:"input"`
				} `json:"toolUse"`
			} `json:"delta"`
			StopReason string        `json:"stopReason"`
			Usage      *bedrockUsage `json:"usage"`
		}
		if json.Unmarshal(msg.payload, &ev) != nil {
			continue
		}
		switch msg.headers[":event-type"] {
		case "messageStart":
			emit(chunk(map[string]any{"role": "assistant", "content": ""}, nil))
		case "contentBlockStart":
			if t := ev.Start.ToolUse; t != nil {
				i := len(toolIndex)
				toolIndex[ev.ContentBlockIndex] = i
				emit(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i, "id": t.ToolUseID,
					"type": "function", "function": map[string]any{"name": t.Name, "arguments": ""}}}}, nil))
			}
		case "contentBlockDelta":
			switch {
			case ev.Delta.Text != nil && *ev.Delta.Text != "":
				emit(chunk(map[string]any{"content": *ev.Delta.Text}, nil))
			case ev.Delta.ToolUse != nil && ev.Delta.ToolUse.Input != "":
				if i, ok := toolIndex[ev.ContentBlockIndex]; ok {
					emit(chunk(map[string]any{"tool_calls": []any{map[string]any{"index": i,
						"function": map[string]any{"arguments": ev.Delta.ToolUse.Input}}}}, nil))
				}
			}
		case "messageStop":
			emit(chunk(map[string]any{}, bedrockFinishReason(ev.StopReason)))
		case "metadata":
			if ev.Usage != nil {
				u = *ev.Usage
			}
			emit(map[string]any{"id": id, "object": "chat.completion.chunk", "created": created, "model": model,
				"choices": []any{}, "usage": openAIUsage(u.usage())})
			return done()
		}
	}
}
