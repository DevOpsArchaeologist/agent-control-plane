// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package runctx carries the identity of an agent run across LLM, MCP and
// A2A hops. The run ID is the primary key for budgets, audit and routing.
package runctx

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net/http"
	"os"
	"regexp"
	"strconv"
	"strings"

	"agentgw/internal/authn"
	"agentgw/internal/config"
)

// Header names propagated between agents and the gateway.
const (
	HeaderRunID       = "X-Agent-Run-ID"
	HeaderAgentID     = "X-Agent-ID"
	HeaderUserID      = "X-Agent-User"
	HeaderDepth       = "X-Agent-Delegation-Depth"
	HeaderParentAgent = "X-Agent-Parent"
	HeaderTraceParent = "Traceparent"
)

var validID = regexp.MustCompile(`^[A-Za-z0-9._:\-]{1,128}$`)

// Context identifies one hop of an agent run.
type Context struct {
	RunID         string
	AgentID       string
	TenantID      string
	ApplicationID string
	UserID        string
	UserIssuer    string
	UserSubject   string
	// UserVerified is set when UserID comes from a verified user token
	// rather than the unauthenticated X-Agent-User header.
	UserVerified bool
	ParentAgent  string
	Depth        int
	TraceParent  string
	NewRun       bool
}

// Errors returned by Authenticator.Agent.
var (
	// ErrUnauthenticated means the credentials are missing or invalid.
	ErrUnauthenticated = errors.New("unauthenticated")
	// ErrUnknownAgent means valid credentials map to no configured agent.
	ErrUnknownAgent = errors.New("credentials do not match a configured agent")
	// ErrIdentityUnavailable means tokens cannot be checked right now.
	ErrIdentityUnavailable = errors.New("identity provider unavailable")
)

// Authenticator resolves the calling agent.
type Authenticator struct {
	mode string
	cfg  *config.Config
	keys map[[32]byte]string // sha256(key) -> agent id
	jwt  *authn.Verifier
}

// NewAuthenticator builds an authenticator from config. API keys are read
// from the environment variables named in config; JWT signing keys are
// fetched from the issuers on first use.
func NewAuthenticator(c *config.Config) (*Authenticator, error) {
	a := &Authenticator{mode: c.Auth.Mode, cfg: c, keys: map[[32]byte]string{}}
	switch c.Auth.Mode {
	case "jwt":
		a.jwt = authn.New(c.Auth.JWT.Issuers, nil)
	case "api_key":
		for _, ag := range c.Agents {
			k := os.Getenv(ag.APIKeyEnv)
			if k == "" {
				return nil, errors.New("agent " + ag.ID + ": env " + ag.APIKeyEnv + " is empty")
			}
			a.keys[sha256.Sum256([]byte(k))] = ag.ID
		}
	}
	return a, nil
}

// Agent returns the authenticated agent ID for a request.
func (a *Authenticator) Agent(r *http.Request) (string, error) {
	switch a.mode {
	case "header":
		id := r.Header.Get(HeaderAgentID)
		if !validID.MatchString(id) {
			return "", ErrUnauthenticated
		}
		return id, nil
	case "jwt":
		id, err := a.jwt.Verify(r.Context(), bearer(r))
		if errors.Is(err, authn.ErrUnavailable) {
			return "", ErrIdentityUnavailable
		}
		if err != nil {
			return "", ErrUnauthenticated
		}
		ag, ok := a.cfg.AgentBySubject(id.Claim(a.cfg.Auth.JWT.Claim))
		if !ok {
			return "", ErrUnknownAgent
		}
		return ag.ID, nil
	}
	key := bearer(r)
	if key == "" {
		return "", ErrUnauthenticated
	}
	sum := sha256.Sum256([]byte(key))
	for h, id := range a.keys {
		if subtle.ConstantTimeCompare(h[:], sum[:]) == 1 {
			return id, nil
		}
	}
	return "", ErrUnauthenticated
}

// Ready reports whether agent credentials can be checked.
func (a *Authenticator) Ready(ctx context.Context) error {
	if a.jwt != nil {
		return a.jwt.Ready(ctx)
	}
	return nil
}

func bearer(r *http.Request) string {
	h := r.Header.Get("Authorization")
	if strings.HasPrefix(strings.ToLower(h), "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	return r.Header.Get("X-Api-Key")
}

// FromRequest builds the run context for an authenticated agent. A missing
// or malformed run ID starts a new run.
func FromRequest(r *http.Request, agentID string) Context {
	c := Context{
		AgentID:     agentID,
		RunID:       r.Header.Get(HeaderRunID),
		UserID:      r.Header.Get(HeaderUserID),
		ParentAgent: r.Header.Get(HeaderParentAgent),
		TraceParent: r.Header.Get(HeaderTraceParent),
	}
	if !validID.MatchString(c.RunID) {
		c.RunID = NewID("run_")
		c.NewRun = true
	}
	if c.UserID != "" && !validID.MatchString(c.UserID) {
		c.UserID = ""
	}
	if c.ParentAgent != "" && !validID.MatchString(c.ParentAgent) {
		c.ParentAgent = ""
	}
	if d, err := strconv.Atoi(r.Header.Get(HeaderDepth)); err == nil && d >= 0 && d < 1000 {
		c.Depth = d
	}
	if c.TraceParent == "" {
		// Derive the trace ID from the run ID so every hop of a run lands
		// in one trace even when agents do not propagate W3C context.
		sum := sha256.Sum256([]byte(c.RunID))
		c.TraceParent = "00-" + hex.EncodeToString(sum[:16]) + "-" + randHex(8) + "-01"
	}
	return c
}

// Propagate writes run headers onto an outbound request.
func (c Context) Propagate(h http.Header) {
	h.Set(HeaderRunID, c.RunID)
	if c.UserID != "" {
		h.Set(HeaderUserID, c.UserID)
	}
	h.Set(HeaderTraceParent, c.TraceParent)
}

// NewID returns a random identifier with the given prefix.
func NewID(prefix string) string { return prefix + randHex(12) }

func randHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
