package main

// replay_api.go — start a replay, poll it, list a journey's replays.
//
//   POST /api/journeys/{id}/replay        {target, scope?, headers?, timeout?, tag?} -> run (async)
//   GET  /api/replays/{run}               run with per-step results
//   GET  /api/journeys/{id}/replays       runs for this journey, newest first

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
)

const maxReplayRuns = 200

type replayStore struct {
	mu   sync.RWMutex
	runs map[string]*ReplayRun
	ord  []string // insertion order for eviction
}

func newReplayStore() *replayStore { return &replayStore{runs: map[string]*ReplayRun{}} }

func (s *replayStore) put(r *ReplayRun) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.runs[r.ID]; !ok {
		s.ord = append(s.ord, r.ID)
		for len(s.ord) > maxReplayRuns {
			delete(s.runs, s.ord[0])
			s.ord = s.ord[1:]
		}
	}
	s.runs[r.ID] = r
}

func (s *replayStore) get(id string) *ReplayRun {
	s.mu.RLock()
	defer s.mu.RUnlock()
	r := s.runs[id]
	if r == nil {
		return nil
	}
	cp := *r
	cp.Steps = append([]StepResult(nil), r.Steps...)
	return &cp
}

func (s *replayStore) forJourney(j string) []*ReplayRun {
	s.mu.RLock()
	defer s.mu.RUnlock()
	var out []*ReplayRun
	for i := len(s.ord) - 1; i >= 0; i-- {
		if r := s.runs[s.ord[i]]; r != nil && r.Journey == j {
			cp := *r
			cp.Steps = nil // summary only
			out = append(out, &cp)
		}
	}
	return out
}

func (s *server) handleReplayStart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	var req ReplayRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20)).Decode(&req); err != nil {
		http.Error(w, "invalid JSON: "+err.Error(), http.StatusBadRequest)
		return
	}
	d, err := s.loadJourney(r, id)
	if err != nil {
		http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if d == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	if strings.TrimSpace(req.Target) == "" {
		req.Target = d.ReplayTarget // where the recording was sent, from its Host header
	}
	u, err := url.Parse(strings.TrimSpace(req.Target))
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		http.Error(w, "target must be http(s)://host[:port]; the recording carried no Host header to default from", http.StatusBadRequest)
		return
	}
	req.Target = u.Scheme + "://" + u.Host + strings.TrimRight(u.Path, "/")
	timeout := 15 * time.Second
	if req.Timeout != "" {
		if dd, err := time.ParseDuration(req.Timeout); err == nil && dd > 0 && dd <= 5*time.Minute {
			timeout = dd
		}
	}
	run := &ReplayRun{ID: uuid.NewString()[:8], Journey: id, Target: req.Target,
		StartedAt: time.Now().UTC().Format(time.RFC3339Nano), Status: "running"}
	run.Tag = req.Tag
	if run.Tag == "" {
		run.Tag = fmt.Sprintf("REPLAY-%s-%s", slug(id), run.ID)
	}
	s.replays.put(run)

	hdr := ""
	if names := s.journeys.Headers(); len(names) > 0 {
		hdr = names[0]
	}
	client := &http.Client{Timeout: timeout, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), timeout*time.Duration(len(d.Steps)+1))
		defer cancel()
		local := *run
		runReplay(ctx, &local, *d, req, hdr, client)
		s.replays.put(&local)
	}()
	w.WriteHeader(http.StatusAccepted)
	writeJSON(w, run)
}

func (s *server) handleReplayGet(w http.ResponseWriter, r *http.Request) {
	run := s.replays.get(r.PathValue("run"))
	if run == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, run)
}

func (s *server) handleReplayList(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, map[string]any{"replays": s.replays.forJourney(r.PathValue("id"))})
}
