# 15. Alert as budgets and quotas fill up

- Status: Accepted
- Date: 2026-11-26

## Context

A run budget or quota that is about to run out should reach a person
before agentgw starts refusing calls. Kong, TrueFoundry, LiteLLM and
Databricks alert at thresholds such as 50%, 80% and 100%.

## Decision

`alerts.thresholds` lists fractions. After each call, agentgw compares
usage before and after the call against every limit that applies: the
run's dollar and token budgets and each quota's request, token and dollar
limits. Each threshold crossed produces one `budget.alert` ledger event
and, with `alerts.webhook`, one JSON POST sent in the background.

## Consequences

- Because alerts fire on crossings, each threshold fires once per run or
  per quota window, however usage is split across calls.
- A slow webhook never delays calls; when its queue is full, alerts are
  dropped from the webhook but stay in the ledger.
