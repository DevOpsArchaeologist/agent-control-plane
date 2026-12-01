// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package inflight

import "testing"

func TestTrackerCountsRequestsAndDistinctUsers(t *testing.T) {
	tracker := New()
	doneFirst := tracker.Start("model-a", "nim-a:8000", "user-1")
	doneSecond := tracker.Start("model-a", "nim-a:8000", "user-1")
	doneOther := tracker.Start("model-a", "nim-a:8000", "user-2")
	doneOtherBackend := tracker.Start("model-a", "nim-b:8000", "user-1")
	doneUnverified := tracker.Start("model-a", "nim-b:8000", "")

	got := tracker.Snapshot()
	if len(got) != 2 || got[0] != (Entry{Model: "model-a", Backend: "nim-a:8000", Requests: 3, Users: 2}) ||
		got[1] != (Entry{Model: "model-a", Backend: "nim-b:8000", Requests: 2, Users: 1}) {
		t.Fatalf("snapshot while active: %+v", got)
	}
	if models := tracker.SnapshotModels(); len(models) != 1 ||
		models[0] != (ModelEntry{Model: "model-a", Requests: 5, Users: 2}) {
		t.Fatalf("model snapshot while active: %+v", models)
	}

	doneFirst()
	doneFirst()
	got = tracker.Snapshot()
	if got[0].Requests != 2 || got[0].Users != 2 {
		t.Fatalf("snapshot after duplicate completion: %+v", got)
	}

	doneSecond()
	got = tracker.Snapshot()
	if got[0].Requests != 1 || got[0].Users != 1 {
		t.Fatalf("snapshot after one user's requests finish: %+v", got)
	}

	doneOther()
	doneOtherBackend()
	doneUnverified()
	if got := tracker.Snapshot(); len(got) != 0 {
		t.Fatalf("snapshot after all requests finish: %+v", got)
	}
}
