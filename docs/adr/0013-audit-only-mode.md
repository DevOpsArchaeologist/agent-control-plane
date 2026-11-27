# 13. Audit-only mode per enforcement area

- Status: Accepted
- Date: 2026-11-26

## Context

Teams adopt a gateway beside one they already run. Before agentgw refuses
anything, they need to see what it would refuse. Eight of the ten gateways
we surveyed offer a log-only or shadow mode (for example AgentCore Policy
`LOG_ONLY`, agentgateway `action: audit`, LiteLLM `logging_only`).

## Decision

`enforcement.audit_only` lists areas: `policy` (models, tools, services,
peers, approvals), `tool_pinning`, `quotas`, `rate_limits`, `guardrails`,
or `all`. In a listed area every denial is recorded as usual with
`audit_only: true`, the area is added to the `X-Agent-Would-Deny` response
header, and the call goes ahead. `tools/list` hides nothing for audit-only
areas, and approvals are recorded instead of requested.

Run budgets and loop detection always enforce: they protect against
runaway spend, the reason to deploy agentgw at all. Loop detection already
has `action: warn` for teams that want to observe it first.

## Consequences

- One switch per area lets a team turn enforcement on gradually.
- Authentication and path-traversal checks are never audit-only.
