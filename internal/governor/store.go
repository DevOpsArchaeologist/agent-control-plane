// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package governor

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"time"

	"agentgw/internal/config"

	"github.com/redis/go-redis/v9"
)

type stateStore interface {
	Update(context.Context, string, func(*run) (*run, error)) error
	Get(context.Context, string) (*run, bool, error)
	List(context.Context) ([]*run, error)
	Ready(context.Context) error
}

type memoryStore struct {
	mu   sync.Mutex
	runs map[string]*run
}

func newMemoryStore() *memoryStore {
	return &memoryStore{runs: map[string]*run{}}
}

func (s *memoryStore) Update(_ context.Context, id string, update func(*run) (*run, error)) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	next, err := update(s.runs[id])
	if next == nil {
		delete(s.runs, id)
	} else {
		s.runs[id] = next
	}
	return err
}

func (s *memoryStore) Get(_ context.Context, id string) (*run, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r, ok := s.runs[id]
	if !ok {
		return nil, false, nil
	}
	return cloneRun(r), true, nil
}

func (s *memoryStore) List(_ context.Context) ([]*run, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]*run, 0, len(s.runs))
	for _, r := range s.runs {
		out = append(out, cloneRun(r))
	}
	return out, nil
}

func (s *memoryStore) Ready(context.Context) error { return nil }

type redisStore struct {
	client redis.UniversalClient
	prefix string
	ttl    time.Duration
}

func newRedisStore(client redis.UniversalClient, ttl time.Duration) *redisStore {
	return &redisStore{client: client, prefix: "agentgw:run:", ttl: ttl}
}

func (s *redisStore) key(id string) string {
	sum := sha256.Sum256([]byte(id))
	return s.prefix + hex.EncodeToString(sum[:])
}

func (s *redisStore) Update(ctx context.Context, id string, update func(*run) (*run, error)) error {
	key := s.key(id)
	for attempt := 0; attempt < 16; attempt++ {
		var updateErr error
		err := s.client.Watch(ctx, func(tx *redis.Tx) error {
			raw, err := tx.Get(ctx, key).Bytes()
			var current *run
			switch {
			case err == nil:
				current, err = unmarshalRun(raw)
				if err != nil {
					return err
				}
			case errors.Is(err, redis.Nil):
			default:
				return err
			}

			next, err := update(current)
			updateErr = err
			_, err = tx.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
				if next == nil {
					pipe.Del(ctx, key)
					return nil
				}
				raw, err := marshalRun(next)
				if err != nil {
					return err
				}
				pipe.Set(ctx, key, raw, s.ttl)
				return nil
			})
			return err
		}, key)
		if errors.Is(err, redis.TxFailedErr) {
			continue
		}
		if err != nil {
			return err
		}
		return updateErr
	}
	return errors.New("redis run state update conflicted too many times")
}

func (s *redisStore) Get(ctx context.Context, id string) (*run, bool, error) {
	raw, err := s.client.Get(ctx, s.key(id)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, err
	}
	r, err := unmarshalRun(raw)
	if err != nil {
		return nil, false, err
	}
	return r, true, nil
}

func (s *redisStore) List(ctx context.Context) ([]*run, error) {
	var out []*run
	iter := s.client.Scan(ctx, 0, s.prefix+"*", 100).Iterator()
	for key := range iter.Vals(ctx) {
		raw, err := s.client.Get(ctx, key).Bytes()
		if errors.Is(err, redis.Nil) {
			continue
		}
		if err != nil {
			return nil, err
		}
		r, err := unmarshalRun(raw)
		if err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	if err := iter.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

func (s *redisStore) Ready(ctx context.Context) error { return s.client.Ping(ctx).Err() }

type storedApproval struct {
	Approval
	Fingerprint string `json:"fingerprint"`
}

type storedRun struct {
	ID, Root, User              string
	UserIssuer, UserSubject     string
	TenantID, RootApplicationID string
	UserVerified                bool
	Limits                      storedLimits
	Members                     map[string]int
	Parents                     map[string]string
	Started, Seen               time.Time
	Steps, Tools                int
	TokIn, TokOut               int64
	Cost                        float64
	Halted                      string
	ConsecErr                   int
	LLMHist, ActHist            []string
	Approvals                   map[string]storedApproval
	Dedup                       map[string]storedCached
}

type storedCached struct {
	Body        []byte
	ContentType string
}

type storedLimits struct {
	MaxSteps           int
	MaxToolCalls       int
	MaxTokens          int64
	MaxCostUSD         float64
	MaxDuration        int64
	MaxDelegationDepth int
}

func marshalRun(r *run) ([]byte, error) {
	approvals := make(map[string]storedApproval, len(r.approvals))
	for id, a := range r.approvals {
		approvals[id] = storedApproval{Approval: *a, Fingerprint: a.fp}
	}
	dedup := make(map[string]storedCached, len(r.dedup))
	for key, c := range r.dedup {
		dedup[key] = storedCached{Body: c.body, ContentType: c.ctype}
	}
	state := storedRun{
		ID: r.id, Root: r.root, User: r.user, UserIssuer: r.userIssuer, UserSubject: r.userSubject,
		TenantID: r.tenantID, RootApplicationID: r.rootApplicationID, UserVerified: r.userVerified,
		Limits: storedLimits{
			MaxSteps: r.limits.MaxSteps, MaxToolCalls: r.limits.MaxToolCalls,
			MaxTokens: r.limits.MaxTokens, MaxCostUSD: r.limits.MaxCostUSD,
			MaxDuration: int64(r.limits.MaxDuration.Duration), MaxDelegationDepth: r.limits.MaxDelegationDepth,
		}, Members: r.members, Parents: r.parents,
		Started: r.started, Seen: r.seen, Steps: r.steps, Tools: r.tools,
		TokIn: r.tokIn, TokOut: r.tokOut, Cost: r.cost, Halted: r.halted,
		ConsecErr: r.consecErr, LLMHist: r.llmHist, ActHist: r.actHist,
		Approvals: approvals, Dedup: dedup,
	}
	return json.Marshal(state)
}

func unmarshalRun(raw []byte) (*run, error) {
	var state storedRun
	if err := json.Unmarshal(raw, &state); err != nil {
		return nil, fmt.Errorf("decode Redis run state: %w", err)
	}
	r := &run{
		id: state.ID, root: state.Root, user: state.User,
		userIssuer: state.UserIssuer, userSubject: state.UserSubject, userVerified: state.UserVerified,
		tenantID: state.TenantID, rootApplicationID: state.RootApplicationID, limits: config.Limits{
			MaxSteps: state.Limits.MaxSteps, MaxToolCalls: state.Limits.MaxToolCalls,
			MaxTokens: state.Limits.MaxTokens, MaxCostUSD: state.Limits.MaxCostUSD,
			MaxDuration:        config.Duration{Duration: time.Duration(state.Limits.MaxDuration)},
			MaxDelegationDepth: state.Limits.MaxDelegationDepth,
		},
		members: state.Members, parents: state.Parents, started: state.Started, seen: state.Seen,
		steps: state.Steps, tools: state.Tools, tokIn: state.TokIn, tokOut: state.TokOut,
		cost: state.Cost, halted: state.Halted, consecErr: state.ConsecErr,
		llmHist: state.LLMHist, actHist: state.ActHist,
		approvals: map[string]*Approval{}, dedup: map[string]cached{},
	}
	for id, a := range state.Approvals {
		a.fp = a.Fingerprint
		r.approvals[id] = &a.Approval
	}
	if r.members == nil {
		r.members = map[string]int{}
	}
	if r.parents == nil {
		r.parents = map[string]string{}
	}
	if r.approvals == nil {
		r.approvals = map[string]*Approval{}
	}
	for key, c := range state.Dedup {
		r.dedup[key] = cached{body: c.Body, ctype: c.ContentType}
	}
	return r, nil
}

func cloneRun(r *run) *run {
	copy := *r
	copy.llmHist = append([]string(nil), r.llmHist...)
	copy.actHist = append([]string(nil), r.actHist...)
	copy.members = make(map[string]int, len(r.members))
	for id, depth := range r.members {
		copy.members[id] = depth
	}
	copy.parents = make(map[string]string, len(r.parents))
	for id, parent := range r.parents {
		copy.parents[id] = parent
	}
	copy.approvals = make(map[string]*Approval, len(r.approvals))
	for id, approval := range r.approvals {
		a := *approval
		copy.approvals[id] = &a
	}
	copy.dedup = make(map[string]cached, len(r.dedup))
	for key, result := range r.dedup {
		result.body = append([]byte(nil), result.body...)
		copy.dedup[key] = result
	}
	return &copy
}
