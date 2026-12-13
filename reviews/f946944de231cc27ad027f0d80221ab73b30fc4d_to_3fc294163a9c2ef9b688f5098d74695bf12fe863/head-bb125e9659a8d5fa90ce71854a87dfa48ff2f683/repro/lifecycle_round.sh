#!/usr/bin/env bash
# Flush and shutdown while routes are being written and held for hw_delay,
# on the real switch.
#
#   lifecycle_round.sh <label> <binary> <hw_delay|none>
#
# mosdns runs with the management API on 127.0.0.1:19191. chipcheck sends
# page bursts in the background. Meanwhile: POST /flush twice (each must
# return a result without an error and leave the pool consistent), then
# SIGINT in the middle of a burst. After the exit the router must hold no
# route with the test comment, and mosdns must have shut down cleanly.
set -u
LABEL=$1 BIN=$2 HWD=$3
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/runs}
ROSCHECK=${ROSCHECK:-$HERE/roscheck}
CHIPCHECK=${CHIPCHECK:-/tmp/hwdelay/chipcheck}
BASE=${BASE:-116000}
CFG=$OUT/$LABEL.yaml
LOG=$OUT/$LABEL-mosdns.log

if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running; not starting another"
	exit 2
fi
router() { "$ROSCHECK" snap 2>&1 | tr '\n' ' ' | sed -E 's/== default == //'; }
before=$(router)
case $before in
*"gateway=192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*)
	echo "!! router is not in the expected state; not starting: $before"
	exit 2
	;;
esac

hwline=""
[ "$HWD" != none ] && hwline="      hw_delay: $HWD"
cat >"$CFG" <<CFGEND
log:
  level: info
api:
  http: "127.0.0.1:19191"
plugins:
  - tag: ros
    type: routeros
    args:
      address: 192.168.88.1:8728
      username: ${ROS_USER:?set ROS_USER and ROS_PASS to the API account of the test switch}
      password: "${ROS_PASS-}"
      timeout: 2s
      gateway: 192.168.8.1
      comment: mosdns-tmp-analyze
      max_routes: 40000
      wait: true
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
CFGEND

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
echo "== $LABEL: $(basename "$BIN") hw_delay=$HWD  $(grep -o '"wait": [a-z]*.*"on_exit"' "$LOG" | sed 's/, "on_exit"//')"
sleep 1

# Bursts back to back; the queries that are in flight when mosdns flushes or
# stops fail or time out on the client side, which is expected here.
"$CHIPCHECK" -label "$LABEL" -out "$OUT/$LABEL.jsonl" -mode page -rounds 12 -gap 100ms -nocalib -base "$BASE" >"$OUT/$LABEL.txt" 2>&1 &
CC=$!
stats() { curl -s --max-time 5 127.0.0.1:19191/plugins/ros/stats | tr -d ' \n' | sed -E 's/.*"pool":\{([^}]*"sync_failures":[0-9]+)\}.*/\1/; s/"last_sync":\{[^}]*\},?//'; }
for n in 1 2; do
	sleep 2.2
	echo "  before flush $n: $(stats)"
	res=$(curl -s --max-time 60 -X POST -H 'X-Mosdns-Confirm: flush' 127.0.0.1:19191/plugins/ros/flush | tr -d ' \n')
	echo "  flush $n: $res"
	echo "  after flush $n:  $(stats)"
done
sleep 1.7
echo "  before SIGINT:  $(stats)"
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
kill $CC 2>/dev/null
wait $CC 2>/dev/null
echo "  mosdns: $(grep -c 'all plugins were closed' "$LOG") clean shutdown line(s), DATA RACE $(grep -c 'DATA RACE' "$LOG"), panics $(grep -ci 'panic' "$LOG"), routes cleaned: $(grep -o 'routeros routes cleaned up.*' "$LOG" | cut -c1-80)"
grep -E '\s(WARN|ERROR)\s' "$LOG" | grep -vE 'signal received|use of closed network connection' | cut -c1-240 | sort | uniq -c | sort -rn | head -6 | sed 's/^/    /'
after=$(router)
echo "  router after: $after"
case $after in
*"gateway=192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*) echo "!! router state differs after the run" ;;
esac
