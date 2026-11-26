# Contributing to agentgw

Thank you for your interest in improving agentgw. This guide explains how to
propose changes and what we check before merging them.

By taking part, you agree to follow our [Code of Conduct](CODE_OF_CONDUCT.md).

## Ways to contribute

- **Report a bug** with the [bug report form](https://github.com/DevOpsArchaeologist/agent-control-plane/issues/new?template=bug_report.yml).
- **Propose a feature** with the [feature request form](https://github.com/DevOpsArchaeologist/agent-control-plane/issues/new?template=feature_request.yml).
  For large changes, open an issue first so we can agree on the design before you write code.
- **Report a security issue** privately. Follow [SECURITY.md](SECURITY.md). Do not open a public issue.

## Development setup

You need Go (the version in [`go.mod`](go.mod)), `golangci-lint` v2 and `make`.
Chart changes also need `helm`, the `helm-unittest` plugin and `kubeconform`.

```bash
git clone https://github.com/DevOpsArchaeologist/agent-control-plane.git
cd agent-control-plane
make check   # lint, race tests, vulnerability scan
make chart   # Helm chart lint, unit tests and schema validation
make fuzz    # fuzz the token verifier for 30 seconds
make run     # build and start with examples/agentgw.yaml
```

Run `make help` to list all targets.

## Making a change

1. Fork the repository and create a branch from `main`.
2. Write a test that fails without your change, then make it pass.
   Every behavior change needs a test. Prefer property-based tests
   ([rapid](https://pkg.go.dev/pgregory.net/rapid)) when a behavior holds for
   a whole class of inputs. Gateway behavior is tested end to end
   in [`internal/gateway/gateway_test.go`](internal/gateway/gateway_test.go).
3. Run `make check`. CI runs the same checks.
4. Update [CHANGELOG.md](CHANGELOG.md) under **Unreleased** if users will notice the change.
5. Open a pull request and fill in the template.

### Commit messages

We use [Conventional Commits](https://www.conventionalcommits.org/en/v1.0.0/).
The pull request title must follow it too, because we squash-merge:

```
feat(governor): add per-user budgets
fix(mcp): keep session header on dedup replies
docs: explain run affinity
```

Allowed types: `feat`, `fix`, `docs`, `refactor`, `perf`, `test`, `build`, `ci`, `chore`, `revert`.

### Contributor License Agreement

Before your first pull request is merged, read the
[Contributor License Agreement](CLA.md) and tick the CLA box in the pull
request template. You keep the copyright in your work; the agreement lets
the project relicense it, including in agentgw Enterprise (see
[LICENSING.md](LICENSING.md)).

### Developer Certificate of Origin

Every commit must be signed off to certify the
[Developer Certificate of Origin](https://developercertificate.org/):

```bash
git commit -s -m "fix(router): ..."
```

This adds a `Signed-off-by:` line with your name and email.

### Signed commits

Commits to `main` should be signed, so GitHub shows them as Verified.
SSH signing needs no GPG:

```bash
git config gpg.format ssh
git config user.signingkey ~/.ssh/<your-signing-key>.pub
git config commit.gpgsign true
```

Then add the public key to GitHub as a **signing key** (Settings, SSH and
GPG keys, New SSH key, key type "Signing Key").

### License headers

Every source file starts with a copyright and SPDX header. For Go:

```go
// Copyright 2026 Asis Sethi
// SPDX-License-Identifier: Apache-2.0
```

Scripts, the Makefile and the Dockerfile use `#` instead of `//`. Use the
year the file was created. `make lint` fails if a header is missing.

## Code guidelines

- Follow [Effective Go](https://go.dev/doc/effective_go) and the
  [Go Code Review Comments](https://go.dev/wiki/CodeReviewComments).
- Prefer the standard library. A new dependency needs a reason in the pull request.
- Never log or record secrets, API keys or prompt contents by default.
- The data plane must keep working with its last good configuration if a
  dependency fails ("fail static"). Explain any exception in the pull request.
- Exported identifiers need doc comments.

## Review and merge

- One maintainer approval is required. Maintainers are listed in [MAINTAINERS.md](MAINTAINERS.md).
- All CI checks must pass.
- Pull requests are squash-merged into `main`.

## Releases

Maintainers tag `vX.Y.Z` on `main` following [Semantic Versioning](https://semver.org/).
The release workflow builds binaries and a signed container image, and
attaches checksums and an SBOM.
