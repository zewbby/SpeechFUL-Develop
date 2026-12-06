#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
echo "now=$(date -Is)"
pgrep -af 'loadtest.single -mode=load' | head -3
ls -l --time-style=+%H:%M:%S /home/dev/hnuhole-loadtest/load-single-*.out 2>/dev/null | tail -4
echo "gate_upd=$(q "select n_tup_upd from pg_stat_user_tables where schemaname='c_auth' and relname='authorization_gate'")"
echo "posts=$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_posts.publication_attempts")"
echo "comments=$(q "select count(*) filter (where state='ACCEPTED'),count(*) filter (where state='PUBLISHED') from c_comments.attempts")"
echo "dm=$(q "select count(*),count(*) filter (where not acknowledged) from c_dm.messages")"
