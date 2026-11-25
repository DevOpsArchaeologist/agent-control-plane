# 2. Handle context-window overflow in the gateway

- Status: Accepted
- Date: 2026-11-25

## Context

Long agent runs append to their conversation until the prompt exceeds the
model's context window. The backend then returns a 400 error. Before this
decision the gateway counted that error like any other failure: it did not
try a fallback model, and after `max_consecutive_errors` such errors the
governor halted the run, ending the agent's session.

## Decision

1. Detect overflow before sending when a model's `context_window` is
   configured, and from the backend's error otherwise (OpenAI, vLLM and
   Anthropic-style messages).
2. On overflow, try the next model in the fallback chain.
3. When a model sets `context_overflow: trim`, first remove the oldest
   conversation messages to fit. Leading system and developer messages and
   the latest message are always kept, tool results are never left without
   their tool call, and a system note tells the model that history was
   removed.
4. If no model fits, return OpenAI's `context_length_exceeded` error so the
   agent framework can summarize its history and retry.
5. Do not count an overflow toward the consecutive-error limit. It is
   recorded in the ledger as `llm.context_overflow`.

## Consequences

- Runs survive prompt growth instead of being halted.
- Trimming is opt-in because it changes what the model sees. Token counts
  are estimated conservatively (3 characters per token), so a trimmed
  prompt may be shorter than strictly necessary.
- An agent that keeps resending the same oversized prompt is still stopped
  by loop detection.
