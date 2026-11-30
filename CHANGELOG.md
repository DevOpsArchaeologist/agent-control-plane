# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and the project uses [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

- Choose per route what happens when shared state is down:
  `state.on_unavailable` and `on_state_unavailable` on models, MCP servers
  and services. `closed` (the default) refuses with 503 as before; `open`
  lets the call through without budgets, quotas or rate limits, marks it
  `X-Agent-Degraded: shared-state` and records a `state.unavailable`
  event. Approvals, side-effect replay and delegation never fail open.
  Readiness stays up when any route fails open.
- `aws_auth: sigv4` signs Bedrock requests with AWS Signature Version 4.
  Credentials come from environment keys, an EKS service-account role
  (IRSA, through STS `AssumeRoleWithWebIdentity`) or EKS Pod Identity, and
  temporary ones are renewed before they expire. Missing credentials give
  503 `credentials_unavailable`.
- Native Amazon Bedrock Converse API: with `api: bedrock`, agentgw
  translates OpenAI chat completions to Converse and ConverseStream for any
  Bedrock model, decodes the AWS event stream into OpenAI chunks, and
  supports `prompt_cache` with cache points. Authentication is a Bedrock
  API key; `top_k` and `parallel_tool_calls` are reported in
  `X-Agent-Dropped-Params`.
- Native Anthropic Messages API: with `api: anthropic`, agentgw translates
  OpenAI chat completions to `/v1/messages` and the response and stream
  back, so agents keep the OpenAI format. `prompt_cache: true` caches the
  system prompt and the conversation; cache reads and writes are priced
  with `price_cache_read_per_m` and `price_cache_write_per_m` and recorded
  in the ledger. `temperature`, `top_p` and `top_k` are left out and
  reported in `X-Agent-Dropped-Params`.
- Anthropic context-length errors now report their token limit, so
  trimming can use it.
- Hosted model providers through their OpenAI-compatible endpoints:
  `api_key_header` sends the key in another header (such as Azure's
  `api-key`), and `headers` adds non-secret headers (such as
  `anthropic-workspace-id`). Base URLs may end in a slash. Configuration
  for Anthropic, Gemini, Bedrock and Azure OpenAI is in
  `docs/model-providers.md`.
- Guide and Compose example for running agentgw on a Docker host without
  Kubernetes (`docs/run-without-kubernetes.md`, `examples/docker`), with an
  optional stand-in model and Redis.
- `make bench` measures the latency agentgw adds to a model call; results
  and method are in `docs/BENCHMARKS.md`.
- Optional Redis-backed shared run state, approvals, side-effect replay and
  quotas for multi-replica deployments. Request quota reservations are atomic
  across replicas; token and cost usage is recorded after completion.
- Rate limits are shared across replicas when Redis is configured: every
  replica takes from the same token buckets, checked atomically in one
  script. If Redis cannot be reached, calls are refused with HTTP 503
  `state_unavailable` instead of passing unchecked.
- Rate limits per minute: `rate_limits` with `requests_per_minute` and
  `tokens_per_minute`, per agent or per user, as token buckets. Refusals
  are HTTP 429 `rate_limited` with `Retry-After`, or JSON-RPC -32008;
  event `rate_limit.exceeded`.
- Audit-only mode: `enforcement.audit_only` lists `policy`,
  `tool_pinning`, `quotas`, `rate_limits`, `guardrails` or `all`. Denials
  in those areas are recorded with `audit_only: true` and reported in
  `X-Agent-Would-Deny`; the call goes ahead and nothing is hidden from
  `tools/list`.
- Budget alerts: `alerts.thresholds` (fractions such as 0.5, 0.8, 1) for
  run dollar and token budgets and every quota limit. Each crossing is a
  `budget.alert` event and, with `alerts.webhook`, a JSON POST.
- OTLP export: `ledger.otlp.endpoint` sends every ledger event as an OTLP
  log record and every call as a span with OpenTelemetry GenAI attributes
  (`gen_ai.operation.name`, `gen_ai.request.model`,
  `gen_ai.usage.input_tokens`, `gen_ai.tool.name`, `gen_ai.agent.id`),
  parented to the caller's `traceparent`.
- Guardrail `detector: prompt_injection`, a built-in heuristic for common
  injection phrasings in prompts and tool results.
- Retries for models and services: `retry: {attempts, backoff,
  max_backoff, on_status}`. Exponential backoff, `Retry-After` honored,
  fails fast when the upstream asks for longer than `max_backoff`. Retries
  stay inside one run step and are recorded as `retries` on the call.
- Routed models: `targets: [{model, weight}]` sends each run to one target
  by weight and keeps it there (affinity `none` draws per call). The
  ledger records `routed_from`.
- Guardrail checks: `guardrails.checks` with `regex`, `contains` or a
  `webhook`, at `llm_input`, `llm_output`, `tool_args` and `tool_result`,
  with action `deny` or `log`. Denials are HTTP 400 `guardrail_denied` or
  JSON-RPC -32007; events `guardrail.blocked` and `guardrail.flagged`
  never copy the checked text.
- Response cache per model: `cache: {ttl, max_entries}` for identical
  non-streaming requests from the same agent. `X-Agent-Cache` reports hit
  or miss; `Cache-Control: no-cache` skips it.
- Quotas per agent or per end user over UTC calendar windows (minute, hour,
  day, month): requests, tokens and dollars. Calls over quota get HTTP 429
  with `Retry-After`, or JSON-RPC error -32006 for MCP; usage is listed at
  `GET /quotas` on the admin API.
- MCP tool pinning: each tool definition in `tools/list` is hashed and
  pinned on first use (or from configuration in strict mode). A tool whose
  definition changes is hidden and its calls are refused until an operator
  approves it through `POST /mcp/{server}/tools/{tool}/approve`.
- Run governor: per-run limits on steps, tool calls, tokens, cost, duration
  and delegation depth.
- Loop detection for repeated calls, call cycles and consecutive failures.
- OpenAI-compatible LLM proxy with streaming, run affinity, DNS discovery,
  backend failover and fallback models.
- MCP (Streamable HTTP) proxy with tool policy, filtered `tools/list`,
  human approval and idempotent replay of side-effecting tools.
- A2A proxy that admits delegated agents into the caller's run.
- PII redaction for external models.
- Append-only JSON Lines ledger, admin API and Prometheus metrics.
- Context-window handling: fallback to a larger model, opt-in trimming of
  the oldest turns, and OpenAI's `context_length_exceeded` error when nothing
  fits. Overflows no longer halt a run.
- `-version` flag.
- JWT authentication for agents (`auth.mode: jwt`), designed for projected
  Kubernetes service-account tokens verified against the EKS OIDC issuer.
- End-user token verification (`user_auth`): runs are bound to one verified
  user, delegated agents inherit it, and the unverified `X-Agent-User`
  header is ignored.
- `/readyz`, which fails while signing keys cannot be fetched.
- `metrics_listen`: a separate, unauthenticated, read-only metrics listener.
- Helm chart (`charts/agentgw`) with helm-unittest tests, a values schema,
  and signed OCI publishing on release.
- Property-based tests (rapid) and a fuzz target for token verification.
- Governed inference services (`services`, `POST /services/<name>/<path>`)
  for non-chat NIMs: document parsing (multipart), OCR, page and table
  detection, embeddings and reranking. Default-deny per agent, path
  allow-lists, per-call pricing, failover, run budgets and loop detection.
- `context_overflow: summarize`: a summarizer model compresses the oldest
  turns; falls back to trimming if the summarizer fails. Summary cost is
  charged to the run.
- Amazon Cognito machine-to-machine tokens: `audience_claim: client_id` and
  `required_scopes` (read from `scope` or `scp`).
- Examples: an NVIDIA NIM stack (`examples/nvidia-nim-values.yaml`) and a
  NetworkPolicy that lets agents talk only through agentgw.

### Fixed

- Trimming reserved space for an empty note, so a trimmed prompt could
  exceed its budget by the size of the note. Found by a property test.
- Community files, CI, security scanning and release automation.
- Release checksums are signed with a Cosign Sigstore bundle.

### Security

- Models marked `external: true` no longer receive `X-Agent-Run-ID`,
  `X-Agent-ID` or `X-Agent-User`, so internal run, agent and end-user IDs
  stay inside the trust boundary; they get only `traceparent`. Internal
  models still receive all run headers.
- The A2A proxy rejects `.` and `..` path segments.
- The ledger file is created with mode 0600.
- Only asymmetric JWT algorithms are accepted; `none` and HMAC key-confusion
  tokens are rejected. Tokens larger than 16 KB are rejected before parsing.
- Key refetches for unknown key IDs are rate-limited per issuer, so forged
  tokens cannot make the gateway flood an identity provider.
- User and agent credentials are never forwarded to MCP servers or peer agents.

[Unreleased]: https://github.com/DevOpsArchaeologist/agent-control-plane/commits/main
