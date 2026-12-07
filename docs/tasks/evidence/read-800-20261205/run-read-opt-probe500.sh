#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
cd /home/dev/hnuhole-loadtest || exit 1
PSQL="psql -h $DEV/sock -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F|"
APP_PID=$(pgrep -f 'bin/community\.new -config' | head -1)
PG_PID=$(pgrep -f 'postgres -D pg-c' | head -1)
PG_CHILDREN=$(pgrep -P "$PG_PID" | paste -sd, -)
PG_LIST="$PG_PID${PG_CHILDREN:+,$PG_CHILDREN}"

CODE=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
echo "readiness=$CODE app=$APP_PID pg=$PG_LIST"
[ "$CODE" = 200 ] || exit 1

for R in 900 1000 1100; do
  $PSQL -q -c "DELETE FROM c_comments.snapshots" >/dev/null || exit 1
  rm -f "sampler-read-opt-probe500-$R.csv" "load-read-opt-probe500-$R.out"
  echo "ts,cpu_pct,rss_kb,pg_cpu_pct,load_cpu_pct,db_active,db_conns,gate,snapshot_rows" > "sampler-read-opt-probe500-$R.csv"
  (
    END=$((SECONDS + 30 + 60 + 30))
    while [ $SECONDS -lt $END ]; do
      LOAD_PID=$(pgrep -f "loadtest.500ip -mode=load -ops=reads -target-rps=$R" | head -1 || true)
      read -r CPU RSS PGCPU LCPU <<EOT
$(top -b -n2 -d1 | awk -v app="$APP_PID" -v load="${LOAD_PID:-0}" '
  /^top -/ { acpu=""; arss=""; lcpu=""; pcpu=0 }
  $1 ~ /^[0-9]+$/ {
    if ($1==app) { acpu=$9; arss=$6 }
    if ($1==load) lcpu=$9
    if ($12 ~ /^postgres/) pcpu+=$9
  }
  END { printf "%.1f %.0f %.1f %.1f\n", acpu, arss, pcpu, lcpu }')
EOT
      IFS='|' read -r ACTIVE CONNS <<EOT
$($PSQL -c "select count(*) filter (where state='active'),count(*) from pg_stat_activity where datname='hnuhole_c'")
EOT
      GATE=$($PSQL -c "select gate_state||':'||authorization_generation from c_auth.authorization_gate")
      SNAP=$($PSQL -c "select count(*) from c_comments.snapshots")
      echo "$(date +%s),${CPU:-0},${RSS:-0},${PGCPU:-0},${LCPU:-0},${ACTIVE:-0},${CONNS:-0},$GATE,${SNAP:-0}" >> "sampler-read-opt-probe500-$R.csv"
      sleep 4
    done
  ) &
  SAMPLER_PID=$!

  echo "step=$R start=$(date +%H:%M:%S)"
  ./loadtest.500ip -mode=load -ops=reads -target-rps="$R" -concurrency=1000 -warmup=30 -duration=60 > "load-read-opt-probe500-$R.out" 2>&1
  STATUS=$?
  cp load-report.json "load-report-read-opt-probe500-$R.json"
  sleep 3
  kill $SAMPLER_PID 2>/dev/null || true
  wait $SAMPLER_PID 2>/dev/null || true
  cp "sampler-read-opt-probe500-$R.csv" "/mnt/e/speechful-loadtest/sampler-read-opt-probe500-$R.csv"
  echo "step=$R status=$STATUS end=$(date +%H:%M:%S)"
done
echo all-done
