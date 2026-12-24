# agentgw

<p align="center">
  <img src="website/agentgw-mark.svg" alt="AgentGW mark" width="72">
  <br>
  <strong>One run. Every agent.</strong><br>
  Open-source run-level governance for AI agents
</p>

[![CI](https://github.com/DevOpsArchaeologist/agent-control-plane/actions/workflows/ci.yml/badge.svg)](https://github.com/DevOpsArchaeologist/agent-control-plane/actions/workflows/ci.yml)
[![License](https://img.shields.io/badge/license-Apache%202.0-blue.svg)](LICENSE)

[Website](https://devopsarchaeologist.github.io/agentgw/) · [Releases](https://github.com/DevOpsArchaeologist/agent-control-plane/releases) · [Docs](docs/) · [Contributing](CONTRIBUTING.md) · [Code of Conduct](CODE_OF_CONDUCT.md) · [Security](SECURITY.md) · [License](LICENSE)

agentgw is an open-source AI gateway for AI agents. It enforces run-level
budgets, tool permissions, guardrails, loop detection and audit trails across
LLM/model calls, MCP tools and agent-to-agent (A2A) traffic—not just individual
API requests.

A task (a "run") is everything an agent does to answer one request: the
model calls, the tool calls, and the other agents it hands work to. agentgw
tracks the run across all of them, so you can say "this task may spend $2
and make 40 tool calls" and have it hold no matter how many agents are
involved.

```yaml
agents:
  - id: support-agent
    allowed_models: [nemotron-super]
    a2a_peers: [billing-agent]
    tools:
      allow: ["jira/*", "crm/get_*", "crm/send_*"]
      require_approval: ["crm/send_*"]
    limits:
      max_cost_usd: 2.00
      max_tool_calls: 40
```

If the agent gets stuck alternating between the same two tool calls, the
third repeat of the cycle stops the run. Every later model call in that
run, from any agent, gets this (MCP calls get the same reason as a
JSON-RPC error):

```
HTTP/1.1 429 Too Many Requests

{"error": {"type": "run_halted", "message": "run run_42 halted: loop detected: cycle of 2 calls repeated 3 times"}}
```

The ledger records who started the run, which agents took part, every call
they made and what it cost.

## Using it

Agents keep their code. They change the base URL and send a run ID:

```python
client = OpenAI(base_url="http://agentgw:8080/v1", api_key=AGENT_TOKEN,
                default_headers={"X-Agent-Run-ID": run_id})
```

| Traffic | Endpoint |
|---|---|
| Chat models (OpenAI API) | `/v1/chat/completions` |
| Other model APIs (OCR, parsing, embeddings, reranking) | `/services/<name>/<path>` |
| MCP tools | `/mcp/<server>` |
| Other agents (A2A) | `/a2a/<peer>/...` |

On Kubernetes:

```bash
helm install agentgw oci://ghcr.io/devopsarchaeologist/charts/agentgw \
  -n agentgw --create-namespace -f examples/eks-values.yaml
```

Locally:

```bash
make build
./bin/agentgw -config examples/agentgw.yaml
```

## What it enforces

- Budgets per run: steps, tool calls, tokens, dollars, wall time and
  delegation depth. Agents a run delegates to share its budget.
- Loop detection: the same call repeated, two agents cycling (A, B, A, B),
  or a streak of failed calls. Configurable to halt or warn.
- Quotas per agent or per user: requests, tokens or dollars per minute,
  hour, day or month, across all of their tasks. A call over quota gets
  HTTP 429 with `Retry-After`.
- Default-deny access to models, tools, services and peer agents, per
  agent, with glob rules. Denied MCP tools are hidden from `tools/list`.
- Tool pinning: agentgw fingerprints every MCP tool definition it relays.
  If a server later changes a tool's description or schema, the tool is
  hidden and its calls are refused until an operator approves the change.
  This stops a poisoned description from reaching the model; it does not
  detect a server that changes behavior behind the same description.
- Guardrail checks on prompts, model output, MCP tool arguments and tool
  results: regular expressions, phrases, or a call to an external
  guardrail service. Each check denies or only records.
- Weighted routing for canaries and A/B tests. Each run stays on the model
  it was given, so a task never switches models halfway.
- Retries with backoff that honor `Retry-After`, and a response cache for
  identical requests. Cache hits still count toward loop detection.
- Rate limits per minute for requests and tokens, per agent or per user,
  with a token bucket. Budget alerts at chosen fractions of a run budget
  or a quota, to the ledger and a webhook.
- Audit-only mode: run beside an existing gateway and see what agentgw
  would refuse, area by area, before turning enforcement on.
- A built-in prompt-injection detector for prompts and tool results, and
  export of the ledger to OpenTelemetry: logs for a SIEM and GenAI spans.
- Human approval for chosen tools. The approval is single-use.
- No double side effects: a retried call to a tool listed in
  `side_effect_tools` gets the stored result instead of running again.
- Identity: agents present Kubernetes service-account tokens, Cognito
  tokens or API keys. The end user's token (Entra ID, Okta, any OIDC
  provider) is verified too, and a run belongs to one user.
- Continuous authorization: optionally evaluate an embedded Rego policy
  before each MCP tool call and A2A invocation. The policy receives verified
  user identity, the acting agent and each delegating ancestor, tenant and
  application context, run/delegation lineage, and the requested resource.
  Every ancestor must pass both its configured allowlists and Rego.
- Long conversations: when a prompt outgrows the model, the oldest turns
  are summarized by a smaller model, or a model with a larger window takes
  over. The run keeps going.
- Routing for self-hosted models: each run sticks to one vLLM or NIM pod
  to reuse its KV cache, and failing pods are skipped.

Operators can list runs, inspect one, halt one, approve calls, review
changed tools and see quota usage through the admin API on a separate port.
Prometheus metrics are on `/metrics`. They include per-process
`agentgw_model_requests_in_flight` and `agentgw_model_users_in_flight` gauges
per model, plus `agentgw_model_backend_requests_in_flight` and
`agentgw_model_backend_users_in_flight` per backend host. Request gauges count
calls actually reaching an upstream model (not response-cache hits); user
gauges count distinct verified end users with active requests and never expose
user IDs as labels. Model-level user counts deduplicate users across backends.
An absent gauge series means no upstream request is active for that model or
backend on the scraped replica.
For the NVIDIA NIM example, query
`agentgw_model_users_in_flight{model="nemotron-super-vl"}` for active verified
users, or `agentgw_model_backend_requests_in_flight{model="nemotron-super-vl"}`
to break current requests out by resolved backend host.

These are live-request counts, not persistent user sessions or a GPU capacity
estimate. For a 12B model on a 26 GB GPU, safe concurrency also depends on
weight precision/quantization, context length, KV-cache settings, batching and
serving-engine overhead. The gauges are per gateway replica: summing request
gauges across replicas is meaningful, but summing model-level user gauges can
count the same person more than once if their requests are active on different
replicas.
If llm-d handles inference scheduling, configure the model backend here to
point at llm-d's OpenAI-compatible service; agents still call agentgw, while
llm-d handles GPU and KV-cache scheduling.

### Continuous authorization and revocation

Set `tenant_id` and `application_id` on every configured agent, then add a
Rego policy under `authorization.policy`. The policy is compiled at startup;
invalid policies prevent the gateway from starting. Only the boolean result
`data.agentgw.authz.allow == true` permits an action. This example requires a
verified user and permits read-only KDBX search for agents in the run's tenant:

```yaml
agents:
  - id: market-agent
    tenant_id: market-data
    application_id: research-app
    # Keep the agent's existing credentials, tools and other settings here.

authorization:
  policy: |
    package agentgw.authz
    import rego.v1

    default allow := false

    allow if {
      input.action == "mcp:call"
      input.principal.user.verified
      input.principal.agent.tenant_id == input.run.tenant_id
      input.resource.server == "kdbx"
      input.resource.tool == "search"
    }
```

The policy is evaluated locally with a 100 ms deadline and fails closed on
denial, timeout or evaluation error. MCP arguments are available to Rego as
`input.resource.arguments`; authorization audit events do not include the
arguments. Existing static model, peer, tool, approval and tool-pinning
controls remain in force. Authenticated operators can suspend or restore a
configured agent using `POST /agents/{id}/revoke` and
`POST /agents/{id}/restore` on the admin listener. Revocation is checked
before gateway requests and applies to the agent and its known delegating
ancestors. To enable revocation without Rego, set
`authorization.agent_revocation: true`. With Redis configured, revocation is
shared across replicas; without Redis, it is process-local and is lost on
restart. Authorization
allow decisions must be written to the ledger before MCP/A2A forwarding;
ledger persistence errors return 503 without forwarding the action.

Existing delegated run records created before lineage tracking do not contain
the parent chain. They continue to work with the legacy static controls, but
are denied when Rego authorization or revocation is enabled because the
gateway cannot safely reconstruct their authority chain. Allow those runs to
expire before enabling the new controls on a shared Redis deployment.

### Agent metadata catalog

The optional PostgreSQL-backed catalog stores tenant-scoped agent metadata
for operator inventory and search. It is separate from runtime agent
authentication: registering a catalog record does not create credentials,
enable a gateway identity, or grant permissions. Runtime identities and
enforcement remain configured in YAML.

Enable the catalog for one tenant per gateway instance:

```yaml
agent_registry:
  database_url_env: AGENTGW_REGISTRY_DATABASE_URL
  tenant_id: market-data
```

Set `AGENTGW_REGISTRY_DATABASE_URL` through a secret, use TLS and a least-
privilege database role, and keep PostgreSQL on a private network. The
application applies versioned schema migrations at startup. The authenticated
admin API provides:

| Method | Path | Purpose |
|---|---|---|
| `GET` | `/registry/agents` | List/search the configured tenant's catalog (`q`, `status`, `limit`, `offset`). |
| `POST` | `/registry/agents` | Create catalog metadata. The tenant is always taken from server configuration. |
| `GET` | `/registry/agents/{id}` | Read one catalog record in that tenant. |
| `PATCH` | `/registry/agents/{id}` | Update metadata or archive/restore the catalog record. |

Writes and their audit records are committed together. The catalog is not yet a
multi-user RBAC interface; the existing admin bearer token is the operator
identity. See [ADR 17](docs/adr/0017-persist-agent-registry-in-postgresql.md)
for the storage decision and rollout constraints.

## How it compares

API gateways and authorizers decide per request and do not see what a
task has already spent. LLM gateways such as LiteLLM and Kong meter per
key, user or month; LiteLLM can also cap a session's model spend.
In-process libraries such as TokenOps cap a run inside one agent, which a
buggy agent can bypass. agentgateway has strong MCP authorization and is
the closest project, but it has no run context. agentgw's difference is
one run enforced in the network path across model, tool and agent traffic.
[docs/COMPARISON.md](docs/COMPARISON.md) has the feature-by-feature table,
including where agentgw is behind.

## Limits

These matter before you run it in production:

- One replica by default. Configure `state.redis.url_env` and supply the
  Redis URL through the environment to share run budgets, approvals,
  side-effect replay state and quota usage across replicas. Use TLS, access
  controls and persistence for production Redis; availability and failover
  guarantees depend on that deployment. Request quota reservations are shared
  atomically; token and cost usage is recorded after completion, so concurrent
  in-flight calls can exceed those quota dimensions. Rate limits are shared
  too. When Redis cannot be reached, calls are refused with 503 unless
  their route sets `on_state_unavailable: open` (see
  [ADR 16](docs/adr/0016-fail-open-or-closed-when-shared-state-is-down.md)). Without Redis, run state and rate limits are in memory, per replica,
  and restarts reset live budgets.
- Agent revocation uses the same optional Redis connection for shared state.
  Without Redis, revocation is local to the gateway process and does not
  survive a restart; configure Redis for durable, multi-replica revocation.
- A budget can be exceeded by one call, because a model's cost is known
  only after it answers.
- agentgw calls tools with its own credentials. Calling them as the end
  user (token exchange) is not built yet.
- PII redaction is pattern matching, not a DLP product.
- MCP over Streamable HTTP only, and not yet tested against the stateless
  MCP spec from July 2026.

## Docs

- [Website deployment](.github/workflows/pages.yml): publishes `website/` to the public
  `DevOpsArchaeologist/agentgw` Pages repository. The private source repository needs an
  `AGENTGW_PAGES_TOKEN` Actions secret with contents-write access to that target repository.
  Run it once with `workflow_dispatch` after adding the secret; later website changes deploy
  automatically.
- [Architecture](docs/architecture/): where agentgw fits on EKS, with C4 diagrams
- [Design decisions](docs/adr/)
- [Naming standard](docs/NAMING.md): the terms, wire names and conventions used everywhere
- [Model providers](docs/model-providers.md): Anthropic, Gemini, Bedrock and Azure OpenAI through their OpenAI-compatible endpoints
- [Benchmarks](docs/BENCHMARKS.md): the latency agentgw adds to a model call, and how to measure it
- [Helm chart](charts/agentgw/)
- [Run without Kubernetes](docs/run-without-kubernetes.md): one container on a Docker host, with a stand-in model to try it
- [NVIDIA NIM example](examples/nvidia-nim-values.yaml)

## Contributing

See [CONTRIBUTING.md](CONTRIBUTING.md). Report security issues privately as
described in [SECURITY.md](SECURITY.md). Contributors sign the
[CLA](CLA.md).

## License

The core is [Apache License 2.0](LICENSE). Enterprise features are sold
separately under a commercial license; see [LICENSING.md](LICENSING.md).
The name is covered by the [trademark policy](TRADEMARKS.md).
