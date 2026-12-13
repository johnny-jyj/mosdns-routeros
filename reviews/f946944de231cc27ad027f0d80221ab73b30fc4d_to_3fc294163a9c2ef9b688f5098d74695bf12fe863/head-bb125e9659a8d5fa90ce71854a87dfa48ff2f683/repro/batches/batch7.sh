#!/usr/bin/env bash
# Seventh device batch: cold bursts against the real servers again, the
# binary before the fix and the default of 100 ms alternating, because two
# consecutive rounds of batch 6 had slow answers from one backend.
cd "$(dirname "$0")"
A=/tmp/hwdelay/mosdns-after B=/tmp/hwdelay/mosdns-before
for i in 19 20 21 22 23 24 25 26; do
	./real_round.sh burst6-before-$i $B none gw6 burstip
	./real_round.sh burst6-d100-$((i - 8)) $A none gw6 burstip
done
echo BATCH7 DONE
