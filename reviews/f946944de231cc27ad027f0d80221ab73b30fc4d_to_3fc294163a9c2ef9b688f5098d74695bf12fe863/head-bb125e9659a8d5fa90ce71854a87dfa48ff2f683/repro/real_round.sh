#!/usr/bin/env bash
# One cold mosdns process with the real configuration against the real
# switch, real names and real servers: resolve, connect the moment the A
# answer arrives, TLS, read the response header.
#
#   real_round.sh <label> <binary> <hw_delay|none> <gw6|gw8> <step>...
#
# The configuration is testjyj_prefer_probe.yaml, or $CONFIG (wait: true, prefer_probe
# ipv4 + probe_done, comment mosdns-tmp-analyze, on_exit clean). hw_delay is
# added to the routeros args unless it is "none". gw8 replaces the upstream
# resolver and route gateway 192.168.6.1 by 192.168.8.1.
#
# Steps:
#   burst   all 25 hosts at once (burst_hosts.py), the cold burst
#   burstip the same with burst_hosts_ip.py, which also prints the address
#           each host connected to
#   seq     the 25 hosts one after the other (seq_hosts.py)
#   again   burst once more in the same process: routes are in place
#
# mosdns is stopped with SIGINT so on_exit: clean removes its routes. The
# router is checked before and after.
set -u
LABEL=$1 BIN=$2 HWD=$3 GWSEL=$4
shift 4
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/runs}
ROSCHECK=${ROSCHECK:-$HERE/roscheck}
mkdir -p "$OUT"
CFG=$OUT/$LABEL.yaml
LOG=$OUT/$LABEL-mosdns.log

if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running; not starting another"
	exit 2
fi
router() { "$ROSCHECK" snap 2>&1 | tr '\n' ' ' | sed -E 's/== default == //; s/active=true comment=static default -> OpenWrt via VLAN5 distance=1 dst-address=0.0.0.0\/0 gateway=192.168.5.1 routing-table=main static=true/default->192.168.5.1/'; }
before=$(router)
case $before in
*"default->192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*)
	echo "!! router is not in the expected state; not starting: $before"
	exit 2
	;;
esac

sed -E 's/^  level: debug/  level: info/' "${CONFIG:-$HERE/testjyj_prefer_probe.yaml}" >"$CFG"
[ "$HWD" != none ] && sed -i -E "s/^(      wait: true)\$/\1\n      hw_delay: $HWD/" "$CFG"
[ "$GWSEL" = gw8 ] && sed -i -E 's/192\.168\.6\.1/192.168.8.1/g' "$CFG"

"$BIN" start -c "$CFG" >"$LOG" 2>&1 &
PID=$!
for _ in $(seq 1 60); do
	grep -q "all plugins are loaded" "$LOG" 2>/dev/null && break
	kill -0 $PID 2>/dev/null || break
	sleep 0.5
done
if ! grep -q "all plugins are loaded" "$LOG"; then
	echo "mosdns did not come up:"
	tail -5 "$LOG" | cut -c1-400
	kill -INT $PID 2>/dev/null
	wait $PID 2>/dev/null
	exit 1
fi
echo "== $LABEL: $(basename "$BIN") hw_delay=$HWD $GWSEL  $(grep -o '"wait": [a-z]*.*"on_exit"' "$LOG" | sed 's/, "on_exit"//')"
sleep 2

n=0
for step in "$@"; do
	n=$((n + 1))
	case $step in
	burst | again)
		python3 -u "$HERE/burst_hosts.py" >"$OUT/$LABEL-$n-$step.txt" 2>&1
		grep -E "^burst wall|^dns max| ERR " "$OUT/$LABEL-$n-$step.txt" | sed "s/^/  [$n $step] /"
		;;
	burstip)
		# The same burst; the output also has the address each host connected to.
		python3 -u "$HERE/burst_hosts_ip.py" >"$OUT/$LABEL-$n-burst.txt" 2>&1
		grep -E "^burst wall|^dns max| ERR " "$OUT/$LABEL-$n-burst.txt" | sed "s/^/  [$n burst] /"
		;;
	seq)
		python3 -u "$HERE/seq_hosts.py" >"$OUT/$LABEL-$n-$step.txt" 2>&1
		grep -E "^seq wall|^cold | ERR " "$OUT/$LABEL-$n-$step.txt" | sed "s/^/  [$n $step] /"
		;;
	*) echo "unknown step $step" ;;
	esac
done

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
echo "  mosdns: $(grep -c 'all plugins were closed' "$LOG") clean shutdown line(s), DATA RACE $(grep -c 'DATA RACE' "$LOG"), panics $(grep -ci 'panic' "$LOG")"
grep -E '\s(WARN|ERROR)\s' "$LOG" | grep -vE 'signal received|use of closed network connection|routeros sync repaired|AAAA answers ignored' | cut -c1-240 | head -5 | sed 's/^/    /'
after=$(router)
echo "  router: $after"
case $after in
*"default->192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*) echo "!! router state differs after the run" ;;
esac
exit 0
