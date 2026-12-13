#!/usr/bin/env python3
"""Cold parallel probe of the hosts in huawei_hosts.txt.

DNS goes to 127.0.0.1:5353 (the local mosdns). TCP is bound to
enp1s0f1np1 by waterfall.fetch_one. A and AAAA are sent together.
"""
import importlib.util
import time
from concurrent.futures import ThreadPoolExecutor, as_completed
from pathlib import Path

here = Path(__file__).resolve().parent
spec = importlib.util.spec_from_file_location("wf", here / "waterfall.py")
wf = importlib.util.module_from_spec(spec)
spec.loader.exec_module(wf)

hosts = (here / "huawei_hosts.txt").read_text().split()
urls = [f"https://{h}/" for h in hosts]
print("burst start", time.strftime("%H:%M:%S"), "hosts", len(urls))
t0 = time.perf_counter()
rows = []
with ThreadPoolExecutor(max_workers=len(urls)) as ex:
    futs = [ex.submit(wf.fetch_one, "127.0.0.1", 5353, u, "probe") for u in urls]
    for fut in as_completed(futs):
        row, _ = fut.result()
        rows.append(row)
wall = (time.perf_counter() - t0) * 1000
print(f"burst wall {wall:.0f} ms")
print(f"{'dns':>6} {'conn':>6} {'tls':>6} {'ttfb':>6} {'rtx':>4} {'n':>2} {'st':>4} {'ip':<15} host")
for r in sorted(rows, key=lambda r: -(r["dns_ms"] or 0)):
    err = (" ERR " + r["error"]) if r["error"] else ""
    conn = r["connect_ms"] or 0
    tls = r["tls_ms"] or 0
    ttfb = r["ttfb_ms"] or 0
    print(
        f"{(r['dns_ms'] or 0):6.0f} {conn:6.0f} {tls:6.0f} {ttfb:6.0f} "
        f"{str(r['retrans']):>4} {r['nips']:2d} {str(r['code'] or '-'):>4} {str(r['ip']):<15} {r['host']}{err}"
    )
dns = [r["dns_ms"] or 0 for r in rows]
conn = [r["connect_ms"] or 0 for r in rows if r["connect_ms"] is not None]
print(
    f"dns max {max(dns):.0f}  dns median {sorted(dns)[len(dns)//2]:.0f}  "
    f"conn max {max(conn) if conn else 0:.0f}  errors {sum(1 for r in rows if r['error'])}"
)
