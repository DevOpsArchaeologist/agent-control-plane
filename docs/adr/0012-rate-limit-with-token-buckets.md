# 12. Rate limit requests and tokens per minute with token buckets

- Status: Accepted
- Date: 2026-11-26

## Context

All ten enterprise gateways in our November 2026 survey limit requests or
tokens per minute. Quotas (ADR 7) cap usage per calendar period but let an
agent spend a whole day's allowance in seconds, which overloads shared
model servers and trips provider rate limits.

## Decision

`rate_limits` rules count requests and tokens per minute, per agent or per
end user, optionally for some agents only. Each rule keeps a token bucket
per key that holds one minute's allowance and refills continuously. A call
starts only if every matching bucket has room; a refused call uses up
nothing. Tokens are known only after a call, so a call may start while the
token bucket is above zero, and its tokens are charged when it finishes;
a call that overdraws the bucket delays the next one.

A refusal is HTTP 429 `rate_limited` with `Retry-After` set to the longest
wait among the rules that refused, or JSON-RPC -32008 for MCP, and a
`rate_limit.exceeded` event.

## Consequences

- Buckets are per replica until run state is shared (see COMPARISON.md).
- A single very large call can overdraw a token bucket by more than a
  minute's allowance; the next call then waits correspondingly longer.
