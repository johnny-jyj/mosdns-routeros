#!/usr/bin/env bash
# Second device batch: the tail. With hw_delay 0 the time still missing at
# release is the chip-install time itself, so one long run of each kind shows
# what any candidate hw_delay would have left uncovered.
cd "$(dirname "$0")"
A=/tmp/hwdelay/mosdns-after
./chip_round.sh page-d0-long    $A 0 -mode page   -rounds 300  -gap 300ms -base 40960
./chip_round.sh single-d0-long  $A 0 -mode single -rounds 2500 -gap 50ms  -base 65536
echo BATCH2 DONE
