#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Propagation e2e. Needs: kind cluster with kubetape installed (see the e2e-propagation job),
# images kubetape/sample:e2e (Go) and kubetape/sample-java:e2e (Java) loaded.
#   run.sh core   cases 1, 2, 3, 5 (journeyHeaders=X-Test-Id)
#   run.sh otel   case 4 (journeyHeaders=traceparent, OpenTelemetry Operator + Java agent)
set -euo pipefail
HERE=$(cd "$(dirname "$0")" && pwd)
export HUB=http://localhost:8080
GO_IMG=${GO_IMG:-kubetape/sample:e2e}
JAVA_IMG=${JAVA_IMG:-kubetape/sample-java:e2e}
rc=0

deploy() { # ns image b_forward b_delay otel_inject
  NS=$1 IMAGE=$2 B_FORWARD=$3 B_DELAY_MS=$4 OTEL_INJECT=$5 envsubst < "$HERE/chain.yaml.tmpl" | kubectl apply -f -
}
ready() { # ns
  for d in svc-a svc-b svc-c; do kubectl -n "$1" rollout status deploy/$d --timeout=240s; done
  kubectl -n "$1" wait --for=condition=Ready pod/client --timeout=120s
}
hub() {
  pkill -f "port-forward svc/kubetape-tox" 2>/dev/null || true
  kubectl -n kubetape port-forward svc/kubetape-tox 8080:8080 >/dev/null 2>&1 &
  for _ in $(seq 1 20); do curl -sf $HUB/healthz >/dev/null && return; sleep 1; done
  echo "hub unreachable"; exit 1
}
send() { # ns id [extra curl args]  -- one request through the chain
  local ns=$1 id=$2; shift 2
  kubectl -n "$ns" exec client -- curl -s -o /dev/null -X POST -H "X-App-Req: $id" "$@" http://svc-a:8080/work
}
run() { # label, command...
  echo; echo "=== $1"; shift
  "$@" || { echo "::error::case failed: $*"; rc=1; }
}

case "${1:-}" in
core)
  hub
  deploy go-fwd  "$GO_IMG"   true  0 false
  deploy go-drop "$GO_IMG"   false 0 false
  deploy go-conc "$GO_IMG"   false 400 false
  deploy java-drop "$JAVA_IMG" false 0 false
  for ns in go-fwd go-drop go-conc java-drop; do ready $ns; done
  sleep 5   # agent attaches to new pods' sockets lazily; let the first connections settle

  id=go-fwd-$RANDOM$RANDOM
  send go-fwd "$id" -H "X-Test-Id: $id"
  run "1. Go, header forwarded" python3 "$HERE/check.py" header "$id"

  id=go-drop-$RANDOM$RANDOM
  send go-drop "$id" -H "X-Test-Id: $id"
  run "2. Go, header dropped at svc-b" python3 "$HERE/check.py" containment "$id"

  id=java-drop-$RANDOM$RANDOM
  send java-drop "$id" -H "X-Test-Id: $id"
  run "3. Java blocking server, header dropped (exact attribution by thread id)" \
    env EXPECT="${EXPECT_THREAD:-pass}" python3 "$HERE/check.py" thread "$id"

  ids=(); for i in $(seq 1 20); do ids+=("conc-$i-$RANDOM"); done
  # all 20 in flight at once from inside one pod
  kubectl -n go-conc exec client -- sh -c '
    for id in '"${ids[*]}"'; do
      curl -s -o /dev/null -X POST -H "X-App-Req: $id" -H "X-Test-Id: $id" http://svc-a:8080/work &
    done; wait'
  run "5. 20 concurrent tagged requests, svc-b drops the header" python3 "$HERE/check.py" concurrency x "${ids[@]}"
  ;;
otel)
  hub
  kubectl create namespace java-otel --dry-run=client -o yaml | kubectl apply -f -
  kubectl apply -f "$HERE/instrumentation.yaml"
  deploy java-otel "$JAVA_IMG" false 0 true
  ready java-otel
  # the injected pods must carry the agent, or the case proves nothing
  kubectl -n java-otel get pod -l app=svc-b -o jsonpath='{.items[0].spec.initContainers[*].name}' | grep -q opentelemetry-auto-instrumentation
  sleep 5
  tid=$(openssl rand -hex 16)
  send java-otel "otel-$tid" -H "traceparent: 00-$tid-$(openssl rand -hex 8)-01"
  run "4. OpenTelemetry Operator + Java agent, journeyHeaders=traceparent, svc-b drops X-Test-Id" \
    python3 "$HERE/check.py" otel "$tid"
  ;;
*) echo "usage: $0 core|otel" >&2; exit 2 ;;
esac
exit $rc
