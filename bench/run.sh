#!/usr/bin/env bash
# Overhead benchmark orchestrator. See bench/README.md.
#
# Env (all optional, defaults in bench/config.env):
#   SETUPS                 space separated: baseline kubetape kubetape-tagged reference
#   RATES, DURATION, WARMUP, REPEATS   load shape
#   KUBETAPE_TOX_IMAGE, KUBETAPE_AGENT_IMAGE   images already loaded into the cluster
#   REFERENCE_REPO_URL, REFERENCE_CHART, REFERENCE_VERSION, REFERENCE_SET_ARGS
#       the third-party capture tool to compare against (a Helm chart). The
#       "reference" setup is skipped when REFERENCE_CHART is empty.
#   OUT                    output dir (default bench/out)
set -euo pipefail
cd "$(dirname "$0")/.."
# shellcheck disable=SC1091
source bench/config.env

SETUPS=${SETUPS:-"baseline kubetape kubetape-tagged reference"}
OUT=${OUT:-bench/out}
RUNS=$OUT/runs
mkdir -p "$RUNS"
export APP_IMAGE K6_IMAGE

log() { printf '\n== %s\n' "$*"; }

deploy_app() {
  log "deploying demo app"
  kubectl create namespace bench --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n bench create configmap bench-app --from-file=server.py=bench/app/server.py \
    --dry-run=client -o yaml | kubectl apply -f -
  kubectl -n bench create configmap bench-k6 --from-file=load.js=bench/k6/load.js \
    --dry-run=client -o yaml | kubectl apply -f -
  envsubst '${APP_IMAGE}' < bench/app/app.yaml.tpl | kubectl apply -f -
  for d in data api web; do kubectl -n bench rollout status deploy/$d --timeout=300s; done
}

install_tool() {
  case "$1" in
    baseline) ;;
    kubetape|kubetape-tagged)
      local fwd=all; [ "$1" = kubetape-tagged ] && fwd=tagged
      helm upgrade --install kubetape deploy/helm/kubetape -n kubetape --create-namespace --wait --timeout 10m \
        --set tox.image.fullImage="${KUBETAPE_TOX_IMAGE:?}" \
        --set agent.image.fullImage="${KUBETAPE_AGENT_IMAGE:?}" \
        --set image.pullPolicy=Never \
        --set agent.captureNamespaces='{bench}' \
        --set agent.forward="$fwd" \
        --set agent.hostNetwork=false ;;
    reference)
      helm repo add reference "${REFERENCE_REPO_URL:?}" >/dev/null
      helm repo update >/dev/null
      # shellcheck disable=SC2086
      helm upgrade --install reference "${REFERENCE_CHART:?}" ${REFERENCE_VERSION:+--version "$REFERENCE_VERSION"} \
        -n reference --create-namespace --wait --timeout 15m ${REFERENCE_SET_ARGS:-} ;;
  esac
  sleep 20 # let agents attach and settle before measuring
}

remove_tool() {
  case "$1" in
    kubetape|kubetape-tagged) helm uninstall kubetape -n kubetape --wait || true; kubectl delete ns kubetape --wait=true --ignore-not-found ;;
    reference) helm uninstall reference -n reference --wait || true; kubectl delete ns reference --wait=true --ignore-not-found ;;
  esac
}

run_k6() { # run_k6 <name> <rate> <duration>  -> prints the summary JSON
  local name=$1 rate=$2 dur=$3
  JOB=$name RATE=$rate RUN_DURATION=$dur envsubst '${JOB} ${K6_IMAGE} ${RATE} ${RUN_DURATION}' \
    < bench/k6/job.yaml.tpl | kubectl apply -f - >/dev/null
  kubectl -n bench wait --for=condition=complete "job/$name" --timeout=900s >/dev/null
  kubectl -n bench logs "job/$name" | grep '^BENCH_JSON ' | tail -1 | cut -c12-
}

measure() { # measure <setup> <rate> <rep>
  local setup=$1 rate=$2 rep=$3 d
  d=$RUNS/${setup}__${rate}__${rep}
  mkdir -p "$d"
  log "$setup rate=$rate rep=$rep: warm-up $WARMUP"
  run_k6 "k6-warm-${setup}-${rate}-${rep}" "$rate" "$WARMUP" >/dev/null
  log "$setup rate=$rate rep=$rep: measuring $DURATION"
  python3 bench/lib/snap.py "$d/start.json"
  run_k6 "k6-${setup}-${rate}-${rep}" "$rate" "$DURATION" > "$d/k6.json"
  python3 bench/lib/snap.py "$d/end.json"
  cat "$d/k6.json"
}

deploy_app
for setup in $SETUPS; do
  if [ "$setup" = reference ] && [ -z "${REFERENCE_CHART:-}" ]; then
    echo "skipping reference: REFERENCE_CHART not set"; continue
  fi
  log "setup: $setup"
  install_tool "$setup"
  for rate in $RATES; do
    for rep in $(seq 1 "$REPEATS"); do measure "$setup" "$rate" "$rep"; done
  done
  remove_tool "$setup"
  kubectl -n bench delete job --all --ignore-not-found >/dev/null
done

python3 bench/lib/report.py "$RUNS" "$OUT"
cat "$OUT/results.md"
