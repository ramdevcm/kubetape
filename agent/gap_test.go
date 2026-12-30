package main

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"
	"time"
)

func httpReq(path string) string {
	return "GET " + path + " HTTP/1.1\r\nHost: svc\r\n\r\n"
}

func httpResp(body string) string {
	return "HTTP/1.1 200 OK\r\nContent-Length: " + itoa(len(body)) + "\r\n\r\n" + body
}

// Contiguous offsets never trigger a reset and pair normally.
func TestFeedAtContiguousNoGap(t *testing.T) {
	c := fixedConn()
	req, resp := httpReq("/one"), httpResp("ok")
	if ev := c.FeedAt(DirEgress, 0, []byte(req)); len(ev) != 0 {
		t.Fatal("request alone must not emit")
	}
	// response delivered in two chunks with correct offsets
	if ev := c.FeedAt(DirIngress, 0, []byte(resp[:10])); len(ev) != 0 {
		t.Fatal("partial response must not emit")
	}
	evs := c.FeedAt(DirIngress, 10, []byte(resp[10:]))
	if len(evs) != 1 || evs[0].Request.Path != "/one" {
		t.Fatalf("want one paired event for /one, got %+v", evs)
	}
	if c.Gaps() != 0 {
		t.Fatalf("unexpected gaps: %d", c.Gaps())
	}
}

// The failure that motivated offsets: a response body is cut short in the kernel
// (ring full / chunk cap). Without gap handling the parser waits for the missing
// body bytes, swallows the next response, and every later response pairs with the
// wrong request. With offsets the connection resets and later traffic pairs right.
func TestGapDoesNotShiftPairing(t *testing.T) {
	c := fixedConn()
	req1, req2 := httpReq("/one"), httpReq("/two")
	resp1 := httpResp(strings.Repeat("x", 100))
	resp2 := httpResp("second")

	c.FeedAt(DirEgress, 0, []byte(req1))
	c.FeedAt(DirEgress, uint64(len(req1)), []byte(req2))

	// resp1: headers + first 40 body bytes arrive, the last 60 are lost.
	cut := len(resp1) - 60
	c.FeedAt(DirIngress, 0, []byte(resp1[:cut]))
	// resp2 arrives complete, but at an offset that skips the 60 lost bytes.
	evs := c.FeedAt(DirIngress, uint64(len(resp1)), []byte(resp2))
	if len(evs) != 0 {
		t.Fatalf("a response after a gap must not be paired with a stale request, got %+v", evs)
	}
	if c.Gaps() != 1 {
		t.Fatalf("want 1 gap, got %d", c.Gaps())
	}

	// Later traffic on the same connection is paired correctly again.
	req3, resp3 := httpReq("/three"), httpResp("third")
	c.FeedAt(DirEgress, uint64(len(req1)+len(req2)), []byte(req3))
	evs = c.FeedAt(DirIngress, uint64(len(resp1)+len(resp2)), []byte(resp3))
	if len(evs) != 1 {
		t.Fatalf("want 1 event after recovery, got %d", len(evs))
	}
	if evs[0].Request.Path != "/three" || evs[0].Response.Body != "third" {
		t.Fatalf("mispaired after recovery: %+v / %+v", evs[0].Request, evs[0].Response)
	}
}

// After a gap the buffer may start mid-message; parsing skips to the next start.
func TestGapResyncSkipsGarbage(t *testing.T) {
	c := fixedConn()
	c.FeedAt(DirEgress, 0, []byte(httpReq("/one")))
	c.FeedAt(DirIngress, 0, []byte(httpResp("a")))

	// lost bytes, then the tail of a body followed by a real response
	req2 := httpReq("/two")
	c.FeedAt(DirEgress, uint64(len(httpReq("/one"))), []byte(req2))
	off := uint64(len(httpResp("a")) + 500) // 500 bytes lost
	evs := c.FeedAt(DirIngress, off, []byte("...tail of a lost body..."+httpResp("b")))
	// the gap cleared pending, so /two was dropped with it: no pairing yet
	if len(evs) != 0 {
		t.Fatalf("unexpected events right after the gap: %+v", evs)
	}
	// a request made after the gap pairs with the next response
	c.FeedAt(DirEgress, uint64(len(httpReq("/one"))+len(req2)), []byte(httpReq("/three")))
	evs = c.FeedAt(DirIngress, off+uint64(len("...tail of a lost body...")+len(httpResp("b"))), []byte(httpResp("c")))
	if len(evs) != 1 || evs[0].Request.Path != "/three" || evs[0].Response.Body != "c" {
		t.Fatalf("want /three paired with c, got %+v", evs)
	}
}

// A new connection on a reused fd restarts at offset 0 and resets everything,
// including pending requests from the previous connection.
func TestOffsetZeroMeansFreshStream(t *testing.T) {
	c := fixedConn()
	c.FeedAt(DirEgress, 0, []byte(httpReq("/old")))
	// the old connection's close marker was lost; the fd is reused by a new
	// connection whose first request starts at offset 0 again
	c.FeedAt(DirEgress, 0, []byte(httpReq("/new")))
	evs := c.FeedAt(DirIngress, 0, []byte(httpResp("ok")))
	if len(evs) != 1 || evs[0].Request.Path != "/new" {
		t.Fatalf("response must pair with /new, got %+v", evs)
	}
	if c.Gaps() != 1 {
		t.Fatalf("want 1 reset, got %d", c.Gaps())
	}
}

func TestMessageStart(t *testing.T) {
	cases := []struct {
		in   string
		want int
	}{
		{"HTTP/1.1 200 OK", 0},
		{"junkjunkGET /x HTTP/1.1", 8},
		{"xx POST /y", 3},
		{"no message here", -1},
		{"HTTP/2 not ours", -1},
		{"", -1},
	}
	for _, tc := range cases {
		if got := messageStart([]byte(tc.in)); got != tc.want {
			t.Errorf("messageStart(%q) = %d, want %d", tc.in, got, tc.want)
		}
	}
}

// ---- sender: batching, bounded queue, drop counting -----------------------

type recorder struct {
	mu     sync.Mutex
	bodies [][]byte
	err    error
}

func (r *recorder) post(_ string, body []byte) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.bodies = append(r.bodies, append([]byte(nil), body...))
	return r.err
}

func (r *recorder) snapshot() [][]byte {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([][]byte(nil), r.bodies...)
}

func TestSenderBatchesAndFlushesOnShutdown(t *testing.T) {
	rec := &recorder{}
	s := NewSender("http://hub/ingest", rec.post, 100, 3, time.Hour)
	for i := 0; i < 7; i++ {
		if !s.Enqueue(Event{ID: itoa(i)}) {
			t.Fatal("enqueue must succeed while the queue has room")
		}
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	deadline := time.After(2 * time.Second)
	for len(rec.snapshot()) < 2 { // 7 events, batch of 3: two full batches go out at once
		select {
		case <-deadline:
			t.Fatal("full batches were not flushed")
		case <-time.After(5 * time.Millisecond):
		}
	}
	cancel()
	<-done // the remaining event is flushed on shutdown
	bodies := rec.snapshot()
	if len(bodies) != 3 {
		t.Fatalf("want 3 posts (3+3+1), got %d", len(bodies))
	}
	if b := string(bodies[0]); !strings.HasPrefix(b, "[") || strings.Count(b, `"id"`) != 3 {
		t.Errorf("first batch should be a 3-element array, got %s", b)
	}
	if b := string(bodies[2]); !strings.HasPrefix(b, "{") {
		t.Errorf("a single event is sent as a plain object (older hubs), got %s", b)
	}
}

func TestSenderDropsWhenQueueFull(t *testing.T) {
	rec := &recorder{}
	s := NewSender("u", rec.post, 2, 10, time.Hour) // never run: nothing drains the queue
	before := eventsDrop.Load()
	ok1, ok2, ok3 := s.Enqueue(Event{}), s.Enqueue(Event{}), s.Enqueue(Event{})
	if !ok1 || !ok2 || ok3 {
		t.Fatalf("queue of 2: want true,true,false got %v,%v,%v", ok1, ok2, ok3)
	}
	if got := eventsDrop.Load() - before; got != 1 {
		t.Fatalf("want 1 counted drop, got %d", got)
	}
}

func TestSenderCountsFailedPosts(t *testing.T) {
	rec := &recorder{err: errors.New("hub down")}
	s := NewSender("u", rec.post, 10, 2, 10*time.Millisecond)
	before := eventsFailed.Load()
	s.Enqueue(Event{})
	s.Enqueue(Event{})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { s.Run(ctx); close(done) }()
	time.Sleep(100 * time.Millisecond)
	cancel()
	<-done
	if got := eventsFailed.Load() - before; got != 2 {
		t.Fatalf("want 2 failed events counted, got %d", got)
	}
}

func TestWriteMetricsListsEveryDropReason(t *testing.T) {
	var sb strings.Builder
	bpfDrops[0].Store(7)
	defer bpfDrops[0].Store(0)
	writeMetrics(&sb)
	out := sb.String()
	for _, r := range dropReasons {
		if !strings.Contains(out, `reason="`+r+`"`) {
			t.Errorf("metrics missing reason %q", r)
		}
	}
	if !strings.Contains(out, `kubetape_agent_bpf_dropped_total{reason="ring_full"} 7`) {
		t.Errorf("ring_full value missing:\n%s", out)
	}
}

// A Conn rebuilt mid-stream (the idle sweep dropped the old one) must adopt the
// kernel's offsets without reporting a gap, and still parse from the next
// message start.
func TestSeedOffsetNoFalseGap(t *testing.T) {
	c := fixedConn()
	before := gapResets.Load()
	c.SeedOffset(DirEgress, 5000)
	if ev := c.FeedAt(DirEgress, 5000, []byte(httpReq("/late"))); len(ev) != 0 {
		t.Fatal("request alone must not emit")
	}
	// the other direction was never seeded: its first record is also mid-stream
	evs := c.FeedAt(DirIngress, 7000, []byte(httpResp("ok")))
	if len(evs) != 1 || evs[0].Request.Path != "/late" {
		t.Fatalf("want /late paired, got %+v", evs)
	}
	if c.Gaps() != 0 || gapResets.Load() != before {
		t.Fatalf("seeding must not count gaps: conn=%d global=%d", c.Gaps(), gapResets.Load()-before)
	}
	// a real gap afterwards is still detected
	c.FeedAt(DirEgress, 5000+uint64(len(httpReq("/late")))+99, []byte(httpReq("/x")))
	if c.Gaps() != 1 {
		t.Fatalf("a later real gap must count, got %d", c.Gaps())
	}
}

func TestSeedOffsetSkipsLeadingGarbage(t *testing.T) {
	c := fixedConn()
	c.SeedOffset(DirEgress, 100)
	c.FeedAt(DirEgress, 100, []byte("tail of an old body"+httpReq("/a")))
	evs := c.FeedAt(DirIngress, 900, []byte(httpResp("r")))
	if len(evs) != 1 || evs[0].Request.Path != "/a" {
		t.Fatalf("want /a, got %+v", evs)
	}
}

func TestParseSchedPID(t *testing.T) {
	if n, ok := parseSchedPID("kubetape-agent (4242, #threads: 9)"); !ok || n != 4242 {
		t.Fatalf("got %d %v", n, ok)
	}
	if _, ok := parseSchedPID("garbage"); ok {
		t.Fatal("garbage must not parse")
	}
}
