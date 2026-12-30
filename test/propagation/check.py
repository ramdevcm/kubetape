#!/usr/bin/env python3
# SPDX-License-Identifier: Apache-2.0
"""Assertions on GET /api/journeys/{id} for the propagation e2e.

usage: check.py CASE JOURNEY_ID [REQ_ID ...]     env HUB=http://localhost:8080
cases: header | containment | thread | otel | concurrency
Exit 0 pass, 1 fail. Prints the journey JSON on failure.
"""
import json, os, sys, time, urllib.request, urllib.error

HUB = os.environ.get("HUB", "http://localhost:8080")


def get(jid):
    try:
        with urllib.request.urlopen(f"{HUB}/api/journeys/{jid}", timeout=10) as r:
            return json.load(r)
    except urllib.error.HTTPError:
        return None


def wait(jid, want_steps, secs=60):
    """Poll until the journey has at least want_steps steps, or time runs out."""
    end, last = time.time() + secs, None
    while time.time() < end:
        last = get(jid) or last
        if last and len(last.get("steps") or []) >= want_steps:
            time.sleep(3)  # let late containment/stragglers settle
            return get(jid) or last
        time.sleep(2)
    return last


def name(wl):  # "ns/svc-b" or "svc-b-6f7d9-xyz" -> "svc-b"
    base = (wl or "").split("/")[-1]
    return "-".join(base.split("-")[:2])


def app_req(step):
    h = ((step.get("event") or {}).get("request") or {}).get("headers") or {}
    for k, v in h.items():
        if k.lower() == "x-app-req":
            return v
    return None


def attrs(j):
    out = {}
    for s in j.get("steps") or []:
        out[s["attribution"]] = out.get(s["attribution"], 0) + 1
    return out


def fail(msg, j):
    print("FAIL:", msg)
    print(json.dumps(j, indent=1)[:6000] if j else "(journey not found)")
    sys.exit(1)


def main():
    case, jid, reqs = sys.argv[1], sys.argv[2], sys.argv[3:]
    if case == "concurrency":
        return concurrency(reqs)
    j = wait(jid, 3)
    if not j:
        fail("journey never appeared", j)
    steps = j["steps"]
    a = attrs(j)
    print(f"{case}: steps={len(steps)} attribution={a} unattributed={j.get('unattributed')}")
    if len(steps) != 3:
        fail(f"want 3 steps, got {len(steps)}", j)
    if case in ("header", "otel"):
        if a != {"header": 3}:
            fail(f"want all 3 steps attributed by header, got {a}", j)
    elif case == "containment":
        if a != {"header": 2, "containment": 1}:
            fail(f"want 2 header + 1 containment, got {a}", j)
        c = [s for s in steps if s["attribution"] == "containment"][0]
        if name(c["caller"]) != "svc-b" or name(c["service"]) != "svc-c":
            fail(f"containment step should be svc-b -> svc-c, got {c['caller']} -> {c['service']}", j)
    elif case == "thread":
        # Thread attribution is a backend change that may not have landed.
        # EXPECT=xfail (default) reports instead of failing; EXPECT=pass is strict.
        third = [s for s in steps if s["attribution"] not in ("header",)]
        ok = len(third) == 1 and third[0]["attribution"] == "thread"
        if ok:
            print("PASS (thread attribution works)" + (" - XPASS: flip EXPECT to pass" if os.environ.get("EXPECT", "xfail") == "xfail" else ""))
            return
        if os.environ.get("EXPECT", "xfail") == "xfail":
            print(f"XFAIL (expected until thread attribution lands): non-header steps={[s['attribution'] for s in third]}")
            return
        fail("want svc-b -> svc-c attributed by thread", j)
    print("PASS")


def concurrency(reqs):
    """N tagged requests overlap while svc-b drops the header. A step may be
    missing (counted as unattributed) but must NEVER sit in another request's journey."""
    wrong, missing, unattr, contained, hdr = [], 0, 0, 0, 0
    for r in reqs:
        j = wait(r, 2, secs=60)
        if not j:
            print("FAIL: journey", r, "never appeared"); sys.exit(1)
        unattr += j.get("unattributed") or 0
        for s in j["steps"]:
            owner = app_req(s)
            if s["attribution"] == "header":
                hdr += 1
            elif s["attribution"] == "containment":
                contained += 1
            if owner is not None and owner != r:
                wrong.append((r, owner, s["caller"], s["service"], s["attribution"]))
        if len(j["steps"]) < 3:
            missing += 1
    print(f"concurrency: journeys={len(reqs)} header_steps={hdr} contained={contained} "
          f"unattributed_total={unattr} journeys_missing_a_step={missing}")
    if wrong:
        print(f"FAIL: {len(wrong)} step(s) attributed to the WRONG journey (journey, real request, caller, service, how):")
        for w in wrong[:20]:
            print("  ", w)
        sys.exit(1)
    print("PASS: no cross-journey attribution")


main()
