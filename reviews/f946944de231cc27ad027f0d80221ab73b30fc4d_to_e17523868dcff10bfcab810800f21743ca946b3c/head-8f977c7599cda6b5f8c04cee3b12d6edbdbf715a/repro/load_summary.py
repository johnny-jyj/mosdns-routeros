#!/usr/bin/env python3
"""Medians of load_forward.sh output: load_summary.py <file>...   (A = first binary, B = second)"""
import re
import statistics
import sys

for path in sys.argv[1:]:
    rows = {}
    for line in open(path):
        if line.startswith("#"):
            if "clients=" in line:
                print(line.strip())
            continue
        f = line.split()
        if len(f) < 4 or f[0] not in ("A", "B"):
            continue
        kv = dict(x.split("=") for x in f[3:])
        rows.setdefault((f[2], f[0]), []).append(kv)
    for (qt, side), rs in sorted(rows.items()):
        med = lambda k: statistics.median(float(r[k]) for r in rs)
        tot = lambda k: sum(int(r[k]) for r in rs)
        qps = sorted(float(r["qps"]) for r in rs)
        print(f"  {side} {qt:3} runs={len(rs)} qps median={med('qps'):.0f} (min {qps[0]:.0f}, max {qps[-1]:.0f})  p50us={med('p50us'):.0f} p99us={med('p99us'):.0f}  "
              f"cpu_ms_per_1000 median={med('cpu_ms_per_1000'):.2f}  replies>=1s total={tot('ge1s')}  timeouts total={tot('timeouts')}  errors total={tot('errors')}")
