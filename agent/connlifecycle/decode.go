package connlifecycle

// decode.go — hand-decoder for the fixed 32-byte conn_event ring-buffer record
// emitted by bpf/conn.bpf.c. Kept build-tag-free (no //go:build linux) so the
// wire layout and the pure-Go state machine compile and unit-test on any OS,
// independent of the Linux-only bpf2go-generated code.

import (
	"encoding/binary"
	"net"
)

// TCP states — values match the kernel enum (include/net/tcp_states.h) and the
// TCP_* constants in vmlinux.h. Used by the lifecycle state machine.
const (
	tcpEstablished uint8 = 1
	tcpSynSent     uint8 = 2
	tcpSynRecv     uint8 = 3
	tcpFinWait1    uint8 = 4
	tcpFinWait2    uint8 = 5
	tcpTimeWait    uint8 = 6
	tcpClose       uint8 = 7
	tcpCloseWait   uint8 = 8
	tcpLastAck     uint8 = 9
	tcpListen      uint8 = 10
	tcpClosing     uint8 = 11

	// stateConnectHint mirrors STATE_CONNECT_HINT in conn.bpf.c: the oldstate
	// value the optional tcp_connect kprobe stamps on an active-open hint event.
	stateConnectHint uint8 = 0xff
)

// tcpStateName renders a TCP_* state for logs / the emitted event's finalState.
func tcpStateName(s uint8) string {
	switch s {
	case tcpEstablished:
		return "ESTABLISHED"
	case tcpSynSent:
		return "SYN_SENT"
	case tcpSynRecv:
		return "SYN_RECV"
	case tcpFinWait1:
		return "FIN_WAIT1"
	case tcpFinWait2:
		return "FIN_WAIT2"
	case tcpTimeWait:
		return "TIME_WAIT"
	case tcpClose:
		return "CLOSE"
	case tcpCloseWait:
		return "CLOSE_WAIT"
	case tcpLastAck:
		return "LAST_ACK"
	case tcpListen:
		return "LISTEN"
	case tcpClosing:
		return "CLOSING"
	case stateConnectHint:
		return "CONNECT"
	default:
		return "UNKNOWN"
	}
}

// rawEvent is a decoded conn_event ring-buffer record. saddr/daddr are in
// network byte order (as loaded little-endian from the byte layout); ports are
// host byte order.
type rawEvent struct {
	tsNs     uint64
	pid      uint32
	tgid     uint32
	saddr    uint32
	daddr    uint32
	sport    uint16
	dport    uint16
	oldState uint8
	newState uint8
	family   uint8
	protocol uint8
}

// connEventSize is the exact byte size of struct conn_event (see conn.bpf.c).
const connEventSize = 32

// decodeRawEvent parses one ring-buffer sample. Returns ok=false on a short or
// malformed record. Layout mirrors struct conn_event field-for-field.
func decodeRawEvent(b []byte) (rawEvent, bool) {
	if len(b) < connEventSize {
		return rawEvent{}, false
	}
	return rawEvent{
		tsNs:     binary.LittleEndian.Uint64(b[0:8]),
		pid:      binary.LittleEndian.Uint32(b[8:12]),
		tgid:     binary.LittleEndian.Uint32(b[12:16]),
		saddr:    binary.LittleEndian.Uint32(b[16:20]),
		daddr:    binary.LittleEndian.Uint32(b[20:24]),
		sport:    binary.LittleEndian.Uint16(b[24:26]),
		dport:    binary.LittleEndian.Uint16(b[26:28]),
		oldState: b[28],
		newState: b[29],
		family:   b[30],
		protocol: b[31],
	}, true
}

// ipv4BE renders a network-byte-order IPv4 address stored as a little-endian
// u32 (matching agent/main.go's ipv4BE). Zero renders as "" (unresolved).
func ipv4BE(a uint32) string {
	if a == 0 {
		return ""
	}
	var b [4]byte
	binary.LittleEndian.PutUint32(b[:], a)
	return net.IPv4(b[0], b[1], b[2], b[3]).String()
}
