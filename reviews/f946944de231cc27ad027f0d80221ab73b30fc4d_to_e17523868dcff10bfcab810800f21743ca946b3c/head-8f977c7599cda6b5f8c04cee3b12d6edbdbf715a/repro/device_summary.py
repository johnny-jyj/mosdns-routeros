#!/usr/bin/env python3
"""Table of the device rounds: device_summary.py <directory with the outputs of device_round.sh>

Per round: the first (cold) burst_dns or burst_hosts of the process, and the
A queries of the whole process whose "query summary" says 0.9 s or more.
"""
import glob
import os
import re
import sys

d = sys.argv[1]


def dur(s):
    m = re.fullmatch(r"(?:(\d+)m)?([\d.]+)(µs|ms|s)", s)
    v = float(m.group(2)) * {"µs": 1e-3, "ms": 1, "s": 1000}[m.group(3)]
    return v + (int(m.group(1)) * 60000 if m.group(1) else 0)


print(f"{'round':28} {'A>=0.9s':>8} {'of':>4} | {'A med':>7} {'A max':>7} {'AAAA med':>8} {'AAAA max':>8} {'waited':>6} {'passed':>6} | {'tls wall':>8} {'tls err':>7} {'rtx':>3}  DATA RACE/panic")
for log in sorted(glob.glob(os.path.join(d, "*-mosdns.log"))):
    tag = os.path.basename(log)[: -len("-mosdns.log")]
    text = open(log).read()
    a = [dur(m) for m in re.findall(r'query summary.*"qtype": 1,.*"elapsed": "([^"]+)"', text)]
    slow = sum(1 for x in a if x >= 900)
    bad = text.count("DATA RACE") + len(re.findall(r"(?i)panic", text))
    cols = ["-"] * 6
    f = sorted(glob.glob(os.path.join(d, tag + "-*-burst_dns.txt")))
    first_dns = None
    if f:
        t = open(f[0]).read()
        if "A    median" in t and float(re.search(r"A    median ([\d.]+)", t).group(1)) > 50:  # a cold burst
            first_dns = t
    if first_dns:
        t = first_dns
        am, ax = re.search(r"A    median ([\d.]+) ms  max ([\d.]+)", t).groups()
        qm, qx = re.search(r"AAAA median ([\d.]+) ms  max ([\d.]+)", t).groups()
        waited = sum(1 for line in t.splitlines() if re.match(r"\s*[\d.]+\s+-?\d+\s+[\d.]+\s+-?\d+", line) and float(line.split()[2]) >= 450)
        passed = t.count("<-- AAAA passed")
        cols = [am, ax, qm, qx, str(waited), str(passed)]
    tls = ["-", "-", "-"]
    f = sorted(glob.glob(os.path.join(d, tag + "-*-burst_hosts.txt")))
    if f:
        t = open(f[0]).read()
        wall = re.search(r"burst wall (\d+)", t).group(1)
        errs = re.findall(r"(\S+) ERR (\S+)", t)
        rtx = sum(int(line.split()[4]) for line in t.splitlines()[3:] if len(line.split()) > 5 and line.split()[4].isdigit())
        tls = [wall, str(len(errs)) + ("" if not errs else " " + ",".join(f"{h}:{e}" for h, e in errs)), str(rtx)]
    print(f"{tag:28} {slow:>8} {len(a):>4} | {cols[0]:>7} {cols[1]:>7} {cols[2]:>8} {cols[3]:>8} {cols[4]:>6} {cols[5]:>6} | {tls[0]:>8} {tls[1]:>7} {tls[2]:>3}  {bad}")
