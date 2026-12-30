package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// runReplay executes the journey against req.Target and fills run in place.
// journeyHeader is the header the hub correlates on; every replayed request
// carries it with run.Tag so the replay is recorded as its own journey.
func runReplay(ctx context.Context, run *ReplayRun, d JourneyDetail, req ReplayRequest, journeyHeader string, client *http.Client) {
	steps := entrySteps(d, req.Scope)
	chains := findChains(steps)
	minted := map[int]map[string]bool{} // step -> json paths it mints
	for _, links := range chains {
		for _, l := range links {
			if minted[l.src] == nil {
				minted[l.src] = map[string]bool{}
			}
			minted[l.src][l.jsonPath] = true
		}
	}
	subs := map[string]string{} // recorded value -> live value
	liveLeaves := map[int]map[string]string{}

	run.Status = "running"
	for i, st := range steps {
		res := replayStep(ctx, i, st, chains[i], minted[i], subs, liveLeaves, req, journeyHeader, run.Tag, client)
		run.Steps = append(run.Steps, res)
		if res.Pass {
			run.Passed++
		} else {
			run.Failed++
		}
		if ctx.Err() != nil {
			break
		}
	}
	run.EndedAt = time.Now().UTC().Format(time.RFC3339Nano)
	if run.Failed == 0 {
		run.Status = "passed"
	} else {
		run.Status = "failed"
	}
}

func replayStep(ctx context.Context, i int, st JourneyStep, links []chainLink, minted map[string]bool, subs map[string]string,
	liveLeaves map[int]map[string]string, req ReplayRequest, journeyHeader, tag string, client *http.Client) StepResult {
	ev := st.Event
	r := ev.Request
	res := StepResult{Seq: st.Seq, Method: r.Method, Path: r.Path}
	if ev.Response != nil {
		res.StatusRecorded = ev.Response.Status
	}

	// resolve chained values: the recorded value at the source step's json path
	// is replaced with whatever the live source response returned there.
	for _, l := range links {
		live, ok := liveLeaves[l.src][l.jsonPath]
		if !ok || live == l.recorded {
			continue
		}
		subs[l.recorded] = live
		res.Chained = append(res.Chained, l.recorded+" => "+live)
	}
	path, body := r.Path, r.Body
	for from, to := range subs {
		path = strings.ReplaceAll(path, from, to)
		body = strings.ReplaceAll(body, from, to)
	}
	res.Sent = path

	var bodyBytes []byte
	if r.BodyEncoding == "base64" {
		bodyBytes, _ = base64.StdEncoding.DecodeString(body)
	} else {
		bodyBytes = []byte(body)
	}
	target := strings.TrimRight(req.Target, "/")
	hreq, err := http.NewRequestWithContext(ctx, r.Method, target+path, bytes.NewReader(bodyBytes))
	if err != nil {
		res.Error = "build request: " + err.Error()
		return res
	}
	for k, v := range r.Headers {
		if hopByHop[strings.ToLower(k)] || v == redactedMarker {
			continue // redacted at capture: only an override can supply it
		}
		for from, to := range subs { // chained values travel in headers too (bearer tokens)
			v = strings.ReplaceAll(v, from, to)
		}
		hreq.Header.Set(k, v)
	}
	for k, v := range req.Headers {
		if v == "" {
			hreq.Header.Del(k)
		} else {
			hreq.Header.Set(k, v)
		}
	}
	if journeyHeader != "" {
		hreq.Header.Set(journeyHeader, tag)
	}

	start := time.Now()
	resp, err := client.Do(hreq)
	res.LatencyMs = float64(time.Since(start)) / float64(time.Millisecond)
	if err != nil {
		res.Error = err.Error()
		return res
	}
	defer resp.Body.Close()
	live, _ := io.ReadAll(io.LimitReader(resp.Body, maxReplayBody+1))
	if len(live) > maxReplayBody {
		live = live[:maxReplayBody]
	}
	res.StatusGot = resp.StatusCode
	res.Body = string(live)
	liveLeaves[i] = flattenJSON(live)

	if ev.Response == nil {
		res.Pass = resp.StatusCode < 500
		return res
	}
	if resp.StatusCode != ev.Response.Status {
		res.Diffs = append(res.Diffs, fmt.Sprintf("status: recorded %d, live %d", ev.Response.Status, resp.StatusCode))
	}
	recorded := []byte(ev.Response.Body)
	if ev.Response.BodyEncoding == "base64" {
		recorded, _ = base64.StdEncoding.DecodeString(ev.Response.Body)
	}
	if !ev.Response.BodyTruncated {
		res.Diffs = append(res.Diffs, compareBodies(recorded, live, subs, minted)...)
	}
	res.Pass = len(res.Diffs) == 0
	return res
}
