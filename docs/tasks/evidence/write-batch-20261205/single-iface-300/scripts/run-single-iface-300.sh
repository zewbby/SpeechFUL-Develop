#!/usr/bin/env bash
# Per-interface write load: each interface alone at fixed RPS, 3 rounds.
set -u
DEV=/home/dev/hnuhole-dev
cd /home/dev/hnuhole-loadtest || exit 1
BIN=${BIN:-community.batch-hints2}
IFACES=${IFACES:-post comment dm}
ROUNDS=${ROUNDS:-3}
RPS=${RPS:-300}
OUTDIR=${OUTDIR:-single-iface-300}
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
APP_PID=$(pgrep -f "bin/$BIN -config" | head -1)
CODE=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
echo "readiness=$CODE app=$APP_PID rps=$RPS interfaces=$IFACES rounds=$ROUNDS"
[ "$CODE" = 200 ] || exit 1
mkdir -p "$OUTDIR"
{
  echo "start=$(date -Is)"
  sha256sum "$DEV/bin/$BIN"
  sha256sum "$DEV/material/c.read-opt-20261205.json"
  sha256sum ./loadtest.single
  sha256sum /mnt/e/speechful-loadtest/main.go
} > "$OUTDIR/version-info.txt" 2>&1
printf 'before_all gate_upd=%s posts_acc_pub=%s comments_acc_pub=%s dm=%s\n' \
  "$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")" \
  "$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_posts.publication_attempts")" \
  "$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_comments.attempts")" \
  "$(q "select count(*),count(*) filter (where not acknowledged) from c_dm.messages")" > "$OUTDIR/baseline.txt"

for IFACE in $IFACES; do
  for N in $(seq 1 "$ROUNDS"); do
    TAG="single-$IFACE-$RPS-r$N"
    rm -f "sampler-$TAG.csv" "load-report-$TAG.json" "stats-$TAG.json" "counters-$TAG.txt" "load-$TAG.out"
    echo 'ts,app_cpu,app_rss,pg_cpu,load_cpu,db_active,db_conns,active_waiters,locks_wait,gate_upd,acc_post,pub_posts,acc_comment,pub_comment,dm_total,dm_unacked' > "sampler-$TAG.csv"
    (
      END=$((SECONDS + 30 + 60 + 40))
      while [ $SECONDS -lt $END ]; do
        LOAD_PID=$(pgrep -f "loadtest.single -mode=load -ops=$IFACE -target-rps=$RPS" | head -1 || true)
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
        IFS='|' read -r DM DMU <<EOT
$(q "select count(*),count(*) filter (where not acknowledged) from c_dm.messages")
EOT
        echo "$(date +%s),${CPU:-0},${RSS:-0},${PGCPU:-0},${LCPU:-0},${ACTIVE:-0},${CONNS:-0},${WAITERS:-0},${LOCKS:-0},${GATE:-0},${AP:-0},${PP:-0},${AC:-0},${PC:-0},${DM:-0},${DMU:-0}" >> "sampler-$TAG.csv"
        sleep 4
      done
    ) &
    SP=$!
    printf 'before %s gate_upd=%s acc_post=%s pub_posts=%s acc_comment=%s pub_comment=%s dm=%s unacked=%s\n' \
      "$(date -Is)" \
      "$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_comments.attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_comments.attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_dm.messages")" \
      "$(q "select count(*) from c_dm.messages where not acknowledged")" > "counters-$TAG.txt"
    echo "step=$TAG start=$(date +%H:%M:%S)"
    ./loadtest.single -mode=load -ops="$IFACE" -target-rps="$RPS" -concurrency=500 -warmup=30 -duration=60 > "load-$TAG.out" 2>&1
    ST=$?
    cp load-report.json "load-report-$TAG.json"
    sleep 3
    kill $SP 2>/dev/null || true
    wait $SP 2>/dev/null || true
    printf 'after %s gate_upd=%s acc_post=%s pub_posts=%s acc_comment=%s pub_comment=%s dm=%s unacked=%s\n' \
      "$(date -Is)" \
      "$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_posts.publication_attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_comments.attempts where state='ACCEPTED'")" \
      "$(q "select count(*) from c_comments.attempts where state='PUBLISHED'")" \
      "$(q "select count(*) from c_dm.messages")" \
      "$(q "select count(*) from c_dm.messages where not acknowledged")" >> "counters-$TAG.txt"
    python3 write_round_stats.py "load-report-$TAG.json" "$TAG" > "stats-$TAG.json" 2> "stats-$TAG.err" || true
    cp "sampler-$TAG.csv" "load-report-$TAG.json" "stats-$TAG.json" "counters-$TAG.txt" "$OUTDIR"/ 2>/dev/null || true
    echo "step=$TAG status=$ST end=$(date +%H:%M:%S) achieved=$(python3 -c "import json;print(json.load(open('load-report-$TAG.json'))['achievedRPS'])" 2>/dev/null || echo '?')"
  done
done
cp load-single-*.out "$OUTDIR"/ 2>/dev/null || true
rm -rf "/mnt/e/speechful-loadtest/$OUTDIR"
cp -a "$OUTDIR" /mnt/e/speechful-loadtest/
echo all-done
