//go:build linux

package pktcapture

// bpf2go compiles bpf/pkt.bpf.c into Go stubs (pkt_bpfel.go / pkt_bpfeb.go)
// plus the embedded CO-RE object files. Run `go generate ./...` on a Linux box
// with clang/llvm and libbpf headers installed (this dev host cannot).
//
// The -type flag surfaces the C struct as a Go type (pktPktEvent) so the loader
// can reference the layout; decode.go additionally decodes the ring-buffer
// records by explicit offset so the pure-Go tests need no generated code.
//
//go:generate go run github.com/cilium/ebpf/cmd/bpf2go -cc clang -cflags "-O2 -g -Wall -Werror" -type pkt_event pkt ./bpf/pkt.bpf.c -- -I./bpf -I../bpf
