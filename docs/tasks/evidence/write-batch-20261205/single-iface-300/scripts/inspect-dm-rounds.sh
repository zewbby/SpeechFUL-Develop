#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
for r in 1 2 3; do
  start=$(python3 -I - "$r" <<'PY'
import json,sys
r=sys.argv[1]
d=json.load(open('/home/dev/hnuhole-loadtest/single-iface-300/load-report-single-dm-300-r%s.json'%r))
print(d['measuredStart'])
PY
)
  end=$(python3 -I - "$r" <<'PY'
import json,sys
r=sys.argv[1]
d=json.load(open('/home/dev/hnuhole-loadtest/single-iface-300/load-report-single-dm-300-r%s.json'%r))
print(d['measuredEnd'])
PY
)
  echo "===== dm round $r window $start .. $end"
  q "select 'commands', state, count(*) from c_dm.commands where accepted_at >= '$start'::timestamptz and accepted_at < '$end'::timestamptz group by 2"
  q "select 'cmd_errors', error_code, count(*) from c_dm.commands where accepted_at >= '$start'::timestamptz and accepted_at < '$end'::timestamptz group by 2"
  q "select 'messages', count(*), min(created_at), max(created_at) from c_dm.messages where created_at >= '$start'::timestamptz and created_at < '$end'::timestamptz"
  q "select 'receipts', state, count(*) from c_dm.receipts where created_at >= '$start'::timestamptz and created_at < '$end'::timestamptz group by 2"
done
