# kubetape

**See what one request did across your Kubernetes services, then replay it.**

kubetape is a request-journey and replay tool for Kubernetes. One eBPF agent per node reads plaintext HTTP/1.1 off the socket syscalls. The hub (`tox`) groups calls by a header you choose (default `X-Test-Id`) into a **journey**, and can replay that journey against another environment and diff the responses.

> **Status:** early. HTTP/1.1 only. No TLS decryption, no HTTP/2 or gRPC, no PCAP export, no published overhead benchmark. See [What kubetape can't see](#what-kubetape-cant-see).

## The problem

A test fails. The response says 500. The cause is two services downstream. Today you grep logs in three places, port-forward, and guess which call came from your test.

Tag the test's requests with one header. kubetape shows every hop that carried it, in order, including the calls those services made while serving it, then lets you replay the whole journey elsewhere.

## What you get

- **Journeys:** all calls with the same header value, as ordered steps across services. Untagged downstream calls are attributed by timing and labelled; ambiguous ones are counted, never guessed.
- **Replay and diff:** re-send the client-driven steps from the hub, chain ids reused from earlier responses, and diff each response against the recording. The replay is recorded as its own journey.
- **Tagged-only forwarding:** `KUBETAPE_FORWARD=tagged` sends only tagged requests (and the calls made while serving them) off the node.
- **CO-RE eBPF:** compiled once, relocated at load from the node's BTF. No kernel headers needed on the node.
- **Service map and live feed** in a self-contained UI (no CDN).

## 60-second demo

1. A test fails with a 500; the cause is two services away.
2. `helm install` (see [Quickstart](#quickstart-helm)); open the UI.
3. Send `curl -H 'X-Test-Id: TC-BUY-90' http://<service>/order`.
4. Open **Journeys**, pick `TC-BUY-90`: every hop in order, the failing step highlighted.
5. Open the replay panel, set the target to another environment, run: pass or fail per step, with a diff on the failing one.

## What kubetape can't see

- Plaintext HTTP/1.1 only. TLS/mTLS traffic, HTTP/2 and gRPC are not decoded yet.
- The optional packet engine is IPv4 only and needs kernel 6.6+.
- Overhead has not been measured yet.

It is a solo, open-source project with a public roadmap. Issues and contributions are welcome: see [CONTRIBUTING.md](CONTRIBUTING.md).

## Components

| Dir | What | Runs on |
|-----|------|---------|
| `agent/` | eBPF capture agent (CO-RE, cilium/ebpf). DaemonSet. Linux only | every node |
| `tox/` | Hub: ingest, REST + WebSocket API, journeys, replay | one Deployment |
| `ui/` | Single-page UI served by `tox` | bundled in `tox` |
| `deploy/` | Dockerfiles, Helm chart, raw manifests | |

Wire format between components: [CONTRACT.md](CONTRACT.md). Design: [docs/](docs/).

## Requirements

- Kubernetes 1.24+ with nodes on Linux kernel **5.8+ with BTF** (`/sys/kernel/btf/vmlinux`). The optional packet engine needs 6.6+.
- Tested kernels (CI loads every BPF program through the real kernel verifier in a VM on each push, job `ebpf-verify`): **5.10, 5.15, 6.1, 6.6, 6.12, 6.18, 7.2**, plus bpf-next as a non-blocking early warning. Kernels between 5.8 and 5.10 are supported on paper but not tested. Distro kernels that disable BTF or `CONFIG_BPF_SYSCALL` will not work.
- Plaintext HTTP/1.1 only. TLS is not decrypted.
- The agent needs eBPF privileges (scoped capabilities, or `agent.privileged=true`). Read [SECURITY.md](SECURITY.md) before installing on shared clusters.

## Quickstart

On kind, minikube, EKS, GKE or AKS (*commands untested until CI or a maintainer runs them on a real cluster*):

```sh
scripts/preflight.sh --all-nodes          # kernel 5.8+ and BTF on every node: PASS or a fix
helm install kubetape oci://ghcr.io/ramdevcm/charts/kubetape --version X.Y.Z \
  -n kubetape --create-namespace \
  --set 'agent.captureNamespaces={my-namespace}'
kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080     # then open http://localhost:8080
```

Replace `X.Y.Z` with the [latest release](https://github.com/ramdevcm/kubetape/releases). Send a request with `X-Test-Id: my-test-1` and it appears under **Journeys**.

| Need | Page |
|------|------|
| Step-by-step on kind or minikube, first journey | [docs/install](docs/install/README.md) |
| EKS, GKE, AKS, node images | [managed-clusters](docs/install/managed-clusters.md) |
| No Helm | [raw-manifests](docs/install/raw-manifests.md) |
| What each Linux capability is for | [permissions](docs/install/permissions.md) |
| Upgrade, uninstall | [upgrade-uninstall](docs/install/upgrade-uninstall.md) |
| It does not work | [troubleshooting](docs/troubleshooting.md) |

Chart values: [values.yaml](deploy/helm/kubetape/values.yaml). Local dev on macOS (hub native, agent in a Linux VM): [deploy/README.md](deploy/README.md).

## Build from source

```sh
(cd tox   && go build ./... && go test ./...)
(cd agent && go test ./...)                     # parser/forwarding tests run on any OS
# agent binary needs Linux, clang/llvm and libbpf headers:
docker build -f deploy/Dockerfile.agent -t kubetape/agent:dev .
docker build -f deploy/Dockerfile.tox   -t kubetape/tox:dev   .
```

## Contributing, security, governance

[CONTRIBUTING.md](CONTRIBUTING.md) · [SECURITY.md](SECURITY.md) · [GOVERNANCE.md](GOVERNANCE.md) · [CODE_OF_CONDUCT.md](CODE_OF_CONDUCT.md) · [CHANGELOG.md](CHANGELOG.md)

## License

Apache License 2.0 for everything except the eBPF C sources under `agent/`, which are `GPL-2.0-only OR BSD-2-Clause` (the kernel requires a GPL-compatible license for the BPF helpers they use, and the dual license lets them be embedded in an Apache-2.0 binary). See [LICENSE](LICENSE), [LICENSES/](LICENSES/) and [NOTICE](NOTICE). Contributions are accepted under the same terms (Developer Certificate of Origin sign-off, no CLA).
