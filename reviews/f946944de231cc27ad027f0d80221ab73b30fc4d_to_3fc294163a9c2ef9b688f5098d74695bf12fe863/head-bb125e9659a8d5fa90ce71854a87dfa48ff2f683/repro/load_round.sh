#!/usr/bin/env bash
# The whole process on the path every query takes once its routes exist:
# udp server -> forward (to chipcheck's fake upstream on loopback, no cache)
# -> $ros, which is a pool hit. 25 names, 2 addresses each, are resolved
# once (that writes 50 routes on the switch); then dnsload asks for them
# LOAD_N times from 32 sockets, LOAD_RUNS times.
#
#   load_round.sh <label> <binary> <hw_delay|none>
set -u
LABEL=$1 BIN=$2 HWD=$3
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/runs}
ROSCHECK=${ROSCHECK:-$HERE/roscheck}
CHIPCHECK=${CHIPCHECK:-/tmp/hwdelay/chipcheck}
DNSLOAD=${DNSLOAD:-/tmp/hwdelay/dnsload}
BASE=${BASE:-125000}
CFG=$OUT/$LABEL.yaml
LOG=$OUT/$LABEL-mosdns.log
HOSTS=$OUT/$LABEL-hosts.txt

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
for k in $(seq 0 24); do echo "w$k.i$((BASE + 2 * k))n2o0.load.hwd.test"; done >"$HOSTS"

hwline=""
[ "$HWD" != none ] && hwline="      hw_delay: $HWD"
cat >"$CFG" <<CFGEND
log:
  level: warn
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

"$CHIPCHECK" -mode serve -updelay 0 >/dev/null 2>&1 &
UP=$!
"$BIN" start -c "$CFG" >"$LOG" 2>&1 &
PID=$!
sleep 3
if ! kill -0 $PID 2>/dev/null; then
	echo "mosdns did not come up:"
	tail -5 "$LOG" | cut -c1-400
	kill $UP 2>/dev/null
	exit 1
fi
# First pass writes the routes (and waits for them); the second is a warm-up.
"$DNSLOAD" -hosts "$HOSTS" -qtype A -n 25 -c 1 >/dev/null 2>&1
"$DNSLOAD" -hosts "$HOSTS" -qtype A -n 50000 -c 32 >/dev/null 2>&1
for _ in $(seq 1 "${LOAD_RUNS:-3}"); do
	"$DNSLOAD" -hosts "$HOSTS" -qtype A -n "${LOAD_N:-300000}" -c 32 -pid $PID -label "$LABEL" 2>&1
done | tee "$OUT/$LABEL-load.txt" | grep -E "qps=|server cpu" | paste - - | sed -E 's/ wall=[0-9.]+s//; s/\t +server cpu: [0-9.]+s total,/  cpu/; s/^/  /'

kill -INT $PID
for _ in $(seq 1 240); do
	kill -0 $PID 2>/dev/null || break
	sleep 0.5
done
wait $PID 2>/dev/null
kill $UP 2>/dev/null
wait $UP 2>/dev/null
echo "  router after: $(router)"
