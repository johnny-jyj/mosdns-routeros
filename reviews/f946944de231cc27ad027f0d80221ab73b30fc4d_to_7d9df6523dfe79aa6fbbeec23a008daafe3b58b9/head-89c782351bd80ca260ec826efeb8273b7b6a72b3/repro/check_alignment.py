#!/usr/bin/env python3
"""Check a mosdns log produced with instrumentation-after-89c7823.patch.

For every ros-cost line that waited (modes waited / joined) or found nothing
to do (noop), each IP of its answer must have a ros-settle line that is not
later than the ros-cost line: the DNS response was released only after that
/32 had settled on the router. Log timestamps have millisecond resolution, so
1 ms of slack is allowed.

Usage: check_alignment.py <mosdns log>
Exit status is 1 if any response was released early.
"""
import collections
import datetime
import json
import sys


def millis(stamp):
    t = datetime.datetime.strptime(stamp, "%Y-%m-%dT%H:%M:%S.%fZ")
    return t.timestamp() * 1000


settled = {}  # ip -> earliest ros-settle time
states = collections.Counter()
costs = []
ref_timeouts = []
for line in open(sys.argv[1]):
    parts = line.rstrip("\n").split("\t")
    kind = next((p for p in parts[2:] if p in ("ros-cost", "ros-settle", "ref-timeout")), None)
    if kind is None:
        continue
    when, fields = millis(parts[0]), json.loads(parts[-1])
    if kind == "ros-settle":
        settled[fields["ip"]] = min(when, settled.get(fields["ip"], when))
        states[fields["state"]] += 1
    elif kind == "ros-cost":
        costs.append((when, fields))
    else:
        ref_timeouts.append(fields)

print("ros-cost by mode:", dict(collections.Counter(f["mode"] for _, f in costs)))
print("settled IPs:", len(settled), "by final state (1 = synced):", dict(states))

early = 0
for when, f in costs:
    if f["mode"] not in ("waited", "joined", "noop"):
        continue
    for ip in f["ip_list"]:
        if ip not in settled:
            print("NO SETTLE", f["mode"], f["qname"], ip)
            early += 1
        elif when + 1 < settled[ip]:
            print("EARLY", f["mode"], f["qname"], ip, f"{settled[ip] - when:.0f} ms before its route settled")
            early += 1
print("responses released before their routes settled:", early)

print("ref-timeout (AAAA passed after prefer_ipv4's 500ms):", len(ref_timeouts),
      "of which with records:", sum(1 for f in ref_timeouts if f.get("answers", 0) > 0))
sys.exit(1 if early else 0)
