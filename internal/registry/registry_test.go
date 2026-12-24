// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package registry

import (
	"context"
	"errors"
	"fmt"
	"os"
	"testing"
	"time"
)

func TestValidateAgent(t *testing.T) {
	valid := Agent{
		ID: "agent-1", TenantID: "tenant-1", ApplicationID: "app-1",
		DisplayName: "Agent one", Status: "registered",
	}
	if err := Validate(valid); err != nil {
		t.Fatalf("valid agent rejected: %v", err)
	}
	for name, mutate := range map[string]func(*Agent){
		"invalid id":          func(a *Agent) { a.ID = "bad/id" },
		"invalid tenant":      func(a *Agent) { a.TenantID = "" },
		"invalid application": func(a *Agent) { a.ApplicationID = "app id" },
		"empty display name":  func(a *Agent) { a.DisplayName = "  " },
		"invalid status":      func(a *Agent) { a.Status = "active" },
		"long description":    func(a *Agent) { a.Description = string(make([]byte, 4001)) },
	} {
		t.Run(name, func(t *testing.T) {
			agent := valid
			mutate(&agent)
			if err := Validate(agent); !errors.Is(err, ErrInvalid) {
				t.Fatalf("want ErrInvalid, got %v", err)
			}
		})
	}
}

func TestPostgresStoreCRUDAndTenantIsolation(t *testing.T) {
	dsn := os.Getenv("AGENTGW_TEST_DATABASE_URL")
	if dsn == "" {
		t.Skip("set AGENTGW_TEST_DATABASE_URL to run PostgreSQL integration test")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	store, err := OpenPostgres(ctx, dsn)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()

	suffix := fmt.Sprintf("%d", time.Now().UnixNano())
	tenantA, tenantB := "test-a-"+suffix, "test-b-"+suffix
	defer func() {
		_, _ = store.db.ExecContext(context.Background(),
			`DELETE FROM agent_registry_audit WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
		_, _ = store.db.ExecContext(context.Background(),
			`DELETE FROM agent_registry WHERE tenant_id IN ($1, $2)`, tenantA, tenantB)
	}()

	agent := Agent{
		ID: "worker", TenantID: tenantA, ApplicationID: "app",
		DisplayName: "Worker", Status: "registered",
	}
	created, err := store.Create(ctx, agent)
	if err != nil {
		t.Fatal(err)
	}
	if created.CreatedAt.IsZero() || created.UpdatedAt.IsZero() {
		t.Fatalf("database timestamps missing: %+v", created)
	}
	if _, err := store.Create(ctx, agent); !errors.Is(err, ErrAlreadyExists) {
		t.Fatalf("duplicate create: %v", err)
	}
	otherTenant := agent
	otherTenant.TenantID = tenantB
	if _, err := store.Create(ctx, otherTenant); err != nil {
		t.Fatalf("same agent ID in another tenant: %v", err)
	}
	if _, err := store.Get(ctx, tenantB, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing agent: %v", err)
	}
	if _, err := store.Get(ctx, tenantB, agent.ID); err != nil {
		t.Fatalf("other tenant's entry: %v", err)
	}

	listed, err := store.List(ctx, tenantA, Filter{Query: "Work", Status: "registered", Limit: 10})
	if err != nil || len(listed) != 1 || listed[0].ID != agent.ID {
		t.Fatalf("tenant A list: %+v, %v", listed, err)
	}
	listed, err = store.List(ctx, tenantB, Filter{Limit: 10})
	if err != nil || len(listed) != 1 || listed[0].TenantID != tenantB {
		t.Fatalf("tenant B list: %+v, %v", listed, err)
	}

	created.Status = "archived"
	updated, err := store.Update(ctx, created)
	if err != nil || updated.Status != "archived" {
		t.Fatalf("update: %+v, %v", updated, err)
	}
	if _, err := store.Get(ctx, "another-tenant", agent.ID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant lookup: %v", err)
	}

	var auditCount int
	if err := store.db.QueryRowContext(ctx,
		`SELECT count(*) FROM agent_registry_audit WHERE tenant_id = $1 AND agent_id = $2`,
		tenantA, agent.ID).Scan(&auditCount); err != nil || auditCount != 2 {
		t.Fatalf("audit events: %d, %v", auditCount, err)
	}
}
