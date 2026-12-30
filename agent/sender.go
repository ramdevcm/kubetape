package main

// Sender moves completed events off the ring-buffer read loop. The reader only
// decodes and parses; it hands each Event to a bounded queue and never blocks on
// the network. A worker marshals and POSTs them to the hub in batches. When the
// queue is full the EVENT is dropped and counted: a dropped event is a clean
// loss, whereas a stalled reader overflows the kernel ring and corrupts streams.

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log"
	"net/http"
	"time"
)

// maxBatchBytes stays under the hub's 1 MiB per-request read limit.
const (
	defaultQueue    = 4096
	defaultBatchMax = 100
	defaultFlush    = 200 * time.Millisecond
	maxBatchBytes   = 768 * 1024
	contentTypeJSON = "application/json"
)

// postFunc delivers one request body to the hub.
type postFunc func(url string, body []byte) error

type Sender struct {
	url      string
	post     postFunc
	ch       chan Event
	batchMax int
	flushAt  time.Duration
	done     chan struct{}
}

func NewSender(url string, post postFunc, queue, batchMax int, flush time.Duration) *Sender {
	if queue <= 0 {
		queue = defaultQueue
	}
	if batchMax <= 0 {
		batchMax = defaultBatchMax
	}
	if flush <= 0 {
		flush = defaultFlush
	}
	return &Sender{url: url, post: post, ch: make(chan Event, queue), batchMax: batchMax, flushAt: flush, done: make(chan struct{})}
}

// httpPost is the production postFunc: keep-alive POST, body drained so the
// connection is reused.
func httpPost(client *http.Client) postFunc {
	return func(url string, body []byte) error {
		resp, err := client.Post(url, contentTypeJSON, bytes.NewReader(body))
		if err != nil {
			return err
		}
		defer resp.Body.Close()
		io.Copy(io.Discard, resp.Body)
		if resp.StatusCode >= 300 {
			return &httpStatusError{resp.StatusCode}
		}
		return nil
	}
}

type httpStatusError struct{ code int }

func (e *httpStatusError) Error() string { return "hub returned HTTP " + http.StatusText(e.code) }

// Enqueue never blocks. It reports false (and counts a drop) when the queue is full.
func (s *Sender) Enqueue(ev Event) bool {
	select {
	case s.ch <- ev:
		eventsQueued.Add(1)
		return true
	default:
		eventsDrop.Add(1)
		return false
	}
}

// Done is closed once Run has flushed and returned.
func (s *Sender) Done() <-chan struct{} { return s.done }

// Run drains the queue until ctx is done, then flushes what is left.
func (s *Sender) Run(ctx context.Context) {
	defer close(s.done)
	t := time.NewTicker(s.flushAt)
	defer t.Stop()
	var buf [][]byte
	size := 0
	flush := func() {
		if len(buf) == 0 {
			return
		}
		n := uint64(len(buf))
		if err := s.post(s.url, joinBatch(buf)); err != nil {
			eventsFailed.Add(n)
			log.Printf("post %d events: %v", n, err)
		} else {
			eventsSent.Add(n)
		}
		buf, size = buf[:0], 0
	}
	add := func(ev Event) {
		b, err := json.Marshal(ev)
		if err != nil {
			return
		}
		if size+len(b) > maxBatchBytes {
			flush()
		}
		buf = append(buf, b)
		size += len(b)
		if len(buf) >= s.batchMax {
			flush()
		}
	}
	for {
		select {
		case <-ctx.Done():
			for {
				select {
				case ev := <-s.ch:
					add(ev)
				default:
					flush()
					return
				}
			}
		case ev := <-s.ch:
			add(ev)
		case <-t.C:
			flush()
		}
	}
}

// joinBatch encodes pre-marshalled events as the hub's wire body. A single event
// is sent as a plain object (what older hubs accept); several as a JSON array.
func joinBatch(evs [][]byte) []byte {
	if len(evs) == 1 {
		return evs[0]
	}
	out := make([]byte, 0, 2+len(evs)*512)
	out = append(out, '[')
	for i, b := range evs {
		if i > 0 {
			out = append(out, ',')
		}
		out = append(out, b...)
	}
	return append(out, ']')
}
