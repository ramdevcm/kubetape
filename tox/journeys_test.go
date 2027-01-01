package main

import (
	"strings"
	"testing"
	"time"
)

var t0 = time.Date(2026, 9, 7, 10, 0, 0, 0, time.UTC)

func jev(id string, at time.Duration, dur float64, src, dst string, hdr map[string]string) *Event {
	mk := func(p string) Endpoint {
		return Endpoint{Namespace: "shop", Pod: p + "-7d9f8c6b5-abcde", IP: "10.0.0.1", Port: 8080}
	}
	e := &Event{ID: id, Timestamp: t0.Add(at).Format(time.RFC3339Nano), DurationMs: dur,
		Src: mk(src), Dst: mk(dst), Protocol: "http",
		Request:  &Request{Method: "POST", Path: "/" + dst, Headers: hdr},
		Response: &Response{Status: 200}}
	if src == "client" {
		e.Src = Endpoint{IP: "192.168.1.9", Port: 51000}
	}
	return e
}

func TestJourneyKey(t *testing.T) {
	names := []string{"X-Test-Id", "traceparent"}
	if k, h := journeyKey(jev("a", 0, 1, "client", "frontend", map[string]string{"x-test-id": " TC-1 "}), names); k != "TC-1" || h != "x-test-id" {
		t.Fatalf("got %q %q", k, h)
	}
	if k, _ := journeyKey(jev("a", 0, 1, "client", "frontend", map[string]string{"Traceparent": "00-4bf92f3577b34da6a3ce929d0e0e4736-00f067aa0ba902b7-01"}), names); k != "4bf92f3577b34da6a3ce929d0e0e4736" {
		t.Fatalf("traceparent key = %q", k)
	}
	if k, _ := journeyKey(jev("a", 0, 1, "client", "frontend", map[string]string{"X-Test-Id": "••• redacted"}), names); k != "" {
		t.Fatalf("redacted value must not key a journey, got %q", k)
	}
	if k, _ := journeyKey(jev("a", 0, 1, "client", "frontend", nil), names); k != "" {
		t.Fatalf("untagged got %q", k)
	}
}

// A three-hop journey where only the first two hops forward the header; the
// third (orders -> payments) is untagged and must be attributed by containment.
func buildJourney(t *testing.T) (*JourneyIndex, *Journey, []*Event) {
	idx := NewJourneyIndex([]string{"X-Test-Id"})
	tag := map[string]string{"X-Test-Id": "TC-9", "Host": "frontend.shop:8080"}
	steps := []*Event{
		jev("e1", 0, 120, "client", "frontend", tag),
		jev("e2", 10*time.Millisecond, 90, "frontend", "orders", tag),
		jev("e3", 20*time.Millisecond, 40, "orders", "payments", map[string]string{"Host": "payments"}), // untagged, inside e2
		jev("e4", 500*time.Millisecond, 5, "orders", "payments", nil),                                   // untagged, outside every window
		jev("e5", 15*time.Millisecond, 30, "frontend", "search", nil),                                   // untagged, frontend inside e1
		jev("e6", 25*time.Millisecond, 10, "payments", "ledger", nil),                                   // untagged, inside e3 which is itself contained
	}
	// deliver out of order to exercise the sort
	for _, i := range []int{1, 0, 3, 2, 4, 5} {
		if got := idx.Add(steps[i]); (steps[i].Request.Headers["X-Test-Id"] != "") != (got != "") {
			t.Fatalf("Add(%s) journey=%q", steps[i].ID, got)
		}
	}
	jn := idx.Get("TC-9")
	if jn == nil {
		t.Fatal("journey missing")
	}
	return idx, jn, steps
}

func TestAssembleContainment(t *testing.T) {
	idx, jn, _ := buildJourney(t)
	if len(jn.Steps) != 2 || jn.Steps[0].ID != "e1" || jn.Steps[1].ID != "e2" {
		t.Fatalf("tagged steps wrong: %+v", jn.Steps)
	}
	un := idx.Untagged(namespacesOf(jn), jn.First, jn.Last.Add(2*time.Second))
	d := assemble(jn, un)
	if d.Tagged != 2 || d.Contained != 3 || d.Unattributed != 0 {
		t.Fatalf("tagged=%d contained=%d unattributed=%d", d.Tagged, d.Contained, d.Unattributed)
	}
	if len(d.Steps) != 5 {
		t.Fatalf("steps=%d", len(d.Steps))
	}
	bySeq := map[string]JourneyStep{}
	for _, s := range d.Steps {
		bySeq[s.Event.ID] = s
	}
	if bySeq["e3"].Attribution != "containment" || bySeq["e3"].ParentSeq != bySeq["e2"].Seq {
		t.Fatalf("e3 should hang off e2: %+v", bySeq["e3"])
	}
	if bySeq["e5"].ParentSeq != bySeq["e1"].Seq {
		t.Fatalf("e5 should hang off e1: %+v", bySeq["e5"])
	}
	if bySeq["e6"].Attribution != "containment" || bySeq["e6"].ParentSeq != bySeq["e3"].Seq {
		t.Fatalf("e6 should chain under the contained e3: %+v", bySeq["e6"])
	}
	if _, ok := bySeq["e4"]; ok {
		t.Fatal("e4 is outside every window and must not be attributed")
	}
	want := []string{"external/192.168.1.9", "shop/frontend", "shop/orders", "shop/search", "shop/payments", "shop/ledger"} // first-seen order by step time
	if strings.Join(d.Services, ",") != strings.Join(want, ",") {
		t.Fatalf("services = %v", d.Services)
	}
	if d.SpanMs != 10 {
		t.Fatalf("span = %v", d.SpanMs)
	}
}

func TestAmbiguousContainment(t *testing.T) {
	idx := NewJourneyIndex([]string{"X-Test-Id"})
	tag := map[string]string{"X-Test-Id": "TC-2"}
	idx.Add(jev("a", 0, 100, "client", "orders", tag))
	idx.Add(jev("b", 5*time.Millisecond, 100, "client", "orders", tag)) // overlaps a
	idx.Add(jev("c", 20*time.Millisecond, 10, "orders", "payments", nil))
	jn := idx.Get("TC-2")
	d := assemble(jn, idx.Untagged(namespacesOf(jn), jn.First, jn.Last.Add(time.Second)))
	if d.Contained != 0 || d.Unattributed != 1 {
		t.Fatalf("ambiguous call must be reported, not guessed: %+v", d)
	}
}

func TestEntrySteps(t *testing.T) {
	idx, jn, _ := buildJourney(t)
	d := assemble(jn, idx.Untagged(namespacesOf(jn), jn.First, jn.Last.Add(2*time.Second)))
	// client-driven steps only: the hop the external client made
	es := entrySteps(d, "")
	if len(es) != 1 || es[0].Event.ID != "e1" {
		t.Fatalf("entry steps = %+v", es)
	}
	if n := len(entrySteps(d, "all")); n != len(d.Steps) {
		t.Fatalf("scope=all should keep every step, got %d of %d", n, len(d.Steps))
	}
}

func TestEviction(t *testing.T) {
	idx := NewJourneyIndex([]string{"X-Test-Id"})
	for i := 0; i < maxJourneys+10; i++ {
		idx.Add(jev("x", time.Duration(i)*time.Millisecond, 1, "client", "a", map[string]string{"X-Test-Id": "J" + strings.Repeat("0", i%3) + string(rune('a'+i%26)) + string(rune('a'+i/26))}))
	}
	if n := len(idx.All()); n > maxJourneys {
		t.Fatalf("journeys=%d > max", n)
	}
	if got := idx.All()[0].ID; !strings.HasPrefix(got, "J") {
		t.Fatalf("most recent first, got %q", got)
	}
}

// The agent captures an in-cluster hop twice: at the caller (src resolved) and
// at the callee (src unresolved). The journey must show it once.
func TestDedupMirrorCaptures(t *testing.T) {
	idx := NewJourneyIndex([]string{"X-Test-Id"})
	tag := map[string]string{"X-Test-Id": "TC-M"}
	idx.Add(jev("in", 0, 4, "client", "frontend", tag))
	idx.Add(jev("cli", 150*time.Microsecond, 3, "frontend", "orders", tag))  // caller side
	mirror := jev("srv", 180*time.Microsecond, 1, "frontend", "orders", tag) // callee side, src unresolved
	mirror.Src = Endpoint{}
	idx.Add(mirror)
	jn := idx.Get("TC-M")
	d := assemble(jn, nil)
	if len(d.Steps) != 2 {
		t.Fatalf("steps=%d, want 2 (mirror collapsed): %+v", len(d.Steps), d.Steps)
	}
	if d.Steps[1].Event.ID != "cli" || d.Steps[1].Caller != "shop/frontend" {
		t.Fatalf("kept the wrong side: %+v", d.Steps[1])
	}
	// two genuinely distinct calls to the same path are NOT collapsed
	idx.Add(jev("cli2", 60*time.Millisecond, 3, "frontend", "orders", tag))
	if d := assemble(idx.Get("TC-M"), nil); len(d.Steps) != 3 {
		t.Fatalf("distinct call collapsed: %d", len(d.Steps))
	}
}

// Parent references must survive the time-sort of the assembled steps: a
// contained call placed under a LATER tagged step, while an earlier untagged
// call sorts in between, used to point at the wrong step.
func TestParentSeqSurvivesSort(t *testing.T) {
	idx := NewJourneyIndex([]string{"X-Test-Id"})
	tag := map[string]string{"X-Test-Id": "TC-P"}
	idx.Add(jev("e1", 0, 100, "client", "a", tag))
	idx.Add(jev("e2", 200*time.Millisecond, 10, "client", "b", tag))
	idx.Add(jev("u1", 210*time.Millisecond, 5, "b", "c", nil)) // inside e2
	idx.Add(jev("u0", 5*time.Millisecond, 5, "a", "c", nil))   // inside e1, sorts between e1 and e2
	jn := idx.Get("TC-P")
	d := assemble(jn, idx.Untagged(namespacesOf(jn), jn.First, jn.Last.Add(time.Second)))
	by := map[string]JourneyStep{}
	for _, s := range d.Steps {
		by[s.Event.ID] = s
	}
	if by["u1"].ParentSeq != by["e2"].Seq || by["u0"].ParentSeq != by["e1"].Seq {
		t.Fatalf("parents wrong: u1->%d (e2=%d), u0->%d (e1=%d)", by["u1"].ParentSeq, by["e2"].Seq, by["u0"].ParentSeq, by["e1"].Seq)
	}
	if d.Steps[1].Event.ID != "u0" {
		t.Fatalf("expected u0 to sort second, got %s", d.Steps[1].Event.ID)
	}
}

func TestRecordedTarget(t *testing.T) {
	mk := func(h map[string]string) []JourneyStep {
		return []JourneyStep{{Attribution: "header", Event: &Event{Request: &Request{Method: "GET", Path: "/", Headers: h}}}}
	}
	if got := recordedTarget(mk(map[string]string{"Host": "alb.internal.example", "X-Forwarded-Proto": "https"})); got != "https://alb.internal.example" {
		t.Fatalf("got %q", got)
	}
	if got := recordedTarget(mk(map[string]string{"Host": "frontend.shop.svc.cluster.local:8080"})); got != "http://frontend.shop.svc.cluster.local:8080" {
		t.Fatalf("host:port defaults to http, got %q", got)
	}
	if got := recordedTarget(mk(map[string]string{"Host": "api.example.com"})); got != "https://api.example.com" {
		t.Fatalf("bare hostname defaults to https, got %q", got)
	}
	if got := recordedTarget(mk(map[string]string{"Accept": "*/*"})); got != "" {
		t.Fatalf("no host => empty, got %q", got)
	}
}

func TestJourneyKeyPrefixSpec(t *testing.T) {
	names := []string{"X-Kubetape-Req-Id", "x-request-id=KTX-"}
	if k, h := journeyKey(jev("a", 0, 1, "client", "frontend", map[string]string{"X-Request-Id": "KTX-00010"}), names); k != "KTX-00010" || h != "X-Request-Id" {
		t.Fatalf("prefixed request id must key the journey, got %q %q", k, h)
	}
	if k, _ := journeyKey(jev("a", 0, 1, "client", "frontend", map[string]string{"x-request-id": "req-8f3a9c"}), names); k != "" {
		t.Fatalf("generated request id must not key a journey, got %q", k)
	}
	// both headers present with the same id: one journey, keyed by the first spec
	if k, h := journeyKey(jev("a", 0, 1, "client", "frontend", map[string]string{"X-Kubetape-Req-Id": "KTX-1", "x-request-id": "KTX-1"}), names); k != "KTX-1" || h != "X-Kubetape-Req-Id" {
		t.Fatalf("got %q %q", k, h)
	}
}

// A call the agent linked by kernel thread id is attributed to the named step
// exactly, even where timing could not decide: here two tagged requests overlap
// on orders, and the call also starts after one of them ended.
func TestAssembleThreadAttribution(t *testing.T) {
	tag := map[string]string{"X-Test-Id": "TC-T", "Host": "orders"}
	mk := func() *Journey {
		return &Journey{ID: "TC-T", Header: "X-Test-Id", First: t0, Last: t0.Add(80 * time.Millisecond), Steps: []*Event{
			jev("a", 0, 50, "client", "orders", tag),
			jev("b", 10*time.Millisecond, 70, "client", "orders", tag),
		}}
	}
	// ambiguous by timing (inside both a and b) but linked to b by thread
	c := jev("c", 20*time.Millisecond, 10, "orders", "payments", nil)
	c.ViaThread = "b"
	// same overlap, no link: stays unattributed
	u := jev("u", 22*time.Millisecond, 5, "orders", "ledger", nil)
	d := assemble(mk(), []*Event{c, u})
	if d.Threaded != 1 || d.Contained != 0 || d.Unattributed != 1 {
		t.Fatalf("threaded=%d contained=%d unattributed=%d", d.Threaded, d.Contained, d.Unattributed)
	}
	by := map[string]JourneyStep{}
	for _, s := range d.Steps {
		by[s.Event.ID] = s
	}
	if by["c"].Attribution != "thread" || by["c"].ParentSeq != by["b"].Seq {
		t.Fatalf("c must hang off b by thread: %+v", by["c"])
	}
	if _, ok := by["u"]; ok {
		t.Fatal("u has no link and an ambiguous window: must stay unattributed")
	}

	// thread attribution does not depend on the timing window
	late := jev("late", 200*time.Millisecond, 10, "orders", "payments", nil)
	late.ViaThread = "a"
	d = assemble(mk(), []*Event{late})
	if d.Threaded != 1 || d.Steps[len(d.Steps)-1].Attribution != "thread" {
		t.Fatalf("late call should still be thread-attributed: %+v", d.Steps)
	}
}

// A link naming a request that is not in this journey (another journey's, or
// unknown) must not attach; the call falls back to timing containment.
func TestThreadLinkUnresolvedFallsBackToTiming(t *testing.T) {
	tag := map[string]string{"X-Test-Id": "TC-T", "Host": "orders"}
	jn := &Journey{ID: "TC-T", Header: "X-Test-Id", First: t0, Last: t0, Steps: []*Event{
		jev("a", 0, 50, "client", "orders", tag),
	}}
	c := jev("c", 10*time.Millisecond, 10, "orders", "payments", nil)
	c.ViaThread = "someone-elses-request"
	d := assemble(jn, []*Event{c})
	if d.Threaded != 0 || d.Contained != 1 {
		t.Fatalf("threaded=%d contained=%d", d.Threaded, d.Contained)
	}
	for _, s := range d.Steps {
		if s.Event.ID == "c" && s.Attribution != "containment" {
			t.Fatalf("fallback attribution = %q", s.Attribution)
		}
	}
}

// The linked request may be the callee-side mirror that dedup removed; the
// surviving capture of the same hop stands in as the parent.
func TestThreadParentSurvivesMirrorDedup(t *testing.T) {
	tag := map[string]string{"X-Test-Id": "TC-T", "Host": "orders"}
	client := jev("client-side", 0, 50, "frontend", "orders", tag)
	server := jev("server-side", time.Millisecond, 48, "frontend", "orders", tag)
	server.Src = Endpoint{} // callee-side capture: caller unresolved
	jn := &Journey{ID: "TC-T", Header: "X-Test-Id", First: t0, Last: t0, Steps: []*Event{client, server}}
	c := jev("c", 20*time.Millisecond, 10, "orders", "payments", nil)
	c.ViaThread = "server-side"
	d := assemble(jn, []*Event{c})
	if d.Threaded != 1 {
		t.Fatalf("threaded=%d", d.Threaded)
	}
	by := map[string]JourneyStep{}
	for _, s := range d.Steps {
		by[s.Event.ID] = s
	}
	if _, ok := by["server-side"]; ok {
		t.Fatal("mirror should have been dropped")
	}
	if by["c"].ParentSeq != by["client-side"].Seq {
		t.Fatalf("parent should be the surviving capture: %+v", by["c"])
	}
}

// buildOverlap makes n journeys in flight at once. Each carries a tagged
// client -> a and a -> b; b drops the header, so its b -> c call is untagged.
// Every b -> c call sits inside every journey's a -> b window.
func buildOverlap(n int) ([]*Journey, []*Event) {
	var js []*Journey
	var calls []*Event
	for i := 0; i < n; i++ {
		id := "J" + itoaT(i)
		tag := map[string]string{"X-Test-Id": id, "Host": "b"}
		start := time.Duration(i) * time.Millisecond
		js = append(js, &Journey{ID: id, Header: "X-Test-Id", First: t0.Add(start), Last: t0.Add(start + 200*time.Millisecond), Steps: []*Event{
			jev("in-"+id, start, 210, "client", "a", map[string]string{"X-Test-Id": id, "Host": "a"}),
			jev("ab-"+id, start+time.Millisecond, 200, "a", "b", tag),
		}})
		calls = append(calls, jev("bc-"+id, 60*time.Millisecond+time.Duration(i)*100*time.Microsecond, 20, "b", "c", nil))
	}
	return js, calls
}

// itoaT names the i-th overlapping journey: A, B, C ... (i < 26).
func itoaT(i int) string { return string(rune('A' + i)) }

// SRE case 5: 20 overlapping journeys, b drops the header. Looking only at its
// own steps, each journey saw exactly one a -> b window and claimed every b -> c
// call, so calls landed in the wrong journey. With every journey in view the
// calls are ambiguous: no journey may place one.
func TestContainmentNeverCrossesJourneys(t *testing.T) {
	js, calls := buildOverlap(20)
	for _, jn := range js {
		d := assembleWith(jn, calls, js)
		if d.Contained != 0 {
			t.Fatalf("%s placed %d calls by timing while 19 other journeys overlap", jn.ID, d.Contained)
		}
		for _, s := range d.Steps {
			if s.Attribution == "containment" {
				t.Fatalf("%s: step %s attributed by containment", jn.ID, s.Event.ID)
			}
		}
		if d.Unattributed != 20 {
			t.Fatalf("%s: unattributed=%d, want 20 (counted, never guessed)", jn.ID, d.Unattributed)
		}
	}
	// the old behaviour (own steps only) is the bug being guarded against
	if d := assemble(js[0], calls); d.Contained == 0 {
		t.Fatal("test is vacuous: without other journeys the calls should have been placed")
	}
}

// When exactly one journey's window fits, the call is that journey's: placed
// there, and not in the others (nor counted against them).
func TestContainmentSingleOwnerAcrossJourneys(t *testing.T) {
	tag := func(id string) map[string]string { return map[string]string{"X-Test-Id": id, "Host": "b"} }
	ji := &Journey{ID: "I", Header: "X-Test-Id", First: t0, Last: t0.Add(20 * time.Millisecond), Steps: []*Event{
		jev("ab-I", 0, 20, "a", "b", tag("I")),
	}}
	jj := &Journey{ID: "J", Header: "X-Test-Id", First: t0.Add(100 * time.Millisecond), Last: t0.Add(300 * time.Millisecond), Steps: []*Event{
		jev("ab-J", 100*time.Millisecond, 200, "a", "b", tag("J")),
	}}
	call := jev("bc", 150*time.Millisecond, 20, "b", "c", nil)
	all := []*Journey{ji, jj}
	if d := assembleWith(jj, []*Event{call}, all); d.Contained != 1 || d.Unattributed != 0 {
		t.Fatalf("owner J: contained=%d unattributed=%d", d.Contained, d.Unattributed)
	}
	if d := assembleWith(ji, []*Event{call}, all); d.Contained != 0 || d.Unattributed != 0 || len(d.Steps) != 1 {
		t.Fatalf("non-owner I must neither place nor count it: %+v", d)
	}
}

// Thread links stay exact and come first, whatever overlaps.
func TestThreadLinkBeatsCrossJourneyOverlap(t *testing.T) {
	js, calls := buildOverlap(20)
	calls[3].ViaThread = "ab-J" + itoaT(3)
	d := assembleWith(js[3], calls, js)
	if d.Threaded != 1 || d.Contained != 0 {
		t.Fatalf("threaded=%d contained=%d", d.Threaded, d.Contained)
	}
}

// CI run 2, single-node kind: every hop was captured on the caller (dst named by
// Service) and on the callee (dst named by pod). Both resolve their source.
func TestDedupServiceVersusPodCapture(t *testing.T) {
	ns := "go-fwd"
	ep := func(pod string) Endpoint { return Endpoint{Namespace: ns, Pod: pod, IP: "10.244.0.5", Port: 8080} }
	mk := func(id string, at time.Duration, src, dst string) *Event {
		return &Event{ID: id, Journey: "go-1", Timestamp: t0.Add(at).Format(time.RFC3339Nano), DurationMs: 3,
			Src: ep(src), Dst: ep(dst), Protocol: "http",
			Request:  &Request{Method: "POST", Path: "/work", Headers: map[string]string{"X-Test-Id": "go-1"}},
			Response: &Response{Status: 200}}
	}
	const podA, podB = "svc-a-5d775bf984-rrjlx", "svc-b-7c9d8b6f4-2xk9p"
	steps := []*Event{
		mk("a-svc", 0, "client", "svc-a"),
		mk("a-pod", 120*time.Microsecond, "client", podA),
		mk("b-svc", time.Millisecond, "svc-a", "svc-b"),
		mk("b-pod", time.Millisecond+90*time.Microsecond, "svc-a", podB),
	}
	jn := &Journey{ID: "go-1", Header: "X-Test-Id", First: t0, Last: t0.Add(2 * time.Millisecond), Steps: steps}
	d := assemble(jn, nil)
	if len(d.Steps) != 2 {
		t.Fatalf("steps=%d, want 2 (one per hop): %+v", len(d.Steps), d.Steps)
	}
	if d.Steps[0].Event.ID != "a-pod" || d.Steps[1].Event.ID != "b-pod" {
		t.Fatalf("the pod-level capture must survive, got %s and %s", d.Steps[0].Event.ID, d.Steps[1].Event.ID)
	}

	// listed in the other order, same outcome
	jn2 := &Journey{ID: "go-1", Steps: []*Event{steps[1], steps[0]}, First: t0, Last: t0}
	if d := assemble(jn2, nil); len(d.Steps) != 1 || d.Steps[0].Event.ID != "a-pod" {
		t.Fatalf("order must not matter: %+v", d.Steps)
	}

	// two real calls are kept: a different path, another status, or another journey
	other := mk("x", 120*time.Microsecond, "client", podA)
	other.Request.Path = "/other"
	if sameHop(steps[0], other) {
		t.Fatal("different path is a different call")
	}
	other = mk("x", 120*time.Microsecond, "client", podA)
	other.Response.Status = 500
	if sameHop(steps[0], other) {
		t.Fatal("different status is a different call")
	}
	other = mk("x", 120*time.Microsecond, "client", podA)
	other.Journey = "go-2"
	if sameHop(steps[0], other) {
		t.Fatal("different journey is a different call")
	}
	other = mk("x", 120*time.Microsecond, "someone-else", podA)
	if sameHop(steps[0], other) {
		t.Fatal("different caller is a different call")
	}
	// two pods of one service are two calls, not a Service/pod pair
	if sameHop(mk("p1", 0, "client", podA), mk("p2", 0, "client", "svc-a-5d775bf984-zzzzz")) {
		t.Fatal("two pod-level captures are two calls")
	}
}
