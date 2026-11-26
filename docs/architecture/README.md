# Architecture

agentgw is a gateway that sits between AI agents and everything they call:
models, MCP tools and other agents. It treats one agent **run** (one task,
across many calls) as the unit it controls. See
[ADR 1](../adr/0001-agent-run-as-unit-of-control.md).

| View | What it shows |
|---|---|
| [System context](c4-context.md) | Who uses agentgw and what it talks to |
| [Containers on EKS](c4-containers.md) | Where agentgw runs next to your ingress, agents and model servers |
| [Deployment on EKS](c4-deployment.md) | Namespaces, pods and the identity flow |
| [One governed call](c4-dynamic-governed-call.md) | Step by step: identity, policy, budget, routing, audit |

## Before and after

Before: each agent call goes to an authorizer that sees only caller and
target, then straight to the model or tool. Nothing tracks the task.

```mermaid
flowchart LR
  agentA["Agent"] -->|"who may call whom?"| authz["Policy function"]
  agentA -->|"direct call"| target["Model, tool or agent"]
```

After: every call goes through agentgw, which sees the request, the
response and the whole run, and decides in the request path.

```mermaid
flowchart LR
  agentB["Agent"] -->|"call with run ID"| gw["agentgw: identity, policy,<br/>run budget, loops, approvals"]
  gw -->|"allowed call"| target2["Model, tool or agent"]
  gw -.->|"one record per call"| ledger["Audit ledger"]
```

## How the pieces fit

1. **Your front door stays as it is.** An ALB, Contour or another ingress
   terminates TLS, signs users in and routes traffic to your agent services.
   agentgw is not an ingress controller.
2. **Agents call agentgw instead of calling models and tools directly.** They
   change one base URL and send a run ID header. On EKS each agent pod proves
   who it is with a projected service-account token. No static API keys
   are needed.
3. **agentgw checks identity and decides locally.** It verifies the agent's
   token (an EKS service-account token or an Amazon Cognito M2M token) and
   the user's token (for example Microsoft Entra ID) against cached signing
   keys, and binds the run to that user. There is no call to a separate
   policy function: the decision is made in the request path, with the
   request body, the response and the run's state in view. See
   [ADR 5](../adr/0005-decide-authorization-in-the-gateway.md).
4. **It governs the run.** Policy says which models, tools and peer agents the
   agent may use. The run budget caps steps, tokens, cost, time and delegation
   depth. Loop detection stops runaway repetition. Risky tools wait for human
   approval, and side-effecting tools are never executed twice.
5. **It also governs non-chat model services.** Document parsing, OCR,
   table detection, embeddings and reranking NIMs are called through
   `/services/<name>/...`, so they count toward the same run budget.
6. **It routes the call.** Every call in a run goes to the same vLLM pod, to
   reuse that pod's KV cache. Failing pods are skipped. When a prompt
   outgrows the context window, a summarizer model compresses the oldest
   turns, or a fallback model with a larger window takes over.
7. **It records everything.** Each call, denial and halt is an event in an
   append-only ledger, and Prometheus scrapes the metrics. Operators halt runs
   and approve calls through the admin API.

## What agentgw is not

- **Not an ingress controller** like Contour, and not a service mesh. It runs
  behind them as an ordinary Kubernetes Service.
- **Not an inference server.** vLLM or NIM serve the models; agentgw routes to them.
- **Not an agent framework.** Your agents keep their code; agentgw governs their traffic.
