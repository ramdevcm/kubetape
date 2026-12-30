package main

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// A tiny "orders" service: POST /orders mints an id, GET /orders/{id} reads it
// back. Every run mints a different id, so replay only passes if chaining works.
func fakeOrders(nextID *int64, seenTag *string) http.Handler {
	items := map[string]string{}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		*seenTag = r.Header.Get("X-Kubetape-Req-Id")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == "POST" && r.URL.Path == "/orders":
			b, _ := io.ReadAll(r.Body)
			id := fmt.Sprintf("ord-%d", atomic.AddInt64(nextID, 1))
			items[id] = string(b)
			w.WriteHeader(201)
			fmt.Fprintf(w, `{"id":%q,"item":"widget","createdAt":"%s"}`, id, time.Now().Format(time.RFC3339))
		case r.Method == "GET" && strings.HasPrefix(r.URL.Path, "/orders/"):
			id := strings.TrimPrefix(r.URL.Path, "/orders/")
			if _, ok := items[id]; !ok {
				w.WriteHeader(404)
				fmt.Fprint(w, `{"error":"not found"}`)
				return
			}
			fmt.Fprintf(w, `{"id":%q,"item":"widget","status":"paid","updatedAt":"now"}`, id)
		default:
			w.WriteHeader(404)
		}
	})
}

func recordedJourney(id string) JourneyDetail {
	mk := func(seq int, method, path, reqBody string, status int, respBody string) JourneyStep {
		return JourneyStep{Seq: seq, Attribution: "header", Caller: "external/1.2.3.4", Service: "shop/orders",
			Event: &Event{Timestamp: fmt.Sprintf("2026-09-09T10:00:0%dZ", seq), Src: Endpoint{IP: "1.2.3.4"}, Dst: Endpoint{Namespace: "shop", Pod: "orders-1"},
				Request:  &Request{Method: method, Path: path, Body: reqBody, Headers: map[string]string{"Content-Type": "application/json", "Authorization": redactedMarker, "Host": "orders"}},
				Response: &Response{Status: status, Body: respBody}}}
	}
	d := JourneyDetail{}
	d.ID = id
	d.Steps = []JourneyStep{
		mk(1, "POST", "/orders", `{"item":"widget"}`, 201, `{"id":"ord-7","item":"widget","createdAt":"2026-09-09T10:00:01Z"}`),
		mk(2, "GET", "/orders/ord-7", "", 200, `{"id":"ord-7","item":"widget","status":"paid","updatedAt":"then"}`),
	}
	d.Services = []string{"external/1.2.3.4", "shop/orders"}
	return d
}

func TestReplayChainsIdsAndPasses(t *testing.T) {
	var next int64 = 41
	var tag string
	srv := httptest.NewServer(fakeOrders(&next, &tag))
	defer srv.Close()

	run := &ReplayRun{ID: "r1", Journey: "TC-1", Tag: "REPLAY-r1"}
	runReplay(context.Background(), run, recordedJourney("TC-1"), ReplayRequest{Target: srv.URL}, "X-Kubetape-Req-Id", srv.Client())

	if run.Status != "passed" || run.Passed != 2 || run.Failed != 0 {
		b, _ := json.MarshalIndent(run, "", " ")
		t.Fatalf("expected pass, got %s", b)
	}
	if run.Steps[1].Sent != "/orders/ord-42" {
		t.Fatalf("chaining failed: sent %q", run.Steps[1].Sent)
	}
	if len(run.Steps[1].Chained) != 1 || !strings.Contains(run.Steps[1].Chained[0], "ord-7 => ord-42") {
		t.Fatalf("chained = %v", run.Steps[1].Chained)
	}
	if tag != "REPLAY-r1" {
		t.Fatalf("replayed requests must carry the journey header, got %q", tag)
	}
}

func TestReplayReportsRealDifferences(t *testing.T) {
	var next int64 = 0
	var tag string
	h := fakeOrders(&next, &tag)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == "GET" { // regression: status flipped and a field vanished
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, `{"id":"ord-1","item":"gadget"}`)
			return
		}
		h.ServeHTTP(w, r)
	}))
	defer srv.Close()

	run := &ReplayRun{ID: "r2", Journey: "TC-1", Tag: "REPLAY-r2"}
	runReplay(context.Background(), run, recordedJourney("TC-1"), ReplayRequest{Target: srv.URL}, "X-Kubetape-Req-Id", srv.Client())
	if run.Status != "failed" || run.Passed != 1 || run.Failed != 1 {
		t.Fatalf("expected 1 pass 1 fail: %+v", run)
	}
	joined := strings.Join(run.Steps[1].Diffs, "\n")
	for _, want := range []string{`$.item: recorded "widget", live "gadget"`, "$.status: missing in live response"} {
		if !strings.Contains(joined, want) {
			t.Fatalf("missing diff %q in:\n%s", want, joined)
		}
	}
	if strings.Contains(joined, "updatedAt") || strings.Contains(joined, "$.id") {
		t.Fatalf("noise/chained values must not be reported:\n%s", joined)
	}
}

func TestReplayHeaderOverridesAndRedaction(t *testing.T) {
	var got http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		w.WriteHeader(201)
		fmt.Fprint(w, `{"id":"ord-7","item":"widget","createdAt":"x"}`)
	}))
	defer srv.Close()
	d := recordedJourney("TC-1")
	d.Steps = d.Steps[:1]
	run := &ReplayRun{ID: "r3", Journey: "TC-1", Tag: "REPLAY-r3"}
	runReplay(context.Background(), run, d, ReplayRequest{Target: srv.URL, Headers: map[string]string{"Authorization": "Bearer live-token"}}, "X-Kubetape-Req-Id", srv.Client())
	if got.Get("Authorization") != "Bearer live-token" {
		t.Fatalf("override not applied: %v", got)
	}
	if got.Get("Host") == "orders" {
		t.Fatal("recorded Host must not be replayed")
	}
	if got.Get("Content-Type") != "application/json" {
		t.Fatal("ordinary recorded headers must be replayed")
	}
}

func TestFindChainsIgnoresBoringValues(t *testing.T) {
	d := recordedJourney("TC-1")
	d.Steps[0].Event.Response.Body = `{"id":"ord-7","count":200,"ok":true}`
	d.Steps[1].Event.Request.Path = "/orders/ord-7?limit=200"
	chains := findChains(d.Steps)
	if len(chains[1]) != 1 || chains[1][0].jsonPath != "$.id" {
		t.Fatalf("only the id should chain, got %+v", chains[1])
	}
}

// A login-style flow: step 1 returns an access token, step 2 sends it as a
// bearer. Every run mints a new token, so the replay only passes if the chain
// reaches into the Authorization header.
func TestReplayChainsTokenIntoHeader(t *testing.T) {
	var issued string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/auth/token":
			issued = fmt.Sprintf("tok-%d", time.Now().UnixNano())
			fmt.Fprintf(w, `{"access_token":%q,"expires_in":900}`, issued)
		case "/me":
			if r.Header.Get("Authorization") != "Bearer "+issued {
				w.WriteHeader(401)
				fmt.Fprint(w, `{"error":"bad token"}`)
				return
			}
			fmt.Fprint(w, `{"id":"u1","name":"Ram"}`)
		}
	}))
	defer srv.Close()
	d := JourneyDetail{}
	d.ID = "TC-LOGIN"
	d.Steps = []JourneyStep{
		{Seq: 1, Attribution: "header", Caller: "external/1.2.3.4", Service: "shop/auth", Event: &Event{Timestamp: "2026-09-09T10:00:01Z",
			Request:  &Request{Method: "POST", Path: "/auth/token", Body: `{"otp":"1234"}`, Headers: map[string]string{"Content-Type": "application/json"}},
			Response: &Response{Status: 200, Body: `{"access_token":"tok-recorded","expires_in":900}`}}},
		{Seq: 2, Attribution: "header", Caller: "external/1.2.3.4", Service: "shop/user", Event: &Event{Timestamp: "2026-09-09T10:00:02Z",
			Request:  &Request{Method: "GET", Path: "/me", Headers: map[string]string{"Authorization": "Bearer tok-recorded"}},
			Response: &Response{Status: 200, Body: `{"id":"u1","name":"Ram"}`}}},
	}
	run := &ReplayRun{ID: "r4", Journey: "TC-LOGIN", Tag: "REPLAY-r4"}
	runReplay(context.Background(), run, d, ReplayRequest{Target: srv.URL}, "X-Kubetape-Req-Id", srv.Client())
	if run.Status != "passed" {
		b, _ := json.MarshalIndent(run, "", " ")
		t.Fatalf("token must chain into the Authorization header: %s", b)
	}
}
