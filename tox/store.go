package main

import (
	"sync"
	"time"
)

// ringSize is the max number of events kept in memory.
const ringSize = 500

// Store is a thread-safe fixed-size ring buffer of events plus
// bookkeeping for stats (distinct nodes, recent ingest times for RPS).
type Store struct {
	mu    sync.RWMutex
	buf   [ringSize]*Event
	next  int // index of the next write slot
	count int // number of valid entries (<= ringSize)

	byID  map[string]*Event
	nodes map[string]struct{}

	// ingest timestamps within the rps window, oldest first
	ingests []time.Time
}

const rpsWindow = 10 * time.Second

func NewStore() *Store {
	return &Store{
		byID:  make(map[string]*Event, ringSize),
		nodes: make(map[string]struct{}),
	}
}

// Add inserts an event, evicting the oldest when full.
func (s *Store) Add(e *Event) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()

	if old := s.buf[s.next]; old != nil {
		delete(s.byID, old.ID)
	}
	s.buf[s.next] = e
	s.next = (s.next + 1) % ringSize
	if s.count < ringSize {
		s.count++
	}
	s.byID[e.ID] = e
	if e.Node != "" {
		s.nodes[e.Node] = struct{}{}
	}

	s.ingests = append(s.ingests, now)
	s.pruneIngests(now)
}

// Entries returns up to max events, newest first.
func (s *Store) Entries(max int) []*Event {
	s.mu.RLock()
	defer s.mu.RUnlock()

	n := s.count
	if max > 0 && n > max {
		n = max
	}
	out := make([]*Event, 0, n)
	// newest is at next-1, walk backwards
	for i := 0; i < n; i++ {
		idx := (s.next - 1 - i + ringSize*2) % ringSize
		out = append(out, s.buf[idx])
	}
	return out
}

// Get returns the event with the given id, or nil.
func (s *Store) Get(id string) *Event {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.byID[id]
}

// Stats returns current count, distinct node count, and requests/sec
// averaged over the last rpsWindow.
func (s *Store) Stats() (count, nodes int, rps float64) {
	now := time.Now()
	s.mu.Lock()
	defer s.mu.Unlock()
	s.pruneIngests(now)
	rps = float64(len(s.ingests)) / rpsWindow.Seconds()
	return s.count, len(s.nodes), rps
}

// pruneIngests drops ingest timestamps outside the rps window.
// Caller must hold s.mu.
func (s *Store) pruneIngests(now time.Time) {
	cutoff := now.Add(-rpsWindow)
	i := 0
	for i < len(s.ingests) && s.ingests[i].Before(cutoff) {
		i++
	}
	if i > 0 {
		s.ingests = append(s.ingests[:0], s.ingests[i:]...)
	}
}
