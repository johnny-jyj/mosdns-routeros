#!/usr/bin/env bash
# Sixth device batch: the repository's hwdelay-check, and the default of
# 100 ms. First with hw_delay 0 (what the tool reports on this switch), then
# with the default: single names, bursts 3 s apart, and the real servers.
cd "$(dirname "$0")"
A=/tmp/hwdelay/mosdns-after
./tool_round.sh tool-single-d0      $A 0    -mode single -rounds 200 -base 2000
./tool_round.sh tool-burst-d0       $A 0    -mode burst  -rounds 30  -gap 3s -base 4000
./tool_round.sh tool-single-default $A none -mode single -rounds 400 -base 8000
./tool_round.sh tool-burst-default  $A none -mode burst  -rounds 200 -gap 3s -base 12000
for i in 1 2 3 4 5 6; do
	./real_round.sh seq6-d100-$i $A none gw6 seq
done
for i in 1 2 3 4 5 6 7 8 9 10; do
	./real_round.sh burst6-d100-$i $A none gw6 burstip
done
echo BATCH6 DONE
