#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
q() { psql -h "$DEV/sock" -p 55432 -U hnuhole_c_runtime -d hnuhole_c -At -F'|' -c "$1"; }
echo "conversations=$(q "select count(*) from c_dm.conversations")"
echo "unacked_by_sender_max=$(q "select max(c) from (select sender, count(*) c from c_dm.messages where not acknowledged group by 1) s")"
echo "unacked_by_conv_max=$(q "select max(c) from (select conversation_id, count(*) c from c_dm.messages where not acknowledged group by 1) s")"
echo "conv_pending_buckets=$(q "select case when c >= 4096 then 'ge4096' when c >= 2048 then '2048-4095' when c >= 512 then '512-2047' else 'lt512' end b, count(*) from (select conversation_id, count(*) c from c_dm.messages where not acknowledged group by 1) s group by 1 order by 1")"
echo "new_conv_msg_stats=$(q "select min(c), max(c), round(avg(c),1) from (select conversation_id, count(*) c from c_dm.messages group by 1) s where c < 4096")"
