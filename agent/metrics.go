package main

// Agent counters, exported as Prometheus text on KUBETAPE_METRICS_ADDR (off when
// unset). Portable: the kernel-side drop counters are copied into bpfDrops by the
// Linux loader.

import (
	"fmt"
	"io"
	"net/http"
	"sync/atomic"
)

// Kernel drop reasons; the order mirrors DROP_* in bpf/capture.bpf.c.
var dropReasons = [...]string{
	"ring_full",  // ring buffer reserve failed
	"chunk_cap",  // single syscall larger than 16 chunks
	"iov_cap",    // iovec walk stopped before the syscall's byte count
	"read_fault", // reading the user buffer failed
	"close_lost", // close marker could not be sent
	"stash",      // stash/state map update failed
}

// bpfDrops is summed over CPUs and refreshed by the loader; gapResets counts
// parser resets after a stream gap; eventsDrop counts events dropped because the
// send queue was full, eventsFailed events lost because the hub POST failed.
var (
	bpfDrops     [len(dropReasons)]atomic.Uint64
	gapResets    atomic.Uint64
	eventsQueued atomic.Uint64
	eventsSent   atomic.Uint64
	eventsDrop   atomic.Uint64
	eventsFailed atomic.Uint64
)

// writeMetrics renders every counter in Prometheus text exposition format.
func writeMetrics(w io.Writer) {
	fmt.Fprintln(w, "# HELP kubetape_agent_bpf_dropped_total Bytes-carrying capture events lost in the kernel, by reason.")
	fmt.Fprintln(w, "# TYPE kubetape_agent_bpf_dropped_total counter")
	for i, name := range dropReasons {
		fmt.Fprintf(w, "kubetape_agent_bpf_dropped_total{reason=%q} %d\n", name, bpfDrops[i].Load())
	}
	counter := func(name, help string, v uint64) {
		fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s counter\n%s %d\n", name, help, name, name, v)
	}
	counter("kubetape_agent_stream_resets_total", "Connection streams reset after a detected gap.", gapResets.Load())
	counter("kubetape_agent_events_queued_total", "Events handed to the sender.", eventsQueued.Load())
	counter("kubetape_agent_events_sent_total", "Events delivered to the hub.", eventsSent.Load())
	counter("kubetape_agent_events_dropped_total", "Events dropped because the send queue was full.", eventsDrop.Load())
	counter("kubetape_agent_events_failed_total", "Events lost because the hub POST failed.", eventsFailed.Load())
}

// metricsHandler serves /metrics.
func metricsHandler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/metrics", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		writeMetrics(w)
	})
	return mux
}
