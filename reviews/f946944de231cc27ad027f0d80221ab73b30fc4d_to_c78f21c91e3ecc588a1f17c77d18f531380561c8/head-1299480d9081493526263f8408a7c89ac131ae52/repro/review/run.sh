#!/usr/bin/env bash
# Runs the review reproductions against the repository without adding a file
# to it: the test file is compiled into the package through a build overlay.
#
#   ./run.sh [repo]          # default repo: /home/telgateway/test_mosdns/mosdns-routeros
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=${1:-/home/telgateway/test_mosdns/mosdns-routeros}
overlay=$(mktemp)
trap 'rm -f "$overlay"' EXIT
cat >"$overlay" <<EOF
{"Replace": {"$repo/plugin/executable/routeros/zz_review_repro_test.go": "$here/zz_review_repro_test.go.txt"}}
EOF
cd "$repo"
go test -overlay "$overlay" -count=1 -v -run 'TestReview' ./plugin/executable/routeros/
