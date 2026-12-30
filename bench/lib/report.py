#!/usr/bin/env python3
"""Aggregate bench runs into results.json and results.md.

usage: report.py <runs-dir> <out-dir>

Each run directory is <setup>__<rate>__<rep>/ with start.json, end.json (snap.py)
and k6.json (the load generator's summary). Medians are taken over repetitions.
"""
import glob
import json
import os
import statistics
import sys
from datetime import datetime

TOOL_NS = {"kubetape": "kubetape", "kubetape-tagged": "kubetape", "reference": "reference"}


def ts(s):
    s = s.rstrip("Z")
    if "." in s:
        head, frac = s.split(".")
        s = head + "." + frac[:6]
        return datetime.fromisoformat(s).timestamp()
    return datetime.fromisoformat(s).timestamp()


def cpu_cores(a, b, keys):
    total = 0.0
    for k in keys:
        if k in a and k in b:
            dt = ts(b[k]["time"]) - ts(a[k]["time"])
            if dt > 0:
                total += (b[k]["cpu_ns"] - a[k]["cpu_ns"]) / 1e9 / dt
    return total


def load_run(d):
    setup, rate, rep = os.path.basename(d).split("__")
    start = json.load(open(f"{d}/start.json"))
    end = json.load(open(f"{d}/end.json"))
    k6 = json.load(open(f"{d}/k6.json"))
    tool_ns = TOOL_NS.get(setup)
    tool_pods = [k for k in end["pods"] if tool_ns and k.startswith(tool_ns + "/")]
    app_pods = [k for k in end["pods"] if k.startswith("bench/") and "/k6-" not in k]
    return {
        "setup": setup, "rate": int(rate), "rep": int(rep),
        "p50_ms": k6["p50_ms"], "p99_ms": k6["p99_ms"], "rps": k6["rps"],
        "failed_ratio": k6["failed_ratio"], "dropped_iterations": k6["dropped_iterations"],
        "tool_cpu_cores": cpu_cores(start["pods"], end["pods"], tool_pods),
        "tool_mem_mib": sum(end["pods"][k]["mem_bytes"] for k in tool_pods) / 2**20,
        "app_cpu_cores": cpu_cores(start["pods"], end["pods"], app_pods),
        "cluster_cpu_cores": cpu_cores(start["nodes"], end["nodes"], list(end["nodes"])),
    }


def med(vals):
    vals = [v for v in vals if v is not None]
    return statistics.median(vals) if vals else None


def main(runs_dir, out_dir):
    runs = [load_run(d) for d in sorted(glob.glob(f"{runs_dir}/*__*__*")) if os.path.exists(f"{d}/k6.json")]
    groups = {}
    for r in runs:
        groups.setdefault((r["setup"], r["rate"]), []).append(r)
    summary = []
    for (setup, rate), rs in sorted(groups.items(), key=lambda x: (x[0][1], x[0][0] != "baseline", x[0][0])):
        summary.append({"setup": setup, "rate": rate, "repeats": len(rs),
                        **{k: med([r[k] for r in rs]) for k in
                           ("p50_ms", "p99_ms", "rps", "failed_ratio", "dropped_iterations", "tool_cpu_cores",
                            "tool_mem_mib", "app_cpu_cores", "cluster_cpu_cores")}})
    base = {s["rate"]: s for s in summary if s["setup"] == "baseline"}
    for s in summary:
        b = base.get(s["rate"])
        if b and s["setup"] != "baseline":
            s["added_p50_ms"] = s["p50_ms"] - b["p50_ms"]
            s["added_p99_ms"] = s["p99_ms"] - b["p99_ms"]
            s["added_cluster_cpu_cores"] = s["cluster_cpu_cores"] - b["cluster_cpu_cores"]
    os.makedirs(out_dir, exist_ok=True)
    json.dump({"summary": summary, "runs": runs}, open(f"{out_dir}/results.json", "w"), indent=2)

    def f(v, nd=2):
        return "n/a" if v is None else f"{v:.{nd}f}"

    lines = ["| setup | rate (req/s) | p50 ms | p99 ms | added p50 | added p99 | tool CPU (cores) | tool mem (MiB) | cluster CPU added (cores) | errors | dropped |",
             "|---|---|---|---|---|---|---|---|---|---|---|"]
    for s in summary:
        lines.append("| {} | {} | {} | {} | {} | {} | {} | {} | {} | {} | {} |".format(
            s["setup"], s["rate"], f(s["p50_ms"]), f(s["p99_ms"]),
            f(s.get("added_p50_ms")), f(s.get("added_p99_ms")), f(s["tool_cpu_cores"], 3),
            f(s["tool_mem_mib"], 0), f(s.get("added_cluster_cpu_cores"), 3),
            f(s["failed_ratio"], 4), f(s["dropped_iterations"], 0)))
    notes = ["", "Medians over repetitions. 'added' = setup minus baseline at the same rate.",
             "'cluster CPU added' is the node-level difference and includes in-kernel capture work that is charged to the application, not the tool's pod.",
             "Runs on a shared CI runner are noisy: trust the ordering and rough size, not the third digit."]
    open(f"{out_dir}/results.md", "w").write("\n".join(lines + notes) + "\n")


if __name__ == "__main__":
    main(sys.argv[1], sys.argv[2])
