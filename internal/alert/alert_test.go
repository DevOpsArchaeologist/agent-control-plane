// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package alert

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"testing"
	"time"

	"pgregory.net/rapid"
)

// However spending is split into calls, each threshold fires exactly once,
// on the call that reaches it, and never before.
func TestEachThresholdFiresOnce(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		th := rapid.SliceOfNDistinct(rapid.SampledFrom([]float64{0.25, 0.5, 0.8, 0.9, 1}), 1, 5, func(f float64) float64 { return f }).Draw(t, "thresholds")
		slices.Sort(th)
		limit := float64(rapid.IntRange(1, 1000).Draw(t, "limit"))
		used, fired := 0.0, map[float64]int{}
		for i := rapid.IntRange(1, 40).Draw(t, "calls"); i > 0; i-- {
			add := float64(rapid.IntRange(0, 300).Draw(t, "add"))
			for _, f := range Crossed(used, used+add, limit, th) {
				if (used+add)/limit < f || used/limit >= f {
					t.Fatalf("threshold %v fired going %v -> %v of %v", f, used, used+add, limit)
				}
				fired[f]++
			}
			used += add
		}
		for _, f := range th {
			want := 0
			if used/limit >= f {
				want = 1
			}
			if fired[f] != want {
				t.Fatalf("threshold %v fired %d times, want %d (used %v of %v)", f, fired[f], want, used, limit)
			}
		}
	})
}

func TestNoLimitNoAlerts(t *testing.T) {
	if got := Crossed(0, 100, 0, []float64{0.5, 1}); len(got) != 0 {
		t.Fatalf("a zero limit is not enforced, so nothing is crossed: %v", got)
	}
}

func TestWebhookReceivesAlerts(t *testing.T) {
	t.Setenv("ALERT_AUTH", "Bearer s3cret")
	var mu sync.Mutex
	var got []Alert
	var auth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var a Alert
		_ = json.NewDecoder(r.Body).Decode(&a)
		mu.Lock()
		got, auth = append(got, a), r.Header.Get("Authorization")
		mu.Unlock()
	}))
	defer srv.Close()
	n := NewNotifier(srv.URL, "ALERT_AUTH", time.Second, nil)
	for i := 0; i < 3; i++ {
		n.Send(Alert{Kind: KindRun, Name: "max_cost_usd", RunID: "r1", Threshold: 0.5, Used: 0.5, Limit: 1})
	}
	n.Close()
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 3 || auth != "Bearer s3cret" || got[0].RunID != "r1" || got[0].Kind != KindRun {
		t.Fatalf("webhook got %d alerts %+v auth=%q", len(got), got, auth)
	}
}
