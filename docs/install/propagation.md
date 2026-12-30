# Carry the journey header across services, with no code changes

kubetape does not inject or rewrite headers: it only sees the network, so it cannot know that a service's outgoing call was caused by its incoming request. Something else must carry the journey header (default `X-Test-Id`) from hop to hop. This page shows how, without editing your services.

*Snippets are untested on a real cluster. The OpenTelemetry Operator fields were checked against its documentation (Instrumentation `v1alpha1`).*

## 1. Entry point: set the header once

**The test client sets it.** Easiest and most precise: your test runner adds `X-Test-Id: TC-BUY-90` to the first request.

**Or the edge adds it when absent.**

ingress-nginx (needs snippet annotations enabled by the cluster admin):

```yaml
metadata:
  annotations:
    nginx.ingress.kubernetes.io/configuration-snippet: |
      set $kt $http_x_test_id;
      if ($kt = "") { set $kt "gen-$request_id"; }
      proxy_set_header X-Test-Id $kt;
```

Envoy (route level; also the shape Istio and Envoy Gateway filters take):

```yaml
request_headers_to_add:
  - header: {key: X-Test-Id, value: "gen-%REQ(X-REQUEST-ID)%"}
    append_action: ADD_IF_ABSENT
```

A generated id makes *every* request a journey. Prefer letting only testers set it, or use the prefix option in section 2 so generated ids are ignored.

## 2. Let OpenTelemetry carry it (Operator, zero code)

The OpenTelemetry Operator injects auto-instrumentation, which reads the incoming `traceparent` header and writes it on every outgoing HTTP call, across threads and async code. kubetape then groups by trace id.

Install the Operator (needs cert-manager) per its docs, then:

```yaml
apiVersion: opentelemetry.io/v1alpha1
kind: Instrumentation
metadata: {name: kubetape-propagation, namespace: shop}
spec:
  propagators: [tracecontext]
  sampler: {type: parentbased_always_on}
  exporter: {endpoint: http://otel-collector.observability:4317}   # any collector; export can be a no-op sink
```

Opt each workload in with a pod-template annotation, then restart it (`kubectl -n shop rollout restart deploy/orders`):

```yaml
# Java: JVM agent injected at start
metadata: {annotations: {instrumentation.opentelemetry.io/inject-java: "kubetape-propagation"}}
---
# Go: eBPF auto-instrumentation; needs the binary path (injection aborts without it)
metadata:
  annotations:
    instrumentation.opentelemetry.io/inject-go: "kubetape-propagation"
    instrumentation.opentelemetry.io/otel-go-auto-target-exe: "/app/server"
```

Go injection adds a privileged sidecar to the pod and shares the process namespace: check it against your admission policy. Other languages use `inject-python`, `inject-nodejs`, `inject-dotnet` the same way.

Tell kubetape to group by trace id (the hub and the agent both read this; the chart sets both):

```sh
helm upgrade kubetape ... --reuse-values --set 'tox.journeyHeaders={traceparent}'
```

kubetape reduces `traceparent` (`00-<trace-id>-<span-id>-<flags>`) to its trace id.

**Two consequences to plan for:**
- Instrumented services create a `traceparent` for every request, so every request becomes a journey, and `agent.forward=tagged` forwards everything (every request is "tagged"). Watch inter-node traffic and the hub's 500-journey list.
- To find yours, have the test client send its own: `traceparent: 00-<32 hex chars you choose>-<16 hex>-01`. That trace id is the journey id.

**Keep the simple header instead?** Journey headers are tried in order, first match wins: `--set 'tox.journeyHeaders={X-Test-Id,traceparent}'` uses `X-Test-Id` where present and falls back to the trace id. Mixing keys splits one flow into two journeys if a hop drops the first.

**Prefix option.** `name=prefix` counts a header only when its value starts with the prefix. Use it when a platform stamps every request with an id you do not want: `--set 'tox.journeyHeaders={x-request-id=KTX-}'` tracks only ids a tester made start with `KTX-`.

## 3. Where the header gets lost

| Case | Why it is lost | Fix without code changes |
|------|---------------|--------------------------|
| Thread pool / async executor | The header lives in the request thread; the worker has none | OTel auto-instrumentation propagates context across the common executors; otherwise rely on timing (section 4) |
| Go goroutines using `context.Background()` | The request context is dropped | Go eBPF auto-instrumentation follows the goroutine; otherwise timing |
| Message queues (Kafka, SQS, AMQP) | Not HTTP/1.1, so kubetape cannot see the hop, and the consumer's call starts a new chain | Not visible today. The consumer's later HTTP calls start untagged; attribution by timing cannot cross a queue |
| Batching / fan-in | One outgoing call serves many incoming requests | Cannot be tagged to one journey; it appears as `unattributed` |
| Retries from a client library | The retry may rebuild the request without custom headers | OTel propagation is applied per outgoing call, so it survives; for a plain header, configure the library to copy headers |
| Mesh does not forward `x-request-id` | The proxy generates it but expects the app to copy it from inbound to outbound | Proxies cannot link the two. Use `traceparent` with OTel, or section 4 |
| Redaction | Header names matching `token`, `secret`, `key`, `password`, `auth`, `cookie`, `credential` or `signature` are dropped on the node | Pick a name without those words |
| TLS / mTLS between pods, HTTP/2, gRPC | Not decoded by kubetape | Not visible; capture the plaintext leg or call HTTP/1.1 in tests |

## 4. The fallback: timing attribution

When a downstream call has no header, the hub attaches it by **containment**: the call left pod P, and its whole time window sits inside exactly one tagged inbound request on P (5 ms slack). It is shown with `attribution: containment`, never as if it carried the header.

With `agent.forward=tagged` the agent also forwards a process's *outbound* calls for `agent.taggedWindow` (default 10 s) after it served a tagged request, so the hub has them to attribute. Untagged *inbound* requests in that window are not forwarded.

It stays honest under load: if two tagged requests overlap on the same pod, a call inside both cannot be placed, so it is counted as **`unattributed`** on the journey and not guessed. A high `unattributed` count means concurrency on that service: slow the test down, run it alone on the pod, or add real propagation (section 2).

Check what you got: open the journey, look at each step's attribution (`header` or `containment`), and the `unattributed` count at the top. See also [troubleshooting](../troubleshooting.md#no-journeys-show-up).
