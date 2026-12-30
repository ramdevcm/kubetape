// Command hub is the kubetape backend: it ingests L7 events from node
// agents, keeps the last 500 in memory, and serves them over REST,
// WebSocket, and the bundled UI. See ../CONTRACT.md for the API.
package main

import (
	"context"
	"log"
	"net/http"
	_ "net/http/pprof" // registers /debug/pprof on the default mux (KUBETAPE_PPROF)
	"os"
	"path/filepath"
	"time"
)

func main() {
	addr := getenv("KUBETAPE_ADDR", ":8080")

	store := NewStore()
	bcast := NewBroadcaster()
	ch := NewCHSink(context.Background()) // nil when KUBETAPE_CH_ADDR unset
	journeys := NewJourneyIndex(journeyHeaderNames())
	log.Printf("journeys: correlating on header(s) %v", journeys.Headers())
	srv := &server{store: store, bcast: bcast, ch: ch, flows: newFlowRing(500), journeys: journeys, replays: newReplayStore()}

	mux := http.NewServeMux()
	srv.routes(mux, uiHandler())

	// Debug: expose net/http/pprof on a separate loopback-ish port when
	// KUBETAPE_PPROF is set, so we can capture CPU/goroutine profiles in-cluster
	// without affecting the main server. Off by default.
	if paddr := os.Getenv("KUBETAPE_PPROF"); paddr != "" {
		go func() {
			log.Printf("pprof: listening on %s", paddr)
			log.Println(http.ListenAndServe(paddr, nil))
		}()
	}

	auth := newAuthGate() // nil when KUBETAPE_AUTH_USERS unset

	httpSrv := &http.Server{
		Addr:              addr,
		Handler:           logRequests(auth.wrap(mux)),
		ReadHeaderTimeout: 10 * time.Second,
	}

	log.Printf("kubetape tox listening on %s", addr)
	if err := httpSrv.ListenAndServe(); err != nil {
		log.Fatal(err)
	}
}

// uiHandler serves the SPA static files. The directory is taken from
// KUBETAPE_UI_DIR; otherwise it tries ./ui then ../ui (repo layout).
func uiHandler() http.Handler {
	dir := os.Getenv("KUBETAPE_UI_DIR")
	if dir == "" {
		for _, cand := range []string{"ui", filepath.Join("..", "ui")} {
			if st, err := os.Stat(cand); err == nil && st.IsDir() {
				dir = cand
				break
			}
		}
	}
	if dir == "" {
		log.Printf("warning: UI dir not found (set KUBETAPE_UI_DIR); / will 404")
		return http.NotFoundHandler()
	}
	log.Printf("serving UI from %s", dir)
	return http.FileServer(http.Dir(dir))
}

func logRequests(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		next.ServeHTTP(w, r)
		// Skip noisy per-event ingest logs at scale; keep everything else.
		if r.URL.Path != "/ingest" {
			log.Printf("%s %s %s", r.Method, r.URL.Path, time.Since(start))
		}
	})
}

func getenv(key, def string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return def
}
