package connlifecycle

// lifecycle.go — pure-Go TCP connection lifecycle state machine. Consumes the
// decoded state-transition events (decode.go) and folds them, per 4-tuple, into
// a ConnEvent describing the connection: when it opened, the handshake RTT
// (SYN_SENT/SYN_RECV -> ESTABLISHED), how long it lived, and why it closed
// (graceful FIN teardown vs. RST reset). Build-tag-free so it unit-tests on any
// OS; the Linux loader (loader.go) feeds it real ring-buffer records.

import (
	"sync"
	"time"
)

// ConnEvent is the emitted per-connection summary (JSON-serialisable, mirrors
// the wire-event style used elsewhere in kubetape).
type ConnEvent struct {
	SrcIP        string  `json:"srcIp"`
	SrcPort      int     `json:"srcPort"`
	DstIP        string  `json:"dstIp"`
	DstPort      int     `json:"dstPort"`
	PID          uint32  `json:"pid"`
	OpenedAt     string  `json:"openedAt"`               // RFC3339Nano, first observed transition
	EstablishedAt string `json:"establishedAt,omitempty"`
	ClosedAt     string  `json:"closedAt,omitempty"`
	HandshakeMs  float64 `json:"handshakeMs,omitempty"`  // established - open (active open only)
	DurationMs   float64 `json:"durationMs,omitempty"`   // closed - established (or - open)
	CloseReason  string  `json:"closeReason,omitempty"`  // "fin" | "reset" | "timeout" | ""
	FinalState   string  `json:"finalState"`
	Active       bool    `json:"active"`                 // true = active open (we sent SYN), false = passive/accept
}

// tuple keys a connection. Direction-agnostic within a single socket's lifetime
// because the kernel reports the same socket's transitions consistently.
type tuple struct {
	saddr, daddr uint32
	sport, dport uint16
}

type track struct {
	openedNs      uint64
	establishedNs uint64
	pid           uint32
	active        bool
	sawSynSent    bool
	hasOpened     bool // explicit: openedNs=0 is a valid timestamp, not "unset"
	hasEstab      bool
}

// Tracker folds transition events into completed ConnEvents. A ConnEvent is
// emitted when the connection reaches CLOSE (via the emit callback). Idle
// connections are swept after idleTimeout so half-open sockets don't leak.
type Tracker struct {
	mu    sync.Mutex
	conns map[tuple]*track
	now   func() time.Time // injectable for tests
}

func NewTracker() *Tracker {
	return &Tracker{conns: map[tuple]*track{}, now: time.Now}
}

func wall(baseNs uint64, t *Tracker) time.Time {
	// The loader converts CLOCK_MONOTONIC ns to wall time; in pure-Go tests we
	// treat ts_ns as nanoseconds since an arbitrary epoch and only ever use
	// DELTAS between events, so absolute base does not matter for durations.
	return time.Unix(0, int64(baseNs))
}

// Observe folds one decoded transition. Returns a completed ConnEvent + true
// when the connection has closed; otherwise the zero value + false.
func (tr *Tracker) Observe(e rawEvent) (ConnEvent, bool) {
	// only TCP (protocol IPPROTO_TCP = 6); non-TCP transitions are ignored.
	if e.protocol != 6 {
		return ConnEvent{}, false
	}
	k := tuple{e.saddr, e.daddr, e.sport, e.dport}
	tr.mu.Lock()
	defer tr.mu.Unlock()

	t := tr.conns[k]
	if t == nil {
		t = &track{openedNs: e.tsNs, hasOpened: true, pid: e.tgid}
		tr.conns[k] = t
	}

	switch {
	case e.oldState == stateConnectHint || e.newState == tcpSynSent:
		// active open: we initiated (tcp_connect hint, or CLOSE->SYN_SENT)
		t.active = true
		t.sawSynSent = true
		if !t.hasOpened {
			t.openedNs = e.tsNs
			t.hasOpened = true
		}
	case e.newState == tcpEstablished:
		t.establishedNs = e.tsNs
		t.hasEstab = true
	}

	// Connection reached a terminal state -> emit and drop.
	if e.newState == tcpClose || e.newState == tcpTimeWait {
		ce := tr.finish(k, t, e)
		delete(tr.conns, k)
		return ce, true
	}
	return ConnEvent{}, false
}

func (tr *Tracker) finish(k tuple, t *track, e rawEvent) ConnEvent {
	ce := ConnEvent{
		SrcIP: ipv4BE(k.saddr), SrcPort: int(k.sport),
		DstIP: ipv4BE(k.daddr), DstPort: int(k.dport),
		PID:        t.pid,
		OpenedAt:   wall(t.openedNs, tr).UTC().Format(time.RFC3339Nano),
		ClosedAt:   wall(e.tsNs, tr).UTC().Format(time.RFC3339Nano),
		FinalState: tcpStateName(e.newState),
		Active:     t.active,
	}
	if t.hasEstab {
		ce.EstablishedAt = wall(t.establishedNs, tr).UTC().Format(time.RFC3339Nano)
		if t.active && t.hasOpened && t.establishedNs >= t.openedNs {
			ce.HandshakeMs = float64(t.establishedNs-t.openedNs) / 1e6
		}
		if e.tsNs >= t.establishedNs {
			ce.DurationMs = float64(e.tsNs-t.establishedNs) / 1e6
		}
	} else if e.tsNs >= t.openedNs {
		ce.DurationMs = float64(e.tsNs-t.openedNs) / 1e6
	}
	// close reason: a jump straight to CLOSE without passing FIN_WAIT/CLOSE_WAIT
	// (i.e. from ESTABLISHED) is a reset; otherwise graceful.
	switch {
	case e.oldState == tcpEstablished && e.newState == tcpClose:
		ce.CloseReason = "reset"
	case e.newState == tcpTimeWait:
		ce.CloseReason = "fin"
	default:
		ce.CloseReason = "fin"
	}
	return ce
}

// Sweep drops connections with no terminal transition older than idle, emitting
// them as timed-out. Call periodically from the loader.
func (tr *Tracker) Sweep(idle time.Duration, nowNs uint64) []ConnEvent {
	tr.mu.Lock()
	defer tr.mu.Unlock()
	var out []ConnEvent
	cutoff := uint64(idle.Nanoseconds())
	for k, t := range tr.conns {
		last := t.openedNs
		if t.hasEstab {
			last = t.establishedNs
		}
		if nowNs > last && nowNs-last > cutoff {
			ce := ConnEvent{
				SrcIP: ipv4BE(k.saddr), SrcPort: int(k.sport),
				DstIP: ipv4BE(k.daddr), DstPort: int(k.dport),
				PID:         t.pid,
				OpenedAt:    wall(t.openedNs, tr).UTC().Format(time.RFC3339Nano),
				FinalState:  "TIMEOUT",
				CloseReason: "timeout",
				Active:      t.active,
			}
			if t.hasEstab && t.active && t.establishedNs >= t.openedNs {
				ce.HandshakeMs = float64(t.establishedNs-t.openedNs) / 1e6
			}
			out = append(out, ce)
			delete(tr.conns, k)
		}
	}
	return out
}
