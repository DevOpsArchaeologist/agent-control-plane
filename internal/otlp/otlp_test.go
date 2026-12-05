// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package otlp

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"

	"agentgw/internal/config"
	"agentgw/internal/ledger"
)

var eventTypes = []string{ledger.LLMCall, ledger.ToolCall, ledger.ServiceCall, ledger.A2ACall, ledger.PolicyDeny, ledger.GovernorHalt}

func eventGen() *rapid.Generator[ledger.Event] {
	return rapid.Custom(func(t *rapid.T) ledger.Event {
		e := ledger.Event{
			Time:      time.Unix(rapid.Int64Range(1.7e9, 1.9e9).Draw(t, "sec"), 0).UTC(),
			Type:      rapid.SampledFrom(eventTypes).Draw(t, "type"),
			RunID:     "run_" + rapid.StringMatching(`[a-z0-9]{6}`).Draw(t, "run"),
			AgentID:   rapid.SampledFrom([]string{"orchestrator", "text2sql"}).Draw(t, "agent"),
			Target:    rapid.SampledFrom([]string{"gpt-oss-120b", "kdbx/query", "ocr"}).Draw(t, "target"),
			TokensIn:  rapid.Int64Range(0, 5000).Draw(t, "in"),
			TokensOut: rapid.Int64Range(0, 5000).Draw(t, "out"),
			LatencyMS: rapid.Int64Range(0, 60000).Draw(t, "latency"),
			Status:    rapid.SampledFrom([]string{"200", "error", "tool_error"}).Draw(t, "status"),
		}
		if rapid.Bool().Draw(t, "traced") {
			e.TraceParent = fmt.Sprintf("00-%032x-%016x-01", rapid.Uint64().Draw(t, "tid")|1, rapid.Uint64().Draw(t, "sid")|1)
		}
		return e
	})
}

type span struct {
	TraceID      string `json:"traceId"`
	SpanID       string `json:"spanId"`
	ParentSpanID string `json:"parentSpanId"`
	Name         string `json:"name"`
	Start        string `json:"startTimeUnixNano"`
	End          string `json:"endTimeUnixNano"`
	Attributes   []kv   `json:"attributes"`
	Status       struct {
		Code int `json:"code"`
	} `json:"status"`
}

type kv struct {
	Key   string `json:"key"`
	Value struct {
		S *string  `json:"stringValue"`
		I *string  `json:"intValue"`
		D *float64 `json:"doubleValue"`
	} `json:"value"`
}

func attrOf(as []kv, k string) string {
	for _, a := range as {
		if a.Key == k {
			switch {
			case a.Value.S != nil:
				return *a.Value.S
			case a.Value.I != nil:
				return *a.Value.I
			case a.Value.D != nil:
				return fmt.Sprint(*a.Value.D)
			}
		}
	}
	return ""
}

func decodeSpans(t *rapid.T, payload []byte) []span {
	var p struct {
		ResourceSpans []struct {
			ScopeSpans []struct {
				Spans []span `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(payload, &p); err != nil {
		t.Fatalf("traces payload is not JSON: %v", err)
	}
	var out []span
	for _, r := range p.ResourceSpans {
		for _, s := range r.ScopeSpans {
			out = append(out, s.Spans...)
		}
	}
	return out
}

// Every call becomes one span that joins the caller's trace, lasts exactly
// the call's latency, ends when the event was recorded, and carries the
// GenAI attributes. Other events produce no span.
func TestCallsBecomeGenAISpans(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		evs := rapid.SliceOfN(eventGen(), 1, 20).Draw(t, "events")
		spans := decodeSpans(t, Traces(evs))
		var calls []ledger.Event
		for _, e := range evs {
			if isCall(e.Type) {
				calls = append(calls, e)
			}
		}
		if len(spans) != len(calls) {
			t.Fatalf("%d calls produced %d spans", len(calls), len(spans))
		}
		for i, e := range calls {
			s := spans[i]
			if len(s.TraceID) != 32 || len(s.SpanID) != 16 {
				t.Fatalf("ids must be hex: %+v", s)
			}
			if e.TraceParent != "" && (s.TraceID != e.TraceParent[3:35] || s.ParentSpanID != e.TraceParent[36:52]) {
				t.Fatalf("span must join the caller's trace %s: %+v", e.TraceParent, s)
			}
			var start, end int64
			fmt.Sscan(s.Start, &start)
			fmt.Sscan(s.End, &end)
			if end != e.Time.UnixNano() || end-start != e.LatencyMS*int64(time.Millisecond) {
				t.Fatalf("span timing %d..%d for event at %v latency %dms", start, end, e.Time, e.LatencyMS)
			}
			if attrOf(s.Attributes, "gen_ai.agent.id") != e.AgentID || attrOf(s.Attributes, "gen_ai.conversation.id") != e.RunID {
				t.Fatalf("agent and run attributes missing: %+v", s.Attributes)
			}
			if e.Type == ledger.LLMCall && (attrOf(s.Attributes, "gen_ai.operation.name") != "chat" ||
				attrOf(s.Attributes, "gen_ai.request.model") != e.Target ||
				attrOf(s.Attributes, "gen_ai.usage.input_tokens") != fmt.Sprint(e.TokensIn) ||
				s.Name != "chat "+e.Target) {
				t.Fatalf("chat span: %+v", s)
			}
			if e.Type == ledger.ToolCall && (attrOf(s.Attributes, "gen_ai.tool.name") != e.Target || s.Name != "execute_tool "+e.Target) {
				t.Fatalf("tool span: %+v", s)
			}
			if failed := e.Status == "error" || e.Status == "tool_error"; failed != (s.Status.Code == 2) {
				t.Fatalf("status %q gave span status %d", e.Status, s.Status.Code)
			}
		}
	})
}

// Every event becomes exactly one log record with its type as the body.
func TestEveryEventBecomesALogRecord(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		evs := rapid.SliceOfN(eventGen(), 1, 20).Draw(t, "events")
		var p struct {
			ResourceLogs []struct {
				ScopeLogs []struct {
					LogRecords []struct {
						Body struct {
							S string `json:"stringValue"`
						} `json:"body"`
						Attributes []kv `json:"attributes"`
					} `json:"logRecords"`
				} `json:"scopeLogs"`
			} `json:"resourceLogs"`
		}
		if err := json.Unmarshal(Logs(evs), &p); err != nil {
			t.Fatal(err)
		}
		recs := p.ResourceLogs[0].ScopeLogs[0].LogRecords
		if len(recs) != len(evs) {
			t.Fatalf("%d events gave %d records", len(evs), len(recs))
		}
		for i, r := range recs {
			if r.Body.S != evs[i].Type || attrOf(r.Attributes, "agentgw.run_id") != evs[i].RunID {
				t.Fatalf("record %d: %+v", i, r)
			}
		}
	})
}

func TestAuthorizationLogCarriesIdentityAndPolicyDecision(t *testing.T) {
	event := ledger.Event{
		Type: ledger.AuthorizationAllow, RunID: "run-1", AgentID: "child",
		RootAgentID: "root", ParentAgentID: "parent", TenantID: "tenant-a",
		ApplicationID: "app-b", RootApplicationID: "app-a",
		UserIssuer: "https://idp.example", UserSubject: "subject-1",
		DecisionID: "decision-1", PolicyVersion: "policy-1",
	}
	var payload struct {
		ResourceLogs []struct {
			ScopeLogs []struct {
				LogRecords []struct {
					Attributes []kv `json:"attributes"`
				} `json:"logRecords"`
			} `json:"scopeLogs"`
		} `json:"resourceLogs"`
	}
	if err := json.Unmarshal(Logs([]ledger.Event{event}), &payload); err != nil {
		t.Fatal(err)
	}
	attrs := payload.ResourceLogs[0].ScopeLogs[0].LogRecords[0].Attributes
	for key, want := range map[string]string{
		"agentgw.root_agent_id":       "root",
		"agentgw.parent_agent_id":     "parent",
		"agentgw.tenant_id":           "tenant-a",
		"agentgw.application_id":      "app-b",
		"agentgw.root_application_id": "app-a",
		"agentgw.user_issuer":         "https://idp.example",
		"agentgw.user_subject":        "subject-1",
		"agentgw.decision_id":         "decision-1",
		"agentgw.policy_version":      "policy-1",
	} {
		if got := attrOf(attrs, key); got != want {
			t.Errorf("%s = %q, want %q", key, got, want)
		}
	}
}

type collector struct {
	srv   *httptest.Server
	mu    sync.Mutex
	logs  int
	hdr   string
	paths map[string]int
}

func newCollector(t *testing.T) *collector {
	c := &collector{paths: map[string]int{}}
	c.srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		c.mu.Lock()
		defer c.mu.Unlock()
		c.paths[r.URL.Path]++
		c.hdr = r.Header.Get("X-Team")
		c.logs += strings.Count(string(b), `"severityText"`)
	}))
	t.Cleanup(c.srv.Close)
	return c
}

// Events written to the exporter all reach the collector by Close.
func TestExporterDeliversEverything(t *testing.T) {
	c := newCollector(t)
	t.Setenv("OTLP_HEADERS", "X-Team=platform")
	x := New(&config.OTLP{Endpoint: c.srv.URL, HeadersEnv: "OTLP_HEADERS",
		FlushInterval: config.Duration{Duration: 10 * time.Millisecond}, Timeout: config.Duration{Duration: time.Second}}, nil)
	for i := 0; i < 1500; i++ {
		_ = x.Write(ledger.Event{Time: time.Now(), Type: ledger.LLMCall, RunID: "r", AgentID: "a", Target: "m"})
	}
	if err := x.Close(); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.logs != 1500 || c.paths["/v1/logs"] < 3 || c.paths["/v1/traces"] < 3 || c.hdr != "platform" {
		t.Fatalf("collector got %d records, paths %v, header %q", c.logs, c.paths, c.hdr)
	}
}

func TestMultiSinkWritesToAll(t *testing.T) {
	a, b := &memSink{}, &memSink{}
	m := ledger.Multi(a, b)
	_ = m.Write(ledger.Event{Type: "x"})
	_ = m.Close()
	if len(a.evs) != 1 || len(b.evs) != 1 || !a.closed || !b.closed {
		t.Fatal("multi sink must write to and close every sink")
	}
}

type memSink struct {
	evs    []ledger.Event
	closed bool
}

func (m *memSink) Write(e ledger.Event) error { m.evs = append(m.evs, e); return nil }
func (m *memSink) Close() error               { m.closed = true; return nil }
