#!/usr/bin/env bash
# One cold cycle against the real switch: start mosdns, run the given steps,
# stop it with SIGINT (never SIGKILL: on_exit clean must run), then summarise
# its log.
#
#   e2e_cycle.sh <tag> <binary> <config> <step>...
#
# Steps:
#   burst_dns    cold/warm DNS burst of the 25 hosts (burst_dns.py)
#   burst_hosts  the same with TCP+TLS to every host (burst_hosts.py)
#   load         LOAD_N (100k) A, AAAA and mixed queries for the 25 hosts,
#                LOAD_ROUNDS (1) times, after a warm-up (dnsload)
#   checks       single queries for the rows of the decision table (dig)
#   goroutines   print the goroutine count of the process
#   sleepN       sleep N seconds
#
# Router state is not checked here; check the route count on the router
# afterwards.
#
# Needs next to this script: burst_dns.py, huawei_hosts.txt, and for the
# burst_hosts step burst_hosts.py and waterfall.py from the repro/ directory
# of the previous incident record (head-89c7823). The load step needs the
# dnsload binary (repro/dnsload, `go build -o /tmp/dnsload .`) or DNSLOAD set.
# Output goes to ./out, or to $OUT. The mosdns log goes to /tmp/probe-e2e.
#
# This is the script the runs in evidence/ were made with, except that the
# directory it lives in was a fixed path there.
set -u
TAG=$1 BIN=$2 CFG=$3
shift 3
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/out}
LOG=/tmp/probe-e2e/$TAG.log
mkdir -p "$OUT" /tmp/probe-e2e
cd "$HERE" || exit 2

if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running; not starting another"
	exit 2
fi

"$BIN" start -c "$CFG" >"$LOG" 2>&1 &
PID=$!
for _ in $(seq 1 60); do
	grep -q "all plugins are loaded" "$LOG" 2>/dev/null && break
	kill -0 $PID 2>/dev/null || break
	sleep 0.5
done
if ! grep -q "all plugins are loaded" "$LOG"; then
	echo "mosdns did not come up:"
	tail -5 "$LOG" | cut -c1-300
	kill -INT $PID 2>/dev/null
	wait $PID 2>/dev/null
	exit 1
fi
echo "== $TAG: pid $PID, $(basename "$BIN"), $(basename "$CFG")"
sleep 2

goroutines() { curl -s --max-time 5 '127.0.0.1:19191/debug/pprof/goroutine?debug=1' | head -1; }
ask() { # ask <name> <type> [dig options]: prints "rcode N", N = records of that type in the ANSWER section
	# Only the answer section is printed (+noall +answer): on a cache miss the
	# upstream resolver also sends NS records and their addresses in the
	# authority and additional sections, and counting those made a 1-record
	# answer look like 4 or 6.
	local name=$1 type=$2
	shift 2
	dig @127.0.0.1 -p 5353 +tries=1 +time=6 +noall +comments +answer "$@" "$name" "$type" 2>&1 |
		awk -v t="$type" '/status:/ {gsub(",","",$6); rc=$6} $4==t && $3=="IN" && !/^;/ {n++} END {printf "%s %d", (rc==""?"NO-REPLY":rc), n}'
}

n=0
for step in "$@"; do
	n=$((n + 1))
	case $step in
	burst_dns)
		python3 -u burst_dns.py >"$OUT/$TAG-$n-burst_dns.txt" 2>&1
		tail -4 "$OUT/$TAG-$n-burst_dns.txt" | sed "s/^/  [$n burst_dns] /"
		;;
	burst_hosts)
		python3 -u burst_hosts.py >"$OUT/$TAG-$n-burst_hosts.txt" 2>&1
		grep -E "^burst wall|^dns max| ERR " "$OUT/$TAG-$n-burst_hosts.txt" | sed "s/^/  [$n burst_hosts] /"
		awk 'NR>3 && $5 ~ /^[0-9]+$/ {r+=$5} END {printf "  ['"$n"' burst_hosts] total retransmissions %d\n", r}' "$OUT/$TAG-$n-burst_hosts.txt"
		;;
	load)
		# A warm-up that is not reported, then each kind LOAD_ROUNDS times.
		"${DNSLOAD:-/tmp/dnsload}" -hosts huawei_hosts.txt -qtype mix -n 100000 -c 32 >/dev/null 2>&1
		for _ in $(seq 1 "${LOAD_ROUNDS:-1}"); do
			for qt in A AAAA mix; do
				"${DNSLOAD:-/tmp/dnsload}" -hosts huawei_hosts.txt -qtype $qt -n "${LOAD_N:-100000}" -c 32 -pid $PID -label "$TAG" 2>&1
			done
		done | tee "$OUT/$TAG-$n-load.txt" | grep -E "qps=|server cpu" | paste - - | sed -E "s/^$TAG //; s/ wall=[0-9.]+s//; s/\t +server cpu: [0-9.]+s total,/  cpu/; s/^/  [$n load] /"
		;;
	checks)
		{
			echo "A    consumer.huawei.com           udp: $(ask consumer.huawei.com A)"
			echo "AAAA consumer.huawei.com           udp: $(ask consumer.huawei.com AAAA)"
			echo "A    consumer.huawei.com           tcp: $(ask consumer.huawei.com A +tcp)"
			echo "AAAA consumer.huawei.com           tcp: $(ask consumer.huawei.com AAAA +tcp)"
			echo "MX   huawei.com                    udp: $(ask huawei.com MX)"
			echo "AAAA no-such-name-zz91.huawei.com  udp: $(ask no-such-name-zz91.huawei.com AAAA)"
			echo "A    no-such-name-zz91.huawei.com  udp: $(ask no-such-name-zz91.huawei.com A)"
			for h in ${V6ONLY:-}; do
				echo "AAAA $h (AAAA only)  udp: $(ask "$h" AAAA)"
				echo "A    $h (AAAA only)  udp: $(ask "$h" A)"
				echo "AAAA $h again        udp: $(ask "$h" AAAA)"
			done
			for h in ${V4ONLY:-}; do
				echo "AAAA $h (has A)  udp: $(ask "$h" AAAA)"
				echo "A    $h (has A)  udp: $(ask "$h" A)"
			done
		} | tee "$OUT/$TAG-$n-checks.txt" | sed "s/^/  [$n checks] /"
		;;
	goroutines)
		echo "  [$n goroutines] $(goroutines)"
		;;
	sleep*)
		sleep "${step#sleep}"
		;;
	*)
		echo "unknown step $step"
		;;
	esac
done

RSS=$(awk '/VmRSS/ {print $2}' /proc/$PID/status 2>/dev/null)
kill -INT $PID
for _ in $(seq 1 240); do
	kill -0 $PID 2>/dev/null || break
	sleep 0.5
done
if kill -0 $PID 2>/dev/null; then
	echo "!! mosdns $PID is still running 120s after SIGINT; left alone"
	exit 3
fi
wait $PID 2>/dev/null
echo "  exit: $(grep -c 'all plugins were closed' "$LOG") clean shutdown line(s), rss before exit ${RSS:-?} kB"
echo "  log: queries $(grep -c 'query summary' "$LOG"), rcode!=0 $(grep 'query summary' "$LOG" | grep -vc '"rcode": 0'), reference errors $(grep -c 'reference query routine err' "$LOG"), DATA RACE $(grep -c 'DATA RACE' "$LOG"), panics $(grep -ci 'panic' "$LOG")"
grep 'query summary' "$LOG" | grep -v '"rcode": 0' | sed -E 's/.*"qname": "([^"]+)", "qtype": ([0-9]+).*"rcode": ([0-9]+).*/    rcode \3 qtype \2 \1/' | sort | uniq -c | head -8
grep -E '\s(WARN|ERROR)\s' "$LOG" | grep -vE 'signal received|use of closed network connection|routeros sync repaired|AAAA answers ignored' | cut -c1-260 | head -8
exit 0
