// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package cache

import (
	"bytes"
	"slices"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// model is the reference: entries in recency order, oldest first.
type entry struct {
	key string
	val []byte
	at  time.Time
}

type model struct {
	max     int
	ttl     time.Duration
	entries []entry
}

func (m *model) get(key string, now time.Time) ([]byte, bool) {
	i := slices.IndexFunc(m.entries, func(e entry) bool { return e.key == key })
	if i < 0 {
		return nil, false
	}
	e := m.entries[i]
	m.entries = slices.Delete(m.entries, i, i+1)
	if now.Sub(e.at) >= m.ttl {
		return nil, false
	}
	m.entries = append(m.entries, e)
	return e.val, true
}

func (m *model) put(key string, val []byte, now time.Time) {
	m.entries = slices.DeleteFunc(m.entries, func(e entry) bool { return e.key == key })
	m.entries = append(m.entries, entry{key, val, now})
	if len(m.entries) > m.max {
		m.entries = m.entries[len(m.entries)-m.max:]
	}
}

func TestCacheMatchesModel(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		maxEntries := rapid.IntRange(1, 5).Draw(t, "max")
		ttl := time.Duration(rapid.IntRange(1, 10).Draw(t, "ttl_s")) * time.Second
		now := time.Date(2026, 11, 26, 0, 0, 0, 0, time.UTC)
		c := New(maxEntries, ttl, func() time.Time { return now })
		m := &model{max: maxEntries, ttl: ttl}
		keys := []string{"a", "b", "c", "d", "e", "f", "g"}

		for i := rapid.IntRange(1, 80).Draw(t, "steps"); i > 0; i-- {
			key := rapid.SampledFrom(keys).Draw(t, "key")
			switch rapid.IntRange(0, 2).Draw(t, "op") {
			case 0:
				val := []byte(rapid.StringN(0, 8, -1).Draw(t, "val"))
				c.Put(key, val)
				m.put(key, val, now)
			case 1:
				got, ok := c.Get(key)
				want, wok := m.get(key, now)
				if ok != wok || !bytes.Equal(got, want) {
					t.Fatalf("Get(%s) = %q,%v; model says %q,%v", key, got, ok, want, wok)
				}
			default:
				now = now.Add(time.Duration(rapid.IntRange(1, 4000).Draw(t, "advance_ms")) * time.Millisecond)
			}
			if n := c.Len(); n > maxEntries {
				t.Fatalf("cache holds %d entries, max %d", n, maxEntries)
			}
		}
	})
}

// A stored value is a copy: changing the caller's slice later does not
// change what the cache serves.
func TestValuesAreCopied(t *testing.T) {
	c := New(2, time.Minute, time.Now)
	v := []byte("hello")
	c.Put("k", v)
	v[0] = 'J'
	got, _ := c.Get("k")
	got[1] = 'A'
	again, _ := c.Get("k")
	if string(again) != "hello" {
		t.Fatalf("cache value changed to %q", again)
	}
}

func TestKeySeparatesParts(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		a := rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(t, "a")
		b := rapid.SliceOfN(rapid.Byte(), 0, 16).Draw(t, "b")
		if len(a) == 0 {
			return
		}
		// Moving a byte from the first part to the second must change the key.
		if Key(a, b) == Key(a[:len(a)-1], append([]byte{a[len(a)-1]}, b...)) {
			t.Fatal("parts are not separated in the key")
		}
		if k1, k2 := Key(a, b), Key(append([]byte(nil), a...), append([]byte(nil), b...)); k1 != k2 {
			t.Fatal("key is not deterministic")
		}
	})
}
