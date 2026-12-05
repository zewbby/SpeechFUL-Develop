#!/usr/bin/env bash
set -uo pipefail
cd /home/dev/hnuhole-loadtest
cp -f dataset.json dataset.write-matrix-20261206.json
cp -f users.json users.write-matrix-20261206.json
echo "backup done $(date +%T)"
./loadtest -mode=seed-posts -per-author=1 > seed-posts.log 2>&1
echo "posts rc=$? $(date +%T)"
./loadtest -mode=seed-comments -per-post=3 > seed-comments.log 2>&1
echo "comments rc=$? $(date +%T)"
tail -2 seed-posts.log
tail -2 seed-comments.log
