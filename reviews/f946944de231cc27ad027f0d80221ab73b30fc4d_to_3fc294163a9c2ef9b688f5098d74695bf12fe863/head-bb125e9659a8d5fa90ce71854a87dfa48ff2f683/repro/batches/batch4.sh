#!/usr/bin/env bash
# Fourth device batch: the set path (conflict: replace changes the gateway of
# an existing route), the wait:false path, and more cold bursts against the
# real servers.
cd "$(dirname "$0")"
A=/tmp/hwdelay/mosdns-after B=/tmp/hwdelay/mosdns-before
export CHIPCHECK=/tmp/hwdelay/chipcheck
# A route via 192.168.6.1 is changed to 192.168.8.1: how long after the set
# returns does the chip follow, and does the default hold cover it.
CONFLICT=replace ./chip_round.sh set-d0      $A 0    -mode set -rounds 150 -gap 50ms -nocalib -base 110000
CONFLICT=replace ./chip_round.sh set-default $A none -mode set -rounds 150 -gap 50ms -nocalib -base 111000
# wait:false: nothing is held, hw_delay is ignored (explicitly set here: a warning is expected).
WAIT=false ./chip_round.sh nowait-default $A none  -mode page -rounds 5 -gap 1500ms -nocalib -base 112000
WAIT=false ./chip_round.sh nowait-d200    $A 200ms -mode page -rounds 5 -gap 1500ms -nocalib -base 113000
WAIT=false ./chip_round.sh nowait-before  $B none  -mode page -rounds 5 -gap 1500ms -nocalib -base 114000
for i in 9 10 11 12 13 14 15 16 17 18; do
	./real_round.sh burst6-before-$i $B none gw6 burstip
	./real_round.sh burst6-after-$i  $A none gw6 burstip
done
echo BATCH4 DONE
