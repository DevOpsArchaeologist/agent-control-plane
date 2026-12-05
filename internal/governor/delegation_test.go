// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package governor

import (
	"errors"
	"reflect"
	"testing"

	"agentgw/internal/runctx"
)

func TestEntryCarriesDelegationLineageAndRunIdentity(t *testing.T) {
	cfg := testCfg(t, base)
	cfg.Defaults.MaxDelegationDepth = 3
	g := New(cfg)
	root := runctx.Context{
		RunID: "lineage", AgentID: "a", TenantID: "tenant-a", ApplicationID: "app-a",
		UserID: "alice", UserIssuer: "https://idp.example", UserSubject: "sub-alice", UserVerified: true,
	}
	if _, err := g.Enter(root); err != nil {
		t.Fatal(err)
	}
	if err := g.Delegate("lineage", "a", "b", 1); err != nil {
		t.Fatal(err)
	}
	if err := g.Delegate("lineage", "b", "c", 2); err != nil {
		t.Fatal(err)
	}

	entry, err := g.Enter(runctx.Context{RunID: "lineage", AgentID: "c", TenantID: "tenant-a"})
	if err != nil {
		t.Fatal(err)
	}
	if !entry.LineageKnown || entry.ParentAgentID != "b" || entry.RootAgentID != "a" ||
		entry.RootApplicationID != "app-a" || entry.UserIssuer != "https://idp.example" ||
		entry.UserSubject != "sub-alice" || !entry.UserVerified ||
		!reflect.DeepEqual(entry.Ancestors, []string{"a", "b"}) {
		t.Fatalf("delegated run context: %+v", entry)
	}
}

func TestDelegationRejectsCyclesConflictingParentsAndTenantChanges(t *testing.T) {
	cfg := testCfg(t, base)
	cfg.Authorization.Policy = "package agentgw.authz"
	g := New(cfg)
	if _, err := g.Enter(runctx.Context{RunID: "constraints", AgentID: "a", TenantID: "tenant-a"}); err != nil {
		t.Fatal(err)
	}
	if err := g.Delegate("constraints", "a", "b", 1); err != nil {
		t.Fatal(err)
	}
	if err := g.Delegate("constraints", "b", "c", 2); err != nil {
		t.Fatal(err)
	}
	if err := g.Delegate("constraints", "c", "a", 3); !errors.Is(err, ErrDelegationCycle) {
		t.Fatalf("cycle error = %v", err)
	}
	if err := g.Delegate("constraints", "a", "c", 1); !errors.Is(err, ErrDelegationConflict) {
		t.Fatalf("conflicting parent error = %v", err)
	}
	if _, err := g.Enter(runctx.Context{RunID: "constraints", AgentID: "b", TenantID: "tenant-b"}); !errors.Is(err, ErrTenantMismatch) {
		t.Fatalf("tenant mismatch error = %v", err)
	}
}

func TestLegacyDelegationLineageIsNotInvented(t *testing.T) {
	cfg := testCfg(t, base)
	g := New(cfg)
	g.store.(*memoryStore).runs["legacy"] = &run{
		id: "legacy", root: "a", members: map[string]int{"a": 0, "b": 1},
		parents: map[string]string{"a": ""},
	}
	if err := g.Delegate("legacy", "a", "b", 1); err != nil {
		t.Fatalf("legacy static delegation should remain usable: %v", err)
	}

	cfg.Authorization.AgentRevocation = true
	protected := New(cfg)
	protected.store.(*memoryStore).runs["legacy"] = &run{
		id: "legacy", root: "a", members: map[string]int{"a": 0, "b": 1},
		parents: map[string]string{"a": ""},
	}
	if err := protected.Delegate("legacy", "a", "b", 1); !errors.Is(err, ErrDelegationLineage) {
		t.Fatalf("revocation-enabled legacy delegation error = %v", err)
	}
}

func TestVerifiedUserIssuerAndSubjectCannotChangeWithinRun(t *testing.T) {
	g := New(testCfg(t, base))
	root := runctx.Context{
		RunID: "identity", AgentID: "a", UserID: "alice", UserIssuer: "https://idp-a.example",
		UserSubject: "subject-1", UserVerified: true,
	}
	if _, err := g.Enter(root); err != nil {
		t.Fatal(err)
	}
	root.UserIssuer = "https://idp-b.example"
	if _, err := g.Enter(root); !errors.Is(err, ErrUserMismatch) {
		t.Fatalf("issuer mismatch error = %v", err)
	}
}
