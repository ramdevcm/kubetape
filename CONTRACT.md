# kubetape — Shared Build Contract

An eBPF-based L7 traffic capturer + visualizer. Every component below
builds against THIS file. Do not change these interfaces without updating this file.

## Components & ownership
- `agent/`  — Linux eBPF capture agent (CO-RE via cilium/ebpf). Runs on each node. Captures
              plaintext L7 socket data, parses HTTP/1.1, POSTs events to the hub.
- `hub/`    — Go backend. Ingests events, stores in a ring buffer, serves REST + WebSocket.
- `ui/`     — Single self-contained SPA. Live list of API calls + detail (headers/body).
- `deploy/` — Dockerfiles + k8s manifests + local-dev (Linux VM) instructions.

## The wire event (agent → hub, and hub → UI)
JSON object, one per captured request/response pair:
```json
{
  "id": "string (uuid)",
  "timestamp": "RFC3339 string",
  "node": "string",
  "src": { "ip": "string", "port": 0, "pod": "string", "namespace": "string" },
  "dst": { "ip": "string", "port": 0, "pod": "string", "namespace": "string" },
  "protocol": "http",
  "request":  { "method": "GET", "path": "/x", "headers": {"K":"V"}, "body": "string", "bodyTruncated": false },
  "response": { "status": 200, "headers": {"K":"V"}, "body": "string", "bodyTruncated": false },
  "durationMs": 0,
  "viaThread": "event-id",
  "journey": "TC-BUY-90"
}
```
`viaThread` is optional, set by the agent on an untagged outbound call only (see Journeys).
`journey` is added by the hub at ingest: the value of the first configured journey header
(`KUBETAPE_JOURNEY_HEADERS`, default `X-Test-Id`) found on the request, omitted when untagged.
Bodies are UTF-8; if binary, base64 with a `"bodyEncoding":"base64"` field. Truncate bodies
at 64KB and set `bodyTruncated:true`.

## HTTP API (hub, default :8080)
- `POST /ingest`            — agent posts one event (JSON above) or a batch (a JSON array of events). 202 on accept.
- `GET  /api/entries`       — returns `{ "entries": [<event>...] }`, newest first, max 500.
- `GET  /api/entries/{id}`  — single event or 404.
- `GET  /api/stats`         — `{ "count": 0, "nodes": 0, "rps": 0.0 }`.
- `GET  /healthz`           — 200 "ok".

## Journeys (hub)
Calls are grouped into journeys by a request header. Every hop on any pod that carries the
same value is a step. Untagged calls a pod makes while serving a tagged step are attributed
by containment (their whole window sits inside exactly one tagged step on that pod) and
labelled `"attribution":"containment"`. The window must fit exactly one tagged step served by that
workload across ALL journeys, not just this one; if another journey's request could equally contain
the call it is counted as unattributed, never guessed, and a call that only another journey's window
fits is left to that journey.

Where the kernel proves the link, attribution is exact, and only then. The agent stamps an
untagged outbound event with `"viaThread": "<event id>"` only for 1:1 thread-per-request
processes (never Go or other M:N runtimes): the process is known not to be Go, it has exactly
one inbound request in flight, that request is tagged, and the same thread that read it now
writes the call before its response. The hub labels such a call `"attribution":"thread"`, parents it to that
request, and counts it in `threaded`. If the link does not resolve to a step of the
journey, the call falls back to containment. `attribution` is one of `header` (carries
the tag), `thread` (exact, by thread id) or `containment` (by timing).
- `GET /api/journeys`                  — `{ "journeys": [summary...], "headers": ["X-Test-Id"], "source": "live" }`,
                                          most recently active first. `?since=24h` reads ClickHouse.
- `GET /api/journeys/{id}`             — `{ id, header, steps:[{seq, offsetMs, caller, service,
                                          attribution, parentSeq, event}], services, tagged, threaded, contained,
                                          unattributed, spanMs, ... }` or 404.
- `GET /api/journeys/{id}/export`      — download the journey JSON.
- `POST /api/journeys/{id}/replay`     — `{ "target": "https://host", "scope": ""|"all", "headers": {..}, "timeout": "15s" }`
                                          starts a replay from the hub: client-driven steps re-sent in order, ids a
                                          later step reused from an earlier response chained to the live value, each
                                          response diffed against the recording. Returns the run (202); poll it.
                                          Replayed requests carry the journey header set to the run's tag.
- `GET /api/replays/{run}`             — run status + per-step pass/fail, latency, diffs.
- `GET /api/journeys/{id}/replays`     — runs for this journey, newest first.

## WebSocket (hub)
- `GET /api/ws` — server pushes each new event as a JSON text frame (the event above).

## Service map (v2 — being built now)
Goal: show which service calls which service (service topology), derived
from captured events. Source AND destination of every event must be resolved to
`{ip, port, pod, namespace}`.

Source resolution (agent): the eBPF program captures the socket's local + peer
IPv4 addr/port (saddr/daddr/sport/dport) alongside the data. The agent runs a
Kubernetes pod informer (RBAC for pods list/watch already granted) building an
IP -> {pod, namespace} table, and fills `src`/`dst` by IP. Destination may also
be filled from the HTTP Host header (see agent/enrich.go) as a fallback.

Hub map endpoint:
- `GET /api/map` -> nodes + edges aggregated over the ring buffer:
```json
{
  "nodes": [ { "id": "shop/orders", "pod": "orders", "namespace": "shop" } ],
  "edges": [ {
    "from": "shop/frontend", "to": "shop/orders",
    "count": 42, "errors": 3, "avgMs": 12.7,
    "methods": ["POST"], "paths": ["/order"]
  } ]
}
```
Node `id` = `"<namespace>/<pod>"`. Edge `from`/`to` use the same id. An endpoint
with no resolved pod uses id `"<namespace|->/<ip|unknown>"`.

## UI
- Static files served by the hub at `/`. Connects to `/api/ws` for live entries, calls
  `/api/entries/{id}` for detail. No external CDN (self-contained, CSP-safe).
- A MAP tab (toggle with the live list) renders `/api/map` as a directed graph:
  nodes = services, edges = observed calls labelled with count + avg latency,
  edge colour reflects error ratio. Pure inline SVG/canvas, no external libs.
  Clicking an edge filters the live list to that src->dst pair.

## Non-goals for the MVP (state clearly, do not attempt)
- TLS/mTLS decryption (uprobes on SSL_*). Plaintext HTTP/1.1 only in v1.
- HTTP/2 / gRPC / DB protocols. HTTP/1.1 only in v1.

## Kernel approach (the "6.12 fix")
- eBPF programs are CO-RE: compiled once, relocated at load via the node's BTF
  (`/sys/kernel/btf/vmlinux`). NO runtime kernel-header compilation.
- Attach point: tracepoints `sys_enter_read`/`sys_exit_read`/`sys_enter_write` (or fentry on
  newer kernels) to grab plaintext buffers from the socket syscalls. Emit via `BPF_MAP_TYPE_RINGBUF`.
- Requires kernel >= 5.8 with BTF. Target/test kernel: 6.12.

## Conventions
- Go module root per component: `github.com/ramdevcm/kubetape/agent`, `.../hub`. Go 1.22+.
- Keep each component independently `go build`-able.
- All returned/printed output stays terse (this is a token-constrained session).
