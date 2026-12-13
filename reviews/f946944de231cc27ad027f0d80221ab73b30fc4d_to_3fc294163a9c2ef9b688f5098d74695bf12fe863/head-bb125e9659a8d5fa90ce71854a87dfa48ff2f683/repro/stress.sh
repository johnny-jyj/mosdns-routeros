#!/usr/bin/env bash
# Race, repetition and scheduler-pressure runs of the routeros package, then
# the whole repository once, then the benchmarks of the hot path.
REPO=${1:?usage: stress.sh <path to the checkout> <output directory>}
E=$(cd "${2:?output directory}" && pwd)
cd "$REPO" || exit 1
P=./plugin/executable/routeros/
run() { echo "\$ $*"; "$@" 2>&1 | tail -4; echo "exit ${PIPESTATUS[0]}"; }
{
	go version
	run gofmt -l plugin/executable/routeros
	run go vet ./...
	run go test -race -count=30 $P
	run go test -count=60 $P
	run env GOMAXPROCS=1 go test -race -count=10 $P
	run env GOMAXPROCS=2 go test -race -count=10 $P
	run taskset -c 0 go test -race -count=5 $P
	run go test -race -count=1 ./...
	for t in linux/arm64 linux/mipsle windows/amd64 darwin/arm64 freebsd/amd64; do
		run env GOOS=${t%/*} GOARCH=${t#*/} go build -o /dev/null .
	done
} >"$E/unit-stress.txt" 2>&1
go test -run xxx -bench . -benchmem -count 10 $P >"$E/bench-after.txt" 2>&1
echo STRESS DONE >>"$E/unit-stress.txt"
