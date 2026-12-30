// A tiny generic HTTP service used to build a call-chain for kubetape
// integration testing. Behaviour is env-driven so one image serves every role:
//
//   SVC_NAME   — label used in responses/logs (e.g. "frontend")
//   SVC_PORT   — listen port (default 8080)
//   SVC_NEXT   — optional comma-separated URLs to call on each inbound request
//                (e.g. "http://orders:8080/work"). The service forwards a JSON
//                body downstream and aggregates the replies — producing nested
//                plaintext HTTP/1.1 request/response pairs for the agent to see.
//   FORWARD_HEADER — "false" stops the service copying the journey headers
//                (X-Correlation-Id, X-Test-Id) to its downstream calls, to model
//                a service that drops them. Default "true".
//   DELAY_MS   — sleep this long after the downstream calls, before replying
//                (keeps the inbound request open so concurrent requests overlap).
//
// X-App-Req is the test's own request identity: it is ALWAYS forwarded, even
// when FORWARD_HEADER=false, so a check can tell which request a captured hop
// really belongs to, independent of the journey header kubetape groups by.
package main

import (
	"encoding/json"
	"fmt"
	"io"
	"log"
	"net/http"
	"os"
	"strings"
	"time"
)

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func main() {
	name := env("SVC_NAME", "svc")
	port := env("SVC_PORT", "8080")
	var next []string
	if n := env("SVC_NEXT", ""); n != "" {
		next = strings.Split(n, ",")
	}
	client := &http.Client{Timeout: 5 * time.Second}
	forward := !strings.EqualFold(env("FORWARD_HEADER", "true"), "false")
	delay, _ := time.ParseDuration(env("DELAY_MS", "0") + "ms")
	journeyHeaders := []string{"X-Correlation-Id", "X-Test-Id"}

	handler := func(w http.ResponseWriter, r *http.Request) {
		in, _ := io.ReadAll(r.Body)
		_ = r.Body.Close()

		result := map[string]any{
			"service": name,
			"path":    r.URL.Path,
			"gotBody": string(in),
			"ts":      time.Now().UTC().Format(time.RFC3339Nano),
		}

		// Fan out to downstream services, if any.
		var downstream []any
		for _, u := range next {
			u = strings.TrimSpace(u)
			if u == "" {
				continue
			}
			body := fmt.Sprintf(`{"from":%q,"correlation":%q}`, name, r.Header.Get("X-Correlation-Id"))
			req, _ := http.NewRequest(http.MethodPost, u, strings.NewReader(body))
			req.Header.Set("Content-Type", "application/json")
			if forward {
				for _, h := range journeyHeaders {
					if v := r.Header.Get(h); v != "" {
						req.Header.Set(h, v)
					}
				}
			}
			if v := r.Header.Get("X-App-Req"); v != "" {
				req.Header.Set("X-App-Req", v)
			}
			resp, err := client.Do(req)
			if err != nil {
				downstream = append(downstream, map[string]any{"url": u, "error": err.Error()})
				continue
			}
			rb, _ := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			var parsed any
			_ = json.Unmarshal(rb, &parsed)
			downstream = append(downstream, map[string]any{"url": u, "status": resp.StatusCode, "reply": parsed})
		}
		if downstream != nil {
			result["downstream"] = downstream
		}
		time.Sleep(delay)

		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(result)
	}

	mux := http.NewServeMux()
	mux.HandleFunc("/", handler)
	mux.HandleFunc("/healthz", func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, "ok") })

	log.Printf("[%s] listening on :%s next=%v", name, port, next)
	log.Fatal(http.ListenAndServe(":"+port, mux))
}
