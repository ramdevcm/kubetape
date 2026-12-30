# Troubleshooting

Find your symptom or paste the error text. *Fixes are untested on a real cluster until marked otherwise.* First step for any problem:

```sh
scripts/preflight.sh --node <node>                 # kernel, BTF, cgroup, lockdown
kubectl -n kubetape get pods -o wide               # one agent per node, one hub
kubectl -n kubetape logs ds/kubetape-agent --tail=50
```

## Agent crashloops at start

The agent logs its effective capabilities once at startup (`effective capabilities: CapEff=0x... (BPF,DAC_READ_SEARCH,...)`) and, on a permission error, names the failing step and the likely missing capability or setting. Start with those two log lines.

The agent exits on any load or attach failure, so a `CrashLoopBackOff` always has its reason in the log.

### `load bpf objects (needs Linux 5.8+ with BTF at /sys/kernel/btf/vmlinux): ... no BTF found` or `... vmlinux ... no such file`

- **Cause:** the node kernel has no BTF (`CONFIG_DEBUG_INFO_BTF` off), or the hostPath mount is missing.
- **Check:** on the node, `ls -l /sys/kernel/btf/vmlinux` (a size of a few MB). Or `scripts/preflight.sh --node <node>`.
- **Fix:** move the node pool to an image with BTF ([matrix](install/managed-clusters.md#node-image-matrix)). There is no header-compile fallback by design. If the file exists on the node but not in the pod, check that an admission policy is not stripping the `/sys/kernel/btf` hostPath.
- **Verify:** the log shows `kubetape agent: node=… hub=…`.

### `verifier rejected the capture program (needs Linux 5.8+ with BTF)` followed by a long log

- **Cause:** the kernel's eBPF verifier refused a program. Usual reasons: a kernel older than 5.8, a distro kernel with a patched verifier, or a kernel newer than the tested range.
- **Fix:** open an issue and attach the **whole** verifier output, `uname -a`, and the node image name. Tested kernels: 5.10, 5.15, 6.1, 6.6, 6.12, 6.18, 7.2. Meanwhile use a node pool within that list.
- **Verify:** CI job `ebpf-verify` covers the listed kernels on every push; a failing kernel there is the same bug.

### `remove memlock: operation not permitted`

- **Cause:** `CAP_SYS_RESOURCE` missing (matters on kernels < 5.11).
- **Fix:** keep `SYS_RESOURCE` in `agent.capabilities`; check that no admission controller (Kyverno, Gatekeeper, PSA `restricted`) removes it. `kubectl -n kubetape get ds kubetape-agent -o yaml | grep -A8 capabilities`.

### `load bpf objects: ... operation not permitted` or `attach syscalls/sys_enter_write: ... permission denied`

- **Cause:** `CAP_BPF`/`CAP_PERFMON` missing, a seccomp profile blocking `bpf()` or `perf_event_open()`, an LSM (SELinux or AppArmor) denial, or kernel lockdown.
- **Fix, in this order:**
  1. `scripts/preflight.sh --node <node>` and look at the lockdown line. `confidentiality` mode blocks the agent; `integrity` is fine.
  2. `--set agent.seccompProfile=Unconfined` (a `RuntimeDefault` profile can block `perf_event_open`).
  3. SELinux (Bottlerocket, RHEL family): `--set agent.seLinuxOptions.type=spc_t`.
  4. Last resort: `--set agent.privileged=true`. Tell us which node image needed it so we can fix the default.
- **Check the denial:** on the node, `dmesg | grep -i -E "avc|apparmor|lockdown"`.

### `attach syscalls/...: no such file` or `tracefs`

- **Cause:** `/sys/kernel/debug` (tracefs) is not mounted on the node.
- **Fix:** on the node, `mount -t tracefs nodev /sys/kernel/tracing` and `mount -t debugfs none /sys/kernel/debug`; make it persistent in the node image or bootstrap script. GKE COS and Bottlerocket mount it by default.

### Pod stays `Pending` or is never created

- **Cause:** Pod Security Admission or an admission policy rejects `hostPID`, `hostNetwork`, hostPath or added capabilities. Look at `kubectl -n kubetape get events` and `kubectl -n kubetape describe ds kubetape-agent` (`FailedCreate`).
- **Fix:** `kubectl label ns kubetape pod-security.kubernetes.io/enforce=privileged --overwrite`, or exempt the namespace in your policy engine. On a full node, the DaemonSet's PriorityClass `kubetape-agent` lets it preempt other pods; disable with `agent.priorityClass.name=""` if that is not acceptable.

### `OOMKilled`

- **Cause:** the container reached `agent.resources.limits.memory` (default 512Mi). Memory grows with the number of pods in the cluster (informer cache) and with open connections being parsed.
- **Fix:** `--set agent.resources.limits.memory=1Gi`. If it still grows, narrow capture (`agent.captureNamespaces`, `agent.podRegex`) and report the pod count and `kubectl top pod` output. Do not lower the request below 128Mi.

## No journeys show up

Work down the list; each step proves one link of the chain.

1. **Agent running on the node your workload runs on?** `kubectl -n kubetape get pods -o wide` and `kubectl get pod <yours> -o wide`. A tainted node needs the agent's tolerations (default: tolerates everything); a `nodeSelector` may exclude it.
2. **Is your namespace captured?** `agent.captureNamespaces` empty means all, except `agent.excludeNamespaces` (default `kube-system`, `kubetape`). `helm get values kubetape -n kubetape`.
3. **Does the request carry the header?** Default tracking header is `X-Test-Id` (`tox.journeyHeaders`). In `forward=tagged` mode, untagged requests never reach the hub. If your services do not forward the header, see [propagation](install/propagation.md). Try `--set agent.forward=all` temporarily to see whether *any* traffic arrives.
4. **Is the traffic plaintext HTTP/1.1?** TLS, mTLS (service mesh sidecars), HTTP/2 and gRPC are not decoded. A mesh with mTLS on shows nothing between the sidecars; capture the app-to-sidecar leg on `localhost` instead, or call the service directly in a test.
5. **Is the header name redaction-safe?** A header named like `…token…`, `…key…`, `…auth…`, `…cookie…` (and `secret`, `password`, `credential`, `signature`) is redacted on the node, so it cannot be a journey key.
6. **Is the path excluded?** `agent.excludePaths` drops `/health*`, `/metrics`, `/v1/traces`, etc. by default.
7. **Can the agent reach the hub?** `kubectl -n kubetape logs ds/kubetape-agent | grep -i -E "post|ingest|refused|timeout"`. The agent runs with `hostNetwork` and `dnsPolicy: ClusterFirstWithHostNet`; a node-local DNS or a network policy on the `kubetape` namespace can block `kubetape-tox.kubetape.svc` on port 8080.
8. **Did the hub get events?** `kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080`, then `curl -s localhost:8080/api/stats` shows `{"count":N,"nodes":M,...}`. `count=0` with the agent logging sends means the hub rejected them (check hub logs); `nodes=0` means nothing arrived.
9. **Drop counters.** If everything above is fine, read the next section: events may be lost in the kernel or the send queue.

## Drop counters and metrics

Enable metrics, then scrape port 9464 on each node:

```sh
helm upgrade kubetape ... --reuse-values --set agent.metricsAddr=:9464
kubectl -n kubetape get pods -l app.kubernetes.io/component=agent -o wide      # note a pod IP / node IP
curl -s http://<node-ip>:9464/metrics | grep ^kubetape_agent
```

The agent uses `hostNetwork`, so the port is opened on the node itself: pick one that is free, and firewall it. *Untested.*

| Metric | Meaning | If it rises |
|--------|---------|-------------|
| `kubetape_agent_bpf_dropped_total{reason="ring_full"}` | The kernel ring buffer was full; the userspace reader is behind. | CPU limit too tight, or too much traffic captured. Narrow capture; raise CPU requests. |
| `…{reason="chunk_cap"}` | One syscall carried more than 16 chunks. | Very large single writes (bulk transfer). Bodies are cut; headers survive. Usually harmless. |
| `…{reason="iov_cap"}` | A vectored write had more iovecs than the program walks. | Same as above, for `writev`/`readv`/`sendmsg`. |
| `…{reason="read_fault"}` | Reading the user buffer failed (page not resident). | Rare; occasional is normal. A steady rate: report with workload runtime (Java, Node, Python). |
| `…{reason="close_lost"}` | A connection-close marker was lost. | Look at `ring_full` at the same time. |
| `…{reason="stash"}` | Kernel state map update failed. | Map full: many concurrent syscalls. Report it. |
| `kubetape_agent_stream_resets_total` | A connection stream was reset after a detected gap. | Follows any kernel drop above; the affected request is skipped, not mangled. |
| `kubetape_agent_events_queued_total` / `…_sent_total` | Events handed to the sender / delivered to the hub. | Compare: `queued - sent - dropped - failed` is the in-flight queue. |
| `kubetape_agent_events_dropped_total` | Send queue full. | The hub is slow or down. Check hub CPU and `tox.resources`; reduce load with `forward=tagged`. |
| `kubetape_agent_events_failed_total` | A POST to the hub failed. | Network path or hub restart. Check hub logs and any NetworkPolicy. |

Suggested alert (*untested*): `rate(kubetape_agent_bpf_dropped_total[5m]) > 0` for 15 minutes, and `rate(kubetape_agent_events_failed_total[5m]) > 0`.

## Memory and CPU limits

| Component | Default request / limit | Raise when |
|-----------|-------------------------|------------|
| agent | 50m CPU, 128Mi / 512Mi memory | `OOMKilled`; clusters of thousands of pods; very chatty services. |
| tox | 100m, 256Mi / 1Gi | UI slow, or OOM after raising `tox.ringSize`. The ring is in memory (default 500 events). |
| ClickHouse (optional) | 500m, 1Gi / 4Gi | Slow history queries. Disk: `clickhouse.storage.size`, retention `clickhouse.ttlDays`. |

The overhead of capture has not been benchmarked yet; there is a manual benchmark workflow in `.github/workflows/bench.yml`. Treat first rollouts as a canary on a few nodes (`agent.nodeSelector`).

## Hub problems

- **`/healthz` fails or UI blank:** `kubectl -n kubetape logs deploy/kubetape-tox`. With `tox.auth.enabled=true`, `/healthz` is exempt; everything else asks for Basic Auth.
- **UI shows "reconnecting" often behind a load balancer:** the WebSocket idle timeout is shorter than the 30 s ping. Raise the LB idle timeout (`ingress.idleTimeoutSeconds` for ALB).
- **ClickHouse inserts fail:** the official image blocks network access for the `default` user when no password is set. Set `clickhouse.auth.password`.

## Still stuck

Open an issue with: `scripts/preflight.sh` output, `uname -r` and node image, `helm get values kubetape -n kubetape`, and the last 100 agent log lines. Security problems: [SECURITY.md](../SECURITY.md).
