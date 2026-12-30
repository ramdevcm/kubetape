# Managed clusters: EKS, GKE, AKS

*Untested on real clusters. Kernel and image facts come from vendor documentation and are the usual defaults; they change with image releases. The authority is always `scripts/preflight.sh --all-nodes` on your own nodes.*

## What your nodes must have

| Requirement | Why | Check |
|-------------|-----|-------|
| Linux kernel 5.8+ | CO-RE eBPF, ring buffer, `CAP_BPF` | `uname -r` |
| BTF at `/sys/kernel/btf/vmlinux` | the agent relocates against the node's own kernel types; there is no header fallback | `ls -l /sys/kernel/btf/vmlinux` |
| `hostPath` mounts allowed | `/sys/kernel/btf`, `/sys/kernel/debug`, `/sys/fs/bpf`, `/proc` | admission policy |
| Pod Security `privileged` level on the `kubetape` namespace | host namespaces and hostPath are forbidden by `baseline` | see below |
| Kernel 6.6+ (optional) | the packet engine attaches with tcx | `uname -r` |

Label the namespace if the cluster enforces Pod Security Admission (*untested*):

```sh
kubectl create namespace kubetape
kubectl label namespace kubetape pod-security.kubernetes.io/enforce=privileged --overwrite
helm install kubetape ... -n kubetape        # without --create-namespace
```

Preflight every node first:

```sh
scripts/preflight.sh --all-nodes
```

## Node image matrix

| Platform | Node image | Typical kernel | BTF | Notes |
|----------|-----------|----------------|-----|-------|
| EKS | Amazon Linux 2023 | 6.1 (newer on recent AMIs) | yes | Recommended. |
| EKS | Amazon Linux 2 | 5.10 | yes | Works; Amazon Linux 2 is end of life, so plan the move to AL2023. |
| EKS | Bottlerocket | 5.10, 5.15, 6.1 by variant | yes | SELinux enforcing. If the caps-only load is denied, set `agent.seLinuxOptions.type=spc_t`, and only if that fails `agent.privileged=true`. |
| EKS | Ubuntu EKS-optimized | 5.15 and newer | yes | |
| GKE | Container-Optimized OS (COS) | 5.15, 6.1 by node version | yes | Default. Standard clusters only. |
| GKE | Ubuntu | 5.15 and newer | yes | |
| GKE | Autopilot | n/a | n/a | **Not supported.** Autopilot forbids privileged workloads, hostPath and host namespaces. |
| AKS | Ubuntu 22.04 / 24.04 | 5.15, 6.x | yes | |
| AKS | Azure Linux | 5.15, 6.6 | yes | |
| AKS | Windows nodes | n/a | n/a | Not supported. The chart selects `kubernetes.io/os: linux`. |

## EKS

The repo ships `deploy/helm/kubetape/values-eks.yaml` (internal ALB, ClickHouse on gp3, observability namespaces excluded). *Untested.*

```sh
helm install kubetape oci://ghcr.io/ramdevcm/charts/kubetape --version X.Y.Z \
  -n kubetape --create-namespace \
  --set 'agent.captureNamespaces={shop}'
```

Use `-f deploy/helm/kubetape/values-eks.yaml` (a source checkout) only if you want the ALB and ClickHouse; it needs the AWS Load Balancer Controller, an ACM certificate, and `clickhouse.auth.password`. Without it, `kubectl port-forward` is enough.

Fargate nodes cannot run the agent (no DaemonSet, no host access). Pin the agent to EC2 nodes with `agent.nodeSelector` if you mix.

## GKE (Standard)

```sh
helm install kubetape oci://ghcr.io/ramdevcm/charts/kubetape --version X.Y.Z \
  -n kubetape --create-namespace --set 'agent.captureNamespaces={shop}'
```

If your cluster uses Binary Authorization or GKE Sandbox (gVisor) node pools, the agent cannot run in the sandboxed pool: gVisor has its own kernel with no eBPF. Exclude those pools with `agent.nodeSelector`. *Untested.*

## AKS

```sh
helm install kubetape oci://ghcr.io/ramdevcm/charts/kubetape --version X.Y.Z \
  -n kubetape --create-namespace --set 'agent.captureNamespaces={shop}'
```

If Azure Policy for Kubernetes is on, its built-in "no privileged containers / no host namespaces / restrict host paths" initiatives block the agent. Exempt the `kubetape` namespace in the policy assignment. *Untested.*

## Pull from a private registry

```sh
helm install ... --set image.registry=registry.example.com --set image.repository=mirror \
  --set 'image.pullSecrets[0].name=regcred'
```

The images are `ghcr.io/ramdevcm/kubetape-tox:X.Y.Z` and `ghcr.io/ramdevcm/kubetape-agent:X.Y.Z` (amd64 and arm64, signed with cosign keyless).

## Protect the hub

The hub has no authentication by default and stores request data. Keep the service `ClusterIP` or behind an internal load balancer, and turn on Basic Auth: [values: `tox.auth`](../../deploy/helm/kubetape/values.yaml). Read [SECURITY.md](../../SECURITY.md) before installing on a shared cluster.
