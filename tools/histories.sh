#!/bin/bash
# histories.sh FROM...: two people do random things to the same few files, 144 histories from
# each number. It prints how many have passed and what went wrong in the others.
#   from 10000 on programs also keep files open while other things happen to them,
#   from 20000 on the power goes at their computers now and then.
# STRAIGHT=1: over a straight line. LINE="20 15": 20 Mbit/s and 15 ms each way. STILL=50: many
# files arrive while a program still has them open. AT=12: fewer at the same moment.
# Use new numbers after each change in core/link, and count the passed ones: in a systemd
# service, which cannot make networks of its own, none of the straight ones run.
cd "$(dirname "$0")/../core/link" || exit 1
logs=${LOGS:-$(mktemp -d)}; echo "the stories are in $logs"
go test -c -o "$logs/link.test" . || exit 1
[ -w /dev/shm ] && export TMPDIR=/dev/shm # they write a lot
for from in "$@"; do
  log=$logs/$from.txt
  SEEDS=$from+144 "$logs/link.test" -test.v -test.timeout 10m -test.run '^TestTwoPeople$' -test.parallel "${AT:-20}" > "$log" 2>&1
  echo "from $from: $(grep -a -c -e '--- PASS: TestTwoPeople/' "$log") of 144 passed; failed: $(grep -a -o -e '--- FAIL: TestTwoPeople/[0-9]*' "$log" | sed 's#.*/##' | tr '\n' ' ')"
  awk '/--- FAIL: TestTwoPeople\//{f=$3} /_test.go:[0-9]+: /{if ($0 !~ /BOX/ && f) print f": "$0}' "$log" | sed 's/TestTwoPeople.//' | cut -c1-260 | head -25
done
