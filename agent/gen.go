//go:build linux

package main

// bpf2go compiles bpf/capture.bpf.c into Go stubs (capture_bpfel.go /
// capture_bpfeb.go) plus embedded object files. Run `go generate ./...` on a
// Linux box with clang/llvm and libbpf headers installed.
//
// The -type flags surface the C structs as Go types (captureDataEvent) so the
// loader can decode ring-buffer records without hand-writing the layout.
//
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror" -type data_event capture ./bpf/capture.bpf.c -- -I./bpf
