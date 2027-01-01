package main

// runtime_detect.go — tells Go processes apart from the rest.
//
// The thread-id link in forward.go assumes one OS thread serves one request
// from read to response. Go multiplexes goroutines over threads, so a TID that
// read one request can later write a different request's outbound call. A Go
// binary carries a .go.buildinfo (and a Go build id note) in its ELF file.

import (
	"debug/elf"
	"fmt"
	"sync"
	"time"
)

// detectGo reports whether the executable of process tgid is a Go binary.
// known is false when /proc/<tgid>/exe cannot be read as ELF (no hostPID, a
// permission error, a process that already exited); callers must then assume
// the worst.
func detectGo(tgid uint32) (isGo, known bool) {
	return detectGoELF(fmt.Sprintf("/proc/%d/exe", tgid))
}

func detectGoELF(path string) (isGo, known bool) {
	f, err := elf.Open(path)
	if err != nil {
		return false, false
	}
	defer f.Close()
	for _, name := range []string{".go.buildinfo", ".note.go.buildid", ".gopclntab"} {
		if f.Section(name) != nil {
			return true, true
		}
	}
	return false, true
}

// runtimeCache remembers one answer per pid so /proc is read once, not per
// request. A known answer lasts knownTTL (pids are reused); an unknown one is
// retried after unknownTTL.
type runtimeCache struct {
	detect func(uint32) (bool, bool)
	now    func() time.Time

	mu sync.Mutex
	m  map[uint32]runtimeEntry
}

type runtimeEntry struct {
	isGo, known bool
	at          time.Time
}

const (
	knownTTL   = 10 * time.Minute
	unknownTTL = 30 * time.Second
)

func newRuntimeCache(detect func(uint32) (bool, bool)) *runtimeCache {
	return &runtimeCache{detect: detect, now: time.Now, m: map[uint32]runtimeEntry{}}
}

func (c *runtimeCache) lookup(tgid uint32) (isGo, known bool) {
	now := c.now()
	c.mu.Lock()
	e, ok := c.m[tgid]
	c.mu.Unlock()
	if ok {
		ttl := knownTTL
		if !e.known {
			ttl = unknownTTL
		}
		if now.Sub(e.at) < ttl {
			return e.isGo, e.known
		}
	}
	isGo, known = c.detect(tgid)
	c.mu.Lock()
	if len(c.m) > 4096 {
		c.m = map[uint32]runtimeEntry{}
	}
	c.m[tgid] = runtimeEntry{isGo: isGo, known: known, at: now}
	c.mu.Unlock()
	return isGo, known
}
