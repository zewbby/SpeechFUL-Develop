#!/usr/bin/env bash
# usage: phase-write.sh <rps-list> <outdir>
# Deploys the fixed write binary with the standard config, then runs the matrix.
set -euo pipefail
RPS_LIST="$1"; OUTDIR="$2"
bash /mnt/e/speechful-loadtest/deploy-app.sh \
  /home/dev/hnuhole-dev/bin/community.batch-hints2 \
  /home/dev/hnuhole-dev/material/c.read-opt-20261205.json
sleep 10
env RPS_LIST="$RPS_LIST" OUTDIR="$OUTDIR" \
  bash /mnt/e/speechful-loadtest/run-write-matrix-batch2.sh
