#!/usr/bin/env python3
"""Re-introduce one defect into prefer_probe.go.

Each mutation is a single textual replacement that must match exactly once.
Usage: mutate_probe.py <path to prefer_probe.go> <mutation id>
"""
import sys

path, which = sys.argv[1], sys.argv[2]
src = open(path).read()


def replace(old, new):
    global src
    assert src.count(old) == 1, (which, src.count(old), old[:50])
    src = src.replace(old, new)


M = {
    # probe_done reports nothing: every decision waits for the end of the sequence
    "1": lambda: replace("\t\tv.report(msgAnsHasRR(r, v.prefer))\n", "\t\t_ = v\n"),
    # a second report is not ignored
    "2": lambda: replace("\tif v.state.CompareAndSwap(verdictOpen, state) {\n\t\tv.c <- has\n\t}",
                         "\tv.state.Store(state)\n\tv.c <- has"),
    # the original query carries the verdict too
    "3": lambda: (replace("\tqCtxOrg := qCtx.Copy()\n", "\tvar qCtxOrg *query_context.Context\n"),
                  replace("\tqCtxRef.StoreValue(verdictKey, v)\n",
                          "\tqCtxRef.StoreValue(verdictKey, v)\n\tqCtxOrg = qCtxRef.Copy()\n\tqCtxOrg.Q().Question[0].Qtype = qtype\n")),
    # a timeout that can never run out is accepted
    "4": lambda: replace("\t\tif d >= mosdnsQueryTimeout {", "\t\tif false {"),
    # a timeout that ran out counts as "has the preferred type"
    "5": lambda: replace("\tcase <-timer.C:\n\t\treturn false, nil", "\tcase <-timer.C:\n\t\treturn true, nil"),
    # the limit checked at load time is not the time a server gives a query
    "10": lambda: replace("\tmosdnsQueryTimeout = time.Second * 5", "\tmosdnsQueryTimeout = time.Second * 8"),
    # the timeout is cut short by a hidden limit before the query's deadline
    "23": lambda: replace("\ttimer := pool.GetTimer(s.timeout)", "\ttimer := pool.GetTimer(min(s.timeout, 100*time.Millisecond))"),
    # the reference goroutine never remembers
    "6": lambda: replace("\t\tif v.claim() {\n\t\t\ts.remember(name)\n\t\t}\n\t}()",
                         "\t}()"),
    # the deciding goroutine never remembers
    "7": lambda: replace("\tif v.claim() {\n\t\ts.remember(name)\n\t}\n\tblock(qCtx, q)", "\tblock(qCtx, q)"),
    # a verdict can be claimed more than once
    "8": lambda: replace("\treturn v.state.CompareAndSwap(verdictHas, verdictHasClaimed)",
                         "\treturn v.state.Load() == verdictHas"),
    # a name is remembered for a minute instead of knownTtl
    "9": lambda: replace("\ts.known.Store(name, true, time.Now().Add(knownTtl))", "\ts.known.Store(name, true, time.Now().Add(time.Minute))"),
    # a reply of the preferred type does not make its name known
    "11": lambda: replace("\t\tif r := qCtx.R(); r != nil && msgAnsHasRR(r, s.prefer) {\n\t\t\ts.remember(name)\n\t\t}\n", ""),
    # a failed reference query counts as "has"
    "12": lambda: replace("zap.Error(err))\n\t\t\tv.report(false)", "zap.Error(err))\n\t\t\tv.report(true)"),
    # the client giving up is not noticed while both lookups are pending
    "13": lambda: replace("\tselect {\n\tcase <-ctx.Done():\n\t\treturn context.Cause(ctx)\n\tcase has := <-v.c:\n\t\tif has { // The name",
                          "\tselect {\n\tcase has := <-v.c:\n\t\tif has { // The name"),
    # ... nor while waiting for the verdict
    "14": lambda: replace("\tcase <-ctx.Done():\n\t\treturn false, context.Cause(ctx)\n", ""),
    # ... nor while waiting for the original reply
    "15": lambda: replace("\t\tselect {\n\t\tcase <-ctx.Done():\n\t\t\treturn context.Cause(ctx)\n\t\tcase err := <-orgDone:\n\t\t\t*qCtx = *qCtxOrg // replace qCtx\n\t\t\treturn err\n\t\t}",
                          "\t\terr := <-orgDone\n\t\t*qCtx = *qCtxOrg // replace qCtx\n\t\treturn err"),
    # a name without the preferred type is blocked anyway
    "16": lambda: replace("\t\tif has { // The name has the preferred type. Block this type now.", "\t\tif has || true {"),
    # the verdict is ignored once the original reply is ready
    "17": lambda: replace("\t\tif has {\n\t\t\ts.blockAndRemember(qCtx, q, name, v)\n\t\t\treturn nil\n\t\t}\n\t\t*qCtx = *qCtxOrg // replace qCtx\n\t\treturn err\n\t}\n}",
                          "\t\t_ = has\n\t\t*qCtx = *qCtxOrg // replace qCtx\n\t\treturn err\n\t}\n}"),
    # the reference query stops at the verdict instead of running on (by not reporting at the end the
    # sequence is unaffected; instead cut it: return an error from probe_done)
    "18": lambda: replace("\t\tv.report(msgAnsHasRR(r, v.prefer))\n\t}\n\treturn nil\n}",
                          "\t\tv.report(msgAnsHasRR(r, v.prefer))\n\t\treturn context.Canceled\n\t}\n\treturn nil\n}"),
    # probe_done reports even without a response
    "19": lambda: replace("\tif r := qCtx.R(); r != nil {\n\t\tv.report(msgAnsHasRR(r, v.prefer))\n\t}",
                          "\tr := qCtx.R()\n\tv.report(r != nil && msgAnsHasRR(r, v.prefer))"),
    # a remembered name is not used
    "20": lambda: replace("\tif _, _, ok := s.known.Get(name); ok {\n\t\tblock(qCtx, q)\n\t\treturn nil\n\t}\n", ""),
    # the timeout argument is ignored
    "21": lambda: replace("\t\ttimeout = d\n", ""),
    # ipv6 means ipv4
    "22": lambda: replace("\tcase \"ipv6\":\n\t\tprefer = dns.TypeAAAA", "\tcase \"ipv6\":\n\t\tprefer = dns.TypeA"),
}
M[which]()
open(path, "w").write(src)
