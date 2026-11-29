// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"time"

	"agentgw/internal/awsauth"
	"agentgw/internal/config"
	"agentgw/internal/runctx"
)

// modelURL joins a backend base URL and the model's endpoint path: Chat
// Completions, Messages for api: anthropic, or Converse for api: bedrock.
// Base URLs may end in a slash, as provider docs often write them.
func modelURL(m config.Model, backend string, stream bool) string {
	switch m.API {
	case "anthropic":
		return strings.TrimRight(backend, "/") + "/messages"
	case "bedrock":
		return bedrockURL(backend, upstreamName(m), stream)
	}
	return strings.TrimRight(backend, "/") + "/chat/completions"
}

// upstreamName is the model name the backend expects.
func upstreamName(m config.Model) string {
	if m.UpstreamModel != "" {
		return m.UpstreamModel
	}
	return m.Name
}

// toNative translates an OpenAI request for a model with a native API, and
// returns the request fields that API cannot take. Other models get the
// body unchanged.
func toNative(m config.Model, body []byte) ([]byte, []string, error) {
	switch m.API {
	case "anthropic":
		return toAnthropic(body, m)
	case "bedrock":
		b, _, dropped, err := toBedrock(body, m)
		return b, dropped, err
	}
	return body, nil, nil
}

// fromNative translates a native API response into a chat completion.
// Other models' responses are parsed for usage and returned unchanged.
func fromNative(m config.Model, b []byte) ([]byte, usage, error) {
	switch m.API {
	case "anthropic":
		return fromAnthropic(b)
	case "bedrock":
		return fromBedrock(b, upstreamName(m))
	}
	var parsed struct {
		Usage usage `json:"usage"`
	}
	_ = json.Unmarshal(b, &parsed)
	return b, parsed.Usage, nil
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

// signModelRequest signs a request to a model with aws_auth: sigv4 using
// the process's AWS credentials. Call it after every header is set.
func (s *Server) signModelRequest(ctx context.Context, req *http.Request, m config.Model, backend string, body []byte) error {
	if m.AWSAuth != "sigv4" {
		return nil
	}
	c, err := s.aws.Retrieve(ctx)
	if err != nil {
		return err
	}
	awsauth.Sign(req, body, c, m.SigningRegion(backend), "bedrock", time.Now())
	return nil
}
