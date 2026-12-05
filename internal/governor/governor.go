// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package governor enforces per-run limits: step, tool-call, token, cost,
// duration and delegation-depth budgets, runaway-loop detection, human
// approval gates and idempotent replay of side-effecting tool calls.
//
// State is in memory by default, or shared through Redis when configured.
// The append-only ledger remains a separate persistence mechanism.
package governor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/runctx"

	"github.com/redis/go-redis/v9"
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
	ErrNotMember          = errors.New("run belongs to another agent and was not delegated to this one")
	ErrDepth              = errors.New("delegation depth limit exceeded")
	ErrTenantMismatch     = errors.New("agent belongs to a different tenant than the run")
	ErrDelegationCycle    = errors.New("delegation would create a cycle")
	ErrDelegationConflict = errors.New("agent is already delegated through a different parent")
	ErrDelegationLineage  = errors.New("delegation parent has incomplete lineage")
	ErrUnknownRun         = errors.New("unknown run")
	// ErrUserMismatch is returned when a verified user tries to use a run
	// that belongs to someone else.
	ErrUserMismatch     = errors.New("run belongs to a different user")
	ErrUnknownApproval  = errors.New("unknown approval")
	ErrStateUnavailable = errors.New("shared run state unavailable")
)

// Entry is a caller's standing in a run.
type Entry struct {
	RootAgentID string
	// Depth is the caller's delegation depth as tracked by the gateway.
	Depth int
	// User identity and tenant are inherited from the run root.
	UserID, UserIssuer, UserSubject string
	UserVerified                    bool
	TenantID, RootApplicationID     string
	ParentAgentID                   string
	Ancestors                       []string
	LineageKnown                    bool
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
	id, root, user              string
	userIssuer, userSubject     string
	tenantID, rootApplicationID string
	userVerified                bool
	limits                      config.Limits
	members                     map[string]int // agent id -> delegation depth
	parents                     map[string]string
	started, seen               time.Time
	steps, tools                int
	tokIn, tokOut               int64
	cost                        float64
	halted                      string
	consecErr                   int
	llmHist                     []string
	actHist                     []string
	approvals                   map[string]*Approval // by id
	dedup                       map[string]cached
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
	cfg   *config.Config
	now   func() time.Time
	store stateStore
	log   *slog.Logger
}

// New creates a governor.
func New(cfg *config.Config) *Governor {
	return newGovernor(cfg, newMemoryStore(), slog.Default())
}

// NewRedis creates a governor whose live runs are shared through Redis.
func NewRedis(cfg *config.Config, client redis.UniversalClient, log *slog.Logger) *Governor {
	return newGovernor(cfg, newRedisStore(client, cfg.RunIdleTTL.Duration), log)
}

func newGovernor(cfg *config.Config, store stateStore, log *slog.Logger) *Governor {
	if log == nil {
		log = slog.Default()
	}
	return &Governor{cfg: cfg, now: time.Now, store: store, log: log}
}

func (g *Governor) context() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), 3*time.Second)
}

func (g *Governor) update(id string, fn func(*run) (*run, error)) error {
	ctx, cancel := g.context()
	defer cancel()
	err := g.store.Update(ctx, id, fn)
	if isOperationError(err) {
		g.report(err)
		return fmt.Errorf("%w: %w", ErrStateUnavailable, err)
	}
	return err
}

func (g *Governor) get(id string) (*run, bool, error) {
	ctx, cancel := g.context()
	defer cancel()
	r, ok, err := g.store.Get(ctx, id)
	if err != nil {
		g.report(err)
		err = fmt.Errorf("%w: %w", ErrStateUnavailable, err)
	}
	return r, ok, err
}

func (g *Governor) list() ([]*run, error) {
	ctx, cancel := g.context()
	defer cancel()
	runs, err := g.store.List(ctx)
	if err != nil {
		g.report(err)
		err = fmt.Errorf("%w: %w", ErrStateUnavailable, err)
	}
	return runs, err
}

func isOperationError(err error) bool {
	if err == nil || errors.Is(err, ErrNotMember) || errors.Is(err, ErrDepth) ||
		errors.Is(err, ErrTenantMismatch) || errors.Is(err, ErrDelegationCycle) ||
		errors.Is(err, ErrDelegationConflict) || errors.Is(err, ErrDelegationLineage) ||
		errors.Is(err, ErrUnknownRun) || errors.Is(err, ErrUserMismatch) ||
		errors.Is(err, ErrUnknownApproval) {
		return false
	}
	var halted *HaltError
	return !errors.As(err, &halted)
}

func (g *Governor) report(err error) {
	if err != nil {
		g.log.Error("run state store operation failed", "err", err)
	}
}

// Ready reports whether shared run state can be accessed.
func (g *Governor) Ready(ctx context.Context) error {
	if err := g.store.Ready(ctx); err != nil {
		g.report(err)
		return fmt.Errorf("%w: %w", ErrStateUnavailable, err)
	}
	return nil
}

// Enter registers a request against its run, creating the run on first
// sight with the caller as root agent. It rejects agents that are neither
// the root nor a delegated peer, and returns the caller's delegation depth
// as tracked by the gateway (agent-supplied depth headers are not trusted).
func (g *Governor) Enter(rc runctx.Context) (Entry, error) {
	var entry Entry
	err := g.update(rc.RunID, func(r *run) (*run, error) {
		entry = Entry{}
		if r == nil {
			now := g.now()
			r = &run{
				id: rc.RunID, root: rc.AgentID, user: rc.UserID,
				userIssuer: rc.UserIssuer, userSubject: rc.UserSubject, userVerified: rc.UserVerified,
				tenantID: rc.TenantID, rootApplicationID: rc.ApplicationID,
				limits:    g.cfg.LimitsFor(rc.AgentID),
				members:   map[string]int{rc.AgentID: 0},
				parents:   map[string]string{rc.AgentID: ""},
				started:   now,
				approvals: map[string]*Approval{},
				dedup:     map[string]cached{},
			}
		}
		d, member := r.members[rc.AgentID]
		if !member {
			return r, ErrNotMember
		}
		if g.cfg.Authorization.Policy != "" && rc.TenantID != r.tenantID {
			return r, ErrTenantMismatch
		}
		// Unverified callers inherit the run's user; a verified caller must be
		// that user.
		if rc.UserVerified && (rc.UserID != r.user || rc.UserIssuer != r.userIssuer || rc.UserSubject != r.userSubject) {
			return r, ErrUserMismatch
		}
		r.seen = g.now()
		if r.limits.MaxDelegationDepth > 0 && d > r.limits.MaxDelegationDepth {
			entry = r.entry(rc.AgentID, d)
			return r, ErrDepth
		}
		entry = r.entry(rc.AgentID, d)
		return r, nil
	})
	return entry, err
}

// Member reports a caller's standing in an existing run without creating
// or touching the run.
func (g *Governor) Member(runID, agentID string) (Entry, bool, error) {
	r, ok, err := g.get(runID)
	if err != nil {
		return Entry{}, false, err
	}
	if !ok {
		return Entry{}, false, nil
	}
	d, ok := r.members[agentID]
	if !ok {
		return Entry{}, false, nil
	}
	return r.entry(agentID, d), true, nil
}

func (r *run) entry(agentID string, depth int) Entry {
	ancestors, known := r.ancestors(agentID)
	return Entry{
		RootAgentID: r.root,
		Depth:       depth, UserID: r.user, UserIssuer: r.userIssuer, UserSubject: r.userSubject,
		UserVerified: r.userVerified, TenantID: r.tenantID, RootApplicationID: r.rootApplicationID,
		ParentAgentID: r.parents[agentID], Ancestors: ancestors, LineageKnown: known,
	}
}

func (r *run) ancestors(agentID string) ([]string, bool) {
	if agentID == r.root {
		return nil, true
	}
	var reverse []string
	seen := map[string]bool{agentID: true}
	for current := agentID; current != r.root; {
		parent, ok := r.parents[current]
		if !ok || parent == "" || seen[parent] {
			return nil, false
		}
		seen[parent] = true
		reverse = append(reverse, parent)
		current = parent
	}
	for left, right := 0, len(reverse)-1; left < right; left, right = left+1, right-1 {
		reverse[left], reverse[right] = reverse[right], reverse[left]
	}
	return reverse, true
}

// Begin admits one governed call and returns its step number. warn is set
// when loop detection fires in "warn" mode. A *HaltError means the run is
// (now) halted and the call must not be forwarded.
func (g *Governor) Begin(runID string, kind Kind, fp string) (step int, warn string, err error) {
	err = g.update(runID, func(r *run) (*run, error) {
		step, warn = 0, ""
		if r == nil {
			return nil, ErrUnknownRun
		}
		now := g.now()
		r.seen = now
		lim := r.limits
		halt := func(reason string) error {
			if r.halted == "" {
				r.halted = reason
			}
			step = r.steps
			return &HaltError{RunID: runID, Reason: r.halted}
		}
		switch {
		case r.halted != "":
			return r, halt(r.halted)
		case lim.MaxDuration.Duration > 0 && now.Sub(r.started) > lim.MaxDuration.Duration:
			return r, halt("max_duration exceeded")
		case lim.MaxSteps > 0 && r.steps >= lim.MaxSteps:
			return r, halt("max_steps exceeded")
		case kind == Tool && lim.MaxToolCalls > 0 && r.tools >= lim.MaxToolCalls:
			return r, halt("max_tool_calls exceeded")
		case lim.MaxTokens > 0 && r.tokIn+r.tokOut >= lim.MaxTokens:
			return r, halt("max_tokens exceeded")
		case lim.MaxCostUSD > 0 && r.cost >= lim.MaxCostUSD:
			return r, halt("max_cost_usd exceeded")
		}
		r.steps++
		if kind == Tool {
			r.tools++
		}
		lc := g.cfg.Loop
		if lc.On() {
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
					r.steps--
					if kind == Tool {
						r.tools--
					}
					return r, halt("loop detected: " + reason)
				}
				warn = "loop suspected: " + reason
			}
		}
		step = r.steps
		return r, nil
	})
	return step, warn, err
}

// Complete records what a call consumed. It returns a non-empty reason if
// this call pushed the run over a budget (enforced on the next call; spend
// already incurred cannot be undone).
func (g *Governor) Complete(runID string, u Usage, failed bool) (string, error) {
	reason := ""
	err := g.update(runID, func(r *run) (*run, error) {
		reason = ""
		if r == nil {
			return nil, ErrUnknownRun
		}
		r.tokIn += u.TokensIn
		r.tokOut += u.TokensOut
		r.cost += u.CostUSD
		if failed {
			r.consecErr++
		} else {
			r.consecErr = 0
		}
		if r.halted == "" {
			lim, lc := r.limits, g.cfg.Loop
			switch {
			case lim.MaxTokens > 0 && r.tokIn+r.tokOut >= lim.MaxTokens:
				r.halted = "max_tokens exceeded"
			case lim.MaxCostUSD > 0 && r.cost >= lim.MaxCostUSD:
				r.halted = "max_cost_usd exceeded"
			case lc.On() && lc.Action == "halt" && lc.MaxConsecutiveErrors > 0 && r.consecErr >= lc.MaxConsecutiveErrors:
				r.halted = "no progress: consecutive failed calls"
			}
		}
		reason = r.halted
		return r, nil
	})
	return reason, err
}

// Limits returns the run's effective limits.
func (g *Governor) Limits(runID string) (config.Limits, error) {
	r, ok, err := g.get(runID)
	if err != nil {
		return config.Limits{}, err
	}
	if ok {
		return r.limits, nil
	}
	return config.Limits{}, ErrUnknownRun
}

// Delegate admits peer into the run at the given depth, so the peer's own
// calls through the gateway share this run's budget.
func (g *Governor) Delegate(runID, parent, peer string, depth int) error {
	return g.update(runID, func(r *run) (*run, error) {
		if r == nil {
			return nil, ErrUnknownRun
		}
		parentDepth, ok := r.members[parent]
		if !ok {
			return r, ErrNotMember
		}
		lineageRequired := g.cfg.Authorization.Policy != "" || g.cfg.Authorization.AgentRevocation
		ancestors, known := r.ancestors(parent)
		if lineageRequired && !known {
			return r, ErrDelegationLineage
		}
		if depth != parentDepth+1 {
			return r, ErrDepth
		}
		if peer == parent || peer == r.root {
			return r, ErrDelegationCycle
		}
		for _, ancestor := range ancestors {
			if ancestor == peer {
				return r, ErrDelegationCycle
			}
		}
		if existingDepth, exists := r.members[peer]; exists {
			existingParent, parentKnown := r.parents[peer]
			if !parentKnown {
				if lineageRequired {
					return r, ErrDelegationLineage
				}
				if depth < existingDepth {
					r.members[peer] = depth
				}
				return r, nil
			}
			if existingParent != parent {
				return r, ErrDelegationConflict
			}
			if depth < existingDepth {
				r.members[peer] = depth
			}
			return r, nil
		}
		r.members[peer], r.parents[peer] = depth, parent
		return r, nil
	})
}

// Halt stops a run. Subsequent calls fail with *HaltError.
func (g *Governor) Halt(runID, reason string) error {
	return g.update(runID, func(r *run) (*run, error) {
		if r == nil {
			return nil, ErrUnknownRun
		}
		if r.halted == "" {
			r.halted = reason
		}
		return r, nil
	})
}

// RequestApproval checks whether the call identified by fp has been
// approved. An approved grant is consumed (single use). Otherwise a pending
// approval is created (or reused) and its id returned.
func (g *Governor) RequestApproval(runID, target, fp string) (id string, approved bool, err error) {
	err = g.update(runID, func(r *run) (*run, error) {
		id, approved = "", false
		if r == nil {
			return nil, ErrUnknownRun
		}
		id = "apr_" + fp[:16]
		if a, ok := r.approvals[id]; ok {
			if a.Approved {
				delete(r.approvals, id)
				approved = true
			}
			return r, nil
		}
		r.approvals[id] = &Approval{ID: id, Target: target, Requested: g.now(), fp: fp}
		return r, nil
	})
	return id, approved, err
}

// Approve grants a pending approval.
func (g *Governor) Approve(runID, approvalID string) error {
	return g.update(runID, func(r *run) (*run, error) {
		if r == nil {
			return nil, ErrUnknownRun
		}
		a, ok := r.approvals[approvalID]
		if !ok {
			return r, ErrUnknownApproval
		}
		a.Approved = true
		return r, nil
	})
}

// Cached returns a stored response for a side-effecting call already
// executed in this run.
func (g *Governor) Cached(runID, key string) ([]byte, string, bool, error) {
	r, ok, err := g.get(runID)
	if err != nil {
		return nil, "", false, err
	}
	if !ok {
		return nil, "", false, nil
	}
	c, ok := r.dedup[key]
	return append([]byte(nil), c.body...), c.ctype, ok, nil
}

// Remember stores the response of a side-effecting call.
func (g *Governor) Remember(runID, key string, body []byte, ctype string) error {
	return g.update(runID, func(r *run) (*run, error) {
		if r == nil {
			return nil, ErrUnknownRun
		}
		if len(r.dedup) >= maxDedupEntries {
			return r, nil
		}
		r.dedup[key] = cached{body: append([]byte(nil), body...), ctype: ctype}
		return r, nil
	})
}

// Snapshot returns one run.
func (g *Governor) Snapshot(runID string) (Snapshot, bool, error) {
	r, ok, err := g.get(runID)
	if err != nil {
		return Snapshot{}, false, err
	}
	if !ok {
		return Snapshot{}, false, nil
	}
	return r.snapshot(), true, nil
}

// List returns all live runs, most recently active first.
func (g *Governor) List() ([]Snapshot, error) {
	runs, err := g.list()
	if err != nil {
		return nil, err
	}
	out := make([]Snapshot, 0, len(runs))
	for _, r := range runs {
		out = append(out, r.snapshot())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].LastSeen.After(out[j].LastSeen) })
	return out, nil
}

// Sweep evicts runs idle for longer than run_idle_ttl and returns their ids.
func (g *Governor) Sweep() ([]string, error) {
	cutoff := g.now().Add(-g.cfg.RunIdleTTL.Duration)
	var gone []string
	runs, err := g.list()
	if err != nil {
		return nil, err
	}
	for _, observed := range runs {
		deleted := false
		if err := g.update(observed.id, func(r *run) (*run, error) {
			deleted = r != nil && r.seen.Before(cutoff)
			if deleted {
				return nil, nil
			}
			return r, nil
		}); err != nil {
			return gone, err
		} else if deleted {
			gone = append(gone, observed.id)
		}
	}
	return gone, nil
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
