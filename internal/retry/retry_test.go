// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package retry

import (
	"net/http"
	"testing"
	"time"

	"pgregory.net/rapid"
)

func policyGen() *rapid.Generator[Policy] {
	return rapid.Custom(func(t *rapid.T) Policy {
		base := time.Duration(rapid.Int64Range(1, 1000).Draw(t, "base_ms")) * time.Millisecond
		return Policy{
			Attempts: rapid.IntRange(0, 6).Draw(t, "attempts"),
			Base:     base,
			Max:      base * time.Duration(rapid.Int64Range(1, 64).Draw(t, "max_factor")),
		}
	})
}

// Backoff doubles from Base, never exceeds Max and never shrinks.
func TestDelayGrowsAndIsCapped(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := policyGen().Draw(t, "policy")
		prev := time.Duration(0)
		for a := 0; a < 40; a++ {
			d, ok := p.Delay(a, 0)
			if !ok {
				t.Fatalf("attempt %d: no Retry-After must always allow a retry", a)
			}
			if d > p.Max || d < prev || d < min(p.Base, p.Max) {
				t.Fatalf("attempt %d: delay %v (prev %v, base %v, max %v)", a, d, prev, p.Base, p.Max)
			}
			if a < 20 && d < p.Max && d != p.Base<<a {
				t.Fatalf("attempt %d: delay %v, want %v", a, d, p.Base<<a)
			}
			prev = d
		}
	})
}

// A server's Retry-After is honored when it fits under Max; when it does
// not, waiting less would only earn another refusal, so there is no retry.
func TestRetryAfterIsHonored(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		p := policyGen().Draw(t, "policy")
		a := rapid.IntRange(0, 10).Draw(t, "attempt")
		ra := time.Duration(rapid.Int64Range(1, int64(p.Max)*2).Draw(t, "retry_after"))
		d, ok := p.Delay(a, ra)
		if ra > p.Max {
			if ok {
				t.Fatalf("Retry-After %v above max %v must stop retries, got %v", ra, p.Max, d)
			}
			return
		}
		backoff, _ := p.Delay(a, 0)
		if !ok || d < ra || d != max(ra, backoff) {
			t.Fatalf("Retry-After %v, backoff %v: got %v ok=%v", ra, backoff, d, ok)
		}
	})
}

func TestRetryable(t *testing.T) {
	def := Policy{}
	for _, s := range []int{0, 429, 500, 502, 503, 504} {
		if !def.Retryable(s) {
			t.Errorf("default policy must retry %d", s)
		}
	}
	for _, s := range []int{200, 400, 401, 403, 404, 501} {
		if def.Retryable(s) {
			t.Errorf("default policy must not retry %d", s)
		}
	}
	only := Policy{OnStatus: []int{503}}
	if only.Retryable(429) || !only.Retryable(503) || !only.Retryable(0) {
		t.Error("on_status replaces the default list; network errors (0) always retry")
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 11, 26, 12, 0, 0, 0, time.UTC)
	cases := map[string]time.Duration{
		"":     0,
		"7":    7 * time.Second,
		"-3":   0,
		"soon": 0,
		now.Add(90 * time.Second).Format(http.TimeFormat): 90 * time.Second,
		now.Add(-time.Minute).Format(http.TimeFormat):     0,
	}
	for in, want := range cases {
		if got := ParseRetryAfter(in, now); got != want {
			t.Errorf("ParseRetryAfter(%q) = %v, want %v", in, got, want)
		}
	}
}
