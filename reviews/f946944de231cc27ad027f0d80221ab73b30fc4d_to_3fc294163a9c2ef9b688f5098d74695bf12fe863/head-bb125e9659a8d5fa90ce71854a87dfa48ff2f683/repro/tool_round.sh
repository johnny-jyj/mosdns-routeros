#!/usr/bin/env bash
# One run of the repository's hwdelay-check against the real switch, the way
# the README describes it: a test mosdns that forwards to the tool's fake
# upstream and writes routes to 192.168.8.1.
#
#   tool_round.sh <label> <mosdns binary> <hw_delay|none> <hwdelay-check options...>
set -u
LABEL=$1 BIN=$2 HWD=$3
shift 3
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/runs}
ROSCHECK=${ROSCHECK:-$HERE/roscheck}
TOOL=${TOOL:-/tmp/hwdelay/hwdelay-check}
CFG=$OUT/$LABEL.yaml
LOG=$OUT/$LABEL-mosdns.log

if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running; not starting another"
	exit 2
fi
router() { "$ROSCHECK" snap 2>&1 | tr '\n' ' ' | sed -E 's/== default == //'; }
case $(router) in
*"gateway=192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*)
	echo "!! router is not in the expected state; not starting"
	exit 2
	;;
esac

hwline=""
[ "$HWD" != none ] && hwline="      hw_delay: $HWD"
cat >"$CFG" <<CFGEND
log:
  level: info
plugins:
  - tag: ros
    type: routeros
    args:
      address: 192.168.88.1:8728
      username: ${ROS_USER:?set ROS_USER and ROS_PASS to the API account of the test switch}
      password: "${ROS_PASS-}"
      gateway: 192.168.8.1
      comment: mosdns-tmp-analyze
$hwline
      on_exit: clean
      on_start: clean
  - tag: fwd
    type: forward
    args:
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
"$TOOL" -gateway 192.168.8.1 -dev enp1s0f1np1 -src 192.168.20.240 -out "$OUT/$LABEL.jsonl" "$@" 2>&1 | tee "$OUT/$LABEL.txt" | sed 's/^/  /'
RC=${PIPESTATUS[0]}
echo "  hwdelay-check exit $RC"
kill -INT $PID
for _ in $(seq 1 1200); do
	kill -0 $PID 2>/dev/null || break
	sleep 0.5
done
wait $PID 2>/dev/null
echo "  mosdns: $(grep -c 'all plugins were closed' "$LOG") clean shutdown line(s)"
echo "  router after: $(router)"
