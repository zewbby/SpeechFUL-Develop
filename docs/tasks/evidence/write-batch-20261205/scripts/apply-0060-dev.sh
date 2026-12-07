#!/usr/bin/env bash
# Apply only migration 0060's Up objects to the disposable load database.
# 55-59 stay unapplied on purpose: the measured baseline is 0054 + 0060.
# The goose ledger deliberately stays at 54. Writing 60 into it would trip the
# recommendation closure check ("no applied version >= 56 without
# c_recommendation"), which rejects startup. This DB is disposable; a fresh
# full rebuild must run goose from the 0054 baseline instead.
set -eu
SOCK=/home/dev/hnuhole-dev/sock
PORT=55432
PSQL=/usr/lib/postgresql/16/bin/psql
SRC=/mnt/e/speechful-read800/services/api/migrations/0060_comment_live_counts.sql
TMP=$(mktemp /tmp/0060-up.XXXXXX.sql)
trap 'rm -f "$TMP"' EXIT
sed -n '1,/-- +goose Down/p' "$SRC" | sed '$d' >"$TMP"
echo "up-sql-bytes=$(wc -c <"$TMP") sha256=$(sha256sum "$TMP" | cut -d' ' -f1)"
$PSQL -X -q -v ON_ERROR_STOP=1 -h "$SOCK" -p $PORT -U hnuhole_c_migrator -d hnuhole_c <<SQL
BEGIN;
SET LOCAL lock_timeout='15s';
SET LOCAL ROLE hnuhole_c_owner;
\i $TMP
COMMIT;
SQL
echo '== verify'
$PSQL -X -h "$SOCK" -p $PORT -U hnuhole_c_migrator -d hnuhole_c -At -F'|' -c "SELECT
 to_regclass('c_comments.owner_live_counts')::text,
 (SELECT max(version_id) FROM public.goose_db_version WHERE is_applied),
 (SELECT count(*) FROM public.goose_db_version WHERE is_applied),
 (SELECT pg_get_userbyid(relowner) FROM pg_class WHERE oid='c_comments.owner_live_counts'::regclass),
 (SELECT pg_get_userbyid(proowner) FROM pg_proc WHERE oid='c_comments.maintain_owner_live_count()'::regprocedure),
 (SELECT count(*) FROM c_comments.owner_live_counts),
 (SELECT count(*) FROM pg_trigger WHERE tgrelid='c_comments.attempts'::regclass AND tgname='comment_live_count_attempt'),
 (SELECT count(*) FROM pg_trigger WHERE tgrelid='c_comments.tasks'::regclass AND tgname='comment_live_count_task'),
 has_table_privilege('hnuhole_c_runtime','c_comments.owner_live_counts','SELECT'),
 has_table_privilege('hnuhole_c_runtime','c_comments.owner_live_counts','INSERT,UPDATE,DELETE,TRUNCATE,TRIGGER')"
