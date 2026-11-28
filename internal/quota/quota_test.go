// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package quota

import (
	"errors"
	"testing"
	"time"

	"pgregory.net/rapid"
)

var periods = []Period{Minute, Hour, Day, Month}

func TestWindowBoundaries(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := rapid.SampledFrom(periods).Draw(t, "period")
		at := time.Unix(rapid.Int64Range(0, 4102444800).Draw(t, "sec"), rapid.Int64Range(0, 999999999).Draw(t, "nsec")).UTC()
		start, end := Window(p, at)
		if at.Before(start) || !at.Before(end) {
			t.Fatalf("%s: %v not in [%v, %v)", p, at, start, end)
		}
		if s2, _ := Window(p, end.Add(-time.Nanosecond)); !s2.Equal(start) {
			t.Fatalf("%s: last instant of the window starts %v, want %v", p, s2, start)
		}
		if s3, _ := Window(p, end); !s3.Equal(end) {
			t.Fatalf("%s: the next window must start at %v, got %v", p, end, s3)
		}
		if start.Nanosecond() != 0 || start.Second() != 0 || start.Location() != time.UTC {
			t.Fatalf("%s: window start not aligned: %v", p, start)
		}
		switch p {
		case Hour:
			if start.Minute() != 0 {
				t.Fatalf("hour window starts at %v", start)
			}
		case Day:
			if start.Hour() != 0 || start.Minute() != 0 {
				t.Fatalf("day window starts at %v", start)
			}
		case Month:
			if start.Day() != 1 || start.Hour() != 0 {
				t.Fatalf("month window starts at %v", start)
			}
		}
	})
}

// model is the reference behavior: per rule, per key, per window sums.
type model struct {
	rules []Rule
	used  map[string]*Usage
}

func modelBucket(r Rule, agent, user string, at time.Time) (string, bool) {
	if !matches(r.Agents, agent) {
		return "", false
	}
	key := agent
	if r.Scope == ScopeUser {
		key = user
	}
	start, _ := Window(r.Period, at)
	return r.Name + "|" + key + "|" + start.String(), true
}

func matches(globs []string, agent string) bool {
	if len(globs) == 0 {
		return true
	}
	for _, g := range globs {
		if g == agent || g == "*" || (len(g) > 0 && g[len(g)-1] == '*' && len(agent) >= len(g)-1 && agent[:len(g)-1] == g[:len(g)-1]) {
			return true
		}
	}
	return false
}

func (m *model) add(agent, user string, tokens int64, cost float64, at time.Time) {
	for _, r := range m.rules {
		if b, ok := modelBucket(r, agent, user, at); ok {
			u := m.used[b]
			if u == nil {
				u = &Usage{}
				m.used[b] = u
			}
			u.Requests++
			u.Tokens += tokens
			u.CostUSD += cost
		}
	}
}

func (m *model) blocked(agent, user string, at time.Time) bool {
	for _, r := range m.rules {
		b, ok := modelBucket(r, agent, user, at)
		if !ok {
			continue
		}
		u := m.used[b]
		if u == nil {
			continue
		}
		if (r.MaxRequests > 0 && u.Requests >= r.MaxRequests) ||
			(r.MaxTokens > 0 && u.Tokens >= r.MaxTokens) ||
			(r.MaxCostUSD > 0 && u.CostUSD >= r.MaxCostUSD) {
			return true
		}
	}
	return false
}

func ruleGen(name string) *rapid.Generator[Rule] {
	return rapid.Custom(func(t *rapid.T) Rule {
		r := Rule{
			Name:   name,
			Scope:  rapid.SampledFrom([]Scope{ScopeAgent, ScopeUser}).Draw(t, "scope"),
			Period: rapid.SampledFrom(periods).Draw(t, "period"),
		}
		if rapid.Bool().Draw(t, "filtered") {
			r.Agents = []string{rapid.SampledFrom([]string{"support-*", "billing", "*"}).Draw(t, "glob")}
		}
		switch rapid.IntRange(0, 2).Draw(t, "dim") {
		case 0:
			r.MaxRequests = rapid.Int64Range(1, 5).Draw(t, "max_requests")
		case 1:
			r.MaxTokens = rapid.Int64Range(100, 2000).Draw(t, "max_tokens")
		default:
			r.MaxCostUSD = float64(rapid.IntRange(1, 10).Draw(t, "max_cost")) / 4
		}
		return r
	})
}

func TestTrackerMatchesModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		rules := []Rule{ruleGen("r1").Draw(t, "r1")}
		if rapid.Bool().Draw(t, "two_rules") {
			rules = append(rules, ruleGen("r2").Draw(t, "r2"))
		}
		now := time.Date(2026, 11, 30, 23, 58, 0, 0, time.UTC) // near day and month edges
		tr := New(rules, func() time.Time { return now })
		m := &model{rules: rules, used: map[string]*Usage{}}
		agents := []string{"support-a", "support-b", "billing"}
		users := []string{"alice", "bob", ""}

		for i := rapid.IntRange(1, 60).Draw(t, "steps"); i > 0; i-- {
			agent := rapid.SampledFrom(agents).Draw(t, "agent")
			user := rapid.SampledFrom(users).Draw(t, "user")
			switch rapid.IntRange(0, 2).Draw(t, "op") {
			case 0:
				tokens := rapid.Int64Range(0, 600).Draw(t, "tokens")
				cost := float64(rapid.IntRange(0, 4).Draw(t, "cost")) / 8
				if _, err := tr.Add(agent, user, tokens, cost); err != nil {
					t.Fatal(err)
				}
				m.add(agent, user, tokens, cost, now)
			case 1:
				now = now.Add(time.Duration(rapid.Int64Range(1, 7200).Draw(t, "advance_s")) * time.Second)
			}
			err := tr.Check(agent, user)
			if got, want := err != nil, m.blocked(agent, user, now); got != want {
				t.Fatalf("Check(%s,%s) at %v blocked=%v, model says %v", agent, user, now, got, want)
			}
			var ex *Exceeded
			if err != nil {
				if !errors.As(err, &ex) {
					t.Fatalf("error must be *Exceeded, got %T", err)
				}
				if !ex.ResetAt.After(now) {
					t.Fatalf("ResetAt %v must be after now %v", ex.ResetAt, now)
				}
				if ex.Error() == "" {
					t.Fatal("empty error message")
				}
			}
		}
	})
}

func TestUsersAreIsolated(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		limit := rapid.Int64Range(1, 10).Draw(t, "limit")
		tr := New([]Rule{{Name: "per-user", Scope: ScopeUser, Period: Day, MaxRequests: limit}}, time.Now)
		for i := int64(0); i < limit+rapid.Int64Range(0, 5).Draw(t, "extra"); i++ {
			if _, err := tr.Add("agent", "alice", 1, 0); err != nil {
				t.Fatal(err)
			}
		}
		if tr.Check("agent", "alice") == nil {
			t.Fatal("alice is over her limit")
		}
		if err := tr.Check("agent", "bob"); err != nil {
			t.Fatalf("bob must not be limited by alice's usage: %v", err)
		}
	})
}

func TestEntriesReportUsage(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	tr := New([]Rule{{Name: "team-day", Scope: ScopeAgent, Period: Day, MaxCostUSD: 5}}, func() time.Time { return now })
	if _, err := tr.Add("support-a", "alice", 100, 1.25); err != nil {
		t.Fatal(err)
	}
	if _, err := tr.Add("support-a", "bob", 50, 0.75); err != nil {
		t.Fatal(err)
	}
	es, err := tr.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if len(es) != 1 {
		t.Fatalf("entries: %+v", es)
	}
	e := es[0]
	if e.Rule != "team-day" || e.Key != "support-a" || e.Used.Requests != 2 || e.Used.Tokens != 150 || e.Used.CostUSD != 2 ||
		!e.ResetAt.Equal(time.Date(2026, 11, 27, 0, 0, 0, 0, time.UTC)) {
		t.Fatalf("entry: %+v", e)
	}
}

func TestOldWindowsAreForgotten(t *testing.T) {
	now := time.Date(2026, 11, 26, 10, 0, 0, 0, time.UTC)
	tr := New([]Rule{{Name: "m", Scope: ScopeAgent, Period: Minute, MaxRequests: 1}}, func() time.Time { return now })
	for i := 0; i < 500; i++ {
		if _, err := tr.Add("a", "", 0, 0); err != nil {
			t.Fatal(err)
		}
		now = now.Add(time.Minute)
		_ = tr.Check("a", "")
	}
	es, err := tr.Entries()
	if err != nil {
		t.Fatal(err)
	}
	if n := len(es); n > 2 {
		t.Fatalf("expired windows must be dropped, have %d entries", n)
	}
}
