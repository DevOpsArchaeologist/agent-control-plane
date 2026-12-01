// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package inflight tracks active model requests and their verified users.
package inflight

import (
	"sort"
	"sync"
)

// Entry is one model/backend pair with requests currently in flight.
type Entry struct {
	Model    string
	Backend  string
	Requests int
	Users    int
}

// ModelEntry aggregates activity across a model's backends.
type ModelEntry struct {
	Model    string
	Requests int
	Users    int
}

type key struct {
	model   string
	backend string
}

type active struct {
	requests int
	users    map[string]int
}

// Tracker holds process-local model activity.
type Tracker struct {
	mu     sync.Mutex
	active map[key]*active
}

// New creates an empty tracker.
func New() *Tracker {
	return &Tracker{active: map[key]*active{}}
}

// Start records an upstream request until the returned function is called.
// userID must be empty unless it came from a verified end-user identity.
func (t *Tracker) Start(model, backend, userID string) func() {
	k := key{model: model, backend: backend}
	t.mu.Lock()
	a := t.active[k]
	if a == nil {
		a = &active{users: map[string]int{}}
		t.active[k] = a
	}
	a.requests++
	if userID != "" {
		a.users[userID]++
	}
	t.mu.Unlock()

	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			a := t.active[k]
			a.requests--
			if userID != "" {
				a.users[userID]--
				if a.users[userID] == 0 {
					delete(a.users, userID)
				}
			}
			if a.requests == 0 {
				delete(t.active, k)
			}
			t.mu.Unlock()
		})
	}
}

// Snapshot returns the current counts in deterministic model/backend order.
func (t *Tracker) Snapshot() []Entry {
	_, backends := t.SnapshotAll()
	return backends
}

// SnapshotModels returns model totals with users deduplicated across backends.
func (t *Tracker) SnapshotModels() []ModelEntry {
	models, _ := t.SnapshotAll()
	return models
}

// SnapshotAll returns one consistent view of model and backend activity.
func (t *Tracker) SnapshotAll() ([]ModelEntry, []Entry) {
	t.mu.Lock()
	defer t.mu.Unlock()

	backends := make([]Entry, 0, len(t.active))
	totals := map[string]*ModelEntry{}
	users := map[string]map[string]struct{}{}
	for k, a := range t.active {
		backends = append(backends, Entry{Model: k.model, Backend: k.backend, Requests: a.requests, Users: len(a.users)})
		entry := totals[k.model]
		if entry == nil {
			entry = &ModelEntry{Model: k.model}
			totals[k.model] = entry
			users[k.model] = map[string]struct{}{}
		}
		entry.Requests += a.requests
		for userID := range a.users {
			users[k.model][userID] = struct{}{}
		}
	}

	models := make([]ModelEntry, 0, len(totals))
	for model, entry := range totals {
		entry.Users = len(users[model])
		models = append(models, *entry)
	}
	sort.Slice(models, func(i, j int) bool { return models[i].Model < models[j].Model })
	sort.Slice(backends, func(i, j int) bool {
		if backends[i].Model == backends[j].Model {
			return backends[i].Backend < backends[j].Backend
		}
		return backends[i].Model < backends[j].Model
	})
	return models, backends
}
