#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
PSQL="psql -h $DEV/sock -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F|"
OUT=/mnt/e/speechful-loadtest
cd /home/dev/hnuhole-loadtest || exit 1

APP_PID=$(pgrep -f 'bin/community\.[A-Za-z0-9._-]+ -config' | head -1)
CODE=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
echo "readiness=$CODE app=$APP_PID"
[ "$CODE" = 200 ] || exit 1

for R in 1 2; do
  $PSQL -q -c "DELETE FROM c_comments.snapshots" >/dev/null || exit 1
  rm -f "sampler-read-batch-800-r$R.csv"
  echo "ts,db_conns,db_active,gate_state" > "sampler-read-batch-800-r$R.csv"
  (
    END=$((SECONDS + 30 + 120 + 20))
    while [ $SECONDS -lt $END ]; do
      LINE=$($PSQL -c "select count(*),count(*) filter (where state='active') from pg_stat_activity where datname='hnuhole_c'")
      CONNS=${LINE%%|*}
      ACTIVE=${LINE##*|}
      GATE=$($PSQL -c "select gate_state||':'||authorization_generation from c_auth.authorization_gate")
      echo "$(date +%s),$CONNS,$ACTIVE,$GATE" >> "sampler-read-batch-800-r$R.csv"
      sleep 4
    done
  ) &
  SAMPLER_PID=$!

  echo "round=$R start=$(date +%H:%M:%S)"
  ./loadtest -mode=load -ops=reads -target-rps=800 -concurrency=1000 -warmup=30 -duration=120 > "load-read-batch-800-r$R.out" 2>&1
  STATUS=$?
  cp load-report.json "load-report-read-batch-800-r$R.json"
  sleep 3
  kill $SAMPLER_PID 2>/dev/null || true
  wait $SAMPLER_PID 2>/dev/null || true
  cp "sampler-read-batch-800-r$R.csv" "$OUT/sampler-read-batch-800-r$R.csv"
  cp "load-report-read-batch-800-r$R.json" "$OUT/load-report-read-batch-800-r$R.json"
  echo "round=$R status=$STATUS end=$(date +%H:%M:%S) achieved=$(python3 -c "import json;print(json.load(open('load-report-read-batch-800-r$R.json'))['achievedRPS'])" 2>/dev/null || echo '?')"
done
echo all-done
