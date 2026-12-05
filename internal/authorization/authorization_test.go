// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package authorization

import (
	"context"
	"errors"
	"testing"

	"agentgw/internal/config"

	"github.com/alicebob/miniredis/v2"
	"github.com/redis/go-redis/v9"
)

func TestEvaluateDefaultsToDenyAndUsesTrustedContext(t *testing.T) {
	cfg := &config.Config{
		Agents: []config.Agent{{ID: "reader", TenantID: "tenant-a", ApplicationID: "app-a"}},
		Authorization: config.AuthorizationConfig{Policy: `
package agentgw.authz
import rego.v1

default allow := false

allow if {
	input.action == "mcp:call"
	input.principal.agent.tenant_id == "tenant-a"
	input.resource.server == "kdbx"
	input.resource.tool == "search"
	input.resource.arguments.dataset == "market"
}
`},
	}
	engine, err := New(cfg, nil)
	if err != nil {
		t.Fatal(err)
	}
	input := Input{
		Action: "mcp:call",
		Principal: Principal{Agent: Agent{
			ID: "reader", TenantID: "tenant-a", ApplicationID: "app-a",
		}},
		ActingAgent: Agent{ID: "reader", TenantID: "tenant-a", ApplicationID: "app-a"},
		Resource:    Resource{Server: "kdbx", Tool: "search", Arguments: map[string]any{"dataset": "market"}},
	}
	allowed, err := engine.Evaluate(context.Background(), input)
	if err != nil || !allowed.Allowed || allowed.PolicyVersion == "" || allowed.ID == "" {
		t.Fatalf("allowed decision = %+v, err=%v", allowed, err)
	}

	input.Resource.Arguments["dataset"] = "restricted"
	denied, err := engine.Evaluate(context.Background(), input)
	if err != nil || denied.Allowed {
		t.Fatalf("denied decision = %+v, err=%v", denied, err)
	}
}

func TestInvalidPolicyFailsInitialization(t *testing.T) {
	cfg := &config.Config{
		Agents:        []config.Agent{{ID: "reader", TenantID: "tenant-a", ApplicationID: "app-a"}},
		Authorization: config.AuthorizationConfig{Policy: "package agentgw.authz\nallow if {"},
	}
	if _, err := New(cfg, nil); err == nil {
		t.Fatal("invalid Rego policy should fail initialization")
	}
}

func TestRedisRevocationIsSharedAndRestorable(t *testing.T) {
	server := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: server.Addr()})
	t.Cleanup(func() { _ = client.Close() })
	cfg := &config.Config{
		Agents:        []config.Agent{{ID: "reader"}},
		Authorization: config.AuthorizationConfig{AgentRevocation: true},
	}
	first, err := New(cfg, client)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(cfg, client)
	if err != nil {
		t.Fatal(err)
	}
	if err := first.Revoke(context.Background(), "reader"); err != nil {
		t.Fatal(err)
	}
	if id, err := second.CheckActive(context.Background(), []string{"reader"}); err != nil || id != "reader" {
		t.Fatalf("revoked agent = %q, err=%v", id, err)
	}
	if err := second.Restore(context.Background(), "reader"); err != nil {
		t.Fatal(err)
	}
	if id, err := first.CheckActive(context.Background(), []string{"reader"}); err != nil || id != "" {
		t.Fatalf("restored agent = %q, err=%v", id, err)
	}
	if err := first.Revoke(context.Background(), "unknown"); !errors.Is(err, ErrUnknownAgent) {
		t.Fatalf("unknown agent revoke error = %v", err)
	}
}

func TestRevocationMustBeEnabled(t *testing.T) {
	engine, err := New(&config.Config{Agents: []config.Agent{{ID: "reader"}}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if err := engine.Revoke(context.Background(), "reader"); !errors.Is(err, ErrRevocationDisabled) {
		t.Fatalf("revoke error = %v", err)
	}
}
