// SPDX-License-Identifier: GPL-2.0-only OR BSD-2-Clause
// kubetape capture agent — CO-RE eBPF program.
//
// Attaches to the socket I/O syscall tracepoints (read/write, readv/writev,
// sendto/recvfrom, sendmsg/recvmsg) plus close, and emits plaintext socket
// buffers over a ring buffer. Userspace reassembles per-connection streams and
// parses HTTP/1.1. Plaintext only (no TLS) per the kubetape contract.
//
// CO-RE: this file includes vmlinux.h (generated from the target node's BTF).
// It is compiled ONCE and relocated at load time against the running kernel's
// /sys/kernel/btf/vmlinux — no runtime kernel-header compilation.

#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_tracing.h>
#include <bpf/bpf_core_read.h>
#include <bpf/bpf_endian.h>

char LICENSE[] SEC("license") = "Dual BSD/GPL";

// Max plaintext bytes copied per syscall chunk. Userspace stitches chunks back
// into a byte stream, so a modest cap here is fine and keeps the event small.
#define MAX_CHUNK 4096

// direction values
#define DIR_INGRESS 0 // data read() from socket (responses we receive / requests we serve)
#define DIR_EGRESS  1 // data write() to socket (requests we send / responses we serve)
#define DIR_CLOSE   2 // fd closed: userspace drops the connection state (len = 0)

// A single syscall may carry far more than MAX_CHUNK (a 20KB JSON body in one
// write()). Copy it as up to MAX_CHUNKS_PER_CALL consecutive chunks so the
// stream reassembles; anything beyond is truncated, matching the 64KB body cap.
#define MAX_CHUNKS_PER_CALL 16
// Bounded iovec walk for writev/readv/sendmsg/recvmsg.
#define MAX_IOV 16

struct data_event {
    __u32 pid;
    __u32 tgid;
    __s32 fd;
    __u8  direction;
    __u32 len;        // actual bytes captured in `data`
    __u32 saddr;      // local IPv4 (network byte order), 0 if unresolved
    __u32 daddr;      // remote IPv4 (network byte order)
    __u16 sport;      // local port (host byte order)
    __u16 dport;      // remote port (host byte order)
    __u64 off;        // stream offset of data[0] in this direction (bytes since the connection was first seen)
    __u8  data[MAX_CHUNK];
};

// Force `struct data_event` into the object's BTF so bpf2go's `-type data_event`
// can surface it as a Go type. Without a reference the compiler prunes it.
const struct data_event *unused_data_event __attribute__((unused));

// Ring buffer to userspace.
struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, 1 << 22); // 4 MiB — HTTP-only capture is pre-filtered
} events SEC(".maps");

// The agent's own tgid, set by the loader before load (os.Getpid(); the host
// PID because the agent pod runs with hostPID). Its hub POSTs are plaintext HTTP
// and must never be captured, or every forwarded event would create another.
const volatile __u32 self_tgid = 0;

static __always_inline int is_self(__u32 tgid) {
    return self_tgid != 0 && tgid == self_tgid;
}

// http_conns tracks connections (keyed by tgid<<32 | fd) whose first captured
// chunk looked like HTTP. Once marked, ALL subsequent chunks on that fd are
// captured so multi-write messages/bodies reassemble correctly. The value holds
// the resolved tuple and one stream offset per direction (see submit_chunk).
// LRU so it self-evicts on fd churn.
struct conn_state {
    __u64 off[2]; // bytes seen so far per direction (ingress, egress)
    __u32 saddr, daddr;
    __u16 sport, dport;
    __u32 pad;
};

struct {
    __uint(type, BPF_MAP_TYPE_LRU_HASH);
    __uint(max_entries, 65536);
    __type(key, __u64);
    __type(value, struct conn_state);
} http_conns SEC(".maps");

static __always_inline __u64 conn_key(__u32 tgid, __s32 fd) {
    return ((__u64)tgid << 32) | (__u32)fd;
}

// fd_sock returns 1 if `fd` of the current task is a socket (0 otherwise: not a
// socket, out of range, unreadable), and fills the IPv4 tuple best-effort by
// walking task_struct -> files -> fdt -> fd[fd] -> file -> private_data (struct
// socket) -> sk (struct sock). All reads are CO-RE, so offsets relocate against
// the node's BTF at load. The tuple is left zeroed when unresolved (non-v4-mapped
// IPv6, unreadable): it is enrichment only and must not gate capture, userspace
// has a /proc fallback.
struct tuple4 { __u32 saddr, daddr; __u16 sport, dport; };

static __always_inline int fd_sock(__s32 fd, struct tuple4 *t) {
    t->saddr = t->daddr = 0;
    t->sport = t->dport = 0;
    if (fd < 0)
        return 0;

    struct task_struct *task = (struct task_struct *)bpf_get_current_task();
    if (!task)
        return 0;
    struct fdtable *fdt = BPF_CORE_READ(task, files, fdt);
    if (!fdt)
        return 0;
    if ((__u32)fd >= BPF_CORE_READ(fdt, max_fds))
        return 0;
    struct file **fdd = BPF_CORE_READ(fdt, fd);
    if (!fdd)
        return 0;
    struct file *file;
    if (bpf_probe_read_kernel(&file, sizeof(file), &fdd[fd]) != 0 || !file)
        return 0;

    // Only S_IFSOCK inodes have a struct socket in private_data. Pipes, files,
    // ttys and eventfds keep something else there, which must not be read as one.
    __u16 mode = BPF_CORE_READ(file, f_inode, i_mode);
    if ((mode & 0170000) != 0140000 /* S_IFSOCK */)
        return 0;

    struct socket *sock = BPF_CORE_READ(file, private_data);
    if (!sock)
        return 0;
    struct sock *sk = BPF_CORE_READ(sock, sk);
    if (!sk)
        return 0;

    __u16 family = BPF_CORE_READ(sk, __sk_common.skc_family);
    if (family == 2 /* AF_INET */) {
        t->saddr = BPF_CORE_READ(sk, __sk_common.skc_rcv_saddr);
        t->daddr = BPF_CORE_READ(sk, __sk_common.skc_daddr);
    } else if (family == 10 /* AF_INET6 */ && bpf_core_field_exists(sk->__sk_common.skc_v6_daddr)) {
        // Dual-stack listeners ([::]:port) carry IPv4 clients as v4-mapped
        // ::ffff:a.b.c.d. Report those as IPv4; real IPv6 stays unresolved.
        struct in6_addr a6, b6;
        if (bpf_core_read(&a6, sizeof(a6), &sk->__sk_common.skc_v6_rcv_saddr) != 0 ||
            bpf_core_read(&b6, sizeof(b6), &sk->__sk_common.skc_v6_daddr) != 0)
            return 1;
        if (a6.in6_u.u6_addr32[0] == 0 && a6.in6_u.u6_addr32[1] == 0 &&
            a6.in6_u.u6_addr32[2] == bpf_htonl(0xffff) &&
            b6.in6_u.u6_addr32[0] == 0 && b6.in6_u.u6_addr32[1] == 0 &&
            b6.in6_u.u6_addr32[2] == bpf_htonl(0xffff)) {
            t->saddr = a6.in6_u.u6_addr32[3];
            t->daddr = b6.in6_u.u6_addr32[3];
        } else {
            return 1;
        }
    } else {
        // AF_UNIX, AF_NETLINK, AF_PACKET ... and IPv6 on a kernel built without
        // it: not a TCP/IP connection we describe.
        return family == 10 ? 1 : 0;
    }
    t->sport = BPF_CORE_READ(sk, __sk_common.skc_num);              // host order
    __u16 dport_be = BPF_CORE_READ(sk, __sk_common.skc_dport);
    t->dport = (dport_be >> 8) | (dport_be << 8);                   // ntohs
    return 1;
}

// looks_like_http peeks the first few user bytes and returns 1 only when they
// begin an HTTP/1.x request line (a known method) or a response ("HTTP/").
// This is the cheap pre-filter that keeps us from copying + shipping binary
// protocol traffic (DB wire protocols, gRPC frames, TLS records) that userspace
// would only discard. Reads at most 8 bytes onto the stack.
static __always_inline int looks_like_http(const void *ubuf, __u64 count) {
    if (count < 5)
        return 0;
    char p[8] = {};
    __u32 n = count < 8 ? (__u32)count : 8;
    if (bpf_probe_read_user(&p, n & 7 ? n & 7 : 8, ubuf) < 0)
        return 0;
    // response
    if (p[0]=='H'&&p[1]=='T'&&p[2]=='T'&&p[3]=='P'&&p[4]=='/') return 1;
    // request methods
    if (p[0]=='G'&&p[1]=='E'&&p[2]=='T'&&p[3]==' ') return 1;              // GET
    if (p[0]=='P'&&p[1]=='O'&&p[2]=='S'&&p[3]=='T'&&p[4]==' ') return 1;   // POST
    if (p[0]=='P'&&p[1]=='U'&&p[2]=='T'&&p[3]==' ') return 1;              // PUT
    if (p[0]=='H'&&p[1]=='E'&&p[2]=='A'&&p[3]=='D'&&p[4]==' ') return 1;   // HEAD
    if (p[0]=='D'&&p[1]=='E'&&p[2]=='L'&&p[3]=='E') return 1;              // DELETE
    if (p[0]=='P'&&p[1]=='A'&&p[2]=='T'&&p[3]=='C') return 1;              // PATCH
    if (p[0]=='O'&&p[1]=='P'&&p[2]=='T'&&p[3]=='I') return 1;              // OPTIONS
    return 0;
}

// ---------------------------------------------------------------------------
// Drop accounting. Ring buffers have no built-in lost counter, so every place
// that can lose bytes bumps a per-CPU counter; userspace sums and exports it.
// The per-connection stream offset (conn_state.off) turns any such loss into a
// detectable gap: userspace compares data_event.off with the bytes it has seen.
// ---------------------------------------------------------------------------
#define DROP_RING_FULL  0 // ring buffer reserve failed
#define DROP_CHUNK_CAP  1 // syscall larger than MAX_CHUNKS_PER_CALL chunks
#define DROP_IOV_CAP    2 // iovec walk stopped before the syscall's byte count
#define DROP_READ_FAULT 3 // bpf_probe_read_user failed
#define DROP_CLOSE_LOST 4 // close marker could not be sent
#define DROP_STASH      5 // stash/state map update failed
#define DROP_NREASONS   8

struct {
    __uint(type, BPF_MAP_TYPE_PERCPU_ARRAY);
    __uint(max_entries, DROP_NREASONS);
    __type(key, __u32);
    __type(value, __u64);
} drops SEC(".maps");

static __always_inline void count_drop(__u32 reason) {
    __u64 *v = bpf_map_lookup_elem(&drops, &reason);
    if (v)
        *v += 1;
}

// emit_chunk copies up to MAX_CHUNK bytes of one already-accepted connection.
// `off` is the stream offset of the first byte of this chunk.
static __always_inline int emit_chunk(__s32 fd, __u8 dir, const void *ubuf, __u32 len, const struct tuple4 *t, __u64 off) {
    struct data_event *e = bpf_ringbuf_reserve(&events, sizeof(*e), 0);
    if (!e) {
        count_drop(DROP_RING_FULL);
        return -1; // ring full: counted; userspace sees the offset gap
    }
    __u64 id = bpf_get_current_pid_tgid();
    e->tgid = id >> 32;
    e->pid  = (__u32)id;
    e->fd   = fd;
    e->direction = dir;
    e->len  = len;
    e->saddr = t->saddr;
    e->daddr = t->daddr;
    e->sport = t->sport;
    e->dport = t->dport;
    e->off  = off;
    // bounded copy from user space; verifier needs the &(MAX_CHUNK-1) mask
    __u32 n = len;
    barrier_var(n);
    if (bpf_probe_read_user(&e->data, n & (MAX_CHUNK - 1), ubuf) < 0) {
        bpf_ringbuf_discard(e, 0);
        count_drop(DROP_READ_FAULT);
        return -1;
    }
    bpf_ringbuf_submit(e, 0);
    return 0;
}

// submit_chunk is a GLOBAL (non-static, noinline) BPF function: the verifier
// checks its body once instead of re-exploring it at every call site. Inlined
// into the iovec walkers it blew past the 1M-instruction budget. Global
// functions take scalar arguments only, so the user pointer travels as a __u64.
//
// Order of checks, cheapest first: our own process, the connection table, the
// HTTP sniff, then the (more expensive) socket check, only for new connections.
__attribute__((noinline)) int submit_chunk(__s32 fd, __u8 dir, __u64 ubuf_addr, __u64 count) {
    const void *ubuf = (const void *)ubuf_addr;
    if (count == 0)
        return 0;

    __u64 id0 = bpf_get_current_pid_tgid();
    __u32 tgid = id0 >> 32;
    if (is_self(tgid))
        return 0; // never capture the agent's own hub traffic
    __u64 ck = conn_key(tgid, fd);

    struct conn_state *cs = bpf_map_lookup_elem(&http_conns, &ck);
    if (!cs) {
        // New connection: capture only if this chunk starts an HTTP message and
        // the fd really is a socket (not a pipe/file/tty carrying log lines).
        if (!looks_like_http(ubuf, count))
            return 0;
        struct tuple4 t0;
        if (!fd_sock(fd, &t0))
            return 0;
        struct conn_state ns = {};
        ns.saddr = t0.saddr;
        ns.daddr = t0.daddr;
        ns.sport = t0.sport;
        ns.dport = t0.dport;
        bpf_map_update_elem(&http_conns, &ck, &ns, BPF_ANY);
        cs = bpf_map_lookup_elem(&http_conns, &ck);
        if (!cs) {
            count_drop(DROP_STASH);
            return 0;
        }
    }
    // An unresolved tuple (real IPv6) stays zero: it is enrichment only, userspace
    // has a /proc fallback, and re-walking the socket on every chunk is wasted work.

    struct tuple4 t;
    t.saddr = cs->saddr;
    t.daddr = cs->daddr;
    t.sport = cs->sport;
    t.dport = cs->dport;

    // Stream offset: advance by the FULL byte count whether or not every byte is
    // captured below, so any loss shows up as a gap in the next record's offset.
    __u32 d = dir & 1;
    __u64 base = cs->off[d];
    cs->off[d] = base + count;

    // Copy the payload as consecutive chunks of at most MAX_CHUNK-1 bytes:
    // emit_chunk masks the length with (MAX_CHUNK-1) for the verifier, and a
    // full 4096 would mask to zero.
    const __u32 step = MAX_CHUNK - 1;
    __u64 off = 0;
    int failed = 0;
    for (int i = 0; i < MAX_CHUNKS_PER_CALL; i++) {
        if (off >= count)
            break;
        __u64 rem = count - off;
        __u32 len = rem > step ? step : (__u32)rem;
        if (emit_chunk(fd, dir, (const char *)ubuf + off, len, &t, base + off) < 0) {
            failed = 1;
            break;
        }
        off += len;
    }
    if (!failed && off < count)
        count_drop(DROP_CHUNK_CAP);
    return 0;
}

// skip_bytes advances a connection's stream offset for bytes we did not
// capture (iovecs beyond the walk cap), so userspace detects the gap.
static __always_inline void skip_bytes(__s32 fd, __u8 dir, __u64 n) {
    __u64 ck = conn_key(bpf_get_current_pid_tgid() >> 32, fd);
    struct conn_state *cs = bpf_map_lookup_elem(&http_conns, &ck);
    if (!cs)
        return;
    __u32 d = dir & 1;
    cs->off[d] += n;
    count_drop(DROP_IOV_CAP);
}

// submit_iov walks a user iovec array (writev/readv/sendmsg/recvmsg) and submits
// each buffer in order, up to `budget` bytes in total (the syscall's byte count).
static __always_inline int submit_iov(__s32 fd, __u8 dir, const struct iovec *uiov, __u64 iovcnt, __u64 budget) {
    for (int i = 0; i < MAX_IOV; i++) {
        if (i >= iovcnt || budget == 0)
            break;
        struct iovec v;
        if (bpf_probe_read_user(&v, sizeof(v), &uiov[i]) < 0) {
            count_drop(DROP_READ_FAULT);
            break;
        }
        __u64 n = v.iov_len;
        if (n > budget)
            n = budget;
        if (n > 0)
            submit_chunk(fd, dir, (__u64)v.iov_base, n);
        budget -= n;
    }
    if (budget > 0)
        skip_bytes(fd, dir, budget); // iovecs we did not walk: make the loss visible
    return 0;
}

// ---- All data syscalls: stash at entry, capture at exit ----------------------
// Captured at EXIT with the syscall's return value as the byte budget, for sends
// as well as receives: a non-blocking write can return -EAGAIN or a short count,
// and the application then retries the same bytes, so capturing the requested
// length at entry would duplicate them in the stream. The user buffer is still
// mapped at exit.
//
// One stash map serves every data syscall: a thread is inside at most one
// syscall at a time. `nr` guards against a stale entry whose exit never fired.
#define RK_BUF 0 // buf is a plain user buffer (read, write, recvfrom, sendto)
#define RK_IOV 1 // buf is a struct iovec*, cnt = iovcnt (readv, writev)
#define RK_MSG 2 // buf is a struct user_msghdr* (recvmsg, sendmsg)
#define MSG_PEEK_FLAG 0x2   // peeked bytes are returned again by the next recv
#define MSG_TRUNC_FLAG 0x20 // ret can exceed the buffer: not safe to copy ret bytes
struct io_args {
    __u64 buf;
    __u64 cnt;
    __s32 fd;
    __s32 nr;
    __u8  kind;
    __u8  dir;
    __u8  peek; // MSG_PEEK or MSG_TRUNC: do not capture this call
    __u8  pad[5];
};

struct {
    __uint(type, BPF_MAP_TYPE_LRU_HASH); // LRU: threads parked in a syscall never block new entries
    // An LRU eviction of an in-flight entry cannot be detected at exit (no fd
    // there); the size makes it unlikely: 65,536 threads parked in a syscall at once.
    __uint(max_entries, 65536);
    __type(key, __u64);   // pid_tgid
    __type(value, struct io_args);
} active_io SEC(".maps");

static __always_inline void stash_io(__s32 nr, __s32 fd, __u8 kind, __u8 dir, __u8 peek, __u64 buf, __u64 cnt) {
    __u64 id = bpf_get_current_pid_tgid();
    __u32 tgid = id >> 32;
    if (is_self(tgid))
        return;
    // Known HTTP connection: skip the socket walk. Otherwise only stash sockets,
    // so reads of files/pipes/eventfds cost no map traffic.
    __u64 ck = conn_key(tgid, fd);
    struct conn_state *tracked = bpf_map_lookup_elem(&http_conns, &ck);
    if (!tracked) {
        struct tuple4 t;
        if (!fd_sock(fd, &t))
            return;
    }
    struct io_args a = {};
    a.buf = buf;
    a.cnt = cnt;
    a.fd = fd;
    a.nr = nr;
    a.kind = kind;
    a.dir = dir;
    a.peek = peek;
    if (bpf_map_update_elem(&active_io, &id, &a, BPF_ANY) != 0) {
        count_drop(DROP_STASH);
        // This call's bytes will not be captured. On a tracked connection poison
        // the stream offset so the next record mismatches and userspace resets.
        if (tracked)
            tracked->off[dir & 1] += 1;
    }
}

static __always_inline int finish_io(__s32 nr, __s64 ret) {
    __u64 id = bpf_get_current_pid_tgid();
    struct io_args *a = bpf_map_lookup_elem(&active_io, &id);
    if (!a)
        return 0;
    if (a->nr == nr && ret > 0 && !a->peek) {
        __s32 fd = a->fd;
        __u8 dir = a->dir;
        if (a->kind == RK_BUF) {
            submit_chunk(fd, dir, a->buf, (__u64)ret);
        } else if (a->kind == RK_IOV) {
            submit_iov(fd, dir, (const struct iovec *)a->buf, a->cnt, (__u64)ret);
        } else {
            struct user_msghdr m;
            if (bpf_probe_read_user(&m, sizeof(m), (const void *)a->buf) == 0)
                submit_iov(fd, dir, m.msg_iov, m.msg_iovlen, (__u64)ret);
            else {
                // msghdr unreadable: the bytes are lost; keep the offset honest.
                skip_bytes(fd, dir, (__u64)ret);
                count_drop(DROP_READ_FAULT);
            }
        }
    }
    bpf_map_delete_elem(&active_io, &id);
    return 0;
}

// Tracepoint contexts (64-bit syscall ABI): 8-byte common header, int
// __syscall_nr (+4 pad), then one 8-byte slot per argument.
struct sys_exit_ctx {
    __u64 unused;
    __s32 __syscall_nr;
    __u32 pad;
    __s64 ret; // bytes transferred, or negative errno
};

struct sys_enter_fd_buf_cnt_ctx { // read, write, readv, writev
    __u64 unused;
    __s32 __syscall_nr;
    __u32 pad;
    __u64 fd;
    __u64 buf;
    __u64 count;
};

struct sys_enter_sendto_ctx {
    __u64 unused;
    __s32 __syscall_nr;
    __u32 pad;
    __u64 fd;
    __u64 buff;
    __u64 len;
    __u64 flags;
    __u64 addr;
    __u64 addr_len;
};

struct sys_enter_recvfrom_ctx {
    __u64 unused;
    __s32 __syscall_nr;
    __u32 pad;
    __u64 fd;
    __u64 ubuf;
    __u64 size;
    __u64 flags;
    __u64 addr;
    __u64 addr_len;
};

struct sys_enter_msg_ctx { // sendmsg, recvmsg
    __u64 unused;
    __s32 __syscall_nr;
    __u32 pad;
    __u64 fd;
    __u64 msg;
    __u64 flags;
};

// write / read
SEC("tracepoint/syscalls/sys_enter_write")
int tp_sys_enter_write(struct sys_enter_fd_buf_cnt_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_BUF, DIR_EGRESS, 0, ctx->buf, 0);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_write")
int tp_sys_exit_write(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

SEC("tracepoint/syscalls/sys_enter_read")
int tp_sys_enter_read(struct sys_enter_fd_buf_cnt_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_BUF, DIR_INGRESS, 0, ctx->buf, 0);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_read")
int tp_sys_exit_read(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

// writev / readv
SEC("tracepoint/syscalls/sys_enter_writev")
int tp_sys_enter_writev(struct sys_enter_fd_buf_cnt_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_IOV, DIR_EGRESS, 0, ctx->buf, ctx->count);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_writev")
int tp_sys_exit_writev(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

SEC("tracepoint/syscalls/sys_enter_readv")
int tp_sys_enter_readv(struct sys_enter_fd_buf_cnt_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_IOV, DIR_INGRESS, 0, ctx->buf, ctx->count);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_readv")
int tp_sys_exit_readv(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

// sendto / recvfrom
SEC("tracepoint/syscalls/sys_enter_sendto")
int tp_sys_enter_sendto(struct sys_enter_sendto_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_BUF, DIR_EGRESS, 0, ctx->buff, 0);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_sendto")
int tp_sys_exit_sendto(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

SEC("tracepoint/syscalls/sys_enter_recvfrom")
int tp_sys_enter_recvfrom(struct sys_enter_recvfrom_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_BUF, DIR_INGRESS, (ctx->flags & (MSG_PEEK_FLAG | MSG_TRUNC_FLAG)) ? 1 : 0, ctx->ubuf, 0);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_recvfrom")
int tp_sys_exit_recvfrom(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

// sendmsg / recvmsg
SEC("tracepoint/syscalls/sys_enter_sendmsg")
int tp_sys_enter_sendmsg(struct sys_enter_msg_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_MSG, DIR_EGRESS, 0, ctx->msg, 0);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_sendmsg")
int tp_sys_exit_sendmsg(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

SEC("tracepoint/syscalls/sys_enter_recvmsg")
int tp_sys_enter_recvmsg(struct sys_enter_msg_ctx *ctx) {
    stash_io(ctx->__syscall_nr, (__s32)ctx->fd, RK_MSG, DIR_INGRESS, (ctx->flags & (MSG_PEEK_FLAG | MSG_TRUNC_FLAG)) ? 1 : 0, ctx->msg, 0);
    return 0;
}
SEC("tracepoint/syscalls/sys_exit_recvmsg")
int tp_sys_exit_recvmsg(struct sys_exit_ctx *ctx) { return finish_io(ctx->__syscall_nr, ctx->ret); }

// ---- close(): forget the connection so a reused fd starts clean --------------
// Without this a pending request on a closed fd would be paired with the first
// response on whatever connection next receives that fd number. If the marker
// cannot be sent the entry is still deleted: the next connection on that fd
// restarts at stream offset 0, which userspace reads as "fresh stream".
struct sys_enter_close_ctx {
    __u64 unused;
    __s32 __syscall_nr;
    __u32 pad;
    __u64 fd;
};

SEC("tracepoint/syscalls/sys_enter_close")
int tp_sys_enter_close(struct sys_enter_close_ctx *ctx) {
    __u64 id = bpf_get_current_pid_tgid();
    if (is_self(id >> 32))
        return 0;
    __u64 ck = conn_key(id >> 32, (__s32)ctx->fd);
    if (!bpf_map_lookup_elem(&http_conns, &ck))
        return 0; // not a connection we track: nothing to tell userspace
    struct data_event *e = bpf_ringbuf_reserve(&events, sizeof(*e), 0);
    bpf_map_delete_elem(&http_conns, &ck);
    if (!e) {
        count_drop(DROP_CLOSE_LOST);
        return 0;
    }
    e->tgid = id >> 32;
    e->pid  = (__u32)id;
    e->fd   = (__s32)ctx->fd;
    e->direction = DIR_CLOSE;
    e->len = 0;
    e->saddr = e->daddr = 0;
    e->sport = e->dport = 0;
    e->off = 0;
    bpf_ringbuf_submit(e, 0);
    return 0;
}
