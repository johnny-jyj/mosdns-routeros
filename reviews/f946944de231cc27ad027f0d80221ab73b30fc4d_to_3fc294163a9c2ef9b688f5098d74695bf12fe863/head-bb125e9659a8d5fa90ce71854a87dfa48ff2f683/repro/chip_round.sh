#!/usr/bin/env bash
# One mosdns process against the real switch, checked with chipcheck: is every
# /32 of a DNS answer already forwarded by the new gateway when wait:true
# releases the answer?
#
#   chip_round.sh <label> <binary> <hw_delay|none> <chipcheck options...>
#
# hw_delay is written into the routeros plugin's args; "none" leaves the key
# out (a binary from before the option existed rejects it).
#
# Routes: comment mosdns-tmp-analyze, gateway 192.168.8.1, destinations only
# inside 198.18.0.0/15 (chipcheck's fake upstream returns nothing else).
# mosdns is stopped with SIGINT so on_exit: clean removes them. The router is
# checked before and after; nothing else on it is touched.
set -u
LABEL=$1 BIN=$2 HWD=$3
shift 3
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/runs}
ROSCHECK=${ROSCHECK:-$HERE/roscheck}
CHIPCHECK=${CHIPCHECK:-/tmp/hwdelay/chipcheck}
GW=${GW:-192.168.8.1}
WAIT=${WAIT:-true}         # WAIT=false: the wait:false path
CONFLICT=${CONFLICT:-keep} # CONFLICT=replace adds a second listener on :5354 whose routes go to GW2 (chipcheck -mode set)
GW2=${GW2:-192.168.6.1}
mkdir -p "$OUT"
CFG=$OUT/$LABEL.yaml
LOG=$OUT/$LABEL-mosdns.log

if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running; not starting another"
	exit 2
fi
router() { "$ROSCHECK" snap 2>&1 | tr '\n' ' ' | sed -E 's/== default == //'; }
before=$(router)
echo "== $LABEL: $(basename "$BIN") hw_delay=$HWD gw=$GW wait=$WAIT conflict=$CONFLICT"
echo "  router before: $before"
case $before in
*"gateway=192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*)
	echo "!! router is not in the expected state; not starting"
	exit 2
	;;
esac

hwline=""
[ "$HWD" != none ] && hwline="      hw_delay: $HWD"
cat >"$CFG" <<EOF
log:
  level: info
plugins:
  - tag: ros
    type: routeros
    args:
      address: 192.168.88.1:8728
      username: ${ROS_USER:?set ROS_USER and ROS_PASS to the API account of the test switch}
      password: "${ROS_PASS-}"
      timeout: 2s
      gateway: $GW
      comment: mosdns-tmp-analyze
      max_routes: 40000
      conflict: $CONFLICT
      wait: $WAIT
$hwline
      on_exit: clean
      on_start: clean
  - tag: fwd
    type: forward
    args:
      concurrent: 1
      upstreams:
        - addr: "udp://127.0.0.1:5454"
  - tag: main
    type: sequence
    args:
      - exec: \$fwd
      - exec: \$ros
  - tag: udp
    type: udp_server
    args:
      entry: main
      listen: 127.0.0.1:5353
EOF
if [ "$CONFLICT" = replace ]; then
	cat >>"$CFG" <<EOF
  - tag: other
    type: sequence
    args:
      - exec: \$fwd
      - exec: \$ros $GW2
  - tag: udp2
    type: udp_server
    args:
      entry: other
      listen: 127.0.0.1:5354
EOF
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
	tail -5 "$LOG" | cut -c1-400
	kill -INT $PID 2>/dev/null
	wait $PID 2>/dev/null
	exit 1
fi
grep -o 'routeros plugin ready.*' "$LOG" | cut -c1-200 | sed 's/^/  /'
sleep 1

"$CHIPCHECK" -label "$LABEL" -out "$OUT/$LABEL.jsonl" "$@" 2>&1 | tee "$OUT/$LABEL.txt" | grep -vE '^[0-9:.]+ (page|single|set) +[0-9]+' | sed 's/^/  /'
RC=${PIPESTATUS[0]}

kill -INT $PID
for _ in $(seq 1 2400); do
	kill -0 $PID 2>/dev/null || break
	sleep 0.5
done
if kill -0 $PID 2>/dev/null; then
	echo "!! mosdns $PID is still running 20 min after SIGINT; left alone"
	exit 3
fi
wait $PID 2>/dev/null
echo "  mosdns: $(grep -c 'all plugins were closed' "$LOG") clean shutdown line(s), warnings: $(grep -cE '\s(WARN|ERROR)\s' "$LOG"), DATA RACE $(grep -c 'DATA RACE' "$LOG"), panics $(grep -ci 'panic' "$LOG")"
grep -E '\s(WARN|ERROR)\s' "$LOG" | grep -vE 'signal received' | cut -c1-240 | head -5 | sed 's/^/    /'
after=$(router)
echo "  router after:  $after"
case $after in
*"gateway=192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*) echo "!! router state differs after the run" ;;
esac
exit "$RC"
