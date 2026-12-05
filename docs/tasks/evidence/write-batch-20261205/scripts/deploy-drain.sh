#!/usr/bin/env bash
set -euo pipefail
CFG=${1:-material/c.drain.json}
cd /home/dev/hnuhole-dev
pids=$(pgrep -f 'bin/community\.[A-Za-z0-9._-]+ -config' || true)
for old in $pids; do
  echo "stopping old pid=$old ($(tr '\0' ' ' < /proc/$old/cmdline 2>/dev/null || true))"
  kill -TERM "$old"
  for _ in $(seq 1 30); do
    kill -0 "$old" 2>/dev/null || break
    sleep 1
  done
done
if pgrep -f 'bin/community\.[A-Za-z0-9._-]+ -config' >/dev/null; then
  echo "old process still running" >&2
  exit 1
fi
setsid nohup bin/community.batch-hints2 -config "$CFG" \
  >> log/community.batch-drain.out 2>&1 < /dev/null &
echo $! > log/community.pid
for _ in $(seq 1 30); do
  code=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
  if [ "$code" = 200 ]; then
    echo "READY pid=$(cat log/community.pid) drain=$PWD/$CFG"
    exit 0
  fi
  sleep 1
done
echo "NOT_READY code=$code" >&2
tail -20 log/community.batch-drain.out >&2
exit 1
