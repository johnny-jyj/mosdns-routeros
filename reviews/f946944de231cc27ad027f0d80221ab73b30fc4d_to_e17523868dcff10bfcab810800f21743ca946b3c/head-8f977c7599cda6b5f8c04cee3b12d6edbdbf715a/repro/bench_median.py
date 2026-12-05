#!/usr/bin/env python3
"""Medians of `go test -bench` output: bench_median.py <before.txt> <after.txt>"""
import re
import statistics
import sys


def load(path):
    rows = {}
    for line in open(path):
        m = re.match(r"(Benchmark\S+)\s+(\d+)\s+([\d.]+) ns/op\s+(\d+) B/op\s+(\d+) allocs/op", line)
        if m:
            rows.setdefault(m.group(1), []).append((float(m.group(3)), int(m.group(4)), int(m.group(5))))
    return rows


a, b = load(sys.argv[1]), load(sys.argv[2])
print(f"{'benchmark':46} {'runs':>5} {'before ns/op':>14} {'after ns/op':>13} {'delta':>8}   {'B/op':>11} {'allocs/op':>10}   before min..max ns/op | after min..max ns/op")
for name in a:
    if name not in b:
        continue
    na, nb = [r[0] for r in a[name]], [r[0] for r in b[name]]
    ma, mb = statistics.median(na), statistics.median(nb)
    ba, bb = statistics.median(r[1] for r in a[name]), statistics.median(r[1] for r in b[name])
    aa, ab = statistics.median(r[2] for r in a[name]), statistics.median(r[2] for r in b[name])
    print(f"{name:46} {len(na):>2}/{len(nb):<2} {ma:14.1f} {mb:13.1f} {100*(mb-ma)/ma:+7.1f}%   {ba:>4.0f} -> {bb:<4.0f} {aa:>3.0f} -> {ab:<3.0f}   {min(na):.0f}..{max(na):.0f} | {min(nb):.0f}..{max(nb):.0f}")
