package main

import (
	"regexp"
	"strconv"
)

// schedPID extracts the PID from the first line of /proc/self/sched, which reads
// like "kubetape-agent (4242, #threads: 9)". That PID is in the initial PID
// namespace, which is the one the kernel-side program sees, whether or not this
// process is in its own PID namespace (agent.hostPID=false makes os.Getpid()
// return a namespaced value such as 1, which would be the wrong self_tgid).
var schedPIDRe = regexp.MustCompile(`\((\d+), #threads`)

func parseSchedPID(firstLine string) (int, bool) {
	m := schedPIDRe.FindStringSubmatch(firstLine)
	if m == nil {
		return 0, false
	}
	n, err := strconv.Atoi(m[1])
	return n, err == nil && n > 0
}
