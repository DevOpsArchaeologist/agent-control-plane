// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package ledger is the append-only, event-sourced record of every action an
// agent run takes. It is the single source of truth for audit, cost
// attribution and replay.
package ledger

import (
	"bufio"
	"encoding/json"
	"os"
	"sync"
	"time"
)

// Event types.
const (
	LLMCall            = "llm.call"
	ContextTrimmed     = "llm.context_trimmed"
	ContextSummary     = "llm.context_summarized"
	ContextOverflow    = "llm.context_overflow"
	ToolCall           = "tool.call"
	ServiceCall        = "service.call"
	ToolDedup          = "tool.dedup"
	ToolPinMismatch    = "tool.pin_mismatch"
	QuotaExceeded      = "quota.exceeded"
	RateLimited        = "rate_limit.exceeded"
	BudgetAlert        = "budget.alert"
	A2ACall            = "a2a.call"
	PolicyDeny         = "policy.deny"
	AuthorizationAllow = "authorization.allow"
	AuthorizationDeny  = "authorization.deny"
	AgentRevoked       = "agent.revoked"
	AgentRestored      = "agent.restored"
	ApprovalRequired   = "approval.required"
	GovernorHalt       = "governor.halt"
	LoopWarn           = "governor.loop_warn"
	PIIRedacted        = "guardrail.pii_redacted"
	GuardrailBlocked   = "guardrail.blocked"
	GuardrailFlagged   = "guardrail.flagged"
	AdminHalt          = "admin.halt"
	StateUnavailable   = "state.unavailable"
)

// Event is one immutable ledger entry.
type Event struct {
	Time              time.Time      `json:"ts"`
	Type              string         `json:"type"`
	RunID             string         `json:"run_id"`
	AgentID           string         `json:"agent_id"`
	RootAgentID       string         `json:"root_agent_id,omitempty"`
	ParentAgentID     string         `json:"parent_agent_id,omitempty"`
	TenantID          string         `json:"tenant_id,omitempty"`
	ApplicationID     string         `json:"application_id,omitempty"`
	RootApplicationID string         `json:"root_application_id,omitempty"`
	UserID            string         `json:"user_id,omitempty"`
	UserIssuer        string         `json:"user_issuer,omitempty"`
	UserSubject       string         `json:"user_subject,omitempty"`
	DecisionID        string         `json:"decision_id,omitempty"`
	PolicyVersion     string         `json:"policy_version,omitempty"`
	Step              int            `json:"step,omitempty"`
	Target            string         `json:"target,omitempty"` // model, server/tool or peer
	Backend           string         `json:"backend,omitempty"`
	Fingerprint       string         `json:"fingerprint,omitempty"`
	TokensIn          int64          `json:"tokens_in,omitempty"`
	TokensOut         int64          `json:"tokens_out,omitempty"`
	CostUSD           float64        `json:"cost_usd,omitempty"`
	LatencyMS         int64          `json:"latency_ms,omitempty"`
	Status            string         `json:"status,omitempty"`
	Reason            string         `json:"reason,omitempty"`
	TraceParent       string         `json:"traceparent,omitempty"`
	Detail            map[string]any `json:"detail,omitempty"`
}

// Sink persists events.
type Sink interface {
	Write(Event) error
	Close() error
}

// Ledger fans events out to a durable sink and keeps a bounded in-memory
// tail per run for the admin API.
type Ledger struct {
	sink    Sink
	mu      sync.Mutex
	recent  map[string][]Event
	maxTail int
	stats   Stats
}

// Stats are cumulative counters since process start, for metrics.
type Stats struct {
	Events    map[string]int64   // by event type
	CostUSD   map[string]float64 // by agent
	TokensIn  map[string]int64   // by agent
	TokensOut map[string]int64   // by agent
	SinkErrs  int64
}

// New wraps a sink. sink may be nil for memory-only operation.
func New(sink Sink) *Ledger {
	return &Ledger{sink: sink, recent: map[string][]Event{}, maxTail: 200, stats: Stats{
		Events: map[string]int64{}, CostUSD: map[string]float64{},
		TokensIn: map[string]int64{}, TokensOut: map[string]int64{},
	}}
}

// Stats returns a copy of the cumulative counters.
func (l *Ledger) Stats() Stats {
	l.mu.Lock()
	defer l.mu.Unlock()
	s := Stats{Events: map[string]int64{}, CostUSD: map[string]float64{},
		TokensIn: map[string]int64{}, TokensOut: map[string]int64{}, SinkErrs: l.stats.SinkErrs}
	for k, v := range l.stats.Events {
		s.Events[k] = v
	}
	for k, v := range l.stats.CostUSD {
		s.CostUSD[k] = v
	}
	for k, v := range l.stats.TokensIn {
		s.TokensIn[k] = v
	}
	for k, v := range l.stats.TokensOut {
		s.TokensOut[k] = v
	}
	return s
}

// Record appends an event. Persistence errors are returned but the
// in-memory tail is always updated.
func (l *Ledger) Record(e Event) error {
	if e.Time.IsZero() {
		e.Time = time.Now().UTC()
	}
	l.mu.Lock()
	t := l.recent[e.RunID]
	t = append(t, e)
	if len(t) > l.maxTail {
		t = t[len(t)-l.maxTail:]
	}
	l.recent[e.RunID] = t
	l.stats.Events[e.Type]++
	if e.CostUSD != 0 {
		l.stats.CostUSD[e.AgentID] += e.CostUSD
	}
	l.stats.TokensIn[e.AgentID] += e.TokensIn
	l.stats.TokensOut[e.AgentID] += e.TokensOut
	l.mu.Unlock()
	if l.sink == nil {
		return nil
	}
	err := l.sink.Write(e)
	if err != nil {
		l.mu.Lock()
		l.stats.SinkErrs++
		l.mu.Unlock()
	}
	return err
}

// Tail returns a copy of the recent events for a run.
func (l *Ledger) Tail(runID string) []Event {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Event(nil), l.recent[runID]...)
}

// Forget drops the in-memory tail of a run (the durable sink keeps it).
func (l *Ledger) Forget(runID string) {
	l.mu.Lock()
	delete(l.recent, runID)
	l.mu.Unlock()
}

// Close closes the sink.
func (l *Ledger) Close() error {
	if l.sink == nil {
		return nil
	}
	return l.sink.Close()
}

// FileSink writes JSON Lines to a file. Each event is flushed so a crash
// loses at most the in-flight write.
type FileSink struct {
	mu sync.Mutex
	f  *os.File
	w  *bufio.Writer
}

// NewFileSink opens path for appending.
func NewFileSink(path string) (*FileSink, error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600) //nolint:gosec // G304: path from operator config
	if err != nil {
		return nil, err
	}
	return &FileSink{f: f, w: bufio.NewWriter(f)}, nil
}

// Write appends one event.
func (s *FileSink) Write(e Event) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, err := s.w.Write(append(b, '\n')); err != nil {
		return err
	}
	return s.w.Flush()
}

// Close flushes and closes the file.
func (s *FileSink) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.w.Flush(); err != nil {
		return err
	}
	return s.f.Close()
}

// StdoutSink writes JSON Lines to stdout, for log-shipping setups
// (Fluent Bit, CloudWatch, Coralogix).
type StdoutSink struct{ mu sync.Mutex }

// Write prints one event.
func (s *StdoutSink) Write(e Event) error {
	b, err := json.Marshal(e)
	if err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	_, err = os.Stdout.Write(append(b, '\n'))
	return err
}

// Close is a no-op.
func (s *StdoutSink) Close() error { return nil }

// Multi writes every event to each sink, for example the JSON Lines file
// and an OTLP exporter. It returns the first error and keeps going.
func Multi(sinks ...Sink) Sink { return multi(sinks) }

type multi []Sink

func (m multi) Write(e Event) error {
	var first error
	for _, s := range m {
		if err := s.Write(e); err != nil && first == nil {
			first = err
		}
	}
	return first
}

func (m multi) Close() error {
	var first error
	for _, s := range m {
		if err := s.Close(); err != nil && first == nil {
			first = err
		}
	}
	return first
}
