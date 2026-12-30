package main

import (
	"bytes"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
)

const maxIngestBytes = 1 << 20 // 1 MiB per event, well above 2x64KB bodies

type server struct {
	store    *Store
	bcast    *Broadcaster
	ch       *CHSink       // optional ClickHouse persistence; nil when disabled
	flows    *flowRing     // recent TCP connection flows (packet engine)
	journeys *JourneyIndex // header-correlated journeys
	replays  *replayStore  // replay runs (in memory)
}

func (s *server) routes(mux *http.ServeMux, uiHandler http.Handler) {
	mux.HandleFunc("POST /ingest", s.handleIngest)
	mux.HandleFunc("POST /ingest/flow", s.handleIngestFlow)
	mux.HandleFunc("GET /api/flows", s.handleFlows)
	mux.HandleFunc("GET /api/entries", s.handleEntries)
	mux.HandleFunc("GET /api/entries/{id}", s.handleEntry)
	mux.HandleFunc("GET /api/stats", s.handleStats)
	mux.HandleFunc("GET /api/map", s.handleMap)
	mux.HandleFunc("GET /api/journeys", s.handleJourneys)
	mux.HandleFunc("GET /api/journeys/{id}", s.handleJourney)
	mux.HandleFunc("GET /api/journeys/{id}/export", s.handleJourneyExport)
	mux.HandleFunc("POST /api/journeys/{id}/replay", s.handleReplayStart)
	mux.HandleFunc("GET /api/journeys/{id}/replays", s.handleReplayList)
	mux.HandleFunc("GET /api/replays/{run}", s.handleReplayGet)
	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /api/ws", s.bcast.ServeWS)
	mux.Handle("/", uiHandler)
}

// POST /ingest — agent posts one event (a JSON object) or a batch (a JSON array
// of events). 202 on accept.
func (s *server) handleIngest(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxIngestBytes))
	if err != nil {
		http.Error(w, "read error", http.StatusBadRequest)
		return
	}
	var events []Event
	if t := bytes.TrimLeft(body, " \t\r\n"); len(t) > 0 && t[0] == '[' {
		if err := json.Unmarshal(body, &events); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
	} else {
		var e Event
		if err := json.Unmarshal(body, &e); err != nil {
			http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
			return
		}
		events = []Event{e}
	}
	for i := range events {
		s.ingestEvent(&events[i])
	}
	w.WriteHeader(http.StatusAccepted)
}

// ingestEvent normalizes, stores, persists and broadcasts one event.
func (s *server) ingestEvent(e *Event) {
	if e.ID == "" {
		e.ID = uuid.NewString()
	}
	if e.Timestamp == "" {
		e.Timestamp = time.Now().UTC().Format(time.RFC3339)
	}
	if e.Protocol == "" {
		e.Protocol = "http"
	}

	e.Journey = s.journeys.Add(e) // "" when the request carries no journey header
	s.store.Add(e)
	s.ch.Enqueue(e) // best-effort persistence; no-op when disabled

	// Re-marshal so WS clients get the normalized event (id/timestamp filled).
	msg, err := json.Marshal(e)
	if err != nil {
		log.Printf("marshal event %s: %v", e.ID, err)
	} else {
		s.bcast.Broadcast(msg)
	}
}

// GET /api/entries — { "entries": [...] }, newest first, max 500.
func (s *server) handleEntries(w http.ResponseWriter, r *http.Request) {
	q, hasQuery := parseEventQuery(r)
	// Serve from ClickHouse when the client asked for a time range or filters
	// (history beyond the live ring); otherwise the fast in-memory ring.
	if hasQuery && s.ch != nil {
		events, err := s.ch.QueryEvents(r.Context(), q)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		writeJSON(w, map[string]any{"entries": events, "source": "clickhouse"})
		return
	}
	writeJSON(w, map[string]any{"entries": s.store.Entries(ringSize), "source": "live"})
}

// parseEventQuery reads filter params from the request. Returns hasQuery=false
// when no filtering param is present (caller then uses the live ring).
func parseEventQuery(r *http.Request) (EventQuery, bool) {
	v := r.URL.Query()
	q := EventQuery{
		Method:    v.Get("method"),
		Path:      v.Get("path"),
		Namespace: v.Get("ns"),
		Src:       v.Get("src"),
		Dst:       v.Get("dst"),
	}
	has := q.Method != "" || q.Path != "" || q.Namespace != "" || q.Src != "" || q.Dst != ""

	if s := v.Get("status"); s != "" {
		if n, err := strconv.Atoi(s); err == nil {
			q.Status = n
			has = true
		}
	}
	// since: RFC3339 absolute, or relative like "15m","1h","24h","7d".
	if s := v.Get("since"); s != "" {
		if t, ok := parseTimeParam(s); ok {
			q.Since = t
			has = true
		}
	}
	if u := v.Get("until"); u != "" {
		if t, ok := parseTimeParam(u); ok {
			q.Until = t
			has = true
		}
	}
	if l := v.Get("limit"); l != "" {
		if n, err := strconv.Atoi(l); err == nil {
			q.Limit = n
		}
	}
	return q, has
}

// parseTimeParam accepts an RFC3339 timestamp or a relative "-Nd/h/m/s" (or
// bare "Nh") offset from now, returning the absolute time.
func parseTimeParam(s string) (time.Time, bool) {
	if t, err := time.Parse(time.RFC3339, s); err == nil {
		return t, true
	}
	s = strings.TrimPrefix(s, "-")
	if len(s) < 2 {
		return time.Time{}, false
	}
	unit := s[len(s)-1]
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil {
		return time.Time{}, false
	}
	var d time.Duration
	switch unit {
	case 's':
		d = time.Duration(n) * time.Second
	case 'm':
		d = time.Duration(n) * time.Minute
	case 'h':
		d = time.Duration(n) * time.Hour
	case 'd':
		d = time.Duration(n) * 24 * time.Hour
	default:
		return time.Time{}, false
	}
	return time.Now().Add(-d), true
}

// GET /api/entries/{id} — single event or 404.
func (s *server) handleEntry(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	e := s.store.Get(id)
	if e == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, e)
}

// GET /api/stats — { "count": 0, "nodes": 0, "rps": 0.0 }.
func (s *server) handleStats(w http.ResponseWriter, r *http.Request) {
	count, nodes, rps := s.store.Stats()
	writeJSON(w, map[string]any{"count": count, "nodes": nodes, "rps": rps})
}

// GET /healthz — 200 "ok".
func (s *server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	io.WriteString(w, "ok")
}

func writeJSON(w http.ResponseWriter, v any) {
	w.Header().Set("Content-Type", "application/json")
	if err := json.NewEncoder(w).Encode(v); err != nil {
		log.Printf("write json: %v", err)
	}
}
