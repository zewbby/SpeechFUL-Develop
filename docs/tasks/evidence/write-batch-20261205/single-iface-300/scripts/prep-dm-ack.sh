#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
echo "start=$(date -Is)"
df -h /home | tail -1
q "select count(*) filter (where not acknowledged), count(*) from c_dm.messages"
q "select pg_size_pretty(pg_total_relation_size('c_dm.messages'::regclass)), n_dead_tup, last_autovacuum from pg_stat_user_tables where schemaname='c_dm' and relname='messages'"
echo "updating..."
q "update c_dm.messages set acknowledged=true where not acknowledged"
echo "updated=$(date -Is)"
q "select count(*) filter (where not acknowledged), count(*) from c_dm.messages"
q "select pg_size_pretty(pg_total_relation_size('c_dm.messages'::regclass)), n_dead_tup, last_autovacuum from pg_stat_user_tables where schemaname='c_dm' and relname='messages'"
echo "done=$(date -Is)"
