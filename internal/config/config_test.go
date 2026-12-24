// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0

package config

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

func TestDefaultsAndMerge(t *testing.T) {
	c, err := Parse([]byte(`
auth: {mode: header}
defaults: {max_steps: 10, max_cost_usd: 1}
agents:
  - id: a
    limits: {max_cost_usd: 5, max_duration: 2m}
models:
  - name: m
    backends: [http://x/v1]
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.AdminListen != "127.0.0.1:9090" || !c.Loop.On() || c.Loop.Action != "halt" {
		t.Fatalf("defaults: %+v %+v", c.AdminListen, c.Loop)
	}
	if c.Models[0].Affinity != "run" || c.Models[0].Timeout.Duration != 5*time.Minute {
		t.Fatalf("model defaults: %+v", c.Models[0])
	}
	l := c.LimitsFor("a")
	if l.MaxSteps != 10 || l.MaxCostUSD != 5 || l.MaxDuration.Duration != 2*time.Minute {
		t.Fatalf("merge: %+v", l)
	}
}

func TestValidation(t *testing.T) {
	cases := map[string]string{
		"api_key_env required":                        `agents: [{id: a}]`,
		"needs backends":                              `{auth: {mode: header}, models: [{name: m}]}`,
		"not a configured":                            `{auth: {mode: header}, models: [{name: m, backends: [x], fallback: nope}]}`,
		"duplicate agent":                             `{auth: {mode: header}, agents: [{id: a}, {id: a}]}`,
		"invalid duration":                            `{auth: {mode: header}, run_idle_ttl: soon}`,
		"run_idle_ttl must be positive":               `{auth: {mode: header}, run_idle_ttl: -1m}`,
		"agent_registry.tenant_id must be a valid":    `{auth: {mode: header}, agent_registry: {database_url_env: DB_URL, tenant_id: "bad tenant"}}`,
		"agent_registry.database_url_env is required": `{auth: {mode: header}, agent_registry: {tenant_id: tenant-a}}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestAgentRegistryRequiresTenant(t *testing.T) {
	_, err := Parse([]byte(`{auth: {mode: header}, agent_registry: {database_url_env: DB_URL}}`))
	if err == nil || !strings.Contains(err.Error(), "agent_registry.tenant_id must be a valid") {
		t.Fatalf("missing registry tenant should fail validation, got %v", err)
	}
}

func TestAgentRegistryConfig(t *testing.T) {
	c, err := Parse([]byte(`
auth: {mode: header}
agent_registry:
  database_url_env: AGENTGW_REGISTRY_DATABASE_URL
  tenant_id: tenant-a
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.AgentRegistry.DatabaseURLEnv != "AGENTGW_REGISTRY_DATABASE_URL" || c.AgentRegistry.TenantID != "tenant-a" {
		t.Fatalf("registry config: %+v", c.AgentRegistry)
	}
}

func TestExampleConfigIsValid(t *testing.T) {
	c, err := Load("../../examples/agentgw.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Agents) == 0 || len(c.Models) == 0 {
		t.Fatal("example config should define agents and models")
	}
}

const jwtBase = `
auth:
  mode: jwt
  jwt:
    issuers:
      - issuer: https://oidc.eks.us-east-1.amazonaws.com/id/EXAMPLE
        audiences: [agentgw]
agents:
  - id: support
    jwt_subject: system:serviceaccount:agents:support
`

func TestJWTConfigDefaults(t *testing.T) {
	c, err := Parse([]byte(jwtBase + `
user_auth:
  issuers:
    - issuer: https://login.example.com
      audiences: [api://agents]
`))
	if err != nil {
		t.Fatal(err)
	}
	if c.Auth.JWT.Claim != "sub" || c.UserAuth.Claim != "sub" || c.UserAuth.Header != "X-Agent-User-Token" {
		t.Fatalf("defaults: claim=%q userClaim=%q header=%q", c.Auth.JWT.Claim, c.UserAuth.Claim, c.UserAuth.Header)
	}
	if _, ok := c.AgentBySubject("system:serviceaccount:agents:support"); !ok {
		t.Fatal("agent lookup by jwt_subject failed")
	}
}

func TestJWTConfigValidation(t *testing.T) {
	cases := map[string]string{
		"auth.jwt.issuers is required": `{auth: {mode: jwt}, agents: [{id: a, jwt_subject: s}]}`,
		"must use https": `{auth: {mode: jwt, jwt: {issuers: [{issuer: "http://idp.example", audiences: [x]}]}},
			agents: [{id: a, jwt_subject: s}]}`,
		"audiences": `{auth: {mode: jwt, jwt: {issuers: [{issuer: "https://idp.example"}]}},
			agents: [{id: a, jwt_subject: s}]}`,
		"algorithm HS256 is not allowed": `{auth: {mode: jwt, jwt: {issuers: [{issuer: "https://idp.example", audiences: [x], algorithms: [HS256]}]}},
			agents: [{id: a, jwt_subject: s}]}`,
		"jwt_subject is required": `{auth: {mode: jwt, jwt: {issuers: [{issuer: "https://idp.example", audiences: [x]}]}},
			agents: [{id: a}]}`,
		"duplicate jwt_subject": `{auth: {mode: jwt, jwt: {issuers: [{issuer: "https://idp.example", audiences: [x]}]}},
			agents: [{id: a, jwt_subject: s}, {id: b, jwt_subject: s}]}`,
		"user_auth.required needs at least one issuer": `{auth: {mode: header}, user_auth: {required: true}}`,
		"user_auth.issuers[0]: issuer must use https":  `{auth: {mode: header}, user_auth: {issuers: [{issuer: "http://login.example", audiences: [x]}]}}`,
		"auth.mode must be":                            `{auth: {mode: magic}}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestJWTLoopbackIssuerAllowedOverHTTP(t *testing.T) {
	y := `{auth: {mode: jwt, jwt: {issuers: [{issuer: "http://127.0.0.1:5556", audiences: [x]}]}}, agents: [{id: a, jwt_subject: s}]}`
	if _, err := Parse([]byte(y)); err != nil {
		t.Fatalf("loopback issuer should be allowed for local testing: %v", err)
	}
}

// The gateway configuration inside the EKS Helm values example must be valid.
func TestEKSExampleValuesAreValid(t *testing.T) {
	b, err := os.ReadFile("../../examples/eks-values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Config map[string]any `yaml:"config"`
	}
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	cfgYAML, _ := yaml.Marshal(values.Config)
	c, err := Parse(cfgYAML)
	if err != nil {
		t.Fatalf("config in eks-values.yaml: %v", err)
	}
	if c.Auth.Mode != "jwt" || !c.UserAuth.Required {
		t.Fatalf("EKS example should use service-account tokens and require user tokens: %+v", c.Auth)
	}
}

func TestServicesConfig(t *testing.T) {
	c, err := Parse([]byte(`
auth: {mode: header}
agents: [{id: a, allowed_services: [ocr]}]
services:
  - name: ocr
    backends: ["http://nemotron-ocr:8000/"]
    paths: [/v1/ocr, /v1/infer]
    price_per_call: 0.0005
`))
	if err != nil {
		t.Fatal(err)
	}
	s, ok := c.Service("ocr")
	if !ok || s.Affinity != "none" || s.Timeout.Duration != 2*time.Minute || s.PricePerCall != 0.0005 {
		t.Fatalf("service defaults: %+v %v", s, ok)
	}
	if a, _ := c.Agent("a"); len(a.AllowedServices) != 1 {
		t.Fatalf("allowed_services not parsed: %+v", a)
	}
}

func TestServicesValidation(t *testing.T) {
	cases := map[string]string{
		"needs backends or discovery": `{auth: {mode: header}, services: [{name: ocr, paths: [/v1/ocr]}]}`,
		"paths must list":             `{auth: {mode: header}, services: [{name: ocr, backends: [x]}]}`,
		"must start with /":           `{auth: {mode: header}, services: [{name: ocr, backends: [x], paths: [v1/ocr]}]}`,
		"duplicate service":           `{auth: {mode: header}, services: [{name: s, backends: [x], paths: [/a]}, {name: s, backends: [x], paths: [/a]}]}`,
		"price_per_call":              `{auth: {mode: header}, services: [{name: s, backends: [x], paths: [/a], price_per_call: -1}]}`,
		"service with empty name":     `{auth: {mode: header}, services: [{backends: [x], paths: [/a]}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestToolPinningConfig(t *testing.T) {
	c, err := Parse([]byte(`{auth: {mode: header}, mcp_servers: [
		{name: a, url: "http://a"},
		{name: b, url: "http://b", tool_pinning: {mode: strict, pins: {send_email: "sha256:` + strings.Repeat("ab", 32) + `"}}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if got := c.MCPServers[0].ToolPinning.Mode; got != "trust_on_first_use" {
		t.Fatalf("default tool_pinning.mode = %q, want trust_on_first_use", got)
	}
	if got := c.MCPServers[1].ToolPinning.Pins["send_email"]; !strings.HasPrefix(got, "sha256:") {
		t.Fatalf("pins not parsed: %q", got)
	}
}

func TestToolPinningValidation(t *testing.T) {
	cases := map[string]string{
		"tool_pinning.mode": `{auth: {mode: header}, mcp_servers: [{name: a, url: "http://a", tool_pinning: {mode: sometimes}}]}`,
		"strict needs pins": `{auth: {mode: header}, mcp_servers: [{name: a, url: "http://a", tool_pinning: {mode: strict}}]}`,
		"sha256:<64 hex>":   `{auth: {mode: header}, mcp_servers: [{name: a, url: "http://a", tool_pinning: {mode: strict, pins: {t: "md5:abc"}}}]}`,
		"pins are ignored":  `{auth: {mode: header}, mcp_servers: [{name: a, url: "http://a", tool_pinning: {mode: "off", pins: {t: "sha256:` + strings.Repeat("ab", 32) + `"}}}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestSummarizeConfig(t *testing.T) {
	ok := `{auth: {mode: header}, models: [
		{name: main, backends: [x], context_overflow: summarize, summarizer: small},
		{name: small, backends: [y]}]}`
	if _, err := Parse([]byte(ok)); err != nil {
		t.Fatalf("valid summarize config rejected: %v", err)
	}
	cases := map[string]string{
		"summarizer is required": `{auth: {mode: header}, models: [{name: main, backends: [x], context_overflow: summarize}]}`,
		"summarizer \"nope\" is not a configured model": `{auth: {mode: header}, models: [
			{name: main, backends: [x], context_overflow: summarize, summarizer: nope}]}`,
		"summarizer cannot be the model itself": `{auth: {mode: header}, models: [
			{name: main, backends: [x], context_overflow: summarize, summarizer: main}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestAudienceClaimValidation(t *testing.T) {
	base := `{auth: {mode: jwt, jwt: {issuers: [{issuer: "https://cognito-idp.ca-central-1.amazonaws.com/pool", audiences: [client-1], audience_claim: %s}]}},
		agents: [{id: a, jwt_subject: client-1}]}`
	if _, err := Parse([]byte(fmt.Sprintf(base, "client_id"))); err != nil {
		t.Fatalf("client_id audience claim rejected: %v", err)
	}
	if _, err := Parse([]byte(fmt.Sprintf(base, "azp"))); err == nil || !strings.Contains(err.Error(), "audience_claim must be aud or client_id") {
		t.Fatalf("unsupported audience claim: got %v", err)
	}
}

// The gateway configuration inside the NVIDIA NIM example must be valid.
func TestNIMExampleValuesAreValid(t *testing.T) {
	b, err := os.ReadFile("../../examples/nvidia-nim-values.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Config map[string]any `yaml:"config"`
	}
	if err := yaml.Unmarshal(b, &values); err != nil {
		t.Fatal(err)
	}
	cfgYAML, _ := yaml.Marshal(values.Config)
	c, err := Parse(cfgYAML)
	if err != nil {
		t.Fatalf("config in nvidia-nim-values.yaml: %v", err)
	}
	if len(c.Services) != 5 || c.Auth.JWT.Issuers[1].AudienceClaim != "client_id" {
		t.Fatalf("example should define 5 NIM services and a Cognito issuer: %d services", len(c.Services))
	}
}

func TestQuotasConfig(t *testing.T) {
	c, err := Parse([]byte(`{auth: {mode: header}, quotas: [
		{name: support-daily, scope: agent, period: day, agents: ["support-*"], max_cost_usd: 25},
		{name: per-user-rpm, scope: user, period: minute, max_requests: 60}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(c.Quotas) != 2 || c.Quotas[0].MaxCostUSD != 25 || c.Quotas[1].MaxRequests != 60 || c.Quotas[1].Scope != "user" {
		t.Fatalf("quotas not parsed: %+v", c.Quotas)
	}
}

func TestQuotasValidation(t *testing.T) {
	cases := map[string]string{
		"quota with empty name":                     `{auth: {mode: header}, quotas: [{scope: agent, period: day, max_requests: 1}]}`,
		"duplicate quota":                           `{auth: {mode: header}, quotas: [{name: q, scope: agent, period: day, max_requests: 1}, {name: q, scope: agent, period: day, max_requests: 1}]}`,
		"scope must be agent or user":               `{auth: {mode: header}, quotas: [{name: q, scope: team, period: day, max_requests: 1}]}`,
		"period must be minute, hour, day or month": `{auth: {mode: header}, quotas: [{name: q, scope: agent, period: week, max_requests: 1}]}`,
		"needs at least one of max_requests":        `{auth: {mode: header}, quotas: [{name: q, scope: agent, period: day}]}`,
		"limits must not be negative":               `{auth: {mode: header}, quotas: [{name: q, scope: agent, period: day, max_cost_usd: -1}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

const twoModels = `{auth: {mode: header}, models: [
  {name: big, backends: ["http://big/v1"]},
  {name: small, backends: ["http://small/v1"]}`

func TestRoutingRetryCacheConfig(t *testing.T) {
	c, err := Parse([]byte(twoModels + `,
  {name: planner, targets: [{model: big, weight: 90}, {model: small, weight: 10}]},
  {name: cached, backends: ["http://c/v1"], retry: {attempts: 2}, cache: {}}],
  services: [{name: ocr, backends: ["http://o"], paths: ["/v1/ocr"], retry: {attempts: 1, on_status: [503]}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	planner, _ := c.Model("planner")
	cached, _ := c.Model("cached")
	if !planner.Routed() || planner.Targets[1].Weight != 10 {
		t.Fatalf("targets not parsed: %+v", planner)
	}
	if r := cached.Retry; r.Attempts != 2 || r.Backoff.Duration != 250*time.Millisecond || r.MaxBackoff.Duration != 5*time.Second {
		t.Fatalf("retry defaults: %+v", r)
	}
	if cached.Cache.TTL.Duration != 10*time.Minute || cached.Cache.MaxEntries != 1000 {
		t.Fatalf("cache defaults: %+v", cached.Cache)
	}
	if c.Services[0].Retry.OnStatus[0] != 503 {
		t.Fatalf("service retry: %+v", c.Services[0].Retry)
	}
}

func TestRoutingRetryCacheValidation(t *testing.T) {
	cases := map[string]string{
		"has no backends or discovery":         `, {name: r, backends: ["http://x"], targets: [{model: big, weight: 1}]}]}`,
		`target "nope" is not a configured`:    `, {name: r, targets: [{model: nope, weight: 1}]}]}`,
		"has targets of its own":               `, {name: r, targets: [{model: big, weight: 1}]}, {name: r2, targets: [{model: r, weight: 1}]}]}`,
		"is listed twice":                      `, {name: r, targets: [{model: big, weight: 1}, {model: big, weight: 2}]}]}`,
		"weight must not be negative":          `, {name: r, targets: [{model: big, weight: -1}, {model: small, weight: 5}]}]}`,
		"must add up to more than 0":           `, {name: r, targets: [{model: big, weight: 0}]}]}`,
		"name one of its targets instead":      `, {name: r, targets: [{model: big, weight: 1}]}, {name: x, backends: ["http://x"], fallback: r}]}`,
		"retry.attempts must be between":       `, {name: x, backends: ["http://x"], retry: {attempts: 11}}]}`,
		"retry.max_backoff must be at least":   `, {name: x, backends: ["http://x"], retry: {attempts: 1, backoff: 2s, max_backoff: 1s}}]}`,
		"retry.on_status must list 4xx or 5xx": `, {name: x, backends: ["http://x"], retry: {attempts: 1, on_status: [200]}}]}`,
		"cache ttl and max_entries":            `, {name: x, backends: ["http://x"], cache: {max_entries: -1}}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(twoModels + y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestGuardrailChecksConfig(t *testing.T) {
	c, err := Parse([]byte(`{auth: {mode: header}, guardrails: {checks: [
		{name: secrets, stages: [llm_input, tool_args], regex: "(?i)api[_-]?key"},
		{name: nemo, stages: [llm_output], webhook: {url: "http://nemo:8000/check"}, action: log}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	g := c.Guardrails.Checks
	if g[0].Action != "deny" || g[1].Webhook.Timeout.Duration != 2*time.Second || g[1].Webhook.OnError != "deny" {
		t.Fatalf("guardrail defaults: %+v %+v", g[0], g[1].Webhook)
	}
}

func TestGuardrailChecksValidation(t *testing.T) {
	cases := map[string]string{
		"guardrail check with empty name":    `[{stages: [llm_input], regex: x}]`,
		"duplicate guardrail check":          `[{name: a, stages: [llm_input], regex: x}, {name: a, stages: [llm_input], regex: y}]`,
		"needs at least one stage":           `[{name: a, regex: x}]`,
		"stage must be llm_input":            `[{name: a, stages: [prompt], regex: x}]`,
		"needs regex, contains, detector or": `[{name: a, stages: [llm_input]}]`,
		"invalid regex":                      `[{name: a, stages: [llm_input], regex: "("}]`,
		"action must be deny or log":         `[{name: a, stages: [llm_input], regex: x, action: block}]`,
		"webhook url must be an http":        `[{name: a, stages: [llm_input], webhook: {url: "ftp://x"}}]`,
		"webhook on_error must be deny or a": `[{name: a, stages: [llm_input], webhook: {url: "http://x", on_error: retry}}]`,
	}
	for want, checks := range cases {
		if _, err := Parse([]byte(`{auth: {mode: header}, guardrails: {checks: ` + checks + `}}`)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestEnterpriseControlsConfig(t *testing.T) {
	c, err := Parse([]byte(`{auth: {mode: header},
		rate_limits: [{name: agent-rpm, scope: agent, requests_per_minute: 60, tokens_per_minute: 100000}],
		enforcement: {audit_only: [policy, guardrails]},
		alerts: {thresholds: [0.8, 0.5, 1], webhook: {url: "https://hooks.example.com/agentgw"}},
		ledger: {otlp: {endpoint: "http://otel-collector:4318"}},
		guardrails: {checks: [{name: injection, stages: [llm_input, tool_result], detector: prompt_injection}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	if c.RateLimits[0].TokensPerMinute != 100000 || !c.Enforcement.Audits("policy") || c.Enforcement.Audits("quotas") {
		t.Fatalf("rate limits or enforcement: %+v %+v", c.RateLimits, c.Enforcement)
	}
	if got := c.Alerts.Thresholds; len(got) != 3 || got[0] != 0.5 || got[2] != 1 || c.Alerts.Webhook.Timeout.Duration != 5*time.Second {
		t.Fatalf("alerts must be sorted with defaults: %+v", c.Alerts)
	}
	o := c.Ledger.OTLP
	if !o.LogsOn() || !o.TracesOn() || o.FlushInterval.Duration != 2*time.Second || o.Timeout.Duration != 10*time.Second {
		t.Fatalf("otlp defaults: %+v", o)
	}
	all, _ := Parse([]byte(`{auth: {mode: header}, enforcement: {audit_only: [all]}}`))
	if !all.Enforcement.Audits("tool_pinning") || !all.Enforcement.Audits("rate_limits") {
		t.Fatal("all must cover every area")
	}
}

func TestEnterpriseControlsValidation(t *testing.T) {
	cases := map[string]string{
		"rate limit with empty name":                  `rate_limits: [{scope: agent, requests_per_minute: 1}]`,
		"duplicate rate limit":                        `rate_limits: [{name: r, scope: agent, requests_per_minute: 1}, {name: r, scope: agent, requests_per_minute: 1}]`,
		`rate limit "r": scope must be agent or user`: `rate_limits: [{name: r, scope: team, requests_per_minute: 1}]`,
		"needs requests_per_minute or tokens":         `rate_limits: [{name: r, scope: agent}]`,
		`rate limit "r": limits must not be negative`: `rate_limits: [{name: r, scope: agent, requests_per_minute: -1, tokens_per_minute: 5}]`,
		"audit_only must list":                        `enforcement: {audit_only: [budgets]}`,
		"thresholds must be above 0 and at most 1":    `alerts: {thresholds: [1.5]}`,
		"alerts webhook url":                          `alerts: {webhook: {url: "ftp://x"}}`,
		"ledger.otlp.endpoint must be":                `ledger: {otlp: {endpoint: "otel:4318"}}`,
		"detector must be prompt_injection":           `guardrails: {checks: [{name: a, stages: [llm_input], detector: magic}]}`,
	}

	for want, y := range cases {
		if _, err := Parse([]byte("{auth: {mode: header}, " + y + "}")); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestRedisStateConfigRequiresURLFromEnvironment(t *testing.T) {
	cfg, err := Parse([]byte("auth: {mode: header}\nstate:\n  redis:\n    url_env: AGENTGW_REDIS_URL\n"))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.State.Redis == nil || cfg.State.Redis.URLEnv != "AGENTGW_REDIS_URL" {
		t.Fatalf("Redis configuration not loaded: %+v", cfg.State)
	}
	if _, err := Parse([]byte("auth: {mode: header}\nstate:\n  redis: {}\n")); err == nil {
		t.Fatal("Redis configuration without url_env must be rejected")
	}
}

func TestModelHeadersConfig(t *testing.T) {
	c, err := Parse([]byte(twoModels + `, {name: azure, backends: ["https://r.openai.azure.com/openai/v1/"], api_key_env: AZ, api_key_header: api-key, headers: {x-ms-client-request-id: agentgw}}]}`))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Models[len(c.Models)-1]
	if m.APIKeyHeader != "api-key" || m.Headers["x-ms-client-request-id"] != "agentgw" {
		t.Fatalf("model headers: %+v", m)
	}
	if _, err := Parse([]byte(twoModels + `, {name: x, backends: ["http://x"], api_key_header: Authorization}]}`)); err != nil {
		t.Fatalf("Authorization is the default key header: %v", err)
	}
}

func TestModelHeadersValidation(t *testing.T) {
	cases := map[string]string{
		`header "Authorization" cannot be set`: `, {name: x, backends: ["http://x"], headers: {Authorization: "Bearer k"}}]}`,
		`header "X-Agent-User" cannot be set`:  `, {name: x, backends: ["http://x"], headers: {X-Agent-User: alice}}]}`,
		`header "content-type" cannot be set`:  `, {name: x, backends: ["http://x"], headers: {content-type: text/plain}}]}`,
		`header "bad name" cannot be set`:      `, {name: x, backends: ["http://x"], headers: {"bad name": v}}]}`,
		"value must be one line":               `, {name: x, backends: ["http://x"], headers: {x-a: "one\ntwo"}}]}`,
		`api_key_header "x-agent-id" is not`:   `, {name: x, backends: ["http://x"], api_key_header: x-agent-id}]}`,
		`api_key_header "a b" is not`:          `, {name: x, backends: ["http://x"], api_key_header: "a b"}]}`,
		`header "API-Key" carries the API key`: `, {name: x, backends: ["http://x"], api_key_header: api-key, headers: {API-Key: k}}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(twoModels + y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestModelAPIValidation(t *testing.T) {
	for _, api := range []string{"openai", "anthropic", "bedrock"} {
		cache := ""
		if api != "openai" {
			cache = ", prompt_cache: true"
		}
		if _, err := Parse([]byte(twoModels + `, {name: x, backends: ["http://x"], api: ` + api + cache + `}]}`)); err != nil {
			t.Errorf("api %s: %v", api, err)
		}
	}
	cases := map[string]string{
		"api must be openai, anthropic or bedrock": `, {name: x, backends: ["http://x"], api: gemini}]}`,
		"prompt_cache needs api":                   `, {name: x, backends: ["http://x"], prompt_cache: true}]}`,
		"cache prices must not be negative":        `, {name: x, backends: ["http://x"], api: bedrock, price_cache_read_per_m: -1}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(twoModels + y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestAWSAuthConfig(t *testing.T) {
	c, err := Parse([]byte(twoModels + `, {name: b, api: bedrock, aws_auth: sigv4, backends: ["https://bedrock-runtime.eu-west-1.amazonaws.com"]}]}`))
	if err != nil {
		t.Fatal(err)
	}
	m := c.Models[len(c.Models)-1]
	for backend, want := range map[string]string{
		"https://bedrock-runtime.us-east-1.amazonaws.com":                          "us-east-1",
		"https://bedrock-runtime-fips.us-gov-west-1.amazonaws.com":                 "us-gov-west-1",
		"https://vpce-0abc-xyz.bedrock-runtime.ap-southeast-2.vpce.amazonaws.com/": "ap-southeast-2",
		"http://127.0.0.1:8080": "",
	} {
		if got := m.SigningRegion(backend); got != want {
			t.Errorf("SigningRegion(%q) = %q, want %q", backend, got, want)
		}
	}
	m.AWSRegion = "eu-central-1"
	if m.SigningRegion("http://127.0.0.1") != "eu-central-1" {
		t.Error("aws_region wins")
	}
}

func TestAWSAuthValidation(t *testing.T) {
	cases := map[string]string{
		"aws_auth must be sigv4":            `, {name: x, api: bedrock, backends: ["http://x"], aws_auth: iam}]}`,
		"aws_auth needs api: bedrock":       `, {name: x, backends: ["http://x"], aws_auth: sigv4, aws_region: us-east-1}]}`,
		"use api_key_env or aws_auth":       `, {name: x, api: bedrock, backends: ["http://x"], aws_auth: sigv4, aws_region: us-east-1, api_key_env: K}]}`,
		`cannot be read from backend "http`: `, {name: x, api: bedrock, backends: ["http://x"], aws_auth: sigv4}]}`,
		"aws_region needs aws_auth":         `, {name: x, api: bedrock, backends: ["http://x"], aws_region: us-east-1}]}`,
	}
	for want, y := range cases {
		if _, err := Parse([]byte(twoModels + y)); err == nil || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: got %v", want, err)
		}
	}
}

func TestAuthorizationRequiresTenantAndApplication(t *testing.T) {
	policy := `package agentgw.authz
import rego.v1
default allow := false
`
	if _, err := Parse([]byte(`auth: {mode: header}
agents: [{id: reader}]
authorization:
  policy: |
` + indent(policy, "    "))); err == nil || !strings.Contains(err.Error(), "tenant_id and application_id are required") {
		t.Fatalf("authorization policy without trusted agent context: %v", err)
	}

	cfg, err := Parse([]byte(`auth: {mode: header}
agents: [{id: reader, tenant_id: tenant-a, application_id: app-a}]
authorization:
  policy: |
` + indent(policy, "    ")))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Authorization.Policy == "" || cfg.Agents[0].TenantID != "tenant-a" {
		t.Fatalf("authorization context was not parsed: %+v", cfg.Authorization)
	}

	if _, err := Parse([]byte(`auth: {mode: header}
agents: [{id: reader}]
authorization:
  policy: "   "
`)); err == nil || !strings.Contains(err.Error(), "authorization.policy must not be blank") {
		t.Fatalf("blank authorization policy: %v", err)
	}
}

func indent(s, prefix string) string {
	return prefix + strings.ReplaceAll(strings.TrimSuffix(s, "\n"), "\n", "\n"+prefix) + "\n"
}
