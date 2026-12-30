// SPDX-License-Identifier: GPL-2.0-only OR BSD-2-Clause
// kubetape raw-packet capture engine (OPTION 1) — CO-RE eBPF program.
//
// Attaches at the network device via tc (clsact) on BOTH ingress and egress
// and parses the L2->L3->L4 header stack:
//     Ethernet (L2) -> IPv4 (L3) -> TCP (L4)
// For every IPv4/TCP segment it emits a fixed-size packet event over a ring
// buffer describing the TCP header: 4-tuple, flags (SYN/ACK/FIN/RST/PSH...),
// seq/ack_seq, receive window and the L4 payload length. Userspace
// (pktcapture/conntrack.go) reconstructs the per-connection TCP lifecycle
// (handshake -> data -> teardown) and correlates with the existing L7 events
// by 4-tuple + time.
//
// CO-RE: includes vmlinux.h (generated from the target node's BTF) and is
// compiled ONCE, relocated at load against /sys/kernel/btf/vmlinux — no runtime
// kernel-header compilation (the "6.12 fix", same as capture.bpf.c).
//
// This is a NEW, standalone program: it does not touch the syscall-capture
// program. The coordinator wires the two loaders together.

#include "vmlinux.h"
#include <bpf/bpf_helpers.h>
#include <bpf/bpf_endian.h>

char LICENSE[] SEC("license") = "Dual BSD/GPL";

// TC action codes. We never mangle or drop traffic — always TC_ACT_OK so the
// packet continues up/down the stack unchanged. This engine is passive.
#ifndef TC_ACT_OK
#define TC_ACT_OK 0
#endif

#define ETH_P_IP 0x0800 // Ethernet protocol number for IPv4 (host order)

// direction values (mirror pktcapture Dir* constants)
#define PKT_INGRESS 0 // received by this host (tc ingress hook)
#define PKT_EGRESS  1 // sent by this host   (tc egress hook)

// pkt_event mirrors PacketEvent decoding in pktcapture/decode.go. Field order
// is chosen so natural C alignment gives a stable, gap-free-ish layout; the Go
// decoder reads by explicit little-endian offset so it does not depend on the
// compiler inserting the exact same tail padding.
//
//   off 0  u64 ts          (bpf_ktime_get_ns, monotonic nanoseconds)
//   off 8  u32 saddr       (source IPv4, network byte order)
//   off 12 u32 daddr       (dest   IPv4, network byte order)
//   off 16 u32 seq         (TCP sequence,     host order)
//   off 20 u32 ack_seq     (TCP ack sequence, host order)
//   off 24 u32 payload_len (L4 payload bytes = IP total - IP hdr - TCP hdr)
//   off 28 u16 sport       (source port, host order)
//   off 30 u16 dport       (dest   port, host order)
//   off 32 u16 window      (TCP receive window, host order)
//   off 34 u8  tcp_flags   (FIN/SYN/RST/PSH/ACK/URG/ECE/CWR bitfield)
//   off 35 u8  direction   (PKT_INGRESS / PKT_EGRESS)
//   -> size 40 with tail padding to the u64 alignment
struct pkt_event {
    __u64 ts;
    __u32 saddr;
    __u32 daddr;
    __u32 seq;
    __u32 ack_seq;
    __u32 payload_len;
    __u16 sport;
    __u16 dport;
    __u16 window;
    __u8  tcp_flags;
    __u8  direction;
};

// Force struct pkt_event into the object BTF so bpf2go's `-type pkt_event`
// surfaces it as a Go type (compiler prunes otherwise-unreferenced types).
const struct pkt_event *unused_pkt_event __attribute__((unused));

// Ring buffer to userspace. Packet events are tiny (40B) and only IPv4/TCP is
// emitted, but per-packet volume is far higher than the syscall engine's
// pre-filtered HTTP chunks, so size generously (8 MiB).
struct {
    __uint(type, BPF_MAP_TYPE_RINGBUF);
    __uint(max_entries, 1 << 23); // 8 MiB
} pkt_events SEC(".maps");

// parse_and_submit does the L2->L3->L4 walk using direct packet access with
// data/data_end bounds checks the verifier requires. Returns TC_ACT_OK always.
static __always_inline int parse_and_submit(struct __sk_buff *skb, __u8 dir) {
    void *data     = (void *)(long)skb->data;
    void *data_end = (void *)(long)skb->data_end;

    // L2: Ethernet. Only IPv4 payloads are parsed (IPv6/ARP/VLAN skipped).
    struct ethhdr *eth = data;
    if ((void *)(eth + 1) > data_end)
        return TC_ACT_OK;
    if (eth->h_proto != bpf_htons(ETH_P_IP))
        return TC_ACT_OK;

    // L3: IPv4. ihl is in 32-bit words; header is 20..60 bytes.
    struct iphdr *ip = (void *)(eth + 1);
    if ((void *)(ip + 1) > data_end)
        return TC_ACT_OK;
    if (ip->protocol != IPPROTO_TCP)
        return TC_ACT_OK;
    __u32 ip_hlen = (__u32)ip->ihl * 4;
    if (ip_hlen < sizeof(struct iphdr))
        return TC_ACT_OK;
    void *l4 = (void *)ip + ip_hlen;
    if (l4 > data_end)
        return TC_ACT_OK;

    // L4: TCP. doff is the data offset in 32-bit words (header 20..60 bytes).
    struct tcphdr *tcp = l4;
    if ((void *)(tcp + 1) > data_end)
        return TC_ACT_OK;
    __u32 tcp_hlen = (__u32)tcp->doff * 4;
    if (tcp_hlen < sizeof(struct tcphdr))
        return TC_ACT_OK;

    // L4 payload length = IP total length - IP header - TCP header. Clamp to
    // zero if the arithmetic underflows (malformed / truncated capture).
    __u32 ip_tot = bpf_ntohs(ip->tot_len);
    __u32 hdrs   = ip_hlen + tcp_hlen;
    __u32 payload = ip_tot > hdrs ? ip_tot - hdrs : 0;

    struct pkt_event *e = bpf_ringbuf_reserve(&pkt_events, sizeof(*e), 0);
    if (!e)
        return TC_ACT_OK; // ring full — drop the event, userspace tolerates gaps

    e->ts        = bpf_ktime_get_ns();
    e->saddr     = ip->saddr;                 // network byte order, as-is
    e->daddr     = ip->daddr;
    e->seq       = bpf_ntohl(tcp->seq);       // host order for userspace math
    e->ack_seq   = bpf_ntohl(tcp->ack_seq);
    e->payload_len = payload;
    e->sport     = bpf_ntohs(tcp->source);
    e->dport     = bpf_ntohs(tcp->dest);
    e->window    = bpf_ntohs(tcp->window);
    e->direction = dir;

    // Collapse the individual TCP flag bitfields into one byte in the canonical
    // wire order: CWR ECE URG ACK PSH RST SYN FIN (MSB..LSB).
    __u8 flags = 0;
    if (tcp->fin) flags |= 0x01;
    if (tcp->syn) flags |= 0x02;
    if (tcp->rst) flags |= 0x04;
    if (tcp->psh) flags |= 0x08;
    if (tcp->ack) flags |= 0x10;
    if (tcp->urg) flags |= 0x20;
    if (tcp->ece) flags |= 0x40;
    if (tcp->cwr) flags |= 0x80;
    e->tcp_flags = flags;

    bpf_ringbuf_submit(e, 0);
    return TC_ACT_OK;
}

// tc ingress hook — packets arriving at this host.
SEC("tc")
int tc_ingress(struct __sk_buff *skb) {
    return parse_and_submit(skb, PKT_INGRESS);
}

// tc egress hook — packets leaving this host.
SEC("tc")
int tc_egress(struct __sk_buff *skb) {
    return parse_and_submit(skb, PKT_EGRESS);
}
