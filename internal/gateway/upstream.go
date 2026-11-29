// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"net/http"
	"strings"

	"agentgw/internal/config"
	"agentgw/internal/runctx"
)

// modelURL joins a backend base URL and the model's endpoint path: Chat
// Completions, or Messages for api: anthropic. Base URLs may end in a
// slash, as provider docs often write them.
func modelURL(m config.Model, backend string) string {
	path := "/chat/completions"
	if m.API == "anthropic" {
		path = "/messages"
	}
	return strings.TrimRight(backend, "/") + path
}

// setModelHeaders adds a model's extra headers, its API key and the run
// headers to an outbound model request. External models get only the
// trace context: run, agent and user IDs stay inside the trust boundary.
func setModelHeaders(h http.Header, m config.Model, rc runctx.Context) {
	for k, v := range m.Headers {
		h.Set(k, v)
	}
	if m.API == "anthropic" {
		h.Set("anthropic-version", anthropicVersion)
	}
	if key := envHeader(m.APIKeyEnv); key != "" {
		switch {
		case m.API == "anthropic" && m.APIKeyHeader == "":
			h.Set("x-api-key", key)
		case m.APIKeyHeader == "" || strings.EqualFold(m.APIKeyHeader, "Authorization"):
			h.Set("Authorization", "Bearer "+key)
		default:
			h.Set(m.APIKeyHeader, key)
		}
	}
	if m.External {
		if rc.TraceParent != "" {
			h.Set(runctx.HeaderTraceParent, rc.TraceParent)
		}
		return
	}
	rc.Propagate(h)
	h.Set(runctx.HeaderAgentID, rc.AgentID)
}
