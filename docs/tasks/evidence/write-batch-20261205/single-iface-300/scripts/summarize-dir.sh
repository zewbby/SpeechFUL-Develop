#!/usr/bin/env bash
set -u
cd /home/dev/hnuhole-loadtest/single-iface-300 || exit 1
python3 -I /mnt/e/speechful-loadtest/summarize-single.py load-report-single-*.json
echo "===== stats"
python3 -I - <<'PY'
import glob
import json
for p in sorted(glob.glob('stats-single-*.json')):
    d = json.load(open(p))
    print(p, 'rps=%.2f' % d['achievedRPS'],
          'posts_states=%s' % (d.get('posts', {}).get('states'),),
          'post_pub=%s' % (d.get('posts', {}).get('publish_ms'),),
          'comments_states=%s' % (d.get('comments', {}).get('states'),),
          'comment_pub=%s' % (d.get('comments', {}).get('publish_ms'),),
          'backlog=%s' % (d.get('backlog'),))
PY
