# 7. Quotas per agent and per user over calendar windows

- Status: Accepted
- Date: 2026-11-26

## Context

Run budgets cap one task. LLM gateways (LiteLLM, Kong, Portkey, Azure API
Management) also cap what a key, team or user spends over time, and buyers
expect that. Without it, a team can stay inside every task budget and still
spend far more than planned in a month.

## Decision

agentgw adds quotas: a named rule with a scope (`agent` or `user`), a UTC
calendar period (`minute`, `hour`, `day`, `month`), an optional list of
agent ID globs, and limits on requests, tokens and dollars. Before a model,
service or tool call, every matching rule is checked; after it completes,
its usage is added. A call over quota gets HTTP 429 with `Retry-After` set
to the window's end, or JSON-RPC error -32006 for MCP, and a
`quota.exceeded` event is recorded. `GET /quotas` lists current usage.

Calendar windows, not rolling ones, because finance plans by day and month
and a reset time is easy to explain.

## Consequences

- Teams are expressed as agent ID globs (for example `support-*`) rather
  than a separate team object.
- Like run budgets, usage is known only after a call, so a quota can be
  exceeded by the call that crosses it.
- State is in memory: a restart resets the current windows, and replicas
  count separately. Shared state in Redis is planned for both.
- Calls with no user share one bucket in user-scoped quotas.
