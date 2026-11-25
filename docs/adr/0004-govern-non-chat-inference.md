# 4. Govern non-chat inference services and summarize on overflow

- Status: Accepted
- Date: 2026-11-25

## Context

Document AI pipelines call model servers that do not speak the OpenAI chat
API: NVIDIA's NIMs for document parsing (`POST /v1/parse`, multipart), OCR
(`/v1/ocr`), page and table detection (`/v1/page-elements`,
`/v1/table-structure`), embeddings (`/v1/embeddings`) and reranking
(`/v1/ranking`). Without gateway support, agents call these GPU services
directly, outside the run's budget, policy and audit trail.

Separately, trimming old turns to fit a context window loses information
that long-running agents still need.

## Decision

1. Add `services`: `POST /services/<name>/<path>` forwards the body byte for
   byte (any content type, including multipart) to a configured service.
   Services are default-deny per agent, each has a path allow-list, a
   per-call price and its own backends with DNS discovery and failover.
   Each call is a run step, is loop-checked with other actions, and is
   recorded as `service.call`.
2. Add `context_overflow: summarize`: when a prompt does not fit, the oldest
   turns go to a configured summarizer model and a summary replaces them.
   The summary's cost is charged to the run. If the summarizer fails, the
   gateway trims instead, so the run continues.

## Consequences

- Agents need no client changes beyond the URL prefix for service calls.
- Service responses are buffered (32 MB cap) to read token usage.
- Summaries can lose detail; trimming remains available and is the
  fallback.
