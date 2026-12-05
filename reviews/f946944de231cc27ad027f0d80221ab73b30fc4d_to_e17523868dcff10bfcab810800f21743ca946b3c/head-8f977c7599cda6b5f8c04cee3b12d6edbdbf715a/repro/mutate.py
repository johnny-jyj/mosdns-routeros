#!/usr/bin/env python3
"""Mutation run for the fix in pkg/upstream/transport/conn_traditional.go.

Each mutation puts one defect into the fixed file, runs the tests of the
package (with the race detector) and reports which tests fail. The file is
restored afterwards.

    mutate.py <path to the mosdns-routeros checkout>
"""
import hashlib
import os
import re
import subprocess
import sys

repo = sys.argv[1]
path = os.path.join(repo, "pkg/upstream/transport/conn_traditional.go")
orig = open(path).read()

NOTIFY = """		select {
		case respNotify <- struct{}{}:
		default:
		}
"""
GIVE_UP = """		if r := dc.deleteQueueC(assignedQid); r != nil {
			pool.ReleaseBuf(r)
		}
"""
MUTATIONS = [
    ("1 the notify channel of a query has no buffer (the defect itself)",
     "c = make(chan struct{}, 1)", "c = make(chan struct{})"),
    ("2 a query that gives up stays in the queue",
     GIVE_UP, ""),
    ("3 a query takes a second reply",
     "if !ok || query.resp != nil {", "if !ok {"),
    ("4 a reply to a query that is not in the queue is taken",
     "if !ok || query.resp != nil {", "if _ = ok; query.resp != nil {"),
    ("5 removing a query leaves it in the queue",
     "\tquery := dc.queue[uint32(qid)]\n\tdelete(dc.queue, uint32(qid))\n", "\tquery := dc.queue[uint32(qid)]\n"),
    ("6 removing a query does not return its reply",
     "\treturn query.resp\n}", "\tquery.resp = nil\n\treturn query.resp\n}"),
    ("7 readLoop stores the reply and does not notify",
     NOTIFY, ""),
    ("8 readLoop releases a reply it has handed to a query",
     NOTIFY, NOTIFY + "\t\tpool.ReleaseBuf(r)\n"),
    ("9 the reply is stored in a copy of the queue entry only",
     "\tquery.resp = r\n\tdc.queue[uint32(qid)] = query\n", "\tquery.resp = r\n"),
]

caught = 0
try:
    for name, old, new in MUTATIONS:
        assert orig.count(old) == 1, f"mutation {name}: pattern found {orig.count(old)} times"
        open(path, "w").write(orig.replace(old, new))
        p = subprocess.run(
            ["go", "test", "-race", "-count=1", "-timeout", "120s", "./pkg/upstream/transport/"],
            cwd=repo, capture_output=True, text=True)
        out = p.stdout + p.stderr
        assert "[build failed]" not in out, f"mutation {name} does not build:\n{out}"
        failed = sorted(set(re.findall(r"^--- FAIL: (\S+)", out, re.M)))
        if "WARNING: DATA RACE" in out:
            failed.append("(race detector)")
        if "panic: test timed out" in out:
            failed.append("(test binary timed out)")
        elif "panic: " in out:
            failed.append("(panic: " + re.search(r"panic: (.*)", out).group(1)[:80] + ")")
        ok = p.returncode != 0
        caught += ok
        print(f"{'CAUGHT' if ok else 'MISSED'}  {name}\n        {', '.join(failed) if failed else '-'}", flush=True)
finally:
    open(path, "w").write(orig)

assert hashlib.sha256(open(path).read().encode()).hexdigest() == hashlib.sha256(orig.encode()).hexdigest()
print(f"{caught} of {len(MUTATIONS)} caught; file restored")
