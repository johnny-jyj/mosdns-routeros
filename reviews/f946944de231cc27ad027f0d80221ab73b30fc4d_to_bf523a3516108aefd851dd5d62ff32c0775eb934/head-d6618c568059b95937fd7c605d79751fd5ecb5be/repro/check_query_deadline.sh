#!/usr/bin/env bash
# How the timeout of prefer_probe relates to the 5s mosdns gives a query, in
# a real mosdns binary, next to prefer_ipv4.
#
# No router and no upstream are involved. The resolver is a hosts plugin; a
# sleep in front of it delays the AAAA lookup by a chosen time and the A
# lookup (the reference query) by 6s, so the verdict never comes in time.
#
#   1. prefer_probe ipv4 2900ms, AAAA ready after 2s:
#        2s + 2.9s < 5s  -> the timeout runs out in full, the original reply
#        (NOERROR) leaves after about 4.9s. Nothing cuts the timeout short.
#   2. prefer_probe ipv4 4s, AAAA ready after 2s:
#        2s + 4s > 5s    -> mosdns ends the query at 5s: SERVFAIL.
#   3. prefer_ipv4 (500ms, fixed), AAAA ready after 4.7s:
#        4.7s + 0.5s > 5s -> the same SERVFAIL at 5s.
#
#   check_query_deadline.sh <mosdns binary>      (needs dig and bc; port 5353 free)
set -u
BIN=$1
W=$(mktemp -d)
trap 'rm -rf "$W"' EXIT
cd "$W" || exit 2

mk() { # mk <name> <selector line> <AAAA delay ms> <probe_done line or empty>
	{
		printf 'log:\n  level: warn\nplugins:\n  - tag: h\n    type: hosts\n    args:\n      entries:\n        - "example.test 192.0.2.1"\n'
		printf '  - tag: seq\n    type: sequence\n    args:\n      - exec: %s\n      - matches: qtype 28\n        exec: sleep %s\n      - matches: qtype 1\n        exec: sleep 6000\n      - exec: $h\n' "$2" "$3"
		[ -n "$4" ] && printf '      - exec: %s\n' "$4"
		printf '      - exec: accept\n  - tag: udp_server\n    type: udp_server\n    args:\n      entry: seq\n      listen: 127.0.0.1:5353\n'
	} >"$1.yaml"
}
mk probe_2900ms "prefer_probe ipv4 2900ms" 2000 probe_done
mk probe_4s "prefer_probe ipv4 4s" 2000 probe_done
mk prefer_ipv4 "prefer_ipv4" 4700 ""

printf '%-13s %-26s %-18s %-9s %s\n' config selector "AAAA ready after" reply after
for f in probe_2900ms probe_4s prefer_ipv4; do
	"$BIN" start -c $f.yaml >$f.log 2>&1 &
	pid=$!
	sleep 1.5
	t0=$(date +%s.%N)
	status=$(dig @127.0.0.1 -p 5353 +tries=1 +time=9 example.test AAAA 2>&1 | grep -E "status:|timed out" | sed -E 's/.*status: ([A-Z]+).*/\1/')
	t1=$(date +%s.%N)
	sel=$(grep -m1 -oE 'prefer_[a-z0-9]+( ipv4 [0-9a-z]+)?' $f.yaml)
	delay=$(grep -A1 'qtype 28' $f.yaml | grep -oE 'sleep [0-9]+' | cut -d' ' -f2)
	printf '%-13s %-26s %-18s %-9s %.2fs\n' $f "$sel" "${delay} ms" "$status" "$(echo "$t1 - $t0" | bc)"
	kill -INT $pid
	wait $pid 2>/dev/null
done
