package pktcapture

import (
	"encoding/binary"
	"testing"
)

func TestFlagString(t *testing.T) {
	cases := []struct {
		bits uint8
		want string
	}{
		{FlagSYN, "SYN"},
		{FlagSYN | FlagACK, "SYN,ACK"},
		{FlagACK, "ACK"},
		{FlagFIN | FlagACK, "ACK,FIN"},
		{FlagRST, "RST"},
		{FlagPSH | FlagACK, "ACK,PSH"},
		{0, ""},
		{FlagSYN | FlagACK | FlagPSH | FlagFIN | FlagRST, "SYN,ACK,FIN,RST,PSH"},
	}
	for _, c := range cases {
		if got := FlagString(c.bits); got != c.want {
			t.Errorf("FlagString(%#x) = %q, want %q", c.bits, got, c.want)
		}
	}
}

func TestHasPredicate(t *testing.T) {
	bits := FlagSYN | FlagACK
	if !Has(bits, FlagSYN) || !Has(bits, FlagACK) {
		t.Fatal("expected SYN and ACK set")
	}
	if Has(bits, FlagFIN) || Has(bits, FlagRST) {
		t.Fatal("did not expect FIN/RST")
	}
}

// buildRaw encodes a pkt_event exactly as the eBPF program lays it out so we
// exercise the offset-based decoder against the documented layout.
func buildRaw(ts uint64, saddr, daddr uint32, seq, ack, plen uint32, sport, dport, window uint16, flags, dir uint8) []byte {
	b := make([]byte, EventSize)
	binary.LittleEndian.PutUint64(b[0:8], ts)
	binary.LittleEndian.PutUint32(b[8:12], saddr)
	binary.LittleEndian.PutUint32(b[12:16], daddr)
	binary.LittleEndian.PutUint32(b[16:20], seq)
	binary.LittleEndian.PutUint32(b[20:24], ack)
	binary.LittleEndian.PutUint32(b[24:28], plen)
	binary.LittleEndian.PutUint16(b[28:30], sport)
	binary.LittleEndian.PutUint16(b[30:32], dport)
	binary.LittleEndian.PutUint16(b[32:34], window)
	b[34] = flags
	b[35] = dir
	return b
}

func TestDecodeEvent(t *testing.T) {
	// saddr stored network-byte-order; after LE-load-then-LE-render this is
	// 10.0.0.1 when the bytes in memory are {10,0,0,1}.
	saddr := binary.LittleEndian.Uint32([]byte{10, 0, 0, 1})
	daddr := binary.LittleEndian.Uint32([]byte{10, 0, 0, 2})

	raw := buildRaw(123456789, saddr, daddr, 1000, 2000, 512, 54321, 80, 65535, FlagPSH|FlagACK, DirEgress)
	e, ok := DecodeEvent(raw)
	if !ok {
		t.Fatal("decode failed")
	}
	if e.SrcIP != "10.0.0.1" || e.DstIP != "10.0.0.2" {
		t.Errorf("ips = %s -> %s", e.SrcIP, e.DstIP)
	}
	if e.SrcPort != 54321 || e.DstPort != 80 {
		t.Errorf("ports = %d -> %d", e.SrcPort, e.DstPort)
	}
	if e.Seq != 1000 || e.AckSeq != 2000 || e.PayloadLen != 512 {
		t.Errorf("seq/ack/len = %d/%d/%d", e.Seq, e.AckSeq, e.PayloadLen)
	}
	if e.Window != 65535 {
		t.Errorf("window = %d", e.Window)
	}
	if e.Flags != "ACK,PSH" || e.FlagBits != (FlagPSH|FlagACK) {
		t.Errorf("flags = %q (%#x)", e.Flags, e.FlagBits)
	}
	if e.Direction != "egress" {
		t.Errorf("direction = %q", e.Direction)
	}
	if e.TS != 123456789 {
		t.Errorf("ts = %d", e.TS)
	}
}

func TestDecodeEventShort(t *testing.T) {
	if _, ok := DecodeEvent(make([]byte, EventSize-1)); ok {
		t.Fatal("short sample should not decode")
	}
}
