# 10. Check prompts, output and tool traffic with guardrails

- Status: Accepted
- Date: 2026-11-26

## Context

agentgw only masked PII on prompts to external models. Buyers expect
guardrails that block unsafe content, and Portkey, Kong, LiteLLM and
others provide them for prompts and responses. For agents, the riskier
content often travels through tools: a model asks a tool to run
destructive SQL, or a tool result carries secrets or injected
instructions back into the prompt.

## Decision

`guardrails.checks` lists named checks. Each runs at one or more stages:
`llm_input`, `llm_output` (non-streaming responses), `tool_args` and
`tool_result`, optionally for some agents only. A check fires when its
`regex` matches, a `contains` phrase appears (case-insensitive), or its
`webhook` answers `{"allow": false}`, or its built-in `detector`
(`prompt_injection`, a heuristic for common injection phrasings) fires. The webhook lets any guardrail
service plug in, such as NVIDIA NeMo Guardrails behind an adapter; on
failure it denies unless `on_error: allow`.

Action `deny` blocks: HTTP 400 `guardrail_denied`, or JSON-RPC -32007 for
MCP. Action `log` lets the call through. Both record an event
(`guardrail.blocked`, `guardrail.flagged`) with the check, stage and
reason, never the checked text.

## Consequences

- Output checks skip streaming responses, because they need the whole
  response before it is sent.
- A blocked model response or tool result was already paid for or
  executed; its cost and side effects are recorded.
- Each webhook check adds a network call; checks with regex or phrases
  run first and skip the webhook when they fire.
