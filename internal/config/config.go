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
	"strconv"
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
	State         StateConfig  `yaml:"state"`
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
	// RateLimits cap requests and tokens per minute.
	RateLimits []RateLimit `yaml:"rate_limits"`
	// Enforcement can switch controls to audit-only.
	Enforcement   Enforcement         `yaml:"enforcement"`
	Authorization AuthorizationConfig `yaml:"authorization"`
	// Alerts report spending as it crosses fractions of a limit.
	Alerts Alerts `yaml:"alerts"`
	// AgentRegistry enables the tenant-scoped operator metadata catalog.
	AgentRegistry AgentRegistryConfig `yaml:"agent_registry"`
}

// AgentRegistryConfig configures the optional PostgreSQL-backed catalog.
type AgentRegistryConfig struct {
	DatabaseURLEnv string `yaml:"database_url_env"`
	TenantID       string `yaml:"tenant_id"`
}

// AuthorizationConfig enables request-time authorization with a local
// Rego policy. An empty policy preserves the existing static policy behavior.
type AuthorizationConfig struct {
	Policy          string `yaml:"policy"`
	AgentRevocation bool   `yaml:"agent_revocation"`
}

// StateConfig selects shared state backends for horizontally scaled gateways.
type StateConfig struct {
	Redis *RedisState `yaml:"redis"`
	// OnUnavailable is what happens to a call when shared state cannot be
	// reached: "closed" (the default) refuses it with 503; "open" lets it
	// through without run budgets, loop detection, quotas or rate limits,
	// and records that. Models, MCP servers and services can override it
	// with on_state_unavailable.
	OnUnavailable string `yaml:"on_unavailable"`
}

// RedisState configures Redis shared run and quota state.
type RedisState struct {
	URLEnv string `yaml:"url_env"`
}

// AuditAreas are the controls that can run audit-only.
var AuditAreas = []string{"policy", "tool_pinning", "quotas", "rate_limits", "guardrails"}

// Enforcement chooses which controls only record what they would deny.
type Enforcement struct {
	// AuditOnly lists areas (policy, tool_pinning, quotas, rate_limits,
	// guardrails) or "all". Their denials are recorded with
	// audit_only: true and the call goes ahead. Run budgets and loop
	// detection always enforce; loop detection has its own warn action.
	AuditOnly []string `yaml:"audit_only"`
}

// Audits reports whether area runs audit-only.
func (e Enforcement) Audits(area string) bool {
	return slices.Contains(e.AuditOnly, "all") || slices.Contains(e.AuditOnly, area)
}

// Alerts emit a budget.alert ledger event, and optionally a webhook call,
// when a run's dollar budget or a quota crosses a threshold.
type Alerts struct {
	// Thresholds are fractions of the limit, such as 0.5, 0.8 and 1.
	Thresholds []float64     `yaml:"thresholds"`
	Webhook    *AlertWebhook `yaml:"webhook"`
}

// AlertWebhook receives each alert as JSON.
type AlertWebhook struct {
	URL           string   `yaml:"url"`
	AuthHeaderEnv string   `yaml:"auth_header_env"`
	Timeout       Duration `yaml:"timeout"` // default 5s
}

// OTLP exports ledger events to an OpenTelemetry collector over OTLP/HTTP
// with JSON encoding: every event as a log record, and every model, tool,
// service and agent call as a span with GenAI attributes.
type OTLP struct {
	Endpoint      string   `yaml:"endpoint"`    // e.g. http://otel-collector:4318
	HeadersEnv    string   `yaml:"headers_env"` // "k1=v1,k2=v2", as OTEL_EXPORTER_OTLP_HEADERS
	Logs          *bool    `yaml:"logs"`        // default true
	Traces        *bool    `yaml:"traces"`      // default true
	FlushInterval Duration `yaml:"flush_interval"`
	Timeout       Duration `yaml:"timeout"`
}

// LogsOn reports whether ledger events are exported as logs.
func (o *OTLP) LogsOn() bool { return o != nil && (o.Logs == nil || *o.Logs) }

// TracesOn reports whether calls are exported as spans.
func (o *OTLP) TracesOn() bool { return o != nil && (o.Traces == nil || *o.Traces) }

// RateLimit caps requests and tokens per minute for each agent or each end
// user, with a token bucket that allows a minute's worth as a burst.
type RateLimit struct {
	Name              string   `yaml:"name"`
	Scope             string   `yaml:"scope"`  // agent or user
	Agents            []string `yaml:"agents"` // agent ID globs; empty means all agents
	RequestsPerMinute int64    `yaml:"requests_per_minute"`
	TokensPerMinute   int64    `yaml:"tokens_per_minute"`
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
	Name      string     `yaml:"name"`
	Backends  []string   `yaml:"backends"`
	Discovery *Discovery `yaml:"discovery"`
	Affinity  string     `yaml:"affinity"`
	// OnStateUnavailable overrides state.on_unavailable for this route.
	OnStateUnavailable string   `yaml:"on_state_unavailable"`
	Paths              []string `yaml:"paths"`
	PricePerCall       float64  `yaml:"price_per_call"`
	APIKeyEnv          string   `yaml:"api_key_env"`
	Timeout            Duration `yaml:"timeout"`
	Retry              *Retry   `yaml:"retry"`
}

// Retry retries a model or service whose backends all failed, with
// exponential backoff. The whole retry happens inside one run step.
type Retry struct {
	// Attempts is how many more rounds over the backends to try.
	Attempts   int      `yaml:"attempts"`
	Backoff    Duration `yaml:"backoff"`     // first wait (default 250ms)
	MaxBackoff Duration `yaml:"max_backoff"` // longest wait (default 5s)
	// OnStatus lists the upstream statuses to retry (default 429, 500,
	// 502, 503, 504). Network errors are always retried.
	OnStatus []int `yaml:"on_status"`
}

// Target is one model behind a routed model name, with its share of runs.
type Target struct {
	Model  string `yaml:"model"`
	Weight int    `yaml:"weight"`
}

// ResponseCache caches identical non-streaming chat completions.
type ResponseCache struct {
	TTL        Duration `yaml:"ttl"`         // default 10m
	MaxEntries int      `yaml:"max_entries"` // default 1000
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
	OTLP          *OTLP  `yaml:"otlp"`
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
	// Checks inspect prompts, model output, tool arguments and tool
	// results, and deny or log what they match.
	Checks []GuardrailCheck `yaml:"checks"`
}

// GuardrailCheck is one content check. It matches when any of its
// detectors (regex, contains, webhook) matches.
type GuardrailCheck struct {
	Name string `yaml:"name"`
	// Stages are where the check runs: llm_input, llm_output, tool_args,
	// tool_result.
	Stages   []string          `yaml:"stages"`
	Agents   []string          `yaml:"agents"` // agent ID globs; empty means all
	Regex    string            `yaml:"regex"`
	Contains []string          `yaml:"contains"` // case-insensitive phrases
	Webhook  *GuardrailWebhook `yaml:"webhook"`
	// Detector names a built-in detector: prompt_injection.
	Detector string `yaml:"detector"`
	Action   string `yaml:"action"` // deny (default) or log
}

// GuardrailWebhook asks an external guardrail service, such as NVIDIA NeMo
// Guardrails behind a small adapter, whether content is allowed.
type GuardrailWebhook struct {
	URL           string   `yaml:"url"`
	AuthHeaderEnv string   `yaml:"auth_header_env"`
	Timeout       Duration `yaml:"timeout"`  // default 2s
	OnError       string   `yaml:"on_error"` // deny (default) or allow
}

// Agent is an identity allowed to use the gateway.
type Agent struct {
	ID            string     `yaml:"id"`
	TenantID      string     `yaml:"tenant_id"`
	ApplicationID string     `yaml:"application_id"`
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
	// API is the backend protocol: "openai" (the default) for OpenAI-compatible
	// Chat Completions, "anthropic" for the Anthropic Messages API, or
	// "bedrock" for the Amazon Bedrock Converse API. agentgw translates to and
	// from the native APIs, so agents keep the OpenAI format.
	API string `yaml:"api"`
	// AWSAuth set to "sigv4" signs requests to a bedrock model with AWS
	// credentials (environment keys, an EKS service-account role or EKS Pod
	// Identity) instead of sending api_key_env as a bearer token.
	AWSAuth string `yaml:"aws_auth"`
	// AWSRegion is the signing region. Empty reads it from the backend host,
	// such as bedrock-runtime.us-east-1.amazonaws.com.
	AWSRegion string `yaml:"aws_region"`
	// PromptCache asks an anthropic or bedrock model to cache the system
	// prompt and the conversation so far, so each turn of an agent loop
	// rereads it cheaply.
	PromptCache bool `yaml:"prompt_cache"`
	// APIKeyHeader names the header that carries the API key. Empty or
	// Authorization sends "Authorization: Bearer <key>"; any other name,
	// such as api-key for Azure OpenAI, carries the bare key.
	APIKeyHeader string `yaml:"api_key_header"`
	// Headers are extra, non-secret headers sent to every backend of the
	// model, such as anthropic-workspace-id. Secrets belong in api_key_env.
	Headers  map[string]string `yaml:"headers"`
	Fallback string            `yaml:"fallback"`
	Timeout  Duration          `yaml:"timeout"`
	// External marks a model hosted outside the trust boundary: prompts are
	// PII-redacted and run, agent and user IDs are not sent to it.
	External bool `yaml:"external"`
	// OnStateUnavailable overrides state.on_unavailable for this route.
	OnStateUnavailable string `yaml:"on_state_unavailable"`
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
	// Prompt cache prices per million tokens. Zero means 0.1x input for
	// reads and 1.25x input for writes; set them to the provider's prices.
	PriceCacheReadPerM  float64 `yaml:"price_cache_read_per_m"`
	PriceCacheWritePerM float64 `yaml:"price_cache_write_per_m"`
	// Targets makes this name a routed model: each run goes to one of the
	// targets, chosen by weight, and stays there. A routed model has no
	// backends of its own.
	Targets []Target       `yaml:"targets"`
	Retry   *Retry         `yaml:"retry"`
	Cache   *ResponseCache `yaml:"cache"`
}

// Routed reports whether the model is a weighted route over other models.
func (m Model) Routed() bool { return len(m.Targets) > 0 }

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
	// OnStateUnavailable overrides state.on_unavailable for this route.
	OnStateUnavailable string   `yaml:"on_state_unavailable"`
	Timeout            Duration `yaml:"timeout"`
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
		m.Retry.applyDefaults()
		if m.Cache != nil {
			if m.Cache.TTL.Duration == 0 {
				m.Cache.TTL.Duration = 10 * time.Minute
			}
			if m.Cache.MaxEntries == 0 {
				m.Cache.MaxEntries = 1000
			}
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
		sv.Retry.applyDefaults()
		if sv.Discovery != nil {
			if sv.Discovery.Scheme == "" {
				sv.Discovery.Scheme = "http"
			}
			if sv.Discovery.Refresh.Duration == 0 {
				sv.Discovery.Refresh.Duration = 15 * time.Second
			}
		}
	}
	slices.Sort(c.Alerts.Thresholds)
	c.Alerts.Thresholds = slices.Compact(c.Alerts.Thresholds)
	if w := c.Alerts.Webhook; w != nil && w.Timeout.Duration == 0 {
		w.Timeout.Duration = 5 * time.Second
	}
	if o := c.Ledger.OTLP; o != nil {
		if o.FlushInterval.Duration == 0 {
			o.FlushInterval.Duration = 2 * time.Second
		}
		if o.Timeout.Duration == 0 {
			o.Timeout.Duration = 10 * time.Second
		}
	}
	for i := range c.Guardrails.Checks {
		g := &c.Guardrails.Checks[i]
		if g.Action == "" {
			g.Action = "deny"
		}
		if g.Webhook != nil {
			if g.Webhook.Timeout.Duration == 0 {
				g.Webhook.Timeout.Duration = 2 * time.Second
			}
			if g.Webhook.OnError == "" {
				g.Webhook.OnError = "deny"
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
	if c.Authorization.Policy != "" && strings.TrimSpace(c.Authorization.Policy) == "" {
		return fmt.Errorf("authorization.policy must not be blank")
	}
	if err := c.validateAuth(); err != nil {
		return err
	}
	if c.RunIdleTTL.Duration <= 0 {
		return fmt.Errorf("run_idle_ttl must be positive")
	}
	if c.State.Redis != nil && c.State.Redis.URLEnv == "" {
		return fmt.Errorf("state.redis.url_env is required when Redis state is configured")
	}
	if c.AgentRegistry.DatabaseURLEnv != "" && !registryTenantID.MatchString(c.AgentRegistry.TenantID) {
		return fmt.Errorf("agent_registry.tenant_id must be a valid 1-128 character identifier when database_url_env is configured")
	}
	if c.AgentRegistry.DatabaseURLEnv == "" && c.AgentRegistry.TenantID != "" {
		return fmt.Errorf("agent_registry.database_url_env is required when tenant_id is configured")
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
		if strings.TrimSpace(c.Authorization.Policy) != "" {
			if a.TenantID == "" || a.ApplicationID == "" {
				return fmt.Errorf("agent %q: tenant_id and application_id are required when authorization.policy is configured", a.ID)
			}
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
		if m.Routed() {
			if len(m.Backends) > 0 || m.Discovery != nil {
				return fmt.Errorf("model %q: a model with targets has no backends or discovery", m.Name)
			}
		} else if len(m.Backends) == 0 && m.Discovery == nil {
			return fmt.Errorf("model %q: needs backends or discovery", m.Name)
		}
		if err := m.Retry.validate("model " + strconv.Quote(m.Name)); err != nil {
			return err
		}
		if m.Cache != nil && (m.Cache.TTL.Duration < 0 || m.Cache.MaxEntries < 0) {
			return fmt.Errorf("model %q: cache ttl and max_entries must not be negative", m.Name)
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
		if err := m.validateHeaders(); err != nil {
			return err
		}
		if m.API != "" && m.API != "openai" && m.API != "anthropic" && m.API != "bedrock" {
			return fmt.Errorf("model %q: api must be openai, anthropic or bedrock", m.Name)
		}
		if m.PromptCache && m.API != "anthropic" && m.API != "bedrock" {
			return fmt.Errorf("model %q: prompt_cache needs api: anthropic or bedrock", m.Name)
		}
		if m.PriceCacheReadPerM < 0 || m.PriceCacheWritePerM < 0 {
			return fmt.Errorf("model %q: cache prices must not be negative", m.Name)
		}
		if err := m.validateAWSAuth(); err != nil {
			return err
		}
	}
	if err := c.validateFailureModes(); err != nil {
		return err
	}
	if err := c.validateTargets(); err != nil {
		return err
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
	if err := c.validateGuardrails(); err != nil {
		return err
	}
	if err := c.validateControls(); err != nil {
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
		if err := sv.Retry.validate("service " + strconv.Quote(sv.Name)); err != nil {
			return err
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
var registryTenantID = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,128}$`)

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

func (r *Retry) applyDefaults() {
	if r == nil {
		return
	}
	if r.Backoff.Duration == 0 {
		r.Backoff.Duration = 250 * time.Millisecond
	}
	if r.MaxBackoff.Duration == 0 {
		r.MaxBackoff.Duration = 5 * time.Second
	}
}

func (r *Retry) validate(owner string) error {
	if r == nil {
		return nil
	}
	if r.Attempts < 0 || r.Attempts > 10 {
		return fmt.Errorf("%s: retry.attempts must be between 0 and 10", owner)
	}
	if r.Backoff.Duration < 0 || r.MaxBackoff.Duration < r.Backoff.Duration {
		return fmt.Errorf("%s: retry.max_backoff must be at least retry.backoff", owner)
	}
	for _, st := range r.OnStatus {
		if st < 400 || st > 599 {
			return fmt.Errorf("%s: retry.on_status must list 4xx or 5xx codes, got %d", owner, st)
		}
	}
	return nil
}

// Model looks up a model by name.
func (c *Config) Model(name string) (*Model, bool) {
	for i := range c.Models {
		if c.Models[i].Name == name {
			return &c.Models[i], true
		}
	}
	return nil, false
}

// validateTargets checks routed models: targets are distinct, configured,
// not routed themselves, and have a positive total weight. Fallbacks and
// summarizers must name real models, not routes.
func (c *Config) validateTargets() error {
	for _, m := range c.Models {
		for _, ref := range []struct{ field, name string }{{"fallback", m.Fallback}, {"summarizer", m.Summarizer}} {
			if t, ok := c.Model(ref.name); ok && t.Routed() {
				return fmt.Errorf("model %q: %s %q has targets; name one of its targets instead", m.Name, ref.field, ref.name)
			}
		}
		if !m.Routed() {
			continue
		}
		total, seen := 0, map[string]bool{}
		for _, t := range m.Targets {
			tm, ok := c.Model(t.Model)
			switch {
			case !ok:
				return fmt.Errorf("model %q: target %q is not a configured model", m.Name, t.Model)
			case tm.Routed():
				return fmt.Errorf("model %q: target %q has targets of its own", m.Name, t.Model)
			case seen[t.Model]:
				return fmt.Errorf("model %q: target %q is listed twice", m.Name, t.Model)
			case t.Weight < 0:
				return fmt.Errorf("model %q: target %q weight must not be negative", m.Name, t.Model)
			}
			seen[t.Model] = true
			total += t.Weight
		}
		if total == 0 {
			return fmt.Errorf("model %q: target weights must add up to more than 0", m.Name)
		}
	}
	return nil
}

var guardrailStages = []string{"llm_input", "llm_output", "tool_args", "tool_result"}

func (c *Config) validateGuardrails() error {
	seen := map[string]bool{}
	for _, g := range c.Guardrails.Checks {
		if g.Name == "" {
			return fmt.Errorf("guardrail check with empty name")
		}
		if seen[g.Name] {
			return fmt.Errorf("duplicate guardrail check %q", g.Name)
		}
		seen[g.Name] = true
		if len(g.Stages) == 0 {
			return fmt.Errorf("guardrail check %q: needs at least one stage", g.Name)
		}
		for _, st := range g.Stages {
			if !slices.Contains(guardrailStages, st) {
				return fmt.Errorf("guardrail check %q: stage must be llm_input, llm_output, tool_args or tool_result, got %q", g.Name, st)
			}
		}
		if g.Regex == "" && len(g.Contains) == 0 && g.Webhook == nil && g.Detector == "" {
			return fmt.Errorf("guardrail check %q: needs regex, contains, detector or webhook", g.Name)
		}
		if g.Detector != "" && g.Detector != "prompt_injection" {
			return fmt.Errorf("guardrail check %q: detector must be prompt_injection", g.Name)
		}
		if g.Regex != "" {
			if _, err := regexp.Compile(g.Regex); err != nil {
				return fmt.Errorf("guardrail check %q: invalid regex: %w", g.Name, err)
			}
		}
		if g.Action != "deny" && g.Action != "log" {
			return fmt.Errorf("guardrail check %q: action must be deny or log", g.Name)
		}
		if w := g.Webhook; w != nil {
			if u, err := url.Parse(w.URL); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
				return fmt.Errorf("guardrail check %q: webhook url must be an http or https URL", g.Name)
			}
			if w.OnError != "deny" && w.OnError != "allow" {
				return fmt.Errorf("guardrail check %q: webhook on_error must be deny or allow", g.Name)
			}
		}
	}
	return nil
}

func httpURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != ""
}

// validateControls checks rate limits, enforcement, alerts and export.
func (c *Config) validateControls() error {
	seen := map[string]bool{}
	for _, r := range c.RateLimits {
		switch {
		case r.Name == "":
			return fmt.Errorf("rate limit with empty name")
		case seen[r.Name]:
			return fmt.Errorf("duplicate rate limit %q", r.Name)
		case r.Scope != "agent" && r.Scope != "user":
			return fmt.Errorf("rate limit %q: scope must be agent or user", r.Name)
		case r.RequestsPerMinute < 0 || r.TokensPerMinute < 0:
			return fmt.Errorf("rate limit %q: limits must not be negative", r.Name)
		case r.RequestsPerMinute == 0 && r.TokensPerMinute == 0:
			return fmt.Errorf("rate limit %q: needs requests_per_minute or tokens_per_minute", r.Name)
		}
		seen[r.Name] = true
	}
	for _, a := range c.Enforcement.AuditOnly {
		if a != "all" && !slices.Contains(AuditAreas, a) {
			return fmt.Errorf("enforcement.audit_only must list all or %s, got %q", strings.Join(AuditAreas, ", "), a)
		}
	}
	for _, t := range c.Alerts.Thresholds {
		if t <= 0 || t > 1 {
			return fmt.Errorf("alerts.thresholds must be above 0 and at most 1, got %v", t)
		}
	}
	if w := c.Alerts.Webhook; w != nil && !httpURL(w.URL) {
		return fmt.Errorf("alerts webhook url must be an http or https URL")
	}
	if o := c.Ledger.OTLP; o != nil && !httpURL(o.Endpoint) {
		return fmt.Errorf("ledger.otlp.endpoint must be an http or https URL")
	}
	return nil
}

var headerName = regexp.MustCompile(`^[A-Za-z0-9!#$%&'*+.^_|~-]+$`)

// reservedModelHeaders are set by the gateway itself and cannot be
// configured; X-Agent-* headers are reserved too.
var reservedModelHeaders = []string{"Accept", "Authorization", "Connection", "Content-Length",
	"Content-Type", "Host", "Proxy-Authorization", "Te", "Trailer", "Transfer-Encoding", "Upgrade"}

func reservedHeader(name string) bool {
	return slices.ContainsFunc(reservedModelHeaders, func(r string) bool { return strings.EqualFold(r, name) }) ||
		strings.HasPrefix(strings.ToLower(name), "x-agent-")
}

func (m Model) validateHeaders() error {
	if h := m.APIKeyHeader; h != "" && !strings.EqualFold(h, "Authorization") {
		if !headerName.MatchString(h) || reservedHeader(h) {
			return fmt.Errorf("model %q: api_key_header %q is not a usable header name", m.Name, h)
		}
	}
	for k, v := range m.Headers {
		if !headerName.MatchString(k) || reservedHeader(k) {
			return fmt.Errorf("model %q: header %q cannot be set in headers", m.Name, k)
		}
		if m.APIKeyHeader != "" && strings.EqualFold(k, m.APIKeyHeader) {
			return fmt.Errorf("model %q: header %q carries the API key; set it with api_key_env", m.Name, k)
		}
		if strings.ContainsAny(v, "\r\n") {
			return fmt.Errorf("model %q: header %q value must be one line", m.Name, k)
		}
	}
	return nil
}

var reBedrockRegion = regexp.MustCompile(`(?:^|\.)bedrock-runtime(?:-fips)?\.([a-z]{2}(?:-[a-z]+)+-\d+)\.`)

// SigningRegion is the AWS region to sign requests to backend with.
func (m Model) SigningRegion(backend string) string {
	if m.AWSRegion != "" {
		return m.AWSRegion
	}
	u, err := url.Parse(backend)
	if err != nil {
		return ""
	}
	if r := reBedrockRegion.FindStringSubmatch(u.Hostname()); r != nil {
		return r[1]
	}
	return ""
}

func (m Model) validateAWSAuth() error {
	switch m.AWSAuth {
	case "":
		if m.AWSRegion != "" {
			return fmt.Errorf("model %q: aws_region needs aws_auth: sigv4", m.Name)
		}
		return nil
	case "sigv4":
	default:
		return fmt.Errorf("model %q: aws_auth must be sigv4", m.Name)
	}
	if m.API != "bedrock" {
		return fmt.Errorf("model %q: aws_auth needs api: bedrock", m.Name)
	}
	if m.APIKeyEnv != "" {
		return fmt.Errorf("model %q: use api_key_env or aws_auth, not both", m.Name)
	}
	if m.AWSRegion == "" {
		if m.Discovery != nil {
			return fmt.Errorf("model %q: set aws_region; it cannot be read from discovered backends", m.Name)
		}
		for _, b := range m.Backends {
			if m.SigningRegion(b) == "" {
				return fmt.Errorf("model %q: set aws_region; it cannot be read from backend %q", m.Name, b)
			}
		}
	}
	return nil
}

// FailOpen reports whether a route with the given on_state_unavailable
// setting lets calls through when shared state cannot be reached.
func (c *Config) FailOpen(route string) bool {
	if route != "" {
		return route == "open"
	}
	return c.State.OnUnavailable == "open"
}

// AnyFailOpen reports whether any route fails open, so readiness should not
// depend on shared state.
func (c *Config) AnyFailOpen() bool {
	if c.State.OnUnavailable == "open" {
		return true
	}
	for _, m := range c.Models {
		if m.OnStateUnavailable == "open" {
			return true
		}
	}
	for _, m := range c.MCPServers {
		if m.OnStateUnavailable == "open" {
			return true
		}
	}
	for _, sv := range c.Services {
		if sv.OnStateUnavailable == "open" {
			return true
		}
	}
	return false
}

func validFailureMode(v string) bool { return v == "" || v == "open" || v == "closed" }

func (c *Config) validateFailureModes() error {
	if !validFailureMode(c.State.OnUnavailable) {
		return fmt.Errorf("state.on_unavailable must be open or closed")
	}
	for _, m := range c.Models {
		if !validFailureMode(m.OnStateUnavailable) {
			return fmt.Errorf("model %q: on_state_unavailable must be open or closed", m.Name)
		}
	}
	for _, m := range c.MCPServers {
		if !validFailureMode(m.OnStateUnavailable) {
			return fmt.Errorf("mcp server %q: on_state_unavailable must be open or closed", m.Name)
		}
	}
	for _, sv := range c.Services {
		if !validFailureMode(sv.OnStateUnavailable) {
			return fmt.Errorf("service %q: on_state_unavailable must be open or closed", sv.Name)
		}
	}
	return nil
}
