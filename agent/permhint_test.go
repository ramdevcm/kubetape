package main

import (
	"errors"
	"fmt"
	"strings"
	"syscall"
	"testing"
)

func TestParseCapEff(t *testing.T) {
	st := "Name:\tkubetape-agent\nCapEff:\t000000c001080004\nCapBnd:\t0\n"
	m, ok := parseCapEff(st)
	if !ok || m != 0xc001080004 {
		t.Fatalf("got %x %v", m, ok)
	}
	if _, ok := parseCapEff("nothing here"); ok {
		t.Fatal("must not parse")
	}
}

func TestCapListAndMissing(t *testing.T) {
	// BPF(39) PERFMON(38) SYS_RESOURCE(24) SYS_PTRACE(19) DAC_READ_SEARCH(2)
	var full uint64
	for _, b := range requiredCaps {
		full |= 1 << uint(b)
	}
	if got := missingCaps(full, false); len(got) != 0 {
		t.Fatalf("full set must have nothing missing, got %v", got)
	}
	if got := missingCaps(full, true); len(got) != 1 || got[0] != "CAP_NET_ADMIN" {
		t.Fatalf("packet engine needs NET_ADMIN, got %v", got)
	}
	noBPF := full &^ (1 << 39)
	if got := missingCaps(noBPF, false); len(got) != 1 || got[0] != "CAP_BPF" {
		t.Fatalf("want CAP_BPF missing, got %v", got)
	}
	if s := capList(full); !strings.Contains(s, "BPF") || !strings.Contains(s, "PERFMON") {
		t.Fatalf("capList: %s", s)
	}
}

func TestPermissionHint(t *testing.T) {
	wrapped := fmt.Errorf("attach syscalls/sys_enter_read: %w", syscall.EPERM)
	capsKnown, effCaps = true, 1<<39 // BPF only
	defer func() { capsKnown, effCaps = false, 0 }()

	h := permissionHint("attach", wrapped)
	for _, want := range []string{"CAP_PERFMON", "lacks:", "troubleshooting.md", `step "attach"`} {
		if !strings.Contains(h, want) {
			t.Errorf("hint missing %q:\n%s", want, h)
		}
	}
	if permissionHint("attach", errors.New("no such file")) != "" {
		t.Fatal("non-permission errors get no hint")
	}
	// all required caps present: point at seccomp/LSM instead
	var full uint64
	for _, b := range requiredCaps {
		full |= 1 << uint(b)
	}
	effCaps = full
	if h := permissionHint("load", syscall.EACCES); !strings.Contains(h, "seccomp, an LSM") {
		t.Errorf("with all caps present expect the seccomp/LSM pointer:\n%s", h)
	}
}
