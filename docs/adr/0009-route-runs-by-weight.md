# 9. Route runs between models by weight

- Status: Accepted
- Date: 2026-11-26

## Context

Teams want to move traffic to a new model gradually and compare models on
real work. Portkey, LiteLLM and Cloudflare split requests by weight. For an
agent, splitting per request is wrong: a run that starts planning on one
model and continues on another mixes prompt formats, tool-call styles and
context limits halfway through a task.

## Decision

A model may list `targets: [{model, weight}]` instead of backends. Agents
ask for the routed name; agentgw picks a target in proportion to the
weights by hashing the run ID, so every call in a run gets the same
target. With `affinity: none` it draws per call instead. Targets must be
plain models, and fallbacks and summarizers must name plain models, so
routes never nest. Policy is checked against the name the agent asked for.
Ledger events name the target and carry `routed_from`.

## Consequences

- Changing weights moves some runs to another target; runs already in
  flight may move on their next call.
- The routed name has no backends, price or context window of its own;
  the target's settings apply.
