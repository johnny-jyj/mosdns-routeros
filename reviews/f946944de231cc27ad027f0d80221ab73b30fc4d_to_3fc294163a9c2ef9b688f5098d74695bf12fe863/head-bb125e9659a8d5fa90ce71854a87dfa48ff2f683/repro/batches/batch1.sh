#!/usr/bin/env bash
# First device batch: how much of the chip-install time is still missing when
# an answer is released, with hw_delay 0, 50ms, and the default (100ms).
cd "$(dirname "$0")"
A=/tmp/hwdelay/mosdns-after B=/tmp/hwdelay/mosdns-before
./chip_round.sh single-d50      $A 50ms  -mode single -rounds 300  -gap 100ms -base 8192
./chip_round.sh single-default  $A none  -mode single -rounds 1500 -gap 50ms  -base 12288
./chip_round.sh page-d0         $A 0     -mode page   -rounds 40   -gap 300ms -base 20480
./chip_round.sh page-d100       $A 100ms -mode page   -rounds 60   -gap 300ms -base 24576
./chip_round.sh single-before   $B none  -mode single -rounds 100  -gap 100ms -base 30000
./chip_round.sh page-before     $B none  -mode page   -rounds 10   -gap 300ms -base 32768
echo BATCH1 DONE
