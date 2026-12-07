#!/usr/bin/env bash
set -u
q() { psql -h /home/dev/hnuhole-dev/sock -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
cd /home/dev/hnuhole-loadtest || exit 1
echo "start $(date +%H:%M:%S) accepted=$(q "select (select count(*) from c_posts.publication_attempts where state='ACCEPTED'),(select count(*) from c_comments.attempts where state='ACCEPTED')")"
(
  END=$((SECONDS + 40))
  while [ $SECONDS -lt $END ]; do
    echo "--- $(date +%H:%M:%S)"
    q "select coalesce(wait_event_type,'CPU'),coalesce(wait_event,'-'),count(*),string_agg(distinct left(regexp_replace(query,'\\s+',' ','g'),60),' || ') from pg_stat_activity where datname='hnuhole_c' and pid<>pg_backend_pid() and state='active' group by 1,2 order by 3 desc"
    sleep 5
  done
) > probe-starvation-waits.txt &
SP=$!
./loadtest.write500 -mode=load -ops=writes -target-rps=150 -concurrency=500 -warmup=10 -duration=20 > probe-starvation.out 2>&1
ST=$?
sleep 1
kill $SP 2>/dev/null || true
wait $SP 2>/dev/null || true
echo "end $(date +%H:%M:%S) status=$ST accepted=$(q "select (select count(*) from c_posts.publication_attempts where state='ACCEPTED'),(select count(*) from c_comments.attempts where state='ACCEPTED')")"
python3 -c "import json;d=json.load(open('load-report.json'));print('achieved',d['achievedRPS'],'total',d['measured']['_total'])"
cat probe-starvation-waits.txt
