# Deployment on Amazon EKS

```mermaid
C4Deployment
  title Agent workflow deployment on Amazon EKS

  Deployment_Node(aws, "AWS account", "us-east-1") {
    Deployment_Node(eks, "Amazon EKS cluster", "Kubernetes 1.31+") {
      Deployment_Node(nsIngress, "Ingress", "AWS Load Balancer Controller or Gateway API") {
        Container(ingress, "Application ingress", "Kubernetes Service", "Routes user requests to the orchestrator")
      }
      Deployment_Node(nsAgents, "Namespace agents", "Kubernetes namespace") {
        Container(orchestrator, "orchestrator", "Deployment", "Plans the task; delegates to query-refiner, doc-parser, text2sql and summarizer")
        Container(queryRefiner, "query-refiner", "Deployment", "Rewrites the question; calls Nemotron Super 49B through agentgw")
        Container(docParser, "doc-parser", "Deployment", "Calls NIM page-elements, table-structure and OCR services through agentgw")
        Container(text2sql, "text2sql", "Deployment", "Calls gpt-oss-120b, KDB-X MCP and Tavily MCP through agentgw")
        Container(summarizer, "summarizer", "Deployment", "Calls hosted GPT-5 mini through agentgw")
      }
      Deployment_Node(nsGateway, "Namespace agentgw", "Helm release") {
        Container(gatewayPod, "agentgw service", "Deployment, 1+ replicas", "Identity, run budgets, policy, A2A routing, model and tool governance, audit")
      }
      Deployment_Node(nsInference, "Namespace inference", "Karpenter GPU NodePool") {
        Container(nimChat, "NVIDIA NIM chat models", "Kubernetes Services", "Nemotron 3.5 Super, Nemotron Super 49B and gpt-oss-120b")
        Container(nimDocAI, "NVIDIA NIM Document AI", "Kubernetes Services", "page-elements, table-structure and Nemotron OCR")
      }
      Deployment_Node(nsTools, "Namespace tools", "Kubernetes namespace") {
        Container(kdbx, "KDB-X MCP server", "Deployment", "kdbx_run_sql_query, called by text2sql")
        Container(tavily, "Tavily MCP server", "Deployment", "tavily_search, called by text2sql")
      }
      Deployment_Node(nsOps, "Namespace operations", "Kubernetes namespace") {
        Container(redis, "Redis", "State service", "Shared run, budget, approval and quota state when configured")
        Container(prometheus, "Prometheus", "Monitoring service", "Scrapes agentgw metrics")
        Container(otel, "OTLP collector", "Telemetry service", "Receives run traces and audit telemetry")
      }
    }
    Deployment_Node(oidc, "EKS OIDC issuer", "AWS managed") {
      Container(jwks, "Discovery and JWKS", "HTTPS", "Service-account signing keys")
    }
  }
  System_Ext(openai, "OpenAI API", "Hosted GPT-5 mini used by summarizer")

  Rel(ingress, orchestrator, "Routes user task to", "HTTP")
  Rel(orchestrator, gatewayPod, "Sends model and A2A delegation calls through", "HTTP")
  Rel(gatewayPod, queryRefiner, "Dispatches A2A delegation to", "HTTP")
  Rel(gatewayPod, docParser, "Dispatches A2A delegation to", "HTTP")
  Rel(gatewayPod, text2sql, "Dispatches A2A delegation to", "HTTP")
  Rel(gatewayPod, summarizer, "Dispatches A2A delegation to", "HTTP")
  Rel(queryRefiner, gatewayPod, "Requests Nemotron Super 49B through", "HTTP")
  Rel(docParser, gatewayPod, "Requests page-elements, table-structure and OCR through", "HTTP")
  Rel(text2sql, gatewayPod, "Requests NIM model and MCP calls through", "HTTP")
  Rel(summarizer, gatewayPod, "Requests GPT-5 mini through", "HTTP")
  Rel(gatewayPod, jwks, "Fetches and caches signing keys from", "HTTPS")
  Rel(gatewayPod, nimChat, "Routes Nemotron and gpt-oss model calls to", "OpenAI-compatible HTTP")
  Rel(gatewayPod, nimDocAI, "Forwards permitted document AI calls to", "HTTP")
  Rel(gatewayPod, kdbx, "Forwards permitted SQL query tool calls to", "MCP over HTTP")
  Rel(gatewayPod, tavily, "Forwards permitted search tool calls to", "MCP over HTTP")
  Rel(gatewayPod, openai, "Routes hosted summarizer model call to", "HTTPS")
  Rel(gatewayPod, redis, "Shares run state when configured", "Redis")
  Rel(prometheus, gatewayPod, "Scrapes metrics from", "HTTP /metrics")
  Rel(gatewayPod, otel, "Exports run telemetry to", "OTLP")
```

The agent names and directed call paths match [`demo/demo.yaml`](../../demo/demo.yaml)
and [`demo/demo-lib.sh`](../../demo/demo-lib.sh). The runnable demo uses stand-in
upstreams for models, tools and peer agents; live replica counts and service
addresses are deployment-specific.

The chart defaults to one replica with in-memory run, quota and rate limit state. For
multiple replicas, configure `state.redis.url_env` and inject the Redis URL
from a Kubernetes Secret; readiness and governed operations depend on Redis,
unless routes are set to fail open (ADR 16).
