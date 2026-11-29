# Benchmarks

How much latency agentgw adds to a model call, and how to measure it on
your own hardware.

## Result

**agentgw adds tens of microseconds at p50 and under 0.3 ms at p99** in
both environments measured so far. Turning on rate limits, quotas, loop
detection and a guardrail check adds about 1 µs more.

Each row is the median of 10 rounds of 5,000 sequential chat completions,
with the lowest and highest round in brackets. Every request starts a new
run. Measured on November 28, 2026.

**Linux, GitHub-hosted `ubuntu-latest` runner, 2 vCPUs** (the `Benchmark`
workflow):

| Path | p50 | p99 |
|---|---|---|
| Straight to the model | 16.3 µs (16.1–16.5) | 61 µs (54–65) |
| Through agentgw, default config | 57.1 µs (55.0–58.9) | 274 µs (263–303) |
| Through agentgw, every per-call control on | 56.8 µs (55.9–95.6) | 289 µs (274–328) |

Added by agentgw: about 41 µs at p50 and 215 µs at p99.

**Apple Silicon Mac, Linux arm64 container with 4 CPUs:**

| Path | p50 | p99 |
|---|---|---|
| Straight to the model | 9.7 µs (9.5–10.2) | 59 µs (53–61) |
| Through agentgw, default config | 32.9 µs (32.4–33.3) | 89 µs (84–208) |
| Through agentgw, every per-call control on | 33.8 µs (33.2–34.4) | 89 µs (85–192) |

Added by agentgw: about 23 µs at p50 and 30 µs at p99.

The p99 depends heavily on spare CPU. The benchmark client, the gateway
and the stand-in model all run on the same machine, so on 2 shared vCPUs
they compete for the CPU and the tail grows. A gateway with its own cores,
as in a Kubernetes pod with CPU requests, sits closer to the 4-CPU
numbers. Measure on your own nodes before relying on a tail figure.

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
- **Machines:** a GitHub-hosted `ubuntu-latest` runner with 2 vCPUs
  (`.github/workflows/bench.yml`), and an Apple Silicon Mac running Go
  1.27.4 in a Linux arm64 container limited to 4 CPUs.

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

The `Benchmark` workflow runs the same command on every pull request that
touches the gateway and writes the medians to the job summary; it can
also be started by hand from the Actions tab.

The numbers in `p50-µs` and `p99-µs` are per request. Subtract the
`BenchmarkOverheadDirect` line from a gateway line to get the overhead.
