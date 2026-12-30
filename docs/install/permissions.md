# Agent permissions: what each one is for

The agent is the only privileged part of kubetape. By default the chart runs it with `privileged: false`, `allowPrivilegeEscalation: false`, **all capabilities dropped, then only these added**. *Untested on a real cluster: this set is derived from reading the agent code and the kernel's permission rules. If the agent fails to start, see [troubleshooting](../troubleshooting.md#agent-crashloops-at-start).*

## Capabilities

| Capability | Granted | Why the agent needs it | What it does not allow |
|------------|---------|------------------------|------------------------|
| `CAP_BPF` | always | Load eBPF programs and create their maps and ring buffer (`bpf()` since kernel 5.8). | Attaching to events; that is `CAP_PERFMON`. |
| `CAP_PERFMON` | always | Attach the 17 syscall tracepoint programs (`sys_enter/exit_{read,write,readv,writev,sendto,recvfrom,sendmsg,recvmsg}`, `close`) through `perf_event_open`, and read user buffers in them. | Writing to anything; programs only read. |
| `CAP_SYS_RESOURCE` | always | Lift `RLIMIT_MEMLOCK` before loading, on kernels older than 5.11 (newer kernels account BPF memory to the cgroup instead). The agent calls `rlimit.RemoveMemlock()` at start and exits if it fails. | |
| `CAP_SYS_PTRACE` | always | Resolve a captured `(pid, fd)` to a socket and a pod by reading `/proc/<pid>/fd/<fd>`. The kernel requires ptrace-read access for processes of other users. The agent never attaches to or signals a process. | Reading process memory: it does not call `ptrace` or `process_vm_readv`. |
| `CAP_DAC_READ_SEARCH` | always | Walk `/proc/<pid>/fd` and `/proc/<pid>/net`, which are owned by the workload's uid with mode 0500. | Reading or writing arbitrary files: only bypasses read and directory-search checks, and the agent mounts only the host paths below. |
| `CAP_NET_ADMIN` | **only** with `agent.packetCapture.enabled=true` (the chart adds it) | Attach the packet engine's tc programs at the NIC with tcx, kernel 6.6+. | |

Not granted, and not needed: `CAP_SYS_ADMIN`, `CAP_NET_RAW`, `CAP_SYS_MODULE`, `CAP_CHOWN`, `CAP_DAC_OVERRIDE`. Earlier chart versions listed `SYS_ADMIN` and `NET_ADMIN` as a fallback for old kernels; kubetape requires 5.8+, where `BPF`+`PERFMON` replace `SYS_ADMIN`.

## Other privileges, besides capabilities

| Setting | Value | Why |
|---------|-------|-----|
| `hostPID: true` | default | The agent sees host process ids, so `/proc/<pid>` matches the pid the kernel reports. Required for socket-to-pod mapping. |
| `hostNetwork: true` | default | Node-level view; the packet engine attaches to the node NIC. |
| `runAsUser: 0` | fixed | Root inside the container is what makes the capability set effective. |
| hostPath `/sys/kernel/btf` (read-only) | always | Type information for CO-RE relocation. |
| hostPath `/sys/kernel/debug` | always | tracefs, used to resolve tracepoint ids. |
| hostPath `/sys/fs/bpf` | always | bpffs. |
| hostPath `/proc` (read-only, as `/hostproc`) | always | Host process table. |
| ServiceAccount, ClusterRole `get/list/watch pods` | `rbac.create` | Map IP addresses to pod and namespace names. No write access, no secrets. |

## Tuning knobs

```yaml
agent:
  privileged: false          # true = full privileges; last resort
  capabilities: [BPF, PERFMON, SYS_RESOURCE, SYS_PTRACE, DAC_READ_SEARCH]
  seccompProfile: ""         # "Unconfined" if RuntimeDefault blocks bpf() or perf_event_open()
  seLinuxOptions: {}         # e.g. {type: spc_t} on SELinux nodes
  packetCapture:
    enabled: false           # on: also grants NET_ADMIN, needs kernel 6.6+
```

## Reduce the blast radius further

- Scope capture: `agent.captureNamespaces`, `agent.excludeNamespaces`, `agent.podRegex`.
- Keep `agent.forward=tagged` (default): untagged requests never leave the node.
- Headers named like `token|secret|key|password|auth|cookie|credential|signature` are redacted on the node. **Bodies are not.** See [SECURITY.md](../../SECURITY.md).
- Put the `kubetape` namespace under a Pod Security `privileged` label **only** for that namespace, and restrict who can create pods in it.

## For a security reviewer: checklist

1. The agent can load and attach eBPF programs and read other processes' file descriptor tables on its node. It cannot modify kernel state or other processes.
2. The 17 attached programs are the tracepoints above; none uses `bpf_probe_write_user` or `bpf_override_return`. Verify: `grep -n "probe_write\|override_return" agent/bpf/capture.bpf.c` (expect no match).
3. Confirm effective caps in a running pod: `grep CapEff /proc/$(pgrep -f kubetape-agent | head -1)/status` on the node (the image is distroless, so there is no shell to `exec` into), then decode with `capsh --decode=<CapEff>` (*untested*).
