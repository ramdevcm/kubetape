package main

// Turns bare EPERM/EACCES failures into an actionable message: which step
// failed, which capability or node setting is the likely cause, and where to
// look next. Portable (no OS-specific calls) so it is unit-testable anywhere.

import (
	"errors"
	"fmt"
	"os"
	"sort"
	"strconv"
	"strings"
	"syscall"
)

const troubleshootingDoc = "docs/troubleshooting.md"

// Linux capability numbers the agent cares about (include/uapi/linux/capability.h).
var capNames = map[int]string{
	2:  "DAC_READ_SEARCH",
	12: "NET_ADMIN",
	19: "SYS_PTRACE",
	21: "SYS_ADMIN",
	24: "SYS_RESOURCE",
	38: "PERFMON",
	39: "BPF",
}

// requiredCaps are always needed; NET_ADMIN only with the packet engine.
var requiredCaps = []int{39, 38, 24, 19, 2}

const capNetAdmin = 12

// parseCapEff reads the "CapEff:" mask out of /proc/<pid>/status text.
func parseCapEff(status string) (uint64, bool) {
	for _, line := range strings.Split(status, "\n") {
		if v, ok := strings.CutPrefix(line, "CapEff:"); ok {
			m, err := strconv.ParseUint(strings.TrimSpace(v), 16, 64)
			return m, err == nil
		}
	}
	return 0, false
}

// capList renders the capabilities in mask, known ones by name.
func capList(mask uint64) string {
	var names []string
	for bit := 0; bit < 64; bit++ {
		if mask&(1<<uint(bit)) == 0 {
			continue
		}
		if n, ok := capNames[bit]; ok {
			names = append(names, n)
		} else {
			names = append(names, "cap"+strconv.Itoa(bit))
		}
	}
	sort.Strings(names)
	return strings.Join(names, ",")
}

// missingCaps names the required capabilities absent from mask (a privileged
// container has every bit set, so nothing is reported missing).
func missingCaps(mask uint64, packetEngine bool) []string {
	need := append([]int(nil), requiredCaps...)
	if packetEngine {
		need = append(need, capNetAdmin)
	}
	var out []string
	for _, bit := range need {
		if mask&(1<<uint(bit)) == 0 {
			out = append(out, "CAP_"+capNames[bit])
		}
	}
	return out
}

// isPermErr reports whether err is a permission failure (EPERM or EACCES).
func isPermErr(err error) bool {
	return errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EACCES) || errors.Is(err, os.ErrPermission)
}

// effCaps is the agent's own effective capability mask, set at startup (0 and
// capsKnown=false when it could not be read).
var (
	effCaps   uint64
	capsKnown bool
)

// permissionHint returns a multi-line explanation for a permission error at the
// given step, or "" when err is not a permission error. step is one of
// "memlock", "load", "attach", "proc", "tcx".
func permissionHint(step string, err error) string {
	if !isPermErr(err) {
		return ""
	}
	var likely, extra string
	switch step {
	case "memlock":
		likely = "CAP_SYS_RESOURCE (needed to lift RLIMIT_MEMLOCK on kernels older than 5.11)"
	case "load":
		likely = "CAP_BPF (load eBPF programs and maps) or CAP_PERFMON, a seccomp profile blocking bpf(), an LSM (SELinux/AppArmor) denial, or kernel lockdown in confidentiality mode"
		extra = "try agent.seccompProfile=Unconfined, agent.seLinuxOptions.type=spc_t, or as a last resort agent.privileged=true"
	case "attach":
		likely = "CAP_PERFMON (attach tracepoints via perf_event_open), or a seccomp/LSM rule blocking perf_event_open"
		extra = "check that tracefs is mounted (hostPath /sys/kernel/debug) and try agent.seccompProfile=Unconfined"
	case "proc":
		likely = "CAP_SYS_PTRACE and CAP_DAC_READ_SEARCH, plus hostPID=true so /proc/<pid> matches host pids"
	case "tcx":
		likely = "CAP_NET_ADMIN (the packet engine attaches tc programs at the NIC), and kernel 6.6+"
		extra = "enable it only with agent.packetCapture.enabled=true, which adds the capability"
	default:
		likely = "a missing capability or a seccomp/LSM rule"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "\n  permission denied at step %q. Likely missing: %s.", step, likely)
	if capsKnown {
		if m := missingCaps(effCaps, step == "tcx"); len(m) > 0 {
			fmt.Fprintf(&b, "\n  This process lacks: %s (effective: %s).", strings.Join(m, ", "), capList(effCaps))
		} else {
			fmt.Fprintf(&b, "\n  The required capabilities are present (effective: %s), so suspect seccomp, an LSM, or kernel lockdown rather than a missing capability.", capList(effCaps))
		}
	}
	if extra != "" {
		fmt.Fprintf(&b, "\n  %s.", strings.ToUpper(extra[:1])+extra[1:])
	}
	fmt.Fprintf(&b, "\n  See %s and docs/install/permissions.md.", troubleshootingDoc)
	return b.String()
}
