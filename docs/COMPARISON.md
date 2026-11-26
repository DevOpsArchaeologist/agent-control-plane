# Feature comparison

What agentgw does next to the products it is compared with most often.
Product columns come from each vendor's public documentation, checked in
November 2026. "Partial" means the feature exists in a narrower form. Check
a vendor's current docs before quoting a cell outside the team.

Products: **LiteLLM**, **Kong** AI Gateway, **Portkey** (Prisma AIRS),
**agentgateway** (Linux Foundation), **AWS** Bedrock AgentCore Gateway and
Policy, **Google** Agent Gateway, **TokenOps** (in-process SDK).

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
| Quotas per agent or per user: requests, tokens, dollars per minute, hour, day or month | Yes | LiteLLM, Kong, Portkey, Azure APIM, Agent Router, agentgateway |
| OpenAI-compatible model routing with fallback models | Yes | All |
| Retries with exponential backoff, honoring `Retry-After` | Yes, inside one run step | Portkey, LiteLLM, Kong |
| Weighted load balancing, canary and A/B routing between models | Yes; each run stays on one target | Portkey, LiteLLM, Cloudflare |
| Guardrail checks (regex, phrases, external guardrail service), deny or log | Yes, on prompts, model output, MCP tool arguments and tool results | Portkey, Kong, LiteLLM, agentgateway, Azure, Cloudflare |
| Exact-match response cache | Yes; cache hits still count toward loop detection | Portkey, LiteLLM, Kong, Azure |
| MCP proxy with per-agent tool allow, deny and filtered `tools/list` | Yes | agentgateway, Kong, Portkey, LiteLLM, AWS, Google |
| A2A proxy | Yes | agentgateway, Kong, LiteLLM, Agent Router, Azure APIM |
| Agent and user identity: OIDC/JWT, Kubernetes service accounts, Cognito | Yes | All, in different forms |
| Cost per call, agent and run; Prometheus metrics | Yes | All |
| Append-only audit ledger | Yes | All (export formats vary) |
| Kubernetes-native: signed Helm chart, NetworkPolicy, readiness | Yes | agentgateway, Agent Router, Kong |

## Behind, and planned

| Capability | agentgw today | Who has it | Plan |
|---|---|---|---|
| High availability with shared state across replicas | Single replica | All hosted products; agentgateway | Redis-backed run and quota state |
| Act as the user on SaaS and data tools (OAuth on-behalf-of, token exchange, credential vault) | No | agentgateway, Kong, AWS, Portkey, LiteLLM | Entra on-behalf-of and RFC 8693 |
| OpenTelemetry GenAI traces | Run ID only | agentgateway, Portkey, LiteLLM, Agent Router | Spans per run |
| Policy language (Cedar, CEL, OPA) | YAML allow-lists | AWS (Cedar), agentgateway (CEL, OPA) | Cedar |
| Inference-pool and KV-cache-aware routing | Run-pinned pods | Agent Router, agentgateway, Kong | Gateway API Inference Extension |
| MCP registry and virtual MCP servers | Config lists | Kong, Portkey, Google, IBM ContextForge, agentgateway | Later |
| Audit export to SIEM in a standard format | JSON Lines to stdout | Cloudflare, LiteLLM, Portkey, Azure Monitor | OCSF or OTLP logs |
| Admin console | API only | All commercial products | Later |

## Not planned for now

| Capability | Who has it | Why not |
|---|---|---|
| Translation between provider APIs (Anthropic, Bedrock, Gemini) | LiteLLM, Kong, Azure APIM, Portkey | Self-hosted NIM and vLLM are OpenAI-compatible. For other providers, run LiteLLM behind agentgw. |
| Semantic caching | Kong, Azure, Portkey, LiteLLM | A near match can return the wrong answer to an agent that acts on it. agentgw caches exact matches only. |
| Built-in partner guardrail catalog | Portkey | The webhook check connects any guardrail service, such as NVIDIA NeMo Guardrails. |
| Prompt templates and versioning | Kong, Portkey | Belongs in the application. |
| Batch APIs, data-residency routing | Portkey, LiteLLM | Not needed for self-hosted models in one account. |
