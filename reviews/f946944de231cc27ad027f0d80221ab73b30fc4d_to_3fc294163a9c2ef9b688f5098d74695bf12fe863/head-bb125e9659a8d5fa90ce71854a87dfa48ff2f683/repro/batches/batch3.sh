#!/usr/bin/env bash
# Third device batch: the real configuration, real names, real servers,
# before (HEAD 3fc2941) against after (hw_delay at its default), then the
# probe check of the default.
cd "$(dirname "$0")"
A=/tmp/hwdelay/mosdns-after B=/tmp/hwdelay/mosdns-before
# One new host at a time, gateway and resolver 192.168.6.1.
for i in 1 2 3 4; do
	./real_round.sh seq6-before-$i $B none gw6 seq
	./real_round.sh seq6-after-$i  $A none gw6 seq
done
./real_round.sh seq6-after-5 $A none gw6 seq
./real_round.sh seq6-after-6 $A none gw6 seq
# The cold burst of the original report (25 hosts at once), then the same
# burst again in the same process.
for i in 1 2 3 4 5 6 7 8; do
	./real_round.sh burst6-before-$i $B none gw6 burst again
	./real_round.sh burst6-after-$i  $A none gw6 burst again
done
# The other gateway and resolver, 192.168.8.1.
for i in 1 2; do
	./real_round.sh seq8-before-$i $B none gw8 seq
	./real_round.sh seq8-after-$i  $A none gw8 seq
done
for i in 1 2 3; do
	./real_round.sh burst8-before-$i $B none gw8 burst again
	./real_round.sh burst8-after-$i  $A none gw8 burst again
done
echo REAL DONE
./chip_round.sh page-default    $A none -mode page   -rounds 200 -gap 300ms -base 81920
./chip_round.sh single-default2 $A none -mode single -rounds 600 -gap 50ms  -base 104448
echo BATCH3 DONE
