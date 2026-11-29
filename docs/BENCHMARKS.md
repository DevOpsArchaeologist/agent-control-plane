# Benchmarks

How much latency agentgw adds to a model call, and how to measure it on
your own hardware.

## Result

Measured on November 28, 2026: 10 rounds of 5,000 sequential chat
completions each. Every request starts a new run. The table shows the
median of the 10 rounds, with the lowest and highest round in brackets.

| Path | p50 | p99 |
|---|---|---|
| Straight to the model | 9.7 µs (9.5–10.2) | 59 µs (53–61) |
| Through agentgw, default config | 32.9 µs (32.4–33.3) | 89 µs (84–208) |
| Through agentgw, every per-call control on | 33.8 µs (33.2–34.4) | 89 µs (85–192) |

**agentgw adds about 23 µs at p50 and about 30 µs at p99.** Turning on
rate limits, quotas, loop detection and a guardrail check adds about 1 µs
more. The p99 is sensitive to other work on the machine: in an earlier
session on the same laptop, single rounds reached 92 µs at p50 and 680 µs
at p99. Run `make bench` on an idle machine, or on your own nodes.

For scale, a self-hosted model usually takes tens to hundreds of
milliseconds to return its first token, so the gateway adds well under
0.1% to a model call.

## What was measured

- **Model:** an HTTP server on the same host that returns a fixed chat
  completion straight away. Its own latency is the "straight to the
  model" row.
- **Gateway:** an in-process agentgw built from this repository, on
  loopback HTTP with keep-alive connections, as in `internal/gateway/bench_test.go`.
- **Every per-call control** means run budgets and loop detection, a rate
  limit, a daily quota and a regex guardrail check on the prompt, with
  limits high enough never to refuse.
- **Machine:** Apple Silicon Mac, Go 1.27.4 in a Linux arm64 container
  limited to 4 CPUs.

## What it leaves out

These add latency in real deployments and are not in the numbers above:

- **Network hops** between the agent, the gateway and the model.
- **Redis shared state.** With `state.redis`, each call adds Redis round
  trips for run state, quotas and rate limits; expect your Redis latency
  for each one.
- **The ledger file.** The benchmark keeps the ledger in memory; a JSON
  Lines file or OTLP export adds a write per event.
- **Work that depends on the request:** PII redaction for external
  models, webhook guardrails, summarizing long sessions, retries and
  fallbacks.
- **Concurrency.** Requests are sent one at a time; this measures added
  latency, not throughput.

## Run it yourself

```bash
make bench
```

The numbers in `p50-µs` and `p99-µs` are per request. Subtract the
`BenchmarkOverheadDirect` line from a gateway line to get the overhead.
