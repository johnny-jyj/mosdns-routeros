#!/usr/bin/env bash
# Throughput of the paths every query takes once names are cached, compared
# between prefer_ipv4 and prefer_probe over many process starts.
#
# The switch is not involved: cached A queries and remembered AAAA queries
# never get as far as `$ros`, so the main sequence here is the real one up to
# the cache (selector, query_summary, cache, accept) and the resolver behind
# it is a hosts plugin. That allows many samples; throughput differs by a few
# percent from one process to the next, more than any difference between the
# two selectors, so a handful of samples proves nothing.
#
#   load_matrix.sh <binary> <samples per config> <log level: info|warn>
set -u
BIN=$1 SAMPLES=$2 LEVEL=$3
HERE=$(cd "$(dirname "$0")" && pwd)
W=/tmp/probe-e2e/matrix
mkdir -p $W
cd "$HERE" || exit 2
if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running"
	exit 2
fi

config() { # config <name> <selector line> <probe_done line or empty>
	{
		printf 'log:\n  level: %s\n  production: false\nplugins:\n  - tag: h\n    type: hosts\n    args:\n      entries:\n' "$LEVEL"
		i=0
		for host in $(cat huawei_hosts.txt); do
			i=$((i + 1))
			printf '        - "%s 192.0.2.%d 198.51.100.%d"\n' "$host" $i $i
		done
		printf '  - tag: cache\n    type: cache\n    args:\n      size: 65536\n      lazy_cache_ttl: 259200\n'
		printf '  - tag: main_sequence\n    type: sequence\n    args:\n      - exec: %s\n      - exec: query_summary\n      - exec: $cache\n      - matches: has_resp\n        exec: accept\n      - exec: $h\n' "$2"
		[ -n "$3" ] && printf '      - exec: %s\n' "$3"
		printf '      - exec: ttl 3600-14400\n      - exec: accept\n'
		printf '  - tag: udp_server\n    type: udp_server\n    args:\n      entry: main_sequence\n      listen: 127.0.0.1:5353\n'
	} >$W/$1.yaml
}
config ipv4 "prefer_ipv4" ""
config probe "prefer_probe ipv4" "probe_done"

one() { # one <config name> <sample>
	local name=$1 s=$2 log=$W/$name-$s.log
	"$BIN" start -c $W/$name.yaml >$log 2>&1 &
	local pid=$!
	for _ in $(seq 1 40); do
		grep -q "all plugins are loaded" $log 2>/dev/null && break
		sleep 0.25
	done
	sleep 1
	python3 burst_dns.py >$W/prime.txt 2>&1 # A and AAAA of every host: fills the cache and the selector
	local passed
	passed=$(grep -c "AAAA passed" <(grep "<-- AAAA passed" $W/prime.txt))
	"${DNSLOAD:-/tmp/dnsload}" -hosts huawei_hosts.txt -qtype mix -n 200000 -c 32 >/dev/null 2>&1
	for qt in A AAAA mix; do
		"${DNSLOAD:-/tmp/dnsload}" -hosts huawei_hosts.txt -qtype $qt -n 500000 -c 32 -pid $pid 2>&1 |
			awk -v name=$name -v s=$s -v qt=$qt '/qps=/ {split($0,a,"qps="); q=a[2]} /p50=/ {split($0,b,"p50="); split(b[2],c," "); p=c[1]} /timeouts=/ {t=$0} /per 1000/ {cpu=$(NF-4)} END {printf "%s %d %s qps=%d p50us=%s cpu_ms_per_1000=%s %s\n", name, s, qt, q, p, cpu, (t ~ /timeouts=0 errors=0/ ? "ok" : "ERRORS")}'
	done
	kill -INT $pid
	wait $pid 2>/dev/null
	rm -f $log
}

for s in $(seq 1 "$SAMPLES"); do
	if [ $((s % 2)) -eq 1 ]; then order="ipv4 probe"; else order="probe ipv4"; fi
	for name in $order; do one $name $s; done
done
