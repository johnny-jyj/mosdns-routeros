#!/usr/bin/env python3
"""The hosts of huawei_hosts.txt one after the other, each on a cold pool.

burst_hosts.py resolves all 25 at once. RouterOS then answers the queued adds
in batches, and most routes are in the switch chip by the time their reply
comes back. Opening a single new site is the other case: one name, its add
returns alone, and the answer is released right behind it. This script does
that 25 times: A and AAAA to the local mosdns, connect to the first address
the moment the A answer arrives, TLS, read the response header. TCP is bound
to enp1s0f1np1 by waterfall.fetch_one; the socket timeout there is 8 seconds.

A host whose addresses were already written for an earlier host in the list
is a pool hit (dns about 1 ms) and is marked "warm".
"""
import importlib.util
import sys
import time
from pathlib import Path

here = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("wf", here / "waterfall.py")
wf = importlib.util.module_from_spec(spec)
spec.loader.exec_module(wf)

hosts = (here / "huawei_hosts.txt").read_text().split()
pause = float(sys.argv[1]) if len(sys.argv) > 1 else 0.3
print("seq start", time.strftime("%H:%M:%S"), "hosts", len(hosts))
t0 = time.perf_counter()
rows = []
print(f"{'dns':>6} {'conn':>6} {'tls':>6} {'ttfb':>6} {'rtx':>4} {'n':>2} {'st':>4} {'':4} {'ip':<15} host")
for h in hosts:
    row, _ = wf.fetch_one("127.0.0.1", 5353, f"https://{h}/", "probe")
    rows.append(row)
    err = (" ERR " + row["error"]) if row["error"] else ""
    cold = "cold" if (row["dns_ms"] or 0) >= 10 else "warm"
    print(
        f"{(row['dns_ms'] or 0):6.0f} {(row['connect_ms'] or 0):6.0f} {(row['tls_ms'] or 0):6.0f} "
        f"{(row['ttfb_ms'] or 0):6.0f} {str(row['retrans']):>4} {row['nips']:2d} {str(row['code'] or '-'):>4} "
        f"{cold} {str(row['ip']):<15} {h}{err}",
        flush=True,
    )
    time.sleep(pause)
wall = (time.perf_counter() - t0) * 1000
cold_rows = [r for r in rows if (r["dns_ms"] or 0) >= 10]
print(f"seq wall {wall:.0f} ms")
print(
    f"cold {len(cold_rows)}  cold errors {sum(1 for r in cold_rows if r['error'])}  "
    f"errors {sum(1 for r in rows if r['error'])}  "
    f"cold dns median {sorted((r['dns_ms'] or 0) for r in cold_rows)[len(cold_rows)//2] if cold_rows else 0:.0f}  "
    f"cold dns max {max(((r['dns_ms'] or 0) for r in cold_rows), default=0):.0f}"
)
