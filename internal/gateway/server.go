// Package gateway is the data plane: it proxies OpenAI-compatible LLM
// calls, MCP tool calls and A2A delegations, and enforces run context,
// policy and the run governor in the request path.
package gateway

import (
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"

	"agentgw/internal/config"
	"agentgw/internal/governor"
	"agentgw/internal/ledger"
	"agentgw/internal/router"
	"agentgw/internal/runctx"
)

const (
	maxRequestBody  = 32 << 20
	maxBufferedResp = 32 << 20

	// HeaderStep reports the run step assigned to a governed call.
	HeaderStep = "X-Agent-Step"
	// HeaderWarning carries a loop warning when loop_detection.action=warn.
	HeaderWarning = "X-Agent-Warning"
	// HeaderDedup is set to "hit" when a side-effecting tool call was
	// answered from the run's idempotency cache.
	HeaderDedup = "X-Agent-Dedup"
)

// Server is the gateway data plane.
type Server struct {
	cfg    *config.Config
	auth   *runctx.Authenticator
	gov    *governor.Governor
	led    *ledger.Ledger
	rt     *router.Router
	client *http.Client
	log    *slog.Logger
	mcp    map[string]config.MCPServer
	peers  map[string]config.A2APeer
}

// New wires a gateway server.
func New(cfg *config.Config, auth *runctx.Authenticator, gov *governor.Governor,
	led *ledger.Ledger, rt *router.Router, log *slog.Logger) *Server {
	s := &Server{
		cfg: cfg, auth: auth, gov: gov, led: led, rt: rt, log: log,
		client: &http.Client{Transport: &http.Transport{
			Proxy:               http.ProxyFromEnvironment,
			MaxIdleConnsPerHost: 64,
			IdleConnTimeout:     90 * time.Second,
		}},
		mcp:   map[string]config.MCPServer{},
		peers: map[string]config.A2APeer{},
	}
	for _, m := range cfg.MCPServers {
		s.mcp[m.Name] = m
	}
	for _, p := range cfg.A2APeers {
		s.peers[p.Name] = p
	}
	return s
}

// Handler returns the data-plane HTTP handler.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST /v1/chat/completions", s.handleChat)
	mux.HandleFunc("GET /v1/models", s.handleModels)
	mux.HandleFunc("/mcp/{server}", s.handleMCP)
	mux.HandleFunc("/a2a/{peer}", s.handleA2A)
	mux.HandleFunc("/a2a/{peer}/{rest...}", s.handleA2A)
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = io.WriteString(w, "ok\n")
	})
	return mux
}

// call is an authenticated request bound to a run.
type call struct {
	rc    runctx.Context
	agent *config.Agent
	depth int
}

// identify authenticates the agent and binds the request to its run. On
// failure it writes the response and returns nil.
func (s *Server) identify(w http.ResponseWriter, r *http.Request) *call {
	id, err := s.auth.Agent(r)
	if err != nil {
		httpError(w, http.StatusUnauthorized, "unauthenticated", "missing or invalid agent credentials")
		return nil
	}
	agent, ok := s.cfg.Agent(id)
	if !ok {
		httpError(w, http.StatusForbidden, "unknown_agent", "agent "+id+" is not configured")
		return nil
	}
	rc := runctx.FromRequest(r, id)
	w.Header().Set(runctx.HeaderRunID, rc.RunID)
	c := &call{rc: rc, agent: agent}
	depth, err := s.gov.Enter(rc)
	if err != nil {
		s.record(c, ledger.Event{Type: ledger.PolicyDeny, Reason: err.Error()})
		httpError(w, http.StatusForbidden, "run_access_denied", err.Error())
		return nil
	}
	c.depth = depth
	return c
}

// record fills run identity on an event and appends it to the ledger.
func (s *Server) record(c *call, e ledger.Event) {
	e.RunID, e.AgentID, e.UserID, e.TraceParent = c.rc.RunID, c.rc.AgentID, c.rc.UserID, c.rc.TraceParent
	if err := s.led.Record(e); err != nil {
		s.log.Error("ledger write failed", "err", err, "run_id", e.RunID, "type", e.Type)
	}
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
