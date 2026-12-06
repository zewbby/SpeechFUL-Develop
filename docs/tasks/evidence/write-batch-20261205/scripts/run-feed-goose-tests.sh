#!/usr/bin/env bash
# Run selected feed-fixture tests with the pinned Goose.
#   no argument : Goose upgrade assertions
#   runtime     : runtime privilege closure after grant-community only
set -eu
export PATH=/usr/lib/postgresql/16/bin:/usr/local/go/bin:/home/dev/go/bin:$PATH
export FEED_GOOSE=/home/dev/go/bin/goose
export FEED_TEST_RACE=0
case "${1:-goose}" in
  goose) export FEED_TEST_PATTERN='^(TestFeedGooseFreshAndUpgradePostgres|TestRecommendationFormalGooseEmptyInstallAndMainlineUpgradePostgres)$' ;;
  runtime) export FEED_TEST_PATTERN='^TestFeedRuntimePrivilegesClosureAndStartupPostgres$' ;;
  *) export FEED_TEST_PATTERN="$1" ;;
esac
cd /mnt/e/speechful-read800/services/api/authlab
sh run-feed-isolated.sh
