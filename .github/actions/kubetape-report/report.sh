#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
# Fetch the journey for each failed test id from the hub, optionally replay it,
# and write a compact markdown report to the job summary and one PR comment.
# Inputs arrive as environment variables (never spliced into the script):
#   HUB_URL TEST_IDS REPLAY_TARGET HUB_USER HUB_PASSWORD WAIT_SECONDS
#   REPLAY_TIMEOUT COMMENT GITHUB_TOKEN PR_NUMBER
# The report never fails the job: a broken report must not hide the test failure.
set -uo pipefail

hub=${HUB_URL:-}
hub=${hub%/}
wait_s=${WAIT_SECONDS:-30}
replay_s=${REPLAY_TIMEOUT:-120}
out=${REPORT_FILE:-${RUNNER_TEMP:-/tmp}/kubetape-report.md}
marker='<!-- kubetape-report -->'
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT

auth=()
[ -n "${HUB_USER:-}" ] && auth=(-u "${HUB_USER}:${HUB_PASSWORD:-}")

warn() { echo "::warning title=kubetape-report::$*"; }

if [ -z "$hub" ] || [ -z "${TEST_IDS:-}" ]; then
  warn "hub-url and test-ids are required"
  exit 0
fi

# journey: GET with a short retry, the hub may still be flushing the last events
get_journey() { # id file -> 0 ok, 1 not found, 2 error
  local enc end code
  enc=$(jq -rn --arg v "$1" '$v|@uri')
  end=$((SECONDS + wait_s))
  while :; do
    code=$(curl -s -o "$2" -w '%{http_code}' --max-time 20 ${auth[@]+"${auth[@]}"} "$hub/api/journeys/$enc") || code=000
    case "$code" in
      200) return 0 ;;
      404) [ "$SECONDS" -ge "$end" ] && return 1 ;;
      *) [ "$SECONDS" -ge "$end" ] && { echo "hub answered $code" >&2; return 2; } ;;
    esac
    sleep 3
  done
}

journey_md() { # file
  jq -r '
    def esc: tostring | gsub("[\r\n|`]"; " ") | .[0:120];
    def st: (.event.response.status // 0);
    def bad: (st >= 400 or st == 0);
    "### Journey `\(.id | esc)`",
    "\(.steps | length) steps across \(.services | length) services, \(.tagged) carried the header, \(.threaded // 0) linked by thread, \(.contained) by timing, \(.unattributed) left unattributed, span \(.spanMs | round) ms",
    "",
    ( [.steps[] | select(bad)] | first // null
      | if . == null then "No failing hop recorded."
        else "**First failing hop:** step \(.seq), `\(.event.request.method) \(.event.request.path | esc)`, \(.caller | esc) → \(.service | esc), status \(if st == 0 then "none" else st end)"
        end ),
    ( [.steps[] | select(bad) | .seq] | if length > 1 then "Failing hops: " + (map("#\(.)") | join(", ")) else empty end ),
    "",
    "| # | hop | request | status | ms | link |",
    "|--:|---|---|--:|--:|---|",
    ( .steps[] | "| \(.seq) | \(.caller | esc) → \(.service | esc) | `\(.event.request.method) \(.event.request.path | esc)` | \(if st == 0 then "-" else st end) | \(.event.durationMs | round) | \(.attribution) |" )
  ' "$1"
}

replay_md() { # file
  jq -r '
    def esc: tostring | gsub("[\r\n|`]"; " ") | .[0:160];
    "**Replay** `\(.id)` against `\(.target | esc)`: **\(.status)**, \(.passed) passed, \(.failed) failed",
    ( [.steps[] | select(.pass | not)] as $f
      | if ($f | length) == 0 then empty else
          "", "| # | request | recorded | got | difference |", "|--:|---|--:|--:|---|",
          ( $f[] | "| \(.seq) | `\(.method) \(.path | esc)` | \(.statusRecorded) | \(.statusGot) | \((.error // ((.diffs // []) | join("; "))) | esc) |" )
        end )
  ' "$1"
}

run_replay() { # id file -> 0 ok
  local enc body code run end
  enc=$(jq -rn --arg v "$1" '$v|@uri')
  if [ -n "${REPLAY_TARGET:-}" ]; then
    body=$(jq -n --arg t "$REPLAY_TARGET" '{target:$t}')
  else
    body='{}'
  fi
  code=$(curl -s -o "$tmp/start.json" -w '%{http_code}' --max-time 30 ${auth[@]+"${auth[@]}"} \
    -H 'Content-Type: application/json' -d "$body" "$hub/api/journeys/$enc/replay") || code=000
  if [ "$code" != 202 ]; then
    echo "replay not started (hub answered $code): $(head -c 300 "$tmp/start.json" 2>/dev/null)" >&2
    return 1
  fi
  run=$(jq -r .id "$tmp/start.json")
  end=$((SECONDS + replay_s))
  while [ "$SECONDS" -lt "$end" ]; do
    curl -sf --max-time 20 ${auth[@]+"${auth[@]}"} "$hub/api/replays/$run" -o "$2" || { sleep 2; continue; }
    [ "$(jq -r .status "$2")" != running ] && return 0
    sleep 2
  done
  echo "replay $run still running after ${replay_s}s" >&2
  return 1
}

{
  echo "$marker"
  echo "## Kubetape: what happened across services"
  echo
} > "$out"

n=0
for id in $(printf '%s' "$TEST_IDS" | tr ',;' '  '); do
  n=$((n + 1))
  jf="$tmp/j$n.json"
  get_journey "$id" "$jf"
  rc=$?
  if [ $rc -eq 1 ]; then
    printf '### Journey `%s`\nThe hub has no journey with this id. Check that the test sent the header the hub groups by (`KUBETAPE_JOURNEY_HEADERS`) and that the agent forwards it.\n\n' "$(printf '%s' "$id" | tr -d '`\r\n' | cut -c1-120)" >> "$out"
    continue
  elif [ $rc -ne 0 ]; then
    warn "could not read journey from $hub"
    printf '### Journey `%s`\nThe hub could not be reached or refused the request.\n\n' "$(printf '%s' "$id" | tr -d '`\r\n' | cut -c1-120)" >> "$out"
    continue
  fi
  { journey_md "$jf"; echo; } >> "$out"
  if [ -n "${REPLAY_TARGET:-}" ] || [ "${REPLAY:-false}" = true ]; then
    rf="$tmp/r$n.json"
    if run_replay "$id" "$rf"; then
      { replay_md "$rf"; echo; } >> "$out"
    else
      echo "**Replay** did not complete; see the job log." >> "$out"
      echo "" >> "$out"
    fi
  fi
done

# a PR comment has a 65536 character limit
if [ "$(wc -c < "$out")" -gt 60000 ]; then
  head -c 59000 "$out" > "$tmp/cut.md"
  { cat "$tmp/cut.md"; printf '\n\n_Report cut; the full text is in the job summary._\n'; } > "$out"
fi

cat "$out"
[ -n "${GITHUB_STEP_SUMMARY:-}" ] && cat "$out" >> "$GITHUB_STEP_SUMMARY"
[ -n "${GITHUB_OUTPUT:-}" ] && echo "report=$out" >> "$GITHUB_OUTPUT"

# one comment per pull request, updated in place
if [ "${COMMENT:-true}" = true ] && [ -n "${GITHUB_TOKEN:-}" ]; then
  pr=${PR_NUMBER:-}
  if [ -z "$pr" ] && [ -n "${GITHUB_EVENT_PATH:-}" ] && [ -f "$GITHUB_EVENT_PATH" ]; then
    pr=$(jq -r '.pull_request.number // .number // empty' "$GITHUB_EVENT_PATH" 2>/dev/null)
    case "${GITHUB_EVENT_NAME:-}" in pull_request|pull_request_target) ;; *) [ -z "${PR_NUMBER:-}" ] && pr="" ;; esac
  fi
  api=${GITHUB_API_URL:-https://api.github.com}
  repo=${GITHUB_REPOSITORY:-}
  if [ -n "$pr" ] && [ -n "$repo" ]; then
    gh_api() { curl -sS --max-time 30 -H "Authorization: Bearer $GITHUB_TOKEN" -H 'Accept: application/vnd.github+json' -H 'X-GitHub-Api-Version: 2022-11-28' "$@"; }
    cid=$(gh_api "$api/repos/$repo/issues/$pr/comments?per_page=100" 2>/dev/null \
      | jq -r --arg m "$marker" '[.[]? | select((.body // "") | contains($m))] | first | .id // empty' 2>/dev/null)
    payload=$(jq -Rs '{body: .}' "$out")
    if [ -n "$cid" ]; then
      res=$(gh_api -X PATCH -d "$payload" "$api/repos/$repo/issues/comments/$cid" -o /dev/null -w '%{http_code}')
    else
      res=$(gh_api -X POST -d "$payload" "$api/repos/$repo/issues/$pr/comments" -o /dev/null -w '%{http_code}')
    fi
    case "$res" in
      200|201) ;;
      *) warn "could not post the PR comment (HTTP $res); the job needs pull-requests: write, and fork PRs get a read-only token" ;;
    esac
  fi
fi
exit 0
