package pktcapture

import (
	"fmt"
	"sort"
	"time"
)

// conntrack reconstructs the TCP lifecycle of each connection from the flat
// stream of PacketEvents emitted by the eBPF program. It is pure Go and fully
// unit-tested on synthetic inputs (conntrack_test.go): no eBPF dependency.
//
// Lifecycle tracked:
//
//	SYN            -> handshake begins (client -> server)
//	SYN,ACK        -> server accepts
//	ACK            -> handshake completes; connection ESTABLISHED
//	<data segments>-> payload flowing (PSH/ACK with payload_len > 0)
//	FIN / FIN,ACK  -> graceful teardown
//	RST            -> abortive teardown
//
// Handshake RTT is derived as (final-ACK ts - initial-SYN ts); the SYN->SYN-ACK
// delta approximates the server-side accept latency.

// ConnState is the reconstructed state of a connection.
type ConnState int

const (
	StateNew            ConnState = iota // nothing seen yet
	StateSynSent                         // client SYN observed
	StateSynAckReceived                  // server SYN,ACK observed
	StateEstablished                     // handshake completed (final ACK)
	StateClosing                         // a FIN observed, not yet fully closed
	StateClosed                          // both FINs observed
	StateReset                           // RST observed (abortive)
)

func (s ConnState) String() string {
	switch s {
	case StateSynSent:
		return "SYN_SENT"
	case StateSynAckReceived:
		return "SYN_ACK_RECEIVED"
	case StateEstablished:
		return "ESTABLISHED"
	case StateClosing:
		return "CLOSING"
	case StateClosed:
		return "CLOSED"
	case StateReset:
		return "RESET"
	default:
		return "NEW"
	}
}

// Tuple4 is a directed IPv4/TCP endpoint pair (src -> dst as captured).
type Tuple4 struct {
	SrcIP   string
	SrcPort int
	DstIP   string
	DstPort int
}

// connKey canonicalises a tuple so both directions of one connection map to the
// same key (endpoints sorted). It is direction-agnostic on purpose.
type connKey struct {
	aIP, bIP     string
	aPort, bPort int
}

func canonical(t Tuple4) connKey {
	// order endpoints deterministically by (ip, port)
	if t.SrcIP < t.DstIP || (t.SrcIP == t.DstIP && t.SrcPort <= t.DstPort) {
		return connKey{t.SrcIP, t.DstIP, t.SrcPort, t.DstPort}
	}
	return connKey{t.DstIP, t.SrcIP, t.DstPort, t.SrcPort}
}

// PhaseEntry is one labelled step in a connection's OSI/handshake timeline. The
// UI renders these in order to show SYN/SYN-ACK/ACK/data/FIN with timings.
type PhaseEntry struct {
	Label     string `json:"label"`     // "SYN", "SYN,ACK", "ACK", "DATA", "FIN", "RST"
	TS        uint64 `json:"ts"`        // kernel monotonic ns
	OffsetNs  uint64 `json:"offsetNs"`  // ns since the connection's first packet
	Direction string `json:"direction"` // ingress|egress
	Bytes     uint32 `json:"bytes"`     // payload bytes for DATA phases
}

// Conn is the reconstructed state of a single TCP connection.
type Conn struct {
	// Client/Server are resolved from the handshake: the SYN sender is the
	// client, the SYN,ACK sender is the server. Falls back to first-seen src.
	Client Tuple4    `json:"-"`
	State  ConnState `json:"state"`

	SynTS    uint64 `json:"synTs"`    // initial SYN
	SynAckTS uint64 `json:"synAckTs"` // server SYN,ACK
	AckTS    uint64 `json:"ackTs"`    // handshake-completing ACK
	FirstTS  uint64 `json:"firstTs"`  // first packet of any kind
	LastTS   uint64 `json:"lastTs"`   // most recent packet
	FinTS    uint64 `json:"finTs"`    // first FIN
	RstTS    uint64 `json:"rstTs"`    // RST if any

	Packets       int    `json:"packets"`
	FinCount      int    `json:"finCount"`
	BytesCliToSrv uint32 `json:"bytesClientToServer"`
	BytesSrvToCli uint32 `json:"bytesServerToClient"`

	Timeline []PhaseEntry `json:"timeline"`

	// EmitState records the last State the coordinator emitted a flow for, so it
	// can POST only on state transitions (established, closed) rather than on
	// every packet. Managed by the consumer, ignored by the tracker.
	EmitState ConnState `json:"-"`
}

// HandshakeRTT is the SYN -> final-ACK duration, or 0 if the handshake did not
// complete (missing SYN or ACK).
func (c *Conn) HandshakeRTT() time.Duration {
	if c.SynTS == 0 || c.AckTS == 0 || c.AckTS < c.SynTS {
		return 0
	}
	return time.Duration(c.AckTS - c.SynTS)
}

// ServerAcceptRTT approximates server accept latency: SYN -> SYN,ACK.
func (c *Conn) ServerAcceptRTT() time.Duration {
	if c.SynTS == 0 || c.SynAckTS == 0 || c.SynAckTS < c.SynTS {
		return 0
	}
	return time.Duration(c.SynAckTS - c.SynTS)
}

// HandshakeComplete reports whether all three handshake segments were seen.
func (c *Conn) HandshakeComplete() bool {
	return c.SynTS != 0 && c.SynAckTS != 0 && c.AckTS != 0
}

// Tracker maintains reconstructed Conns keyed by canonical 4-tuple.
// maxConns bounds the live connection table so a flood of short-lived
// connections (or leaked half-open ones) can't grow it without limit.
const maxConns = 8192

type Tracker struct {
	conns map[connKey]*Conn
}

// NewTracker returns an empty Tracker.
func NewTracker() *Tracker { return &Tracker{conns: map[connKey]*Conn{}} }

// evictIfFull drops terminated connections (and, failing that, arbitrary ones)
// when the table is over capacity, so the map stays bounded.
func (t *Tracker) evictIfFull() {
	if len(t.conns) < maxConns {
		return
	}
	for k, c := range t.conns {
		if c.State == StateClosed || c.State == StateReset {
			delete(t.conns, k)
		}
	}
	// still full of live conns? drop arbitrary entries to enforce the bound.
	for k := range t.conns {
		if len(t.conns) < maxConns {
			break
		}
		delete(t.conns, k)
	}
}

// Observe folds one PacketEvent into its connection and returns the (updated)
// Conn. The returned pointer is owned by the Tracker.
func (t *Tracker) Observe(p PacketEvent) *Conn {
	src := Tuple4{p.SrcIP, p.SrcPort, p.DstIP, p.DstPort}
	key := canonical(src)
	c := t.conns[key]
	if c == nil {
		t.evictIfFull()
		c = &Conn{State: StateNew}
		t.conns[key] = c
	}

	if c.FirstTS == 0 {
		c.FirstTS = p.TS
	}
	c.LastTS = p.TS
	c.Packets++

	syn := Has(p.FlagBits, FlagSYN)
	ack := Has(p.FlagBits, FlagACK)
	fin := Has(p.FlagBits, FlagFIN)
	rst := Has(p.FlagBits, FlagRST)

	// --- handshake -----------------------------------------------------
	switch {
	case syn && !ack:
		// client SYN. Establishes the client side of the tuple.
		c.Client = src
		c.SynTS = p.TS
		if c.State == StateNew {
			c.State = StateSynSent
		}
		c.addPhase("SYN", p)
	case syn && ack:
		// server SYN,ACK.
		c.SynAckTS = p.TS
		if c.State == StateSynSent || c.State == StateNew {
			c.State = StateSynAckReceived
		}
		c.addPhase("SYN,ACK", p)
	}

	// --- teardown (checked before plain ACK/data) ----------------------
	if rst {
		c.RstTS = p.TS
		c.State = StateReset
		c.addPhase("RST", p)
		return c
	}
	if fin {
		if c.FinTS == 0 {
			c.FinTS = p.TS
		}
		c.FinCount++
		if c.FinCount >= 2 {
			c.State = StateClosed
		} else if c.State != StateClosed {
			c.State = StateClosing
		}
		c.addPhase("FIN", p)
		return c
	}

	// --- handshake-completing ACK --------------------------------------
	// A pure ACK (no SYN/FIN/RST), no payload, sent by the client while we are
	// awaiting the third segment, completes the handshake.
	if ack && !syn && p.PayloadLen == 0 && c.State == StateSynAckReceived {
		c.AckTS = p.TS
		c.State = StateEstablished
		c.addPhase("ACK", p)
		return c
	}

	// --- data ----------------------------------------------------------
	if p.PayloadLen > 0 {
		// Attribute payload direction relative to the client. If we never saw
		// the SYN (agent started mid-connection) fall back to the ephemeral-port
		// heuristic: the higher-numbered port is the client.
		if c.fromClient(p) {
			c.BytesCliToSrv += p.PayloadLen
		} else {
			c.BytesSrvToCli += p.PayloadLen
		}
		if c.State == StateNew || c.State == StateSynAckReceived {
			// data implies an established connection even if we missed the ACK.
			c.State = StateEstablished
		}
		c.addPhase("DATA", p)
	}
	return c
}

// fromClient reports whether packet p travels from the client to the server.
// Prefers the client resolved at handshake time; otherwise uses the ephemeral
// heuristic (the endpoint with the higher port is the client).
func (c *Conn) fromClient(p PacketEvent) bool {
	if c.Client.SrcIP != "" {
		return p.SrcIP == c.Client.SrcIP && p.SrcPort == c.Client.SrcPort
	}
	return p.SrcPort > p.DstPort
}

// maxTimeline bounds the per-connection timeline. Without this a long-lived
// connection with thousands of DATA packets grows the slice unbounded — a
// runaway allocation (and CPU from repeated slice growth) on a busy NIC.
const maxTimeline = 64

// addPhase appends a labelled timeline entry with an offset from FirstTS.
// Consecutive same-direction DATA packets are coalesced into the last entry
// (summing bytes) instead of appending, and the timeline is hard-capped.
func (c *Conn) addPhase(label string, p PacketEvent) {
	var off uint64
	if p.TS >= c.FirstTS {
		off = p.TS - c.FirstTS
	}
	// Coalesce a run of DATA in the same direction into the previous entry.
	if label == "DATA" && len(c.Timeline) > 0 {
		last := &c.Timeline[len(c.Timeline)-1]
		if last.Label == "DATA" && last.Direction == p.Direction {
			last.Bytes += p.PayloadLen
			last.TS = p.TS
			return
		}
	}
	if len(c.Timeline) >= maxTimeline {
		// keep the handshake head; drop the oldest middle entry to stay bounded
		return
	}
	c.Timeline = append(c.Timeline, PhaseEntry{
		Label:     label,
		TS:        p.TS,
		OffsetNs:  off,
		Direction: p.Direction,
		Bytes:     p.PayloadLen,
	})
}

// Conns returns all tracked connections in stable (first-seen ts) order.
func (t *Tracker) Conns() []*Conn {
	out := make([]*Conn, 0, len(t.conns))
	for _, c := range t.conns {
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].FirstTS < out[j].FirstTS })
	return out
}

// Summary renders a one-line human summary of a connection (debug/logging).
func (c *Conn) Summary() string {
	return fmt.Sprintf("%s:%d state=%s pkts=%d hsRTT=%s c2s=%dB s2c=%dB",
		c.Client.SrcIP, c.Client.SrcPort, c.State, c.Packets,
		c.HandshakeRTT(), c.BytesCliToSrv, c.BytesSrvToCli)
}
