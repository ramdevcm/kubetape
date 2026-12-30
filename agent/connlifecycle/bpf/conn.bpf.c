// SPDX-License-Identifier: GPL-2.0-only OR BSD-2-Clause
// kubetape connection-lifecycle capture — CO-RE eBPF program (OPTION 2).
//
// This is the LIGHTWEIGHT connection-lifecycle path: it does NOT copy packet
// payloads (that is capture.bpf.c's job). It observes TCP state transitions and
// emits one small fixed-size event per transition so userspace can reconstruct
// a per-4-tuple lifecycle: SYN_SENT -> ESTABLISHED -> CLOSE/RST with timing
// (handshake RTT = established_ts - syn_sent_ts, connection duration, and
// whether the close was a clean FIN teardown or a reset).
//
// Primary hook: tracepoint sock/inet_sock_set_state. It is stable ABI across
// kernels, fires on every TCP state change with both old and new state, and
// carries the 4-Jtuple in the trace record — no struct-sock walking required for
// the common case. Optional secondary hook: kprobe/tcp_connect for a precise
// active-open (connect()) timestamp.
//
// CO-RE: includes vmlinux.h (shared with the capture agent via the bpf2go
// include path). Compiled once, relocated at load against the node's BTF.

#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>

char LICENSE[] SEC("license") = "Dual BSD/GPL";

// AF_INET / IPPROTO_TCP — only IPv4 TCP is tracked here.
#define AF_INET_ 2
#define IPPROTO_TCP_ 6

// Sentinel oldstate value used by the optional tcp_connect kprobe to mark an
// event as a connect() initiation (not a real state-machine transition). The
// userspace state machine treats it as an active-open hint. Real oldstate
// values are TCP_* (1..12), so 0xff never collides.
#define STATE_CONNECT_HINT 0xff

// conn_event mirrors the Go decoder in decode.go. Fixed 32 bytes, 8-byte
// aligned — no payload, so the ring buffer stays tiny even under connection
// churn.
//
//   off 0  u64 ts_ns      bpf_ktime_get_ns() at the transition (monotonic)
//   off 8  u32 pid        thread id (current task; best-effort for TP)
//   off 12 u32 tgid       process id
//   off 16 u32 saddr      local IPv4, network byte order
//   off 20 u32 daddr      remote IPv4, network byte order
//   off 24 u16 sport      local port, host byte order
//   off 26 u16 dport      remote port, host byte order
//   off 28 u8  oldstate   previous TCP_* state (or STATE_CONNECT_HINT)
//   off 29 u8  newstate   new TCP_* state
//   off 30 u8  family     AF_INET
//   off 31 u8  protocol   IPPROTO_TCP
struct conn_event {
    __u64 ts_ns;
    __u32 pid;
    __u32 tgid;
    __u32 saddr;
    __u32 daddr;
    __u16 sport;
    __u16 dport;
    __u8  oldstate;
    __u8  newstate;
    __u8  family;
    __u8  protocol;
};

// Force struct conn_event into the object BTF so bpf2go's `-type conn_event`
// can surface it as a Go type (compiler prunes otherwise-unreferenced types).
const struct conn_event *unused_conn_event __attribute__((unused));

// Ring buffer to userspace. Events are 32B and pre-filtered to TCP/IPv4, so a
// 256 KiB ring absorbs heavy connection churn with room to spare.
struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, 1 << 18); // 256 KiB
} conn_events SEC(".maps");

// ---- primary: TCP state-transition tracepoint ----------------------------
//
// SEC("tracepoint/sock/inet_sock_set_state"): the context is the kernel-
// generated struct trace_event_raw_inet_sock_set_state (in vmlinux.h). Fields
// are read with BPF_CORE_READ so their offsets relocate against the node BTF.
//
// The tracepoint stores sport/dport already host-ordered (ntohs applied in the
// kernel TP_fast_assign) and saddr/daddr as raw __be32 byte arrays (network
// byte order), matching how the capture agent renders addresses downstream.
SEC("tracepoint/sock/inet_sock_set_state")
int tp_inet_sock_set_state(struct trace_event_raw_inet_sock_set_state *ctx) {
    __u16 protocol = BPF_CORE_READ(ctx, protocol);
    if (protocol != IPPROTO_TCP_)
        return 0;

    __u16 family = BPF_CORE_READ(ctx, family);
    if (family != AF_INET_)
        return 0; // IPv4 only for now; IPv6 lives in saddr_v6/daddr_v6

    struct conn_event *e = bpf_ringbuf_reserve(&conn_events, sizeof(*e), 0);
    if (!e)
        return 0; // ring full — drop; userspace tolerates gaps

    e->ts_ns = bpf_ktime_get_ns();
    __u64 id = bpf_get_current_pid_tgid();
    e->tgid = id >> 32;
    e->pid  = (__u32)id;

    // saddr/daddr are __u8[4] holding the raw __be32; copy the 4 bytes straight
    // into a u32 so the in-memory (network) byte order is preserved.
    e->saddr = 0;
    e->daddr = 0;
    BPF_CORE_READ_INTO(&e->saddr, ctx, saddr);
    BPF_CORE_READ_INTO(&e->daddr, ctx, daddr);

    e->sport = BPF_CORE_READ(ctx, sport);
    e->dport = BPF_CORE_READ(ctx, dport);
    e->oldstate = (__u8)BPF_CORE_READ(ctx, oldstate);
    e->newstate = (__u8)BPF_CORE_READ(ctx, newstate);
    e->family   = AF_INET_;
    e->protocol = IPPROTO_TCP_;

    bpf_ringbuf_submit(e, 0);
    return 0;
}

// NOTE: an optional kprobe/tcp_connect (BPF_KPROBE) was removed — its PT_REGS
// macros require a per-arch __TARGET_ARCH define that breaks the multi-arch
// (bpfel+bpfeb) build. The inet_sock_set_state tracepoint above already
// captures every TCP state transition (incl. CLOSE->SYN_SENT for active opens),
// so the state machine is complete without it. Can be reintroduced per-arch
// later if earliest-possible connect timing/process attribution is needed.
