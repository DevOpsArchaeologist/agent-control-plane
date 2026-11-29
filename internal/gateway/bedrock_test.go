// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/crc32"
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

// AWS's published event-stream test vectors, from
// github.com/aws/aws-sdk-go-v2 aws/protocol/eventstream/testdata
// (Apache-2.0): every header type, a message without headers, and a
// corrupted payload.
const (
	vectorAllHeaders = "000000cc000000af0fae64ca0a6576656e742d74797065040000a00c0c636f6e74656e742d747970650700106170706c69636174696f6e2f6a736f6e0a626f6f6c2066616c73650109626f6f6c207472756500046279746502cf08627974652062756606001449276d2061206c6974746c6520746561706f74210974696d657374616d70080000000000845fed05696e74313603002a05696e7436340500000000028757b20475756964090102030405060708090a0b0c0d0e0f107b27666f6f273a27626172277daba5f10c"
	vectorNoHeaders  = "0000001d00000000fd528c5a7b27666f6f273a27626172277dc3653936"
	vectorCorrupted  = "0000001d00000000fd528c5a5b27666f6f273a27626172277dc3653936"
)

func TestReadEventAWSVectors(t *testing.T) {
	read := func(h string) (eventMessage, error) {
		b, _ := hex.DecodeString(h)
		return readEvent(bytes.NewReader(b))
	}
	msg, err := read(vectorAllHeaders)
	if err != nil {
		t.Fatal(err)
	}
	if string(msg.payload) != "{'foo':'bar'}" || msg.headers["content-type"] != "application/json" || len(msg.headers) != 1 {
		t.Fatalf("all header types: payload %q headers %v", msg.payload, msg.headers)
	}
	if msg, err = read(vectorNoHeaders); err != nil || string(msg.payload) != "{'foo':'bar'}" || len(msg.headers) != 0 {
		t.Fatalf("no headers: %q %v %v", msg.payload, msg.headers, err)
	}
	if _, err := read(vectorCorrupted); !errors.Is(err, errEventCRC) {
		t.Fatalf("a corrupted payload must fail its checksum, got %v", err)
	}
}

// encodeEvent writes an event-stream message with string headers.
func encodeEvent(headers [][2]string, payload []byte) []byte {
	var h bytes.Buffer
	for _, kv := range headers {
		h.WriteByte(byte(len(kv[0])))
		h.WriteString(kv[0])
		h.WriteByte(7)
		_ = binary.Write(&h, binary.BigEndian, uint16(len(kv[1])))
		h.WriteString(kv[1])
	}
	total := 12 + h.Len() + len(payload) + 4
	var m bytes.Buffer
	_ = binary.Write(&m, binary.BigEndian, uint32(total))
	_ = binary.Write(&m, binary.BigEndian, uint32(h.Len()))
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))
	m.Write(h.Bytes())
	m.Write(payload)
	_ = binary.Write(&m, binary.BigEndian, crc32.ChecksumIEEE(m.Bytes()))
	return m.Bytes()
}

func TestReadEventRoundTripProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		var headers [][2]string
		want := map[string]string{}
		for i := rapid.IntRange(0, 5).Draw(t, "headers"); i > 0; i-- {
			name := rapid.StringMatching(`[a-z:-]{1,20}`).Draw(t, "name")
			value := rapid.StringN(0, 40, -1).Draw(t, "value")
			headers = append(headers, [2]string{name, value})
			want[name] = value
		}
		payload := []byte(rapid.StringN(0, 200, -1).Draw(t, "payload"))
		frame := encodeEvent(headers, payload)
		msg, err := readEvent(bytes.NewReader(frame))
		if err != nil {
			t.Fatalf("decode: %v", err)
		}
		if !bytes.Equal(msg.payload, payload) || fmt.Sprint(msg.headers) != fmt.Sprint(want) {
			t.Fatalf("round trip: got %q %v", msg.payload, msg.headers)
		}
		// Flipping any byte must be caught by a checksum or a length check.
		i := rapid.IntRange(0, len(frame)-1).Draw(t, "flip")
		bad := append([]byte(nil), frame...)
		bad[i] ^= 0x01
		if _, err := readEvent(bytes.NewReader(bad)); err == nil {
			t.Fatalf("a flipped byte at %d went unnoticed", i)
		}
	})
}

func bedrockTranslate(t *testing.T, m config.Model, req map[string]any) (map[string]any, string, []string) {
	t.Helper()
	b, _ := json.Marshal(req)
	out, id, dropped, err := toBedrock(b, m)
	if err != nil {
		t.Fatalf("translate: %v", err)
	}
	var got map[string]any
	if err := json.Unmarshal(out, &got); err != nil {
		t.Fatal(err)
	}
	return got, id, dropped
}

func TestToBedrock(t *testing.T) {
	got, id, dropped := bedrockTranslate(t, config.Model{PromptCache: true}, map[string]any{
		"model": "us.anthropic.claude-opus-5-5", "max_tokens": 800, "temperature": 0.3, "top_k": 5, "stop": []any{"END"},
		"reasoning_effort": "high", "parallel_tool_calls": false,
		"messages": []any{
			map[string]any{"role": "system", "content": "Be brief."},
			map[string]any{"role": "user", "content": []any{
				map[string]any{"type": "text", "text": "What is this?"},
				map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:image/jpeg;base64,/9j/4AAQ"}},
			}},
			map[string]any{"role": "assistant", "tool_calls": []any{
				map[string]any{"id": "tooluse_1", "type": "function", "function": map[string]any{"name": "lookup", "arguments": `{"q":"a"}`}},
			}},
			map[string]any{"role": "tool", "tool_call_id": "tooluse_1", "content": "result a"},
		},
		"tools":       []any{map[string]any{"type": "function", "function": map[string]any{"name": "lookup", "description": "Look up", "parameters": map[string]any{"type": "object"}}}},
		"tool_choice": "required",
		"response_format": map[string]any{"type": "json_schema", "json_schema": map[string]any{
			"name": "answer", "schema": map[string]any{"type": "object", "properties": map[string]any{"a": map[string]any{"type": "string"}}}}},
	})
	if id != "us.anthropic.claude-opus-5-5" || got["model"] != nil {
		t.Fatalf("model id %q goes in the URL, not the body: %v", id, got["model"])
	}
	if jsonOf(dropped) != `["top_k","parallel_tool_calls"]` {
		t.Fatalf("dropped %v", dropped)
	}
	if jsonOf(got["inferenceConfig"]) != `{"maxTokens":800,"stopSequences":["END"],"temperature":0.3}` {
		t.Fatalf("inferenceConfig: %s", jsonOf(got["inferenceConfig"]))
	}
	if jsonOf(got["system"]) != `[{"text":"Be brief."},{"cachePoint":{"type":"default"}}]` {
		t.Fatalf("system: %s", jsonOf(got["system"]))
	}
	msgs := got["messages"].([]any)
	if len(msgs) != 3 {
		t.Fatalf("messages: %s", jsonOf(msgs))
	}
	if jsonOf(msgs[0]) != `{"content":[{"text":"What is this?"},{"image":{"format":"jpeg","source":{"bytes":"/9j/4AAQ"}}}],"role":"user"}` {
		t.Fatalf("user: %s", jsonOf(msgs[0]))
	}
	if jsonOf(msgs[1]) != `{"content":[{"toolUse":{"input":{"q":"a"},"name":"lookup","toolUseId":"tooluse_1"}}],"role":"assistant"}` {
		t.Fatalf("assistant: %s", jsonOf(msgs[1]))
	}
	if jsonOf(msgs[2]) != `{"content":[{"toolResult":{"content":[{"text":"result a"}],"toolUseId":"tooluse_1"}},{"cachePoint":{"type":"default"}}],"role":"user"}` {
		t.Fatalf("tool result with the conversation cache point: %s", jsonOf(msgs[2]))
	}
	if jsonOf(got["toolConfig"]) != `{"toolChoice":{"any":{}},"tools":[{"toolSpec":{"description":"Look up","inputSchema":{"json":{"type":"object"}},"name":"lookup"}}]}` {
		t.Fatalf("toolConfig: %s", jsonOf(got["toolConfig"]))
	}
	if jsonOf(got["outputConfig"]) != `{"effort":"high","textFormat":{"structure":{"jsonSchema":{"name":"answer","schema":"{\"properties\":{\"a\":{\"type\":\"string\"}},\"type\":\"object\"}"}},"type":"json_schema"}}` {
		t.Fatalf("outputConfig, with the schema as a JSON string: %s", jsonOf(got["outputConfig"]))
	}
}

// Converse has no "none" tool choice. Without tool blocks the tools are
// left out; with them Converse needs the tools, so the choice is dropped.
func TestToBedrockToolChoiceNone(t *testing.T) {
	tools := []any{map[string]any{"type": "function", "function": map[string]any{"name": "f"}}}
	fresh, _, dropped := bedrockTranslate(t, config.Model{}, map[string]any{"model": "m", "tool_choice": "none", "tools": tools,
		"messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if fresh["toolConfig"] != nil || len(dropped) != 0 {
		t.Fatalf("no tool blocks: tools left out, nothing dropped: %v %v", fresh["toolConfig"], dropped)
	}
	midway, _, dropped := bedrockTranslate(t, config.Model{}, map[string]any{"model": "m", "tool_choice": "none", "tools": tools,
		"messages": []any{
			map[string]any{"role": "user", "content": "hi"},
			map[string]any{"role": "assistant", "tool_calls": []any{map[string]any{"id": "t1", "function": map[string]any{"name": "f", "arguments": "{}"}}}},
			map[string]any{"role": "tool", "tool_call_id": "t1", "content": ""},
		}})
	if midway["toolConfig"] == nil || jsonOf(dropped) != `["tool_choice"]` {
		t.Fatalf("tool blocks present: tools kept, choice dropped: %v %v", midway["toolConfig"], dropped)
	}
	last := midway["messages"].([]any)[2].(map[string]any)
	if !strings.Contains(jsonOf(last), `"content":[{"json":{}}]`) {
		t.Fatalf("an empty tool result still has content: %s", jsonOf(last))
	}
}

func TestToBedrockRefusesWhatItCannotExpress(t *testing.T) {
	user := []any{map[string]any{"role": "user", "content": "hi"}}
	img := func(url string) []any {
		return []any{map[string]any{"role": "user", "content": []any{map[string]any{"type": "image_url", "image_url": map[string]any{"url": url}}}}}
	}
	cases := map[string]map[string]any{
		"n must be 1":            {"n": 3, "messages": user},
		"use json_schema":        {"response_format": map[string]any{"type": "json_object"}, "messages": user},
		"not links":              {"messages": img("https://example.com/a.png")},
		`image type "image/bmp"`: {"messages": img("data:image/bmp;base64,Qk0=")},
		"only function tools":    {"tools": []any{map[string]any{"type": "code_interpreter"}}, "messages": user},
	}
	for want, req := range cases {
		req["model"] = "m"
		b, _ := json.Marshal(req)
		_, _, _, err := toBedrock(b, config.Model{})
		var ue *unsupportedError
		if !errors.As(err, &ue) || !strings.Contains(ue.msg, want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestBedrockURL(t *testing.T) {
	if got := bedrockURL("https://bedrock-runtime.us-east-1.amazonaws.com/", "us.anthropic.claude-opus-5-5", false); got != "https://bedrock-runtime.us-east-1.amazonaws.com/model/us.anthropic.claude-opus-5-5/converse" {
		t.Fatal(got)
	}
	arn := "arn:aws:bedrock:us-east-1:123456789012:inference-profile/us.meta.llama4"
	if got := bedrockURL("https://b", arn, true); got != "https://b/model/arn:aws:bedrock:us-east-1:123456789012:inference-profile%2Fus.meta.llama4/converse-stream" {
		t.Fatalf("an ARN is one escaped path segment: %s", got)
	}
}

func TestFromBedrock(t *testing.T) {
	out, u, err := fromBedrock([]byte(`{"output":{"message":{"role":"assistant","content":[
		{"reasoningContent":{"reasoningText":{"text":"hmm"}}},{"text":"Checking."},
		{"toolUse":{"toolUseId":"tooluse_7","name":"lookup","input":{"q":"a"}}}]}},
		"stopReason":"tool_use","usage":{"inputTokens":100,"outputTokens":40,"totalTokens":5340,"cacheReadInputTokens":5000,"cacheWriteInputTokens":200}}`), "us.anthropic.claude-opus-5-5")
	if err != nil {
		t.Fatal(err)
	}
	if u.PromptTokens != 5300 || u.CacheReadTokens != 5000 || u.CacheWriteTokens != 200 || u.CompletionTokens != 40 {
		t.Fatalf("usage: %+v", u)
	}
	s := string(out)
	for _, want := range []string{`"content":"Checking."`, `"finish_reason":"tool_calls"`, `"arguments":"{\"q\":\"a\"}"`,
		`"id":"tooluse_7"`, `"model":"us.anthropic.claude-opus-5-5"`, `"cached_tokens":5000`} {
		if !strings.Contains(s, want) {
			t.Fatalf("missing %s in %s", want, s)
		}
	}
	if strings.Contains(s, "hmm") {
		t.Fatal("reasoning is not returned")
	}
	for stop, want := range map[string]string{"end_turn": "stop", "max_tokens": "length", "guardrail_intervened": "content_filter", "content_filtered": "content_filter"} {
		if got := bedrockFinishReason(stop); got != want {
			t.Errorf("%s -> %s, want %s", stop, got, want)
		}
	}
}

// fakeBedrock stands in for bedrock-runtime: it requires the bearer API key
// and the Converse path for the model, and keeps the last request.
type fakeBedrock struct {
	srv  *httptest.Server
	mu   sync.Mutex
	path string
	body map[string]any
	hdr  http.Header
}

func newFakeBedrock(t *testing.T, reply func(w http.ResponseWriter, stream bool)) *fakeBedrock {
	t.Helper()
	f := &fakeBedrock{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		f.mu.Lock()
		f.path, f.body, f.hdr = r.URL.EscapedPath(), body, r.Header.Clone()
		f.mu.Unlock()
		if r.Header.Get("Authorization") != "Bearer bedrock-key" {
			w.Header().Set("x-amzn-ErrorType", "UnrecognizedClientException")
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, `{"message":"The security token included in the request is invalid."}`)
			return
		}
		switch r.URL.EscapedPath() {
		case "/model/us.anthropic.claude-opus-5-5/converse":
			reply(w, false)
		case "/model/us.anthropic.claude-opus-5-5/converse-stream":
			reply(w, true)
		default:
			http.Error(w, "wrong path", http.StatusNotFound)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func bedrockYAML(url string) string {
	return providerAgents + fmt.Sprintf(`
models:
  - name: claude
    upstream_model: us.anthropic.claude-opus-5-5
    api: bedrock
    prompt_cache: true
    backends: ["%s"]
    api_key_env: BEDROCK_KEY
    external: true
    price_input_per_m: 4
    price_output_per_m: 20
    price_cache_read_per_m: 0.2
`, url)
}

func TestBedrockModelEndToEnd(t *testing.T) {
	t.Setenv("BEDROCK_KEY", "bedrock-key")
	br := newFakeBedrock(t, func(w http.ResponseWriter, _ bool) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"output":{"message":{"role":"assistant","content":[{"text":"Order 8812 shipped."}]}},
			"stopReason":"end_turn","usage":{"inputTokens":1000,"outputTokens":500,"totalTokens":21500,"cacheReadInputTokens":20000,"cacheWriteInputTokens":0},
			"metrics":{"latencyMs":420}}`)
	})
	h := newHarness(t, bedrockYAML(br.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "br-e2e", map[string]any{
		"model": "claude", "top_k": 3,
		"messages": []any{map[string]any{"role": "system", "content": "You are support."}, map[string]any{"role": "user", "content": "Where is 8812?"}}})
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(b), `"content":"Order 8812 shipped."`) {
		t.Fatalf("status %d: %s", resp.StatusCode, b)
	}
	if resp.Header.Get(HeaderDroppedParams) != "top_k" {
		t.Fatalf("dropped params header: %q", resp.Header.Get(HeaderDroppedParams))
	}
	br.mu.Lock()
	body, hdr := br.body, br.hdr
	br.mu.Unlock()
	if body["system"] == nil || body["messages"] == nil || body["model"] != nil {
		t.Fatalf("translated request: %s", jsonOf(body))
	}
	if hdr.Get(runctx.HeaderRunID) != "" || hdr.Get(runctx.HeaderUserID) != "" {
		t.Fatalf("an external Bedrock model gets no run headers: %v", hdr)
	}
	ev := h.events("br-e2e", ledger.LLMCall)
	if len(ev) != 1 || ev[0].TokensIn != 21000 {
		t.Fatalf("ledger: %+v", ev)
	}
	// 1,000 uncached x $4 + 20,000 cached x $0.20 + 500 out x $20, per million
	if want := (1000*4.0 + 20000*0.2 + 500*20.0) / 1e6; math.Abs(ev[0].CostUSD-want) > 1e-12 {
		t.Fatalf("cost %v, want %v", ev[0].CostUSD, want)
	}
}

func TestBedrockModelStreaming(t *testing.T) {
	t.Setenv("BEDROCK_KEY", "bedrock-key")
	event := func(typ, payload string) []byte {
		return encodeEvent([][2]string{{":event-type", typ}, {":content-type", "application/json"}, {":message-type", "event"}}, []byte(payload))
	}
	br := newFakeBedrock(t, func(w http.ResponseWriter, stream bool) {
		if !stream {
			http.Error(w, "expected converse-stream", http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/vnd.amazon.eventstream")
		for _, e := range [][]byte{
			event("messageStart", `{"role":"assistant"}`),
			event("contentBlockDelta", `{"contentBlockIndex":0,"delta":{"reasoningContent":{"text":"hmm"}}}`),
			event("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"Let me "}}`),
			event("contentBlockDelta", `{"contentBlockIndex":1,"delta":{"text":"check."}}`),
			event("contentBlockStart", `{"contentBlockIndex":2,"start":{"toolUse":{"toolUseId":"tooluse_3","name":"lookup"}}}`),
			event("contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"{\"q\":"}}}`),
			event("contentBlockDelta", `{"contentBlockIndex":2,"delta":{"toolUse":{"input":"\"8812\"}"}}}`),
			event("contentBlockStop", `{"contentBlockIndex":2}`),
			event("messageStop", `{"stopReason":"tool_use"}`),
			event("metadata", `{"usage":{"inputTokens":50,"outputTokens":30,"totalTokens":4080,"cacheReadInputTokens":4000},"metrics":{"latencyMs":300}}`),
		} {
			_, _ = w.Write(e)
		}
	})
	h := newHarness(t, bedrockYAML(br.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "br-stream", map[string]any{
		"model": "claude", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "Where is 8812?"}}})
	if resp.StatusCode != http.StatusOK || !strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		t.Fatalf("status %d type %q: %s", resp.StatusCode, resp.Header.Get("Content-Type"), b)
	}
	text, args, finish, toolID, prompt, completion, done := parseChunks(t, b)
	if text != "Let me check." || toolID != "tooluse_3" || args != `{"q":"8812"}` || finish != "tool_calls" || !done {
		t.Fatalf("stream: %q %q %q %q done=%v\n%s", text, toolID, args, finish, done, b)
	}
	if prompt != 4050 || completion != 30 {
		t.Fatalf("usage chunk: %d %d", prompt, completion)
	}
	if ev := h.events("br-stream", ledger.LLMCall); len(ev) != 1 || ev[0].TokensIn != 4050 || ev[0].TokensOut != 30 {
		t.Fatalf("ledger: %+v", ev)
	}
}

func TestBedrockStreamException(t *testing.T) {
	t.Setenv("BEDROCK_KEY", "bedrock-key")
	br := newFakeBedrock(t, func(w http.ResponseWriter, _ bool) {
		_, _ = w.Write(encodeEvent([][2]string{{":event-type", "messageStart"}, {":message-type", "event"}}, []byte(`{"role":"assistant"}`)))
		_, _ = w.Write(encodeEvent([][2]string{{":exception-type", "throttlingException"}, {":message-type", "exception"}},
			[]byte(`{"message":"Too many requests"}`)))
	})
	h := newHarness(t, bedrockYAML(br.srv.URL))
	_, b := h.post(t, "/v1/chat/completions", "key-a", "br-exc", map[string]any{
		"model": "claude", "stream": true, "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if !strings.Contains(string(b), `"type":"throttlingException"`) || !strings.Contains(string(b), "Too many requests") || !strings.HasSuffix(string(b), "data: [DONE]\n\n") {
		t.Fatalf("a mid-stream exception reaches the agent, then the stream ends: %s", b)
	}
}

func TestBedrockErrorsPassThrough(t *testing.T) {
	t.Setenv("BEDROCK_KEY", "wrong")
	br := newFakeBedrock(t, func(http.ResponseWriter, bool) {})
	h := newHarness(t, bedrockYAML(br.srv.URL))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "br-403", map[string]any{
		"model": "claude", "messages": []any{map[string]any{"role": "user", "content": "hi"}}})
	if resp.StatusCode != http.StatusForbidden || !strings.Contains(string(b), "security token") {
		t.Fatalf("the provider's error reaches the agent: %d %s", resp.StatusCode, b)
	}
}

// parseChunks reads an OpenAI chat completion stream.
func parseChunks(t *testing.T, b []byte) (text, args, finish, toolID string, prompt, completion int64, done bool) {
	t.Helper()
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
			prompt, completion = c.Usage.PromptTokens, c.Usage.CompletionTokens
		}
	}
	return
}
