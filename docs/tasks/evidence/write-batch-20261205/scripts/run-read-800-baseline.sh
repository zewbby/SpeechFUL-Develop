#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
PSQL="psql -h $DEV/sock -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At"
cd /home/dev/hnuhole-loadtest || exit 1
for R in 1 2; do
  $PSQL -q -c "DELETE FROM c_comments.snapshots" >/dev/null || exit 1
  echo "baseline round=$R start=$(date +%H:%M:%S)"
  ./loadtest -mode=load -ops=reads -target-rps=800 -concurrency=1000 -warmup=30 -duration=120 > "load-read-baseline-800-r$R.out" 2>&1
  STATUS=$?
  cp load-report.json "load-report-read-baseline-800-r$R.json"
  echo "baseline round=$R status=$STATUS end=$(date +%H:%M:%S) achieved=$(python3 -I -c "import json;print(json.load(open('load-report-read-baseline-800-r$R.json'))['achievedRPS'])")"
done
echo baseline-all-done
