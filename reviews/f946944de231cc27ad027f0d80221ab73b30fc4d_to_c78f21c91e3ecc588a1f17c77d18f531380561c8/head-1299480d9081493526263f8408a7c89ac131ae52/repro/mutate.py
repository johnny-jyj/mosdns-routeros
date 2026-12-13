#!/usr/bin/env python3
"""Mutation check for the fixes of the 2026-12-13 review.

Each mutation puts one of the reviewed defects (or a plausible wrong fix)
back into a copy of one source file and runs the routeros tests against it
through a go build overlay; the work tree is not touched. A mutation that the
tests do not notice is reported as SURVIVED.
"""
import json, os, re, subprocess, sys, tempfile

repo = sys.argv[1] if len(sys.argv) > 1 else "/home/telgateway/test_mosdns/mosdns-routeros"
pkg = "plugin/executable/routeros"

M = [
 ("F1 watchdog times each command from its own start (the reviewed defect)", "client.go",
  "quiet := max(w.start, w.lastRead.Load()) + int64(allowance) - now",
  "quiet := w.start + int64(allowance) - now"),
 ("F1 data received before the command counts as progress", "client.go",
  "quiet := max(w.start, w.lastRead.Load()) + int64(allowance) - now",
  "quiet := w.lastRead.Load() + int64(allowance) - now"),
 ("F1 watchdog never gives up while it has ever seen data", "client.go",
  "\tif quiet <= 0 {\n\t\treturn 0, errRouterSilent\n\t}",
  "\tif quiet <= 0 && w.lastRead.Load() < w.start {\n\t\treturn 0, errRouterSilent\n\t} else if quiet <= 0 {\n\t\tquiet = int64(allowance)\n\t}"),
 ("F1 no limit for a command that is never answered", "client.go",
  "\tif limit <= 0 {\n\t\treturn 0, errCommandOverdue\n\t}",
  "\tif limit <= 0 {\n\t\tlimit = int64(w.idle)\n\t}"),
 ("F1 giving up does not close the connection", "client.go",
  "\tw.cancel()\n\tw.cl.invalidate(w.gen, w.c)\n",
  "\tw.cancel()\n"),
 ("F1 the connection's reads are not recorded", "client.go",
  "\tif n > 0 {\n\t\tc.lastRead.Store(monoNow())\n\t}",
  "\t_ = n"),
 ("F3 a reply without !done is success (the reviewed defect)", "client.go",
  "\t\tif r != nil && r.Done != nil {\n\t\t\treturn r, nil\n\t\t}",
  "\t\tif r != nil {\n\t\t\treturn r, nil\n\t\t}"),
 ("F2 the query waits for the reconciliation itself (the reviewed defect)", "pool.go",
  "\tif !p.opMu.TryRLock() {\n\t\treturn nil, nil, false, false\n\t}",
  "\tp.opMu.RLock()"),
 ("F2 the wait for the reconciliation has no limit", "routeros.go",
  "\t\tcase waits = <-barrier:\n\t\tcase <-t.C:",
  "\t\tcase waits = <-barrier:\n\t\tcase <-make(chan time.Time):"),
 ("F2 a query that meets a reconciliation is answered and its route dropped", "routeros.go",
  "\t\t\tacts, removeIDs, active := r.pool.beginLearn(ips, gw, &waits)\n\t\t\tbarrier <- waits // buffered: the query may have been answered meanwhile\n\t\t\tif active {",
  "\t\t\tacts, removeIDs, active := []action(nil), []uint32(nil), false\n\t\t\tbarrier <- waits // buffered: the query may have been answered meanwhile\n\t\t\tif active {"),
 ("F2 after the reconciliation the response does not wait for its routes", "routeros.go",
  "\t\t\tbarrier <- waits // buffered",
  "\t\t\tbarrier <- nil // buffered"),
 ("F2 the route is written across the reconciliation", "routeros.go",
  "\t\t\tacts, removeIDs, active := r.pool.beginLearn(ips, gw, &waits)\n\t\t\tbarrier <- waits",
  "\t\t\tacts, removeIDs := r.pool.learn(ips, gw, &waits)\n\t\t\tactive := false\n\t\t\tr.pool.Apply(acts, removeIDs)\n\t\t\tbarrier <- waits"),
 ("F2b the wait for the routes ignores the query's context (the reviewed defect)", "routeros.go",
  "\t\t\treturn nil\n\t\tcase <-ctx.Done():\n\t\t\treturn nil\n\t\t}\n\t}\n\treturn nil\n}",
  "\t\t\treturn nil\n\t\t}\n\t}\n\treturn nil\n}"),
 ("F2b the wait for the reconciliation ignores the query's context", "routeros.go",
  "\t\t\treturn nil\n\t\tcase <-ctx.Done():\n\t\t\treturn nil\n\t\t}\n\t}\n\t// Channels are only ever closed",
  "\t\t\treturn nil\n\t\t}\n\t}\n\t// Channels are only ever closed"),
 ("F2b the end of the query's context fails the query", "routeros.go",
  "\t\tcase <-ctx.Done():\n\t\t\treturn nil\n\t\t}\n\t}\n\treturn nil\n}",
  "\t\tcase <-ctx.Done():\n\t\t\treturn ctx.Err()\n\t\t}\n\t}\n\treturn nil\n}"),
 ("F4 every address is routable (the reviewed defect)", "pool.go",
  "func (p *pool) routable(addr netip.Addr) (ok bool, why string) {\n",
  "func (p *pool) routable(addr netip.Addr) (ok bool, why string) {\n\tif addr.IsValid() {\n\t\treturn true, \"\"\n\t}\n"),
 ("F4 the exclude list is ignored", "pool.go",
  "\t\tif pf.Contains(addr) {\n\t\t\treturn false, dropExcluded\n\t\t}",
  "\t\t_ = pf"),
 ("F4 loopback is routable", "pool.go",
  "a.IsUnspecified() || a.IsLoopback() || a.IsLinkLocalUnicast()",
  "a.IsUnspecified() || a.IsLinkLocalUnicast()"),
 ("F4 multicast is routable", "pool.go",
  "a.IsLinkLocalUnicast() || a.IsMulticast() || a == broadcastIPv4",
  "a.IsLinkLocalUnicast() || a == broadcastIPv4"),
 ("F4 broadcast is routable", "pool.go",
  "a.IsMulticast() || a == broadcastIPv4",
  "a.IsMulticast()"),
 ("F4 an answer with an unroutable address is dropped whole", "routeros.go",
  "\tif len(ips) == 0 {\n\t\treturn nil\n\t}\n\tif len(ips) != answered && r.pool.FastHit(ips, gw) {",
  "\tif len(ips) != answered {\n\t\treturn nil\n\t}\n\tif len(ips) != answered && r.pool.FastHit(ips, gw) {"),
 ("F4 an unroutable address fails the query", "routeros.go",
  "\tif len(ips) == 0 {\n\t\treturn nil\n\t}\n\tif len(ips) != answered && r.pool.FastHit(ips, gw) {",
  "\tif len(ips) != answered {\n\t\treturn fmt.Errorf(\"unroutable\")\n\t}\n\tif len(ips) != answered && r.pool.FastHit(ips, gw) {"),
 ("F4 the warning is not rate limited", "routeros.go",
  "\t\tif r.warnDrop.allow() {",
  "\t\tif true {"),
 ("F4 unroutable leftovers are adopted at startup", "pool.go",
  "!seenDyn[ip] && !coveredByStatic && routable {",
  "!seenDyn[ip] && !coveredByStatic {\n\t\t\t\t_ = routable"),
 ("F5 the stale id survives a failed re-add (the reviewed defect)", "pool.go",
  "\t\t\te.id = 0\n\t\t\te.state = stateInflight\n\t\t\taddDyn = append(addDyn, e)",
  "\t\t\te.state = stateInflight\n\t\t\taddDyn = append(addDyn, e)"),
 ("F5 the stale id survives a set that found the route gone", "pool.go",
  "\t\t\t\t\t\top.e.id, op.e.state = 0, stateOffline",
  "\t\t\t\t\t\top.e.state = stateOffline"),
 # --- the follow-up changes: two timeouts, slow commands, the sync's hold, defaults
 ("T wait_timeout follows timeout when it is not written", "routeros.go",
  "\tconfiguredHWDelay, err := parseHWDelay(a.HWDelay)\n\tif err != nil {\n\t\treturn t, nil, err\n\t}\n\tt.hwDelay =",
  "\tif a.WaitTimeout == \"\" {\n\t\tt.waitTimeout = t.timeout\n\t}\n\tconfiguredHWDelay, err := parseHWDelay(a.HWDelay)\n\tif err != nil {\n\t\treturn t, nil, err\n\t}\n\tt.hwDelay ="),
 ("T the response waits for the router's timeout, not wait_timeout", "routeros.go",
  "\t\twaitTimeout:  tm.waitTimeout,",
  "\t\twaitTimeout:  tm.timeout,"),
 ("T a hold of the whole query time is accepted", "routeros.go",
  "hold >= mosdnsQueryTimeout {",
  "hold > mosdnsQueryTimeout {"),
 ("T wait_timeout of the query time is accepted", "routeros.go",
  "\tif d <= 0 || d >= mosdnsQueryTimeout {\n\t\treturn 0, fmt.Errorf(\"invalid wait_timeout",
  "\tif d <= 0 {\n\t\treturn 0, fmt.Errorf(\"invalid wait_timeout"),
 ("T no notice when timeout alone used to set the hold", "routeros.go",
  "\tif a.Timeout != \"\" && a.WaitTimeout == \"\" && t.timeout != t.waitTimeout {",
  "\tif false {"),
 ("T command_timeout below timeout is accepted", "routeros.go",
  "\tif t.commandTimeout < t.timeout {",
  "\tif false {"),
 ("T command_timeout is not used", "client.go",
  "\tlimit := cl.cfg.commandTimeout\n",
  "\tlimit := time.Duration(0)\n"),
 ("S a slow command does not lend its allowance (the remaining case of finding 1)", "client.go",
  "w.remaining(monoNow(), max(w.idle, w.cl.longestAllowance()))",
  "w.remaining(monoNow(), w.idle)"),
 ("S an allowance stays lent after its command returned", "client.go",
  "\t\tif x == d {\n",
  "\t\tif x == d && false {\n"),
 ("S a remove gets timeout however many routes it names", "client.go",
  "\treturn max(cl.cfg.timeout, time.Duration(n)*per)",
  "\treturn cl.cfg.timeout"),
 ("S remove_timeout_per_route is not used", "client.go",
  "\tper := cl.cfg.removeTimePerRoute\n",
  "\tper := time.Duration(0)\n"),
 ("S a remove is one command however many routes it names", "client.go",
  "\t\tn := min(len(ids), removeBatch)\n",
  "\t\tn := len(ids)\n"),
 ("R a route already gone leaves the rest of its command on the router", "client.go",
  "\tif !isNotFoundTrap(err) {\n\t\treturn err\n\t}\n\tif len(ids) == 1 {",
  "\tif true {\n\t\treturn err\n\t}\n\tif len(ids) == 1 {"),
 ("R a single route already gone is an error", "client.go",
  "\tif len(ids) == 1 {\n\t\treturn nil\n\t}",
  "\tif len(ids) == 1 {\n\t\treturn err\n\t}"),
 ("H a route the sync adds is a pool hit at once", "pool.go",
  "\t\t\tcase err == nil:\n\t\t\t\ta, hold = confirmedLocked(e, id)",
  "\t\t\tcase err == nil:\n\t\t\t\te.id, e.state = id, stateSynced"),
 ("H a route the sync sets is a pool hit at once", "pool.go",
  "\t\t\t\tif err == nil {\n\t\t\t\t\ta, hold = confirmedLocked(op.e, op.id)",
  "\t\t\t\tif err == nil {\n\t\t\t\t\top.e.state = stateSynced"),
 ("H the sync returns before its routes have settled", "pool.go",
  "\t\tfor _, ch := range held {\n\t\t\t<-ch\n\t\t}\n\t}()\n\t// confirmedLocked",
  "\t\tfor _, ch := range held {\n\t\t\t_ = ch\n\t\t}\n\t}()\n\t// confirmedLocked"),
 ("X an answer covered by a static route waits for the reconciliation", "routeros.go",
  "\t\tif ip.Is4() && r.pool.coveredByStatic(ip, gw) {",
  "\t\tif false {"),
 ("X nothing is excluded by default", "routeros.go",
  "\t\tentries = defaultExclude\n",
  "\t\tentries = []string{}\n"),
 ("X an empty exclude list means the default", "routeros.go",
  "\tif entries == nil {\n\t\tentries = defaultExclude",
  "\tif len(entries) == 0 {\n\t\tentries = defaultExclude"),
 ("X 172.16.0.0/12 is missing from the default", "routeros.go",
  "\"10.0.0.0/8\", \"172.16.0.0/12\", \"192.168.0.0/16\"}",
  "\"10.0.0.0/8\", \"192.168.0.0/16\"}"),
]

only = os.environ.get("ONLY")
survived = 0
for i, (name, fn, old, new) in enumerate(M, 1):
    if only and str(i) not in only.split(","):
        continue
    src = open(os.path.join(repo, pkg, fn)).read()
    if src.count(old) != 1:
        print(f"{i:2d} BROKEN  {name}: pattern found {src.count(old)} times"); survived += 1; continue
    with tempfile.TemporaryDirectory() as d:
        mf = os.path.join(d, fn)
        open(mf, "w").write(src.replace(old, new))
        ov = os.path.join(d, "overlay.json")
        json.dump({"Replace": {os.path.join(repo, pkg, fn): mf}}, open(ov, "w"))
        p = subprocess.run(["go", "test", "-overlay", ov, "-count=1", "-timeout", "120s", "./" + pkg + "/"],
                           cwd=repo, capture_output=True, text=True)
    out = p.stdout + p.stderr
    if p.returncode == 0:
        print(f"{i:2d} SURVIVED {name}"); survived += 1; continue
    failed = sorted(set(re.findall(r"^\s*--- FAIL: (\S+)", out, re.M)))
    top = sorted({f.split("/")[0] for f in failed})
    how = ", ".join(top) if top else ("build failed" if "[build failed]" in out else ("panic/timeout: " + out.strip().splitlines()[-1][:120]))
    print(f"{i:2d} caught  {name}\n            by {how}")
print(f"\n{len(M)} mutations, {survived} not caught")
sys.exit(1 if survived else 0)
