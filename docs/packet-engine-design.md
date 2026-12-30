# kubetape — Raw-Packet Capture Engine (OPTION 1)

Full-frame **OSI L2–L4 capture** with TCP handshake visibility. This is a new,
standalone engine that runs *alongside* the existing L7 (syscall) capture — it
does not modify it. Code lives under `agent/pktcapture/`.

Where the L7 engine answers *"what HTTP request/response happened"*, this engine
answers *"what did the TCP connection underneath it do"* — the three-way
handshake, data segments, retransmit-visible flags, and how it was torn down
(FIN vs RST), with per-phase timings.

---

## 1. Attachment: tc (tcx) clsact, ingress **and** egress

The eBPF program (`agent/pktcapture/bpf/pkt.bpf.c`) is attached at the network
device using the **tcx** hook (the modern, link-based clsact successor,
kernel ≥ 6.6), on **both** directions:

```
        ┌──────────────── node netns / pod veth ────────────────┐
  wire  │   tc ingress ──▶ tc_ingress()  ─┐                      │
 ──────▶│                                 ├─▶ ringbuf(pkt_events)│──▶ userspace
  wire  │   tc egress  ◀── tc_egress()   ─┘                      │
 ◀──────│                                                        │
        └────────────────────────────────────────────────────────┘
```

- Two programs, `tc_ingress` / `tc_egress`, share one parser and tag each event
  with a `direction` byte (`ingress`/`egress`).
- Both are **passive**: they always return `TC_ACT_OK`. Nothing is dropped,
  mangled, or reordered.
- Attach is done in Go via `link.AttachTCX` (see `loader.go`) — no `tc` CLI, no
  `clsact` qdisc juggling. tcx manages the qdisc and supports multiple programs
  on the same hook without clobbering CNI/other tc users.
- Target device: the pod/host interface (e.g. `eth0`, or the pod veth). The
  interface name is passed to `pktcapture.Run(ctx, iface, emit)`.

**Parser walk** (direct packet access, all bounds-checked for the verifier):
`Ethernet(L2) → IPv4(L3) → TCP(L4)`. Only `ETH_P_IP` + `IPPROTO_TCP` is emitted;
IPv6/ARP/VLAN/UDP are skipped cheaply. IP/TCP header lengths are read from
`ihl`/`doff` so options are handled; `payload_len = ip.tot_len − ip_hlen −
tcp_hlen`.

Why tc and not XDP: XDP is ingress-only (no egress handshake visibility without
extra plumbing) and driver-dependent. tc/tcx sees both directions on any
device, which is exactly what handshake reconstruction needs.

---

## 2. Event schema (eBPF → userspace ringbuf)

`struct pkt_event` (40 bytes, fixed) — mirrored by `PacketEvent` in `decode.go`,
decoded by explicit little-endian offset:

| off | field         | type | notes                                   |
|-----|---------------|------|-----------------------------------------|
| 0   | `ts`          | u64  | `bpf_ktime_get_ns` (CLOCK_MONOTONIC ns) |
| 8   | `saddr`       | u32  | source IPv4, network byte order         |
| 12  | `daddr`       | u32  | dest IPv4, network byte order           |
| 16  | `seq`         | u32  | TCP sequence, host order                |
| 20  | `ack_seq`     | u32  | TCP ack sequence, host order            |
| 24  | `payload_len` | u32  | L4 payload bytes                        |
| 28  | `sport`       | u16  | source port, host order                 |
| 30  | `dport`       | u16  | dest port, host order                   |
| 32  | `window`      | u16  | TCP receive window                      |
| 34  | `tcp_flags`   | u8   | `CWR ECE URG ACK PSH RST SYN FIN` bits  |
| 35  | `direction`   | u8   | 0=ingress, 1=egress                     |

Flag bits: `FIN=0x01 SYN=0x02 RST=0x04 PSH=0x08 ACK=0x10 URG=0x20 ECE=0x40
CWR=0x80`. `PacketEvent` JSON adds a human `tcpFlags` string (`"SYN,ACK"`).

Ring buffer `pkt_events` is 8 MiB (per-packet volume ≫ the L7 engine's
pre-filtered HTTP chunks). Ring-full drops events; the state machine tolerates
gaps.

---

## 3. Userspace: TCP lifecycle reconstruction (`conntrack.go`)

Pure Go, unit-tested (`decode_test.go`, `conntrack_test.go`) — no eBPF
dependency, compiles/tests on any OS. `Tracker.Observe(PacketEvent)` folds each
segment into a `Conn` keyed by the **canonical 4-tuple** (endpoints sorted, so
both directions map to one connection).

State machine:

```
        SYN                 SYN,ACK              ACK (payload=0)
 NEW ─────────▶ SYN_SENT ────────────▶ SYN_ACK_RECEIVED ───────────▶ ESTABLISHED
                                                                        │  │
                                            data segment (payload>0) ───┘  │
   (agent started mid-conn: data ⇒ ESTABLISHED directly) ─────────────────┘
                                                                           │
                                          FIN ─────▶ CLOSING ──FIN──▶ CLOSED
                                          RST ─────────────────────▶ RESET
```

- **Client vs server** are resolved from the handshake: the SYN sender is the
  client, the SYN,ACK sender is the server. If the handshake was missed, an
  ephemeral-port heuristic (higher port = client) attributes byte direction.
- **Timings** derived per connection:
  - `HandshakeRTT` = final-ACK ts − SYN ts
  - `ServerAcceptRTT` = SYN,ACK ts − SYN ts (server accept latency)
  - per-phase `OffsetNs` = ts − first-packet ts
- **Byte accounting**: `BytesClientToServer` / `BytesServerToClient` from
  `payload_len`.
- **Timeline**: an ordered `[]PhaseEntry` (`SYN`, `SYN,ACK`, `ACK`, `DATA`,
  `FIN`, `RST`) with per-phase offset/direction/bytes — this is the render feed.

Kernel monotonic `ts` is mapped to wall-clock once at startup via a
`CLOCK_MONOTONIC` offset sample (`monotonic.go` / `WallClock`), so packet events
align with the L7 events' RFC3339 timestamps.

---

## 4. UI: per-request OSI / handshake timeline

The `Conn.Timeline` renders as a horizontal swim-lane in the request detail
view, with **client** and **server** lanes and time flowing left→right (offsets
in µs/ms):

```
 client  SYN ●───────────────────────── FIN,ACK ●
              \                         /
 server        ● SYN,ACK      DATA ●   ● FIN,ACK
              └ 50µs ┘└ 30µs ┘
              accept   ACK      request/response payload
   handshake RTT: 80µs   |  c→s 200B  s→c 900B  |  teardown: FIN/FIN (graceful)
```

- Handshake segments (SYN / SYN-ACK / ACK) shown as connected markers with the
  RTT annotated; DATA segments as bars sized by `payload_len`; teardown colored
  green for FIN/FIN vs red for RST.
- Pure inline SVG (CSP-safe, no CDN), consistent with the existing map tab.
- The timeline sits under the L7 request/response detail so an operator sees the
  HTTP semantics *and* the underlying connection health (slow handshake, resets,
  retransmit-heavy flag patterns) in one place.

---

## 5. Correlation with the existing L7 events

The L7 event (CONTRACT.md) carries `src{ip,port}`, `dst{ip,port}`, a wall-clock
`timestamp`, and `durationMs`. A packet `Conn` carries the same 4-tuple and
wall-clock-mapped phase timestamps.

**Join key: 4-tuple + time window.** For each L7 event, find the `Conn` whose
canonical tuple matches and whose lifetime brackets the event's timestamp
(handshake before the request, teardown at/after the response). Because
ephemeral client ports are reused, the time window disambiguates successive
connections on the same tuple.

This lets the hub/UI attach "connection-level" context to each HTTP call —
handshake RTT, whether the connection was reused (no SYN inside the window =
keep-alive reuse), and whether it ended in RST — without the L7 and L4 engines
needing to share any in-kernel state.

---

## 6. Kernel requirements

- **CO-RE**: compiled once against `vmlinux.h` (target BTF), relocated at load
  against `/sys/kernel/btf/vmlinux`. No runtime kernel-header compilation (the
  "6.12 fix" — same discipline as `capture.bpf.c`).
- **BTF**: `CONFIG_DEBUG_INFO_BTF=y` (kernel ≥ 5.8).
- **tcx hook** (`link.AttachTCX`): **kernel ≥ 6.6**. Target/test kernel is 6.12,
  so tcx is available. (A clsact/`tc` fallback via `TC_ACT_OK` classifier is
  possible for 5.8–6.5 but is not implemented here.)
- **Ring buffer** (`BPF_MAP_TYPE_RINGBUF`): kernel ≥ 5.8.
- Capabilities: `CAP_BPF` + `CAP_NET_ADMIN` (tc attach), `CAP_PERFMON`. In the
  DaemonSet this is the same privileged/host-network posture the L7 agent uses.

---

## 7. Files

```
agent/pktcapture/
  bpf/pkt.bpf.c      CO-RE tc program (L2→L4 parse, ringbuf emit)   [needs clang]
  gen.go             //go:generate bpf2go directive (linux)
  decode.go          PacketEvent type, flag decode, record layout   (pure Go)
  conntrack.go       Tracker + Conn lifecycle state machine          (pure Go)
  loader.go          tcx attach + ringbuf drain                      (linux)
  monotonic.go       CLOCK_MONOTONIC sampler for wall-clock mapping  (linux)
  decode_test.go     flag-decode + record-decode tests               (pure Go)
  conntrack_test.go  handshake/data/teardown state-machine tests     (pure Go)
docs/packet-engine-design.md   (this file)
```

Build note: pure-Go files carry no build tag and are tested on any OS; the eBPF
object stubs (`pkt_bpfel.go`, etc.) are produced by `go generate` on a Linux box
with clang and are required only by the Linux `loader.go`.
