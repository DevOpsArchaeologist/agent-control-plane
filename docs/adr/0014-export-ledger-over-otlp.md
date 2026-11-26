# 14. Export the ledger over OTLP as logs and GenAI spans

- Status: Accepted
- Date: 2026-11-26

## Context

The ledger was JSON Lines on stdout or a file. Every enterprise gateway we
surveyed exports to a SIEM or an observability backend, and six emit
OpenTelemetry GenAI spans. Security teams want ledger events in their SIEM;
platform teams want agent calls in their traces.

## Decision

`ledger.otlp.endpoint` adds an exporter beside the primary sink. It sends
OTLP/HTTP with JSON encoding, so any OpenTelemetry Collector can route it
to Splunk, Sentinel, Datadog, Elastic or object storage:

- every ledger event as a log record (body is the event type; fields are
  `agentgw.*` attributes; denials, halts and alerts are WARN);
- every model, tool, service and agent call as a span named per the GenAI
  semantic conventions (`chat <model>`, `execute_tool <tool>`,
  `invoke_agent <peer>`), with `gen_ai.*` attributes, timed by the call's
  latency and parented to the caller's `traceparent`.

The exporter is written against the OTLP JSON format, with no SDK
dependency. It batches, never blocks a call, and drops events when its
queue is full; the primary sink still has them.

## Consequences

- The primary JSON Lines sink stays the system of record.
- Spans are built from ledger events after the call, so they carry exactly
  what the ledger records and nothing more.
