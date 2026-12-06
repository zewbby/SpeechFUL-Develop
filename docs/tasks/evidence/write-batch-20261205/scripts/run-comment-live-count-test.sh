#!/usr/bin/env bash
# Run the isolated comment-text lab tests with the local Go and Goose tools.
#   no argument / live : only the new live-count regression test
#   full               : the runner's full comment/post-schema pattern
set -eu
export PATH=/usr/lib/postgresql/16/bin:/usr/local/go/bin:/home/dev/go/bin:$PATH
cd /mnt/e/speechful-read800/services/api/authlab
case "${1:-live}" in
  full) export COMMENT_TEST_PATTERN="" ;;
  live) export COMMENT_TEST_PATTERN='^TestCommentLiveCountMaintenancePostgres$' ;;
  migrations) export COMMENT_TEST_PATTERN='^(TestDMGooseFreshAndUpgradePostgres|TestNotificationInboxGooseMigrationPostgres|TestIdentityAvatarGooseFreshAndUpgradePostgres)$' ;;
  *) export COMMENT_TEST_PATTERN="$1" ;;
esac
sh run-comment-text-isolated.sh
