package main

import (
	"encoding/json"
	"io"
	"net/http"
	"sync"
)

// readJSON decodes a bounded request body into v.
func readJSON(r *http.Request, v any) error {
	body, err := io.ReadAll(io.LimitReader(r.Body, maxIngestBytes))
	if err != nil {
		return err
	}
	return json.Unmarshal(body, v)
}

// ConnFlow is a per-connection TCP flow posted by the agent's packet engine:
// the handshake timeline (SYN/SYN-ACK/ACK/DATA/FIN), handshake RTT, byte
// counts. Mirrors the agent's ConnFlow. This is the OSI L3/L4 view, distinct
// from the L7 Event stream.
type ConnFlow struct {
	Node          string       `json:"node"`
	Src           Endpoint     `json:"src"`
	Dst           Endpoint     `json:"dst"`
	State         string       `json:"state"`
	HandshakeMs   float64      `json:"handshakeMs"`
	AcceptMs      float64      `json:"acceptMs"`
	Complete      bool         `json:"complete"`
	Packets       int          `json:"packets"`
	BytesCliToSrv uint32       `json:"bytesClientToServer"`
	BytesSrvToCli uint32       `json:"bytesServerToClient"`
	Timeline      []PhaseEntry `json:"timeline"`
	At            string       `json:"at"`
}

// PhaseEntry is one labelled step in a connection's handshake/OSI timeline.
type PhaseEntry struct {
	Label     string `json:"label"`
	TS        uint64 `json:"ts"`
	OffsetNs  uint64 `json:"offsetNs"`
	Direction string `json:"direction"`
	Bytes     uint32 `json:"bytes"`
}

// flowRing is a small thread-safe ring of the most recent flows for the live
// UI. Historical flows go to ClickHouse (chFlows).
type flowRing struct {
	mu  sync.RWMutex
	buf []ConnFlow
	max int
}

func newFlowRing(max int) *flowRing {
	if max <= 0 {
		max = 500
	}
	return &flowRing{max: max}
}

func (r *flowRing) add(f ConnFlow) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf = append(r.buf, f)
	if len(r.buf) > r.max {
		r.buf = r.buf[len(r.buf)-r.max:]
	}
}

// list returns up to n flows, newest first.
func (r *flowRing) list(n int) []ConnFlow {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if n <= 0 || n > len(r.buf) {
		n = len(r.buf)
	}
	out := make([]ConnFlow, 0, n)
	for i := len(r.buf) - 1; i >= 0 && len(out) < n; i-- {
		out = append(out, r.buf[i])
	}
	return out
}

// handleIngestFlow accepts a ConnFlow from the agent's packet engine.
func (s *server) handleIngestFlow(w http.ResponseWriter, r *http.Request) {
	var f ConnFlow
	if err := readJSON(r, &f); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	s.flows.add(f) // live ring keeps all states (incl. ESTABLISHED) for the live view
	// Persist ONLY completed connections (CLOSED/RST) to ClickHouse: they carry
	// the full timeline + RTT + final byte counts. Skipping ESTABLISHED roughly
	// halves the flow row count on a high-churn fleet (8.8M rows observed).
	if f.State == "CLOSED" || f.State == "RST" {
		s.ch.EnqueueFlow(&f)
	}
	w.WriteHeader(http.StatusAccepted)
}

// handleFlows returns recent connection flows (live ring), newest first.
func (s *server) handleFlows(w http.ResponseWriter, r *http.Request) {
	src := r.URL.Query().Get("src") // src IP
	dst := r.URL.Query().Get("dst") // dst IP
	// When correlating a specific connection (src/dst given), read from
	// ClickHouse so the flow is findable even after it left the live ring —
	// this is what makes the Network tab stable instead of "comes and goes".
	if (src != "" || dst != "") && s.ch != nil {
		flows, err := s.ch.QueryFlows(r.Context(), src, dst, 200)
		if err == nil && len(flows) > 0 {
			writeJSON(w, map[string]any{"flows": flows, "source": "clickhouse"})
			return
		}
		// fall through to the live ring on error/empty
	}
	writeJSON(w, map[string]any{"flows": s.flows.list(500), "source": "live"})
}
