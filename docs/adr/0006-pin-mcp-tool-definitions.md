# 6. Pin MCP tool definitions

- Status: Accepted
- Date: 2026-11-26

## Context

An MCP tool's name, description and input schema are sent to the model as
instructions. A server that changes them can steer every agent that lists
the tool. This is tool poisoning, and when the change comes after the tool
was reviewed it is called a rug pull. OWASP lists it as MCP03 in its MCP
Top 10. Invariant Labs showed descriptions can change after a user
approves a tool. Gateways we checked in November 2026 filter tools by
name, but none documents detecting a changed definition.

The exposure is large. The official MCP SDKs passed 97 million monthly
downloads in December 2025, and most agents built on MCP connect to
servers their operators did not write.

## Decision

agentgw hashes each tool definition it relays in `tools/list` (SHA-256
over canonical JSON, ignoring `_meta`) and compares it with a pin:

- `trust_on_first_use` (default): the first definition seen is pinned.
- `strict`: only hashes listed in the configuration are trusted.
- `off`: no pinning.

A tool whose definition does not match its pin is removed from
`tools/list`, its `tools/call` requests are refused with JSON-RPC error
-32005 without reaching the server, and a `tool.pin_mismatch` event is
recorded. An operator reviews the change with `GET /mcp/{server}/tools`
and accepts it with `POST /mcp/{server}/tools/{tool}/approve`.

## Consequences

- A changed description never reaches a model through agentgw.
- Legitimate server upgrades that change a tool need an approval. This is
  the point of the feature, but it adds a step to upgrades.
- Pins learned on first use, and approvals, are held in memory and reset
  on restart. Put hashes in `tool_pinning.pins` to keep them.
- Pinning checks the definition only. A server that keeps the same
  definition but changes what the tool does (as the malicious
  `postmark-mcp` package did in 2025) is not detected. Scanning tool
  arguments and results is separate work.
