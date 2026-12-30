# kubetape — deploy & local dev

Layout:

```
deploy/
  Dockerfile.tox        # multi-stage, static Go binary, bundles ui/ (serves it at /)
  Dockerfile.agent      # multi-stage; builder has clang/llvm for bpf2go, runtime is distroless
  k8s/
    00-namespace.yaml   # namespace: kubetape
    10-tox.yaml         # Deployment + ClusterIP Service :8080
    20-agent.yaml       # SA + RBAC + privileged DaemonSet (eBPF)
    kustomization.yaml
```

Both Dockerfiles build from the **repo root**:

```sh
docker build -f deploy/Dockerfile.tox   -t kubetape/tox:dev   .
docker build -f deploy/Dockerfile.agent -t kubetape/agent:dev .
```

---

## A. Local dev on macOS

Hard constraint: **eBPF is a Linux kernel facility — the agent cannot run on
Darwin.** The split that works:

| piece | where |
|-------|-------|
| hub + UI | natively on macOS (`go run`) |
| agent    | inside a Linux VM (lima/colima) or a kind node |

### A.1 Run hub + UI natively

```sh
cd tox
go run . 2>&1 &          # listens on :8080, serves ui/ at /
open http://localhost:8080
curl -s localhost:8080/healthz   # -> ok
```

(If the hub reads `KUBETAPE_UI_DIR`, point it at the repo's `ui/` dir:
`KUBETAPE_UI_DIR=../ui go run .`)

### A.2 Get a Linux VM with a 6.x kernel and BTF

The agent is CO-RE: it needs kernel **>= 5.8 with BTF exposed at
`/sys/kernel/btf/vmlinux`**. Target/test kernel is 6.12. Two good options:

#### Option 1 — colima (simplest if you already use it for Docker)

```sh
brew install colima
colima start --vm-type vz --cpu 4 --memory 8 --kubernetes=false
```

Recent colima guest images (Ubuntu-based since v0.7) ship a 6.x kernel with
BTF built in. Verify:

```sh
colima ssh -- uname -r                        # expect 6.x
colima ssh -- ls -l /sys/kernel/btf/vmlinux   # must exist, size > 0
colima ssh -- grep CONFIG_DEBUG_INFO_BTF=y /boot/config-$(colima ssh -- uname -r)  # =y (file may not exist on all images; the ls above is the real test)
```

#### Option 2 — lima with an explicit Ubuntu (pick your kernel)

```sh
brew install lima
# Ubuntu 24.04 LTS -> kernel 6.8 (fine, BTF on):
limactl start --name kubetape template://ubuntu-lts
# Want 6.12+ specifically? Use a newer interim release (25.04 -> 6.14):
#   limactl start --name kubetape template://ubuntu
limactl shell kubetape -- uname -r
limactl shell kubetape -- ls -l /sys/kernel/btf/vmlinux
```

If `/sys/kernel/btf/vmlinux` is **missing**, the guest kernel was built
without `CONFIG_DEBUG_INFO_BTF=y` — switch images (all Ubuntu >= 20.10,
Debian >= 11, Fedora, and Amazon Linux 2023 kernels have it). Do not try to
work around it with kernel headers; kubetape has no header-compile path by
design.

### A.3 Run the agent inside the VM, pointed at the macOS hub

From inside a lima/colima guest, the macOS host is `host.lima.internal`.

```sh
# on macOS: build a linux agent image and load it into the VM's docker
docker build -f deploy/Dockerfile.agent -t kubetape/agent:dev .

# run it against the natively-running hub
colima ssh   # or: limactl shell kubetape
sudo docker run --rm \
  --pid=host --network=host \
  --cap-add BPF --cap-add PERFMON --cap-add SYS_RESOURCE --cap-add SYS_PTRACE --cap-add DAC_READ_SEARCH \
  -v /sys/kernel/btf:/sys/kernel/btf:ro \
  -v /sys/kernel/debug:/sys/kernel/debug \
  -e KUBETAPE_TOX_URL=http://host.lima.internal:8080 \
  -e NODE_NAME=$(hostname) \
  kubetape/agent:dev
```

Generate traffic inside the VM (`curl http://example.com` or any plaintext
HTTP between local processes) and watch entries appear in the UI at
`http://localhost:8080`.

Alternative: run the agent binary directly in the VM without Docker —
`GOOS=linux GOARCH=arm64 go build` on the Mac won't work for the generate
step (bpf2go needs clang targeting bpf), so build inside the VM or use the
Docker builder stage. Cross-compiling the Go part is fine once the
`*_bpfel.go` files are generated.

### A.4 Or: kind cluster (full k8s loop on one machine)

kind nodes are containers sharing the VM's kernel, so the same BTF check
applies to the **colima/docker VM kernel**, not the node image.

```sh
kind create cluster --name kubetape
docker build -f deploy/Dockerfile.tox   -t kubetape/tox:dev   .
docker build -f deploy/Dockerfile.agent -t kubetape/agent:dev .
kind load docker-image kubetape/tox:dev kubetape/agent:dev --name kubetape
kubectl apply -k deploy/k8s/
kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080
open http://localhost:8080
```

---

## B. Cluster deploy

```sh
# push images somewhere your cluster can pull, then fix the tags:
#   kubectl kustomize deploy/k8s | sed 's|kubetape/\(hub\|agent\):dev|REGISTRY/kubetape/\1:TAG|' | kubectl apply -f -
# or just:
kubectl apply -k deploy/k8s/

kubectl -n kubetape get pods -o wide          # 1 hub + 1 agent per node
kubectl -n kubetape logs ds/kubetape-agent     # should show BPF programs attached
kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080
```

Sanity checks:

```sh
curl -s localhost:8080/api/stats     # {"count":N,"nodes":M,"rps":R}
curl -s localhost:8080/api/entries | head -c 400
```

### Privilege / platform notes

- The DaemonSet uses **scoped caps** (`BPF`, `PERFMON`, `SYS_RESOURCE`,
  `SYS_PTRACE`, `DAC_READ_SEARCH`; `NET_ADMIN` only for the packet engine) with
  `privileged: false`. Why each one: [docs/install/permissions.md](../docs/install/permissions.md).
  If your CRI or an admission policy blocks the load, see
  [docs/troubleshooting.md](../docs/troubleshooting.md#agent-crashloops-at-start);
  `privileged: true` is the last resort.
- Nodes must expose `/sys/kernel/btf/vmlinux` (kernel >= 5.8 w/ BTF). EKS AL2
  (5.10+), AL2023, Bottlerocket, GKE COS, and all recent Ubuntu node images
  qualify. Verify on a node:
  `kubectl debug node/<node> -it --image=busybox -- ls -l /host/sys/kernel/btf/vmlinux`
- PSA: the `kubetape` namespace needs `pod-security.kubernetes.io/enforce:
  privileged` if your cluster enforces `baseline`/`restricted` — add the
  label to `00-namespace.yaml` in that case.
- v1 scope (per CONTRACT.md): plaintext HTTP/1.1 only. No TLS decryption, no
  HTTP/2/gRPC.

### Build-convention assumptions (for the hub/agent authors)

- `hub/` builds with `go build .` at its root; serves UI from embedded `ui/`
  **or** from `KUBETAPE_UI_DIR` (image provides `/srv/ui`); listens on
  `KUBETAPE_LISTEN_ADDR` (default `:8080`).
- `agent/` carries `//go:generate ... bpf2go ...` directives so
  `go generate ./...` (re)builds the BPF objects; reads `KUBETAPE_TOX_URL`
  and `NODE_NAME` from env.
