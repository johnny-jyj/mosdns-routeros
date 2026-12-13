#!/usr/bin/env bash
# Static checks, the whole repository under -race, and repeated runs of the
# routeros package.
set -uo pipefail
cd "${1:-/home/telgateway/test_mosdns/mosdns-routeros}"
pkg=./plugin/executable/routeros/
run() { echo "\$ $*"; "$@" 2>&1 | tail -n "${TAIL:-6}"; echo "exit=${PIPESTATUS[0]}"; echo; }
go version
git rev-parse HEAD
echo
echo "\$ gofmt -l plugin/executable/routeros plugin/executable/prefer_probe"; gofmt -l plugin/executable/routeros plugin/executable/prefer_probe; echo "(end)"; echo
run go vet ./...
TAIL=80 run go test -race -count=1 ./...
run go test -race -count=30 $pkg
echo "# GOMAXPROCS=1"; GOMAXPROCS=1 run go test -race -count=5 $pkg
echo "# GOMAXPROCS=2"; GOMAXPROCS=2 run go test -race -count=5 $pkg
run taskset -c 0 go test -race -count=3 $pkg
run go test -count=30 $pkg
