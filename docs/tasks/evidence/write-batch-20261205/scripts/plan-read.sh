#!/usr/bin/env bash
set -u
cd /home/dev/hnuhole-loadtest
POST=$(python3 -I -c "import json;d=json.load(open('dataset.json'));print(d['posts'][0]['postId'])")
ACC=$(python3 -I -c "import json;d=json.load(open('dataset.json'));print(d['users'][0]['accountId'])")
echo "post=$POST acc=$ACC"
SOCK=/home/dev/hnuhole-dev/sock
PSQL="psql -h $SOCK -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At"
$PSQL -c "explain (analyze, buffers) SELECT t.comment_id::text,x.terminal_at,(SELECT count(*) FROM c_comments.likes l WHERE l.comment_id=t.comment_id) FROM c_comments.tasks t JOIN c_comments.attempts x USING(task_id) JOIN public.community_identities ci ON ci.identity_id=t.identity_id WHERE t.post_id='$POST' AND t.root_comment_id IS NOT DISTINCT FROM NULL::uuid AND x.state='PUBLISHED' AND NOT c_posts.accounts_blocked('$ACC',ci.account_id) AND t.deleted_at IS NULL AND NOT COALESCE((to_jsonb(t)->>'moderation_hidden')::boolean,false) AND NOT EXISTS(SELECT 1 FROM c_comments.tasks root_row WHERE root_row.comment_id=t.root_comment_id AND (root_row.deleted_at IS NOT NULL OR COALESCE((to_jsonb(root_row)->>'moderation_hidden')::boolean,false))) LIMIT 10001" | head -30
echo "== exists post visibility"
$PSQL -c "explain (analyze, buffers) SELECT EXISTS(SELECT 1 FROM c_posts.posts WHERE post_id='$POST' AND visibility='PUBLISHED' AND NOT moderation_hidden AND NOT c_posts.accounts_blocked('$ACC',owner_account_id))" | head -12
