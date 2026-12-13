#!/usr/bin/env bash
# The review's reproductions against the code after the fix. Each of them
# passes when it observes the defect, so FAIL is the expected result here
# (the two controls still pass).
#
#   ./run_after.sh [repo]
set -uo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=${1:-/home/telgateway/test_mosdns/mosdns-routeros}
overlay=$(mktemp)
trap 'rm -f "$overlay"' EXIT
cat >"$overlay" <<J
{"Replace": {"$repo/plugin/executable/routeros/zz_review_repro_test.go": "$here/zz_review_repro_after_test.go.txt"}}
J
cd "$repo"
go test -overlay "$overlay" -count=1 -v -run 'TestReview' ./plugin/executable/routeros/
