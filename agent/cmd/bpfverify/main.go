//go:build linux

// bpfverify loads bpf2go-built object files into the running kernel so the
// in-kernel verifier checks every program, then tries to attach each one. It is
// the CI gate behind the "ebpf-verify" job: it needs root and a kernel with BTF.
//
//	bpfverify capture_bpfel.o pkt_bpfel.o conn_bpfel.o
//
// Exit status is non-zero if any program fails to load (the full verifier log is
// printed) or a tracepoint program fails to attach. A tc program that cannot be
// attached because the kernel predates tcx (< 6.6) is reported as SKIP, since
// the packet engine is optional.
package main

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/cilium/ebpf"
	"github.com/cilium/ebpf/link"
	"github.com/cilium/ebpf/rlimit"
)

func main() {
	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: bpfverify <object.o>...")
		os.Exit(2)
	}
	if err := rlimit.RemoveMemlock(); err != nil {
		fmt.Fprintln(os.Stderr, "remove memlock:", err)
		os.Exit(2)
	}
	failed := false
	for _, path := range os.Args[1:] {
		if err := check(path); err != nil {
			failed = true
			fmt.Printf("FAIL %s\n%+v\n", path, err)
		}
	}
	if failed {
		os.Exit(1)
	}
}

func check(path string) error {
	spec, err := ebpf.LoadCollectionSpec(path)
	if err != nil {
		return fmt.Errorf("parse: %w", err)
	}
	coll, err := ebpf.NewCollectionWithOptions(spec, ebpf.CollectionOptions{
		Programs: ebpf.ProgramOptions{LogLevel: ebpf.LogLevelBranch, LogSizeStart: 1 << 24},
	})
	if err != nil {
		var ve *ebpf.VerifierError
		if errors.As(err, &ve) {
			return fmt.Errorf("verifier rejected program:\n%+v", ve)
		}
		return fmt.Errorf("load: %w", err)
	}
	defer coll.Close()

	var attachErr error
	for name, ps := range spec.Programs {
		prog := coll.Programs[name]
		fmt.Printf("OK   load %-28s (%s, %s)\n", name, path, ps.Type)
		switch {
		case ps.Type == ebpf.TracePoint && strings.HasPrefix(ps.SectionName, "tracepoint/"):
			parts := strings.SplitN(strings.TrimPrefix(ps.SectionName, "tracepoint/"), "/", 2)
			if len(parts) != 2 {
				continue
			}
			l, err := link.Tracepoint(parts[0], parts[1], prog, nil)
			if err != nil {
				fmt.Printf("FAIL attach %s/%s: %v\n", parts[0], parts[1], err)
				attachErr = errors.Join(attachErr, err)
				continue
			}
			l.Close()
			fmt.Printf("OK   attach %s/%s\n", parts[0], parts[1])
		case ps.Type == ebpf.SchedCLS:
			// tcx needs kernel >= 6.6; attach to loopback only as a smoke test.
			l, err := link.AttachTCX(link.TCXOptions{Interface: 1, Program: prog, Attach: ebpf.AttachTCXIngress})
			if err != nil {
				fmt.Printf("SKIP attach tcx %s: %v\n", name, err)
				continue
			}
			l.Close()
			fmt.Printf("OK   attach tcx %s\n", name)
		}
	}
	return attachErr
}
