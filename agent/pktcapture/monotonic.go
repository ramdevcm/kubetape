//go:build linux

package pktcapture

import "golang.org/x/sys/unix"

// monotonicNow returns CLOCK_MONOTONIC nanoseconds — the same clock domain as
// the kernel's bpf_ktime_get_ns() used to stamp packet events. Captured once at
// startup (loader.go) so kernel ts values can be mapped to wall-clock time for
// correlation with the L7 events.
func monotonicNow() int64 {
	var ts unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_MONOTONIC, &ts); err != nil {
		return 0
	}
	return ts.Sec*1_000_000_000 + ts.Nsec
}
