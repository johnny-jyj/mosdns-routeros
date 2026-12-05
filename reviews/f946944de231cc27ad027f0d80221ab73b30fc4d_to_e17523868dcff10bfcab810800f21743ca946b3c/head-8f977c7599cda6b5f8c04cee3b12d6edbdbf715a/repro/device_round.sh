#!/usr/bin/env bash
# One cold cycle on the switch (e2e_cycle.sh) and what it shows about the
# defect: A queries that were answered only by the udp resend (their
# "query summary" says about one second or more), AAAA replies that waited
# out the prefer_probe timeout, AAAA replies that reached the client with
# records. Then the state of the router, if ROSCHECK names a program that
# prints it (the one used here printed the default route and the number of
# routes with the test comment; it is site specific and not part of this
# archive).
#
#   device_round.sh <tag> <binary> <config> <step>...
set -u
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-/tmp/mosdns-device-rounds}
export OUT
TAG=$1
"$HERE/e2e_cycle.sh" "$@" || { echo "!! cycle failed"; exit 1; }
LOG=$OUT/$TAG-mosdns.log
slow=$(grep 'query summary' "$LOG" | grep '"qtype": 1,' | grep -E '"elapsed": "([0-9]+m[0-9.]+s|[1-9][0-9.]*s|9[0-9]{2}\.[0-9]+ms)"' | sed -E 's/.*"uqid": ([0-9]+).*"qname": "([^"]+)".*"elapsed": "([^"]+)".*/\2 uqid \1 \3/')
nslow=$(printf '%s' "$slow" | grep -c .)
first=$(ls "$OUT/$TAG"-*-burst_dns.txt 2>/dev/null | head -1)
waited=0 passed=0
if [ -n "$first" ]; then
	waited=$(awk '$1 ~ /^[0-9.]+$/ && NF>=6 && $3+0 >= 450 {n++} END {print n+0}' "$first")
	passed=$(grep -c '<-- AAAA passed' "$first")
fi
echo "  RESULT $TAG: A answered after >=0.9s: $nslow   AAAA that waited >=450ms (first burst): $waited   AAAA passed with records (first burst): $passed"
[ -n "$slow" ] && printf '%s\n' "$slow" | sed 's/^/    slow A: /'
if [ -n "${ROSCHECK:-}" ]; then
	"$ROSCHECK" snap 2>&1 | tr '\n' ' ' | sed -E 's/== default == //; s/^/  router: /'
	echo
else
	echo "  router: not checked (ROSCHECK is not set)"
fi
