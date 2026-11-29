# Deployment on Amazon EKS

```mermaid
C4Deployment
  title Deployment diagram for agentgw on Amazon EKS

  Deployment_Node(aws, "AWS account", "us-east-1") {
    Deployment_Node(eks, "Amazon EKS cluster", "Kubernetes 1.31+") {
      Deployment_Node(nsAgents, "Namespace agents", "Kubernetes namespace") {
        Container(agentPod, "Agent pod", "Deployment", "Projected token, audience agentgw")
      }
      Deployment_Node(nsGateway, "Namespace agentgw", "Helm release") {
        Container(gatewayPod, "agentgw pod", "Deployment, 1+ replicas", "Non-root; Redis-shared run and quota state when scaled")
      }
      Deployment_Node(nsInference, "Namespace inference", "Karpenter GPU NodePool") {
        Container(vllmPods, "vLLM pods", "Headless Service", "One KV cache per pod")
      }
      Deployment_Node(nsTools, "Namespace tools", "Kubernetes namespace") {
        Container(mcpPods, "MCP servers", "Deployments", "Tool backends")
      }
    }
    Deployment_Node(oidc, "EKS OIDC issuer", "AWS managed") {
      Container(jwks, "Discovery and JWKS", "HTTPS", "Service-account signing keys")
    }
  }

  Rel(agentPod, gatewayPod, "Calls with a service-account JWT", "HTTP 8080")
  Rel(gatewayPod, jwks, "Fetches and caches signing keys from", "HTTPS")
  Rel(gatewayPod, vllmPods, "Routes to pod IPs found by DNS", "HTTP 8000")
  Rel(gatewayPod, mcpPods, "Forwards permitted tool calls to", "HTTP")
```

The chart defaults to one replica with in-memory run, quota and rate limit state. For
multiple replicas, configure `state.redis.url_env` and inject the Redis URL
from a Kubernetes Secret; readiness and governed operations depend on Redis,
unless routes are set to fail open (ADR 16).
