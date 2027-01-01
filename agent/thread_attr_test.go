package main

import (
	"testing"
	"time"
)

// A blocking thread-per-request server: thread 100 reads the tagged request,
// writes a downstream call, then answers. The call must name the request.
func TestThreadLinkBlockingServer(t *testing.T) {
	p, _ := newTestPolicy(true)
	p.beginServe(7, 100, true, "in-1")
	if got := p.via(7, 100); got != "in-1" {
		t.Fatalf("via = %q, want in-1", got)
	}
	p.endServe(7, 100)
	if got := p.via(7, 100); got != "" {
		t.Fatalf("after the response is written the link must be gone, got %q", got)
	}
}

// Go-style runtime: the goroutine that read the request is rescheduled on
// another OS thread, so the outbound write comes from a TID that served nothing.
// No exact link: the hub falls back to timing.
func TestThreadLinkTIDChangesFallsBack(t *testing.T) {
	p, _ := newTestPolicy(true)
	p.beginServe(7, 100, true, "in-1")
	if got := p.via(7, 101); got != "" {
		t.Fatalf("a different TID must not link, got %q", got)
	}
	// and a different process with the same TID number must not link either
	if got := p.via(8, 100); got != "" {
		t.Fatalf("a different tgid must not link, got %q", got)
	}
}

// An event loop (Node) or any multiplexed thread reads a second request before
// answering the first: the link is ambiguous and must be withheld, even after
// one of the two is answered and the other was the tagged one.
func TestThreadLinkMultiplexedThreadIsAmbiguous(t *testing.T) {
	p, _ := newTestPolicy(true)
	p.beginServe(7, 100, true, "in-1")
	p.beginServe(7, 100, false, "in-2") // untagged request on the same thread
	if got := p.via(7, 100); got != "" {
		t.Fatalf("two requests in flight: want no link, got %q", got)
	}
	p.endServe(7, 100)
	if got := p.via(7, 100); got != "" {
		t.Fatalf("parent is unknown once the thread was shared, got %q", got)
	}
	p.endServe(7, 100)
	p.beginServe(7, 100, true, "in-3")
	if got := p.via(7, 100); got != "in-3" {
		t.Fatalf("a fresh single request links again, got %q", got)
	}
}

func TestThreadLinkUntaggedParentNoLink(t *testing.T) {
	p, _ := newTestPolicy(true)
	p.beginServe(7, 100, false, "in-1")
	if got := p.via(7, 100); got != "" {
		t.Fatalf("untagged request is no journey parent, got %q", got)
	}
}

// A response we never saw must not poison the thread: the state expires.
func TestThreadLinkExpires(t *testing.T) {
	p, now := newTestPolicy(true)
	p.beginServe(7, 100, true, "in-1")
	*now = now.Add(p.window + time.Second)
	if got := p.via(7, 100); got != "" {
		t.Fatalf("expired link must not hold, got %q", got)
	}
	p.beginServe(7, 100, true, "in-2")
	if got := p.via(7, 100); got != "in-2" {
		t.Fatalf("after expiry a new request starts clean, got %q", got)
	}
}

func TestThreadLinkedCallIsForwarded(t *testing.T) {
	p, _ := newTestPolicy(true)
	if !p.allow(7, &Event{Request: req(nil), ViaThread: "in-1"}, true) {
		t.Fatal("a thread-linked outbound call must be forwarded without a timing window")
	}
	if p.allow(7, &Event{Request: req(nil), ViaThread: "in-1"}, false) {
		t.Fatal("an inbound event is never admitted by the link")
	}
}

// End to end through the parser: the request id and thread link ride the Event.
func TestConnCarriesThreadLink(t *testing.T) {
	p, _ := newTestPolicy(true)
	const tgid = 7
	n := 0
	cb := func(r *Request, dir int, tid uint32) (string, string) {
		n++
		id := "ev-" + itoa(n)
		if dir == DirIngress {
			p.beginServe(tgid, tid, p.tagged(r), id)
			return id, ""
		}
		return id, p.via(tgid, tid)
	}
	in, out := NewConn(), NewConn()
	in.OnRequest, out.OnRequest = cb, cb

	// thread 100 reads the tagged request
	in.TID = 100
	in.Feed(DirIngress, []byte("GET /order HTTP/1.1\r\nHost: a\r\nX-Kubetape-Req-Id: TC-1\r\n\r\n"))
	// the same thread writes the downstream call on another socket
	out.TID = 100
	out.Feed(DirEgress, []byte("GET /pay HTTP/1.1\r\nHost: b\r\n\r\n"))
	out.TID = 100
	evs := out.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 1 || evs[0].ViaThread != "ev-1" || evs[0].reqID != "ev-2" || !evs[0].outbound {
		t.Fatalf("downstream event: %+v", evs)
	}

	// a Go-style hop: the call is written by a different thread -> no link
	out.TID = 205
	out.Feed(DirEgress, []byte("GET /ship HTTP/1.1\r\nHost: c\r\n\r\n"))
	evs = out.Feed(DirIngress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 1 || evs[0].ViaThread != "" {
		t.Fatalf("different TID must carry no link: %+v", evs)
	}

	// the inbound response completes: the event reuses the pre-assigned id
	in.TID = 100
	evs = in.Feed(DirEgress, []byte("HTTP/1.1 200 OK\r\nContent-Length: 0\r\n\r\n"))
	if len(evs) != 1 || evs[0].reqID != "ev-1" || evs[0].reqTID != 100 || evs[0].outbound {
		t.Fatalf("inbound event: %+v", evs)
	}
}

// Run 53199122224, case 5: Go moved conc-6's goroutine onto the thread that had
// read conc-16. That thread had exactly one request, yet the outbound call was
// conc-6's. Two requests are in flight in the process, so nothing may link.
func TestThreadLinkRefusedWhenAnotherRequestIsInFlight(t *testing.T) {
	p, _ := newTestPolicy(true)
	p.beginServe(7, 100, true, "conc-16") // thread 100 reads request 16
	p.beginServe(7, 200, true, "conc-6")  // thread 200 reads request 6
	// request 6's goroutine migrates to thread 100 and writes its call there
	if got := p.via(7, 100); got != "" {
		t.Fatalf("migrated call was linked to %q", got)
	}
	if got := p.via(7, 200); got != "" {
		t.Fatalf("no link while two requests are in flight, got %q", got)
	}
	// an untagged request in flight also makes the thread's caller uncertain
	p.endServe(7, 200)
	p.beginServe(7, 300, false, "plain")
	if got := p.via(7, 100); got != "" {
		t.Fatalf("untagged request in flight, got %q", got)
	}
	// alone again: the link holds
	p.endServe(7, 300)
	if got := p.via(7, 100); got != "conc-16" {
		t.Fatalf("single request in the process, want conc-16, got %q", got)
	}
}

func TestThreadLinkNeverForGoOrUnknownRuntime(t *testing.T) {
	p, _ := newTestPolicy(true)
	p.beginServe(7, 100, true, "in-1")
	p.runtime = func(uint32) (bool, bool) { return true, true } // Go
	if got := p.via(7, 100); got != "" {
		t.Fatalf("Go process linked: %q", got)
	}
	p.runtime = func(uint32) (bool, bool) { return false, false } // /proc unreadable
	if got := p.via(7, 100); got != "" {
		t.Fatalf("unknown runtime linked: %q", got)
	}
	p.runtime = nil
	if got := p.via(7, 100); got != "" {
		t.Fatalf("no detector linked: %q", got)
	}
}

func TestRuntimeCacheAsksOncePerPid(t *testing.T) {
	calls := 0
	c := newRuntimeCache(func(uint32) (bool, bool) { calls++; return true, true })
	now := time.Now()
	c.now = func() time.Time { return now }
	c.lookup(5)
	c.lookup(5)
	if calls != 1 {
		t.Fatalf("detector ran %d times", calls)
	}
	now = now.Add(knownTTL + time.Second)
	c.lookup(5)
	if calls != 2 {
		t.Fatalf("answer should refresh after the TTL, calls=%d", calls)
	}
	unk := newRuntimeCache(func(uint32) (bool, bool) { calls++; return false, false })
	unk.now = func() time.Time { return now }
	before := calls
	unk.lookup(6)
	now = now.Add(unknownTTL + time.Second)
	unk.lookup(6)
	if calls-before != 2 {
		t.Fatalf("unknown answers must be retried after a short time")
	}
}
