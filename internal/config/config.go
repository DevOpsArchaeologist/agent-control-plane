// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

// Package config loads and validates the gateway configuration.
package config

import (
	"fmt"
	"net"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"gopkg.in/yaml.v3"
)

// Duration is a time.Duration that unmarshals from strings like "30s" or "5m".
type Duration struct{ time.Duration }

// UnmarshalYAML parses a Go duration string.
func (d *Duration) UnmarshalYAML(n *yaml.Node) error {
	var s string
	if err := n.Decode(&s); err != nil {
		return err
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		return fmt.Errorf("invalid duration %q: %w", s, err)
	}
	d.Duration = v
	return nil
}

// MarshalJSON renders the duration as a string such as "30s".
func (d Duration) MarshalJSON() ([]byte, error) {
	return []byte(`"` + d.String() + `"`), nil
}

// Config is the root configuration document.
type Config struct {
	Listen        string       `yaml:"listen"`
	AdminListen   string       `yaml:"admin_listen"`
	AdminTokenEnv string       `yaml:"admin_token_env"`
	MetricsListen string       `yaml:"metrics_listen"`
	Auth          AuthConfig   `yaml:"auth"`
	UserAuth      UserAuth     `yaml:"user_auth"`
	Ledger        LedgerConfig `yaml:"ledger"`
	Defaults      Limits       `yaml:"defaults"`
	Loop          LoopConfig   `yaml:"loop_detection"`
	Guardrails    Guardrails   `yaml:"guardrails"`
	RunIdleTTL    Duration     `yaml:"run_idle_ttl"`
	Agents        []Agent      `yaml:"agents"`
	Models        []Model      `yaml:"models"`
	MCPServers    []MCPServer  `yaml:"mcp_servers"`
	A2APeers      []A2APeer    `yaml:"a2a_peers"`
	Services      []Service    `yaml:"services"`
	// Quotas limit usage per agent or per user over calendar windows.
	Quotas []Quota `yaml:"quotas"`
}

// Quota limits requests, tokens or dollars per agent or per end user over a
// UTC calendar window. Zero limits are not enforced.
type Quota struct {
	Name        string   `yaml:"name"`
	Scope       string   `yaml:"scope"`  // agent or user
	Period      string   `yaml:"period"` // minute, hour, day or month
	Agents      []string `yaml:"agents"` // agent ID globs; empty means all agents
	MaxRequests int64    `yaml:"max_requests"`
	MaxTokens   int64    `yaml:"max_tokens"`
	MaxCostUSD  float64  `yaml:"max_cost_usd"`
}

// Service is a non-chat inference endpoint, such as an NVIDIA NIM for OCR,
// document parsing, page and table detection, embeddings or reranking.
type Service struct {
	Name         string     `yaml:"name"`
	Backends     []string   `yaml:"backends"`
	Discovery    *Discovery `yaml:"discovery"`
	Affinity     string     `yaml:"affinity"`
	Paths        []string   `yaml:"paths"`
	PricePerCall float64    `yaml:"price_per_call"`
	APIKeyEnv    string     `yaml:"api_key_env"`
	Timeout      Duration   `yaml:"timeout"`
}

// Service looks up a service by name.
func (c *Config) Service(name string) (*Service, bool) {
	for i := range c.Services {
		if c.Services[i].Name == name {
			return &c.Services[i], true
		}
	}
	return nil, false
}

// AuthConfig controls how agents authenticate to the gateway.
type AuthConfig struct {
	// Mode is "api_key" (agents present Bearer keys), "jwt" (agents present
	// signed tokens, such as Kubernetes service-account tokens) or "header"
	// (trust X-Agent-ID from an authenticating ingress; dev or mesh only).
	Mode string  `yaml:"mode"`
	JWT  JWTAuth `yaml:"jwt"`
}

// JWTAuth verifies agent tokens when auth.mode is "jwt".
type JWTAuth struct {
	Issuers []JWTIssuer `yaml:"issuers"`
	// Claim is matched against agents[].jwt_subject (default "sub").
	Claim string `yaml:"claim"`
}

// UserAuth verifies end-user tokens that agents forward on behalf of users.
// When issuers are configured, the unverified X-Agent-User header is ignored.
type UserAuth struct {
	Issuers []JWTIssuer `yaml:"issuers"`
	// Header carries the user's token (default "X-Agent-User-Token").
	Header string `yaml:"header"`
	// Claim becomes the run's user ID (default "sub").
	Claim string `yaml:"claim"`
	// Required rejects root-agent requests without a valid user token.
	Required bool `yaml:"required"`
}

// JWTIssuer is a trusted token issuer.
type JWTIssuer struct {
	Issuer    string   `yaml:"issuer"`
	Audiences []string `yaml:"audiences"`
	// JWKSURL overrides OIDC discovery of the signing keys.
	JWKSURL string `yaml:"jwks_url"`
	// Algorithms restricts accepted signature algorithms (asymmetric only).
	Algorithms []string `yaml:"algorithms"`
	// AudienceClaim names the claim checked against audiences: "aud"
	// (default) or "client_id" for issuers whose access tokens carry no
	// audience, such as Amazon Cognito machine-to-machine tokens.
	AudienceClaim string `yaml:"audience_claim"`
	// RequiredScopes must all appear in the token's "scope" or "scp" claim.
	RequiredScopes []string `yaml:"required_scopes"`
}

// LedgerConfig controls the append-only run ledger.
type LedgerConfig struct {
	Path          string `yaml:"path"`
	StorePayloads bool   `yaml:"store_payloads"`
}

// Limits are per-run budgets. Zero means unlimited.
type Limits struct {
	MaxSteps           int      `yaml:"max_steps"`
	MaxToolCalls       int      `yaml:"max_tool_calls"`
	MaxTokens          int64    `yaml:"max_tokens"`
	MaxCostUSD         float64  `yaml:"max_cost_usd"`
	MaxDuration        Duration `yaml:"max_duration"`
	MaxDelegationDepth int      `yaml:"max_delegation_depth"`
}

// Merge returns l with any non-zero field of o overriding it.
func (l Limits) Merge(o *Limits) Limits {
	if o == nil {
		return l
	}
	if o.MaxSteps != 0 {
		l.MaxSteps = o.MaxSteps
	}
	if o.MaxToolCalls != 0 {
		l.MaxToolCalls = o.MaxToolCalls
	}
	if o.MaxTokens != 0 {
		l.MaxTokens = o.MaxTokens
	}
	if o.MaxCostUSD != 0 {
		l.MaxCostUSD = o.MaxCostUSD
	}
	if o.MaxDuration.Duration != 0 {
		l.MaxDuration = o.MaxDuration
	}
	if o.MaxDelegationDepth != 0 {
		l.MaxDelegationDepth = o.MaxDelegationDepth
	}
	return l
}

// LoopConfig tunes runaway-loop detection.
type LoopConfig struct {
	// Enabled defaults to true when omitted.
	Enabled              *bool  `yaml:"enabled"`
	Window               int    `yaml:"window"`
	RepeatThreshold      int    `yaml:"repeat_threshold"`
	CycleRepeats         int    `yaml:"cycle_repeats"`
	MaxConsecutiveErrors int    `yaml:"max_consecutive_errors"`
	Action               string `yaml:"action"` // "halt" or "warn"
}

// On reports whether loop detection is enabled.
func (l LoopConfig) On() bool { return l.Enabled == nil || *l.Enabled }

// Guardrails configures request-side content controls.
type Guardrails struct {
	// RedactPII masks emails, SSNs and card numbers in prompts sent to
	// models marked external.
	RedactPII bool `yaml:"redact_pii"`
}

// Agent is an identity allowed to use the gateway.
type Agent struct {
	ID            string     `yaml:"id"`
	APIKeyEnv     string     `yaml:"api_key_env"`
	JWTSubject    string     `yaml:"jwt_subject"`
	AllowedModels []string   `yaml:"allowed_models"`
	Tools         ToolPolicy `yaml:"tools"`
	A2APeers      []string   `yaml:"a2a_peers"`
	// AllowedServices lists service names (globs). Services are default-deny.
	AllowedServices []string `yaml:"allowed_services"`
	Limits          *Limits  `yaml:"limits"`
}

// ToolPolicy holds glob patterns over "server/tool".
type ToolPolicy struct {
	Allow           []string `yaml:"allow"`
	Deny            []string `yaml:"deny"`
	RequireApproval []string `yaml:"require_approval"`
}

// Model is a logical model name agents request, mapped to backends.
type Model struct {
	Name          string     `yaml:"name"`
	UpstreamModel string     `yaml:"upstream_model"`
	Backends      []string   `yaml:"backends"`
	Discovery     *Discovery `yaml:"discovery"`
	Affinity      string     `yaml:"affinity"` // "run" (default) or "none"
	APIKeyEnv     string     `yaml:"api_key_env"`
	Fallback      string     `yaml:"fallback"`
	Timeout       Duration   `yaml:"timeout"`
	External      bool       `yaml:"external"`
	// ContextWindow is the model's context size in tokens (0 = unknown;
	// the gateway then relies on the backend's error).
	ContextWindow int `yaml:"context_window"`
	// ContextOverflow is what to do when a prompt does not fit: "fallback"
	// (default) tries the next model; "trim" first drops the oldest turns;
	// "summarize" replaces them with a summary from the summarizer model.
	ContextOverflow string `yaml:"context_overflow"`
	// Summarizer names the model that summarizes removed turns when
	// context_overflow is "summarize".
	Summarizer      string  `yaml:"summarizer"`
	PriceInputPerM  float64 `yaml:"price_input_per_m"`
	PriceOutputPerM float64 `yaml:"price_output_per_m"`
}

// Discovery resolves backends from DNS, e.g. a Kubernetes headless Service,
// so session affinity can pin a run to an individual pod's KV cache.
type Discovery struct {
	DNS     string   `yaml:"dns"`  // host of the headless service
	Port    int      `yaml:"port"` // backend port
	Scheme  string   `yaml:"scheme"`
	Path    string   `yaml:"path"` // base path, e.g. "/v1"
	Refresh Duration `yaml:"refresh"`
}

// MCPServer is an upstream MCP server (Streamable HTTP transport).
type MCPServer struct {
	Name            string   `yaml:"name"`
	URL             string   `yaml:"url"`
	AuthHeaderEnv   string   `yaml:"auth_header_env"`
	SideEffectTools []string `yaml:"side_effect_tools"`
	Timeout         Duration `yaml:"timeout"`
	// ToolPinning hides and blocks tools whose definitions change after
	// approval. See internal/toolpin.
	ToolPinning ToolPinning `yaml:"tool_pinning"`
}

// ToolPinning configures MCP tool definition pinning for one server.
type ToolPinning struct {
	// Mode is trust_on_first_use (default), strict or off.
	Mode string `yaml:"mode"`
	// Pins maps tool names to "sha256:<hex>" definition hashes. Required
	// in strict mode; optional in trust_on_first_use mode, where they
	// replace the first-seen definition.
	Pins map[string]string `yaml:"pins"`
}

// A2APeer is a downstream agent reachable over the A2A protocol. Name must
// equal the peer's agent ID so calls it makes back through the gateway join
// the delegating run.
type A2APeer struct {
	Name          string `yaml:"name"`
	URL           string `yaml:"url"`
	AuthHeaderEnv string `yaml:"auth_header_env"`
}

// Load reads, defaults and validates a config file.
func Load(path string) (*Config, error) {
	b, err := os.ReadFile(path) //nolint:gosec // G304: path is the operator's -config flag

	if err != nil {
		return nil, err
	}
	return Parse(b)
}

// Parse decodes, defaults and validates config bytes.
func Parse(b []byte) (*Config, error) {
	var c Config
	if err := yaml.Unmarshal(b, &c); err != nil {
		return nil, fmt.Errorf("parse config: %w", err)
	}
	c.applyDefaults()
	if err := c.validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Config) applyDefaults() {
	if c.Listen == "" {
		c.Listen = ":8080"
	}
	if c.AdminListen == "" {
		c.AdminListen = "127.0.0.1:9090"
	}
	if c.Auth.Mode == "" {
		c.Auth.Mode = "api_key"
	}
	if c.Auth.JWT.Claim == "" {
		c.Auth.JWT.Claim = "sub"
	}
	if c.UserAuth.Header == "" {
		c.UserAuth.Header = "X-Agent-User-Token"
	}
	if c.UserAuth.Claim == "" {
		c.UserAuth.Claim = "sub"
	}
	if c.RunIdleTTL.Duration == 0 {
		c.RunIdleTTL.Duration = time.Hour
	}
	if c.Loop.Window == 0 {
		c.Loop.Window = 12
	}
	if c.Loop.RepeatThreshold == 0 {
		c.Loop.RepeatThreshold = 3
	}
	if c.Loop.CycleRepeats == 0 {
		c.Loop.CycleRepeats = 3
	}
	if c.Loop.MaxConsecutiveErrors == 0 {
		c.Loop.MaxConsecutiveErrors = 5
	}
	if c.Loop.Action == "" {
		c.Loop.Action = "halt"
	}
	for i := range c.Models {
		m := &c.Models[i]
		if m.Affinity == "" {
			m.Affinity = "run"
		}
		if m.Timeout.Duration == 0 {
			m.Timeout.Duration = 5 * time.Minute
		}
		if m.ContextOverflow == "" {
			m.ContextOverflow = "fallback"
		}
		if m.Discovery != nil {
			if m.Discovery.Scheme == "" {
				m.Discovery.Scheme = "http"
			}
			if m.Discovery.Refresh.Duration == 0 {
				m.Discovery.Refresh.Duration = 15 * time.Second
			}
		}
	}
	for i := range c.Services {
		sv := &c.Services[i]
		if sv.Affinity == "" {
			sv.Affinity = "none"
		}
		if sv.Timeout.Duration == 0 {
			sv.Timeout.Duration = 2 * time.Minute
		}
		if sv.Discovery != nil {
			if sv.Discovery.Scheme == "" {
				sv.Discovery.Scheme = "http"
			}
			if sv.Discovery.Refresh.Duration == 0 {
				sv.Discovery.Refresh.Duration = 15 * time.Second
			}
		}
	}
	for i := range c.MCPServers {
		if c.MCPServers[i].Timeout.Duration == 0 {
			c.MCPServers[i].Timeout.Duration = 2 * time.Minute
		}
		if c.MCPServers[i].ToolPinning.Mode == "" {
			c.MCPServers[i].ToolPinning.Mode = "trust_on_first_use"
		}
	}
}

func (c *Config) validate() error {
	if err := c.validateAuth(); err != nil {
		return err
	}
	if c.Loop.Action != "halt" && c.Loop.Action != "warn" {
		return fmt.Errorf("loop_detection.action must be halt or warn, got %q", c.Loop.Action)
	}
	seen := map[string]bool{}
	for _, a := range c.Agents {
		if a.ID == "" {
			return fmt.Errorf("agent with empty id")
		}
		if seen["agent:"+a.ID] {
			return fmt.Errorf("duplicate agent %q", a.ID)
		}
		seen["agent:"+a.ID] = true
		if c.Auth.Mode == "api_key" && a.APIKeyEnv == "" {
			return fmt.Errorf("agent %q: api_key_env required when auth.mode=api_key", a.ID)
		}
	}
	for _, m := range c.Models {
		if m.Name == "" {
			return fmt.Errorf("model with empty name")
		}
		if seen["model:"+m.Name] {
			return fmt.Errorf("duplicate model %q", m.Name)
		}
		seen["model:"+m.Name] = true
		if len(m.Backends) == 0 && m.Discovery == nil {
			return fmt.Errorf("model %q: needs backends or discovery", m.Name)
		}
		if m.Affinity != "run" && m.Affinity != "none" {
			return fmt.Errorf("model %q: affinity must be run or none", m.Name)
		}
		if m.ContextOverflow != "fallback" && m.ContextOverflow != "trim" && m.ContextOverflow != "summarize" {
			return fmt.Errorf("model %q: context_overflow must be fallback, trim or summarize", m.Name)
		}
		if m.ContextWindow < 0 {
			return fmt.Errorf("model %q: context_window must not be negative", m.Name)
		}
	}
	for _, m := range c.Models {
		if m.Fallback != "" && !seen["model:"+m.Fallback] {
			return fmt.Errorf("model %q: fallback %q is not a configured model", m.Name, m.Fallback)
		}
		if m.Fallback == m.Name && m.Name != "" {
			return fmt.Errorf("model %q: fallback cannot be itself", m.Name)
		}
		if m.ContextOverflow == "summarize" {
			switch {
			case m.Summarizer == "":
				return fmt.Errorf("model %q: summarizer is required when context_overflow=summarize", m.Name)
			case m.Summarizer == m.Name:
				return fmt.Errorf("model %q: summarizer cannot be the model itself", m.Name)
			case !seen["model:"+m.Summarizer]:
				return fmt.Errorf("model %q: summarizer %q is not a configured model", m.Name, m.Summarizer)
			}
		}
	}
	if err := c.validateServices(seen); err != nil {
		return err
	}
	if err := c.validateQuotas(); err != nil {
		return err
	}
	for _, s := range c.MCPServers {
		if s.Name == "" || s.URL == "" {
			return fmt.Errorf("mcp server needs name and url")
		}
		if seen["mcp:"+s.Name] {
			return fmt.Errorf("duplicate mcp server %q", s.Name)
		}
		seen["mcp:"+s.Name] = true
		if err := validatePinning(s.Name, s.ToolPinning); err != nil {
			return err
		}
	}
	for _, p := range c.A2APeers {
		if p.Name == "" || p.URL == "" {
			return fmt.Errorf("a2a peer needs name and url")
		}
		if seen["a2a:"+p.Name] {
			return fmt.Errorf("duplicate a2a peer %q", p.Name)
		}
		seen["a2a:"+p.Name] = true
	}
	return nil
}

// LimitsFor returns the effective limits for an agent.
func (c *Config) LimitsFor(agentID string) Limits {
	for _, a := range c.Agents {
		if a.ID == agentID {
			return c.Defaults.Merge(a.Limits)
		}
	}
	return c.Defaults
}

// Agent looks up an agent by id.
func (c *Config) Agent(id string) (*Agent, bool) {
	for i := range c.Agents {
		if c.Agents[i].ID == id {
			return &c.Agents[i], true
		}
	}
	return nil, false
}

// AgentBySubject finds the agent whose jwt_subject matches.
func (c *Config) AgentBySubject(subject string) (*Agent, bool) {
	for i := range c.Agents {
		if c.Agents[i].JWTSubject != "" && c.Agents[i].JWTSubject == subject {
			return &c.Agents[i], true
		}
	}
	return nil, false
}

func (c *Config) validateServices(seen map[string]bool) error {
	for _, sv := range c.Services {
		switch {
		case sv.Name == "":
			return fmt.Errorf("service with empty name")
		case seen["service:"+sv.Name]:
			return fmt.Errorf("duplicate service %q", sv.Name)
		case len(sv.Backends) == 0 && sv.Discovery == nil:
			return fmt.Errorf("service %q: needs backends or discovery", sv.Name)
		case len(sv.Paths) == 0:
			return fmt.Errorf("service %q: paths must list the endpoints agents may call", sv.Name)
		case sv.Affinity != "run" && sv.Affinity != "none":
			return fmt.Errorf("service %q: affinity must be run or none", sv.Name)
		case sv.PricePerCall < 0:
			return fmt.Errorf("service %q: price_per_call must not be negative", sv.Name)
		}
		seen["service:"+sv.Name] = true
		for _, p := range sv.Paths {
			if !strings.HasPrefix(p, "/") {
				return fmt.Errorf("service %q: path %q must start with /", sv.Name, p)
			}
		}
	}
	return nil
}

// SigningAlgorithms are the JWT signature algorithms agentgw accepts.
// Symmetric (HS*) algorithms and "none" are never accepted.
var SigningAlgorithms = []string{
	"RS256", "RS384", "RS512", "PS256", "PS384", "PS512",
	"ES256", "ES384", "ES512", "EdDSA",
}

func (c *Config) validateAuth() error {
	switch c.Auth.Mode {
	case "api_key", "header":
	case "jwt":
		if len(c.Auth.JWT.Issuers) == 0 {
			return fmt.Errorf("auth.jwt.issuers is required when auth.mode=jwt")
		}
		if err := validateIssuers("auth.jwt.issuers", c.Auth.JWT.Issuers); err != nil {
			return err
		}
		subjects := map[string]bool{}
		for _, a := range c.Agents {
			if a.JWTSubject == "" {
				return fmt.Errorf("agent %q: jwt_subject is required when auth.mode=jwt", a.ID)
			}
			if subjects[a.JWTSubject] {
				return fmt.Errorf("agent %q: duplicate jwt_subject %q", a.ID, a.JWTSubject)
			}
			subjects[a.JWTSubject] = true
		}
	default:
		return fmt.Errorf("auth.mode must be api_key, jwt or header, got %q", c.Auth.Mode)
	}
	if c.UserAuth.Required && len(c.UserAuth.Issuers) == 0 {
		return fmt.Errorf("user_auth.required needs at least one issuer")
	}
	return validateIssuers("user_auth.issuers", c.UserAuth.Issuers)
}

func validateIssuers(field string, issuers []JWTIssuer) error {
	seen := map[string]bool{}
	for i, is := range issuers {
		if err := secureURL(is.Issuer); err != nil {
			return fmt.Errorf("%s[%d]: issuer %w", field, i, err)
		}
		if seen[is.Issuer] {
			return fmt.Errorf("%s[%d]: duplicate issuer %q", field, i, is.Issuer)
		}
		seen[is.Issuer] = true
		if is.JWKSURL != "" {
			if err := secureURL(is.JWKSURL); err != nil {
				return fmt.Errorf("%s[%d]: jwks_url %w", field, i, err)
			}
		}
		if len(is.Audiences) == 0 {
			return fmt.Errorf("%s[%d]: audiences must list at least one accepted audience", field, i)
		}
		if is.AudienceClaim != "" && is.AudienceClaim != "aud" && is.AudienceClaim != "client_id" {
			return fmt.Errorf("%s[%d]: audience_claim must be aud or client_id", field, i)
		}
		for _, alg := range is.Algorithms {
			if !slices.Contains(SigningAlgorithms, alg) {
				return fmt.Errorf("%s[%d]: algorithm %s is not allowed (asymmetric algorithms only)", field, i, alg)
			}
		}
	}
	return nil
}

// secureURL requires https, except plain http to a loopback host, which
// local development and tests use.
func secureURL(raw string) error {
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" {
		return fmt.Errorf("must be an absolute URL, got %q", raw)
	}
	if u.Scheme == "https" {
		return nil
	}
	host := u.Hostname()
	if ip := net.ParseIP(host); u.Scheme == "http" && (host == "localhost" || (ip != nil && ip.IsLoopback())) {
		return nil
	}
	return fmt.Errorf("must use https, got %q", raw)
}

var pinHash = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)

func validatePinning(server string, p ToolPinning) error {
	switch p.Mode {
	case "trust_on_first_use", "strict", "off":
	default:
		return fmt.Errorf("mcp server %q: tool_pinning.mode must be trust_on_first_use, strict or off, got %q", server, p.Mode)
	}
	if p.Mode == "strict" && len(p.Pins) == 0 {
		return fmt.Errorf("mcp server %q: tool_pinning mode strict needs pins, or every tool is hidden", server)
	}
	if p.Mode == "off" && len(p.Pins) > 0 {
		return fmt.Errorf("mcp server %q: tool_pinning.pins are ignored when mode is off", server)
	}
	for tool, h := range p.Pins {
		if !pinHash.MatchString(h) {
			return fmt.Errorf("mcp server %q: pin for tool %q must be sha256:<64 hex>, got %q", server, tool, h)
		}
	}
	return nil
}

func (c *Config) validateQuotas() error {
	seen := map[string]bool{}
	for _, q := range c.Quotas {
		if q.Name == "" {
			return fmt.Errorf("quota with empty name")
		}
		if seen[q.Name] {
			return fmt.Errorf("duplicate quota %q", q.Name)
		}
		seen[q.Name] = true
		if q.Scope != "agent" && q.Scope != "user" {
			return fmt.Errorf("quota %q: scope must be agent or user, got %q", q.Name, q.Scope)
		}
		switch q.Period {
		case "minute", "hour", "day", "month":
		default:
			return fmt.Errorf("quota %q: period must be minute, hour, day or month, got %q", q.Name, q.Period)
		}
		if q.MaxRequests < 0 || q.MaxTokens < 0 || q.MaxCostUSD < 0 {
			return fmt.Errorf("quota %q: limits must not be negative", q.Name)
		}
		if q.MaxRequests == 0 && q.MaxTokens == 0 && q.MaxCostUSD == 0 {
			return fmt.Errorf("quota %q: needs at least one of max_requests, max_tokens or max_cost_usd", q.Name)
		}
	}
	return nil
}
