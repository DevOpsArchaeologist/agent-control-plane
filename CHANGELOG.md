# Changelog

All notable changes to this project are documented here.
The format follows [Keep a Changelog](https://keepachangelog.com/en/1.1.0/),
and the project uses [Semantic Versioning](https://semver.org/spec/v2.0.0.html).

## [Unreleased]

### Added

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
- Community files, CI, security scanning and release automation.

### Security

- The A2A proxy rejects `.` and `..` path segments.
- The ledger file is created with mode 0600.

[Unreleased]: https://github.com/DevOpsArchaeologist/agent-control-plane/commits/main
