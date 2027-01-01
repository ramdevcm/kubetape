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
ann() { # title, text on stdin -> one public annotation (no login needed to read it)
  local t; t=$(cat | head -c 3500 | sed -e 's/%/%25/g' | awk '{printf "%s%%0A", $0}')
  echo "::error title=$1::$t"
}
cluster_diag() { # title
  {
    kubectl -n kubetape get pods -o wide 2>&1 | tail -6
    echo "--- agent log (tail)"; kubectl -n kubetape logs ds/kubetape-agent --tail=25 2>&1
    echo "--- hub log (tail)";   kubectl -n kubetape logs deploy/kubetape-tox --tail=12 2>&1
  } | ann "$1: cluster"
}
run() { # label, command...
  echo; echo "=== $1"; shift
  "$@" || { echo "::error::case failed: $*"; rc=1; }
}
# try_case LABEL CASE NS [extra curl args]: send one fresh tagged request and check it. A request
# sent right after a rollout can race the agent, so retry with a NEW id (never the same id twice,
# that would add steps). Only the last attempt prints full diagnostics.
try_case() {
  local label=$1 kind=$2 ns=$3 id n
  echo; echo "=== $label"
  for n in 1 2 3; do
    id=$ns-$RANDOM$RANDOM
    send "$ns" "$id" -H "X-Test-Id: $id" || true
    if NO_DIAG=$([ $n -lt 3 ] && echo 1 || echo 0) WAIT_SECS=$([ $n -lt 3 ] && echo 25 || echo 45) \
       EXPECT="${EXPECT_THREAD:-pass}" python3 "$HERE/check.py" "$kind" "$id"; then
      [ $n -gt 1 ] && echo "passed on attempt $n"
      return 0
    fi
  done
  cluster_diag "$label"
  rc=1
}
warm() { # ns...: untagged traffic so connections and pod lookups exist before the tagged request
  for ns in "$@"; do
    for _ in 1 2 3; do send "$ns" "warm-$RANDOM" || true; done
  done
}

case "${1:-}" in
core)
  hub
  deploy go-fwd  "$GO_IMG"   true  0 false
  deploy go-drop "$GO_IMG"   false 0 false
  deploy go-conc "$GO_IMG"   false 400 false
  deploy java-drop "$JAVA_IMG" false 0 false
  for ns in go-fwd go-drop go-conc java-drop; do ready $ns; done
  warm go-fwd go-drop java-drop go-conc
  sleep 10

  try_case "1. Go, header forwarded"                       header      go-fwd
  try_case "2. Go, header dropped at svc-b"                containment go-drop
  try_case "3. Java blocking server, header dropped"       thread      java-drop

  ids=(); for i in $(seq 1 20); do ids+=("conc-$i-$RANDOM"); done
  # all 20 in flight at once from inside one pod
  kubectl -n go-conc exec client -- sh -c '
    for id in '"${ids[*]}"'; do
      curl -s -o /dev/null -X POST -H "X-App-Req: $id" -H "X-Test-Id: $id" http://svc-a:8080/work &
    done; wait'
  run "5. 20 concurrent tagged requests, svc-b drops the header" python3 "$HERE/check.py" concurrency x "${ids[@]}"
  [ $rc -ne 0 ] && cluster_diag "core run"
  ;;
otel)
  hub
  kubectl create namespace java-otel --dry-run=client -o yaml | kubectl apply -f -
  kubectl apply -f "$HERE/instrumentation.yaml"
  deploy java-otel "$JAVA_IMG" false 0 true
  ready java-otel
  # the injected pods must carry the agent, or the case proves nothing
  kubectl -n java-otel get pod -l app=svc-b -o jsonpath='{.items[0].spec.initContainers[*].name}' | grep -q opentelemetry-auto-instrumentation
  warm java-otel
  sleep 10
  tid=$(openssl rand -hex 16)
  send java-otel "otel-$tid" -H "traceparent: 00-$tid-$(openssl rand -hex 8)-01"
  run "4. OpenTelemetry Operator + Java agent, journeyHeaders=traceparent, svc-b drops X-Test-Id" \
    python3 "$HERE/check.py" otel "$tid"
  if [ $rc -ne 0 ]; then
    cluster_diag "otel run"
    {
      for d in svc-a svc-b; do
        echo "--- $d: env and startup log"
        kubectl -n java-otel get pod -l app=$d -o jsonpath='{.items[0].spec.containers[0].env[?(@.name=="JAVA_TOOL_OPTIONS")].value}{"\n"}{.items[0].spec.initContainers[*].image}{"\n"}' 2>&1
        kubectl -n java-otel logs -l app=$d --tail=12 2>&1
      done
    } | ann "otel run: java pods"
  fi
  ;;
*) echo "usage: $0 core|otel" >&2; exit 2 ;;
esac
exit $rc
