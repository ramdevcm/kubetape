#!/bin/sh
# SPDX-License-Identifier: Apache-2.0
# kubetape preflight: can this node run the eBPF capture agent?
#
#   scripts/preflight.sh                  check the machine you are on (run on a node, or in a VM)
#   scripts/preflight.sh --node NODE      check a cluster node via `kubectl debug` (needs kubectl, pulls busybox)
#   scripts/preflight.sh --all-nodes      same, for every Linux node
#   scripts/preflight.sh --root /host     read host files under /host (used by --node)
#
# Exit code: 0 all required checks pass, 1 a required check fails, 2 usage error.
# Required: kernel >= 5.8, BTF, cgroup v2 (warn only), capabilities. Optional: packet engine (kernel >= 6.6).
# Status: untested until CI or a human runs it on a real node.
set -u

ROOT=""
MODE=local
NODES=""
while [ $# -gt 0 ]; do
  case "$1" in
    --root) ROOT="${2:-}"; shift 2 ;;
    --node) MODE=remote; NODES="${2:-}"; shift 2 ;;
    --all-nodes) MODE=remote; NODES="ALL"; shift ;;
    -h|--help) sed -n 2,12p "$0"; exit 0 ;;
    *) echo "unknown option: $1 (try --help)" >&2; exit 2 ;;
  esac
done

if [ "$MODE" = remote ]; then
  command -v kubectl >/dev/null 2>&1 || { echo "kubectl not found; run this script on the node instead" >&2; exit 2; }
  if [ "$NODES" = ALL ]; then
    NODES=$(kubectl get nodes -l kubernetes.io/os=linux -o jsonpath='{.items[*].metadata.name}')
  fi
  rc=0
  for n in $NODES; do
    echo "=== node $n ==="
    # The script is piped on stdin; the debug container sees the node filesystem at /host.
    kubectl debug "node/$n" -i --quiet --image=busybox:1.36 --profile=general -- sh -s -- --root /host < "$0" || rc=1
  done
  exit $rc
fi

if [ "$(uname -s)" != Linux ]; then
  echo "This checks a Linux node; you are on $(uname -s). Use --node NODE, or run it inside a Linux VM." >&2; exit 2
fi
FAIL=0; WARN=0
ok()   { printf '  [ OK ] %s\n' "$1"; }
warn() { printf '  [WARN] %s\n' "$1"; WARN=$((WARN+1)); }
bad()  { printf '  [FAIL] %s\n         fix: %s\n' "$1" "$2"; FAIL=$((FAIL+1)); }

# 1. kernel version -------------------------------------------------------
rel=$(uname -r)
maj=${rel%%.*}; rest=${rel#*.}; min=${rest%%[!0-9]*}
case "$maj$min" in ''|*[!0-9]*) bad "cannot parse kernel version '$rel'" "report this output in an issue" ;; esac
if [ "$maj" -gt 5 ] 2>/dev/null || { [ "$maj" -eq 5 ] && [ "$min" -ge 8 ]; } 2>/dev/null; then
  if [ "$maj" -eq 5 ] && [ "$min" -lt 10 ]; then
    warn "kernel $rel: supported on paper (>= 5.8) but CI starts at 5.10"
  else
    ok "kernel $rel (>= 5.8)"
  fi
else
  bad "kernel $rel is older than 5.8" "use a node image with kernel 5.8+ (see docs/install/managed-clusters.md)"
fi

# 2. BTF ------------------------------------------------------------------
btf="$ROOT/sys/kernel/btf/vmlinux"
if [ -s "$btf" ]; then
  ok "BTF present: /sys/kernel/btf/vmlinux"
else
  bad "BTF missing: /sys/kernel/btf/vmlinux is absent or empty" "the kernel was built without CONFIG_DEBUG_INFO_BTF=y; switch node image (docs/install/managed-clusters.md)"
fi

# 3. cgroup v2 ------------------------------------------------------------
if [ -f "$ROOT/sys/fs/cgroup/cgroup.controllers" ]; then
  ok "cgroup v2 (unified hierarchy)"
else
  warn "cgroup v1 detected; the agent core does not need cgroup v2 today, but cgroup v2 is what CI covers"
fi

# 4. bpf syscall gates ----------------------------------------------------
if [ -r "$ROOT/proc/sys/kernel/unprivileged_bpf_disabled" ]; then
  ok "kernel.unprivileged_bpf_disabled=$(cat "$ROOT/proc/sys/kernel/unprivileged_bpf_disabled") (the agent uses capabilities, not unprivileged bpf)"
fi
if [ -r "$ROOT/sys/kernel/security/lockdown" ]; then
  ld=$(cat "$ROOT/sys/kernel/security/lockdown")
  case "$ld" in
    *"[confidentiality]"*) bad "kernel lockdown is in confidentiality mode: it blocks reading kernel memory from eBPF" "boot with lockdown=none or integrity" ;;
    *) ok "kernel lockdown: $ld" ;;
  esac
fi
if [ -r "$ROOT/proc/sys/kernel/perf_event_paranoid" ]; then
  ok "perf_event_paranoid=$(cat "$ROOT/proc/sys/kernel/perf_event_paranoid") (CAP_PERFMON overrides it)"
fi

# 5. host mounts the agent uses ------------------------------------------
if [ -d "$ROOT/sys/kernel/debug/tracing" ] || [ -d "$ROOT/sys/kernel/tracing" ]; then
  ok "tracefs reachable (needed to attach tracepoints)"
else
  warn "tracefs not mounted at /sys/kernel/debug or /sys/kernel/tracing; the agent mounts /sys/kernel/debug from the host, so mount debugfs/tracefs on the node"
fi

# 6. privileges (only meaningful when run in the agent's own context) -----
if [ -n "$ROOT" ]; then
  echo "  [ -- ] privileges: skipped (checked from a debug pod; verify with: kubectl -n kubetape logs ds/kubetape-agent)"
else
  capeff=$(sed -n 's/^CapEff:[[:space:]]*//p' /proc/self/status 2>/dev/null)
  if [ -z "$capeff" ]; then
    warn "cannot read /proc/self/status; skipping capability check"
  else
    v=$((0x$capeff)); missing=""
    for pair in DAC_READ_SEARCH:2 SYS_PTRACE:19 SYS_RESOURCE:24 PERFMON:38 BPF:39; do
      name=${pair%%:*}; bit=${pair##*:}
      [ $(( (v >> bit) & 1 )) -eq 1 ] || missing="$missing CAP_$name"
    done
    if [ -z "$missing" ]; then
      ok "capabilities: BPF PERFMON SYS_RESOURCE SYS_PTRACE DAC_READ_SEARCH are all effective"
    else
      bad "missing capabilities:$missing" "run as root, or grant them (Helm: agent.capabilities, docs/install/permissions.md)"
    fi
    [ $(( (v >> 12) & 1 )) -eq 1 ] || echo "  [ -- ] CAP_NET_ADMIN not held: only needed when agent.packetCapture.enabled=true"
  fi
fi

# 7. packet engine (optional) --------------------------------------------
if [ "$maj" -gt 6 ] 2>/dev/null || { [ "$maj" -eq 6 ] && [ "$min" -ge 6 ]; } 2>/dev/null; then
  ok "packet engine supported (kernel >= 6.6, tcx)"
else
  echo "  [ -- ] packet engine (agent.packetCapture) needs kernel >= 6.6; this kernel is $rel. Core capture is unaffected."
fi

echo
if [ "$FAIL" -gt 0 ]; then echo "RESULT: FAIL ($FAIL required check(s) failed, $WARN warning(s))"; exit 1; fi
echo "RESULT: PASS ($WARN warning(s))"
