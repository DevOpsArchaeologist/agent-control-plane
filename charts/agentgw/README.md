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
| `replicaCount` | `1` | Must be 1 until shared run state ships. |

## Security defaults

Non-root (UID 65532), read-only root filesystem, all capabilities dropped,
`RuntimeDefault` seccomp, no service-account token mounted, and the pod
restarts when its configuration changes.

## Development

```bash
make chart   # helm lint, helm unittest, kubeconform
```
