// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"agentgw/internal/ledger"
	"agentgw/internal/runctx"
)

// flaky answers with the given statuses in order, then 200 with a chat
// completion, and counts requests.
type flaky struct {
	srv  *httptest.Server
	hits atomic.Int32
}

func newFlaky(t *testing.T, retryAfter string, statuses ...int) *flaky {
	f := &flaky{}
	f.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := int(f.hits.Add(1))
		if n <= len(statuses) {
			if retryAfter != "" {
				w.Header().Set("Retry-After", retryAfter)
			}
			w.WriteHeader(statuses[n-1])
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"choices":[{"message":{"role":"assistant","content":"from %s"}}],"usage":{"prompt_tokens":10,"completion_tokens":5}}`, r.Host)
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func reliabilityYAML(models string) string {
	return `
defaults: {max_steps: 50, max_cost_usd: 100}
agents:
  - {id: a, api_key_env: KEY_A}
models:
` + models
}

func detail(e ledger.Event, k string) string {
	if e.Detail == nil || e.Detail[k] == nil {
		return ""
	}
	return fmt.Sprint(e.Detail[k])
}

// A rate-limited provider with one endpoint is retried with backoff, and
// the retries stay inside one run step.
func TestRetryRecoversFromRateLimit(t *testing.T) {
	up := newFlaky(t, "0", 429, 503)
	h := newHarness(t, reliabilityYAML(fmt.Sprintf(`
  - name: main
    backends: [%s/v1]
    retry: {attempts: 2, backoff: 1ms, max_backoff: 10ms}
`, up.srv.URL)))
	resp, b := h.post(t, "/v1/chat/completions", "key-a", "r1", chat("hi"))
	if resp.StatusCode != http.StatusOK || up.hits.Load() != 3 {
		t.Fatalf("status %d after %d upstream hits: %s", resp.StatusCode, up.hits.Load(), b)
	}
	if resp.Header.Get(HeaderStep) != "1" {
		t.Fatalf("retries must not add steps: step %s", resp.Header.Get(HeaderStep))
	}
	ev := h.events("r1", ledger.LLMCall)
	if len(ev) != 1 || detail(ev[0], "retries") != "2" {
		t.Fatalf("ledger must record 2 retries: %+v", ev)
	}
}

// When the provider asks to wait longer than max_backoff, the gateway
// fails fast instead of sleeping or hammering it.
func TestRetryStopsWhenRetryAfterIsTooLong(t *testing.T) {
	up := newFlaky(t, "60", 429, 429, 429)
	h := newHarness(t, reliabilityYAML(fmt.Sprintf(`
  - name: main
    backends: [%s/v1]
    retry: {attempts: 3, backoff: 1ms, max_backoff: 1s}
`, up.srv.URL)))
	resp, _ := h.post(t, "/v1/chat/completions", "key-a", "r1", chat("hi"))
	if resp.StatusCode != http.StatusBadGateway || up.hits.Load() != 1 {
		t.Fatalf("want one attempt then 502, got %d after %d hits", resp.StatusCode, up.hits.Load())
	}
}

// Client errors are the agent's to fix; retrying them only burns budget.
func TestRetrySkipsClientErrors(t *testing.T) {
	up := newFlaky(t, "", 400)
	h := newHarness(t, reliabilityYAML(fmt.Sprintf(`
  - name: main
    backends: [%s/v1]
    retry: {attempts: 3, backoff: 1ms}
`, up.srv.URL)))
	resp, _ := h.post(t, "/v1/chat/completions", "key-a", "r1", chat("hi"))
	if resp.StatusCode != http.StatusBadRequest || up.hits.Load() != 1 {
		t.Fatalf("400 must pass through once, got %d after %d hits", resp.StatusCode, up.hits.Load())
	}
}

func TestServiceRetry(t *testing.T) {
	up := newFlaky(t, "", 503)
	h := newHarness(t, `
defaults: {max_steps: 50, max_cost_usd: 100}
agents:
  - {id: a, api_key_env: KEY_A, allowed_services: [ocr]}
services:
  - name: ocr
    backends: [`+up.srv.URL+`]
    paths: [/v1/ocr]
    retry: {attempts: 1, backoff: 1ms}
`)
	resp, b := h.post(t, "/services/ocr/v1/ocr", "key-a", "r1", map[string]any{"image": "x"})
	if resp.StatusCode != http.StatusOK || up.hits.Load() != 2 {
		t.Fatalf("service must be retried: %d after %d hits: %s", resp.StatusCode, up.hits.Load(), b)
	}
}

// A routed model sends each run to one target by weight, and the run stays
// on that target for every call.
func TestRoutedModelPinsEachRun(t *testing.T) {
	big, small := newFlaky(t, ""), newFlaky(t, "")
	h := newHarness(t, reliabilityYAML(fmt.Sprintf(`
  - {name: big, backends: [%s/v1]}
  - {name: small, backends: [%s/v1]}
  - name: main
    targets: [{model: big, weight: 50}, {model: small, weight: 50}]
`, big.srv.URL, small.srv.URL)))
	served := map[string]int{}
	for i := 0; i < 30; i++ {
		run := fmt.Sprintf("run-%d", i)
		var first string
		for j := 0; j < 3; j++ {
			_, b := h.post(t, "/v1/chat/completions", "key-a", run, chat(fmt.Sprintf("step %d", j)))
			if first == "" {
				first = string(b)
			} else if string(b) != first {
				t.Fatalf("%s moved between models: %s then %s", run, first, b)
			}
		}
		ev := h.events(run, ledger.LLMCall)
		if len(ev) != 3 || detail(ev[0], "routed_from") != "main" || (ev[0].Target != "big" && ev[0].Target != "small") {
			t.Fatalf("ledger must name the target and the route: %+v", ev)
		}
		served[ev[0].Target]++
	}
	if served["big"] == 0 || served["small"] == 0 {
		t.Fatalf("both targets must get runs: %v", served)
	}
}

func postWithHeaders(t *testing.T, h *harness, run string, body any, hdr map[string]string) (*http.Response, []byte) {
	t.Helper()
	b, _ := json.Marshal(body)
	req, _ := http.NewRequest(http.MethodPost, h.gw.URL+"/v1/chat/completions", bytes.NewReader(b))
	req.Header.Set("Authorization", "Bearer key-a")
	req.Header.Set(runctx.HeaderRunID, run)
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

// An identical request is answered from the cache at no cost, but still
// counts as a step, so loop detection keeps working.
func TestCacheServesIdenticalRequests(t *testing.T) {
	up := newFlaky(t, "")
	h := newHarness(t, reliabilityYAML(fmt.Sprintf(`
  - name: main
    backends: [%s/v1]
    price_input_per_m: 1
    cache: {ttl: 1m}
`, up.srv.URL)))
	r1, b1 := h.post(t, "/v1/chat/completions", "key-a", "c1", chat("what is 2+2"))
	r2, b2 := h.post(t, "/v1/chat/completions", "key-a", "c2", chat("what is 2+2"))
	if r1.Header.Get(HeaderCache) != "miss" || r2.Header.Get(HeaderCache) != "hit" || string(b1) != string(b2) || up.hits.Load() != 1 {
		t.Fatalf("second call must hit the cache: %q %q hits=%d", r1.Header.Get(HeaderCache), r2.Header.Get(HeaderCache), up.hits.Load())
	}
	ev := h.events("c2", ledger.LLMCall)
	if len(ev) != 1 || ev[0].CostUSD != 0 || detail(ev[0], "cache") != "hit" {
		t.Fatalf("cache hit must be free and recorded: %+v", ev)
	}
	if r, _ := h.post(t, "/v1/chat/completions", "key-a", "c3", chat("what is 3+3")); r.Header.Get(HeaderCache) != "miss" {
		t.Fatal("a different prompt must miss")
	}
	if r, _ := postWithHeaders(t, h, "c4", chat("what is 2+2"), map[string]string{"Cache-Control": "no-cache"}); r.Header.Get(HeaderCache) != "miss" || up.hits.Load() != 3 {
		t.Fatalf("Cache-Control: no-cache must skip the cache: %q hits=%d", r.Header.Get(HeaderCache), up.hits.Load())
	}
	stream := chat("what is 2+2")
	stream["stream"] = true
	if r, _ := h.post(t, "/v1/chat/completions", "key-a", "c5", stream); r.Header.Get(HeaderCache) == "hit" {
		t.Fatal("streaming requests are never served from the cache")
	}

	var halted bool
	for i := 0; i < 6 && !halted; i++ {
		r, _ := h.post(t, "/v1/chat/completions", "key-a", "loop", chat("same again"))
		halted = r.StatusCode == http.StatusTooManyRequests
	}
	if !halted {
		t.Fatal("a loop served from the cache must still be halted")
	}
}
