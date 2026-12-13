#!/usr/bin/env bash
# One mosdns process against the real switch for the checks of the fixes of
# the 2026-12-13 review.
#
#   dev_round.sh <label> <binary> <scenario>
#
# Environment: ROS_USER, ROS_PASS  the API account of the test switch
#              ROSCHECK  a small tool that prints the router's state (not
#                        part of this record; see the earlier device scripts)
#              EXTRA  lines added to the routeros plugin's args (8 spaces of
#                     indent), e.g. $'      wait_timeout: 3s'
#              TIMEOUT the plugin's timeout (default 2s)
#
# Like the earlier device scripts: routes carry the comment
# mosdns-tmp-analyze, go to gateway 192.168.8.1, and their destinations are
# inside 198.18.0.0/15 only (devcheck's fake upstream answers nothing else
# unless a name says "lit-"). mosdns is stopped with SIGINT, so on_exit:
# clean removes them. The router is checked before and after; nothing else
# on it is touched. Written for one test network.
set -u
LABEL=$1 BIN=$2 SCN=$3
HERE=$(cd "$(dirname "$0")" && pwd)
OUT=${OUT:-$HERE/runs}
ROSCHECK=${ROSCHECK:-$HERE/../../roscheck/roscheck}
DEV=${DEVCHECK:-/tmp/rosdev/devcheck}
TIMEOUT=${TIMEOUT:-2s}
EXTRA=${EXTRA:-}
mkdir -p "$OUT"
CFG=$OUT/$LABEL.yaml
LOG=$OUT/$LABEL-mosdns.log

if pgrep -f ' start -c ' >/dev/null; then
	echo "a mosdns instance is already running; not starting another"
	exit 2
fi
router() { "$ROSCHECK" snap 2>&1 | tr '\n' ' ' | sed -E 's/== default == //; s/active=true comment=static default -> OpenWrt via VLAN5 distance=1 dst-address=0.0.0.0\/0 gateway=192.168.5.1 routing-table=main static=true/default->192.168.5.1/'; }
before=$(router)
echo "== $LABEL: $(basename "$BIN") scenario=$SCN timeout=$TIMEOUT ${EXTRA:+extra: $(echo "$EXTRA" | tr -s ' \n' ' ')}"
echo "  router before: $before"
case $before in
*"default->192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*)
	echo "!! router is not in the expected state; not starting"
	exit 2
	;;
esac

ADDR=192.168.88.1:8728
MAXR=40000
STATIC=""
case $SCN in
sync) ADDR=127.0.0.1:18728 ;;
evict) MAXR=128 ;;
evict64) MAXR=6400 ;;
static) STATIC=$'      static:\n        - gateway: 192.168.8.1\n          ips: ["198.18.250.0/24"]' ;;
esac
cat >"$CFG" <<CFGEND
log:
  level: info
api:
  http: "127.0.0.1:9091"
plugins:
  - tag: ros
    type: routeros
    args:
      address: $ADDR
      username: ${ROS_USER:?set ROS_USER and ROS_PASS to the API account of the test switch}
      password: "${ROS_PASS-}"
      timeout: $TIMEOUT
      gateway: 192.168.8.1
      comment: mosdns-tmp-analyze
      max_routes: $MAXR
      wait: true
      on_exit: clean
      on_start: clean
$EXTRA
$STATIC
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

"$DEV" serve &
UP=$!
PX=""
if [ "$SCN" = sync ]; then
	"$DEV" proxy &
	PX=$!
fi
sleep 0.3
"$BIN" start -c "$CFG" >"$LOG" 2>&1 &
PID=$!
for _ in $(seq 1 60); do
	grep -q "all plugins are loaded" "$LOG" 2>/dev/null && break
	kill -0 $PID 2>/dev/null || break
	sleep 0.5
done
if ! grep -q "all plugins are loaded" "$LOG"; then
	echo "  mosdns did not come up:"
	tail -3 "$LOG" | cut -c1-300 | sed 's/^/    /'
	kill -INT $PID 2>/dev/null
	wait $PID 2>/dev/null
	kill $UP $PX 2>/dev/null
	exit 1
fi
grep -o 'routeros plugin ready.*' "$LOG" | cut -c1-330 | sed 's/^/  /'

now() { date +%s.%N; }
since() { echo "$(now) - $1" | bc -l | xargs printf '%.2f'; }
# pool: "<dynamic> <synced> <inflight> <offline>" from the plugin's own view (no router command).
pool() { curl -s --max-time 5 http://127.0.0.1:9091/plugins/ros/routes | python3 -c '
import json,sys
try: r=[x for x in json.load(sys.stdin) if not x.get("static")]
except Exception: print("? ? ? ?"); sys.exit()
c=lambda s: sum(1 for x in r if x["state"]==s)
print(len(r), c("synced"), c("inflight"), c("offline"))'; }
# wait_synced <n> <seconds>: until the pool has n synced dynamic routes and none in flight or offline.
wait_synced() {
	local t0; t0=$(now)
	for _ in $(seq 1 $(($2 * 5))); do
		set -- "$1" "$2" $(pool)
		[ "$4" = "$1" ] && [ "$5" = 0 ] && [ "$6" = 0 ] && { echo "  pool: $4 synced after $(since "$t0")s more"; return 0; }
		sleep 0.2
	done
	echo "  !! pool not settled: dynamic=$3 synced=$4 inflight=$5 offline=$6 (wanted $1 synced)"
	return 1
}
onrouter() { "$ROSCHECK" count | sed -n 's/^done ret=//p'; }

T0=$(now)
case $SCN in
burst)
	# 300 new addresses at once: 300 adds queue on the router for about 8 s.
	"$DEV" burst -tag burst1 -from 1000 -count 300 | sed 's/^/  /'
	wait_synced 300 60
	echo "  all 300 routes confirmed $(since "$T0")s after the burst started; on the router: $(onrouter)"
	t=$(now)
	curl -s --max-time 600 -X POST -H 'X-Mosdns-Confirm: flush' http://127.0.0.1:9091/plugins/ros/flush >/dev/null
	echo "  flush of 300 routes took $(since "$t")s; on the router: $(onrouter)"
	"$DEV" burst -tag burst2 -from 2000 -count 300 | sed 's/^/  /'
	wait_synced 300 60
	;;
sync)
	"$DEV" burst -tag warm -from 3000 -count 20 | sed 's/^/  /'
	wait_synced 20 30
	curl -s http://127.0.0.1:18729/cut | sed 's/^/  proxy: /'
	sleep 0.2
	# Learned while the API is away: answered at once, written by the reconciliation.
	# 100 in flight, not all 300 in one instant: that overflows the buffer of
	# mosdns's UDP socket now and then, and the kernel drops queries
	# (seen in runs sync-new, sync-new3, sync-new4).
	"$DEV" burst -tag offline -from 3100 -count 300 -conc 100 | sed 's/^/  /'
	curl -s http://127.0.0.1:18729/allow | sed 's/^/  proxy: /'
	t=$(now)
	for _ in $(seq 1 200); do
		grep -q "routeros api reconnected" "$LOG" && break
		sleep 0.05
	done
	echo "  reconnected $(since "$t")s after the proxy came back; the reconciliation now adds 300 routes"
	sleep 0.5
	# During the reconciliation: new addresses, and one that is in the pool.
	"$DEV" q "hit.i3000.again.dev.test" | sed 's/^/  pool hit during the reconciliation: /'
	"$DEV" burst -tag during -from 3500 -count 30 | sed 's/^/  /'
	wait_synced 350 90
	echo "  on the router: $(onrouter)"
	;;
evict)
	# max_routes 128 and 600 new addresses, 8 queries in flight: every 64
	# new addresses evict 64 routes, removed with one command of 64.
	"$DEV" burst -tag evict -from 4000 -count 600 -conc 8 | sed 's/^/  /'
	sleep 3
	set -- $(pool)
	echo "  pool: dynamic=$1 synced=$2 inflight=$3 offline=$4; on the router: $(onrouter)"
	;;
evict64)
	# max_routes 6400: an eviction removes 64 routes with one command, which
	# keeps the router silent for about 1.6 s. Fill the pool, then 640 more
	# new addresses with 16 queries in flight: adds wait behind those removes.
	"$DEV" burst -tag fill -from 10000 -count 6400 -conc 16 | sed 's/^/  /'
	wait_synced 6400 120
	t=$(now)
	"$DEV" burst -tag evicting -from 20000 -count 640 -conc 16 | sed 's/^/  /'
	sleep 3
	set -- $(pool)
	echo "  after $(since "$t")s: pool dynamic=$1 synced=$2 inflight=$3 offline=$4; on the router: $(onrouter)"
	# The removes of the evicted routes are still being worked through.
	for _ in $(seq 1 60); do
		[ "$(onrouter)" = 6400 ] && break
		sleep 1
	done
	echo "  after $(since "$t")s: on the router: $(onrouter)"
	;;
exclude)
	for n in lit-0-0-0-0 lit-127-0-0-1 lit-169-254-1-1 lit-224-0-0-251 lit-255-255-255-255 lit-10-1-2-3 lit-172-16-5-5 lit-192-168-88-1 \
		lit-0-0-0-0.i5000 i5001 lit-198-19-0-7 i5002; do
		"$DEV" q "$n.x.dev.test" | sed 's/^/  /'
	done
	sleep 0.5
	set -- $(pool)
	echo "  pool: dynamic=$1 synced=$2; on the router: $(onrouter)"
	"$ROSCHECK" raw /ip/route/print "?comment=mosdns-tmp-analyze" "=.proplist=dst-address" | grep -o 'dst-address=[0-9./]*' | sort | tr '\n' ' ' | sed 's/^/  routes: /'
	echo
	;;
static)
	"$DEV" q "i64001.x.dev.test" "i64002.y.dev.test" "i64003.i5100.z.dev.test" "i64003.i5100.z2.dev.test" | sed 's/^/  /'
	sleep 0.5
	set -- $(pool)
	echo "  pool: dynamic=$1 synced=$2; on the router (static /24 included): $(onrouter)"
	;;
burst80)
	# 80 new addresses at once: about 1.5 s of adds.
	"$DEV" burst -tag burst80 -from 30000 -count 80 | sed 's/^/  /'
	wait_synced 80 30
	echo "  on the router: $(onrouter)"
	;;
seq)
	# One new name after the other: what a single cold lookup costs.
	"$DEV" burst -tag seq -from 6000 -count 60 -conc 1 | sed 's/^/  /'
	"$DEV" burst -tag again -from 6000 -count 60 -conc 1 | sed 's/^/  /'
	;;
*)
	echo "unknown scenario $SCN"
	;;
esac

t=$(now)
kill -INT $PID
for _ in $(seq 1 2400); do
	kill -0 $PID 2>/dev/null || break
	sleep 0.25
done
if kill -0 $PID 2>/dev/null; then
	echo "!! mosdns $PID is still running 10 min after SIGINT; left alone"
	kill $UP $PX 2>/dev/null
	exit 3
fi
wait $PID 2>/dev/null
echo "  exit took $(since "$t")s"
kill $UP $PX 2>/dev/null
wait $UP $PX 2>/dev/null
c() { grep -c "$1" "$LOG"; }
echo "  log: connection lost x$(c 'connection lost'), add route failed x$(c 'add route failed'), sync lines x$(c 'routeros sync'), answered before confirmed x$(c 'did not confirm'), answered during reconciliation x$(c 'reconciliation still running'), no route written x$(c 'no route written'), removing routes x$(c 'removing routes'), clean shutdown x$(c 'all plugins were closed'), DATA RACE x$(c 'DATA RACE'), panic x$(grep -ci 'panic' "$LOG")"
grep -E '\s(WARN|ERROR)\s' "$LOG" | grep -vE 'signal received' | sed -E 's/^[^ \t]+[ \t]+//' | cut -c1-200 | sort | uniq -c | sort -rn | head -6 | sed 's/^/    /'
after=$(router)
echo "  router after:  $after"
case $after in
*"default->192.168.5.1"*"comment-tmp == done ret=0"*) ;;
*) echo "!! router state differs after the run" ;;
esac
