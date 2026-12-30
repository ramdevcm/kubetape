package connlifecycle

import "testing"

// helper: build a rawEvent (TCP) for one 4-tuple with given transition + ts(ns).
func tev(tsNs uint64, old, new_ uint8) rawEvent {
	return rawEvent{
		tsNs: tsNs, tgid: 42,
		saddr: 0x0100000a, daddr: 0x0200000a, sport: 54000, dport: 8080,
		oldState: old, newState: new_, family: 2, protocol: 6, // AF_INET, TCP
	}
}

func TestActiveOpenHandshakeAndGracefulClose(t *testing.T) {
	tr := NewTracker()
	// active open: CLOSE->SYN_SENT at t=0, ->ESTABLISHED at t=5ms
	if _, done := tr.Observe(tev(0, tcpClose, tcpSynSent)); done {
		t.Fatal("SYN_SENT should not complete a connection")
	}
	if _, done := tr.Observe(tev(5_000_000, tcpSynSent, tcpEstablished)); done {
		t.Fatal("ESTABLISHED should not complete")
	}
	// graceful teardown: ESTABLISHED->FIN_WAIT1 ... ->CLOSE at t=105ms
	tr.Observe(tev(100_000_000, tcpEstablished, tcpFinWait1))
	ce, done := tr.Observe(tev(105_000_000, tcpFinWait1, tcpClose))
	if !done {
		t.Fatal("CLOSE should complete the connection")
	}
	if ce.HandshakeMs != 5 {
		t.Errorf("handshakeMs = %v, want 5", ce.HandshakeMs)
	}
	if ce.DurationMs != 100 { // established(5ms) -> close(105ms) = 100ms
		t.Errorf("durationMs = %v, want 100", ce.DurationMs)
	}
	if ce.CloseReason != "fin" {
		t.Errorf("closeReason = %q, want fin", ce.CloseReason)
	}
	if !ce.Active {
		t.Error("should be marked active open")
	}
	if ce.SrcPort != 54000 || ce.DstPort != 8080 {
		t.Errorf("ports = %d->%d", ce.SrcPort, ce.DstPort)
	}
}

func TestResetClose(t *testing.T) {
	tr := NewTracker()
	tr.Observe(tev(0, tcpClose, tcpSynSent))
	tr.Observe(tev(2_000_000, tcpSynSent, tcpEstablished))
	// abrupt ESTABLISHED->CLOSE = reset
	ce, done := tr.Observe(tev(50_000_000, tcpEstablished, tcpClose))
	if !done {
		t.Fatal("CLOSE should complete")
	}
	if ce.CloseReason != "reset" {
		t.Errorf("closeReason = %q, want reset", ce.CloseReason)
	}
}

func TestNonTCPIgnored(t *testing.T) {
	tr := NewTracker()
	e := tev(0, tcpClose, tcpEstablished)
	e.protocol = 17 // UDP
	if _, done := tr.Observe(e); done {
		t.Error("non-TCP transition must be ignored")
	}
}

func TestDecodeRawEventRoundTrip(t *testing.T) {
	src := tev(123456789, tcpSynSent, tcpEstablished)
	buf := make([]byte, connEventSize)
	putU64(buf[0:], src.tsNs)
	putU32(buf[8:], src.pid)
	putU32(buf[12:], src.tgid)
	putU32(buf[16:], src.saddr)
	putU32(buf[20:], src.daddr)
	putU16(buf[24:], src.sport)
	putU16(buf[26:], src.dport)
	buf[28], buf[29], buf[30], buf[31] = src.oldState, src.newState, src.family, src.protocol
	got, ok := decodeRawEvent(buf)
	if !ok || got != src {
		t.Errorf("decode round-trip mismatch: %+v vs %+v", got, src)
	}
	if _, ok := decodeRawEvent(buf[:10]); ok {
		t.Error("short buffer should fail to decode")
	}
}

// little-endian writers for the test (mirror decode.go's readers)
func putU16(b []byte, v uint16) { b[0] = byte(v); b[1] = byte(v >> 8) }
func putU32(b []byte, v uint32) {
	b[0] = byte(v); b[1] = byte(v >> 8); b[2] = byte(v >> 16); b[3] = byte(v >> 24)
}
func putU64(b []byte, v uint64) {
	for i := 0; i < 8; i++ {
		b[i] = byte(v >> (8 * i))
	}
}
