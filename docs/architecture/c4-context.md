# System context

```mermaid
C4Context
  title System Context diagram for agentgw

  Person(user, "End user", "Asks an agent to do a task")
  Person(operator, "Platform operator", "Sets policy, halts runs, approves calls")
  System_Ext(agents, "AI agents", "LangGraph, CrewAI or custom services")
  System(agentgw, "agentgw", "Governs every call of an agent run")
  System_Ext(idp, "Identity providers", "EKS OIDC issuer and corporate IdP")
  System_Ext(models, "Model servers", "vLLM, NIM and hosted model APIs")
  System_Ext(tools, "MCP tool servers", "Jira, CRM, databases")
  System_Ext(observability, "Observability", "Prometheus and log pipeline")

  Rel(user, agents, "Requests tasks from", "HTTPS")
  Rel(agents, agentgw, "Sends model, tool and delegation calls through", "OpenAI API, MCP, A2A")
  Rel(agentgw, idp, "Fetches token signing keys from", "OIDC discovery, JWKS")
  Rel(agentgw, models, "Routes completions to", "OpenAI API")
  Rel(agentgw, tools, "Forwards permitted tool calls to", "MCP Streamable HTTP")
  Rel(operator, agentgw, "Halts runs and approves calls through", "Admin API")
  Rel(agentgw, observability, "Exports metrics and audit events to", "Prometheus, JSON Lines")
```

agentgw also forwards A2A delegations from one agent to another. The
delegated agent joins the caller's run and shares its budget.
