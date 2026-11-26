# Containers on Amazon EKS

```mermaid
C4Container
  title Container diagram for agentgw on Amazon EKS

  Person(user, "End user", "Uses an AI-powered application")
  System_Ext(idp, "Identity providers", "EKS OIDC issuer, corporate IdP")
  System_Ext(hosted, "Hosted model APIs", "Fallback models")

  System_Boundary(cluster, "EKS cluster") {
    Container(ingress, "Ingress", "ALB or Contour", "TLS, user sign-in, routing")
    Container(agentSvc, "Agent services", "Python or TypeScript", "Plan and act for users")
    Container(gateway, "agentgw", "Go, Helm chart", "Budgets, loops, policy, audit")
    Container(vllm, "Model servers", "NVIDIA NIM or vLLM", "Nemotron chat and summarizer models")
    Container(docai, "Document AI services", "NVIDIA NIM", "Parse, OCR, tables, embeddings, rerank")
    Container(mcp, "MCP tool servers", "MCP over HTTP", "KDB-X data, Tavily search")
    Container(prometheus, "Prometheus", "kube-prometheus-stack", "Metrics and alerts")
    Container(logs, "Log pipeline", "Fluent Bit", "Ships the audit ledger")
  }

  Rel(user, ingress, "Calls the application through", "HTTPS")
  Rel(ingress, agentSvc, "Routes requests to", "HTTP")
  Rel(agentSvc, gateway, "Calls models, tools and peers through", "HTTP, service-account JWT")
  Rel(gateway, idp, "Fetches signing keys from", "OIDC, JWKS")
  Rel(gateway, vllm, "Routes completions, one pod per run, to", "OpenAI API")
  Rel(gateway, hosted, "Falls back to", "HTTPS")
  Rel(gateway, docai, "Forwards permitted service calls to", "HTTP, multipart")
  Rel(gateway, mcp, "Forwards permitted tool calls to", "MCP")
  Rel(prometheus, gateway, "Scrapes metrics from", "HTTP /metrics")
  Rel(logs, gateway, "Collects audit events from", "stdout, JSON Lines")
```
