package main

// journeys_view.go — turns an indexed Journey into the API shapes: a summary
// for the list, and a detail with ordered steps + containment attribution.

import (
	"net"
	"sort"
	"strings"
	"time"
)

type JourneySummary struct {
	ID       string   `json:"id"`
	Header   string   `json:"header"`
	Steps    int      `json:"steps"`
	Errors   int      `json:"errors"`
	Services []string `json:"services"` // workload ids in first-seen order
	FirstTs  string   `json:"firstTs"`
	LastTs   string   `json:"lastTs"`
	SpanMs   float64  `json:"spanMs"`
}

type JourneyStep struct {
	Seq         int     `json:"seq"`
	OffsetMs    float64 `json:"offsetMs"`
	Caller      string  `json:"caller"`      // src workload id (ns/name or ip)
	Service     string  `json:"service"`     // dst workload id
	Attribution string  `json:"attribution"` // "header" | "thread" | "containment"
	ParentSeq   int     `json:"parentSeq,omitempty"`
	Event       *Event  `json:"event"`
}

type JourneyDetail struct {
	JourneySummary
	// ReplayTarget is where the client-driven steps were originally sent, from
	// the recorded Host and X-Forwarded-Proto headers: the default replay target.
	ReplayTarget string        `json:"replayTarget,omitempty"`
	Tagged       int           `json:"tagged"`
	Contained    int           `json:"contained"`
	Threaded     int           `json:"threaded"`     // untagged calls linked exactly by kernel thread id
	Unattributed int           `json:"unattributed"` // untagged calls that overlapped >1 step
	Steps        []JourneyStep `json:"steps"`
}

func workloadID(ep Endpoint) string {
	id, _, _ := endpointID(ep)
	return id
}

func summarize(jn *Journey) JourneySummary {
	steps := dedupHops(jn.Steps) // idempotent; the list view calls this on raw steps
	s := JourneySummary{ID: jn.ID, Header: jn.Header, Steps: len(steps)}
	seen := map[string]struct{}{}
	for _, e := range steps {
		if e.Response != nil && e.Response.Status >= 500 {
			s.Errors++
		}
		for _, ep := range []Endpoint{e.Src, e.Dst} {
			id := workloadID(ep)
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				s.Services = append(s.Services, id)
			}
		}
	}
	if !jn.First.IsZero() {
		s.FirstTs = jn.First.UTC().Format(time.RFC3339Nano)
		s.LastTs = jn.Last.UTC().Format(time.RFC3339Nano)
		s.SpanMs = float64(jn.Last.Sub(jn.First)) / float64(time.Millisecond)
	}
	return s
}

// window is [start, end] of one request/response exchange.
func window(e *Event) (time.Time, time.Time) {
	t := eventTime(e)
	return t, t.Add(time.Duration(e.DurationMs * float64(time.Millisecond)))
}

// dedupMirror is the window within which the same hop, captured once on the
// client pod and once on the server pod, is treated as one call.
const dedupMirror = 50 * time.Millisecond

// maxContainDepth bounds how deep a chain of untagged calls is followed.
const maxContainDepth = 8

// dedupHops collapses mirror captures of one hop. The agent sees an in-cluster
// call twice: on the caller's write (src resolved) and on the callee's read
// (src often unresolved). Keep the capture with the resolved source; drop its
// mirror when it has the same destination pod, method, path and status within
// dedupMirror. Input must be ascending by time; output preserves order.
func dedupHops(steps []*Event) []*Event {
	out := make([]*Event, 0, len(steps))
	gone := map[*Event]bool{} // dropped as a mirror, or already folded into an earlier step
	for i, a := range steps {
		if gone[a] {
			continue
		}
		ta := eventTime(a)
		for j := i + 1; j < len(steps); j++ {
			b := steps[j]
			if eventTime(b).Sub(ta) > dedupMirror {
				break
			}
			if gone[b] || !sameHop(a, b) {
				continue
			}
			// mirror found: keep the side that names its caller, or the pod-level side
			gone[b] = true // b is either dropped or becomes the survivor; its own turn is done
			if preferSecond(a, b) {
				a = b
			}
		}
		out = append(out, a)
	}
	return out
}

// serviceAndPod reports whether one name is a Service and the other a pod
// behind it (pod names extend the workload name: svc-a, svc-a-5d775bf984-x7k2p).
func serviceAndPod(x, y string) bool {
	if len(x) > len(y) {
		x, y = y, x
	}
	return x != y && strings.HasPrefix(y, x+"-")
}

// preferSecond picks the survivor of a mirror pair: the side that names its
// caller, else the pod-level side (the longer name) over the Service name.
func preferSecond(a, b *Event) bool {
	if unresolvedSrc(a) != unresolvedSrc(b) {
		return unresolvedSrc(a)
	}
	return len(b.Dst.Pod) > len(a.Dst.Pod)
}

func unresolvedSrc(e *Event) bool { return e.Src.Pod == "" && e.Src.IP == "" }

// sameHop is true only for the two captures of one call. There are two shapes:
//   - caller-side and callee-side where exactly one side has the unresolved
//     source the callee-side capture produces;
//   - both sides name the same caller but the destination differs in level: the
//     caller-side capture names the Service (Host header fallback), the
//     callee-side one names the pod behind it.
//
// Two captures that both name their caller and the same destination are two
// calls, however close in time.
func sameHop(a, b *Event) bool {
	if workloadID(a.Dst) != workloadID(b.Dst) || a.Dst.Pod == "" || b.Dst.Pod == "" {
		return false
	}
	if a.Journey != b.Journey {
		return false
	}
	if unresolvedSrc(a) == unresolvedSrc(b) {
		if unresolvedSrc(a) || workloadID(a.Src) != workloadID(b.Src) || !serviceAndPod(a.Dst.Pod, b.Dst.Pod) {
			return false
		}
	}
	ra, rb := a.Request, b.Request
	if ra == nil || rb == nil || ra.Method != rb.Method || ra.Path != rb.Path {
		return false
	}
	sa, sb := 0, 0
	if a.Response != nil {
		sa = a.Response.Status
	}
	if b.Response != nil {
		sb = b.Response.Status
	}
	return sa == sb
}

// assemble builds the detail: tagged steps in order, then untagged calls from
// the same pods attributed to the single tagged step that contains them.
func assemble(jn *Journey, untagged []*Event) JourneyDetail {
	return assembleWith(jn, untagged, nil)
}

// assembleWith is assemble with the other journeys' steps in view. Containment
// is a timing guess, and a guess is only safe if nothing else could explain the
// call: with overlapping requests, request j's downstream call can sit inside
// journey i's only window on that workload. So every tagged inbound step of
// every journey served by the calling workload counts as a candidate parent.
// More than one candidate, across journeys, leaves the call unattributed; a
// single candidate that belongs to another journey is not this journey's call.
// others may include jn itself (skipped by id).
func assembleWith(jn *Journey, untagged []*Event, others []*Journey) JourneyDetail {
	byID := make(map[string]*Event, len(jn.Steps))
	for _, e := range jn.Steps { // before mirror removal: a link may name the dropped side
		if e.ID != "" {
			byID[e.ID] = e
		}
	}
	dd := *jn
	dd.Steps = dedupHops(jn.Steps)
	jn = &dd
	sort.SliceStable(untagged, func(a, b int) bool { return eventTime(untagged[a]).Before(eventTime(untagged[b])) })
	untagged = dedupHops(untagged)
	served := servedElsewhere(jn.ID, untagged, others)
	d := JourneyDetail{JourneySummary: summarize(jn)}
	type placed struct {
		e      *Event
		attr   string
		parent *Event // the step this call was attributed to (containment only)
	}
	var all []placed
	for _, e := range jn.Steps {
		all = append(all, placed{e: e, attr: "header"})
	}
	d.Tagged = len(jn.Steps)

	// Exact attribution first: an untagged call the agent saw written by the
	// kernel thread that was serving one of this journey's tagged requests (and
	// nothing else) names that request. No timing is involved. A call whose link
	// does not resolve to a step here falls through to containment below.
	var rest []*Event
	for _, u := range untagged {
		if parent := resolveThreadParent(u, byID, jn.Steps); parent != nil {
			all = append(all, placed{e: u, attr: "thread", parent: parent})
			d.Threaded++
			continue
		}
		rest = append(rest, u)
	}
	untagged = rest

	// Attribute untagged calls to the single placed step (tagged, or already
	// contained) whose window contains them on the calling workload. Passes
	// repeat so a call made while serving a contained call chains under it.
	pending := append([]*Event(nil), untagged...)
	for pass := 0; pass < maxContainDepth && len(pending) > 0; pass++ {
		var next []*Event
		progressed := false
		for _, u := range pending {
			us, ue := window(u)
			match := -1
			// other journeys' steps this call also fits inside (see assembleWith)
			foreign := 0
			for _, s := range served {
				if workloadID(s.Dst) != workloadID(u.Src) {
					continue
				}
				ss, se := window(s)
				if us.Before(ss.Add(-containSlack)) || ue.After(se.Add(containSlack)) {
					continue
				}
				foreign++
			}
			for i, s := range all {
				// only inbound steps served BY the workload that made the call.
				// Workload, not pod: the server-side capture of an inbound call
				// often carries the Service name (Host header fallback) where the
				// client-side capture of the outbound call carries the real pod.
				if workloadID(s.e.Dst) != workloadID(u.Src) {
					continue
				}
				ss, se := window(s.e)
				if us.Before(ss.Add(-containSlack)) || ue.After(se.Add(containSlack)) {
					continue
				}
				if match >= 0 {
					match = -2 // ambiguous
					break
				}
				match = i
			}
			if foreign > 0 && match != -1 {
				match = -2 // fits this journey and another: ambiguous
			} else if foreign > 1 {
				match = -2
			}
			switch {
			case foreign > 0 && match == -1:
				// the only window that fits is another journey's: not our call
			case match >= 0:
				all = append(all, placed{e: u, attr: "containment", parent: all[match].e})
				d.Contained++
				progressed = true
			case match == -2:
				d.Unattributed++
			default:
				next = append(next, u) // no parent yet; a later pass may place one
			}
		}
		pending = next
		if !progressed {
			break
		}
	}

	// Ascending by time; on equal timestamps (history is stored at microsecond
	// precision) the longer exchange is the enclosing one, so it sorts first.
	sort.SliceStable(all, func(a, b int) bool {
		ta, tb := eventTime(all[a].e), eventTime(all[b].e)
		if ta.Equal(tb) {
			return all[a].e.DurationMs > all[b].e.DurationMs
		}
		return ta.Before(tb)
	})
	seqOf := map[*Event]int{}
	for i, p := range all {
		seqOf[p.e] = i + 1
	}
	for i, p := range all {
		st := JourneyStep{
			Seq: i + 1, Event: p.e, Attribution: p.attr,
			Caller: workloadID(p.e.Src), Service: workloadID(p.e.Dst),
		}
		if !jn.First.IsZero() {
			st.OffsetMs = float64(eventTime(p.e).Sub(jn.First)) / float64(time.Millisecond)
		}
		if p.parent != nil {
			st.ParentSeq = seqOf[p.parent]
		}
		d.Steps = append(d.Steps, st)
	}
	// containment steps add services too
	seen := map[string]struct{}{}
	for _, s := range d.Services {
		seen[s] = struct{}{}
	}
	for _, st := range d.Steps {
		for _, id := range []string{st.Caller, st.Service} {
			if _, ok := seen[id]; !ok {
				seen[id] = struct{}{}
				d.Services = append(d.Services, id)
			}
		}
	}
	d.JourneySummary.Steps = len(d.Steps)
	d.ReplayTarget = recordedTarget(entrySteps(d, ""))
	return d
}

// servedElsewhere returns the tagged inbound steps of the other journeys that
// were served by a workload that made one of the untagged calls, one capture
// per hop. Bounded by workload: nothing else can be a candidate parent.
func servedElsewhere(self string, untagged []*Event, others []*Journey) []*Event {
	if len(others) == 0 || len(untagged) == 0 {
		return nil
	}
	callers := map[string]struct{}{}
	for _, u := range untagged {
		callers[workloadID(u.Src)] = struct{}{}
	}
	var out []*Event
	for _, o := range others {
		if o == nil || o.ID == self {
			continue
		}
		var mine []*Event
		for _, e := range o.Steps {
			if _, ok := callers[workloadID(e.Dst)]; ok {
				mine = append(mine, e)
			}
		}
		sort.SliceStable(mine, func(a, b int) bool { return eventTime(mine[a]).Before(eventTime(mine[b])) })
		out = append(out, dedupHops(mine)...) // per journey: mirrors of one hop are one step
	}
	return out
}

// resolveThreadParent returns the kept step that u's thread link points at, or
// nil when u carries no link or the linked request is not in this journey. When
// the linked capture was removed as the mirror of another, the surviving
// capture of the same hop stands in for it.
func resolveThreadParent(u *Event, byID map[string]*Event, kept []*Event) *Event {
	if u == nil || u.ViaThread == "" {
		return nil
	}
	p := byID[u.ViaThread]
	if p == nil {
		return nil
	}
	for _, k := range kept {
		if k == p {
			return p
		}
	}
	for _, k := range kept {
		if sameHop(p, k) && absDur(eventTime(p).Sub(eventTime(k))) <= dedupMirror {
			return k
		}
	}
	return nil
}

func absDur(d time.Duration) time.Duration {
	if d < 0 {
		return -d
	}
	return d
}

// recordedTarget rebuilds scheme://host from the first client-driven step's
// request headers. Scheme comes from X-Forwarded-Proto when a load balancer set
// it, else https for a bare hostname and http for host:port or an IP.
func recordedTarget(steps []JourneyStep) string {
	for _, st := range steps {
		if st.Event == nil || st.Event.Request == nil {
			continue
		}
		host, proto := "", ""
		for k, v := range st.Event.Request.Headers {
			switch strings.ToLower(k) {
			case "host":
				host = strings.TrimSpace(v)
			case "x-forwarded-proto":
				proto = strings.ToLower(strings.TrimSpace(v))
			}
		}
		if host == "" {
			continue
		}
		if proto != "http" && proto != "https" {
			if strings.Contains(host, ":") || net.ParseIP(host) != nil {
				proto = "http"
			} else {
				proto = "https"
			}
		}
		return proto + "://" + host
	}
	return ""
}

// namespacesOf returns the namespaces that served a tagged step. Candidate
// untagged calls are drawn from these namespaces by time window; which step
// (if any) they belong to is decided in assemble, so chains through untagged
// services are not cut off at the first hop.
func namespacesOf(jn *Journey) map[string]struct{} {
	m := map[string]struct{}{}
	for _, e := range jn.Steps {
		if e.Dst.Namespace != "" {
			m[e.Dst.Namespace] = struct{}{}
		}
	}
	return m
}
