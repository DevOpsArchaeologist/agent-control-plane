// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package toolpin detects MCP tools whose definitions change after they
// were approved.
//
// An MCP tool's description and input schema go straight into the model's
// context, so a server that changes them can steer the model ("tool
// poisoning", or a "rug pull" when the change comes after approval). The
// gateway hashes each tool definition it sees in tools/list and compares it
// with a pinned hash. A tool whose definition no longer matches is hidden
// from tools/list and its calls are refused until an operator approves the
// new definition.
//
// Pinning covers the definition only. A server that keeps the same
// definition but changes what the tool does is not detected.
package toolpin

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"sync"

	"agentgw/internal/config"
)

// Mode selects how pins are established.
type Mode string

const (
	// Off disables pinning.
	Off Mode = "off"
	// TrustOnFirstUse pins the first definition seen for each tool.
	TrustOnFirstUse Mode = "trust_on_first_use"
	// Strict trusts only tools pinned in configuration.
	Strict Mode = "strict"
)

// Status is the verdict for one tool.
type Status int

const (
	// Trusted means the tool may be listed and called.
	Trusted Status = iota
	// Changed means the latest definition differs from the pinned one.
	Changed
	// Unpinned means strict mode has no pin for the tool.
	Unpinned
)

func (s Status) String() string {
	switch s {
	case Trusted:
		return "trusted"
	case Changed:
		return "changed"
	case Unpinned:
		return "unpinned"
	}
	return fmt.Sprintf("Status(%d)", int(s))
}

// Hash returns "sha256:<hex>" over a canonical form of one tool definition
// (a JSON object). Key order and whitespace do not matter; "_meta" is
// ignored because servers may put volatile data there.
func Hash(def []byte) (string, error) {
	var m map[string]any
	if err := json.Unmarshal(def, &m); err != nil {
		return "", fmt.Errorf("tool definition is not a JSON object: %w", err)
	}
	if m == nil {
		return "", errors.New("tool definition is not a JSON object")
	}
	delete(m, "_meta")
	canon, err := json.Marshal(m) // map keys are sorted by encoding/json
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(canon)
	return "sha256:" + hex.EncodeToString(sum[:]), nil
}

// Set holds the pins for one MCP server. It is safe for concurrent use.
type Set struct {
	mode Mode
	mu   sync.Mutex
	pin  map[string]string
	seen map[string]string
}

// NewSet builds a pin set. pins maps tool names to hashes from Hash.
func NewSet(mode Mode, pins map[string]string) *Set {
	s := &Set{mode: mode, pin: map[string]string{}, seen: map[string]string{}}
	for k, v := range pins {
		s.pin[k] = v
	}
	return s
}

// Observe records the definition hash a server just listed for a tool and
// returns the tool's status. In trust-on-first-use mode the first hash seen
// becomes the pin.
func (s *Set) Observe(name, hash string) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == TrustOnFirstUse {
		if _, ok := s.pin[name]; !ok {
			s.pin[name] = hash
		}
	}
	s.seen[name] = hash
	return s.status(name)
}

// Callable returns the status of a tool for a tools/call. A tool never
// listed through the gateway is trusted unless strict mode has no pin for
// it: its definition has not reached a model through this gateway.
func (s *Set) Callable(name string) Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status(name)
}

func (s *Set) status(name string) Status {
	if s.mode == Off {
		return Trusted
	}
	pin, pinned := s.pin[name]
	seen, observed := s.seen[name]
	switch {
	case observed && !pinned:
		return Unpinned
	case observed && seen != pin:
		return Changed
	case !observed && !pinned && s.mode == Strict:
		return Unpinned
	}
	return Trusted
}

// Approve pins the definition most recently seen for a tool. The approval
// lasts until the gateway restarts; add the hash to the configuration to
// keep it.
func (s *Set) Approve(name string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mode == Off {
		return errors.New("tool pinning is off for this server")
	}
	seen, ok := s.seen[name]
	if !ok {
		return fmt.Errorf("tool %q has not been listed through the gateway yet", name)
	}
	s.pin[name] = seen
	return nil
}

// Entry describes one tool for operators.
type Entry struct {
	Name   string `json:"name"`
	Pinned string `json:"pinned,omitempty"`
	Seen   string `json:"seen,omitempty"`
	Status string `json:"status"`
}

// Entries lists every pinned or seen tool, sorted by name.
func (s *Set) Entries() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	names := map[string]bool{}
	for n := range s.pin {
		names[n] = true
	}
	for n := range s.seen {
		names[n] = true
	}
	out := make([]Entry, 0, len(names))
	for n := range names {
		out = append(out, Entry{Name: n, Pinned: s.pin[n], Seen: s.seen[n], Status: s.status(n).String()})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out
}

// Registry holds the pin set of each MCP server, by server name.
type Registry map[string]*Set

// FromConfig builds a registry from the configured MCP servers.
func FromConfig(servers []config.MCPServer) Registry {
	r := Registry{}
	for _, s := range servers {
		r[s.Name] = NewSet(Mode(s.ToolPinning.Mode), s.ToolPinning.Pins)
	}
	return r
}
