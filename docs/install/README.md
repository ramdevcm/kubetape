# Install kubetape

> **Status:** every command in these pages is marked *untested* until CI or a maintainer has run it on a real cluster. If one fails, [open an issue](https://github.com/ramdevcm/kubetape/issues) with the output of `scripts/preflight.sh`.

kubetape has two parts: the **agent** (one eBPF pod per node) and the **hub** `tox` (one pod: ingest, API, UI). You install both with one Helm chart.

| You have | Read |
|----------|------|
| A laptop, want to try it | [Quickstart on kind or minikube](#quickstart-on-kind-or-minikube) below |
| EKS, GKE or AKS | [managed-clusters.md](managed-clusters.md) |
| No Helm | [raw-manifests.md](raw-manifests.md) |
| A security review to pass | [permissions.md](permissions.md) |
| Carry the header across services without code changes | [propagation.md](propagation.md) |
| An existing install | [upgrade-uninstall.md](upgrade-uninstall.md) |
| Something broke | [../troubleshooting.md](../troubleshooting.md) |

## Before you start (1 minute)

Each node needs Linux **5.8+ with BTF** (`/sys/kernel/btf/vmlinux`). Check a node with the preflight script (*untested*):

```sh
scripts/preflight.sh --node <node-name>     # one node, via kubectl debug
scripts/preflight.sh --all-nodes            # every Linux node
scripts/preflight.sh                        # the machine you are logged into
```

`PASS` means go ahead. `FAIL` prints the fix. Kernel facts: core capture needs 5.8+ with BTF; the optional packet engine needs 6.6+; CI loads the programs on 5.10, 5.15, 6.1, 6.6, 6.12, 6.18 and 7.2.

Tools: `kubectl`, `helm` 3.8+ (OCI support).

## Quickstart on kind or minikube

kind and minikube (docker driver) nodes share the kernel of your Docker host, so the kernel check applies to Docker's VM, not to the node image. Docker Desktop and colima kernels are normally 6.x with BTF; confirm with `docker run --rm busybox ls -l /sys/kernel/btf/vmlinux`. minikube with a VM driver uses its own ISO kernel, which may lack BTF: use `--driver=docker`.

*All commands untested.*

```sh
# 1. a cluster
kind create cluster --name kubetape          # or: minikube start --driver=docker

# 2. install (replace X.Y.Z with the latest release: https://github.com/ramdevcm/kubetape/releases)
helm install kubetape oci://ghcr.io/ramdevcm/charts/kubetape --version X.Y.Z \
  -n kubetape --create-namespace

# 3. wait for one hub pod and one agent pod per node
kubectl -n kubetape rollout status deploy/kubetape-tox
kubectl -n kubetape get pods -o wide

# 4. open the UI
kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080 &
open http://localhost:8080        # Linux: xdg-open
```

Expected: `kubetape-tox-…` and `kubetape-agent-…` both `Running`. The agent log says `kubetape agent: node=… hub=…`.

### See your first journey

Deploy any two HTTP services (plain HTTP/1.1), or use this pair:

```sh
kubectl create namespace demo
kubectl -n demo create deployment backend --image=nginx:1.27 --port=80
kubectl -n demo expose deployment backend --port=80
kubectl -n demo run client --image=curlimages/curl:8.10.1 --restart=Never -- sleep 3600
kubectl -n demo wait --for=condition=Ready pod/client

# capture only that namespace
helm upgrade kubetape oci://ghcr.io/ramdevcm/charts/kubetape --version X.Y.Z -n kubetape \
  --reuse-values --set 'agent.captureNamespaces={demo}'
kubectl -n kubetape rollout status ds/kubetape-agent

# send a tagged request
kubectl -n demo exec client -- curl -s -H 'X-Test-Id: first-journey' http://backend/
```

Open **Journeys** in the UI and pick `first-journey`. If nothing shows up within 10 seconds, go to [troubleshooting: no journeys](../troubleshooting.md#no-journeys-show-up).

Only requests carrying an `X-Test-Id` header are forwarded by default (`agent.forward=tagged`). Your own services must forward that header on their downstream calls for the whole chain to be grouped; calls they make without it are attributed by timing and labelled. To carry the header without editing services, see [propagation.md](propagation.md).

### Running from a source checkout (before a release exists)

The chart's default image tag is `dev`, which is not published. Build and load images yourself:

```sh
docker build -f deploy/Dockerfile.tox   -t kubetape/tox:dev   .
docker build -f deploy/Dockerfile.agent -t kubetape/agent:dev .
kind load docker-image kubetape/tox:dev kubetape/agent:dev --name kubetape
helm install kubetape deploy/helm/kubetape -n kubetape --create-namespace \
  --set tox.image.fullImage=kubetape/tox:dev --set agent.image.fullImage=kubetape/agent:dev
```
