package main

// journeys_api.go — HTTP surface for journeys.
//
//   GET /api/journeys                       list, most recently active first
//   GET /api/journeys?since=24h             list from ClickHouse (history)
//   GET /api/journeys/{id}                  detail with attributed steps
//   GET /api/journeys/{id}/export            journey JSON, as a download

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"time"
)

// maxHistoryList caps how many journeys a history listing assembles per call.
const maxHistoryList = 200

func (s *server) handleJourneys(w http.ResponseWriter, r *http.Request) {
	if since := r.URL.Query().Get("since"); since != "" && s.ch != nil {
		t, ok := parseTimeParam(since)
		if !ok {
			http.Error(w, "bad since", http.StatusBadRequest)
			return
		}
		ids, err := s.ch.QueryJourneys(r.Context(), t)
		if err != nil {
			http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
			return
		}
		// The SQL aggregate cannot collapse mirror captures or attribute untagged
		// hops, so summarise each journey through the same assembly as the detail.
		list := make([]JourneySummary, 0, len(ids))
		for _, js := range ids {
			if len(list) >= maxHistoryList {
				break
			}
			d, err := s.loadJourney(r, js.ID)
			if err != nil {
				http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
				return
			}
			if d != nil {
				list = append(list, d.JourneySummary)
			}
		}
		writeJSON(w, map[string]any{"journeys": list, "headers": s.journeys.Headers(), "source": "clickhouse"})
		return
	}
	all := s.journeys.All()
	out := make([]JourneySummary, 0, len(all))
	for _, jn := range all {
		// Summaries include timing-attributed hops so the list shows the whole
		// chain, not just the services that forwarded the header.
		untagged := s.journeys.Untagged(namespacesOf(jn), jn.First, jn.Last.Add(2*time.Second))
		out = append(out, assembleWith(jn, untagged, all).JourneySummary)
	}
	writeJSON(w, map[string]any{"journeys": out, "headers": s.journeys.Headers(), "source": "live"})
}

// loadJourney resolves a journey. Memory holds the last few seconds the sink
// has not flushed yet; ClickHouse holds everything else, including steps from
// before a hub restart. When both exist their steps are merged by event id.
func (s *server) loadJourney(r *http.Request, id string) (*JourneyDetail, error) {
	mem := s.journeys.Get(id)
	if s.ch == nil {
		if mem == nil {
			return nil, nil
		}
		untagged := s.journeys.Untagged(namespacesOf(mem), mem.First, mem.Last.Add(2*time.Second))
		d := assembleWith(mem, untagged, s.journeys.All())
		return &d, nil
	}
	hist, err := s.ch.QueryEvents(r.Context(), EventQuery{Journey: id, Limit: maxJourneySteps})
	if err != nil {
		return nil, err
	}
	if len(hist) == 0 && mem == nil {
		return nil, nil
	}
	jn := &Journey{ID: id}
	seen := map[string]bool{}
	add := func(e *Event) {
		if seen[e.ID] {
			return
		}
		seen[e.ID] = true
		if jn.Header == "" {
			_, jn.Header = journeyKey(e, s.journeys.Headers())
		}
		t := eventTime(e)
		if jn.First.IsZero() || t.Before(jn.First) {
			jn.First = t
		}
		if t.After(jn.Last) {
			jn.Last = t
		}
		jn.Steps = append(jn.Steps, e)
	}
	for i := len(hist) - 1; i >= 0; i-- { // QueryEvents is newest-first
		add(hist[i])
	}
	if mem != nil {
		for _, e := range mem.Steps {
			add(e)
		}
	}
	sort.SliceStable(jn.Steps, func(a, b int) bool { return eventTime(jn.Steps[a]).Before(eventTime(jn.Steps[b])) })

	untagged, err := s.ch.QueryUntagged(r.Context(), namespacesOf(jn), jn.First.Add(-containSlack), jn.Last.Add(2*time.Second))
	if err != nil {
		return nil, err
	}
	if mem != nil { // unflushed untagged calls only exist in memory; skip ones already flushed
		have := map[string]bool{}
		for _, u := range untagged {
			have[u.ID] = true
		}
		for _, u := range s.journeys.Untagged(namespacesOf(jn), mem.First, mem.Last.Add(2*time.Second)) {
			if !have[u.ID] {
				untagged = append(untagged, u)
			}
		}
	}
	others, err := s.otherJourneys(r.Context(), jn)
	if err != nil {
		return nil, err
	}
	d := assembleWith(jn, untagged, others)
	return &d, nil
}

// containLookback is how far before a journey's first step a tagged request
// that is still open can have started; it bounds the candidate-parent query.
const containLookback = 30 * time.Second

// otherJourneys returns the tagged steps of every other journey that could
// contain one of jn's untagged calls: live memory plus ClickHouse, bounded by
// namespace and time, deduplicated by event id.
func (s *server) otherJourneys(ctx context.Context, jn *Journey) ([]*Journey, error) {
	byID := map[string]*Journey{}
	seen := map[string]bool{}
	add := func(id string, e *Event) {
		if id == "" || id == jn.ID || (e.ID != "" && seen[e.ID]) {
			return
		}
		seen[e.ID] = true
		o := byID[id]
		if o == nil {
			o = &Journey{ID: id}
			byID[id] = o
		}
		o.Steps = append(o.Steps, e)
	}
	for _, o := range s.journeys.All() {
		for _, e := range o.Steps {
			add(o.ID, e)
		}
	}
	ns := namespacesOf(jn)
	if s.ch != nil && len(ns) > 0 {
		q := EventQuery{
			Since: jn.First.Add(-containLookback), Until: jn.Last.Add(2 * time.Second),
			TaggedOnly: true, NotJourney: jn.ID, Limit: 5000,
		}
		for n := range ns {
			q.DstNamespaces = append(q.DstNamespaces, n)
		}
		hist, err := s.ch.QueryEvents(ctx, q)
		if err != nil {
			return nil, err
		}
		for _, e := range hist {
			add(e.Journey, e)
		}
	}
	out := make([]*Journey, 0, len(byID))
	for _, o := range byID {
		out = append(out, o)
	}
	return out, nil
}

func (s *server) handleJourney(w http.ResponseWriter, r *http.Request) {
	d, err := s.loadJourney(r, r.PathValue("id"))
	if err != nil {
		http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if d == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	writeJSON(w, d)
}

func (s *server) handleJourneyExport(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	d, err := s.loadJourney(r, id)
	if err != nil {
		http.Error(w, "query error: "+err.Error(), http.StatusInternalServerError)
		return
	}
	if d == nil {
		http.Error(w, "not found", http.StatusNotFound)
		return
	}
	w.Header().Set("Content-Disposition", fmt.Sprintf(`attachment; filename="kubetape-journey-%s.json"`, slug(id)))
	writeJSON(w, d)
}
