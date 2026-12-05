// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/router"
	"agentgw/internal/runctx"
)

// The overhead benchmarks send the same chat completion straight to a
// stand-in model and through agentgw, so the difference is what the gateway
// adds. Run them with `make bench`; docs/BENCHMARKS.md explains the numbers.

const benchReply = `{"model":"m","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1000,"completion_tokens":500}}`

var benchRequest = []byte(`{"model":"main","messages":[{"role":"user","content":"Summarize order 8812 for the customer."}]}`)

func benchModel(b *testing.B) string {
	b.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, benchReply)
	}))
	b.Cleanup(srv.Close)
	return srv.URL
}

// benchControls turns on every per-call control a request passes through:
// run budgets with loop detection, a rate limit, a quota and a guardrail
// check on the prompt. Limits are high enough never to refuse.
const benchControls = `
defaults: {max_steps: 1000000, max_cost_usd: 1000000}
loop_detection: {cycle_repeats: 3, repeat_threshold: 50, window: 20, action: halt}
rate_limits:
  - {name: rpm, scope: agent, requests_per_minute: 1000000000, tokens_per_minute: 1000000000000}
quotas:
  - {name: day, scope: agent, period: day, max_requests: 1000000000}
guardrails:
  checks:
    - {name: no-keys, stages: [llm_input], regex: "AKIA[0-9A-Z]{16}"}
`

func benchGateway(b *testing.B, model string, controls bool) string {
	b.Helper()
	b.Setenv("BENCH_KEY", "bench-key")
	yaml := fmt.Sprintf(`
agents:
  - {id: bench, api_key_env: BENCH_KEY}
models:
  - name: main
    upstream_model: m
    backends: [%s/v1]
    price_input_per_m: 1
    price_output_per_m: 2
`, model)
	if controls {
		yaml += benchControls
	}
	cfg, err := config.Parse([]byte(yaml))
	if err != nil {
		b.Fatal(err)
	}
	auth, err := runctx.NewAuthenticator(cfg)
	if err != nil {
		b.Fatal(err)
	}
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	gw, err := New(cfg, auth, governor.New(cfg), ledger.New(nil), router.New(cfg), log)
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(gw.Close)
	srv := httptest.NewServer(gw.Handler())
	b.Cleanup(srv.Close)
	return srv.URL
}

// measure sends b.N requests one after another, each in a new run, and
// reports the 50th and 99th percentile latency in microseconds.
func measure(b *testing.B, url string, viaGateway bool) {
	b.Helper()
	client := &http.Client{Transport: &http.Transport{MaxIdleConnsPerHost: 4}}
	b.Cleanup(client.CloseIdleConnections)
	send := func(i int) time.Duration {
		req, _ := http.NewRequest(http.MethodPost, url+"/v1/chat/completions", bytes.NewReader(benchRequest))
		req.Header.Set("Content-Type", "application/json")
		if viaGateway {
			req.Header.Set("Authorization", "Bearer bench-key")
			req.Header.Set(runctx.HeaderRunID, fmt.Sprintf("bench-%d", i))
		}
		start := time.Now()
		resp, err := client.Do(req)
		if err != nil {
			b.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		took := time.Since(start)
		if resp.StatusCode != http.StatusOK {
			b.Fatalf("request %d: status %d", i, resp.StatusCode)
		}
		return took
	}
	for i := range 50 { // warm connections and code paths
		send(-1 - i)
	}
	var took []time.Duration
	i := 0
	for b.Loop() {
		took = append(took, send(i))
		i++
	}
	slices.Sort(took)
	pct := func(p float64) float64 {
		return float64(took[int(p*float64(len(took)-1))].Nanoseconds()) / 1e3
	}
	b.ReportMetric(pct(0.50), "p50-µs")
	b.ReportMetric(pct(0.99), "p99-µs")
}

func BenchmarkOverheadDirect(b *testing.B) {
	measure(b, benchModel(b), false)
}

func BenchmarkOverheadGateway(b *testing.B) {
	measure(b, benchGateway(b, benchModel(b), false), true)
}

func BenchmarkOverheadGatewayAllControls(b *testing.B) {
	measure(b, benchGateway(b, benchModel(b), true), true)
}
