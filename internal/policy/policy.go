// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package policy decides what an agent may call. Tools, services and A2A
// peers are default-deny; models are default-allow (spend is bounded by the
// governor).
package policy

import (
	"path"

	"agentgw/internal/config"
)

// Decision is the outcome of a tool policy check.
type Decision int

// Decisions, in increasing order of permissiveness.
const (
	Deny Decision = iota
	RequireApproval
	Allow
)

func (d Decision) String() string {
	switch d {
	case Allow:
		return "allow"
	case RequireApproval:
		return "require_approval"
	default:
		return "deny"
	}
}

// Match reports whether s matches any glob pattern. "*" and "**" match
// everything; other patterns use path.Match, so "github/*" matches
// "github/create_issue".
func Match(patterns []string, s string) bool {
	for _, p := range patterns {
		if p == "*" || p == "**" {
			return true
		}
		if ok, _ := path.Match(p, s); ok {
			return true
		}
	}
	return false
}

// Tool decides a call to target ("server/tool"). Deny wins over
// require_approval, which wins over allow. Unlisted tools are denied.
func Tool(a *config.Agent, target string) Decision {
	switch {
	case Match(a.Tools.Deny, target):
		return Deny
	case Match(a.Tools.RequireApproval, target):
		return RequireApproval
	case Match(a.Tools.Allow, target):
		return Allow
	}
	return Deny
}

// Model reports whether the agent may use a logical model. An empty
// allow-list permits every configured model.
func Model(a *config.Agent, model string) bool {
	return len(a.AllowedModels) == 0 || Match(a.AllowedModels, model)
}

// Service reports whether the agent may call an inference service. Services
// run on GPUs and cost money, so they are default-deny, like tools and peers.
func Service(a *config.Agent, name string) bool {
	return Match(a.AllowedServices, name)
}

// Peer reports whether the agent may delegate to an A2A peer.
func Peer(a *config.Agent, peer string) bool {
	return Match(a.A2APeers, peer)
}
