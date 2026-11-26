# Security Policy

agentgw sits in the path of agent traffic and holds model and tool
credentials, so we treat security reports as our top priority.

## Supported versions

Before 1.0, only the latest minor release receives security fixes.

| Version | Supported |
|---|---|
| latest `0.x` release | Yes |
| older releases | No |

## Reporting a vulnerability

**Do not open a public issue, discussion or pull request.**

Report privately through GitHub:
[**Report a vulnerability**](https://github.com/DevOpsArchaeologist/agent-control-plane/security/advisories/new).

Please include:

- the affected version or commit
- your configuration, with secrets removed
- steps to reproduce, and the impact you observed

## What to expect

| Step | Target |
|---|---|
| Acknowledge the report | 3 business days |
| Confirm the issue and assess severity | 10 business days |
| Release a fix for critical or high severity issues | 30 days |

We will keep you informed, credit you in the advisory unless you ask us not
to, and agree on a disclosure date with you. We follow coordinated
disclosure and publish a GitHub Security Advisory with a CVE when one applies.

## Scope

In scope: authentication bypass (including JWT verification flaws),
cross-user access to a run, run or budget isolation failures (for
example, one agent using another agent's run), policy bypass, credential
leakage to upstreams or logs, request smuggling, and SSRF through the proxy.

Out of scope: vulnerabilities in upstream models, MCP servers or agents that
agentgw proxies to, and findings that need a malicious operator config.

## Verifying releases

Release container images are signed with Sigstore cosign (keyless) and ship
with an SPDX SBOM. Verify an image with:

```bash
cosign verify ghcr.io/devopsarchaeologist/agentgw:<tag> \
  --certificate-identity-regexp '^https://github.com/DevOpsArchaeologist/agent-control-plane/' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
```
