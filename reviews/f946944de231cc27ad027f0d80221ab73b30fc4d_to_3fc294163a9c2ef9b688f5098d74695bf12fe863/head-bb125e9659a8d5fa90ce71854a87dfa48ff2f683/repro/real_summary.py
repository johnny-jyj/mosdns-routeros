#!/usr/bin/env python3
"""One line per kind of real_round.sh run: connections, failures, slow ones.

  real_summary.py [runs dir]
"""
import collections
import glob
import os
import re
import sys

d = sys.argv[1] if len(sys.argv) > 1 else os.path.join(os.path.dirname(os.path.abspath(__file__)), "runs")
agg = collections.OrderedDict()
for path in sorted(glob.glob(os.path.join(d, "*-[0-9]-*.txt"))):
    m = re.match(r"(seq|burst)(\d)-(before|after|d100)-(\d+)-(\d)-(seq|burst|again)\.txt$", os.path.basename(path))
    if not m:
        continue
    kind, gw, who, run, _, step = m.groups()
    key = (f"gw 192.168.{gw}.1", {"seq": "one host at a time, cold", "burst": "25 hosts at once, cold", "again": "25 hosts at once, routes in place"}[step], who)
    a = agg.setdefault(key, dict(runs=0, bad_runs=0, conns=0, cold=0, err=0, cold_err=0, slow=0, rtx=0, dns=[], hosts=collections.Counter(), slowhosts=[]))
    a["runs"] += 1
    bad = False
    for line in open(path):
        f = line.split()
        if len(f) < 8 or not f[0].isdigit() or not f[1].isdigit():
            continue
        dns, conn, tls = int(f[0]), int(f[1]), int(f[2])
        err = " ERR " in line
        cold = dns >= 10
        host = f[-3] if err else f[-1]
        a["conns"] += 1
        a["cold"] += cold
        if cold:
            a["dns"].append(dns)
        if err and f[-1] == "no-A":
            # The resolver behind mosdns answered without an A record (it
            # returns FORMERR now and then); nothing was connected.
            a["noa"] = a.get("noa", 0) + 1
        elif err:
            a["err"] += 1
            a["cold_err"] += cold
            a["hosts"][host + ":" + f[-1].replace("Error", "")] += 1
            bad = True
        elif conn >= 900 or tls >= 900:
            a["slow"] += 1
            a["slowhosts"].append(f"{host} conn {conn} tls {tls} ({os.path.basename(path).split('-')[2]}-{run})")
        if f[4].isdigit() and int(f[4]) > 0:
            a["rtx"] += 1
    a["bad_runs"] += bad
for (gw, step, who), a in agg.items():
    dns = sorted(a["dns"])
    med = dns[len(dns) // 2] if dns else 0
    print(f"{gw} | {step} | {who}: runs {a['runs']}, runs with a failure {a['bad_runs']}, connections {a['conns']} (cold {a['cold']}), "
          f"failed {a['err']}, no A record from the resolver {a.get('noa', 0)}, completed but connect or TLS over 0.9 s {a['slow']}, with retransmissions {a['rtx']}, cold dns median {med} max {dns[-1] if dns else 0} ms")
    if a["hosts"]:
        print("     failed: " + ", ".join(f"{h} x{n}" for h, n in a["hosts"].most_common()))
    for s in a["slowhosts"]:
        print("     slow:   " + s)
