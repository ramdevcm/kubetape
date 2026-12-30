//go:build linux

package connlifecycle

// bpf2go compiles bpf/conn.bpf.c into Go stubs (conn_bpfel.go / conn_bpfeb.go)
// plus embedded object files. Run `go generate ./...` on a Linux box with
// clang/llvm and libbpf headers installed.
//
// The include path adds ../bpf so this program reuses the SAME vmlinux.h that
// the capture agent already vendors (agent/bpf/vmlinux.h) — no second 3.9 MiB
// copy. -type conn_event surfaces the C event struct as a Go type so the loader
// can reference the generated objects; decode.go additionally hand-decodes the
// fixed layout so the pure-Go state machine builds and tests on any OS.
//
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror" -type conn_event conn ./bpf/conn.bpf.c -- -I./bpf -I../bpf
