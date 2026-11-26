# Naming standard

agentgw uses a small set of names, everywhere and in the same form. A name
that appears in the docs, the config, the API and the metrics means the
same thing in all four. New code and docs follow this page; reviewers
check it.

## The product

| Where | Form | Example |
|---|---|---|
| Prose, website, slides | `agentgw`, always lowercase, never "AgentGW" or "Agent GW" | "agentgw stops the run." |
| Binary, container image, Helm chart | `agentgw` | `ghcr.io/devopsarchaeologist/agentgw` |
| Go module | `agentgw` | `agentgw/internal/toolpin` |
| Environment variables it reads itself | `AGENTGW_` prefix | `AGENTGW_ADMIN_TOKEN` |
| Prometheus metrics | `agentgw_` prefix, `snake_case`, unit suffix, `_total` for counters | `agentgw_cost_usd_total` |

## Repositories

| Repository | Visibility | Holds |
|---|---|---|
| `agent-control-plane` | Private until released | Source code, Helm chart, docs, demo kit |
| `agentgw` | Public | Website, demo video, early-access requests |
| `agentgw-company` | Private | Research brief, accelerator applications, business notes |
| `agentgw-enterprise` | Private | Enterprise features under the commercial license (see `LICENSING.md`) |

## Terms we own

These words have one meaning in agentgw. Use them exactly; don't use
synonyms for them.

| Term | Meaning | Don't say |
|---|---|---|
| **run** | Everything an agent does for one request, across every agent it delegates to. The unit agentgw governs. | session, job, conversation |
| **run ID** | The ID that ties a run's calls together, sent in `X-Agent-Run-ID`. | trace ID, request ID |
| **run budget** | The caps on one run: steps, tool calls, tokens, dollars, wall time, delegation depth. | quota, rate limit (those are per key or per period) |
| **halt** | agentgw stopping a run. Every later call in the run is refused. | kill, block, abort |
| **run ledger** | The append-only record of every call, denial, halt and approval. | log, audit log (it is both, but say ledger) |
| **tool pinning** | Fingerprinting each MCP tool definition and refusing it if it changes. | tool locking, allow-listing |
| **delegation** | One agent handing work to another over A2A; the peer joins the same run. | handoff, sub-call |
| **service** | A non-chat model API, such as OCR or embeddings, called through `/services`. | endpoint, plugin |

## Wire names

- **HTTP headers** start with `X-Agent-` and use `Title-Case`: `X-Agent-Run-ID`, `X-Agent-User`, `X-Agent-Step`, `X-Agent-Warning`. Trace context uses the W3C `traceparent` header, not a custom one.
- **Ledger event types** are `area.event`, lowercase, past tense or noun: `llm.call`, `tool.pin_mismatch`, `governor.halt`.
- **JSON-RPC error codes** for MCP and A2A are in `-32001` to `-32099`, one code per reason, listed in `internal/gateway/server.go` and never reused.
- **HTTP error `type`** values are `snake_case` and match the reason: `run_halted`, `policy_denied`.
- **Config keys** are `snake_case`. Limits start with `max_`. Modes are words, not booleans: `mode: trust_on_first_use`.
- **Admin API paths** are plural nouns, then the ID, then a verb for actions: `POST /runs/{id}/halt`, `POST /mcp/{server}/tools/{tool}/approve`.

## Agents, models and services in examples

- Agents are named for their job, lowercase with hyphens: `orchestrator`, `query-refiner`, `text2sql`.
- Model names in config are the model's public name, lowercase with hyphens: `nemotron-3.5-super`, `gpt-oss-120b`. The provider's full ID goes in `upstream_model`.
- Examples never use a real company's name, internal program names, regions or people's names. Use `example.com` and roles.

## Code and history

- Go packages are one lowercase word: `toolpin`, `governor`.
- Branches are `type/short-description`: `feat/audit-only-mode`.
- Commits and pull request titles follow [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/), with the area in parentheses: `feat(mcp): ...`.
- Decision records are `docs/adr/NNNN-verb-phrase.md`: `0006-pin-mcp-tool-definitions.md`.
