# agentgw: agent control plane gateway

[![CI](https://github.com/DevOpsArchaeologist/agent-control-plane/actions/workflows/ci.yml/badge.svg)](https://github.com/DevOpsArchaeologist/agent-control-plane/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)
[![Conventional Commits](https://img.shields.io/badge/Conventional%20Commits-1.0.0-yellow.svg)](https://www.conventionalcommits.org/en/v1.0.0/)

**agentgw is a spending limit and circuit breaker for AI agents.** It is a
gateway that caps what one agent task can cost and do, across every model,
tool and agent that task touches, and records who did what.

Agents change one base URL and send one header. Their code stays as it is.

## The problem

One request to an agent becomes a **run**: dozens of model calls, tool
calls and hand-offs to other agents. Today's controls do not see the run:

- **API gateways and authorizers** decide per request, from caller and
  target. They cannot see the request body or the response, or what the
  task has already spent.
- **LLM gateways** meter per key, per user or per month. A single task
  stuck in a loop can burn a team's monthly budget before anyone looks.
- **Agent SDK limits** run inside the agent's own process. A buggy or
  compromised agent ignores them, and they stop at the agent boundary.

Large companies report the gap publicly. Uber capped AI coding tools per
month after a budget overrun. JPMorgan's CFO asked staff to stop using
expensive models for easy tasks. Uber's engineers write that "execution
context (originating user, intermediate agents) is dropped across agent
hops."

## The insight

**Govern the task, not the request.** If one run ID travels with every
model call, MCP tool call and A2A delegation, a gateway in the network path
can enforce the run's budget, catch its loops, hold its risky actions for
approval and write one audit trail. It does not need to trust the agents'
code to do it.

## Where it fits

```mermaid
flowchart TB
  user([People]) -->|"sign in with Entra ID, Okta, Cognito"| ingress["Ingress or API gateway<br/>(unchanged)"]
  ingress -->|"user request"| entry["Entry agent"]
  subgraph agents [Your agents, code unchanged]
    entry
    peer["Peer agents"]
  end
  entry -->|"model, tool and agent calls<br/>with X-Agent-Run-ID"| gw
  peer -->|"same run ID"| gw
  subgraph control [agentgw]
    gw["verify identity, check policy,<br/>charge run budget, detect loops,<br/>route, record"]
  end
  gw -->|"OpenAI API"| models["Models: vLLM, NVIDIA NIM, hosted APIs"]
  gw -->|"/services"| svc["Document AI: parse, OCR, tables, embeddings"]
  gw -->|"MCP"| tools["MCP tools: SQL, search, SaaS"]
  gw -->|"A2A, joins the same run"| peer
  gw -.->|"ledger and metrics"| obs["Audit log and Prometheus"]
  idp["Identity provider"] -.->|"signing keys, cached"| gw
```

agentgw is not an ingress, a service mesh, an inference server or an agent
framework. It runs behind your ingress as an ordinary Kubernetes Service.
NetworkPolicy makes it the only path from agents to models, tools and each
other. See [docs/architecture](docs/architecture/) for C4 views.

## How it compares

| | Per-request gateway or authorizer | LLM gateway | Agent SDK limits | **agentgw** |
|---|---|---|---|---|
| Unit of control | Request | Key, user, month | One agent process | **Run, across agents** |
| Sees request and response | No | Model calls only | Yes | **Yes** |
| Covers models, MCP tools and A2A | Varies | Models, some MCP | Own calls only | **All three** |
| Enforced outside agent code | Yes | Yes | No | **Yes** |
| Loop detection, approvals, replay | No | Rarely | Some | **Yes** |

LiteLLM caps session spend, TokenOps caps runs in process, and
agentgateway has strong MCP authorization. Each covers part of this. None
of them found in our research covers the whole run in the network path.

## What it does today (MVP)

| Capability | How |
|---|---|
| Identity | Agents sign in with JWTs: projected Kubernetes service-account tokens verified against the EKS cluster's OIDC issuer, or Amazon Cognito machine-to-machine tokens (`audience_claim: client_id`, `required_scopes`), or API keys. End users' tokens from your identity provider are verified too, and each run is bound to one user; delegated agents inherit it. Signing keys are cached, rotated and refetched at most every 30 seconds. |
| Run context | `X-Agent-Run-ID` ties every hop to one run. It is created if absent and returned on every response. The trace ID is derived from the run ID. |
| Run budgets | Limits on steps, tool calls, tokens, cost (USD), wall time and delegation depth, set per agent with defaults. Spend is checked after each call; the next call fails with 429 or a JSON-RPC error. |
| Loop detection | Halts or warns when the same call repeats, when calls cycle (A,B,A,B,A,B), or after N failed calls in a row. LLM calls and tool calls are tracked separately. |
| Tool policy | Glob allow, deny and require-approval rules on `server/tool`. Tools are default-deny, and `tools/list` hides denied tools. |
| Human approval | A gated tool call returns an `approval_id`. An operator approves it with `POST /runs/{id}/approvals/{aid}` and the agent retries the identical call. Each approval works once. |
| Idempotent tool calls | Tools listed in `side_effect_tools` are cached per run by tool and arguments. A retry gets the stored result, so an email is not sent twice. |
| A2A delegation | The peer joins the caller's run one level deeper and shares its budget. Agents not delegated into a run cannot use its ID. |
| Model routing | Requests to self-hosted models stick to one pod per run (rendezvous hashing) to keep KV-cache prefix hits. Pods are found through a headless Service DNS name. Failing backends are skipped for 30 seconds, then the fallback model is tried. |
| Context-window handling | When a run's prompt outgrows a model, the gateway summarizes the oldest turns with a smaller model (`context_overflow: summarize`), tries a fallback model with a larger window, or (opt-in `context_overflow: trim`) drops the oldest turns while keeping the system prompt, the latest message and tool-call pairs intact. If nothing fits, the agent gets OpenAI's `context_length_exceeded` error so its framework can compact the history. Overflows never halt the run. |
| Inference services | `POST /services/<name>/<path>` governs non-chat model APIs such as NVIDIA NIMs for document parsing, OCR, page and table detection, embeddings and reranking. Services are default-deny per agent, each has a path allow-list and a per-call price, calls count toward the run budget and loop detection, and bodies (multipart included) are forwarded byte for byte. |
| PII redaction | Emails, SSNs and Luhn-valid card numbers are masked before prompts reach models marked `external`. |
| Ledger | Append-only JSON Lines (stdout or file) recording every call, denial, halt and approval, with tokens, cost and latency. |
| Admin API | `GET /runs`, `GET /runs/{id}` (state and recent events), `POST /runs/{id}/halt`, approvals, and Prometheus `/metrics`. An optional separate `metrics_listen` serves `/metrics` without the admin token. |
| Kubernetes | Helm chart with a hardened pod, `/readyz` tied to identity-provider reachability, ServiceMonitor and NetworkPolicy options. See [charts/agentgw](charts/agentgw). |

## Quick start

```bash
make check                       # lint, race tests, vulnerability scan
make build
export SUPPORT_AGENT_KEY=... BILLING_AGENT_KEY=... AGENTGW_ADMIN_TOKEN=...
./bin/agentgw -config examples/agentgw.yaml
```

Point an agent at the gateway:

```python
from openai import OpenAI
client = OpenAI(base_url="http://agentgw:8080/v1", api_key=SUPPORT_AGENT_KEY,
                default_headers={"X-Agent-Run-ID": run_id})
```

- MCP clients connect to `http://agentgw:8080/mcp/<server>`.
- A2A calls go to `http://agentgw:8080/a2a/<peer>/...`.
- Agents must send the same `X-Agent-Run-ID` on every call in a run. Without it, each request becomes its own run and run budgets do not apply.

### On Kubernetes (EKS)

```bash
helm install agentgw oci://ghcr.io/devopsarchaeologist/charts/agentgw \
  -n agentgw --create-namespace -f examples/eks-values.yaml
```

For an NVIDIA NIM stack (Nemotron models, document AI NIMs, KDB-X and
Tavily over MCP, Entra ID users, Cognito or service-account agents), start
from [`examples/nvidia-nim-values.yaml`](examples/nvidia-nim-values.yaml) and
apply [`examples/agents-networkpolicy.yaml`](examples/agents-networkpolicy.yaml)
so agents can reach each other only through agentgw.

The chart is published with each release. [`examples/eks-values.yaml`](examples/eks-values.yaml)
shows agents signing in with service-account tokens, user tokens from your
identity provider, vLLM discovery and secrets from Kubernetes Secrets. See
[docs/architecture](docs/architecture/) for how agentgw fits next to your
ingress, agents and model servers.

## Admin

```bash
curl -H "Authorization: Bearer $AGENTGW_ADMIN_TOKEN" localhost:9090/runs
curl -X POST -H "Authorization: Bearer $AGENTGW_ADMIN_TOKEN" \
     -d '{"reason":"runaway"}' localhost:9090/runs/<run>/halt
```

The admin listener refuses to start on a non-loopback address unless
`admin_token_env` points to a non-empty variable.

## Layout

```
cmd/agentgw          binary, server lifecycle, idle-run sweeper
internal/config      YAML config, defaults, validation
internal/authn      JWT verification, OIDC discovery, key caching
internal/runctx      agent authentication, run/trace context propagation
internal/governor    budgets, loop detection, membership, approvals, dedup cache
internal/policy      model, tool and peer rules
internal/router      backend selection, run affinity, DNS discovery
internal/guardrails  PII redaction
internal/ledger      append-only event log and counters
internal/gateway     OpenAI, MCP (Streamable HTTP) and A2A proxies
internal/admin       operator API and metrics
charts/agentgw       Helm chart and its unit tests
docs/architecture    C4 diagrams and how the pieces fit
```

## Known limits

- **Single replica.** Run state is in memory. Multiple replicas each enforce their own budgets unless the load balancer routes by `X-Agent-Run-ID`. A restart resets live budgets, though the ledger keeps the record.
- **Budgets can overshoot by one call**, because cost is known only after the model responds.
- **Identity stops at the gateway.** Agents and users are verified, but agentgw calls tools with its own configured credentials. Per-user downstream credentials (OAuth token exchange, RFC 8693) are not built yet.
- **MCP 2026-07-28 (stateless) spec:** the proxy forwards protocol messages unchanged, but it has not been tested against stateless servers yet.
- **MCP:** Streamable HTTP only, no JSON-RPC batches. Responses to governed tool calls are buffered (32 MB cap). A2A depth tracking requires the peer's `a2a_peers` name to equal its agent ID.
- **PII redaction is pattern-based**, not a DLP product.

## Roadmap

1. Shared run state (Redis or Postgres) for multi-replica HA, and a durable ledger sink (Kafka, ClickHouse, S3)
2. RFC 8693 token exchange for per-user tool credentials; Cedar or CEL policies
3. Kubernetes CRDs (`AgentPolicy`, `RunBudget`, `ModelRoute`) and an AWS Marketplace EKS add-on
4. KV-cache-aware routing with the Gateway API Inference Extension
5. Replaying past traffic from the ledger against a candidate model
6. OpenTelemetry GenAI spans

Design decisions are recorded in [`docs/adr/`](docs/adr/).

## Contributing

Contributions are welcome. Read [CONTRIBUTING.md](CONTRIBUTING.md) for the
development workflow, Conventional Commits and DCO sign-off. All
participants follow the [Code of Conduct](CODE_OF_CONDUCT.md).

## Security

Please report vulnerabilities privately as described in [SECURITY.md](SECURITY.md).

## License

Licensed under the [Apache License, Version 2.0](LICENSE).
