#!/usr/bin/env bash
set -u
DEV=/home/dev/hnuhole-dev
LABEL=read-opt-20261205
CONFIG=material/c.read-opt-20261205.json

stop_all() {
  for P in $(pgrep -f 'bin/community\.(lru|new|pool|read) -config') $(pgrep -f 'bin/verifier\.new -config'); do
    kill "$P" 2>/dev/null || true
  done
  for _ in $(seq 1 40); do
    pgrep -f 'bin/community\.(lru|new|pool|read) -config' >/dev/null || return 0
    sleep 0.5
  done
  pkill -9 -f 'bin/community\.(lru|new|pool|read) -config' 2>/dev/null || true
}

stop_all
cp "$DEV/bin/community.read-opt-20261205" "$DEV/bin/community.new"
cp "$DEV/bin/verifier.read-opt-20261205" "$DEV/bin/verifier.new"
cd "$DEV"
setsid bin/community.new -config "$CONFIG" > "log/community.${LABEL}.out" 2>&1 < /dev/null &
setsid bin/verifier.new -config material/v.json > "log/verifier.${LABEL}.out" 2>&1 < /dev/null &
CODE=000
for _ in $(seq 1 60); do
  CODE=$(curl -sk -o /dev/null -w '%{http_code}' https://127.0.0.1:8443/health/ready || true)
  [ "$CODE" = "200" ] && break
  sleep 1
done
echo "readiness=$CODE"
pgrep -af 'bin/community.new -config|bin/verifier.new -config'
sha256sum bin/community.new bin/verifier.new
