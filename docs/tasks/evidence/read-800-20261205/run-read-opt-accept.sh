#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
PSQL="psql -h $DEV/sock -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F|"
OUT=/mnt/e/speechful-loadtest
cd /home/dev/hnuhole-loadtest || exit 1

for R in 1 2; do
  $PSQL -q -c "DELETE FROM c_comments.snapshots" >/dev/null || exit 1
  $PSQL -q -f "$OUT/counter-snapshot.sql" > "/tmp/opt-before-$R.txt" || exit 1
  rm -f "sampler-read-opt-accept-$R.csv"
  echo "ts,db_conns,db_active,gate_state,snapshots_live" > "sampler-read-opt-accept-$R.csv"
  (
    END=$((SECONDS + 30 + 120 + 20))
    while [ $SECONDS -lt $END ]; do
      LINE=$($PSQL -c "select count(*),count(*) filter (where state='active') from pg_stat_activity where datname='hnuhole_c'")
      CONNS=${LINE%%|*}
      ACTIVE=${LINE##*|}
      GATE=$($PSQL -c "select gate_state||':'||authorization_generation from c_auth.authorization_gate")
      SNAP=$($PSQL -c "select count(*) from c_comments.snapshots")
      echo "$(date +%s),$CONNS,$ACTIVE,$GATE,$SNAP" >> "sampler-read-opt-accept-$R.csv"
      sleep 4
    done
  ) &
  SAMPLER_PID=$!

  echo "round=$R start=$(date +%H:%M:%S)"
  ./loadtest -mode=load -ops=reads -target-rps=800 -concurrency=1000 -warmup=30 -duration=120 > "load-read-opt-accept-$R.out" 2>&1
  STATUS=$?
  cp load-report.json "load-report-read-opt-accept-$R.json"
  sleep 3
  kill $SAMPLER_PID 2>/dev/null || true
  wait $SAMPLER_PID 2>/dev/null || true
  $PSQL -q -f "$OUT/counter-snapshot.sql" > "/tmp/opt-after-$R.txt" || exit 1
  python3 "$OUT/counter-delta.py" "/tmp/opt-before-$R.txt" "/tmp/opt-after-$R.txt" > "counters-read-opt-accept-$R.txt"
  cp "sampler-read-opt-accept-$R.csv" "$OUT/sampler-read-opt-accept-$R.csv"
  echo "round=$R status=$STATUS end=$(date +%H:%M:%S)"
done
echo all-done
