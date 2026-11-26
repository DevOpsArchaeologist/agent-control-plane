# 11. Cache identical chat completions per agent

- Status: Accepted
- Date: 2026-11-26

## Context

Portkey, LiteLLM and Kong cache model responses to save cost and time.
Agents do repeat some calls, such as classification or extraction with
temperature 0. A semantic cache, which answers near matches, is risky for
agents: a near match can return the wrong answer to a program that acts on
it.

## Decision

A model may set `cache: {ttl, max_entries}`. agentgw caches successful
non-streaming responses in memory, keyed by agent, model and the exact
request it sends upstream (after trimming and PII masking). A hit returns
the stored response with `X-Agent-Cache: hit`, costs nothing, and is
recorded with `cache: hit`. `Cache-Control: no-cache` skips the lookup and
`no-store` also skips storing.

A hit still counts as a run step and passes through loop detection, so an
agent stuck repeating a cached call is still halted.

## Consequences

- The cache is per replica and lost on restart, like run state.
- Responses are not shared between agents, so one agent's answers never
  reach another.
