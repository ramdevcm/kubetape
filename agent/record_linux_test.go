

package main

import (
	"encoding/binary"
	"testing"
)

func TestDecodeRecordReadsOffset(t *testing.T) {
	raw := make([]byte, recordHeaderLen+3)
	binary.LittleEndian.PutUint32(raw[4:], 42)
	binary.LittleEndian.PutUint32(raw[8:], 7)
	raw[12] = 1
	binary.LittleEndian.PutUint32(raw[16:], 3)
	binary.LittleEndian.PutUint64(raw[32:], 9000)
	copy(raw[recordHeaderLen:], "abc")

	r, ok := decodeRecord(raw)
	if !ok || r.tgid != 42 || r.fd != 7 || r.dir != 1 || r.off != 9000 || string(r.data) != "abc" {
		t.Fatalf("bad decode: ok=%v %+v", ok, r)
	}
	if _, ok := decodeRecord(raw[:recordHeaderLen-1]); ok {
		t.Fatal("short record must be rejected")
	}
}
