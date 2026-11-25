# 1. The agent run is the unit of control

- Status: Accepted
- Date: 2026-11-24

## Context

LLM gateways, MCP gateways and A2A gateways all meter individual requests:
tokens per minute, requests per second. An agent run is different. It is
one task that makes many LLM calls, tool calls and delegations to other
agents, and the failures that cost money or cause harm happen across those
calls:

- a run that loops, calling the same tool with the same arguments,
- a run whose total spend grows without limit,
- a retried side-effecting call, such as an email sent twice,
- a delegated agent that spends someone else's budget.

None of these can be detected by looking at one request.

## Decision

Every request carries a run ID (`X-Agent-Run-ID`). The gateway keys
budgets, loop detection, approvals, idempotency, delegation membership,
routing affinity and the audit ledger on that run ID.

## Consequences

- Agents must send the same run ID on every call in a run. Without it each
  request is its own run and run budgets do not apply.
- Run state must be shared between gateway replicas for horizontal scaling.
  The MVP keeps it in memory, which limits it to one replica (see the
  README's known limits).
- One run ID gives a single key for audit, cost attribution and tracing.
