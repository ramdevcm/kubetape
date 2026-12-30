#!/usr/bin/env python3
"""Snapshot cumulative CPU and memory per pod and per node from the kubelet stats
summary (no metrics-server needed, and exact counters instead of sampled rates).

usage: snap.py <out.json>

Node-level CPU is the cluster-wide cost including work the kernel does on behalf
of capture (eBPF programs run in the context of the application's own syscalls,
so they are charged to the app, not to the capture tool's pod).
"""
import json
import subprocess
import sys


def kubectl(*args):
    return subprocess.run(["kubectl", *args], check=True, capture_output=True, text=True).stdout


def main(out):
    nodes = [n["metadata"]["name"] for n in json.loads(kubectl("get", "nodes", "-o", "json"))["items"]]
    snap = {"pods": {}, "nodes": {}}
    for n in nodes:
        s = json.loads(kubectl("get", "--raw", f"/api/v1/nodes/{n}/proxy/stats/summary"))
        cpu = s["node"]["cpu"]
        snap["nodes"][n] = {"cpu_ns": cpu["usageCoreNanoSeconds"], "time": cpu["time"],
                            "mem_bytes": s["node"]["memory"]["workingSetBytes"]}
        for p in s.get("pods", []):
            ref = p["podRef"]
            c = p.get("cpu", {})
            if "usageCoreNanoSeconds" not in c:
                continue
            snap["pods"][f'{ref["namespace"]}/{ref["name"]}'] = {
                "cpu_ns": c["usageCoreNanoSeconds"], "time": c["time"],
                "mem_bytes": p.get("memory", {}).get("workingSetBytes", 0)}
    json.dump(snap, open(out, "w"))


if __name__ == "__main__":
    main(sys.argv[1])
