// Package runctx carries the identity of an agent run across LLM, MCP and
// A2A hops. The run ID is the primary key for budgets, audit and routing.
package runctx

import (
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
	RunID       string
	AgentID     string
	UserID      string
	ParentAgent string
	Depth       int
	TraceParent string
	NewRun      bool
}

// ErrUnauthenticated is returned when the caller cannot be identified.
var ErrUnauthenticated = errors.New("unauthenticated")

// Authenticator resolves the calling agent.
type Authenticator struct {
	mode string
	keys map[[32]byte]string // sha256(key) -> agent id
}

// NewAuthenticator builds an authenticator from config. API keys are read
// from the environment variables named in config.
func NewAuthenticator(c *config.Config) (*Authenticator, error) {
	a := &Authenticator{mode: c.Auth.Mode, keys: map[[32]byte]string{}}
	if c.Auth.Mode != "api_key" {
		return a, nil
	}
	for _, ag := range c.Agents {
		k := os.Getenv(ag.APIKeyEnv)
		if k == "" {
			return nil, errors.New("agent " + ag.ID + ": env " + ag.APIKeyEnv + " is empty")
		}
		a.keys[sha256.Sum256([]byte(k))] = ag.ID
	}
	return a, nil
}

// Agent returns the authenticated agent ID for a request.
func (a *Authenticator) Agent(r *http.Request) (string, error) {
	if a.mode == "header" {
		id := r.Header.Get(HeaderAgentID)
		if !validID.MatchString(id) {
			return "", ErrUnauthenticated
		}
		return id, nil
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
