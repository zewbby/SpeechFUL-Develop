#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
echo "now=$(date -Is)"
CODE=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
echo "readiness=$CODE"
pgrep -af 'bin/community\.[A-Za-z0-9._-]+ -config' | head -3
sha256sum "$DEV/bin/community.batch-hints2" 2>/dev/null
echo "gate_upd=$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")"
echo "posts_acc_pub=$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_posts.publication_attempts")"
echo "comments_acc_pub=$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_comments.attempts")"
echo "dm_msgs=$(q "select count(*),count(*) filter (where not acknowledged) from c_dm.messages")"
echo "conversations=$(q "select count(*) from c_dm.conversations")"
echo "snapshots=$(q "select count(*) from c_comments.snapshots" 2>/dev/null || echo '?')"
echo "posts_published=$(q "select count(*) from c_posts.posts where visibility='PUBLISHED'")"
echo "comments_published=$(q "select count(*) from c_comments.tasks t where exists(select 1 from c_comments.attempts x where x.task_id=t.task_id and x.state='PUBLISHED')")"
python3 -I - <<'PY'
import json
d=json.load(open('/home/dev/hnuhole-loadtest/dataset.json'))
print('dataset users=%d posts=%d comments=%d conversations=%d' % (len(d.get('users',[])),len(d.get('posts',[])),len(d.get('comments',[])),len(d.get('conversations',[]))))
PY
