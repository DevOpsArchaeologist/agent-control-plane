# Feature comparison

What agentgw does next to the products it is compared with most often.
Product columns come from each vendor's public documentation, checked in
November 2026. "Partial" means the feature exists in a narrower form. Check
a vendor's current docs before quoting a cell outside the team.

Products: **LiteLLM**, **Kong** AI Gateway, **Portkey** (now part of Palo
Alto Networks Prisma AIRS), **agentgateway** (Linux Foundation), **AWS**
Bedrock AgentCore Gateway and Policy, **Google** Apigee and Agent Gateway,
**Azure** API Management AI gateway, **Databricks** Unity AI Gateway,
**TrueFoundry**, **Cloudflare** AI Gateway, and **TokenOps** (in-process
SDK). These are the gateways with the strongest public evidence of
large-enterprise use in November 2026.

## Where agentgw leads

| Capability | agentgw | Others |
|---|---|---|
| Budget per task (run) across models, tools and agents, enforced in the network path | Yes | LiteLLM caps a session's model spend; TokenOps caps a run inside one process; Google lists shared budgets as coming soon |
| Loop detection: repeats, A-B cycles, failure streaks | Yes | TokenOps steers and halts repeats in process; not documented elsewhere |
| MCP tool pinning: block a tool whose definition changes | Yes | Not documented by any of them |
| Single-use human approval for risky tools, idempotent replay of side effects | Yes | Approvals in some (TrueFoundry); replay not documented |
| Peer agents join the caller's run and share its budget | Yes | A2A proxies exist (agentgateway, Kong, LiteLLM) without a shared run |
| Context-window overflow: summarize, fall back, or trim; the task continues | Yes | LiteLLM has context-window fallbacks |

## At parity

| Capability | agentgw | Who else |
|---|---|---|
| Shared run, quota and rate limit state across replicas | Yes, Redis-backed; Redis availability and HA depend on deployment | agentgateway; hosted products |
| Quotas per agent or per user: requests, tokens, dollars per minute, hour, day or month | Yes | LiteLLM, Kong, Portkey, Azure APIM, Agent Router, agentgateway |
| OpenAI-compatible model routing with fallback models | Yes | All |
| Retries with exponential backoff, honoring `Retry-After` | Yes, inside one run step | Portkey, LiteLLM, Kong |
| Weighted load balancing, canary and A/B routing between models | Yes; each run stays on one target | Portkey, LiteLLM, Cloudflare |
| Guardrail checks (regex, phrases, external guardrail service), deny or log | Yes, on prompts, model output, MCP tool arguments and tool results | Portkey, Kong, LiteLLM, agentgateway, Azure, Cloudflare |
| Exact-match response cache | Yes; cache hits still count toward loop detection | Portkey, LiteLLM, Kong, Azure |
| Rate limits per minute on requests and tokens (token bucket) | Yes, per agent or per user | All ten in our survey |
| Audit-only (shadow) mode for policies | Yes, per area: policy, tool pinning, quotas, rate limits, guardrails | AgentCore, agentgateway, LiteLLM, TrueFoundry, Kong, Apigee, Databricks, Portkey |
| Budget alerts at thresholds | Yes: run budgets and quotas, to the ledger and a webhook | Kong, TrueFoundry, LiteLLM, Databricks |
| Built-in prompt-injection detection | Heuristic detector; model-based detectors plug in through the webhook check | LiteLLM, Azure, AgentCore, Cloudflare, Apigee, Databricks, TrueFoundry |
| MCP proxy with per-agent tool allow, deny and filtered `tools/list` | Yes | agentgateway, Kong, Portkey, LiteLLM, AWS, Google |
| A2A proxy | Yes | agentgateway, Kong, LiteLLM, Agent Router, Azure APIM |
| Agent and user identity: OIDC/JWT, Kubernetes service accounts, Cognito | Yes | All, in different forms |
| Cost per call, agent and run; Prometheus metrics | Yes | All |
| Append-only audit ledger | Yes, exported as OTLP logs to any collector or SIEM | All (export formats vary) |
| OpenTelemetry GenAI traces | Yes: a span per model, tool, service and agent call, in the caller's trace | LiteLLM, Kong, TrueFoundry, Portkey, agentgateway, Cloudflare |
| Kubernetes-native: signed Helm chart, NetworkPolicy, readiness | Yes | agentgateway, Agent Router, Kong |

agentgw also reports per-replica in-flight model requests and distinct
verified users by model and backend host, with model-level user counts
deduplicated across backends within each replica. This is visibility into
current gateway traffic, not GPU-memory telemetry, a capacity estimate, or
load-aware inference scheduling. Model-level user gauges cannot be summed
across replicas to get a cluster-wide distinct-user count. A deployment that
uses llm-d can configure its OpenAI-compatible service as agentgw's model
backend, leaving GPU and KV-cache scheduling to llm-d.

## Behind, and planned

| Capability | agentgw today | Who has it | Plan |
|---|---|---|---|
| Act as the user on SaaS and data tools (OAuth on-behalf-of, token exchange, credential vault) | No | agentgateway, Kong, AWS, Portkey, LiteLLM | Entra on-behalf-of and RFC 8693 |
| Policy language (Cedar, CEL, OPA) | YAML allow-lists | AWS (Cedar), agentgateway (CEL, OPA) | Cedar |
| Inference-pool and KV-cache-aware routing | Run-pinned pods | Agent Router, agentgateway, Kong | Gateway API Inference Extension |
| MCP registry and virtual MCP servers | Config lists | Kong, Portkey, Google, IBM ContextForge, agentgateway | Later |
| Admin console | API only | All ten | Later |
| Translation between provider APIs (Anthropic, Bedrock, Gemini) | Native Anthropic Messages and Bedrock Converse APIs with prompt caching, Bedrock signed with IAM roles; others through their OpenAI-compatible endpoints (see docs/model-providers.md) | 9 of 10 | Gemini native |
| Gateway-issued scoped keys (virtual keys) | Keys from config | LiteLLM, Kong, Azure, Apigee, TrueFoundry, Portkey, agentgateway | After shared state, so keys survive restarts |
| Team and tenant hierarchy with budgets at each level | Agent ID globs | LiteLLM, Azure, Databricks, TrueFoundry, Portkey | Later |

## Not planned for now

| Capability | Who has it | Why not |
|---|---|---|
| Semantic caching | Kong, Azure, Portkey, LiteLLM | A near match can return the wrong answer to an agent that acts on it. agentgw caches exact matches only. |
| Built-in partner guardrail catalog | Portkey | The webhook check connects any guardrail service, such as NVIDIA NeMo Guardrails. |
| Prompt templates and versioning | Kong, Portkey | Belongs in the application. |
| Batch APIs, data-residency routing | Portkey, LiteLLM | Not needed for self-hosted models in one account. |
