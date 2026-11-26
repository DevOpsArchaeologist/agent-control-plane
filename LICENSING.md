# Licensing

agentgw is open core, the same model Kong and LiteLLM use.

| Part | Where | License | Who can use it |
|---|---|---|---|
| **agentgw core** | This repository | [Apache License 2.0](LICENSE) | Anyone, for any purpose, free |
| **agentgw Enterprise** | A separate private repository | Commercial license | Customers with a signed agreement |
| **The name and logo** | Everywhere | [Trademark policy](TRADEMARKS.md) | Not licensed by Apache 2.0 |

All of the core is copyright Asis Sethi (see [NOTICE](NOTICE)).

## What goes where

The rule: a feature that **one team needs to run agentgw safely in
production** goes in the core. A feature that **a large organization needs
to manage many teams** goes in Enterprise.

| Core (Apache 2.0) | Enterprise (commercial) |
|---|---|
| Everything that exists today: run budgets, loop detection, policy, approvals, replay, tool pinning, quotas, identity, A2A, cost tracking, the ledger, the admin API, the Helm chart | Admin console |
| High availability with shared run state (planned) | Single sign-on and SCIM for the console |
| Guardrail hooks, OpenTelemetry (planned) | SIEM export and long-term ledger retention |
| | Role-based access across teams and tenants |
| | Support and service-level agreements |

Code never moves from the core to Enterprise. Once a feature ships under
Apache 2.0, it stays there.

## Keeping the two apart

- Enterprise source files carry the header
  `Licensed under the agentgw Enterprise License`. `make headers`, which
  CI runs, fails if any file in this repository contains it.
- Every Go file here must carry the Apache header, which `goheader`
  enforces.

## Contributions

Contributors sign the [Contributor License Agreement](CLA.md) before a
pull request is merged. It lets the project relicense contributions and
ship them in Enterprise, while contributors keep the copyright in their
own work.
