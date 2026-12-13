#!/usr/bin/env bash
# Benchmarks before and after the fixes of the 2026-12-13 review.
#
#   ./bench.sh [repo] [base-commit] [rounds]
#
# Builds the routeros test binary of the base commit (in a temporary git
# worktree) and of the work tree, then runs the two alternately and prints
# the median of every benchmark. Nothing is added to the repository: the
# comparison benchmarks are compiled in through a build overlay. Their
# sources here end in .go.txt so that the go tool does not take this
# directory for a package of the repository.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=${1:-/home/telgateway/test_mosdns/mosdns-routeros}
base=${2:-c78f21c}
rounds=${3:-10}
out=${OUT:-$here}
tmp=$(mktemp -d)
trap 'git -C "$repo" worktree remove "$tmp/base" >/dev/null 2>&1 || true; rm -rf "$tmp"' EXIT
pkg=plugin/executable/routeros
git -C "$repo" worktree add --detach "$tmp/base" "$base" >/dev/null
cat >"$tmp/ov-base.json" <<J
{"Replace": {"$tmp/base/$pkg/zz_bench_exec_test.go": "$here/zz_bench_exec_test.go.txt",
             "$tmp/base/$pkg/zz_bench_cmp_test.go": "$here/zz_bench_cmp_test.go.txt",
             "$tmp/base/$pkg/zz_bench_wait_test.go": "$here/zz_bench_wait_before_test.go.txt"}}
J
cat >"$tmp/ov-new.json" <<J
{"Replace": {"$repo/$pkg/zz_bench_cmp_test.go": "$here/zz_bench_cmp_test.go.txt",
             "$repo/$pkg/zz_bench_wait_test.go": "$here/zz_bench_wait_after_test.go.txt"}}
J
(cd "$tmp/base" && go test -overlay "$tmp/ov-base.json" -c -o "$tmp/before.test" "./$pkg/")
(cd "$repo" && go test -overlay "$tmp/ov-new.json" -c -o "$tmp/after.test" "./$pkg/")
: >"$out/bench-before.txt"; : >"$out/bench-after.txt"
for _ in $(seq "$rounds"); do
  "$tmp/before.test" -test.run '^$' -test.bench 'Cmp|ExecHit|FastHit|LearnSynced' -test.benchtime 300ms >>"$out/bench-before.txt"
  "$tmp/after.test"  -test.run '^$' -test.bench 'Cmp|ExecHit|FastHit|LearnSynced' -test.benchtime 300ms >>"$out/bench-after.txt"
done
python3 - "$out" "$rounds" <<'PY' | tee "$out/bench-summary.txt"
import re, statistics, sys
out, rounds = sys.argv[1], sys.argv[2]
def load(fn):
    d = {}
    for l in open(fn):
        m = re.match(r'Benchmark(\S+?)-\d+\s+\d+\s+([\d.]+) ns/op\s+(\d+) B/op\s+(\d+) allocs/op', l)
        if m: d.setdefault(m.group(1), []).append((float(m.group(2)), int(m.group(3)), int(m.group(4))))
    return d
b, a = load(out + '/bench-before.txt'), load(out + '/bench-after.txt')
print(f"median of {rounds} runs each, the two binaries run alternately")
print(f"{'benchmark':22s} {'before':>24s} {'after':>24s}   {'range before':>20s} {'range after':>20s}")
for k in b:
    f = lambda v: f"{statistics.median(x[0] for x in v):.2f} ns, {statistics.median(x[2] for x in v):.0f} allocs"
    r = lambda v: f"{min(x[0] for x in v):.2f}-{max(x[0] for x in v):.2f}"
    print(f"{k:22s} {f(b[k]):>24s} {f(a[k]):>24s}   {r(b[k]):>20s} {r(a[k]):>20s}")
PY
