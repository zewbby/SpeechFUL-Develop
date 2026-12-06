#!/usr/bin/env bash
set -u
cd /home/dev/hnuhole-loadtest/single-iface-300 || exit 1
python3 -I - <<'PY'
import csv, glob
for p in sorted(glob.glob('sampler-single-*.csv')):
    rows = []
    with open(p) as f:
        r = csv.DictReader(f)
        for row in r:
            try:
                rows.append(row)
            except Exception:
                pass
    # header may repeat; keep rows with numeric ts
    rows = [x for x in rows if x.get('ts', '').isdigit()]
    if not rows:
        continue
    def mx(k):
        try:
            return max(float(x.get(k) or 0) for x in rows)
        except ValueError:
            return 0
    print('%-38s app=%.1f%% pg=%.1f%% db_active=%d conns=%d locks_wait=%d' % (
        p, mx('app_cpu'), mx('pg_cpu'), int(mx('db_active')), int(mx('db_conns')), int(mx('locks_wait'))))
PY
