#!/usr/bin/env python3
"""Mutation run for the hw_delay change.

Each mutation puts one defect into the plugin sources, runs the package's
tests and restores the file. A mutation that the tests do not catch is
printed as SURVIVED. Usage: mutate.py <path to the checkout> [-race]
"""
import pathlib
import subprocess
import sys

REPO = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 and not sys.argv[1].startswith("-") else ".")
PKG = "./plugin/executable/routeros/"
POOL = REPO / "plugin/executable/routeros/pool.go"
ROS = REPO / "plugin/executable/routeros/routeros.go"
GO = "go"

MUTATIONS = [
    (
        "1 a confirmed route is not held at all (the defect being fixed)",
        POOL,
        "\tif p.hwDelay > 0 && a.done != nil {\n\t\treturn true\n\t}\n\ta.e.state = stateSynced\n\treturn false",
        "\ta.e.state = stateSynced\n\treturn false",
    ),
    (
        "2 the entry is marked synced when the router replies, the flight is still held",
        POOL,
        "\tif p.hwDelay > 0 && a.done != nil {\n\t\treturn true\n\t}",
        "\tif p.hwDelay > 0 && a.done != nil {\n\t\ta.e.state = stateSynced\n\t\treturn true\n\t}",
    ),
    (
        "3 the hold expires without marking the entry synced",
        POOL,
        "\t\tif a.e.state == stateInflight && p.dyn[a.e.ip] == a.e {\n\t\t\ta.e.state = stateSynced\n\t\t}\n\t\tp.settleLocked(a)\n\t\tp.mu.Unlock()\n\t})",
        "\t\tp.settleLocked(a)\n\t\tp.mu.Unlock()\n\t})",
    ),
    (
        "4 Apply returns without waiting for its holds",
        POOL,
        "\tfor _, ch := range held {\n\t\t<-ch\n\t}\n",
        "",
    ),
    (
        "5 the response is released at timeout, cutting the hold short",
        ROS,
        "t := time.NewTimer(r.timeout + r.hwDelay)",
        "t := time.NewTimer(r.timeout)",
    ),
    (
        "6 a failed add is held as well",
        POOL,
        "\t\t\t} else if err == nil {\n\t\t\t\t// Flush/Close removed this inflight entry while the API command\n\t\t\t\t// was running. Reclaim the late route immediately.\n\t\t\t\torphan = true\n\t\t\t}\n\t\t\tif !hold {",
        "\t\t\t} else if err == nil {\n\t\t\t\torphan = true\n\t\t\t}\n\t\t\thold = p.hwDelay > 0\n\t\t\tif !hold {",
    ),
    (
        "7 the hold blocks the batch: the next add waits for it",
        POOL,
        "\t*held = append(*held, a.done)\n\ttime.AfterFunc(p.hwDelay, func() {",
        "\t*held = append(*held, a.done)\n\ttime.Sleep(p.hwDelay)\n\ttime.AfterFunc(0, func() {",
    ),
    (
        "8 a set that changed the gateway is not held",
        POOL,
        "\t\t\t\tcase err == nil:\n\t\t\t\t\thold = p.landLocked(a)\n\t\t\t\tcase isNotFoundTrap(err):",
        "\t\t\t\tcase err == nil:\n\t\t\t\t\ta.e.state = stateSynced\n\t\t\t\tcase isNotFoundTrap(err):",
    ),
    (
        "9 the hold of a re-add after a failed set is not waited for by Apply",
        POOL,
        "p.runActions([]action{{kind: actAdd, e: a.e, gw: a.gw, done: a.done}}, held)",
        "p.runActions([]action{{kind: actAdd, e: a.e, gw: a.gw, done: a.done}}, new([]chan struct{}))",
    ),
    (
        "10 the hold is a tenth of hw_delay",
        POOL,
        "time.AfterFunc(p.hwDelay, func() {",
        "time.AfterFunc(p.hwDelay/10, func() {",
    ),
    (
        "11 wait:false gets the hold too",
        ROS,
        "\tif !wait {\n\t\treturn 0\n\t}\n\treturn configured",
        "\treturn configured",
    ),
    (
        "12 a negative hw_delay is accepted",
        ROS,
        "if d < 0 || d >= mosdnsQueryTimeout {",
        "if d >= mosdnsQueryTimeout {",
    ),
    (
        "13 a hw_delay of 5s or more is accepted",
        ROS,
        "if d < 0 || d >= mosdnsQueryTimeout {",
        "if d < 0 {",
    ),
    (
        "14 hw_delay left out means 0",
        ROS,
        "\tif s == \"\" {\n\t\treturn defaultHWDelay, nil\n\t}",
        "\tif s == \"\" {\n\t\treturn 0, nil\n\t}",
    ),
    (
        "15 the expired hold closes the flight twice",
        POOL,
        "\t\tp.settleLocked(a)\n\t\tp.mu.Unlock()\n\t})",
        "\t\tp.settleLocked(a)\n\t\tp.mu.Unlock()\n\t\tclose(a.done)\n\t})",
    ),
    (
        "16 the id of a held route is forgotten",
        POOL,
        "\t\t\t\tcase err == nil:\n\t\t\t\t\ta.e.id = id\n\t\t\t\t\thold = p.landLocked(a)",
        "\t\t\t\tcase err == nil:\n\t\t\t\t\thold = p.landLocked(a)\n\t\t\t\t\tif !hold {\n\t\t\t\t\t\ta.e.id = id\n\t\t\t\t\t}",
    ),
]


def run_tests(race):
    cmd = [GO, "test", "-count=1", "-timeout", "300s"]
    if race:
        cmd.append("-race")
    cmd.append(PKG)
    p = subprocess.run(cmd, cwd=REPO, capture_output=True, text=True)
    failed = sorted({l.split()[2] for l in p.stdout.splitlines() if l.startswith("--- FAIL:")})
    panicked = "panic:" in p.stdout or "panic:" in p.stderr
    built = "[build failed]" not in p.stdout and "[build failed]" not in p.stderr
    return p.returncode, failed, panicked, built, (p.stdout + p.stderr)


def main():
    race = "-race" in sys.argv
    rc, failed, _, _, out = run_tests(race)
    print(f"unmodified: exit {rc}" + (f" FAILED {failed}" if rc else ""))
    if rc:
        print(out[-2000:])
        sys.exit(1)
    survived = 0
    for name, path, old, new in MUTATIONS:
        src = path.read_text()
        if src.count(old) != 1:
            print(f"mutation {name}: pattern found {src.count(old)} times, skipped")
            survived += 1
            continue
        try:
            path.write_text(src.replace(old, new))
            rc, failed, panicked, built, out = run_tests(race)
        finally:
            path.write_text(src)
        if not built:
            print(f"mutation {name}: DOES NOT BUILD\n{out[-600:]}")
            survived += 1
        elif rc == 0:
            print(f"mutation {name}: SURVIVED")
            survived += 1
        else:
            what = ", ".join(failed) if failed else ("panic" if panicked else "test binary failed")
            if panicked and failed:
                what += " (and a panic)"
            print(f"mutation {name}: caught by {what}")
    print(f"{len(MUTATIONS) - survived} of {len(MUTATIONS)} caught")
    sys.exit(1 if survived else 0)


if __name__ == "__main__":
    main()
