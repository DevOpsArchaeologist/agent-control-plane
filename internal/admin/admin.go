// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package admin serves the operator API: inspect runs, halt them, grant
// approvals, and expose Prometheus metrics.
package admin

import (
	"crypto/subtle"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"

	"agentgw/internal/authorization"
	"agentgw/internal/governor"
	"agentgw/internal/inflight"
	"agentgw/internal/ledger"
	"agentgw/internal/quota"
	"agentgw/internal/registry"
	"agentgw/internal/toolpin"
)

// Server is the admin API.
type Server struct {
	gov       *governor.Governor
	led       *ledger.Ledger
	token     string
	pins      toolpin.Registry
	quota     *quota.Tracker
	activity  *inflight.Tracker
	authz     *authorization.Engine
	registry  registry.Store
	regTenant string
}

// New builds an admin server. An empty token disables authentication; the
// caller must then bind to loopback only.
func New(gov *governor.Governor, led *ledger.Ledger, token string) *Server {
	return &Server{gov: gov, led: led, token: token, activity: inflight.New()}
}

// WithToolPins enables the MCP tool pin endpoints.
func (a *Server) WithToolPins(r toolpin.Registry) *Server {
	a.pins = r
	return a
}

// WithQuotas enables the quota usage endpoint.
func (a *Server) WithQuotas(t *quota.Tracker) *Server {
	a.quota = t
	return a
}

// WithModelActivity enables model concurrency metrics from the gateway.
func (a *Server) WithModelActivity(t *inflight.Tracker) *Server {
	if t != nil {
		a.activity = t
	}
	return a
}

// WithAuthorization enables authenticated agent revoke and restore routes.
func (a *Server) WithAuthorization(e *authorization.Engine) *Server {
	a.authz = e
	return a
}

// WithRegistry enables the tenant-scoped agent metadata catalog.
func (a *Server) WithRegistry(store registry.Store, tenantID string) *Server {
	a.registry = store
	a.regTenant = tenantID
	return a
}

// Handler returns the admin HTTP handler.
func (a *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	mux.HandleFunc("GET /metrics", a.auth(a.metrics))
	mux.HandleFunc("GET /runs", a.auth(a.listRuns))
	mux.HandleFunc("GET /runs/{id}", a.auth(a.getRun))
	mux.HandleFunc("POST /runs/{id}/halt", a.auth(a.haltRun))
	mux.HandleFunc("POST /runs/{id}/approvals/{aid}", a.auth(a.approve))
	mux.HandleFunc("GET /mcp/{server}/tools", a.auth(a.listToolPins))
	mux.HandleFunc("GET /quotas", a.auth(a.listQuotas))
	mux.HandleFunc("POST /mcp/{server}/tools/{tool}/approve", a.auth(a.approveTool))
	if a.authz != nil && a.authz.RevocationEnabled() {
		mux.HandleFunc("POST /agents/{id}/revoke", a.auth(a.revokeAgent))
		mux.HandleFunc("POST /agents/{id}/restore", a.auth(a.restoreAgent))
	}
	if a.registry != nil {
		mux.HandleFunc("GET /registry/agents", a.auth(a.listRegistryAgents))
		mux.HandleFunc("POST /registry/agents", a.auth(a.createRegistryAgent))
		mux.HandleFunc("GET /registry/agents/{id}", a.auth(a.getRegistryAgent))
		mux.HandleFunc("PATCH /registry/agents/{id}", a.auth(a.updateRegistryAgent))
	}
	return mux
}

func (a *Server) revokeAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.authz.Revoke(r.Context(), id); err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, authorization.ErrUnknownAgent) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if err := a.led.Record(ledger.Event{Type: ledger.AgentRevoked, AgentID: id, Status: "revoked"}); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent revoked but audit write failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "revoked"})
}

func (a *Server) restoreAgent(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if err := a.authz.Restore(r.Context(), id); err != nil {
		status := http.StatusServiceUnavailable
		if errors.Is(err, authorization.ErrUnknownAgent) {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	if err := a.led.Record(ledger.Event{Type: ledger.AgentRestored, AgentID: id, Status: "restored"}); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "agent restored but audit write failed"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "active"})
}

func (a *Server) auth(h http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if a.token != "" {
			got := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
			if subtle.ConstantTimeCompare([]byte(got), []byte(a.token)) != 1 {
				writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "unauthorized"})
				return
			}
		}
		h(w, r)
	}
}

func (a *Server) listRuns(w http.ResponseWriter, _ *http.Request) {
	runs, err := a.gov.List()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "shared run state unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"runs": runs})
}

func (a *Server) getRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	snap, ok, err := a.gov.Snapshot(id)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "shared run state unavailable"})
		return
	}
	events := a.led.Tail(id)
	if !ok && len(events) == 0 {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown run"})
		return
	}
	out := map[string]any{"events": events}
	if ok {
		out["run"] = snap
	}
	writeJSON(w, http.StatusOK, out)
}

func (a *Server) haltRun(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var body struct {
		Reason string `json:"reason"`
	}
	_ = json.NewDecoder(io.LimitReader(r.Body, 1<<16)).Decode(&body)
	if body.Reason == "" {
		body.Reason = "halted by operator"
	}
	snap, ok, err := a.gov.Snapshot(id)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "shared run state unavailable"})
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown run"})
		return
	}
	if err := a.gov.Halt(id, body.Reason); err != nil {
		status := http.StatusNotFound
		if errors.Is(err, governor.ErrStateUnavailable) {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	_ = a.led.Record(ledger.Event{Type: ledger.AdminHalt, RunID: id, AgentID: snap.RootAgent, Reason: body.Reason})
	writeJSON(w, http.StatusOK, map[string]string{"status": "halted"})
}

func (a *Server) approve(w http.ResponseWriter, r *http.Request) {
	id, aid := r.PathValue("id"), r.PathValue("aid")
	if err := a.gov.Approve(id, aid); err != nil {
		status := http.StatusNotFound
		if errors.Is(err, governor.ErrStateUnavailable) {
			status = http.StatusServiceUnavailable
		}
		writeJSON(w, status, map[string]string{"error": err.Error()})
		return
	}
	snap, ok, err := a.gov.Snapshot(id)
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "shared run state unavailable"})
		return
	}
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown run"})
		return
	}
	_ = a.led.Record(ledger.Event{Type: "approval.granted", RunID: id, AgentID: snap.RootAgent,
		Detail: map[string]any{"approval_id": aid}})
	writeJSON(w, http.StatusOK, map[string]string{"status": "approved"})
}

// listQuotas reports usage in the current window for every quota key.
func (a *Server) listQuotas(w http.ResponseWriter, _ *http.Request) {
	if a.quota == nil {
		writeJSON(w, http.StatusOK, []quota.Entry{})
		return
	}
	entries, err := a.quota.Entries()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": "quota state unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, entries)
}

func (a *Server) listToolPins(w http.ResponseWriter, r *http.Request) {
	set, ok := a.pins[r.PathValue("server")]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown MCP server"})
		return
	}
	writeJSON(w, http.StatusOK, set.Entries())
}

// approveTool pins the definition a server most recently listed for a tool.
func (a *Server) approveTool(w http.ResponseWriter, r *http.Request) {
	server, tool := r.PathValue("server"), r.PathValue("tool")
	set, ok := a.pins[server]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "unknown MCP server"})
		return
	}
	if err := set.Approve(tool); err != nil {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
		return
	}
	_ = a.led.Record(ledger.Event{Type: "tool.pin_approved", Target: server + "/" + tool})
	writeJSON(w, http.StatusOK, map[string]string{"status": "approved"})
}

// metrics writes Prometheus text exposition format.
func (a *Server) metrics(w http.ResponseWriter, _ *http.Request) {
	st := a.led.Stats()
	runs, err := a.gov.List()
	if err != nil {
		http.Error(w, "shared run state unavailable", http.StatusServiceUnavailable)
		return
	}
	halted := 0
	for _, r := range runs {
		if r.Halted {
			halted++
		}
	}
	w.Header().Set("Content-Type", "text/plain; version=0.0.4")
	fmt.Fprintln(w, "# HELP agentgw_runs_live Runs currently tracked by the governor.")
	fmt.Fprintln(w, "# TYPE agentgw_runs_live gauge")
	fmt.Fprintf(w, "agentgw_runs_live %d\n", len(runs))
	fmt.Fprintln(w, "# HELP agentgw_runs_halted Live runs that are halted.")
	fmt.Fprintln(w, "# TYPE agentgw_runs_halted gauge")
	fmt.Fprintf(w, "agentgw_runs_halted %d\n", halted)
	fmt.Fprintln(w, "# HELP agentgw_model_requests_in_flight Upstream model requests currently in flight per model on this agentgw process.")
	fmt.Fprintln(w, "# TYPE agentgw_model_requests_in_flight gauge")
	fmt.Fprintln(w, "# HELP agentgw_model_users_in_flight Distinct verified end users with requests in flight per model on this agentgw process.")
	fmt.Fprintln(w, "# TYPE agentgw_model_users_in_flight gauge")
	models, backends := a.activity.SnapshotAll()
	for _, entry := range models {
		fmt.Fprintf(w, "agentgw_model_requests_in_flight{model=%q} %d\n", entry.Model, entry.Requests)
		fmt.Fprintf(w, "agentgw_model_users_in_flight{model=%q} %d\n", entry.Model, entry.Users)
	}
	fmt.Fprintln(w, "# HELP agentgw_model_backend_requests_in_flight Upstream model requests currently in flight per backend on this agentgw process.")
	fmt.Fprintln(w, "# TYPE agentgw_model_backend_requests_in_flight gauge")
	fmt.Fprintln(w, "# HELP agentgw_model_backend_users_in_flight Distinct verified end users with requests in flight per backend on this agentgw process.")
	fmt.Fprintln(w, "# TYPE agentgw_model_backend_users_in_flight gauge")
	for _, entry := range backends {
		labels := fmt.Sprintf("model=%q,backend=%q", entry.Model, entry.Backend)
		fmt.Fprintf(w, "agentgw_model_backend_requests_in_flight{%s} %d\n", labels, entry.Requests)
		fmt.Fprintf(w, "agentgw_model_backend_users_in_flight{%s} %d\n", labels, entry.Users)
	}
	fmt.Fprintln(w, "# HELP agentgw_events_total Ledger events by type.")
	fmt.Fprintln(w, "# TYPE agentgw_events_total counter")
	for _, k := range sortedKeys(st.Events) {
		fmt.Fprintf(w, "agentgw_events_total{type=%q} %d\n", k, st.Events[k])
	}
	fmt.Fprintln(w, "# HELP agentgw_cost_usd_total Model spend by agent.")
	fmt.Fprintln(w, "# TYPE agentgw_cost_usd_total counter")
	for _, k := range sortedKeys(st.CostUSD) {
		fmt.Fprintf(w, "agentgw_cost_usd_total{agent=%q} %g\n", k, st.CostUSD[k])
	}
	fmt.Fprintln(w, "# HELP agentgw_tokens_total Tokens by agent and direction.")
	fmt.Fprintln(w, "# TYPE agentgw_tokens_total counter")
	for _, k := range sortedKeys(st.TokensIn) {
		fmt.Fprintf(w, "agentgw_tokens_total{agent=%q,direction=\"in\"} %d\n", k, st.TokensIn[k])
		fmt.Fprintf(w, "agentgw_tokens_total{agent=%q,direction=\"out\"} %d\n", k, st.TokensOut[k])
	}
	fmt.Fprintln(w, "# HELP agentgw_ledger_sink_errors_total Failed ledger writes.")
	fmt.Fprintln(w, "# TYPE agentgw_ledger_sink_errors_total counter")
	fmt.Fprintf(w, "agentgw_ledger_sink_errors_total %d\n", st.SinkErrs)
}

func sortedKeys[V any](m map[string]V) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(v)
}

// MetricsHandler serves only /metrics and /healthz, without
// authentication, for a separate listener that Prometheus can scrape.
func (a *Server) MetricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", a.metrics)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok\n") })
	return mux
}
