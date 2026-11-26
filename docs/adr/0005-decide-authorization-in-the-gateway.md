# 5. Decide authorization in the gateway, not in a remote policy function

- Status: Accepted
- Date: 2026-11-25

## Context

A common agent-platform design puts a policy enforcement point (an internal
agent gateway) in front of agents and asks a shared remote policy decision
function (for example an AWS Lambda authorizer) to allow or deny each call.
That keeps authorization logic out of agent code, but:

- every agent-to-agent call pays a network hop and a function invocation,
  and the function becomes a shared dependency for all agent traffic;
- the decision sees caller, target and action, but not the request body or
  the response, so it cannot enforce run budgets, tool arguments, loop
  detection, approvals or replay;
- policy lives in function code instead of reviewed configuration.

## Decision

agentgw is both the enforcement point and the decision point. It verifies
agent and user tokens locally against cached signing keys (EKS OIDC, Amazon
Cognito, Microsoft Entra ID) and evaluates policy in process from its
configuration, which is managed through GitOps like any other manifest.

## Consequences

- No per-call network hop for authorization; decisions use the request and
  response, and the run's state.
- Policy changes ship as reviewed configuration and restart the pod (the
  chart rolls it on config change).
- The policy language is agentgw's YAML today. Cedar policies (as used by
  Amazon Verified Permissions) are a candidate if richer rules are needed.
- Kubernetes NetworkPolicy must still ensure agents reach each other only
  through agentgw.
