# Overhead benchmark

Measures what capture costs on one fixed workload: CPU, memory, and added p50/p99 request latency, for

| setup | what runs |
|---|---|
| `baseline` | the demo app, no capture |
| `kubetape` | kubetape with `forward=all` (worst case: every call leaves the node) |
| `kubetape-tagged` | kubetape with its default `forward=tagged` |
| `reference` | optional: one third-party capture tool, installed from a Helm chart you supply |

**Status: written but never executed.** It was authored without Linux, Docker, kind or Helm available, so the first run may need small fixes. Do not publish numbers from a run you have not sanity-checked (see "Reading the results").

## What it runs

- **Cluster:** kind (1 control plane, 2 workers) on a GitHub-hosted runner. Versions are pinned in [`config.env`](config.env).
- **Workload:** [`app/server.py`](app/server.py), three services `web -> api -> data`, 2 replicas each, plain HTTP/1.1 with keep-alive on every hop (~1 KB responses). Stdlib Python in a pinned `python` image, code mounted from a ConfigMap, so there is nothing to build.
- **Load:** [k6](k6/load.js) as an in-cluster Job, `constant-arrival-rate` at fixed rates (default 100, 300, 600 req/s), a 10 s warm-up then a 60 s measured window, 3 repetitions. 1% of requests carry `X-Test-Id` (identical in every setup) so tagged mode has traffic to forward.
- **Metrics:** cumulative CPU and working-set memory per pod and per node from the kubelet stats summary, read before and after each window (`lib/snap.py`). No metrics-server, no sampling error. Latency from k6.

## Reproduce

Locally (needs docker, kind, kubectl, helm, python3, envsubst):

```sh
kind create cluster --name bench --config bench/kind.yaml --image "$(. bench/config.env; echo $KIND_NODE_IMAGE)"
docker build -f deploy/Dockerfile.tox   -t kubetape/tox:bench   .
docker build -f deploy/Dockerfile.agent -t kubetape/agent:bench .
kind load docker-image kubetape/tox:bench kubetape/agent:bench --name bench
export KUBETAPE_TOX_IMAGE=kubetape/tox:bench KUBETAPE_AGENT_IMAGE=kubetape/agent:bench
SETUPS="baseline kubetape kubetape-tagged" bench/run.sh      # results in bench/out/
```

On GitHub: Actions, **Overhead benchmark**, Run workflow. The artifact `bench-results` holds `results.json`, `results.md`, every raw snapshot and `environment.txt`; the table is also on the run summary page.

To include a third-party tool, fill the `reference_*` inputs (repo URL, chart, pinned version, extra `--set` args). It is installed into namespace `reference`; its pods are the "tool" in the table. Leave `reference_repo_url` and `reference_chart` empty to skip it. Configure it to watch the `bench` namespace only, so both tools see identical traffic.

## Reading the results

- **Tool CPU vs cluster CPU.** The eBPF programs run inside the application's own syscalls, so their cost is charged to the application, not to the capture agent's pod. `tool CPU` alone understates kubetape. Use `cluster CPU added` (node-level, minus baseline) as the honest total.
- **Shared runner.** The cluster, the app and the load generator share a 4-vCPU runner. Absolute latencies are inflated and noisy. The comparison between setups is meaningful; the third digit is not. Check `errors` and `dropped` are ~0, otherwise the rate saturated the runner and that row is not usable.
- **Warm-up and start-up.** Each window includes about 2 to 5 s of load-generator pod start-up. It is identical across setups, so it cancels in the differences.
- **Citing numbers.** Quote the median of a run you repeated on at least two days, state the kernel (`environment.txt`), the rate and the setup. For anything published, prefer a dedicated bare-metal or large-instance runner.
- **Not measured:** hub (`tox`) query latency, ClickHouse, ring-buffer drop rate under overload (see the agent's drop counters via `agent.metricsAddr`), TLS, HTTP/2.

## Files

```
bench/run.sh            orchestrator (install setup, run, snapshot, uninstall, report)
bench/config.env        pinned versions and run defaults
bench/kind.yaml         kind topology
bench/app/              demo services (server.py, app.yaml.tpl)
bench/k6/               load script and Job template
bench/lib/snap.py       kubelet stats snapshot
bench/lib/report.py     results.json + results.md
.github/workflows/bench.yml
```
