package main

import (
	"strings"
	"testing"
	"time"
)

// fixed clock so durations are deterministic
func fixedConn() *Conn {
	c := NewConn()
	t := time.Unix(1700000000, 0)
	c.now = func() time.Time { return t }
	return c
}

func TestRequestResponsePair(t *testing.T) {
	c := fixedConn()
	req := "GET /hello?x=1 HTTP/1.1\r\nHost: svc\r\nContent-Length: 5\r\n\r\nhello"
	resp := "HTTP/1.1 200 OK\r\nContent-Type: text/plain\r\nContent-Length: 5\r\n\r\nworld"

	if ev := c.Feed(DirEgress, []byte(req)); len(ev) != 0 {
		t.Fatalf("request alone should not emit, got %d", len(ev))
	}
	evs := c.Feed(DirIngress, []byte(resp))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	e := evs[0]
	if e.Request.Method != "GET" || e.Request.Path != "/hello?x=1" {
		t.Errorf("bad request line: %+v", e.Request)
	}
	if e.Request.Body != "hello" || e.Request.Headers["Host"] != "svc" {
		t.Errorf("bad request body/headers: %+v", e.Request)
	}
	if e.Response.Status != 200 || e.Response.Body != "world" {
		t.Errorf("bad response: %+v", e.Response)
	}
	if e.Protocol != "http" {
		t.Errorf("protocol = %q", e.Protocol)
	}
}

func TestChunkedReassembly(t *testing.T) {
	c := fixedConn()
	req := "POST /a HTTP/1.1\r\nHost: h\r\nContent-Length: 11\r\n\r\nhello world"
	// feed the request one byte at a time; nothing should emit or crash
	for i := 0; i < len(req); i++ {
		if ev := c.Feed(DirEgress, []byte(req[i:i+1])); len(ev) != 0 {
			t.Fatalf("premature emit at byte %d", i)
		}
	}
	resp := "HTTP/1.1 204 No Content\r\n\r\n"
	evs := c.Feed(DirIngress, []byte(resp))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].Request.Body != "hello world" || evs[0].Response.Status != 204 {
		t.Errorf("bad reassembly: %+v / %+v", evs[0].Request, evs[0].Response)
	}
}

func TestPipelinedRequests(t *testing.T) {
	c := fixedConn()
	two := "GET /1 HTTP/1.1\r\nHost: h\r\n\r\n" + "GET /2 HTTP/1.1\r\nHost: h\r\n\r\n"
	if ev := c.Feed(DirEgress, []byte(two)); len(ev) != 0 {
		t.Fatalf("requests should not emit yet, got %d", len(ev))
	}
	resps := "HTTP/1.1 200 OK\r\nContent-Length: 1\r\n\r\nA" + "HTTP/1.1 404 Not Found\r\nContent-Length: 1\r\n\r\nB"
	evs := c.Feed(DirIngress, []byte(resps))
	if len(evs) != 2 {
		t.Fatalf("want 2 events, got %d", len(evs))
	}
	if evs[0].Request.Path != "/1" || evs[0].Response.Status != 200 {
		t.Errorf("first pair wrong: %+v %+v", evs[0].Request, evs[0].Response)
	}
	if evs[1].Request.Path != "/2" || evs[1].Response.Status != 404 {
		t.Errorf("second pair wrong: %+v %+v", evs[1].Request, evs[1].Response)
	}
}

func TestBinaryBodyBase64(t *testing.T) {
	c := fixedConn()
	c.Feed(DirEgress, []byte("GET / HTTP/1.1\r\nHost: h\r\n\r\n"))
	// response body has invalid UTF-8 bytes
	resp := "HTTP/1.1 200 OK\r\nContent-Length: 3\r\n\r\n\xff\xfe\xfd"
	evs := c.Feed(DirIngress, []byte(resp))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if evs[0].Response.BodyEncoding != "base64" {
		t.Errorf("expected base64 encoding, got %q", evs[0].Response.BodyEncoding)
	}
}

func TestBodyTruncation(t *testing.T) {
	c := fixedConn()
	big := strings.Repeat("x", maxBody+100)
	req := "POST / HTTP/1.1\r\nHost: h\r\nContent-Length: " +
		itoa(len(big)) + "\r\n\r\n" + big
	c.Feed(DirEgress, []byte(req))
	evs := c.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 1 {
		t.Fatalf("want 1 event, got %d", len(evs))
	}
	if !evs[0].Request.BodyTruncated || len(evs[0].Request.Body) != maxBody {
		t.Errorf("truncation failed: trunc=%v len=%d", evs[0].Request.BodyTruncated, len(evs[0].Request.Body))
	}
}

func TestOrphanResponseSkipped(t *testing.T) {
	c := fixedConn()
	evs := c.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 0 {
		t.Fatalf("orphan response should be skipped, got %d", len(evs))
	}
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var b []byte
	for n > 0 {
		b = append([]byte{byte('0' + n%10)}, b...)
		n /= 10
	}
	return string(b)
}

// The client/server role of an exchange comes from the syscall direction the
// request travelled on, not from the socket tuple (which the server side often
// fails to resolve).
func TestOutboundFromRequestDirection(t *testing.T) {
	req := []byte("GET /x HTTP/1.1\r\nHost: a\r\n\r\n")
	resp := []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n")
	c := NewConn()
	c.Feed(DirEgress, req) // we wrote the request: client
	evs := c.Feed(DirIngress, resp)
	if len(evs) != 1 || !evs[0].outbound {
		t.Fatalf("client-side exchange must be outbound: %+v", evs)
	}
	c = NewConn()
	c.Feed(DirIngress, req) // we read the request: server
	evs = c.Feed(DirEgress, resp)
	if len(evs) != 1 || evs[0].outbound {
		t.Fatalf("server-side exchange must not be outbound: %+v", evs)
	}
}
