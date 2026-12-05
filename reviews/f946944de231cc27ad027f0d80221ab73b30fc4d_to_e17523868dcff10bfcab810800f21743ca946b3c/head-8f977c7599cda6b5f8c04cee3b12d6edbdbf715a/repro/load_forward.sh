#!/usr/bin/env bash
# Throughput and CPU of the path the fix is on: every query is forwarded to a
# udp upstream, nothing is cached. Compared between two binaries over many
# process starts.
#
# The switch and the real upstream are not involved. The upstream is a second
# mosdns on the loopback that answers from a hosts plugin, so it replies much
# faster than a real upstream: the binary without the fix throws some of
# those replies away and answers the query one second later, which shows up
# here as queries of a second or more ("ge1s") and as lost throughput. CPU
# per query is not affected by those stalls and is the figure to compare the
# cost of the two binaries with.
#
#   load_forward.sh <binary A> <binary B> <samples per binary> [queries per run]
#
# Environment:
#   DNSLOAD            the dnsload binary (/tmp/dnsload; build it from dnsload/)
#   WORK               directory for the generated configurations and the logs
#   CONC               client sockets (32)
#   UPSTREAM_SLEEP_MS  the upstream waits this long before every reply (0).
#                      With a few ms, as with a real upstream, no reply is early
#                      enough to be thrown away and both binaries do the same
#                      work, so throughput can be compared as well.
#   UPSTREAM_PROTO     udp (default) or tcp. tcp forwards over pipelined tcp
#                      connections, which use the same code as udp but have no
#                      resend: a reply that is thrown away leaves its query
#                      unanswered.
#   FRONT_GOMAXPROCS   GOMAXPROCS of the server under test (unset). With 1, a
#                      reply cannot be handled before the query that waits for
#                      it is ready, so both binaries do the same work here too.
#
# Output, one line per run:
#   <A|B> <sample> <qtype> qps=.. p50us=.. p99us=.. maxus=.. ge1s=.. timeouts=.. cpu_ms_per_1000=..
set -u
BIN_A=$1 BIN_B=$2 SAMPLES=$3 N=${4:-300000}
HERE=$(cd "$(dirname "$0")" && pwd)
HOSTS=${HOSTS:-$HERE/huawei_hosts.txt}
DNSLOAD=${DNSLOAD:-/tmp/dnsload}
CONC=${CONC:-32}
UPSTREAM_SLEEP_MS=${UPSTREAM_SLEEP_MS:-0}
UPSTREAM_PROTO=${UPSTREAM_PROTO:-udp}
W=${WORK:-/tmp/mosdns-load-forward}
mkdir -p $W
if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running"
	exit 2
fi

# The upstream: answers the hosts from memory.
{
	printf 'log:\n  level: warn\nplugins:\n  - tag: h\n    type: hosts\n    args:\n      entries:\n'
	i=0
	for host in $(cat "$HOSTS"); do
		i=$((i + 1))
		printf '        - "%s 192.0.2.%d 198.51.100.%d"\n' "$host" $i $i
	done
	printf '  - tag: main_sequence\n    type: sequence\n    args:\n'
	[ "$UPSTREAM_SLEEP_MS" != 0 ] && printf '      - exec: sleep %s\n' "$UPSTREAM_SLEEP_MS"
	printf '      - exec: $h\n      - exec: accept\n'
	printf '  - tag: udp_server\n    type: udp_server\n    args:\n      entry: main_sequence\n      listen: 127.0.0.1:5454\n'
	printf '  - tag: tcp_server\n    type: tcp_server\n    args:\n      entry: main_sequence\n      listen: 127.0.0.1:5454\n'
} >$W/upstream.yaml

# The server under test: forwards every query.
cat >$W/front.yaml <<EOF
log:
  level: warn
plugins:
  - tag: fwd
    type: forward
    args:
      concurrent: 1
      upstreams:
        - addr: "$UPSTREAM_PROTO://127.0.0.1:5454"$([ "$UPSTREAM_PROTO" = tcp ] && printf '\n          enable_pipeline: true')
  - tag: main_sequence
    type: sequence
    args:
      - exec: \$fwd
      - exec: accept
  - tag: udp_server
    type: udp_server
    args:
      entry: main_sequence
      listen: 127.0.0.1:5353
EOF

wait_port() { # wait_port <port>
	for _ in $(seq 1 40); do
		dig @127.0.0.1 -p "$1" +tries=1 +time=1 +short consumer.huawei.com A >/dev/null 2>&1 && return 0
		sleep 0.25
	done
	return 1
}

# The upstream is always binary B, for both sides of the comparison.
"$BIN_B" start -c $W/upstream.yaml >$W/upstream.log 2>&1 &
UP=$!
trap 'kill -INT $UP 2>/dev/null; wait $UP 2>/dev/null' EXIT
wait_port 5454 || { echo "the upstream did not come up"; exit 1; }

one() { # one <A|B> <binary> <sample>
	local name=$1 bin=$2 s=$3
	if [ -n "${FRONT_GOMAXPROCS:-}" ]; then
		GOMAXPROCS=$FRONT_GOMAXPROCS "$bin" start -c $W/front.yaml >$W/front-$name.log 2>&1 &
	else
		"$bin" start -c $W/front.yaml >$W/front-$name.log 2>&1 &
	fi
	local pid=$!
	wait_port 5353 || { echo "the server did not come up"; kill -INT $pid; return; }
	sleep 0.5
	"$DNSLOAD" -hosts "$HOSTS" -qtype mix -n 100000 -c "$CONC" >/dev/null 2>&1 # warm-up, not reported
	for qt in A mix; do
		"$DNSLOAD" -hosts "$HOSTS" -qtype $qt -n "$N" -c "$CONC" -ge 1s -pid $pid 2>&1 |
			awk -v name=$name -v s=$s -v qt=$qt '
				/qps=/ {split($0,a,"qps="); q=a[2]}
				/p50=/ {for (i=1;i<=NF;i++) {split($i,kv,"="); v[kv[1]]=kv[2]}}
				/timeouts=/ {for (i=1;i<=NF;i++) {split($i,kv,"="); v[kv[1]]=kv[2]}}
				/per 1000/ {cpu=$(NF-4)}
				END {printf "%s %d %s qps=%d p50us=%s p99us=%s maxus=%s ge1s=%s timeouts=%s errors=%s cpu_ms_per_1000=%s\n", name, s, qt, q, v["p50"], v["p99"], v["max"], v["ge"], v["timeouts"], v["errors"], cpu}'
	done
	kill -INT $pid
	wait $pid 2>/dev/null
}

echo "# A=$BIN_A B=$BIN_B clients=$CONC upstream=$UPSTREAM_PROTO upstream_sleep_ms=$UPSTREAM_SLEEP_MS front_gomaxprocs=${FRONT_GOMAXPROCS:-default} queries_per_run=$N $(date -u +%FT%TZ)"
for s in $(seq 1 "$SAMPLES"); do
	if [ $((s % 2)) -eq 1 ]; then
		one A "$BIN_A" $s
		one B "$BIN_B" $s
	else
		one B "$BIN_B" $s
		one A "$BIN_A" $s
	fi
done
