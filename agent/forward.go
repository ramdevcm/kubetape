package main

// forward.go — decides which captured events leave the node.
//
// Every event an agent forwards crosses to the hub, usually in another AZ, and
// is billed as inter-AZ transfer. KUBETAPE_FORWARD=tagged keeps that to what a
// journey needs: requests carrying a journey header, plus the calls a process
// makes while it is serving one (the hub attributes those by timing). Nothing
// else leaves the node. KUBETAPE_FORWARD=all is the old behaviour.
//
// Because an event is emitted when its RESPONSE completes, a downstream call
// finishes before the tagged inbound request that caused it. So the window is
// opened when the tagged REQUEST is parsed, not when its event is emitted.

import (
	"os"
	"strings"
	"sync"
	"time"
)

const defaultTaggedWindow = 10 * time.Second

// headerSpec is one entry of KUBETAPE_JOURNEY_HEADERS: "name" or "name=prefix".
// With a prefix, the header only counts as a journey tag when its value starts
// with it. That lets a header the platform stamps on EVERY request (e.g. x-request-id,
// which a shared library generates as "req-…" and forwards hop to hop) act as
// a tag only for the ids a tester chose, e.g. "x-request-id: KTX-00010".
type headerSpec struct {
	name   string
	prefix string
}

func parseHeaderSpecs(raw string) []headerSpec {
	var out []headerSpec
	for _, part := range strings.Split(raw, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		name, prefix, _ := strings.Cut(part, "=")
		out = append(out, headerSpec{name: strings.TrimSpace(name), prefix: strings.TrimSpace(prefix)})
	}
	return out
}

type forwardPolicy struct {
	taggedOnly bool
	names      []headerSpec  // journey header specs, names matched case-insensitively
	window     time.Duration // how long after a tagged request a process's calls are kept
	now        func() time.Time

	mu      sync.Mutex
	windows map[uint32]time.Time // tgid -> window expiry
	threads map[threadKey]*threadState
	procs   map[uint32]*threadState // tgid -> every inbound request in flight in the process

	// runtime reports whether tgid runs a Go binary and whether that is known.
	// The thread link is only trusted for a process known not to be Go.
	runtime func(tgid uint32) (isGo, known bool)
}

// threadKey is one kernel thread (pid+tid) of a process.
type threadKey struct{ tgid, tid uint32 }

// threadState tracks the inbound requests a thread (or, in procs, a whole
// process) has read and not yet answered. The thread link is used only for a
// 1:1 thread-per-request process (a Java servlet container on platform threads,
// classic Python or Ruby workers) and only while the process has exactly one
// request in flight, tagged, read by this thread. Go and other M:N runtimes
// (goroutines, Loom virtual threads) move requests between OS threads, so a TID
// that read one request can later write another request's call: never linked.
type threadState struct {
	inflight int
	parent   string // event id of the tagged request, valid while inflight == 1
	exp      time.Time
}

func newForwardPolicy() *forwardPolicy {
	p := &forwardPolicy{
		taggedOnly: strings.EqualFold(strings.TrimSpace(os.Getenv("KUBETAPE_FORWARD")), "tagged"),
		window:     defaultTaggedWindow,
		now:        time.Now,
		windows:    map[uint32]time.Time{},
		threads:    map[threadKey]*threadState{},
		procs:      map[uint32]*threadState{},
	}
	p.runtime = newRuntimeCache(detectGo).lookup
	raw := os.Getenv("KUBETAPE_JOURNEY_HEADERS")
	if strings.TrimSpace(raw) == "" {
		raw = "X-Test-Id"
	}
	p.names = parseHeaderSpecs(raw)
	if w := os.Getenv("KUBETAPE_TAGGED_WINDOW"); w != "" {
		if d, err := time.ParseDuration(w); err == nil && d > 0 {
			p.window = d
		}
	}
	return p
}

func (p *forwardPolicy) tagged(req *Request) bool {
	if req == nil {
		return false
	}
	for k, v := range req.Headers {
		v = strings.TrimSpace(v)
		for _, want := range p.names {
			if strings.EqualFold(k, want.name) && v != "" && strings.HasPrefix(v, want.prefix) {
				return true
			}
		}
	}
	return false
}

// noteRequest is called as soon as a request is parsed on a connection owned
// by tgid. A tagged request opens (or extends) that process's window.
func (p *forwardPolicy) noteRequest(tgid uint32, req *Request) {
	if !p.taggedOnly || !p.tagged(req) {
		return
	}
	exp := p.now().Add(p.window)
	p.mu.Lock()
	p.windows[tgid] = exp
	if len(p.windows) > 4096 { // bounded: drop expired entries
		now := p.now()
		for k, t := range p.windows {
			if t.Before(now) {
				delete(p.windows, k)
			}
		}
	}
	p.mu.Unlock()
}

// allow reports whether a completed event from tgid should be forwarded.
// outbound is true when this process was the CLIENT of the exchange. The window
// only ever admits outbound calls: an untagged request the process RECEIVES
// while busy with a tagged one belongs to some other client, not to the journey,
// and a service under steady tagged load would otherwise leak all its traffic.
func (p *forwardPolicy) allow(tgid uint32, ev *Event, outbound bool) bool {
	if !p.taggedOnly {
		return true
	}
	if p.tagged(ev.Request) {
		return true
	}
	if outbound && ev.ViaThread != "" {
		return true // exact thread link: keep regardless of the timing window
	}
	if !outbound {
		return false
	}
	p.mu.Lock()
	exp, ok := p.windows[tgid]
	p.mu.Unlock()
	return ok && p.now().Before(exp)
}

// beginServe records that thread (tgid, tid) just read an inbound request with
// event id id. tagged says whether it carries a journey header. A request that
// arrives while the thread still has one in flight makes the thread ambiguous.
func (p *forwardPolicy) beginServe(tgid, tid uint32, tagged bool, id string) {
	if tid == 0 {
		return
	}
	now := p.now()
	k := threadKey{tgid, tid}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.threads == nil {
		p.threads = map[threadKey]*threadState{}
	}
	if p.procs == nil {
		p.procs = map[uint32]*threadState{}
	}
	ps := p.procs[tgid]
	if ps == nil || now.After(ps.exp) {
		ps = &threadState{}
		p.procs[tgid] = ps
	}
	ps.inflight++
	ps.exp = now.Add(p.window)
	st := p.threads[k]
	if st == nil || now.After(st.exp) { // a missed response must not poison the thread forever
		st = &threadState{}
		p.threads[k] = st
	}
	st.inflight++
	st.exp = now.Add(p.window)
	if st.inflight == 1 && tagged {
		st.parent = id
	} else {
		st.parent = ""
	}
	if len(p.threads) > 4096 {
		for key, t := range p.threads {
			if now.After(t.exp) {
				delete(p.threads, key)
			}
		}
	}
	if len(p.procs) > 4096 {
		for key, t := range p.procs {
			if now.After(t.exp) {
				delete(p.procs, key)
			}
		}
	}
}

// endServe records that the inbound request the thread read has been answered.
func (p *forwardPolicy) endServe(tgid, tid uint32) {
	k := threadKey{tgid, tid}
	p.mu.Lock()
	defer p.mu.Unlock()
	if ps := p.procs[tgid]; ps != nil {
		if ps.inflight--; ps.inflight <= 0 {
			delete(p.procs, tgid)
		}
	}
	st := p.threads[k]
	if st == nil {
		return
	}
	st.inflight--
	if st.inflight <= 0 {
		delete(p.threads, k)
		return
	}
	st.parent = ""
}

// via returns the event id of the tagged inbound request thread (tgid, tid) is
// serving alone, or "" when the link is not provably safe. It needs all of:
// the process is known not to be a Go binary; it has exactly one inbound
// request in flight (tagged or not, on any thread); and that request was read
// by this very thread. Anything less falls back to timing on the hub.
func (p *forwardPolicy) via(tgid, tid uint32) string {
	if p.runtime == nil {
		return ""
	}
	if isGo, known := p.runtime(tgid); !known || isGo {
		return ""
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	ps := p.procs[tgid]
	if ps == nil || ps.inflight != 1 || now.After(ps.exp) {
		return ""
	}
	st := p.threads[threadKey{tgid, tid}]
	if st == nil || st.inflight != 1 || st.parent == "" || now.After(st.exp) {
		return ""
	}
	return st.parent
}
