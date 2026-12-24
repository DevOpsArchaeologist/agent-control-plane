// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentgw/internal/registry"
)

type registryStoreMock struct {
	agents map[string]registry.Agent
}

func newRegistryStoreMock() *registryStoreMock {
	return &registryStoreMock{agents: map[string]registry.Agent{}}
}

func registryKey(tenantID, id string) string { return tenantID + "/" + id }

func (s *registryStoreMock) Create(_ context.Context, a registry.Agent) (registry.Agent, error) {
	if err := registry.Validate(a); err != nil {
		return registry.Agent{}, err
	}
	key := registryKey(a.TenantID, a.ID)
	if _, ok := s.agents[key]; ok {
		return registry.Agent{}, registry.ErrAlreadyExists
	}
	s.agents[key] = a
	return a, nil
}

func (s *registryStoreMock) Get(_ context.Context, tenantID, id string) (registry.Agent, error) {
	a, ok := s.agents[registryKey(tenantID, id)]
	if !ok {
		return registry.Agent{}, registry.ErrNotFound
	}
	return a, nil
}

func (s *registryStoreMock) List(_ context.Context, tenantID string, f registry.Filter) ([]registry.Agent, error) {
	var out []registry.Agent
	for _, a := range s.agents {
		if a.TenantID == tenantID && (f.Status == "" || a.Status == f.Status) &&
			(f.Query == "" || strings.Contains(a.ID, f.Query) || strings.Contains(a.DisplayName, f.Query)) {
			out = append(out, a)
		}
	}
	return out, nil
}

func (s *registryStoreMock) Update(_ context.Context, a registry.Agent) (registry.Agent, error) {
	if err := registry.Validate(a); err != nil {
		return registry.Agent{}, err
	}
	key := registryKey(a.TenantID, a.ID)
	if _, ok := s.agents[key]; !ok {
		return registry.Agent{}, registry.ErrNotFound
	}
	s.agents[key] = a
	return a, nil
}

func TestRegistryAPIRequiresTokenAndUsesConfiguredTenant(t *testing.T) {
	store := newRegistryStoreMock()
	h := newServer(t).WithRegistry(store, "tenant-a").Handler()

	if rec := get(h, http.MethodGet, "/registry/agents", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("registry without token: %d", rec.Code)
	}

	req := httptest.NewRequest(http.MethodPost, "/registry/agents",
		strings.NewReader(`{"id":"worker","tenant_id":"tenant-b","application_id":"app","display_name":"Worker"}`))
	req.Header.Set("Authorization", "Bearer s3cret")
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusBadRequest {
		t.Fatalf("client-supplied tenant should be rejected: %d %s", rec.Code, rec.Body)
	}

	req = httptest.NewRequest(http.MethodPost, "/registry/agents",
		strings.NewReader(`{"id":"worker","application_id":"app","display_name":"Worker"}`))
	req.Header.Set("Authorization", "Bearer s3cret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusCreated {
		t.Fatalf("create: %d %s", rec.Code, rec.Body)
	}
	var created registry.Agent
	if err := json.NewDecoder(rec.Body).Decode(&created); err != nil {
		t.Fatal(err)
	}
	if created.TenantID != "tenant-a" || created.Status != "registered" {
		t.Fatalf("created record has wrong scope or status: %+v", created)
	}

	rec = get(h, http.MethodGet, "/registry/agents?tenant_id=tenant-b", "s3cret")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"tenant_id": "tenant-a"`) {
		t.Fatalf("list must use configured tenant: %d %s", rec.Code, rec.Body)
	}

	req = httptest.NewRequest(http.MethodPatch, "/registry/agents/worker",
		strings.NewReader(`{"status":"archived"}`))
	req.Header.Set("Authorization", "Bearer s3cret")
	rec = httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status": "archived"`) {
		t.Fatalf("archive by update: %d %s", rec.Code, rec.Body)
	}

	rec = get(h, http.MethodGet, "/registry/agents/worker", "s3cret")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"status": "archived"`) {
		t.Fatalf("get updated record: %d %s", rec.Code, rec.Body)
	}
}

func TestRegistryAPIReturnsConflictAndDoesNotRunOnMetricsListener(t *testing.T) {
	store := newRegistryStoreMock()
	h := newServer(t).WithRegistry(store, "tenant-a").Handler()
	body := `{"id":"worker","application_id":"app","display_name":"Worker"}`
	for i := 0; i < 2; i++ {
		req := httptest.NewRequest(http.MethodPost, "/registry/agents", strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer s3cret")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		want := http.StatusCreated
		if i == 1 {
			want = http.StatusConflict
		}
		if rec.Code != want {
			t.Fatalf("create %d: want %d, got %d %s", i, want, rec.Code, rec.Body)
		}
	}
	if rec := get(newServer(t).WithRegistry(store, "tenant-a").MetricsHandler(),
		http.MethodGet, "/registry/agents", "s3cret"); rec.Code != http.StatusNotFound {
		t.Fatalf("registry must not be exposed on metrics listener: %d", rec.Code)
	}
}

func TestRegistryAPIMapsStoreErrors(t *testing.T) {
	store := &failingRegistryStore{}
	h := newServer(t).WithRegistry(store, "tenant-a").Handler()
	rec := get(h, http.MethodGet, "/registry/agents/missing", "s3cret")
	if rec.Code != http.StatusServiceUnavailable || !strings.Contains(rec.Body.String(), "registry unavailable") {
		t.Fatalf("store error: %d %s", rec.Code, rec.Body)
	}
}

type failingRegistryStore struct{}

func (failingRegistryStore) Create(context.Context, registry.Agent) (registry.Agent, error) {
	return registry.Agent{}, errors.New("db details must not leak")
}
func (failingRegistryStore) Get(context.Context, string, string) (registry.Agent, error) {
	return registry.Agent{}, errors.New("db details must not leak")
}
func (failingRegistryStore) List(context.Context, string, registry.Filter) ([]registry.Agent, error) {
	return nil, errors.New("db details must not leak")
}
func (failingRegistryStore) Update(context.Context, registry.Agent) (registry.Agent, error) {
	return registry.Agent{}, errors.New("db details must not leak")
}
