#!/usr/bin/env python3
"""Summarise chipcheck jsonl files: for a run made with hw_delay D, what a
larger delay would still have left uncovered.

  analyze.py <label>.jsonl ...

need_ms of an answer is how much longer it should have been held: the time
from its release to the last of its addresses being forwarded by the new
gateway. A hold of X more milliseconds covers the answers with need <= X.
"""
import collections
import json
import sys

for path in sys.argv[1:]:
    recs = [json.loads(l) for l in open(path)]
    ans = [r for r in recs if r["kind"] == "answer" and not r.get("err")]
    if not ans:
        continue
    mode = ans[0]["mode"]
    pages = collections.defaultdict(list)
    for r in ans:
        pages[r["round"]].append(r)
    need = sorted(r["need_ms"] for r in ans)
    addrs = [p for r in ans for p in r["probes"]]
    late_addr = [p for p in addrs if p["first_seq"] != 0]
    q = lambda v, p: v[min(len(v) - 1, int(p * len(v)))]
    print(f"== {path}: mode {mode}, {len(ans)} answers, {len(addrs)} addresses")
    print(f"   released early: {sum(1 for r in ans if r['late'])} answers ({100*sum(1 for r in ans if r['late'])/len(ans):.2f}%), {len(late_addr)} addresses; "
          f"with a reply from the old gateway after release: {sum(1 for p in addrs if p['old_seen'])}")
    print(f"   need per answer: p50 {q(need,.5):.1f}  p90 {q(need,.9):.1f}  p99 {q(need,.99):.1f}  p99.9 {q(need,.999):.1f}  max {need[-1]:.1f} ms")
    dns = sorted(r["dns_ms"] for r in ans)
    print(f"   dns: p50 {q(dns,.5):.0f}  p90 {q(dns,.9):.0f}  max {dns[-1]:.0f} ms")
    unit = "pages" if mode == "page" else "answers"
    groups = list(pages.values()) if mode == "page" else [[r] for r in ans]
    worst = sorted(max(r["need_ms"] for r in g) for g in groups)
    row = []
    for x in (0.5, 20, 50, 75, 100, 125, 150, 200, 250):
        n = sum(1 for w in worst if w > x)
        row.append(f">{x:g}: {n} ({100*n/len(worst):.2f}%)")
    print(f"   {unit} ({len(worst)}) with an answer still needing more than X ms:  " + "  ".join(row))
    print(f"   largest: {', '.join(f'{w:.1f}' for w in worst[-8:])}")
