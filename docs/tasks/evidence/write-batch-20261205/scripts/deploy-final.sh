#!/usr/bin/env bash
set -euo pipefail
cd /home/dev/hnuhole-dev
bash /mnt/e/speechful-loadtest/deploy-app.sh bin/community.batch-hints2 material/c.read-opt-20261205.json
pid=$(cat log/community.pid)
sha256sum "/proc/$pid/exe"
sha256sum bin/community.batch-hints2
