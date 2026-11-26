# 8. Retry upstreams with backoff inside one run step

- Status: Accepted
- Date: 2026-11-26

## Context

A model behind one public endpoint, such as OpenAI, often answers 429 or
503 for a moment. agentgw already failed over across backends, but with a
single backend the agent got 502 at once. Portkey, LiteLLM and Kong retry
with backoff.

## Decision

Models and services take `retry: {attempts, backoff, max_backoff,
on_status}`. After every backend in a round fails with a retryable status
(429, 500, 502, 503, 504 by default, or a network error), agentgw waits and
tries the round again. The wait doubles from `backoff` up to
`max_backoff`, and is never shorter than the upstream's `Retry-After`. If
`Retry-After` is longer than `max_backoff`, agentgw stops at once: waiting
less would only earn another refusal.

All retries happen inside the run step the call began, and are recorded as
`retries` on the call's ledger event.

## Consequences

- Retries do not consume steps or trip the consecutive-error detector;
  the wall-time budget still bounds them.
- 4xx answers other than 429 are never retried: they are the agent's to fix.
