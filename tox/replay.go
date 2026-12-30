package main

// replay.go — replays a recorded journey against a target host from the hub.
//
// The client-driven steps (see entrySteps) are re-sent in recorded order. Values
// a later step reused from an earlier response (an id minted by a POST, read
// back by the GET after it) are chained: the live value replaces the recorded
// one. Each live response is compared with the recording: status, then body as
// JSON with a small noise list, else bytes. Every replayed request carries the
// journey header set to the run id, so the agents record the replay as a new
// journey and the two can be compared hop by hop.

import (
	"bytes"
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

type ReplayRequest struct {
	Target  string            `json:"target"`            // scheme://host[:port], no path
	Scope   string            `json:"scope,omitempty"`   // "" = client-driven steps, "all" = every hop
	Headers map[string]string `json:"headers,omitempty"` // overrides, e.g. a live Authorization
	Timeout string            `json:"timeout,omitempty"` // per request, default 15s
	Tag     string            `json:"tag,omitempty"`     // journey id stamped on replayed requests; default REPLAY-<run>
}

type StepResult struct {
	Seq            int      `json:"seq"`
	Method         string   `json:"method"`
	Path           string   `json:"path"`
	Sent           string   `json:"sentPath"` // after chaining
	StatusRecorded int      `json:"statusRecorded"`
	StatusGot      int      `json:"statusGot"`
	LatencyMs      float64  `json:"latencyMs"`
	Pass           bool     `json:"pass"`
	Diffs          []string `json:"diffs,omitempty"`
	Error          string   `json:"error,omitempty"`
	Chained        []string `json:"chained,omitempty"` // recorded=>live substitutions applied
	Body           string   `json:"body,omitempty"`    // live response body (capped)
}

type ReplayRun struct {
	ID        string       `json:"id"`
	Journey   string       `json:"journey"`
	Target    string       `json:"target"`
	Tag       string       `json:"tag"`
	StartedAt string       `json:"startedAt"`
	EndedAt   string       `json:"endedAt,omitempty"`
	Status    string       `json:"status"` // running | passed | failed
	Passed    int          `json:"passed"`
	Failed    int          `json:"failed"`
	Steps     []StepResult `json:"steps"`
}

// ---------- chaining ----------

// chainLink: the value at jsonPath of step src's recorded response reappears in
// a later step's request and must be replaced with the live value.
type chainLink struct {
	src      int // index into steps
	jsonPath string
	recorded string
}

var boringValue = regexp.MustCompile(`^(true|false|null|\d{1,3}|ok|success)$`)

// flattenJSON returns path -> scalar string for every leaf in a JSON document.
func flattenJSON(b []byte) map[string]string {
	var v any
	if json.Unmarshal(b, &v) != nil {
		return nil
	}
	out := map[string]string{}
	var walk func(p string, x any)
	walk = func(p string, x any) {
		switch t := x.(type) {
		case map[string]any:
			for k, c := range t {
				walk(p+"."+k, c)
			}
		case []any:
			for i, c := range t {
				walk(fmt.Sprintf("%s[%d]", p, i), c)
			}
		case string:
			out[p] = t
		case float64:
			out[p] = json.Number(fmt.Sprintf("%v", t)).String()
		}
	}
	walk("$", v)
	return out
}

// findChains locates, for every step, response values that a LATER step's
// request path or body contains verbatim. Only "identifier-like" values (4+
// chars, not a boring literal) qualify, so a status code never becomes a chain.
func findChains(steps []JourneyStep) map[int][]chainLink {
	chains := map[int][]chainLink{}
	for i, s := range steps {
		if s.Event.Response == nil || s.Event.Response.BodyEncoding == "base64" {
			continue
		}
		leaves := flattenJSON([]byte(s.Event.Response.Body))
		// deterministic order so the same value chains from the same path each run
		paths := make([]string, 0, len(leaves))
		for p := range leaves {
			paths = append(paths, p)
		}
		sort.Strings(paths)
		for _, p := range paths {
			val := leaves[p]
			if len(val) < 4 || boringValue.MatchString(val) {
				continue
			}
			for j := i + 1; j < len(steps); j++ {
				r := steps[j].Event.Request
				if r == nil {
					continue
				}
				if strings.Contains(r.Path, val) || strings.Contains(r.Body, val) || headerContains(r.Headers, val) {
					chains[j] = append(chains[j], chainLink{src: i, jsonPath: p, recorded: val})
				}
			}
		}
	}
	return chains
}

// headerContains reports whether any request header value carries val: a login
// response's access token reappears in every later Authorization header.
func headerContains(h map[string]string, val string) bool {
	for _, v := range h {
		if strings.Contains(v, val) {
			return true
		}
	}
	return false
}

// ---------- comparison ----------

var noisyKey = regexp.MustCompile(`(?i)(^|[._])(created|updated|modified|deleted|expires?|issued)?(_?at|time(stamp)?|date|ts|nonce|etag|trace[_-]?id|request[_-]?id|span[_-]?id)$`)

// compareBodies diffs recorded vs live. JSON is compared structurally with
// noisy keys and chained values excused; anything else is a byte comparison.
// minted is the set of JSON paths in THIS response whose values a later step
// consumed: the service invents them per run, so a different value is expected.
func compareBodies(recorded, live []byte, subs map[string]string, minted map[string]bool) []string {
	var rv, lv any
	if json.Unmarshal(recorded, &rv) == nil && json.Unmarshal(live, &lv) == nil {
		var diffs []string
		diffJSON("$", rv, lv, subs, minted, &diffs)
		return diffs
	}
	if bytes.Equal(bytes.TrimSpace(recorded), bytes.TrimSpace(live)) {
		return nil
	}
	return []string{fmt.Sprintf("body differs (%d bytes recorded, %d live)", len(recorded), len(live))}
}

func diffJSON(p string, a, b any, subs map[string]string, minted map[string]bool, diffs *[]string) {
	if len(*diffs) >= 50 {
		return
	}
	switch at := a.(type) {
	case map[string]any:
		bt, ok := b.(map[string]any)
		if !ok {
			*diffs = append(*diffs, p+": type changed")
			return
		}
		for k, av := range at {
			if noisyKey.MatchString(k) {
				continue
			}
			bv, ok := bt[k]
			if !ok {
				*diffs = append(*diffs, p+"."+k+": missing in live response")
				continue
			}
			diffJSON(p+"."+k, av, bv, subs, minted, diffs)
		}
		for k := range bt {
			if _, ok := at[k]; !ok && !noisyKey.MatchString(k) {
				*diffs = append(*diffs, p+"."+k+": new in live response")
			}
		}
	case []any:
		bt, ok := b.([]any)
		if !ok {
			*diffs = append(*diffs, p+": type changed")
			return
		}
		if len(at) != len(bt) {
			*diffs = append(*diffs, fmt.Sprintf("%s: %d items recorded, %d live", p, len(at), len(bt)))
			return
		}
		for i := range at {
			diffJSON(fmt.Sprintf("%s[%d]", p, i), at[i], bt[i], subs, minted, diffs)
		}
	default:
		as, bs := fmt.Sprintf("%v", a), fmt.Sprintf("%v", b)
		if as == bs {
			return
		}
		if live, chained := subs[as]; chained && live == bs {
			return // the id changed because we chained it: expected
		}
		if minted[p] {
			return // this step mints the value; a later step consumes whatever it is
		}
		if noisyKey.MatchString(p[strings.LastIndex(p, ".")+1:]) {
			return
		}
		*diffs = append(*diffs, fmt.Sprintf("%s: recorded %q, live %q", p, trunc(as, 60), trunc(bs, 60)))
	}
}

func trunc(s string, n int) string {
	if len(s) > n {
		return s[:n] + "…"
	}
	return s
}

// hopByHop headers are never replayed; the client sets its own.
var hopByHop = map[string]bool{"host": true, "content-length": true, "connection": true, "transfer-encoding": true,
	"accept-encoding": true, "keep-alive": true, "x-forwarded-for": true, "x-forwarded-proto": true, "x-forwarded-port": true,
	"x-amzn-trace-id": true, "x-request-id": true}

const redactedMarker = "••• redacted"
const maxReplayBody = 64 * 1024
