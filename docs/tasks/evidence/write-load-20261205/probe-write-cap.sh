#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
cd /home/dev/hnuhole-loadtest || exit 1
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
APP_PID=$(pgrep -f 'bin/community\.new -config' | head -1)
PG_PID=$(pgrep -f 'postgres -D pg-c' | head -1)
CODE=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
echo "readiness=$CODE app=$APP_PID pg=$PG_PID"
[ "$CODE" = 200 ] || exit 1
OUT=probe-write-cap.csv
echo 'ts,app_cpu,app_rss,pg_cpu,load_cpu,db_active,db_conns,active_waiters,locks_wait,wal_mb_delta,gate_upd_delta' > "$OUT"
GATE0=$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")
WAL0=$(q "select pg_wal_lsn_diff(pg_current_wal_lsn(),'0/0')::bigint")
(
  END=$((SECONDS + 45))
  while [ $SECONDS -lt $END ]; do
    LOAD_PID=$(pgrep -f 'loadtest.write500 -mode=load -ops=writes -target-rps=300' | head -1 || true)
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
    IFS='|' read -r ACTIVE CONNS WAITERS LOCKS <<EOT
$(q "select count(*) filter (where state='active'),count(*),count(*) filter (where wait_event is not null and state='active'),(select count(*) from pg_locks where not granted) from pg_stat_activity where datname='hnuhole_c'")
EOT
    WAL=$(q "select pg_wal_lsn_diff(pg_current_wal_lsn(),'0/0')::bigint")
    GU=$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")
    echo "$(date +%s),${CPU:-0},${RSS:-0},${PGCPU:-0},${LCPU:-0},${ACTIVE:-0},${CONNS:-0},${WAITERS:-0},${LOCKS:-0},$(awk -v a="${WAL:-0}" -v b="${WAL0:-0}" 'BEGIN{printf "%.1f",(a-b)/1048576}'),$(( ${GU:-0} - ${GATE0:-0} ))" >> "$OUT"
    sleep 3
  done
) &
SP=$!
echo "probe start $(date +%H:%M:%S)"
./loadtest.write500 -mode=load -ops=writes -target-rps=300 -concurrency=500 -warmup=10 -duration=20 > probe-write-cap.out 2>&1
echo "probe status=$? end=$(date +%H:%M:%S)"
sleep 2
kill $SP 2>/dev/null || true
wait $SP 2>/dev/null || true
python3 -c "import json;d=json.load(open('load-report.json'));print('achieved',d['achievedRPS'],'window',d['measuredWindowSeconds'],'total',d['measured']['_total']);[print(k,{x:v[x] for x in ('count','errors','p50','p95','p99','max')}) for k,v in d['measured'].items() if k!='_total']"
