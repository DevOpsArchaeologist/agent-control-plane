# 16. Choose per route to fail open or closed when shared state is down

- Status: Accepted
- Date: 2026-11-29

## Context

With `state.redis`, run budgets, loop detection, quotas, rate limits,
approvals and side-effect replay live in Redis. When Redis cannot be
reached, agentgw refused every call with 503 `state_unavailable`, and
readiness failed. That is right for a tool that moves money, but a team
may prefer that an internal chat model keeps answering through a short
Redis outage. Buyers ask for the choice.

## Decision

`state.on_unavailable` sets the default, `closed` or `open`, and models,
MCP servers and services override it with `on_state_unavailable`. The
default stays `closed`, so existing deployments behave as before.

When shared state cannot be reached, a call on an `open` route goes ahead
without run budgets, loop detection, quotas or rate limits. It gets
`X-Agent-Degraded: shared-state`, the ledger gets one `state.unavailable`
event for it, and its usage is not written to the unreachable state. The
model or tool call itself is still recorded in the ledger with its cost.
Policy, tool pinning and guardrails do not need shared state and still
apply.

Some checks never fail open, because skipping them could cause harm that
cannot be undone or let one identity act as another:

- human approvals, which cannot be verified;
- replay of side-effecting tools, which keeps a tool such as a refund from
  running twice;
- delegation to other agents, whose membership in the run and user cannot
  be recorded;
- verifying a delegated agent that acts for the run's user.

When any route fails open, readiness reports `ready, shared state
unavailable` instead of failing, so Kubernetes keeps routing traffic to
replicas that can still serve those routes. When none does, readiness
fails as before.

## Consequences

- During an outage, calls on open routes are not counted against run
  budgets or quotas, even after Redis returns; the ledger shows which
  calls were unguarded.
- Calls that need no run state, such as MCP `tools/list`, are served while
  Redis is down if any route fails open.
