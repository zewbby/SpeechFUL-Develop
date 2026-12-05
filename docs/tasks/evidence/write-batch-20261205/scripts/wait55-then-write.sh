#!/usr/bin/env bash
# usage: wait55-then-write.sh <rps> <outdir>
set -u
RPS="$1"; OUTDIR="$2"
DEV=/home/dev/hnuhole-dev
for i in $(seq 1 90); do
  LINE=$(psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -f /mnt/e/speechful-loadtest/pg-postdist.sql)
  echo "$(date +%H:%M:%S) drain $LINE"
  AVG=$(printf '%s' "$LINE" | awk -F'|' '{print $3}')
  if [ -n "$AVG" ] && [ "$AVG" -le 55 ]; then
    echo "drain-ready avg=$AVG; starting $RPS"
    exec bash /mnt/e/speechful-loadtest/phase-write.sh "$RPS" "$OUTDIR"
  fi
  sleep 20
done
echo "drain-timeout" >&2
exit 1
