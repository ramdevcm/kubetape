package main

import (
	"bytes"
	"compress/flate"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"testing"
	"time"
)

// clockConn returns a Conn whose clock is driven by the returned *time.Time.
func clockConn() (*Conn, *time.Time) {
	c := NewConn()
	now := time.Unix(1700000000, 0)
	tp := &now
	c.now = func() time.Time { return *tp }
	return c, tp
}

func TestDurationPairing(t *testing.T) {
	c, clk := clockConn()
	c.Feed(DirEgress, []byte("GET /a HTTP/1.1\r\nHost: h\r\n\r\n"))
	*clk = clk.Add(250 * time.Millisecond)
	evs := c.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].DurationMs != 250 {
		t.Errorf("duration = %v, want 250", evs[0].DurationMs)
	}
}

// The /health 27-minute bug: a keep-alive connection where the FIRST response is
// missed must not make a LATER response pair with the stale first request and
// report a multi-minute latency. The stale (>30s) request is evicted instead.
func TestMissedResponseDoesNotStalePair(t *testing.T) {
	c, clk := clockConn()
	// req1 at t0; its response is never seen.
	c.Feed(DirEgress, []byte("GET /req1 HTTP/1.1\r\nHost: h\r\n\r\n"))
	// 31s later req2 is issued.
	*clk = clk.Add(31 * time.Second)
	c.Feed(DirEgress, []byte("GET /req2 HTTP/1.1\r\nHost: h\r\n\r\n"))
	// response arrives now — must pair with req2 (dur ~0), NOT req1 (31s).
	evs := c.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].Request.Path != "/req2" {
		t.Errorf("paired with %q, want /req2 (stale req1 evicted)", evs[0].Request.Path)
	}
	if evs[0].DurationMs > 1000 {
		t.Errorf("duration = %v ms, stale req1 leaked a huge latency", evs[0].DurationMs)
	}
}

func TestPendingEvictionOrphansResponse(t *testing.T) {
	c, clk := clockConn()
	c.Feed(DirEgress, []byte("GET /old HTTP/1.1\r\nHost: h\r\n\r\n"))
	*clk = clk.Add(31 * time.Second) // exceed maxPendingAge
	evs := c.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 0 {
		t.Fatalf("stale request should be evicted, response orphaned; got %d events", len(evs))
	}
}

func TestPendingJustUnderMaxAgeStillPairs(t *testing.T) {
	c, clk := clockConn()
	c.Feed(DirEgress, []byte("GET /x HTTP/1.1\r\nHost: h\r\n\r\n"))
	*clk = clk.Add(29 * time.Second) // under the 30s bound
	evs := c.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 1 {
		t.Fatalf("request under maxPendingAge should still pair, got %d", len(evs))
	}
	if evs[0].DurationMs != 29000 {
		t.Errorf("duration = %v, want 29000", evs[0].DurationMs)
	}
}

func gzipBytes(s string) []byte {
	var b bytes.Buffer
	w := gzip.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func zlibBytes(s string) []byte {
	var b bytes.Buffer
	w := zlib.NewWriter(&b)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func rawDeflateBytes(s string) []byte {
	var b bytes.Buffer
	w, _ := flate.NewWriter(&b, flate.DefaultCompression)
	w.Write([]byte(s))
	w.Close()
	return b.Bytes()
}

func respWithBody(enc string, body []byte) []byte {
	hdr := fmt.Sprintf("HTTP/1.1 200 OK\r\nContent-Encoding: %s\r\nContent-Length: %d\r\n\r\n", enc, len(body))
	return append([]byte(hdr), body...)
}

func TestGzipDecompression(t *testing.T) {
	c, _ := clockConn()
	c.Feed(DirEgress, []byte("GET / HTTP/1.1\r\nHost: h\r\n\r\n"))
	payload := "hello gzip world"
	evs := c.Feed(DirIngress, respWithBody("gzip", gzipBytes(payload)))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].Response.Body != payload {
		t.Errorf("gzip body = %q, want %q", evs[0].Response.Body, payload)
	}
}

func TestDeflateZlibDecompression(t *testing.T) {
	c, _ := clockConn()
	c.Feed(DirEgress, []byte("GET / HTTP/1.1\r\nHost: h\r\n\r\n"))
	payload := "hello deflate world"
	evs := c.Feed(DirIngress, respWithBody("deflate", zlibBytes(payload)))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].Response.Body != payload {
		t.Errorf("deflate(zlib) body = %q, want %q", evs[0].Response.Body, payload)
	}
}

func TestRawDeflateFallback(t *testing.T) {
	c, _ := clockConn()
	c.Feed(DirEgress, []byte("GET / HTTP/1.1\r\nHost: h\r\n\r\n"))
	payload := "raw deflate stream"
	evs := c.Feed(DirIngress, respWithBody("deflate", rawDeflateBytes(payload)))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].Response.Body != payload {
		t.Errorf("raw-deflate body = %q, want %q", evs[0].Response.Body, payload)
	}
}

func TestUnknownEncodingLeftRaw(t *testing.T) {
	c, _ := clockConn()
	c.Feed(DirEgress, []byte("GET / HTTP/1.1\r\nHost: h\r\n\r\n"))
	// br (brotli) is unsupported -> body stays as the raw (here plain) bytes.
	evs := c.Feed(DirIngress, respWithBody("br", []byte("plaintext-not-brotli")))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].Response.Body != "plaintext-not-brotli" {
		t.Errorf("unknown encoding body = %q", evs[0].Response.Body)
	}
}
