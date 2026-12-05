// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package gateway is the data plane: it proxies OpenAI-compatible LLM
// calls, MCP tool calls and A2A delegations, and enforces run context,
// policy and the run governor in the request path.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"math"
	"net/http"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"agentgw/internal/alert"
	"agentgw/internal/authn"
	"agentgw/internal/authorization"
	"agentgw/internal/awsauth"
	"agentgw/internal/cache"
	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/guardrails"
	"agentgw/internal/inflight"
	"agentgw/internal/ledger"
	"agentgw/internal/quota"
	"agentgw/internal/ratelimit"
	"agentgw/internal/retry"
	"agentgw/internal/router"
	"agentgw/internal/runctx"
	"agentgw/internal/toolpin"

	"github.com/redis/go-redis/v9"
)

const (
	maxRequestBody  = 32 << 20
	maxBufferedResp = 32 << 20

	// HeaderStep reports the run step assigned to a governed call.
	HeaderStep = "X-Agent-Step"
	// HeaderWarning carries a loop warning when loop_detection.action=warn.
	HeaderWarning = "X-Agent-Warning"
	// HeaderDedup reports a "hit" from the idempotency cache or a failed
	// write of the replay result after a side effect completed.
	HeaderDedup = "X-Agent-Dedup"
	// HeaderCache is "hit" or "miss" on models with a response cache.
	HeaderCache = "X-Agent-Cache"
	// HeaderDroppedParams lists request fields the model's API cannot take
	// and agentgw left out, such as temperature for an Anthropic model.
	HeaderDroppedParams = "X-Agent-Dropped-Params"
	// HeaderDegraded is "shared-state" on a call that went ahead without
	// shared state because its route fails open.
	HeaderDegraded = "X-Agent-Degraded"
	// HeaderWouldDeny lists the audit-only areas that would have refused
	// the call, such as "policy, guardrails".
	HeaderWouldDeny = "X-Agent-Would-Deny"
)

// Server is the gateway data plane.
type Server struct {
	cfg    *config.Config
	auth   *runctx.Authenticator
	authz  *authorization.Engine
	gov    *governor.Governor
	led    *ledger.Ledger
	rt     *router.Router
	client *http.Client
	log    *slog.Logger
	mcp    map[string]config.MCPServer
	peers  map[string]config.A2APeer
	// users verifies end-user tokens; nil when user_auth has no issuers.
	users *authn.Verifier
	// pins holds each MCP server's approved tool definitions.
	pins toolpin.Registry
	// quotas limits usage per agent or user over calendar windows.
	quotas *quota.Tracker
	// guards runs content checks on prompts, output, tool arguments and results.
	guards *guardrails.Engine
	// caches holds the response cache of each model that has one.
	caches map[string]*cache.Cache
	// sleep waits between retries; tests may shorten it.
	sleep func(ctx context.Context, d time.Duration) error
	// limits caps requests and tokens per minute.
	limits *ratelimit.Limiter
	aws    *awsauth.Provider // credentials for models with aws_auth: sigv4
	// notifier posts budget alerts to a webhook; nil without one.
	notifier  *alert.Notifier
	activity  *inflight.Tracker
	closeOnce sync.Once
}

// New wires a gateway server.
func New(cfg *config.Config, auth *runctx.Authenticator, gov *governor.Governor,
	led *ledger.Ledger, rt *router.Router, log *slog.Logger) (*Server, error) {
	return newServer(cfg, auth, gov, led, rt, log, quota.FromConfig(cfg.Quotas, time.Now),
		ratelimit.FromConfig(cfg.RateLimits, time.Now), nil)
}

// NewWithRedis builds a gateway whose quota usage and rate limits are shared
// through Redis.
func NewWithRedis(cfg *config.Config, auth *runctx.Authenticator, gov *governor.Governor,
	led *ledger.Ledger, rt *router.Router, log *slog.Logger, client redis.UniversalClient) (*Server, error) {
	return newServer(cfg, auth, gov, led, rt, log, quota.FromConfigRedis(cfg.Quotas, time.Now, client),
		ratelimit.FromConfigRedis(cfg.RateLimits, time.Now, client), client)
}

func newServer(cfg *config.Config, auth *runctx.Authenticator, gov *governor.Governor,
	led *ledger.Ledger, rt *router.Router, log *slog.Logger, quotas *quota.Tracker, limits *ratelimit.Limiter,
	redisClient redis.UniversalClient) (*Server, error) {
	authz, err := authorization.New(cfg, redisClient)
	if err != nil {
		return nil, err
	}
	s := &Server{
		cfg: cfg, auth: auth, authz: authz, gov: gov, led: led, rt: rt, log: log,
		client: &http.Client{Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     90 * time.Second,
		}},
		mcp:      map[string]config.MCPServer{},
		pins:     toolpin.FromConfig(cfg.MCPServers),
		quotas:   quotas,
		limits:   limits,
		peers:    map[string]config.A2APeer{},
		caches:   map[string]*cache.Cache{},
		activity: inflight.New(),
		sleep:    sleepCtx,
	}
	s.guards = guardrails.New(cfg.Guardrails.Checks, s.client)
	s.aws = awsauth.NewProvider(s.client)
	if w := cfg.Alerts.Webhook; w != nil {
		s.notifier = alert.NewNotifier(w.URL, w.AuthHeaderEnv, w.Timeout.Duration, s.client)
	}
	for _, m := range cfg.Models {
		if m.Cache != nil {
			s.caches[m.Name] = cache.New(m.Cache.MaxEntries, m.Cache.TTL.Duration, time.Now)
		}
	}
	for _, m := range cfg.MCPServers {
		s.mcp[m.Name] = m
	}
	for _, p := range cfg.A2APeers {
		s.peers[p.Name] = p
	}
	if len(cfg.UserAuth.Issuers) > 0 {
		s.users = authn.New(cfg.UserAuth.Issuers, nil)
	}
	return s, nil
}

// Handler returns the data-plane HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("/mcp/{server}", s.handleMCP)
	mux.HandleFunc("POST /services/{name}/{path...}", s.handleService)
	mux.HandleFunc("/a2a/{peer}", s.handleA2A)
	mux.HandleFunc("/a2a/{peer}/{rest...}", s.handleA2A)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	mux.HandleFunc("GET /readyz", s.handleReady)
	return mux
}

// handleReady reports whether the gateway can verify credentials, so
// Kubernetes only routes traffic to replicas that can serve it.
func (s *Server) handleReady(w http.ResponseWriter, r *http.Request) {
	stateErr := s.gov.Ready(r.Context())
	if stateErr != nil && !s.cfg.AnyFailOpen() {
		httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
		return
	}
	if err := s.auth.Ready(r.Context()); err != nil {
		httpError(w, http.StatusServiceUnavailable, "not_ready", "agent identity: "+err.Error())
		return
	}
	if s.users != nil {
		if err := s.users.Ready(r.Context()); err != nil {
			httpError(w, http.StatusServiceUnavailable, "not_ready", "user identity: "+err.Error())
			return
		}
	}
	if stateErr != nil {
		// Routes that fail open can still serve, so stay in the Service.
		_, _ = io.WriteString(w, "ready, shared state unavailable\n")
		return
	}
	_, _ = io.WriteString(w, "ready\n")
}

// stateUnavailable handles a call to target whose run state, quotas or rate
// limits cannot be reached. If the route fails open, it records the call
// once, marks the response, and returns true: the call goes ahead without
// run budgets, loop detection, quotas or rate limits. Otherwise it answers
// 503 state_unavailable and returns false.
func (s *Server) stateUnavailable(w http.ResponseWriter, c *call, target, route, what string) bool {
	if !s.cfg.FailOpen(route) {
		httpError(w, http.StatusServiceUnavailable, "state_unavailable", what+" cannot be accessed")
		return false
	}
	if !c.failedOpen {
		c.failedOpen = true
		w.Header().Set(HeaderDegraded, "shared-state")
		s.record(c, ledger.Event{Type: ledger.StateUnavailable, Target: target,
			Reason: what + " cannot be accessed; the route fails open"})
	}
	return true
}

// call is an authenticated request bound to a run.
type call struct {
	rc                runctx.Context
	agent             *config.Agent
	depth             int
	rootAgentID       string
	rootApplicationID string
	ancestors         []string
	lineageKnown      bool
	// stateDown is set when shared state could not be reached on entry;
	// each route then decides whether to refuse or go ahead.
	stateDown bool
	// failedOpen is set once the call went ahead without shared state.
	failedOpen bool
}

// identify authenticates the agent and binds the request to its run. On
// failure it writes the response and returns nil.
func (s *Server) identify(w http.ResponseWriter, r *http.Request) *call {
	id, err := s.auth.Agent(r)
	switch {
	case errors.Is(err, runctx.ErrIdentityUnavailable):
		httpError(w, http.StatusServiceUnavailable, "identity_provider_unavailable", "credentials cannot be verified right now")
		return nil
	case errors.Is(err, runctx.ErrUnknownAgent):
		httpError(w, http.StatusForbidden, "unknown_agent", err.Error())
		return nil
	case err != nil:
		httpError(w, http.StatusUnauthorized, "unauthenticated", "missing or invalid agent credentials")
		return nil
	}
	agent, ok := s.cfg.Agent(id)
	if !ok {
		httpError(w, http.StatusForbidden, "unknown_agent", "agent "+id+" is not configured")
		return nil
	}
	rc := runctx.FromRequest(r, id)
	rc.TenantID = agent.TenantID
	rc.ApplicationID = agent.ApplicationID
	w.Header().Set(runctx.HeaderRunID, rc.RunID)
	if s.users != nil && !s.verifyUser(w, r, &rc) {
		return nil
	}
	c := &call{rc: rc, agent: agent}
	entry, err := s.gov.Enter(rc)
	if err != nil {
		if errors.Is(err, governor.ErrStateUnavailable) {
			if s.authz.RevocationEnabled() {
				httpError(w, http.StatusServiceUnavailable, "authorization_state_unavailable", "agent revocation state cannot be checked without shared run state")
				return nil
			}
			if s.cfg.AnyFailOpen() {
				// The route decides; calls that need run state on a
				// closed route are still refused there.
				c.stateDown = true
				return c
			}
			httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
			return nil
		}
		s.record(c, ledger.Event{Type: ledger.PolicyDeny, Reason: err.Error()})
		httpError(w, http.StatusForbidden, "run_access_denied", err.Error())
		return nil
	}
	c.depth = entry.Depth
	c.rc.UserID = entry.UserID
	c.rc.UserIssuer = entry.UserIssuer
	c.rc.UserSubject = entry.UserSubject
	c.rc.UserVerified = entry.UserVerified
	c.rc.TenantID = entry.TenantID
	c.rc.ParentAgent = entry.ParentAgentID
	c.rootAgentID = entry.RootAgentID
	c.rootApplicationID = entry.RootApplicationID
	c.ancestors = entry.Ancestors
	c.lineageKnown = entry.LineageKnown
	participants := append(append([]string(nil), entry.Ancestors...), id)
	if (s.authz.Enabled() && (entry.TenantID == "" || entry.RootApplicationID == "")) ||
		(s.authz.RevocationEnabled() && !entry.LineageKnown) {
		s.record(c, ledger.Event{Type: ledger.AuthorizationDeny, Reason: "authorization context is incomplete"})
		httpError(w, http.StatusForbidden, "authorization_context_incomplete", "run identity or delegation lineage is incomplete")
		return nil
	}
	if s.authz.RevocationEnabled() {
		revoked, err := s.authz.CheckActive(r.Context(), participants)
		if err != nil {
			httpError(w, http.StatusServiceUnavailable, "authorization_state_unavailable", "agent revocation state cannot be accessed")
			return nil
		}
		if revoked != "" {
			s.record(c, ledger.Event{Type: ledger.AuthorizationDeny, Reason: "agent or delegating ancestor is revoked",
				Detail: map[string]any{"revoked_agent_id": revoked}})
			httpError(w, http.StatusForbidden, "agent_revoked", "agent or delegating ancestor has been revoked")
			return nil
		}
	}
	return c
}

// verifyUser replaces the unauthenticated X-Agent-User header with the
// user named by a verified token. A delegated agent may omit the token and
// act for the run's user. On failure it writes the response.
func (s *Server) verifyUser(w http.ResponseWriter, r *http.Request, rc *runctx.Context) bool {
	rc.UserID, rc.UserVerified = "", false
	rc.UserIssuer, rc.UserSubject = "", ""
	raw := strings.TrimSpace(strings.TrimPrefix(r.Header.Get(s.cfg.UserAuth.Header), "Bearer "))
	if raw == "" {
		if !s.cfg.UserAuth.Required {
			return true
		}
		e, ok, err := s.gov.Member(rc.RunID, rc.AgentID)
		if errors.Is(err, governor.ErrStateUnavailable) {
			httpError(w, http.StatusServiceUnavailable, "state_unavailable", "shared run state cannot be accessed")
			return false
		}
		if err == nil && ok && e.Depth > 0 && e.UserID != "" {
			return true
		}
		httpError(w, http.StatusUnauthorized, "user_token_required", "a user token is required in "+s.cfg.UserAuth.Header)
		return false
	}
	id, err := s.users.Verify(r.Context(), raw)
	if errors.Is(err, authn.ErrUnavailable) {
		httpError(w, http.StatusServiceUnavailable, "identity_provider_unavailable", "user token cannot be verified right now")
		return false
	}
	if err != nil {
		httpError(w, http.StatusUnauthorized, "invalid_user_token", "user token rejected")
		return false
	}
	user := id.Claim(s.cfg.UserAuth.Claim)
	if !validUser(user) {
		httpError(w, http.StatusUnauthorized, "invalid_user_token", "user token has no usable "+s.cfg.UserAuth.Claim+" claim")
		return false
	}
	rc.UserID, rc.UserVerified = user, true
	rc.UserIssuer, rc.UserSubject = id.Issuer, id.Subject
	return true
}

// validUser accepts identifiers such as emails, which are later written to
// headers and the ledger.
func validUser(s string) bool {
	if s == "" || len(s) > 256 {
		return false
	}
	for _, c := range s {
		if c < 0x20 || c == 0x7f {
			return false
		}
	}
	return true
}

// record fills run identity on an event and appends it to the ledger.
func (s *Server) record(c *call, e ledger.Event) {
	_ = s.recordChecked(c, e)
}

func (s *Server) recordChecked(c *call, e ledger.Event) error {
	e.RunID, e.AgentID, e.UserID, e.TraceParent = c.rc.RunID, c.rc.AgentID, c.rc.UserID, c.rc.TraceParent
	e.RootAgentID, e.ParentAgentID = c.rootAgentID, c.rc.ParentAgent
	e.TenantID, e.ApplicationID = c.rc.TenantID, c.rc.ApplicationID
	e.RootApplicationID = c.rootApplicationID
	e.UserIssuer, e.UserSubject = c.rc.UserIssuer, c.rc.UserSubject
	if err := s.led.Record(e); err != nil {
		s.log.Error("ledger write failed", "err", err, "run_id", e.RunID, "type", e.Type)
		return err
	}
	return nil
}

// halted records a governor rejection. It returns true if err was a halt.
func (s *Server) halted(c *call, err error, target string) bool {
	var h *governor.HaltError
	if !errors.As(err, &h) {
		return false
	}
	s.record(c, ledger.Event{Type: ledger.GovernorHalt, Target: target, Reason: h.Reason})
	return true
}

func httpError(w http.ResponseWriter, status int, typ, msg string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{
		"error": map[string]any{"message": msg, "type": typ, "code": typ},
	})
}

// JSON-RPC error codes used for MCP and A2A responses.
const (
	rpcPolicyDenied     = -32001
	rpcApprovalRequired = -32002
	rpcRunHalted        = -32003
	rpcUpstreamError    = -32004
	rpcToolChanged      = -32005
	rpcQuotaExceeded    = -32006
	rpcGuardrailDenied  = -32007
	rpcRateLimited      = -32008
)

func rpcError(w http.ResponseWriter, id json.RawMessage, code int, msg string, data any) {
	if len(id) == 0 {
		id = json.RawMessage("null")
	}
	e := map[string]any{"code": code, "message": msg}
	if data != nil {
		e["data"] = data
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	_ = json.NewEncoder(w).Encode(map[string]any{"jsonrpc": "2.0", "id": id, "error": e})
}

func readBody(r *http.Request) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r.Body, maxRequestBody+1))
	if err != nil {
		return nil, err
	}
	if len(b) > maxRequestBody {
		return nil, errors.New("request body too large")
	}
	return b, nil
}

var hopByHop = map[string]bool{
	"Connection": true, "Keep-Alive": true, "Proxy-Authenticate": true,
	"Proxy-Authorization": true, "Te": true, "Trailer": true,
	"Transfer-Encoding": true, "Upgrade": true, "Content-Length": true,
}

// copyResponseHeaders copies upstream headers except hop-by-hop ones.
func copyResponseHeaders(dst, src http.Header) {
	for k, vs := range src {
		if hopByHop[http.CanonicalHeaderKey(k)] {
			continue
		}
		for _, v := range vs {
			dst.Add(k, v)
		}
	}
}

// outboundHeaders copies client headers that are safe to forward. The
// agent's gateway credential and cookies are never forwarded.
func outboundHeaders(src http.Header) http.Header {
	h := http.Header{}
	for k, vs := range src {
		ck := http.CanonicalHeaderKey(k)
		if hopByHop[ck] || ck == "Authorization" || ck == "Cookie" || ck == "X-Api-Key" ||
			ck == "Host" || strings.HasPrefix(ck, "X-Agent-") {
			continue
		}
		h[ck] = append([]string(nil), vs...)
	}
	return h
}

// stream copies body to w, flushing as data arrives (SSE friendly).
func stream(w http.ResponseWriter, body io.Reader) error {
	fl, _ := w.(http.Flusher)
	buf := make([]byte, 32*1024)
	for {
		n, err := body.Read(buf)
		if n > 0 {
			if _, werr := w.Write(buf[:n]); werr != nil {
				return werr
			}
			if fl != nil {
				fl.Flush()
			}
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
	}
}

func envHeader(name string) string {
	if name == "" {
		return ""
	}
	return os.Getenv(name)
}

// ToolPins returns the MCP tool pin sets, for the admin API.
func (s *Server) ToolPins() toolpin.Registry { return s.pins }

// Quotas returns the quota tracker, for the admin API.
func (s *Server) Quotas() *quota.Tracker { return s.quotas }

// ModelActivity exposes process-local model activity to the admin metrics.
func (s *Server) ModelActivity() *inflight.Tracker { return s.activity }

// Authorization exposes the agent authorization and revocation service to
// the authenticated admin API.
func (s *Server) Authorization() *authorization.Engine { return s.authz }

// overQuota refuses a call when a quota is used up. It records the refusal
// and writes an HTTP 429, or a JSON-RPC error when rpcID is not nil, and
// returns true.
func (s *Server) overQuota(w http.ResponseWriter, c *call, target, route string, rpcID json.RawMessage) bool {
	if c.stateDown {
		return !s.stateUnavailable(w, c, target, route, "shared state")
	}
	if c.failedOpen {
		return false
	}
	var lim *ratelimit.Limited
	limitErr := s.limits.Allow(c.rc.AgentID, c.rc.UserID)
	if limitErr != nil && !errors.As(limitErr, &lim) {
		s.log.Error("check rate limits", "err", limitErr, "run_id", c.rc.RunID)
		return !s.stateUnavailable(w, c, target, route, "rate limit state")
	}
	if lim != nil {
		detail := map[string]any{"rate_limit": lim.Rule, "kind": lim.Kind, "retry_after_ms": lim.RetryAfter.Milliseconds()}
		if s.deny(w, c, "rate_limits", ledger.Event{Type: ledger.RateLimited, Target: target, Reason: lim.Error(), Detail: detail}) {
			retry := max(int(math.Ceil(lim.RetryAfter.Seconds())), 1)
			refuse(w, rpcID, rpcRateLimited, "rate_limited", lim.Error(), detail, retry)
			return true
		}
	}
	changes, quotaErr := s.quotas.Reserve(c.rc.AgentID, c.rc.UserID, s.cfg.Enforcement.Audits("quotas"))
	var ex *quota.Exceeded
	if quotaErr != nil && !errors.As(quotaErr, &ex) {
		s.log.Error("reserve quota usage", "err", quotaErr, "run_id", c.rc.RunID)
		return !s.stateUnavailable(w, c, target, route, "quota state")
	}
	if len(changes) > 0 {
		s.alert(c, governor.Usage{}, changes)
	}
	if ex != nil {
		detail := map[string]any{"quota": ex.Rule, "reset_at": ex.ResetAt}
		if s.deny(w, c, "quotas", ledger.Event{Type: ledger.QuotaExceeded, Target: target, Reason: ex.Error(), Detail: detail}) {
			retry := max(int(time.Until(ex.ResetAt).Seconds())+1, 1)
			refuse(w, rpcID, rpcQuotaExceeded, "quota_exceeded", ex.Error(), detail, retry)
			return true
		}
	}
	return false
}

// refuse answers 429 with Retry-After, or a JSON-RPC error for MCP.
func refuse(w http.ResponseWriter, rpcID json.RawMessage, code int, typ, msg string, data map[string]any, retryAfter int) {
	if rpcID != nil {
		rpcError(w, rpcID, code, msg, data)
		return
	}
	w.Header().Set("Retry-After", strconv.Itoa(retryAfter))
	httpError(w, http.StatusTooManyRequests, typ, msg)
}

// Close stops background work and delivers queued alerts.
func (s *Server) Close() {
	s.closeOnce.Do(func() { s.notifier.Close() })
}

// deny records a refusal. When area is audit-only, the event is marked
// audit_only, the area is added to X-Agent-Would-Deny, and deny returns
// false so the call goes ahead. Otherwise it returns true and the caller
// refuses the call.
func (s *Server) deny(w http.ResponseWriter, c *call, area string, e ledger.Event) bool {
	if !s.cfg.Enforcement.Audits(area) {
		s.record(c, e)
		return true
	}
	d := map[string]any{"audit_only": true}
	for k, v := range e.Detail {
		d[k] = v
	}
	e.Detail = d
	s.record(c, e)
	if cur := w.Header().Get(HeaderWouldDeny); cur == "" {
		w.Header().Set(HeaderWouldDeny, area)
	} else if !strings.Contains(cur, area) {
		w.Header().Set(HeaderWouldDeny, cur+", "+area)
	}
	return false
}

// sleepCtx waits for d, or returns early with the context's error.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// retryPolicy converts config; nil means no retries.
func retryPolicy(r *config.Retry) retry.Policy {
	if r == nil {
		return retry.Policy{}
	}
	return retry.Policy{Attempts: r.Attempts, Base: r.Backoff.Duration, Max: r.MaxBackoff.Duration, OnStatus: r.OnStatus}
}

// retryRounds runs try over a model's or service's backends, then retries
// the whole round with backoff while the policy allows. try returns
// whether it finished (served or gave a final answer), and otherwise the
// upstream status (0 for a network error) and its Retry-After. retryRounds
// returns whether a round finished.
func (s *Server) retryRounds(ctx context.Context, p retry.Policy, try func() (done bool, status int, retryAfter time.Duration)) bool {
	for attempt := 0; ; attempt++ {
		done, status, after := try()
		if done {
			return true
		}
		if attempt >= p.Attempts || !p.Retryable(status) {
			return false
		}
		d, ok := p.Delay(attempt, after)
		if !ok || s.sleep(ctx, d) != nil {
			return false
		}
	}
}

// guard runs the checks for stage, records every verdict, and returns the
// first denial, or nil. text is only computed when a check applies.
func (s *Server) guard(ctx context.Context, w http.ResponseWriter, c *call, stage guardrails.Stage, step int, target string, text func() string) *guardrails.Verdict {
	if !s.guards.Applies(stage, c.agent.ID) {
		return nil
	}
	vs := s.guards.Evaluate(ctx, stage, c.agent.ID, c.rc.RunID, text())
	var denied *guardrails.Verdict
	for i, v := range vs {
		e := ledger.Event{Type: ledger.GuardrailFlagged, Step: step, Target: target, Reason: v.Reason,
			Detail: map[string]any{"check": v.Check, "stage": string(v.Stage)}}
		if v.Action != "deny" {
			s.record(c, e)
			continue
		}
		e.Type = ledger.GuardrailBlocked
		if s.deny(w, c, "guardrails", e) && denied == nil {
			denied = &vs[i]
		}
	}
	return denied
}

func guardrailMessage(v *guardrails.Verdict) string {
	return "guardrail " + v.Check + " denied the " + strings.ReplaceAll(string(v.Stage), "_", " ") + ": " + v.Reason
}
