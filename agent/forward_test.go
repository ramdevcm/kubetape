package main

import (
	"testing"
	"time"
)

func newTestPolicy(taggedOnly bool) (*forwardPolicy, *time.Time) {
	now := time.Date(2026, 9, 8, 9, 0, 0, 0, time.UTC)
	p := &forwardPolicy{taggedOnly: taggedOnly, names: parseHeaderSpecs("X-Kubetape-Req-Id, x-request-id=KTX-"), window: 10 * time.Second, windows: map[uint32]time.Time{}, runtime: func(uint32) (bool, bool) { return false, true }}
	p.now = func() time.Time { return now }
	return p, &now
}

func req(h map[string]string) *Request { return &Request{Method: "GET", Path: "/", Headers: h} }

func TestForwardAllKeepsEverything(t *testing.T) {
	p, _ := newTestPolicy(false)
	if !p.allow(1, &Event{Request: req(nil)}, false) {
		t.Fatal("forward=all must keep untagged events")
	}
}

func TestTaggedOnlyDropsUntagged(t *testing.T) {
	p, _ := newTestPolicy(true)
	if p.allow(1, &Event{Request: req(map[string]string{"Host": "x"})}, true) {
		t.Fatal("untagged event with no window must be dropped")
	}
	if !p.allow(1, &Event{Request: req(map[string]string{"x-kubetape-req-id": "TC-1"})}, false) {
		t.Fatal("tagged event must pass (case-insensitive header)")
	}
	if p.allow(1, &Event{Request: req(map[string]string{"X-Kubetape-Req-Id": "  "})}, true) {
		t.Fatal("empty header value is not a tag")
	}
}

// A process that parsed a tagged inbound request keeps its downstream calls
// for the window, even though those calls complete before the parent does.
func TestTaggedOnlyKeepsCallsMadeWhileServingTagged(t *testing.T) {
	p, now := newTestPolicy(true)
	const server, other = 100, 200
	p.noteRequest(server, req(map[string]string{"X-Kubetape-Req-Id": "TC-9"}))
	down := &Event{Request: req(map[string]string{"Host": "orders"})}
	if !p.allow(server, down, true) {
		t.Fatal("downstream call from the serving process must be kept")
	}
	if p.allow(server, down, false) {
		t.Fatal("an untagged request RECEIVED by the hot process is another client's; must be dropped")
	}
	if p.allow(other, down, true) {
		t.Fatal("an unrelated process's untagged call must be dropped")
	}
	*now = now.Add(11 * time.Second)
	if p.allow(server, down, true) {
		t.Fatal("window must close after KUBETAPE_TAGGED_WINDOW")
	}
	// untagged requests never open a window
	p.noteRequest(other, req(map[string]string{"Host": "x"}))
	if p.allow(other, down, true) {
		t.Fatal("untagged request must not open a window")
	}
}

// x-request-id is on every internal request (generated as "req-…" by a shared
// library); only values carrying the chosen prefix are journey tags.
func TestPrefixedHeaderSpec(t *testing.T) {
	p, _ := newTestPolicy(true)
	if !p.allow(1, &Event{Request: req(map[string]string{"X-Request-Id": "KTX-00010"})}, false) {
		t.Fatal("prefixed request id must be a tag")
	}
	if p.allow(1, &Event{Request: req(map[string]string{"x-request-id": "req-8f3a9c"})}, false) {
		t.Fatal("generated request id must not be a tag")
	}
	if !p.allow(1, &Event{Request: req(map[string]string{"X-Kubetape-Req-Id": "anything"})}, false) {
		t.Fatal("header without a prefix rule accepts any value")
	}
}
