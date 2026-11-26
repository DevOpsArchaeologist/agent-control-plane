# 3. Verify agent and user identity with JWTs

- Status: Accepted
- Date: 2026-11-25

## Context

Agents authenticated with static API keys, and the end user was an
unverified `X-Agent-User` header. On Kubernetes, static keys must be
created, distributed and rotated by hand, and an unverified user header lets
any agent claim to act for anyone. Large adopters report the same gap:
execution context (the originating user and intermediate agents) is lost
across agent hops.

## Decision

1. **Agents sign in with JWTs** (`auth.mode: jwt`). On EKS these are
   projected service-account tokens with audience `agentgw`, verified against
   the cluster's OIDC issuer, the same issuer IRSA uses. The token's `sub`
   claim (`system:serviceaccount:<ns>:<name>`) maps to an agent through
   `agents[].jwt_subject`. No static keys, and kubelet rotates the tokens.
2. **End users are verified too** (`user_auth`). Agents forward the user's
   identity-provider token in `X-Agent-User-Token`. The configured claim
   (for example `email`) becomes the run's user, and the unverified
   `X-Agent-User` header is ignored.
3. **A run belongs to one user.** A verified caller with a different user is
   rejected. Delegated agents may omit the user token and act for the run's
   user, because the gateway itself tracked the delegation.
4. **Tokens never leave the gateway.** User and agent credentials are
   stripped before calls reach MCP servers, peer agents or models.
5. **Verification uses go-jose** (the JOSE library Kubernetes uses) with an
   asymmetric-only algorithm allowlist, `exp` required, 60 seconds of clock
   skew, and a 16 KB size limit. Keys come from OIDC discovery or a
   configured `jwks_url`. They are cached for an hour, refetched at most
   every 30 seconds when a token names an unknown key, and kept in use if a
   refresh fails.

## Consequences

- `/readyz` fails until signing keys can be fetched, so Kubernetes routes no
  traffic to a pod that cannot verify callers.
- Tools still see agentgw's own credentials, not the user's. Per-user tool
  credentials need RFC 8693 token exchange, which is future work.
- Root agents must send the user token on every call when
  `user_auth.required` is set, like a per-request authorizer.
