// Package config loads and validates the gateway configuration.
package config

import (
	"fmt"
	"os"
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
	Auth          AuthConfig   `yaml:"auth"`
	Ledger        LedgerConfig `yaml:"ledger"`
	Defaults      Limits       `yaml:"defaults"`
	Loop          LoopConfig   `yaml:"loop_detection"`
	Guardrails    Guardrails   `yaml:"guardrails"`
	RunIdleTTL    Duration     `yaml:"run_idle_ttl"`
	Agents        []Agent      `yaml:"agents"`
	Models        []Model      `yaml:"models"`
	MCPServers    []MCPServer  `yaml:"mcp_servers"`
	A2APeers      []A2APeer    `yaml:"a2a_peers"`
}

// AuthConfig controls how agents authenticate to the gateway.
type AuthConfig struct {
	// Mode is "api_key" (agents present Bearer keys) or "header" (trust
	// X-Agent-ID from an authenticating ingress; for dev or mesh setups).
	Mode string `yaml:"mode"`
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
	AllowedModels []string   `yaml:"allowed_models"`
	Tools         ToolPolicy `yaml:"tools"`
	A2APeers      []string   `yaml:"a2a_peers"`
	Limits        *Limits    `yaml:"limits"`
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
	// (default) tries the next model; "trim" first drops the oldest turns.
	ContextOverflow string  `yaml:"context_overflow"`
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
	for i := range c.MCPServers {
		if c.MCPServers[i].Timeout.Duration == 0 {
			c.MCPServers[i].Timeout.Duration = 2 * time.Minute
		}
	}
}

func (c *Config) validate() error {
	if c.Auth.Mode != "api_key" && c.Auth.Mode != "header" {
		return fmt.Errorf("auth.mode must be api_key or header, got %q", c.Auth.Mode)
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
		if m.ContextOverflow != "fallback" && m.ContextOverflow != "trim" {
			return fmt.Errorf("model %q: context_overflow must be fallback or trim", m.Name)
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
	}
	for _, s := range c.MCPServers {
		if s.Name == "" || s.URL == "" {
			return fmt.Errorf("mcp server needs name and url")
		}
		if seen["mcp:"+s.Name] {
			return fmt.Errorf("duplicate mcp server %q", s.Name)
		}
		seen["mcp:"+s.Name] = true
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
