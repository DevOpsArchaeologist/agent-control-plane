// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package governor

import (
	"errors"
	"testing"

	"pgregory.net/rapid"

	"agentgw/internal/runctx"
)

// Property: a run belongs to the user who started it. A verified caller
// with a different user is rejected; unverified callers (delegated agents,
// or header-mode callers) inherit the run's user; the user never changes.
func TestPropertyRunBelongsToOneUser(t *testing.T) {
	cfg := testCfg(t, base)
	users := []string{"", "alice", "bob"}
	rapid.Check(t, func(t *rapid.T) {
		g := New(cfg)
		owner := rapid.SampledFrom(users).Draw(t, "owner")
		ownerVerified := owner != "" && rapid.Bool().Draw(t, "ownerVerified")
		e, err := g.Enter(runctx.Context{RunID: "r", AgentID: "a", UserID: owner, UserVerified: ownerVerified})
		if err != nil || e.UserID != owner {
			t.Fatalf("first call: entry %+v err %v", e, err)
		}
		if err := g.Delegate("r", "a", "b", 1); err != nil {
			t.Fatal(err)
		}
		for i, n := 0, rapid.IntRange(1, 20).Draw(t, "calls"); i < n; i++ {
			agent := rapid.SampledFrom([]string{"a", "b"}).Draw(t, "agent")
			user := rapid.SampledFrom(users).Draw(t, "user")
			verified := user != "" && rapid.Bool().Draw(t, "verified")
			e, err := g.Enter(runctx.Context{RunID: "r", AgentID: agent, UserID: user, UserVerified: verified})
			if verified && user != owner {
				if !errors.Is(err, ErrUserMismatch) {
					t.Fatalf("verified user %q joined %q's run: err %v", user, owner, err)
				}
				continue
			}
			if err != nil || e.UserID != owner {
				t.Fatalf("call by %s as %q (verified=%v): entry %+v err %v, want user %q", agent, user, verified, e, err, owner)
			}
		}
		if s, ok, err := g.Snapshot("r"); err != nil || !ok || s.UserID != owner {
			t.Fatalf("run user changed to %q, want %q", s.UserID, owner)
		}
	})
}

func TestMemberIsReadOnly(t *testing.T) {
	g := New(testCfg(t, base))
	if _, ok, err := g.Member("r1", "a"); err != nil || ok {
		t.Fatal("unknown run reported as member")
	}
	runs, err := g.List()
	if err != nil || len(runs) != 0 {
		t.Fatal("Member must not create runs")
	}
	_, _ = g.Enter(runctx.Context{RunID: "r1", AgentID: "a", UserID: "alice", UserVerified: true})
	if err := g.Delegate("r1", "a", "b", 1); err != nil {
		t.Fatal(err)
	}
	if e, ok, err := g.Member("r1", "b"); err != nil || !ok || e.Depth != 1 || e.UserID != "alice" {
		t.Fatalf("member b: %+v %v", e, ok)
	}
	if _, ok, err := g.Member("r1", "c"); err != nil || ok {
		t.Fatal("non-member reported as member")
	}
}
