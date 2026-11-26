# One governed model call

```mermaid
sequenceDiagram
  autonumber
  participant A as Agent pod
  participant G as agentgw
  participant I as Identity providers
  participant M as vLLM pod for this run
  participant L as Audit ledger

  A->>G: POST /v1/chat/completions with service-account token, user token, run ID
  G->>I: Fetch signing keys on first use, then cache for 1 hour
  I-->>G: JWKS
  G->>G: Verify agent token and map its subject to an agent
  G->>G: Verify user token and bind the run to that user
  G->>G: Check model policy, run budget and loop detector
  alt Run halted or budget spent
    G-->>A: 429 run_halted
  else Allowed
    G->>M: Forward the request
    M-->>G: Completion and token usage
    G->>G: Add the cost to the run and check budgets
    G->>L: Record an llm.call event with run, agent, user, tokens and cost
    G-->>A: Completion with run ID and step headers
  end
```

Tool calls (MCP) and delegations (A2A) follow the same path. Tool calls add
the tool policy, human approval and replay of side-effecting calls.
