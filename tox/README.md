# kubetape hub

Go backend for kubetape. Ingests L7 events from node agents, keeps the last
500 in a thread-safe in-memory ring buffer, and serves REST + WebSocket +
the bundled UI. API is defined in [`../CONTRACT.md`](../CONTRACT.md).

## Run

```sh
cd tox
go run .          # listens on :8080
```

Then open <http://localhost:8080>.

### Configuration (env)

| Variable         | Default                    | Description                          |
|------------------|----------------------------|--------------------------------------|
| `KUBETAPE_ADDR`   | `:8080`                    | Listen address                       |
| `KUBETAPE_UI_DIR` | auto (`./ui`, then `../ui`)| Directory of UI static files for `/` |

## Endpoints

- `POST /ingest` — agent posts one event (202 on accept)
- `GET /api/entries` — `{"entries":[...]}`, newest first, max 500
- `GET /api/entries/{id}` — single event or 404
- `GET /api/stats` — `{"count":N,"nodes":N,"rps":X}` (rps over a 10s window)
- `GET /healthz` — 200 `ok`
- `GET /api/ws` — WebSocket; each new event pushed as a JSON text frame
- `GET /api/journeys` — calls grouped by a request header (default `X-Test-Id`,
  set `KUBETAPE_JOURNEY_HEADERS=X-Test-Id,traceparent`), most recent first; `?since=24h` reads ClickHouse
- `GET /api/journeys/{id}` — ordered steps across every service that carried the header, plus
  untagged downstream calls linked exactly by thread id (`attribution: thread`) or, failing that,
  attributed by timing containment (`attribution: containment`)
- `GET /api/journeys/{id}/export` — download the journey JSON
- `POST /api/journeys/{id}/replay` `{"target":"https://host"}` — replay from the hub; poll
  `GET /api/replays/{run}` for per-step pass/fail and diffs

Tag a run and watch it assemble:

```sh
curl -H 'X-Test-Id: TC-BUY-90' http://<svc>/checkout
curl -s localhost:8080/api/journeys/TC-BUY-90 | jq '.steps[] | {seq, caller, service, attribution, path: .event.request.path}'
```

## Build & test

```sh
go build ./...                      # macOS + Linux (no eBPF here)
GOOS=linux GOARCH=amd64 go build ./...
go test ./...
```

## Smoke test

```sh
curl -s -X POST localhost:8080/ingest -H 'Content-Type: application/json' -d '{
  "node":"n1","protocol":"http",
  "src":{"ip":"10.0.0.1","port":1234,"pod":"a","namespace":"ns"},
  "dst":{"ip":"10.0.0.2","port":80,"pod":"b","namespace":"ns"},
  "request":{"method":"GET","path":"/x","headers":{},"body":"","bodyTruncated":false},
  "response":{"status":200,"headers":{},"body":"ok","bodyTruncated":false},
  "durationMs":1.2}'
curl -s localhost:8080/api/entries
curl -s localhost:8080/api/stats
```

Missing `id`/`timestamp` are filled in by the hub (uuid / now).
