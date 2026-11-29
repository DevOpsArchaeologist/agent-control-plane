# Working on agentgw with Claude Code

Context for a Claude Code session picking up this work. Read it before
making changes.

## The two repositories

- `DevOpsArchaeologist/agent-control-plane` (private, this repository):
  the Go gateway. Changes go on a branch and a pull request for the
  maintainer, Asis Sethi, to review. Never push to `main`.
- `DevOpsArchaeologist/agentgw` (public): the website on GitHub Pages
  (`index.html`, the `sim.js` simulator with its tests, `ROADMAP.md`).
  Pushing to its `main` publishes the site.

## Identity and pushing

- Work through the `DevOpsArchaeologist` GitHub login. Check
  `gh auth status` before pushing, and sign in with `gh auth login` if
  it is missing.
- Commit as `Asis Sethi <79104684+DevOpsArchaeologist@users.noreply.github.com>`,
  set per repository with `git config user.name` and `user.email`.
- Push through that login with
  `git -c credential.helper= -c 'credential.helper=!gh auth git-credential' push`.
- **Never add AI attribution:** no `Co-Authored-By: Claude ...` in commits,
  no "Generated with Claude Code" line in pull requests, issues or
  comments. When squash-merging, write the final message so no such line
  reaches `main`.
- Leave the CLA box and `Signed-off-by` lines in pull requests to Asis;
  they are his legal statements. Asis decides how the CLA applies to this
  work.
- Merge a pull request only when the user asks, and only after every CI
  check passes. The repository allows squash merges only.

## Building and testing

There may be no Go toolchain on the machine. Run everything in Docker,
with the same versions as CI:

```bash
docker run --rm -v "$PWD":/src -w /src golang:1.27 go test -race ./...
docker run --rm -v "$PWD":/src -w /src golangci/golangci-lint:v2.15.0 golangci-lint run ./...
```

Follow `CONTRIBUTING.md`: a failing test first, property tests (rapid)
where a behavior holds for many inputs, `CHANGELOG.md` under Unreleased,
and an ADR in `docs/adr/` for design decisions. Check that a new test
fails when the code it guards is disabled.

## Keeping the website accurate

The website is for investors and design partners, so it must match this
code. Before changing `sim.js` or any feature or roadmap text on the site,
check the behavior here. Facts confirmed so far:

- Audit-only covers policy, tool pinning, quotas, rate limits and
  guardrails. Run budgets, loop detection and delegation depth always
  enforce.
- A halted run answers 429 `run_halted` with the body
  `{"error":{"code","message","type"}}`; the budget halt reason is
  `max_cost_usd exceeded`.
- Delegation past the depth limit is a 403 `run_access_denied` refusal,
  not a halt.
- A repeated side-effecting tool call is replayed (`tool.dedup`), never
  sent twice.

Never put funding figures, traction or investor logos on the site that
the user has not provided.

## Where the work stands (2026-11-29)

- Merged: shared rate limits (#11), the overhead benchmark (#12), running
  without Kubernetes (#13), hosted providers through OpenAI-compatible
  endpoints (#14), the native Anthropic Messages API (#15), the native
  Bedrock Converse API (#16) and SigV4 signing for Bedrock (#17).
- Open: the per-route failure mode when shared state is down (#18), and
  this file (#19).
- Not yet checked against the real services: the Anthropic and Bedrock
  adapters and SigV4 signing. One live call each, regular and streaming,
  is the next check; it needs keys the user holds.
- Next on the roadmap: supply-chain proof (a software bill of materials
  and signed build provenance), then rules across a whole task (for
  example, no outbound email after reading customer records).
- Waiting on people: Asis's decision on the CLA, a contact email for the
  website's investor section, and funding-round details before a pitch
  deck.
