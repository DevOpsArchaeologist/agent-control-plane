# agentgw Helm chart

Installs [agentgw](../../README.md), the agent control plane gateway, on
Kubernetes. Tested for Amazon EKS.

## Install

```bash
kubectl create namespace agentgw
kubectl -n agentgw create secret generic agentgw-admin --from-literal=token="$(openssl rand -hex 32)"
helm install agentgw oci://ghcr.io/devopsarchaeologist/charts/agentgw -n agentgw -f values.yaml
```

Start from [`examples/eks-values.yaml`](../../examples/eks-values.yaml).
Rendering fails with instructions if no token issuer is configured.
For multiple replicas, configure Redis shared state and provide its URL
through a Kubernetes Secret:

```yaml
replicaCount: 3
config:
  state:
    redis:
      url_env: AGENTGW_REDIS_URL
envFrom:
  - secretRef:
      name: agentgw-state
```

The secret's `AGENTGW_REDIS_URL` value should use `rediss://` for TLS, for
example `rediss://user:password@redis.example:6379/0`. Run Redis with
appropriate access controls, persistence, and encryption at rest.

The optional agent metadata catalog uses PostgreSQL as its source of truth.
It is a catalog only; it does not provision runtime credentials or gateway
permissions. Scope each gateway instance to one tenant and supply the
database URL through a Kubernetes Secret:

```yaml
config:
  agent_registry:
    database_url_env: AGENTGW_REGISTRY_DATABASE_URL
    tenant_id: market-data
envFrom:
  - secretRef:
      name: agentgw-registry
```

Use a private PostgreSQL endpoint, TLS, backups, and a least-privilege
database role. Schema migrations run at startup; use a controlled migration
step before scaling to multiple replicas. See
[ADR 17](../../docs/adr/0017-persist-agent-registry-in-postgresql.md).

## How agents connect

Agents call `http://agentgw.agentgw.svc:8080` and sign in with a projected
service-account token (audience `agentgw`). The install notes print the
pod-spec snippet. Each agent is listed in `config.agents` with
`jwt_subject: system:serviceaccount:<namespace>:<service-account>`.

## Key values

| Value | Default | Purpose |
|---|---|---|
| `config` | JWT mode, stdout ledger, default budgets | The gateway configuration (`agentgw.yaml`). Name environment variables for secrets; never put secrets here. |
| `envFrom`, `env` | `[]` | Supply model and tool credentials from Kubernetes Secrets. |
| `admin.existingSecret` | `""` | Secret with the admin token. Without it the admin API stays on localhost (use `kubectl port-forward`). |
| `metrics.enabled` / `metrics.serviceMonitor.enabled` | `true` / `false` | Unauthenticated, read-only `/metrics` on port 9091; optional Prometheus Operator ServiceMonitor. |
| `networkPolicy.enabled` | `false` | Admits only `allowedNamespaces` (default: the release namespace). |
| `image.digest` | `""` | Pin the image by digest in production. |
| `replicaCount` | `1` | More than one requires `config.state.redis.url_env`. |

## Calling Amazon Bedrock with an IAM role

For models with `aws_auth: sigv4`, annotate the service account with an
IAM role (IRSA), or create an EKS Pod Identity association for it. See
[docs/model-providers.md](../../docs/model-providers.md#signing-with-aws-credentials).

```yaml
serviceAccount:
  annotations:
    eks.amazonaws.com/role-arn: arn:aws:iam::123456789012:role/agentgw-bedrock
```

## Security defaults

Non-root (UID 65532), read-only root filesystem, all capabilities dropped,
`RuntimeDefault` seccomp, no service-account token mounted, and the pod
restarts when its configuration changes. With Redis configured, run budgets,
delegation, approvals, side-effect replay results, quota usage and rate limits
are shared across replicas. Redis availability is required for readiness and governed
requests, unless some routes set `on_state_unavailable: open`; readiness
then stays up and those routes keep serving without shared state.

## Development

```bash
make chart   # helm lint, helm unittest, kubeconform
```
