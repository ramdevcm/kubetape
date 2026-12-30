# Contributing to kubetape

Thanks for helping. Small, focused pull requests are easiest to review.

## Before you start
- Search existing issues. For anything bigger than a bug fix, open an issue first so we can agree on the approach.
- Security problems: do **not** open an issue. See [SECURITY.md](SECURITY.md).
- By participating you agree to the [Code of Conduct](CODE_OF_CONDUCT.md).

## Dev setup
| Component | Needs | Commands |
|-----------|-------|----------|
| `tox/` | Go 1.25+ | `cd tox && go build ./... && go vet ./... && go test ./...` |
| `agent/` | Go 1.22+ (CI uses 1.25); Linux + clang/llvm + libbpf for the eBPF build | `cd agent && go test ./...` (portable parser tests) |
| `ui/` | none (plain HTML/JS/CSS, no build step) | open via a running `tox` |
| `deploy/` | Helm 3 | `helm lint deploy/helm/kubetape && helm template deploy/helm/kubetape` |

The eBPF parts compile only on Linux. On macOS use a Linux VM (see [deploy/README.md](deploy/README.md)).

## Pull requests
1. Branch from `main`. Keep one logical change per PR.
2. Add or update tests. Parser, forwarding and journey logic must have unit tests.
3. Run `gofmt -l .` (must print nothing), `go vet ./...` and the tests in each component you touched.
4. If you change the wire format, update [CONTRACT.md](CONTRACT.md) in the same PR.
5. Add a line under `Unreleased` in [CHANGELOG.md](CHANGELOG.md) for user-visible changes.
6. Sign off every commit (`git commit -s`). This is the [Developer Certificate of Origin](https://developercertificate.org/), no CLA.

Commit messages: imperative, one-line summary under 72 characters, body explains why.

## Good first issues
Look for the `good first issue` and `help wanted` labels.

## Review
A maintainer replies within about 5 working days. CI must be green before merge.
