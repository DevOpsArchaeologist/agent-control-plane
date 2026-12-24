# 17. Persist the agent catalog in PostgreSQL

- Status: Accepted
- Date: 2026-12-11

## Context

Agent definitions and enforcement policy currently come from YAML. The
operator API can revoke configured agents, but there is no durable,
searchable catalog for agent ownership and application metadata. Redis is
used for shared runtime state; it is not a suitable source of truth for
catalog records, audit history, or relational queries.

Large technology companies use systems designed for their own workloads:
Google published Spanner as a globally distributed relational database;
Meta's 2013 TAO article describes a graph service built over MySQL and
Memcache; AWS provides DynamoDB for high-scale key-value workloads; and
Apple publishes FoundationDB as a distributed transactional key-value
store. These examples do not imply those systems are appropriate or used
for every product at those companies.

AgentGW's first registry workload is modest, tenant-scoped CRUD and search
over agents, applications, lifecycle state, and audit events. The repository
already deploys on AWS ECS and Kubernetes, but has no general control-plane
database.

## Decision

- Use PostgreSQL as the registry system of record. For AWS deployments, use
  RDS for PostgreSQL; consider Aurora PostgreSQL only if measured availability
  or scaling requirements justify it.
- Keep Redis dedicated to shared run, quota, approval, and rate-limit state.
- Make `tenant_id` mandatory in registry rows and all queries. The initial
  operator API is scoped to one configured tenant per gateway instance; it
  must not accept tenant scope from request bodies or query parameters.
- Keep agent runtime authentication and enforcement YAML-backed in this
  first slice. A catalog record does not provision credentials or activate
  an agent in the data plane. A later identity-management phase must design
  and test that integration explicitly.
- Version database schema changes and record catalog writes transactionally.
  Production credentials must use TLS, least privilege, secret injection,
  private network access, and automated backups.
- Do not add a distributed database, a graph database, or a cache-as-database
  until real workload measurements or product requirements justify it.

## Consequences

- PostgreSQL transactions, constraints, and indexes fit tenant-scoped CRUD
  and catalog search without duplicating metadata in Redis.
- Operators must provision PostgreSQL and inject its connection URL through
  a secret before enabling the registry. Existing deployments remain
  unchanged when the registry is not configured.
- The first API has one configured tenant scope and one admin-token identity;
  it is not a complete multi-tenant RBAC console.
- Creating a catalog entry does not make an agent's credentials or permissions
  valid at runtime. Documentation and UI must state this clearly.
- The initial migration runner is part of process startup. Before running
  multiple production replicas, deployment should run migrations as a
  controlled, least-privilege step.

## Public references

- [Google Research: Spanner, Google's globally distributed database](https://research.google/pubs/spanner-googles-globally-distributed-database/)
- [Meta Engineering: TAO: The power of the graph](https://engineering.fb.com/2013/06/25/core-infra/tao-the-power-of-the-graph/)
- [Amazon DynamoDB](https://aws.amazon.com/dynamodb/)
- [Apple FoundationDB](https://github.com/apple/foundationdb)
