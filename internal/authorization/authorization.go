// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package authorization evaluates local Rego policies and stores agent
// revocation state.
package authorization

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"agentgw/internal/config"

	"github.com/open-policy-agent/opa/v1/rego"
	"github.com/redis/go-redis/v9"
)

var (
	// ErrUnknownAgent indicates an identity is not in the configured registry.
	ErrUnknownAgent = errors.New("unknown agent")
	// ErrRevocationDisabled indicates the revocation control is not enabled.
	ErrRevocationDisabled = errors.New("agent revocation is not enabled")
)

// User is the verified human identity associated with a run.
type User struct {
	ID       string `json:"id"`
	Issuer   string `json:"issuer"`
	Subject  string `json:"subject"`
	Verified bool   `json:"verified"`
}

// Agent is a configured agent identity and its tenant/application scope.
type Agent struct {
	ID            string `json:"id"`
	TenantID      string `json:"tenant_id"`
	ApplicationID string `json:"application_id"`
}

// Principal combines the human user and agent responsible for an action.
type Principal struct {
	User  User  `json:"user"`
	Agent Agent `json:"agent"`
}

// Run is the root execution context used for an authorization decision.
type Run struct {
	ID                string `json:"id"`
	RootAgentID       string `json:"root_agent_id"`
	TenantID          string `json:"tenant_id"`
	RootApplicationID string `json:"root_application_id"`
	DelegationDepth   int    `json:"delegation_depth"`
}

// Delegation describes the agent ancestors that delegated the action.
type Delegation struct {
	Ancestors []string `json:"ancestors"`
}

// Resource identifies the MCP or A2A target and its request arguments.
type Resource struct {
	Server    string         `json:"server"`
	Tool      string         `json:"tool"`
	Arguments map[string]any `json:"arguments"`
}

// Input is the trusted request context presented to Rego. Arguments are
// available to policy evaluation only and are never added to authorization
// ledger events.
type Input struct {
	Action      string     `json:"action"`
	Principal   Principal  `json:"principal"`
	ActingAgent Agent      `json:"acting_agent"`
	Run         Run        `json:"run"`
	Delegation  Delegation `json:"delegation"`
	Resource    Resource   `json:"resource"`
}

// Decision is the outcome and audit identity of a policy evaluation.
type Decision struct {
	ID            string
	Allowed       bool
	PolicyVersion string
}

type revocationStore interface {
	Check(context.Context, []string) (string, error)
	Set(context.Context, string, bool) error
}

// Engine evaluates one compiled policy and checks revocation state.
type Engine struct {
	query             *rego.PreparedEvalQuery
	policyVersion     string
	agents            map[string]struct{}
	store             revocationStore
	revocationEnabled bool
}

// New compiles the configured Rego policy and uses Redis for shared
// revocation state when a Redis client is supplied.
func New(cfg *config.Config, client redis.UniversalClient) (*Engine, error) {
	e := &Engine{
		agents: make(map[string]struct{}, len(cfg.Agents)), store: newMemoryStore(),
		revocationEnabled: cfg.Authorization.AgentRevocation || cfg.Authorization.Policy != "",
	}
	if client != nil && e.revocationEnabled {
		e.store = redisRevocationStore{client: client}
	}
	for _, agent := range cfg.Agents {
		e.agents[agent.ID] = struct{}{}
	}
	if strings.TrimSpace(cfg.Authorization.Policy) == "" {
		return e, nil
	}
	sum := sha256.Sum256([]byte(cfg.Authorization.Policy))
	e.policyVersion = hex.EncodeToString(sum[:])
	query, err := rego.New(
		rego.Query("data.agentgw.authz.allow"),
		rego.Module("agentgw.rego", cfg.Authorization.Policy),
	).PrepareForEval(context.Background())
	if err != nil {
		return nil, fmt.Errorf("compile authorization policy: %w", err)
	}
	e.query = &query
	return e, nil
}

// Enabled reports whether a Rego policy is configured.
func (e *Engine) Enabled() bool { return e != nil && e.query != nil }

// RevocationEnabled reports whether runtime agent revocation is active.
func (e *Engine) RevocationEnabled() bool {
	return e != nil && e.revocationEnabled
}

// PolicyVersion returns the hash identifying the loaded policy.
func (e *Engine) PolicyVersion() string {
	if e == nil {
		return ""
	}
	return e.policyVersion
}

// Evaluate defaults to deny unless the policy returns the boolean true.
func (e *Engine) Evaluate(ctx context.Context, input Input) (Decision, error) {
	decision := Decision{PolicyVersion: e.policyVersion}
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return decision, fmt.Errorf("create authorization decision id: %w", err)
	}
	decision.ID = "authz_" + hex.EncodeToString(id[:])

	if e.query == nil {
		decision.Allowed = true
		return decision, nil
	}
	evalCtx, cancel := context.WithTimeout(ctx, 100*time.Millisecond)
	defer cancel()
	results, err := e.query.Eval(evalCtx, rego.EvalInput(input))
	if err != nil {
		return decision, fmt.Errorf("evaluate authorization policy: %w", err)
	}
	if len(results) != 1 || len(results[0].Expressions) != 1 {
		return decision, nil
	}
	allowed, ok := results[0].Expressions[0].Value.(bool)
	decision.Allowed = ok && allowed
	return decision, nil
}

// CheckActive returns the first revoked agent in ids. Unknown configured
// identities are treated as an error rather than silently accepted.
func (e *Engine) CheckActive(ctx context.Context, ids []string) (string, error) {
	if !e.revocationEnabled {
		return "", nil
	}
	for _, id := range ids {
		if _, ok := e.agents[id]; !ok {
			return id, ErrUnknownAgent
		}
	}
	return e.store.Check(ctx, ids)
}

// Revoke disables a configured agent for subsequent requests.
func (e *Engine) Revoke(ctx context.Context, id string) error {
	if !e.revocationEnabled {
		return ErrRevocationDisabled
	}
	if _, ok := e.agents[id]; !ok {
		return ErrUnknownAgent
	}
	return e.store.Set(ctx, id, true)
}

// Restore re-enables a previously revoked configured agent.
func (e *Engine) Restore(ctx context.Context, id string) error {
	if !e.revocationEnabled {
		return ErrRevocationDisabled
	}
	if _, ok := e.agents[id]; !ok {
		return ErrUnknownAgent
	}
	return e.store.Set(ctx, id, false)
}

type memoryStore struct {
	mu      sync.RWMutex
	revoked map[string]bool
}

func newMemoryStore() *memoryStore {
	return &memoryStore{revoked: map[string]bool{}}
}

func (s *memoryStore) Check(_ context.Context, ids []string) (string, error) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, id := range ids {
		if s.revoked[id] {
			return id, nil
		}
	}
	return "", nil
}

func (s *memoryStore) Set(_ context.Context, id string, revoked bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.revoked[id] = revoked
	return nil
}

type redisRevocationStore struct {
	client redis.UniversalClient
}

func (s redisRevocationStore) Check(ctx context.Context, ids []string) (string, error) {
	if len(ids) == 0 {
		return "", nil
	}
	keys := make([]string, len(ids))
	for i, id := range ids {
		keys[i] = revocationKey(id)
	}
	values, err := s.client.MGet(ctx, keys...).Result()
	if err != nil {
		return "", fmt.Errorf("read agent revocation state: %w", err)
	}
	for i, value := range values {
		if value == "revoked" {
			return ids[i], nil
		}
	}
	return "", nil
}

func (s redisRevocationStore) Set(ctx context.Context, id string, revoked bool) error {
	key := revocationKey(id)
	if !revoked {
		return s.client.Del(ctx, key).Err()
	}
	return s.client.Set(ctx, key, "revoked", 0).Err()
}

func revocationKey(id string) string {
	return "agentgw:{authorization}:revoked:" + base64.RawURLEncoding.EncodeToString([]byte(id))
}
