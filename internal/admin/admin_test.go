// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package admin

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/inflight"
	"agentgw/internal/ledger"
	"agentgw/internal/runctx"
)

func newServer(t *testing.T) *Server {
	t.Helper()
	cfg, err := config.Parse([]byte(`{auth: {mode: header}, agents: [{id: a}]}`))
	if err != nil {
		t.Fatal(err)
	}
	gov := governor.New(cfg)
	_, _ = gov.Enter(runctx.Context{RunID: "r1", AgentID: "a"})
	return New(gov, ledger.New(nil), "s3cret")
}

func get(h http.Handler, method, path, token string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, nil)
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func TestMetricsHandlerIsReadOnlyAndUnauthenticated(t *testing.T) {
	h := newServer(t).MetricsHandler()
	if rec := get(h, http.MethodGet, "/metrics", ""); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), "agentgw_runs_live 1") {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body)
	}
	if rec := get(h, http.MethodGet, "/healthz", ""); rec.Code != http.StatusOK {
		t.Fatalf("healthz: %d", rec.Code)
	}
	for _, path := range []string{"/runs", "/runs/r1"} {
		if rec := get(h, http.MethodGet, path, "s3cret"); rec.Code != http.StatusNotFound {
			t.Fatalf("%s must not be served on the metrics listener: %d", path, rec.Code)
		}
	}
	if rec := get(h, http.MethodPost, "/runs/r1/halt", "s3cret"); rec.Code == http.StatusOK {
		t.Fatal("halt must not be served on the metrics listener")
	}
}

func TestMetricsReportModelActivityWithoutUserLabels(t *testing.T) {
	srv := newServer(t)
	activity := inflight.New()
	done := activity.Start("nemotron", "nim.inference.svc:8000", "person@example.com")
	rec := get(srv.WithModelActivity(activity).MetricsHandler(), http.MethodGet, "/metrics", "")
	if rec.Code != http.StatusOK {
		t.Fatalf("metrics: %d %s", rec.Code, rec.Body)
	}
	body := rec.Body.String()
	for _, want := range []string{
		`agentgw_model_requests_in_flight{model="nemotron"} 1`,
		`agentgw_model_users_in_flight{model="nemotron"} 1`,
		`agentgw_model_backend_requests_in_flight{model="nemotron",backend="nim.inference.svc:8000"} 1`,
		`agentgw_model_backend_users_in_flight{model="nemotron",backend="nim.inference.svc:8000"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Fatalf("metrics missing %q:\n%s", want, body)
		}
	}
	if strings.Contains(body, "person@example.com") {
		t.Fatal("metrics must not expose user identifiers")
	}
	done()
}

func TestAdminHandlerRequiresToken(t *testing.T) {
	h := newServer(t).Handler()
	if rec := get(h, http.MethodGet, "/runs", ""); rec.Code != http.StatusUnauthorized {
		t.Fatalf("runs without token: %d", rec.Code)
	}
	if rec := get(h, http.MethodGet, "/runs", "s3cret"); rec.Code != http.StatusOK {
		t.Fatalf("runs with token: %d", rec.Code)
	}
}
