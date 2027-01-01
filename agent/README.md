# kubetape agent

Linux eBPF capture agent. Runs on each node (DaemonSet), captures **plaintext
HTTP/1.1** off the socket I/O syscalls (`read`/`write`, `readv`/`writev`,
`recvfrom`/`sendto`, `recvmsg`/`sendmsg`) via CO-RE eBPF, reassembles per
connection, drops connection state on `close`, and POSTs each request/response
pair to the hub as the wire Event defined in `../CONTRACT.md`. With
`KUBETAPE_FORWARD=tagged` only requests carrying a `KUBETAPE_JOURNEY_HEADERS`
header (and the calls a process makes within `KUBETAPE_TAGGED_WINDOW` of serving
one) leave the node, which keeps inter-AZ transfer to journey traffic. Vectored writes
matter: Node answers with `writev([headers, body])`, so a `write`-only hook
misses every Express response that has a body.

> **Linux only.** The eBPF program and the loader (`main.go`, `gen.go`, the
> bpf2go-generated files) are built behind `//go:build linux`. They will **not**
> compile or run on macOS — that is expected. The HTTP parsing/reassembly logic
> (`http_parse.go`, `event.go`) is pure Go with no build tags, so
> `go test ./...` runs anywhere.

## Attribution by thread id

The kernel record carries the thread id (TID) of the task that made each syscall.
The agent uses it for one exact rule, and only for 1:1 thread-per-request processes
(a Java servlet container on platform threads, classic Python or Ruby workers). A
link is made only when all of these hold:

- the process is known not to be a Go binary (checked once per pid from the ELF
  sections of `/proc/<pid>/exe`, so it needs the same `/proc` access as the socket
  resolver; if it cannot be read, no link);
- the process has exactly one inbound request in flight, tagged or not, on any thread;
- that request is journey-tagged and was read by the thread that now writes the call.

Then the untagged outbound request is stamped `viaThread` with the inbound event's id and
the hub shows `attribution: thread`. Nothing is injected into packets or headers, and no
extra capability is needed.

**Why so strict.** Go and other M:N runtimes (goroutines, Java virtual threads) move a
request between OS threads. A thread that read request A can later run request B's
goroutine and write B's call, with A still the only request that thread holds. Only a
process-wide check and the runtime check rule that out, so the link is refused instead of
guessed. The cost is that a blocking server under concurrent load falls back to timing.

In every refused case the hub falls back to timing containment, which counts overlapping
candidates as unattributed and never guesses: Go, async and event-loop runtimes (Node),
thread-pool or executor hand-offs, reactive stacks, several requests in flight, an
unreadable `/proc`, or a response that was never seen (the link expires after
`KUBETAPE_TAGGED_WINDOW`).

## Layout

| File | Purpose |
|------|---------|
| `bpf/capture.bpf.c` | CO-RE eBPF: tracepoints `sys_enter_write`, `sys_enter_read`, `sys_exit_read`; emits chunks over `BPF_MAP_TYPE_RINGBUF`. |
| `gen.go` | `//go:generate` bpf2go directive (Linux). |
| `main.go` | Loader: attaches tracepoints, drains ringbuf, per-connection reassembly, POSTs events (Linux). |
| `http_parse.go` | Pure-Go HTTP/1.1 stream reassembly + request/response pairing (portable, tested). |
| `event.go` | Wire types mirroring the contract. |
| `http_parse_test.go` | Unit tests for the parser (run on any OS). |

## Build prerequisites (Linux)

- Go 1.22+
- `clang`/`llvm` (>= 12) and `libbpf` dev headers (for bpf2go)
- Target kernel **>= 5.8 with BTF** (`/sys/kernel/btf/vmlinux` present). Tested against 6.12.

## Generating `vmlinux.h`

CO-RE compiles against a `vmlinux.h` generated from the **build host's** BTF; the
resulting object is then relocated at load time against the *node's* BTF, so no
kernel headers are needed at runtime (no runtime
header compilation).

Generate it once with `bpftool` (note: it's `bpftool btf ...`, sometimes written
`bpf btf`):

```sh
bpftool btf dump file /sys/kernel/btf/vmlinux format c > bpf/vmlinux.h
```

`bpf/vmlinux.h` is checked in (generated from a reference kernel BTF; regenerate with `bpftool btf dump file /sys/kernel/btf/vmlinux format c`).

## Build

```sh
go generate ./...   # runs bpf2go -> capture_bpfel.go, capture_bpfeb.go, *.o
go build ./...      # produces the agent binary (Linux)
```

## Test (any OS)

```sh
go test ./...       # exercises the pure-Go HTTP reassembly/parser
```

## Run

Requires `CAP_BPF`/`CAP_PERFMON` (or root) and host PID namespace to see other
pods' syscalls.

| Env | Default | Meaning |
|-----|---------|---------|
| `KUBETAPE_HUB_URL` | `http://kubetape-hub:8080/ingest` | Hub ingest endpoint. |
| `KUBETAPE_NODE` | hostname | Node name stamped on events. |
| `KUBETAPE_POD` / `KUBETAPE_NAMESPACE` | empty | Optional source pod/namespace enrichment. |

## Design notes & MVP limits

- **Plaintext HTTP/1.1 only.** No TLS (would need uprobes on `SSL_*`), no HTTP/2,
  gRPC, or DB protocols — per the contract non-goals.
- Connections are keyed by `pid+fd`. Requests are matched to responses FIFO,
  which is correct for HTTP/1.1 keep-alive ordering.
- Bodies truncated at 64KB (`bodyTruncated:true`); non-UTF-8 bodies are
  base64-encoded with `bodyEncoding:"base64"`.
- `src`/`dst` IP:port are **not** resolved from the socket in v1 (the BPF program
  captures buffers, not the `struct sock`). `node` and optional pod/namespace are
  populated; IP/port enrichment is a follow-up (parse `/proc/<pid>/net` or add a
  `sock`-aware probe).
- Ring buffer is 16 MiB; on overflow chunks are dropped and the reassembler
  resyncs on the next parseable message boundary.
