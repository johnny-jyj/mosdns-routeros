#!/usr/bin/env python3
"""Re-introduce one specific defect into pool.go at 89c7823.

Used to show that the tests added with the fix fail when the fix is broken in
the ways that matter. Each mutation is a single textual replacement; the
script fails if the expected text is not found exactly once.

Usage (from the repository root, on a clean checkout of 89c7823):

    F=plugin/executable/routeros/pool.go
    cp $F /tmp/pool.go.good
    for m in A B C D E; do
        cp /tmp/pool.go.good $F
        python3 <this file> $F $m
        go test -race -count=3 ./plugin/executable/routeros/ | grep -E '^(--- FAIL|ok)'
    done
    cp /tmp/pool.go.good $F

Mutations:
  A  the original bug: a query that finds an IP in flight gets nothing to wait for
  B  the completion channel is closed in an earlier critical section than the
     one that moves the entry out of stateInflight
  C  an add whose entry was orphaned by Flush never closes its channel
  D  a set that hands over to a re-add closes the channel before the re-add
  E  a set whose entry was orphaned by Flush never closes its channel
"""
import sys

path, which = sys.argv[1], sys.argv[2]
src = open(path).read()


def replace(old, new):
    global src
    assert src.count(old) == 1, (which, src.count(old))
    src = src.replace(old, new)


if which == "A":
    replace("\tif ch := p.flights[ip]; ch != nil {\n\t\t*waits = append(*waits, ch)\n\t}\n", "")
elif which == "B":
    replace(
        "\t\t\torphan := false\n\t\t\tp.mu.Lock()\n\t\t\tif a.e.state == stateInflight && p.dyn[a.e.ip] == a.e {\n"
        "\t\t\t\tswitch {\n\t\t\t\tcase err == nil:\n\t\t\t\t\ta.e.id, a.e.state = id, stateSynced",
        "\t\t\torphan := false\n\t\t\tp.mu.Lock()\n\t\t\tp.settleLocked(a)\n\t\t\tp.mu.Unlock()\n\t\t\tp.mu.Lock()\n"
        "\t\t\tif a.e.state == stateInflight && p.dyn[a.e.ip] == a.e {\n"
        "\t\t\t\tswitch {\n\t\t\t\tcase err == nil:\n\t\t\t\t\ta.e.id, a.e.state = id, stateSynced",
    )
elif which == "C":
    replace(
        "\t\t\t\torphan = true\n\t\t\t}\n\t\t\tp.settleLocked(a)\n",
        "\t\t\t\torphan = true\n\t\t\t}\n\t\t\tif !orphan {\n\t\t\t\tp.settleLocked(a)\n\t\t\t}\n",
    )
elif which == "D":
    replace("\t\t\tif !readd {\n\t\t\t\tp.settleLocked(a)\n\t\t\t}\n", "\t\t\tp.settleLocked(a)\n")
elif which == "E":
    replace(
        "\t\t\tif !readd {\n\t\t\t\tp.settleLocked(a)\n\t\t\t}\n",
        "\t\t\tif !readd && a.e.state != stateInflight {\n\t\t\t\tp.settleLocked(a)\n\t\t\t}\n",
    )
else:
    sys.exit(f"unknown mutation {which}")
open(path, "w").write(src)
