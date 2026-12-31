package pktcapture

import "testing"

// synthetic endpoints
const (
	cliIP = "10.0.0.10"
	srvIP = "10.0.0.20"
	cliPt = 40000
	srvPt = 8080
)

// pkt builds a PacketEvent for the client->server or server->client direction.
func pkt(ts uint64, fromClient bool, flags uint8, payload uint32) PacketEvent {
	p := PacketEvent{TS: ts, FlagBits: flags, Flags: FlagString(flags), PayloadLen: payload}
	if fromClient {
		p.SrcIP, p.SrcPort, p.DstIP, p.DstPort = cliIP, cliPt, srvIP, srvPt
		p.Direction = "egress"
	} else {
		p.SrcIP, p.SrcPort, p.DstIP, p.DstPort = srvIP, srvPt, cliIP, cliPt
		p.Direction = "ingress"
	}
	return p
}

func TestHandshakeStateMachine(t *testing.T) {
	tr := NewTracker()

	tr.Observe(pkt(100, true, FlagSYN, 0))               // client SYN
	c := tr.Observe(pkt(150, false, FlagSYN|FlagACK, 0)) // server SYN,ACK
	if c.State != StateSynAckReceived {
		t.Fatalf("after SYN,ACK state=%s", c.State)
	}
	c = tr.Observe(pkt(180, true, FlagACK, 0)) // final ACK
	if c.State != StateEstablished {
		t.Fatalf("after ACK state=%s", c.State)
	}
	if !c.HandshakeComplete() {
		t.Fatal("handshake should be complete")
	}
	if c.HandshakeRTT() != 80 { // 180 - 100 ns
		t.Errorf("handshake RTT = %v, want 80ns", c.HandshakeRTT())
	}
	if c.ServerAcceptRTT() != 50 { // 150 - 100
		t.Errorf("server accept RTT = %v, want 50ns", c.ServerAcceptRTT())
	}
	if c.Client.SrcIP != cliIP || c.Client.SrcPort != cliPt {
		t.Errorf("client resolved wrong: %+v", c.Client)
	}
}

func TestDataAndGracefulTeardown(t *testing.T) {
	tr := NewTracker()
	tr.Observe(pkt(1, true, FlagSYN, 0))
	tr.Observe(pkt(2, false, FlagSYN|FlagACK, 0))
	tr.Observe(pkt(3, true, FlagACK, 0))

	tr.Observe(pkt(10, true, FlagPSH|FlagACK, 200))       // request
	c := tr.Observe(pkt(20, false, FlagPSH|FlagACK, 900)) // response
	if c.State != StateEstablished {
		t.Fatalf("state during data = %s", c.State)
	}
	if c.BytesCliToSrv != 200 || c.BytesSrvToCli != 900 {
		t.Errorf("byte accounting: c2s=%d s2c=%d", c.BytesCliToSrv, c.BytesSrvToCli)
	}

	tr.Observe(pkt(30, true, FlagFIN|FlagACK, 0)) // client FIN
	if c.State != StateClosing {
		t.Fatalf("after first FIN state=%s", c.State)
	}
	c = tr.Observe(pkt(40, false, FlagFIN|FlagACK, 0)) // server FIN
	if c.State != StateClosed {
		t.Fatalf("after second FIN state=%s", c.State)
	}
	if c.FinCount != 2 {
		t.Errorf("fin count = %d", c.FinCount)
	}
}

func TestResetTeardown(t *testing.T) {
	tr := NewTracker()
	tr.Observe(pkt(1, true, FlagSYN, 0))
	tr.Observe(pkt(2, false, FlagSYN|FlagACK, 0))
	c := tr.Observe(pkt(3, true, FlagACK, 0))
	if c.State != StateEstablished {
		t.Fatalf("pre-reset state=%s", c.State)
	}
	c = tr.Observe(pkt(50, false, FlagRST, 0))
	if c.State != StateReset {
		t.Fatalf("after RST state=%s", c.State)
	}
	if c.RstTS != 50 {
		t.Errorf("rst ts = %d", c.RstTS)
	}
}

func TestDataImpliesEstablished(t *testing.T) {
	// Missed the handshake entirely (agent started mid-connection): a data
	// segment should still move the conn to ESTABLISHED.
	tr := NewTracker()
	c := tr.Observe(pkt(5, true, FlagPSH|FlagACK, 128))
	if c.State != StateEstablished {
		t.Fatalf("state = %s, want ESTABLISHED", c.State)
	}
	if c.BytesCliToSrv != 128 {
		t.Errorf("c2s bytes = %d", c.BytesCliToSrv)
	}
}

func TestTimelineOrderingAndOffsets(t *testing.T) {
	tr := NewTracker()
	tr.Observe(pkt(1000, true, FlagSYN, 0))
	tr.Observe(pkt(1200, false, FlagSYN|FlagACK, 0))
	tr.Observe(pkt(1300, true, FlagACK, 0))
	c := tr.Observe(pkt(2000, true, FlagPSH|FlagACK, 64))

	want := []string{"SYN", "SYN,ACK", "ACK", "DATA"}
	if len(c.Timeline) != len(want) {
		t.Fatalf("timeline len = %d, want %d (%+v)", len(c.Timeline), len(want), c.Timeline)
	}
	for i, w := range want {
		if c.Timeline[i].Label != w {
			t.Errorf("timeline[%d] = %q, want %q", i, c.Timeline[i].Label, w)
		}
	}
	if c.Timeline[0].OffsetNs != 0 {
		t.Errorf("first offset = %d, want 0", c.Timeline[0].OffsetNs)
	}
	if c.Timeline[3].OffsetNs != 1000 { // 2000 - 1000
		t.Errorf("data offset = %d, want 1000", c.Timeline[3].OffsetNs)
	}
	if c.Timeline[3].Bytes != 64 {
		t.Errorf("data bytes = %d", c.Timeline[3].Bytes)
	}
}

func TestBothDirectionsSameConn(t *testing.T) {
	tr := NewTracker()
	tr.Observe(pkt(1, true, FlagSYN, 0))
	tr.Observe(pkt(2, false, FlagSYN|FlagACK, 0))
	if len(tr.Conns()) != 1 {
		t.Fatalf("expected 1 conn, got %d", len(tr.Conns()))
	}
}
