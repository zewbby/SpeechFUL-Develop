#!/usr/bin/env bash
# usage: deploy-app.sh <binary-abs-path> <config-abs-path> [ENV=VAL ...]
set -euo pipefail
BIN="$1"; CFG="$2"; shift 2
cd /home/dev/hnuhole-dev
for pat in 'bin/community\.[A-Za-z0-9._-]+ -config' ; do
  pids=$(pgrep -f "$pat" || true)
  for old in $pids; do
    echo "stopping old pid=$old"
    kill -TERM "$old"
    for _ in $(seq 1 30); do
      kill -0 "$old" 2>/dev/null || break
      sleep 1
    done
  done
done
if pgrep -f 'bin/community\.[A-Za-z0-9._-]+ -config' >/dev/null; then
  echo "old process still running" >&2
  exit 1
fi
env "$@" setsid nohup "$BIN" -config "$CFG" \
  >> log/community.deploy.out 2>&1 < /dev/null &
echo $! > log/community.pid
for _ in $(seq 1 30); do
  code=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
  if [ "$code" = 200 ]; then
    echo "READY pid=$(cat log/community.pid) bin=$BIN"
    exit 0
  fi
  sleep 1
done
echo "NOT_READY code=$code" >&2
tail -20 log/community.deploy.out >&2
exit 1
