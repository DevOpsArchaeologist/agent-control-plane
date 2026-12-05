// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package otlp exports ledger events to an OpenTelemetry collector over
// OTLP/HTTP with JSON encoding. Every event becomes a log record, which a
// collector can forward to a SIEM. Every model, tool, service and agent call
// also becomes a span with OpenTelemetry GenAI attributes, joined to the
// caller's trace through the traceparent agentgw already propagates.
//
// It is hand-written against the OTLP JSON format so the gateway takes no
// SDK dependency.
package otlp

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/ledger"
)

const batchSize = 512

// Exporter is a ledger.Sink. Writes never block: when the queue is full,
// events are dropped and counted, and the primary sink still has them.
type Exporter struct {
	endpoint string
	headers  map[string]string
	logs     bool
	traces   bool
	client   *http.Client
	timeout  time.Duration
	interval time.Duration
	queue    chan ledger.Event
	done     chan struct{}
	dropped  atomic.Int64
	failed   atomic.Int64
	once     sync.Once
}

// New starts an exporter. A nil client uses http.DefaultClient.
func New(cfg *config.OTLP, client *http.Client) *Exporter {
	if client == nil {
		client = http.DefaultClient
	}
	x := &Exporter{
		endpoint: strings.TrimRight(cfg.Endpoint, "/"),
		headers:  parseHeaders(os.Getenv(cfg.HeadersEnv)),
		logs:     cfg.LogsOn(), traces: cfg.TracesOn(),
		client: client, timeout: cfg.Timeout.Duration, interval: cfg.FlushInterval.Duration,
		queue: make(chan ledger.Event, 8192), done: make(chan struct{}),
	}
	go x.run()
	return x
}

// parseHeaders reads "k1=v1,k2=v2", the OTEL_EXPORTER_OTLP_HEADERS format.
func parseHeaders(s string) map[string]string {
	h := map[string]string{}
	for _, part := range strings.Split(s, ",") {
		if k, v, ok := strings.Cut(part, "="); ok && strings.TrimSpace(k) != "" {
			h[strings.TrimSpace(k)] = strings.TrimSpace(v)
		}
	}
	return h
}

// Write queues an event for export.
func (x *Exporter) Write(e ledger.Event) error {
	select {
	case x.queue <- e:
	default:
		x.dropped.Add(1)
	}
	return nil
}

// Close sends what is queued and stops the exporter.
func (x *Exporter) Close() error {
	x.once.Do(func() { close(x.queue) })
	<-x.done
	if n := x.failed.Load(); n > 0 {
		return fmt.Errorf("otlp: %d export requests failed, %d events dropped", n, x.dropped.Load())
	}
	return nil
}

func (x *Exporter) run() {
	defer close(x.done)
	t := time.NewTicker(x.interval)
	defer t.Stop()
	var batch []ledger.Event
	flush := func() {
		if len(batch) > 0 {
			x.send(batch)
			batch = nil
		}
	}
	for {
		select {
		case e, ok := <-x.queue:
			if !ok {
				flush()
				return
			}
			if batch = append(batch, e); len(batch) >= batchSize {
				flush()
			}
		case <-t.C:
			flush()
		}
	}
}

func (x *Exporter) send(batch []ledger.Event) {
	if x.logs {
		x.post("/v1/logs", Logs(batch))
	}
	if x.traces {
		if p := Traces(batch); !bytes.Contains(p, []byte(`"spans":[]`)) {
			x.post("/v1/traces", p)
		}
	}
}

func (x *Exporter) post(path string, body []byte) {
	ctx, cancel := context.WithTimeout(context.Background(), x.timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, x.endpoint+path, bytes.NewReader(body))
	if err != nil {
		x.failed.Add(1)
		return
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range x.headers {
		req.Header.Set(k, v)
	}
	resp, err := x.client.Do(req)
	if err != nil {
		x.failed.Add(1)
		return
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<16))
	_ = resp.Body.Close()
	if resp.StatusCode >= 300 {
		x.failed.Add(1)
	}
}

// Dropped reports how many events were dropped because the queue was full.
func (x *Exporter) Dropped() int64 { return x.dropped.Load() }

type attr struct {
	Key   string         `json:"key"`
	Value map[string]any `json:"value"`
}

func str(k, v string) attr { return attr{k, map[string]any{"stringValue": v}} }

// OTLP JSON encodes 64-bit integers as strings.
func num(k string, v int64) attr {
	return attr{k, map[string]any{"intValue": strconv.FormatInt(v, 10)}}
}

func dbl(k string, v float64) attr { return attr{k, map[string]any{"doubleValue": v}} }

var resource = map[string]any{"attributes": []attr{str("service.name", "agentgw")}}

func isCall(typ string) bool {
	switch typ {
	case ledger.LLMCall, ledger.ToolCall, ledger.ServiceCall, ledger.A2ACall:
		return true
	}
	return false
}

func warning(typ string) bool {
	for _, s := range []string{"deny", "halt", "exceeded", "blocked", "mismatch", "limited", "alert", "loop_warn"} {
		if strings.Contains(typ, s) {
			return true
		}
	}
	return false
}

// eventAttrs lists an event's fields as agentgw.* attributes.
func eventAttrs(e ledger.Event) []attr {
	as := []attr{str("agentgw.run_id", e.RunID), str("agentgw.agent_id", e.AgentID)}
	for _, f := range []struct{ k, v string }{
		{"agentgw.root_agent_id", e.RootAgentID}, {"agentgw.parent_agent_id", e.ParentAgentID},
		{"agentgw.tenant_id", e.TenantID}, {"agentgw.application_id", e.ApplicationID},
		{"agentgw.root_application_id", e.RootApplicationID}, {"agentgw.user_id", e.UserID},
		{"agentgw.user_issuer", e.UserIssuer}, {"agentgw.user_subject", e.UserSubject},
		{"agentgw.decision_id", e.DecisionID}, {"agentgw.policy_version", e.PolicyVersion},
		{"agentgw.target", e.Target}, {"agentgw.backend", e.Backend},
		{"agentgw.status", e.Status}, {"agentgw.reason", e.Reason}, {"agentgw.fingerprint", e.Fingerprint},
	} {
		if f.v != "" {
			as = append(as, str(f.k, f.v))
		}
	}
	for _, f := range []struct {
		k string
		v int64
	}{{"agentgw.step", int64(e.Step)}, {"agentgw.tokens_in", e.TokensIn}, {"agentgw.tokens_out", e.TokensOut}, {"agentgw.latency_ms", e.LatencyMS}} {
		if f.v != 0 {
			as = append(as, num(f.k, f.v))
		}
	}
	if e.CostUSD != 0 {
		as = append(as, dbl("agentgw.cost_usd", e.CostUSD))
	}
	for k, v := range e.Detail {
		as = append(as, str("agentgw.detail."+k, fmt.Sprint(v)))
	}
	return as
}

// traceIDs returns the trace and parent span from a W3C traceparent.
func traceIDs(tp string) (trace, parent string) {
	parts := strings.Split(tp, "-")
	if len(parts) == 4 && len(parts[1]) == 32 && len(parts[2]) == 16 {
		return parts[1], parts[2]
	}
	return "", ""
}

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// Logs encodes events as an OTLP logs request.
func Logs(evs []ledger.Event) []byte {
	recs := make([]map[string]any, 0, len(evs))
	for _, e := range evs {
		sev, text := 9, "INFO"
		if warning(e.Type) {
			sev, text = 13, "WARN"
		}
		r := map[string]any{
			"timeUnixNano":   strconv.FormatInt(e.Time.UnixNano(), 10),
			"severityNumber": sev, "severityText": text,
			"body":       map[string]any{"stringValue": e.Type},
			"attributes": append(eventAttrs(e), str("event.name", "agentgw."+e.Type)),
		}
		if trace, parent := traceIDs(e.TraceParent); trace != "" {
			r["traceId"], r["spanId"] = trace, parent
		}
		recs = append(recs, r)
	}
	b, _ := json.Marshal(map[string]any{"resourceLogs": []any{map[string]any{
		"resource":  resource,
		"scopeLogs": []any{map[string]any{"scope": map[string]any{"name": "agentgw.ledger"}, "logRecords": recs}},
	}}})
	return b
}

// Traces encodes call events as an OTLP traces request with GenAI spans.
func Traces(evs []ledger.Event) []byte {
	spans := []map[string]any{}
	for _, e := range evs {
		if !isCall(e.Type) {
			continue
		}
		op, name := "chat", "chat "+e.Target
		gen := []attr{str("gen_ai.agent.id", e.AgentID), str("gen_ai.conversation.id", e.RunID)}
		switch e.Type {
		case ledger.LLMCall:
			gen = append(gen, str("gen_ai.request.model", e.Target),
				num("gen_ai.usage.input_tokens", e.TokensIn), num("gen_ai.usage.output_tokens", e.TokensOut))
		case ledger.ToolCall:
			op, name = "execute_tool", "execute_tool "+e.Target
			gen = append(gen, str("gen_ai.tool.name", e.Target))
		case ledger.A2ACall:
			op, name = "invoke_agent", "invoke_agent "+e.Target
			gen = append(gen, str("gen_ai.agent.name", e.Target))
		case ledger.ServiceCall:
			op, name = "service", "service "+e.Target
		}
		gen = append(gen, str("gen_ai.operation.name", op))
		trace, parent := traceIDs(e.TraceParent)
		if trace == "" {
			trace = randomHex(16)
		}
		end := e.Time.UnixNano()
		s := map[string]any{
			"traceId": trace, "spanId": randomHex(8), "name": name, "kind": 3,
			"startTimeUnixNano": strconv.FormatInt(end-e.LatencyMS*int64(time.Millisecond), 10),
			"endTimeUnixNano":   strconv.FormatInt(end, 10),
			"attributes":        append(gen, eventAttrs(e)...),
			"status":            map[string]any{"code": 1},
		}
		if parent != "" {
			s["parentSpanId"] = parent
		}
		if e.Status == "error" || e.Status == "tool_error" || strings.HasPrefix(e.Status, "5") {
			s["status"] = map[string]any{"code": 2, "message": e.Reason}
		}
		spans = append(spans, s)
	}
	b, _ := json.Marshal(map[string]any{"resourceSpans": []any{map[string]any{
		"resource":   resource,
		"scopeSpans": []any{map[string]any{"scope": map[string]any{"name": "agentgw"}, "spans": spans}},
	}}})
	return b
}
