//go:build linux

package main

import (
	"os"
	"testing"
)

// The test binary is itself a Go program.
func TestDetectGoELF(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Skip(err)
	}
	if isGo, known := detectGoELF(exe); !isGo || !known {
		t.Fatalf("test binary: isGo=%v known=%v", isGo, known)
	}
	if isGo, known := detectGoELF("/nonexistent"); isGo || known {
		t.Fatalf("missing file must be unknown, got isGo=%v known=%v", isGo, known)
	}
	if isGo, known := detectGo(uint32(os.Getpid())); !isGo || !known {
		t.Fatalf("own pid via /proc: isGo=%v known=%v", isGo, known)
	}
}
