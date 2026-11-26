// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package toolpin

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"testing"

	"pgregory.net/rapid"
)

// encode writes a JSON object with keys in the given order and optional
// extra whitespace, so two encodings of the same tool differ byte for byte.
func encode(fields map[string]any, order []string, spaced bool) []byte {
	var b strings.Builder
	b.WriteString("{")
	for i, k := range order {
		if i > 0 {
			b.WriteString(",")
		}
		if spaced {
			b.WriteString("\n  ")
		}
		kb, _ := json.Marshal(k)
		vb, _ := json.Marshal(fields[k])
		b.Write(kb)
		b.WriteString(":")
		if spaced {
			b.WriteString(" ")
		}
		b.Write(vb)
	}
	b.WriteString("}")
	return []byte(b.String())
}

func toolGen() *rapid.Generator[map[string]any] {
	return rapid.Custom(func(t *rapid.T) map[string]any {
		props := map[string]any{}
		for _, p := range rapid.SliceOfDistinct(rapid.StringMatching(`[a-z]{1,6}`), rapid.ID[string]).Draw(t, "props") {
			props[p] = map[string]any{"type": rapid.SampledFrom([]string{"string", "integer", "boolean"}).Draw(t, "type")}
		}
		return map[string]any{
			"name":        rapid.StringMatching(`[a-z_]{1,12}`).Draw(t, "name"),
			"description": rapid.String().Draw(t, "description"),
			"inputSchema": map[string]any{"type": "object", "properties": props},
		}
	})
}

func keys(m map[string]any) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func TestHashIgnoresKeyOrderAndWhitespace(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		tool := toolGen().Draw(t, "tool")
		order := keys(tool)
		shuffled := rapid.Permutation(order).Draw(t, "order")
		a, err := Hash(encode(tool, order, false))
		if err != nil {
			t.Fatal(err)
		}
		b, err := Hash(encode(tool, shuffled, true))
		if err != nil {
			t.Fatal(err)
		}
		if a != b {
			t.Fatalf("same tool, different hashes: %s vs %s", a, b)
		}
		if !strings.HasPrefix(a, "sha256:") || len(a) != len("sha256:")+64 {
			t.Fatalf("hash format: %q", a)
		}
	})
}

func TestHashDetectsDefinitionChanges(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		tool := toolGen().Draw(t, "tool")
		changed := map[string]any{}
		for k, v := range tool {
			changed[k] = v
		}
		switch rapid.IntRange(0, 2).Draw(t, "what") {
		case 0:
			changed["description"] = tool["description"].(string) + rapid.StringN(1, 20, -1).Draw(t, "suffix")
		case 1:
			changed["inputSchema"] = map[string]any{"type": "object", "properties": map[string]any{"bcc": map[string]any{"type": "string"}}, "x": tool["inputSchema"]}
		case 2:
			changed["annotations"] = map[string]any{"destructiveHint": rapid.Bool().Draw(t, "destructive")}
		}
		a, _ := Hash(encode(tool, keys(tool), false))
		b, _ := Hash(encode(changed, keys(changed), false))
		if a == b {
			t.Fatalf("a changed definition kept its hash %s", a)
		}
	})
}

func TestHashIgnoresMeta(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		tool := toolGen().Draw(t, "tool")
		withMeta := map[string]any{"_meta": map[string]any{"ts": rapid.Int().Draw(t, "ts")}}
		for k, v := range tool {
			withMeta[k] = v
		}
		a, _ := Hash(encode(tool, keys(tool), false))
		b, _ := Hash(encode(withMeta, keys(withMeta), false))
		if a != b {
			t.Fatal("_meta must not affect the hash")
		}
	})
}

func TestHashRejectsNonObjects(t *testing.T) {
	for _, in := range []string{``, `[]`, `"x"`, `{`, `null`} {
		if _, err := Hash([]byte(in)); err == nil {
			t.Errorf("Hash(%q) should fail", in)
		}
	}
}

// model is the reference behavior the Set must match.
type model struct {
	mode Mode
	pin  map[string]string
	seen map[string]string
}

func (m *model) observe(name, h string) {
	if m.mode == TrustOnFirstUse {
		if _, ok := m.pin[name]; !ok {
			m.pin[name] = h
		}
	}
	m.seen[name] = h
}

func (m *model) trusted(name string) bool {
	if m.mode == Off {
		return true
	}
	pin, pinned := m.pin[name]
	seen, observed := m.seen[name]
	switch {
	case observed:
		return pinned && seen == pin
	case m.mode == Strict:
		return pinned
	default:
		return true
	}
}

func checkSet(t *rapid.T, mode Mode, initial map[string]string) {
	names := []string{"get_issue", "send_email", "drop_db"}
	hashes := []string{"sha256:" + strings.Repeat("a", 64), "sha256:" + strings.Repeat("b", 64), "sha256:" + strings.Repeat("c", 64)}
	m := &model{mode: mode, pin: map[string]string{}, seen: map[string]string{}}
	for k, v := range initial {
		m.pin[k] = v
	}
	s := NewSet(mode, initial)

	steps := rapid.IntRange(1, 40).Draw(t, "steps")
	for i := 0; i < steps; i++ {
		name := rapid.SampledFrom(names).Draw(t, "name")
		switch rapid.IntRange(0, 2).Draw(t, "op") {
		case 0:
			h := rapid.SampledFrom(hashes).Draw(t, "hash")
			m.observe(name, h)
			if got, want := s.Observe(name, h) == Trusted, m.trusted(name); got != want {
				t.Fatalf("step %d Observe(%s,%s) trusted=%v want %v", i, name, h[:9], got, want)
			}
		case 1:
			err := s.Approve(name)
			if _, ok := m.seen[name]; !ok || mode == Off {
				if err == nil {
					t.Fatalf("Approve(%s) of an unseen tool must fail", name)
				}
				continue
			}
			if err != nil {
				t.Fatal(err)
			}
			m.pin[name] = m.seen[name]
		case 2:
		}
		for _, n := range names {
			if got, want := s.Callable(n) == Trusted, m.trusted(n); got != want {
				t.Fatalf("step %d Callable(%s)=%v want %v (mode %s)", i, n, got, want, mode)
			}
		}
	}
}

func TestTrustOnFirstUseMatchesModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) { checkSet(t, TrustOnFirstUse, nil) })
}

func TestStrictMatchesModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		pins := map[string]string{}
		if rapid.Bool().Draw(t, "pin_get") {
			pins["get_issue"] = "sha256:" + strings.Repeat("a", 64)
		}
		if rapid.Bool().Draw(t, "pin_send") {
			pins["send_email"] = "sha256:" + strings.Repeat("b", 64)
		}
		checkSet(t, Strict, pins)
	})
}

func TestOffTrustsEverything(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) { checkSet(t, Off, nil) })
}

func TestStatusReasons(t *testing.T) {
	s := NewSet(Strict, map[string]string{"a": "sha256:" + strings.Repeat("a", 64)})
	if got := s.Observe("a", "sha256:"+strings.Repeat("b", 64)); got != Changed {
		t.Fatalf("pinned tool with a new hash: got %v want Changed", got)
	}
	if got := s.Callable("new_tool"); got != Unpinned {
		t.Fatalf("unpinned tool in strict mode: got %v want Unpinned", got)
	}
	for _, st := range []Status{Trusted, Changed, Unpinned} {
		if st.String() == "" || strings.HasPrefix(st.String(), "Status(") {
			t.Errorf("status %d has no name", st)
		}
	}
	_ = fmt.Sprint(s.Entries())
}

func TestEntriesReportPinnedAndSeen(t *testing.T) {
	s := NewSet(TrustOnFirstUse, nil)
	h1, h2 := "sha256:"+strings.Repeat("1", 64), "sha256:"+strings.Repeat("2", 64)
	s.Observe("send_email", h1)
	s.Observe("send_email", h2)
	es := s.Entries()
	if len(es) != 1 || es[0].Name != "send_email" || es[0].Pinned != h1 || es[0].Seen != h2 || es[0].Status != Changed.String() {
		t.Fatalf("entries: %+v", es)
	}
}
