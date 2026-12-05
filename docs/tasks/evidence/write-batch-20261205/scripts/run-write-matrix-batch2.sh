#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
cd /home/dev/hnuhole-loadtest || exit 1
BIN=${BIN:-community.batch-hints2}
RPS_LIST=${RPS_LIST:-300 400 500}
OUTDIR=${OUTDIR:-write-hints2-matrix}
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
APP_PID=$(pgrep -f "bin/$BIN -config" | head -1)
CODE=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
echo "readiness=$CODE app=$APP_PID"
[ "$CODE" = 200 ] || exit 1
mkdir -p "$OUTDIR"
{
  echo "start=$(date -Is)"
  cat /mnt/e/speechful-loadtest/source-revision.txt 2>/dev/null || true
  sha256sum "$DEV/bin/$BIN"
  sha256sum "$DEV/material/c.read-opt-20261205.json"
} > "$OUTDIR/version-info.txt" 2>&1

for R in $RPS_LIST; do
  for N in 1 2 3; do
    TAG="hints2-$R-r$N"
    rm -f "sampler-$TAG.csv" "load-report-$TAG.json" "stats-$TAG.json" "counters-$TAG.txt"
    echo 'ts,app_cpu,app_rss,pg_cpu,load_cpu,db_active,db_conns,active_waiters,locks_wait,gate_upd,acc_post,pub_posts,acc_comment,pub_comment,dm_total' > "sampler-$TAG.csv"
    (
      END=$((SECONDS + 30 + 60 + 40))
      while [ $SECONDS -lt $END ]; do
        LOAD_PID=$(pgrep -f "loadtest.write500 -mode=load -ops=writes -target-rps=$R" | head -1 || true)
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
        GATE=$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")
        IFS='|' read -r AP PP <<EOT
$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_posts.publication_attempts")
EOT
        IFS='|' read -r AC PC <<EOT
$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_comments.attempts")
EOT
        DM=$(q "select count(*) from c_dm.messages")
        echo "$(date +%s),${CPU:-0},${RSS:-0},${PGCPU:-0},${LCPU:-0},${ACTIVE:-0},${CONNS:-0},${WAITERS:-0},${LOCKS:-0},${GATE:-0},${AP:-0},${PP:-0},${AC:-0},${PC:-0},${DM:-0}" >> "sampler-$TAG.csv"
        sleep 4
      done
    ) &
    SP=$!
    printf 'before %s gate_upd=%s acc_post=%s pub_posts=%s acc_comment=%s pub_comment=%s dm=%s\n' \
      "$(date -Is)" \
      "$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_comments.attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_comments.attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_dm.messages")" > "counters-$TAG.txt"
    echo "step=$TAG start=$(date +%H:%M:%S)"
    ./loadtest.write500 -mode=load -ops=writes -target-rps="$R" -concurrency=500 -warmup=30 -duration=60 > "load-$TAG.out" 2>&1
    ST=$?
    cp load-report.json "load-report-$TAG.json"
    sleep 3
    kill $SP 2>/dev/null || true
    wait $SP 2>/dev/null || true
    printf 'after %s gate_upd=%s acc_post=%s pub_posts=%s acc_comment=%s pub_comment=%s dm=%s\n' \
      "$(date -Is)" \
      "$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_comments.attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_comments.attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_dm.messages")" >> "counters-$TAG.txt"
    python3 write_round_stats.py "load-report-$TAG.json" "$TAG" > "stats-$TAG.json" 2> "stats-$TAG.err" || true
    cp "sampler-$TAG.csv" "load-report-$TAG.json" "stats-$TAG.json" "counters-$TAG.txt" "$OUTDIR"/ 2>/dev/null || true
    echo "step=$TAG status=$ST end=$(date +%H:%M:%S) achieved=$(python3 -c "import json;print(json.load(open('load-report-$TAG.json'))['achievedRPS'])" 2>/dev/null || echo '?')"
  done
done
cp load-hints2-*.out "$OUTDIR"/ 2>/dev/null || true
rm -rf "/mnt/e/speechful-loadtest/$OUTDIR"
cp -a "$OUTDIR" /mnt/e/speechful-loadtest/
echo all-done
