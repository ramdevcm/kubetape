package main

// journeys.go — groups captured calls into journeys by a request header.
//
// A tester (or a client, or a loadgen) stamps every request with a header such
// as X-Test-Id. Every hop that carries that value, on any pod in any captured
// namespace, is a step of the same journey. Downstream calls that a service
// makes WITHOUT forwarding the header are attributed by containment: an
// untagged call leaving pod P whose whole window sits inside exactly one tagged
// inbound request on P is attached to that request, and labelled as such.
//
// Config: KUBETAPE_JOURNEY_HEADERS — csv of header names, first match wins.
// Default "X-Test-Id". "traceparent" is special-cased to its trace-id.

import (
	"os"
	"sort"
	"strings"
	"sync"
	"time"
)

const (
	defaultJourneyHeaders = "X-Test-Id"
	maxJourneys           = 500
	maxJourneySteps       = 5000
	untaggedRingSize      = 4000
	containSlack          = 5 * time.Millisecond
	maxJourneyKeyLen      = 128
)

// journeyHeaderNames returns the configured header specs. Each entry is "name"
// or "name=prefix"; with a prefix the header is a journey key only when its
// value starts with it (see headerPrefix). Names are returned as written so the
// UI can show them; the prefix is applied by journeyKey.
func journeyHeaderNames() []string {
	raw := os.Getenv("KUBETAPE_JOURNEY_HEADERS")
	if strings.TrimSpace(raw) == "" {
		raw = defaultJourneyHeaders
	}
	var out []string
	for _, p := range strings.Split(raw, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// splitSpec separates "name=prefix" into its parts.
func splitSpec(spec string) (name, prefix string) {
	name, prefix, _ = strings.Cut(spec, "=")
	return strings.TrimSpace(name), strings.TrimSpace(prefix)
}

// journeyKey returns the journey id carried by e's request and the header it
// came from, or "" when the request is untagged.
func journeyKey(e *Event, names []string) (key, header string) {
	if e == nil || e.Request == nil || len(e.Request.Headers) == 0 {
		return "", ""
	}
	for _, spec := range names {
		want, prefix := splitSpec(spec)
		for k, v := range e.Request.Headers {
			if !strings.EqualFold(k, want) {
				continue
			}
			v = strings.TrimSpace(v)
			if prefix != "" && !strings.HasPrefix(v, prefix) {
				continue // a value without the chosen prefix is platform noise, not a tag
			}
			if strings.EqualFold(want, "traceparent") {
				// 00-<32 hex trace id>-<16 hex span id>-<flags>
				if parts := strings.Split(v, "-"); len(parts) >= 3 {
					v = parts[1]
				}
			}
			if v == "" || strings.Contains(v, "redacted") {
				continue
			}
			if len(v) > maxJourneyKeyLen {
				v = v[:maxJourneyKeyLen]
			}
			return v, k
		}
	}
	return "", ""
}

func eventTime(e *Event) time.Time {
	t, err := time.Parse(time.RFC3339Nano, e.Timestamp)
	if err != nil {
		return time.Time{}
	}
	return t
}

// Journey is one header value and every tagged step seen for it.
type Journey struct {
	ID     string
	Header string
	Steps  []*Event // ascending by timestamp
	First  time.Time
	Last   time.Time
}

// JourneyIndex is the in-memory index of journeys plus a ring of recent
// untagged events used for containment attribution.
type JourneyIndex struct {
	mu       sync.RWMutex
	names    []string
	byID     map[string]*Journey
	untagged []*Event
	unext    int
	ucount   int
}

func NewJourneyIndex(names []string) *JourneyIndex {
	return &JourneyIndex{
		names:    names,
		byID:     make(map[string]*Journey),
		untagged: make([]*Event, untaggedRingSize),
	}
}

// Every method tolerates a nil index (server constructed without journeys).
func (j *JourneyIndex) Headers() []string {
	if j == nil {
		return nil
	}
	return j.names
}

// Add indexes e. Returns the journey id when e is tagged.
func (j *JourneyIndex) Add(e *Event) string {
	if j == nil {
		return ""
	}
	key, hdr := journeyKey(e, j.names)
	ts := eventTime(e)
	j.mu.Lock()
	defer j.mu.Unlock()
	if key == "" {
		j.untagged[j.unext] = e
		j.unext = (j.unext + 1) % untaggedRingSize
		if j.ucount < untaggedRingSize {
			j.ucount++
		}
		return ""
	}
	jn := j.byID[key]
	if jn == nil {
		if len(j.byID) >= maxJourneys {
			j.evictOldestLocked()
		}
		jn = &Journey{ID: key, Header: hdr, First: ts, Last: ts}
		j.byID[key] = jn
	}
	if len(jn.Steps) >= maxJourneySteps {
		return key
	}
	jn.Steps = append(jn.Steps, e)
	// Agents on different nodes may deliver out of order: keep ascending.
	for i := len(jn.Steps) - 1; i > 0 && eventTime(jn.Steps[i]).Before(eventTime(jn.Steps[i-1])); i-- {
		jn.Steps[i], jn.Steps[i-1] = jn.Steps[i-1], jn.Steps[i]
	}
	if ts.Before(jn.First) || jn.First.IsZero() {
		jn.First = ts
	}
	if ts.After(jn.Last) {
		jn.Last = ts
	}
	return key
}

func (j *JourneyIndex) evictOldestLocked() {
	var oldest *Journey
	for _, jn := range j.byID {
		if oldest == nil || jn.Last.Before(oldest.Last) {
			oldest = jn
		}
	}
	if oldest != nil {
		delete(j.byID, oldest.ID)
	}
}

// Get returns a copy of the journey's step slice, or nil.
func (j *JourneyIndex) Get(id string) *Journey {
	if j == nil {
		return nil
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	jn := j.byID[id]
	if jn == nil {
		return nil
	}
	cp := *jn
	cp.Steps = append([]*Event(nil), jn.Steps...)
	return &cp
}

// Untagged returns recent untagged events made from any of the namespaces and
// whose timestamp falls within [from-slack, to+slack].
func (j *JourneyIndex) Untagged(namespaces map[string]struct{}, from, to time.Time) []*Event {
	if j == nil {
		return nil
	}
	j.mu.RLock()
	defer j.mu.RUnlock()
	var out []*Event
	for i := 0; i < j.ucount; i++ {
		e := j.untagged[i]
		if e == nil {
			continue
		}
		if _, ok := namespaces[e.Src.Namespace]; !ok {
			continue
		}
		t := eventTime(e)
		if t.Before(from.Add(-containSlack)) || t.After(to.Add(containSlack)) {
			continue
		}
		out = append(out, e)
	}
	return out
}

// All returns every journey, most recently active first.
func (j *JourneyIndex) All() []*Journey {
	if j == nil {
		return nil
	}
	j.mu.RLock()
	out := make([]*Journey, 0, len(j.byID))
	for _, jn := range j.byID {
		cp := *jn
		cp.Steps = append([]*Event(nil), jn.Steps...)
		out = append(out, &cp)
	}
	j.mu.RUnlock()
	sort.Slice(out, func(a, b int) bool { return out[a].Last.After(out[b].Last) })
	return out
}
