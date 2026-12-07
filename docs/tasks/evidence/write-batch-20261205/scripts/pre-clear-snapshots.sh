#!/usr/bin/env bash
set -u
SOCK=/home/dev/hnuhole-dev/sock
PSQL="psql -h $SOCK -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F|"
echo "start $(date +%T)"
$PSQL -c "DELETE FROM c_comments.snapshots"
for i in $(seq 1 60); do
  LINE=$($PSQL -c "select coalesce(sum(n_dead_tup),0), coalesce(max(last_autovacuum)::text,'-') from pg_stat_user_tables where relname='snapshots'")
  AV=$($PSQL -c "select count(*) from pg_stat_activity where query like 'autovacuum: VACUUM%snapshots%'")
  SIZE=$($PSQL -c "select pg_size_pretty(pg_total_relation_size('c_comments.snapshots'))")
  N=$($PSQL -c "select count(*) from c_comments.snapshots")
  echo "$(date +%T) dead=$LINE av=$AV rows=$N size=$SIZE"
  if [ "$N" = "0" ] && [ "$AV" = "0" ] && [ "${LINE%%|*}" -lt 1000 ]; then break; fi
  sleep 10
done
echo "done $(date +%T)"
