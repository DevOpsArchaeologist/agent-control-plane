// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package governor enforces per-run limits: step, tool-call, token, cost,
// duration and delegation-depth budgets, runaway-loop detection, human
// approval gates and idempotent replay of side-effecting tool calls.
//
// State is in memory. A gateway restart forgets live runs (budgets restart);
// the ledger keeps the durable record.
package governor

import (
	"errors"
	"sort"
	"sync"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/runctx"
)

// Kind classifies a governed call.
type Kind int

// Call kinds. Loop detection keeps separate windows for LLM calls and for
// actions (tool and A2A calls), because LLM prompts grow every turn while
// action arguments repeat when an agent is stuck.
const (
	LLM Kind = iota
	Tool
	A2A
	// Service is a call to a non-chat inference service (OCR, parsing,
	// detection, embeddings). It counts as a step and is loop-checked
	// with other actions, but not as a tool call.
	Service
)

// HaltError is returned for any call on a halted run.
type HaltError struct{ RunID, Reason string }

func (e *HaltError) Error() string { return "run " + e.RunID + " halted: " + e.Reason }

// Errors returned by Enter.
var (
	ErrNotMember  = errors.New("run belongs to another agent and was not delegated to this one")
	ErrDepth      = errors.New("delegation depth limit exceeded")
	ErrUnknownRun = errors.New("unknown run")
	// ErrUserMismatch is returned when a verified user tries to use a run
	// that belongs to someone else.
	ErrUserMismatch = errors.New("run belongs to a different user")
)

// Entry is a caller's standing in a run.
type Entry struct {
	// Depth is the caller's delegation depth as tracked by the gateway.
	Depth int
	// UserID is the user the run acts for.
	UserID string
}

// Usage is what a completed call consumed.
type Usage struct {
	TokensIn, TokensOut int64
	CostUSD             float64
}

// Approval is a pending or granted human approval for one tool call.
type Approval struct {
	ID        string    `json:"id"`
	Target    string    `json:"target"`
	Requested time.Time `json:"requested"`
	Approved  bool      `json:"approved"`
	fp        string
}

type cached struct {
	body  []byte
	ctype string
}

type run struct {
	id, root, user string
	limits         config.Limits
	members        map[string]int // agent id -> delegation depth
	started, seen  time.Time
	steps, tools   int
	tokIn, tokOut  int64
	cost           float64
	halted         string
	consecErr      int
	llmHist        []string
	actHist        []string
	approvals      map[string]*Approval // by id
	dedup          map[string]cached
}

// Snapshot is a read-only view of a run for the admin API.
type Snapshot struct {
	RunID      string         `json:"run_id"`
	RootAgent  string         `json:"root_agent"`
	UserID     string         `json:"user_id,omitempty"`
	Members    map[string]int `json:"members"`
	Started    time.Time      `json:"started"`
	LastSeen   time.Time      `json:"last_seen"`
	Steps      int            `json:"steps"`
	ToolCalls  int            `json:"tool_calls"`
	TokensIn   int64          `json:"tokens_in"`
	TokensOut  int64          `json:"tokens_out"`
	CostUSD    float64        `json:"cost_usd"`
	Limits     config.Limits  `json:"limits"`
	Halted     bool           `json:"halted"`
	HaltReason string         `json:"halt_reason,omitempty"`
	Approvals  []Approval     `json:"approvals,omitempty"`
}

const maxDedupEntries = 256

// Governor tracks live runs.
type Governor struct {
	cfg  *config.Config
	now  func() time.Time
	mu   sync.Mutex
	runs map[string]*run
}

// New creates a governor.
func New(cfg *config.Config) *Governor {
	return &Governor{cfg: cfg, now: time.Now, runs: map[string]*run{}}
}

// Enter registers a request against its run, creating the run on first
// sight with the caller as root agent. It rejects agents that are neither
// the root nor a delegated peer, and returns the caller's delegation depth
// as tracked by the gateway (agent-supplied depth headers are not trusted).
func (g *Governor) Enter(rc runctx.Context) (Entry, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	now := g.now()
	r, ok := g.runs[rc.RunID]
	if !ok {
		r = &run{
			id: rc.RunID, root: rc.AgentID, user: rc.UserID,
			limits:    g.cfg.LimitsFor(rc.AgentID),
			members:   map[string]int{rc.AgentID: 0},
			started:   now,
			approvals: map[string]*Approval{},
			dedup:     map[string]cached{},
		}
		g.runs[rc.RunID] = r
	}
	d, member := r.members[rc.AgentID]
	if !member {
		return Entry{}, ErrNotMember
	}
	// Unverified callers inherit the run's user; a verified caller must be
	// that user.
	if rc.UserVerified && rc.UserID != r.user {
		return Entry{}, ErrUserMismatch
	}
	r.seen = now
	if r.limits.MaxDelegationDepth > 0 && d > r.limits.MaxDelegationDepth {
		return Entry{Depth: d, UserID: r.user}, ErrDepth
	}
	return Entry{Depth: d, UserID: r.user}, nil
}

// Member reports a caller's standing in an existing run without creating
// or touching the run.
func (g *Governor) Member(runID, agentID string) (Entry, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return Entry{}, false
	}
	d, ok := r.members[agentID]
	if !ok {
		return Entry{}, false
	}
	return Entry{Depth: d, UserID: r.user}, true
}

// Begin admits one governed call and returns its step number. warn is set
// when loop detection fires in "warn" mode. A *HaltError means the run is
// (now) halted and the call must not be forwarded.
func (g *Governor) Begin(runID string, kind Kind, fp string) (step int, warn string, err error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return 0, "", ErrUnknownRun
	}
	now := g.now()
	r.seen = now
	lim := r.limits
	halt := func(reason string) (int, string, error) {
		if r.halted == "" {
			r.halted = reason
		}
		return r.steps, "", &HaltError{RunID: runID, Reason: r.halted}
	}
	switch {
	case r.halted != "":
		return halt(r.halted)
	case lim.MaxDuration.Duration > 0 && now.Sub(r.started) > lim.MaxDuration.Duration:
		return halt("max_duration exceeded")
	case lim.MaxSteps > 0 && r.steps >= lim.MaxSteps:
		return halt("max_steps exceeded")
	case kind == Tool && lim.MaxToolCalls > 0 && r.tools >= lim.MaxToolCalls:
		return halt("max_tool_calls exceeded")
	case lim.MaxTokens > 0 && r.tokIn+r.tokOut >= lim.MaxTokens:
		return halt("max_tokens exceeded")
	case lim.MaxCostUSD > 0 && r.cost >= lim.MaxCostUSD:
		return halt("max_cost_usd exceeded")
	}
	r.steps++
	if kind == Tool {
		r.tools++
	}
	lc := g.cfg.Loop
	if !lc.On() {
		return r.steps, "", nil
	}
	hist := &r.actHist
	if kind == LLM {
		hist = &r.llmHist
	}
	*hist = append(*hist, fp)
	if len(*hist) > lc.Window {
		*hist = (*hist)[len(*hist)-lc.Window:]
	}
	if reason := detectLoop(*hist, lc); reason != "" {
		if lc.Action == "halt" {
			r.steps-- // the looping call is not executed
			if kind == Tool {
				r.tools--
			}
			return halt("loop detected: " + reason)
		}
		return r.steps, "loop suspected: " + reason, nil
	}
	return r.steps, "", nil
}

// Complete records what a call consumed. It returns a non-empty reason if
// this call pushed the run over a budget (enforced on the next call; spend
// already incurred cannot be undone).
func (g *Governor) Complete(runID string, u Usage, failed bool) string {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return ""
	}
	r.tokIn += u.TokensIn
	r.tokOut += u.TokensOut
	r.cost += u.CostUSD
	if failed {
		r.consecErr++
	} else {
		r.consecErr = 0
	}
	if r.halted != "" {
		return ""
	}
	lim, lc := r.limits, g.cfg.Loop
	switch {
	case lim.MaxTokens > 0 && r.tokIn+r.tokOut >= lim.MaxTokens:
		r.halted = "max_tokens exceeded"
	case lim.MaxCostUSD > 0 && r.cost >= lim.MaxCostUSD:
		r.halted = "max_cost_usd exceeded"
	case lc.On() && lc.Action == "halt" && lc.MaxConsecutiveErrors > 0 && r.consecErr >= lc.MaxConsecutiveErrors:
		r.halted = "no progress: consecutive failed calls"
	}
	return r.halted
}

// Limits returns the run's effective limits.
func (g *Governor) Limits(runID string) config.Limits {
	g.mu.Lock()
	defer g.mu.Unlock()
	if r, ok := g.runs[runID]; ok {
		return r.limits
	}
	return config.Limits{}
}

// Delegate admits peer into the run at the given depth, so the peer's own
// calls through the gateway share this run's budget.
func (g *Governor) Delegate(runID, peer string, depth int) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return
	}
	if d, ok := r.members[peer]; !ok || depth < d {
		r.members[peer] = depth
	}
}

// Halt stops a run. Subsequent calls fail with *HaltError.
func (g *Governor) Halt(runID, reason string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return ErrUnknownRun
	}
	if r.halted == "" {
		r.halted = reason
	}
	return nil
}

// RequestApproval checks whether the call identified by fp has been
// approved. An approved grant is consumed (single use). Otherwise a pending
// approval is created (or reused) and its id returned.
func (g *Governor) RequestApproval(runID, target, fp string) (id string, approved bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return "", false
	}
	id = "apr_" + fp[:16]
	if a, ok := r.approvals[id]; ok {
		if a.Approved {
			delete(r.approvals, id)
			return id, true
		}
		return id, false
	}
	r.approvals[id] = &Approval{ID: id, Target: target, Requested: g.now(), fp: fp}
	return id, false
}

// Approve grants a pending approval.
func (g *Governor) Approve(runID, approvalID string) error {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return ErrUnknownRun
	}
	a, ok := r.approvals[approvalID]
	if !ok {
		return errors.New("unknown approval")
	}
	a.Approved = true
	return nil
}

// Cached returns a stored response for a side-effecting call already
// executed in this run.
func (g *Governor) Cached(runID, key string) ([]byte, string, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return nil, "", false
	}
	c, ok := r.dedup[key]
	return c.body, c.ctype, ok
}

// Remember stores the response of a side-effecting call.
func (g *Governor) Remember(runID, key string, body []byte, ctype string) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok || len(r.dedup) >= maxDedupEntries {
		return
	}
	r.dedup[key] = cached{body: append([]byte(nil), body...), ctype: ctype}
}

// Snapshot returns one run.
func (g *Governor) Snapshot(runID string) (Snapshot, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	r, ok := g.runs[runID]
	if !ok {
		return Snapshot{}, false
	}
	return r.snapshot(), true
}

// List returns all live runs, most recently active first.
func (g *Governor) List() []Snapshot {
	g.mu.Lock()
	out := make([]Snapshot, 0, len(g.runs))
	for _, r := range g.runs {
		out = append(out, r.snapshot())
	}
	g.mu.Unlock()
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out
}

// Sweep evicts runs idle for longer than run_idle_ttl and returns their ids.
func (g *Governor) Sweep() []string {
	g.mu.Lock()
	defer g.mu.Unlock()
	cutoff := g.now().Add(-g.cfg.RunIdleTTL.Duration)
	var gone []string
	for id, r := range g.runs {
		if r.seen.Before(cutoff) {
			delete(g.runs, id)
			gone = append(gone, id)
		}
	}
	return gone
}

func (r *run) snapshot() Snapshot {
	s := Snapshot{
		RunID: r.id, RootAgent: r.root, UserID: r.user, Members: map[string]int{},
		Started: r.started, LastSeen: r.seen, Steps: r.steps, ToolCalls: r.tools,
		TokensIn: r.tokIn, TokensOut: r.tokOut, CostUSD: r.cost, Limits: r.limits,
		Halted: r.halted != "", HaltReason: r.halted,
	}
	for k, v := range r.members {
		s.Members[k] = v
	}
	for _, a := range r.approvals {
		s.Approvals = append(s.Approvals, *a)
	}
	sort.Slice(s.Approvals, func(i, j int) bool { return s.Approvals[i].Requested.Before(s.Approvals[j].Requested) })
	return s
}
