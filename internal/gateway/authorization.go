// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package gateway

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"agentgw/internal/authorization"
	"agentgw/internal/policy"
)

type toolAuthorization struct {
	allowed         bool
	requireApproval bool
	reason          string
	decisionID      string
	policyVersion   string
	authorities     []string
}

func (s *Server) authorizeTool(ctx context.Context, c *call, server, tool string, rawArguments json.RawMessage) (toolAuthorization, error) {
	result := toolAuthorization{policyVersion: s.authz.PolicyVersion()}
	arguments, err := decodeArguments(rawArguments)
	if err != nil {
		result.reason = "tool arguments must be a JSON object"
		return result, nil
	}
	return s.authorizeAction(ctx, c, "mcp:call", authorization.Resource{
		Server: server, Tool: tool, Arguments: arguments,
	})
}

func (s *Server) authorizeA2A(ctx context.Context, c *call, peer, method string, rawParams json.RawMessage) (toolAuthorization, error) {
	result := toolAuthorization{policyVersion: s.authz.PolicyVersion()}
	arguments := map[string]any{"method": method}
	if len(rawParams) > 0 && !bytes.Equal(bytes.TrimSpace(rawParams), []byte("null")) {
		params, err := decodeArguments(rawParams)
		if err != nil {
			result.reason = "A2A params must be a JSON object"
			return result, nil
		}
		arguments["params"] = params
	}
	return s.authorizeAction(ctx, c, "a2a:invoke", authorization.Resource{
		Server: "a2a", Tool: peer, Arguments: arguments,
	})
}

func (s *Server) authorizeAction(ctx context.Context, c *call, action string, resource authorization.Resource) (toolAuthorization, error) {
	result := toolAuthorization{policyVersion: s.authz.PolicyVersion()}
	if !c.lineageKnown {
		result.reason = "delegation lineage is incomplete"
		return result, nil
	}

	authorities := append(append([]string(nil), c.ancestors...), c.agent.ID)
	result.authorities = authorities
	for _, id := range authorities {
		agent, ok := s.cfg.Agent(id)
		if !ok {
			return result, fmt.Errorf("authorization principal %q is not configured", id)
		}
		switch action {
		case "mcp:call":
			switch policy.Tool(agent, resource.Server+"/"+resource.Tool) {
			case policy.Deny:
				result.reason = "tool is not allowed for agent " + id
				return result, nil
			case policy.RequireApproval:
				result.requireApproval = true
			}
		case "a2a:invoke":
			if !policy.Peer(agent, resource.Tool) {
				result.reason = "A2A peer is not allowed for agent " + id
				return result, nil
			}
		}

		decision, err := s.authz.Evaluate(ctx, authorization.Input{
			Action: action,
			Principal: authorization.Principal{
				User: authorization.User{
					ID: c.rc.UserID, Issuer: c.rc.UserIssuer, Subject: c.rc.UserSubject,
					Verified: c.rc.UserVerified,
				},
				Agent: authorization.Agent{
					ID: agent.ID, TenantID: agent.TenantID, ApplicationID: agent.ApplicationID,
				},
			},
			ActingAgent: authorization.Agent{
				ID: c.agent.ID, TenantID: c.agent.TenantID, ApplicationID: c.agent.ApplicationID,
			},
			Run: authorization.Run{
				ID: c.rc.RunID, RootAgentID: c.rootAgentID, TenantID: c.rc.TenantID,
				RootApplicationID: c.rootApplicationID, DelegationDepth: c.depth,
			},
			Delegation: authorization.Delegation{Ancestors: c.ancestors},
			Resource:   resource,
		})
		if err != nil {
			return result, err
		}
		if decision.ID != "" {
			result.decisionID = decision.ID
		}
		if !decision.Allowed {
			result.reason = "authorization policy denied agent " + id
			return result, nil
		}
	}
	result.allowed = true
	return result, nil
}

func decodeArguments(raw []byte) (map[string]any, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.UseNumber()
	var arguments map[string]any
	if err := decoder.Decode(&arguments); err != nil {
		return nil, err
	}
	if arguments == nil {
		return nil, errors.New("arguments are not an object")
	}
	var extra any
	if err := decoder.Decode(&extra); !errors.Is(err, io.EOF) {
		if err == nil {
			return nil, errors.New("arguments contain trailing JSON")
		}
		return nil, err
	}
	return arguments, nil
}
