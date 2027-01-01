#!/usr/bin/env bash
# Runs inside the little-vm-helper VM: load every BPF object through the
# kernel verifier. Each failure is printed as a workflow annotation, so the
# job says what broke without anyone having to read the raw log.
# usage: vm-verify.sh <kernel-label>
k="${1:-unknown}"
dir=/host/bundle
log="/host/bpfverify-$k.log"

fail() {
  echo "::error title=ebpf-verify $k::$*"
  exit 1
}
# newline-safe text for an annotation
oneline() { sed ':a;N;$!ba;s/\n/%0A/g'; }

echo "kernel: $(uname -r)"
[ -d /host ] || fail "/host is not mounted in the VM"
echo "mount: $(grep ' /host ' /proc/mounts | head -1)"
[ -r /sys/kernel/btf/vmlinux ] || fail "kernel has no BTF: /sys/kernel/btf/vmlinux is missing"
echo "btf: $(ls -l /sys/kernel/btf/vmlinux)"
[ -d "$dir" ] || fail "$dir not found; /host holds: $(ls /host | head -20 | tr '\n' ' ')"
cd "$dir" || fail "cannot enter $dir"
for f in bpfverify capture_bpfel.o pkt_bpfel.o conn_bpfel.o; do
  [ -e "$f" ] || fail "$f missing from the bundle; it holds: $(ls | tr '\n' ' ')"
done
[ -x bpfverify ] || fail "bpfverify is not executable (mode $(stat -c %a bpfverify))"

out=$(./bpfverify capture_bpfel.o pkt_bpfel.o conn_bpfel.o 2>&1)
rc=$?
printf '%s\n' "$out" > "$log" 2>/dev/null || echo "warning: could not write $log"
printf '%s\n' "$out"
if [ "$rc" -ne 0 ]; then
  last=$(printf '%s\n' "$out" | tail -n 12 | oneline)
  case "$rc" in
    126|127) fail "bpfverify would not start (exit $rc; $(file -b bpfverify 2>/dev/null | cut -c1-80)): $last" ;;
    *) fail "bpfverify exit $rc, last lines:%0A$last" ;;
  esac
fi
echo "all programs loaded on $(uname -r)"
