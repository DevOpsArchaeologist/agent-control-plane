---
name: enterprise-roadmap-implementation
description: "Implement missing AgentGW enterprise control-plane roadmap capabilities incrementally, reusing existing gateway enforcement and preserving security boundaries."
license: Apache-2.0
---

# AgentGW enterprise roadmap implementation

Use this skill when implementing a capability from the AgentGW enterprise
control-plane roadmap. Implement one cohesive phase at a time; this is not
permission to build the entire roadmap in one unreviewed change.

## Verified implementation baseline

Re-audit the current branch before each task. This snapshot was checked on
2026-12-11 and can become stale.

| Area | Already present | Remaining gap |
|---|---|---|
| Agent definitions | Runtime agents are configured in YAML; revoke/restore endpoints exist. An optional PostgreSQL-backed tenant-scoped metadata catalog now has authenticated CRUD/search and write-audit APIs. | Catalog records do not provision runtime identities or permissions; no ownership/team graph or dependency graph. |
| Identity | API keys, JWT/OIDC verification, Cognito-compatible claims, and user identity fields are supported. | No SPIFFE integration, identity-provider management, credential exchange, or managed short-lived credentials. |
| Authorization | Static agent allow/deny rules and optional OPA/Rego evaluation cover tools, A2A peers, models, services, users, runs, and resources. | Policies are loaded from configuration; there is no managed policy lifecycle, simulation UI, version history, rollback, or policy approval workflow. Preserve current static behavior unless a migration is explicitly designed. |
| Delegation | Run membership and lineage, tenant consistency checks, cycle prevention, depth limits, and shared run budgets are tracked. | No first-class delegated credential, explicit permission attenuation, or delegation expiry lifecycle. |
| MCP/A2A | Protocol proxying, per-agent tool policy, tool-definition pinning, A2A peer policy, and run lineage exist. | Server, tool, and agent discovery are configuration-based; there is no managed registry or complete capability lifecycle. |
| Guardrails and approvals | Configurable checks, prompt-injection heuristics, PII masking, approvals, single-use grants, and side-effect replay protection exist. | No centralized risk policy, approval queue UI, or complete approval expiry/decision workflow. Generic checks are not a complete SQL parser or data-classification system. |
| Observability and cost | Run ledger, Prometheus metrics, OTLP logs/spans, per-run budgets, and per-agent/user quotas exist. | No run-intelligence console/graph or hierarchical team/tenant/model cost governance. |
| Admin experience | A limited authenticated operator API supports runs, halting, approvals, tool pins, quotas, revocation, metrics, and optional catalog metadata. The catalog is scoped to one configured tenant per gateway instance and one admin-token identity. | No full policy/tenant administration console or multi-user RBAC. The public website's interactive traffic view is a browser simulation, not live run data. |
| Deployment | Docker Compose, a Kubernetes Helm chart, EKS examples, AWS ECS deployment material, and provider integrations exist. | No tested Istio Ambient/Envoy ext-authz transparent enforcement or Azure-specific Kubernetes deployment claim. |
| Persistence | Runtime shared state can use Redis; the ledger can use a file and OTLP export; optional catalog records and their write-audit events use PostgreSQL with a versioned startup migration. | No general durable control-plane store beyond the agent catalog; production should run migrations as a controlled step before scaling replicas. |

Useful existing code includes
[`config`](../../../internal/config/config.go),
[`policy`](../../../internal/policy/policy.go),
[`authorization`](../../../internal/authorization/authorization.go),
[`gateway authorization`](../../../internal/gateway/authorization.go),
[`run governor`](../../../internal/governor/governor.go),
[`admin API`](../../../internal/admin/admin.go),
[`tool pinning`](../../../internal/toolpin/toolpin.go),
[`ledger`](../../../internal/ledger/ledger.go),
[`OTLP exporter`](../../../internal/otlp/otlp.go),
[`guardrails`](../../../internal/guardrails/),
[`Docker quick start`](../../../docs/run-without-kubernetes.md), and
[`website simulation`](../../../website/sim.js).

## Implementation sequence

### Phase 0: Re-audit and define the slice

1. Read the relevant code, tests, configuration examples, and docs on the
   current branch. Search for existing APIs before adding one.
2. Classify each requested behavior as implemented, partial, simulated, or
   missing. Never present the website simulation as production enforcement.
3. Define an observable acceptance criterion and the security boundary for
   this slice. Keep existing configuration and API behavior compatible unless
   the request explicitly authorizes a migration.
4. If the work needs a new durable store, identity contract, or network
   enforcement point, write a short ADR and get the architecture decision
   before selecting a database, token format, or proxy integration.

### Phase 1: Complete registry and tenant-safe resource foundation

1. Design agent, organization, team, environment, capability, and relationship
   records. Include tenant ownership from the first schema/API version, even
   if full tenant administration is delivered later.
2. Choose a durable store through an ADR; Redis run state is not automatically
   the right source of truth for registry or policy records. Define migrations,
   validation, uniqueness, concurrency, and backup expectations.
3. Extend the optional PostgreSQL catalog's authenticated, validated APIs for
   ownership, discovery, and dependency queries. Keep static YAML runtime
   identities working until explicit provisioning/synchronization is designed.
4. Scope every read and write by the authenticated operator's tenant. Ignore
   client-supplied tenant identity unless it is independently verified.
5. Add tests for lifecycle transitions, duplicate IDs, malformed input,
   unauthorized access, persistence/restart, and cross-tenant isolation. The
   initial catalog API is one-tenant-per-instance, not shared multi-tenant RBAC.

### Phase 2: Managed authorization and policy lifecycle

1. Reuse the current policy checks and OPA/Rego evaluator behind a replaceable
   interface; do not build a second evaluator.
2. Add policy draft, validate, simulate, approve/publish, version, audit, and
   rollback operations. Simulations must use real evaluation inputs without
   executing the requested action.
3. Bind every decision to the verified user, acting agent, root agent, run,
   delegation chain, tenant, environment, target, action, and policy version.
4. Define explicit default behavior for missing policies and migration from
   existing static rules. Preserve tool/A2A default-deny behavior; do not
   silently broaden model or service access.
5. Test allow, deny, default deny, precedence, tenant/environment boundaries,
   policy errors, simulation parity, publish/rollback, and concurrent updates.

### Phase 3: Verified identity and trusted delegation

1. Keep human, agent, workload, and delegated identities distinct. Establish
   each through verified credentials; never trust identity or delegation
   headers merely because a caller supplied them.
2. Extend the existing run lineage with an explicit, verifiable delegation
   grant: issuer, subject, target, permitted actions/resources, expiry, run,
   and revocation state.
3. Attenuate permissions at each hop. A child must not gain permissions its
   parent lacks. Enforce depth, expiry, audience, tenant, and replay checks.
4. Add OIDC/provider adapters only where they fit the existing verifier.
   Treat SPIFFE, Entra on-behalf-of, and token exchange as separate integrations
   with provider-backed tests, not as claims implied by generic JWT support.
5. Test forged headers, mismatched users, expired/replayed grants, privilege
   escalation, revocation propagation, and Redis/shared-state failure modes.

### Phase 4: MCP/A2A registries and approvals

1. Add managed server, tool, and agent capability records with ownership,
   schema/version, endpoint, status, and change history.
2. Derive authorization from the actual parsed MCP/A2A request. Do not claim
   tool-level enforcement where the gateway cannot identify the tool/action.
3. Reuse tool pinning and existing route policy; make pin changes persistent
   and auditable, with review before a changed definition becomes trusted.
4. Extend approval records with expiry, risk/reason, requester, approver, and
   exact operation binding. Preserve single-use approval and side-effect
   deduplication.
5. Test unauthorized discovery/invocation, changed schemas, expiry, duplicate
   execution, replay, and approval audit records.

### Phase 5: Run intelligence and hierarchical cost

1. Extend the ledger only with data that is safe and necessary. Redact
   sensitive payloads before storage/export; never add raw prompts, arguments,
   or credentials to high-cardinality metric labels.
2. Add parent/child run and operation relationships, outcome, retries, latency,
   policy decisions, approval events, and cost attribution where the runtime
   can measure them accurately.
3. Build run search, filters, timeline, detail, and graph views on authenticated
   APIs. Clearly label estimates and missing telemetry.
4. Add team/tenant/model budgets only after tenant identity and durable
   ownership are enforced in the backend. Define aggregation and delegated
   budget inheritance explicitly.
5. Test event ordering, trace propagation, redaction, pagination, cost
   attribution, and isolation. Keep Prometheus labels bounded.

### Phase 6: Multi-tenancy, RBAC, and credential brokerage

1. Enforce tenant boundaries in every API, state lookup, audit query, export,
   registry operation, and UI request; frontend filtering is not isolation.
2. Add explicit roles and least-privilege permissions for platform,
   security, organization, team, developer, auditor, and read-only users.
3. Add secret-provider adapters only for requested providers. Resolve
   credentials at the runtime boundary; never persist plaintext credentials
   in registry records, traces, or audit events.
4. Test cross-tenant reads/writes, role escalation, rotation, revocation,
   provider outage, and credential redaction.

### Phase 7: Sidecarless enforcement and product surface

1. Begin with a narrow Envoy ext_authz adapter and a threat model. Add Istio
   Ambient/ztunnel/waypoint support only after proving how traffic is forced
   through the decision point.
2. Add deployment examples and tests that demonstrate direct-network bypass
   prevention. Until those pass, label integration as experimental and do not
   claim transparent enforcement.
3. Build the admin console against the authenticated APIs delivered above.
   Keep simulation data visibly separate from live data and errors.
4. Update the public website and docs only to describe verified capabilities.
   Do not add fabricated customer logos, metrics, certifications, or provider
   support claims.

## Required checks for every implementation slice

- Add focused unit and integration tests, including adversarial authorization
  and tenant-isolation cases where applicable.
- Run the smallest relevant tests, then `make check`; for chart/deployment
  changes also run `make chart`.
- Review failure paths, default-deny semantics, identity provenance, audit
  redaction, and bypass routes before calling the feature complete.
- Update `CHANGELOG.md`, README/docs, API/config examples, and architecture
  diagrams when behavior changes.
- Report each roadmap item as **implemented**, **partial**, **demonstration
  only**, **requires external infrastructure**, or **planned**. Do not claim
  production readiness from a simulation or unit test alone.
