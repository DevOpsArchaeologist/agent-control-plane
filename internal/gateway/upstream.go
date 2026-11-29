// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"net/http"
	"strings"

	"agentgw/internal/config"
	"agentgw/internal/runctx"
)

// modelURL joins a backend base URL and the chat completions path. Base
// URLs may end in a slash, as provider docs often write them.
func modelURL(backend string) string {
	return strings.TrimRight(backend, "/") + "/chat/completions"
}

// setModelHeaders adds a model's extra headers, its API key and the run
// headers to an outbound model request. External models get only the
// trace context: run, agent and user IDs stay inside the trust boundary.
func setModelHeaders(h http.Header, m config.Model, rc runctx.Context) {
	for k, v := range m.Headers {
		h.Set(k, v)
	}
	if key := envHeader(m.APIKeyEnv); key != "" {
		if m.APIKeyHeader == "" || strings.EqualFold(m.APIKeyHeader, "Authorization") {
			h.Set("Authorization", "Bearer "+key)
		} else {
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
