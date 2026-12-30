package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func newTestServer() (*httptest.Server, *server) {
	s := &server{store: NewStore(), bcast: NewBroadcaster()}
	mux := http.NewServeMux()
	s.routes(mux, http.NotFoundHandler())
	return httptest.NewServer(mux), s
}

const sampleEvent = `{"id":"e1","timestamp":"2026-07-15T00:00:00Z","node":"n1",
"src":{"ip":"10.0.0.1","port":123,"pod":"a","namespace":"ns"},
"dst":{"ip":"10.0.0.2","port":80,"pod":"b","namespace":"ns"},
"protocol":"http",
"request":{"method":"GET","path":"/x","headers":{"K":"V"},"body":"","bodyTruncated":false},
"response":{"status":200,"headers":{},"body":"ok","bodyTruncated":false},
"durationMs":1.5}`

func TestEndpoints(t *testing.T) {
	ts, _ := newTestServer()
	defer ts.Close()

	// healthz
	res, err := http.Get(ts.URL + "/healthz")
	if err != nil || res.StatusCode != 200 {
		t.Fatalf("healthz: %v %v", err, res)
	}

	// ws connect before ingest
	wsURL := "ws" + strings.TrimPrefix(ts.URL, "http") + "/api/ws"
	conn, _, err := websocket.DefaultDialer.Dial(wsURL, nil)
	if err != nil {
		t.Fatalf("ws dial: %v", err)
	}
	defer conn.Close()

	// ingest
	res, err = http.Post(ts.URL+"/ingest", "application/json", strings.NewReader(sampleEvent))
	if err != nil || res.StatusCode != http.StatusAccepted {
		t.Fatalf("ingest: %v status=%d", err, res.StatusCode)
	}

	// ws should receive the event
	conn.SetReadDeadline(time.Now().Add(3 * time.Second))
	var got Event
	if err := conn.ReadJSON(&got); err != nil {
		t.Fatalf("ws read: %v", err)
	}
	if got.ID != "e1" || got.Request.Method != "GET" {
		t.Fatalf("ws event mismatch: %+v", got)
	}

	// entries list
	res, _ = http.Get(ts.URL + "/api/entries")
	var list struct {
		Entries []Event `json:"entries"`
	}
	if err := json.NewDecoder(res.Body).Decode(&list); err != nil {
		t.Fatalf("entries decode: %v", err)
	}
	if len(list.Entries) != 1 || list.Entries[0].ID != "e1" {
		t.Fatalf("entries: %+v", list)
	}

	// single entry
	res, _ = http.Get(ts.URL + "/api/entries/e1")
	if res.StatusCode != 200 {
		t.Fatalf("entry e1: %d", res.StatusCode)
	}
	res, _ = http.Get(ts.URL + "/api/entries/nope")
	if res.StatusCode != 404 {
		t.Fatalf("entry nope: want 404 got %d", res.StatusCode)
	}

	// stats
	res, _ = http.Get(ts.URL + "/api/stats")
	var st struct {
		Count int     `json:"count"`
		Nodes int     `json:"nodes"`
		RPS   float64 `json:"rps"`
	}
	if err := json.NewDecoder(res.Body).Decode(&st); err != nil {
		t.Fatalf("stats decode: %v", err)
	}
	if st.Count != 1 || st.Nodes != 1 || st.RPS <= 0 {
		t.Fatalf("stats: %+v", st)
	}
}

func TestRingEviction(t *testing.T) {
	st := NewStore()
	for i := 0; i < ringSize+10; i++ {
		st.Add(&Event{ID: fmt.Sprintf("id-%d", i), Node: "n"})
	}
	entries := st.Entries(ringSize)
	if len(entries) != ringSize {
		t.Fatalf("len=%d want %d", len(entries), ringSize)
	}
	if entries[0].ID != fmt.Sprintf("id-%d", ringSize+9) {
		t.Fatalf("newest first broken: %s", entries[0].ID)
	}
	if st.Get("id-0") != nil {
		t.Fatal("evicted entry still retrievable")
	}
	if st.Get(entries[0].ID) == nil {
		t.Fatal("newest entry not retrievable")
	}
}

// The agent batches events into one POST as a JSON array; the single-object
// form (older agents, one-event batches) keeps working.
func TestIngestBatchArray(t *testing.T) {
	ts, s := newTestServer()
	defer ts.Close()

	batch := "[" + sampleEvent + "," + strings.Replace(sampleEvent, `"id":"e1"`, `"id":"e2"`, 1) + "]"
	res, err := http.Post(ts.URL+"/ingest", "application/json", strings.NewReader(batch))
	if err != nil || res.StatusCode != http.StatusAccepted {
		t.Fatalf("batch ingest: %v status=%d", err, res.StatusCode)
	}
	if n := len(s.store.Entries(10)); n != 2 {
		t.Fatalf("want 2 stored events after a 2-event batch, got %d", n)
	}

	res, err = http.Post(ts.URL+"/ingest", "application/json", strings.NewReader("[not json"))
	if err != nil || res.StatusCode != http.StatusBadRequest {
		t.Fatalf("malformed batch must be 400, got %v %v", err, res)
	}
}
