// Package pktcapture is the kubetape raw-packet capture engine (OPTION 1):
// full-frame OSI L2->L4 capture with TCP handshake visibility.
//
// The eBPF program (bpf/pkt.bpf.c) attaches at the network device via tc and
// emits one fixed-size record per IPv4/TCP segment. This file holds the pure-Go
// decode layer: the wire PacketEvent type, TCP-flag decoding and the raw
// ring-buffer record layout. It has NO build constraint and NO eBPF dependency,
// so it compiles and unit-tests on any OS. The Linux-only loader lives in
// loader.go; the connection state machine in conntrack.go.
package pktcapture

import (
	"encoding/binary"
	"net"
	"strings"
)

// Direction of a captured segment relative to this host.
const (
	DirIngress uint8 = 0 // received by this host (tc ingress)
	DirEgress  uint8 = 1 // sent by this host   (tc egress)
)

// TCP flag bits, canonical wire order (matches pkt.bpf.c).
const (
	FlagFIN uint8 = 1 << 0
	FlagSYN uint8 = 1 << 1
	FlagRST uint8 = 1 << 2
	FlagPSH uint8 = 1 << 3
	FlagACK uint8 = 1 << 4
	FlagURG uint8 = 1 << 5
	FlagECE uint8 = 1 << 6
	FlagCWR uint8 = 1 << 7
)

// EventSize is the on-wire size of struct pkt_event (bpf/pkt.bpf.c). The struct
// ends with u16 window, u8 tcp_flags, u8 direction at offsets 32/34/35; C pads
// the whole struct to the u64 alignment of the leading ts field -> 40 bytes.
const EventSize = 40

// PacketEvent is the decoded, JSON-serialisable form of one captured TCP
// segment. Timestamps are the kernel monotonic clock (bpf_ktime_get_ns), in
// nanoseconds — deltas between events are meaningful; absolute wall-clock is
// assigned by userspace when correlating with L7 events.
type PacketEvent struct {
	TS         uint64 `json:"ts"`         // kernel monotonic nanoseconds
	SrcIP      string `json:"saddr"`      // dotted IPv4
	DstIP      string `json:"daddr"`      // dotted IPv4
	SrcPort    int    `json:"sport"`      // host order
	DstPort    int    `json:"dport"`      // host order
	Seq        uint32 `json:"seq"`        // TCP sequence, host order
	AckSeq     uint32 `json:"ackSeq"`     // TCP ack sequence, host order
	Window     uint16 `json:"window"`     // TCP receive window
	PayloadLen uint32 `json:"payloadLen"` // L4 payload bytes
	FlagBits   uint8  `json:"flagBits"`   // raw flag bitfield
	Flags      string `json:"tcpFlags"`   // human form, e.g. "SYN,ACK"
	Direction  string `json:"direction"`  // "ingress" | "egress"
}

// FlagNames returns the set flags in canonical order (SYN before ACK, etc.).
func FlagNames(bits uint8) []string {
	var out []string
	// Order chosen for human readability of handshakes: SYN, ACK first.
	type fb struct {
		bit  uint8
		name string
	}
	for _, f := range []fb{
		{FlagSYN, "SYN"}, {FlagACK, "ACK"}, {FlagFIN, "FIN"},
		{FlagRST, "RST"}, {FlagPSH, "PSH"}, {FlagURG, "URG"},
		{FlagECE, "ECE"}, {FlagCWR, "CWR"},
	} {
		if bits&f.bit != 0 {
			out = append(out, f.name)
		}
	}
	return out
}

// FlagString renders the flag bitfield as "SYN,ACK" (empty string when none).
func FlagString(bits uint8) string { return strings.Join(FlagNames(bits), ",") }

// Convenience predicates used by the state machine and callers.
func Has(bits, flag uint8) bool { return bits&flag != 0 }

// dirString maps the wire direction byte to its label.
func dirString(d uint8) string {
	if d == DirEgress {
		return "egress"
	}
	return "ingress"
}

// ipv4BE renders a network-byte-order IPv4 address stored in a little-endian
// u32 load (same convention as the syscall engine's main.go): the octets sit
// low-to-high, so render little-endian to recover a.b.c.d. Returns "" for 0.
func ipv4BE(a uint32) string {
	if a == 0 {
		return ""
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], a)
	return net.IPv4(b[0], b[1], b[2], b[3]).String()
}

// DecodeEvent parses one raw ring-buffer sample into a PacketEvent. It reads by
// explicit little-endian offset (x86/arm64 are little-endian) so it does not
// depend on the exact tail padding the C compiler chose. ok=false if the sample
// is shorter than the fixed header.
func DecodeEvent(raw []byte) (PacketEvent, bool) {
	if len(raw) < EventSize {
		return PacketEvent{}, false
	}
	bits := raw[34]
	e := PacketEvent{
		TS:         binary.LittleEndian.Uint64(raw[0:8]),
		SrcIP:      ipv4BE(binary.LittleEndian.Uint32(raw[8:12])),
		DstIP:      ipv4BE(binary.LittleEndian.Uint32(raw[12:16])),
		Seq:        binary.LittleEndian.Uint32(raw[16:20]),
		AckSeq:     binary.LittleEndian.Uint32(raw[20:24]),
		PayloadLen: binary.LittleEndian.Uint32(raw[24:28]),
		SrcPort:    int(binary.LittleEndian.Uint16(raw[28:30])),
		DstPort:    int(binary.LittleEndian.Uint16(raw[30:32])),
		Window:     binary.LittleEndian.Uint16(raw[32:34]),
		FlagBits:   bits,
		Flags:      FlagString(bits),
		Direction:  dirString(raw[35]),
	}
	return e, true
}
