#!/usr/bin/env bash
set -u
SRC=/mnt/e/speechful-loadtest
HOM=/home/dev/hnuhole-loadtest
DST=/mnt/e/speechful-read800/docs/tasks/evidence/write-batch-20261205/read-800
mkdir -p "$DST" "$DST/dirty-dataset" "$DST/baseline-ab" "$DST/clean-recheck"
cp "$SRC"/load-report-read-batch-800-r1.json "$SRC"/load-report-read-batch-800-r2.json "$DST"/ 2>/dev/null
cp "$SRC"/sampler-read-batch-800-r1.csv "$SRC"/sampler-read-batch-800-r2.csv "$DST"/ 2>/dev/null
cp "$SRC"/load-report-read-dirty-800-r1.json "$SRC"/load-report-read-dirty-800-r2.json "$DST/dirty-dataset"/ 2>/dev/null
cp "$SRC"/sampler-read-dirty-800-r1.csv "$SRC"/sampler-read-dirty-800-r2.csv "$DST/dirty-dataset"/ 2>/dev/null
cp "$HOM"/load-report-read-probe.json "$DST/dirty-dataset"/ 2>/dev/null
cp "$HOM"/load-report-micro-read-oldds.json "$DST/dirty-dataset"/ 2>/dev/null
cp "$HOM"/micro-read-oldds.out "$DST/dirty-dataset"/ 2>/dev/null
cp "$HOM"/plan-read-oldds.txt "$DST/dirty-dataset"/ 2>/dev/null
cp "$SRC"/load-report-read-baseline-800-r1.json "$SRC"/load-report-read-baseline-800-r2.json "$DST/baseline-ab"/ 2>/dev/null
cp "$SRC"/load-report-read-baseline-clean.json "$DST/baseline-ab"/ 2>/dev/null
cp "$SRC"/load-report-read-batch-clean.json "$DST/clean-recheck"/ 2>/dev/null
cat > "$DST/version-info.txt" <<'TXT'
read-800 regression environment (2026-12-06)
commit d7974cc (E:\speechful-read800)
community.batch-hints2 sha256 aad9376bb51f8637b801a5acef6271fd857fe263143e5c3aa9e28a826b8ee6c2
config material/c.read-opt-20261205.json sha256 d483a9a5 (pool 24 / worker pool 4 / workerConcurrency 1)
harness /home/dev/hnuhole-loadtest/loadtest sha256 688b96bbe2df885d25ee676354aafa5059d60546d7af6bfad20bfdc8086adf8a
dataset reseeded 2026-12-06 02:30: 500 posts x 3 comments (seed-posts per-author=1, seed-comments per-post=3)
baseline A/B binary community.read-opt-20261205 (b1be4be)
primary command: ./loadtest -mode=load -ops=reads -target-rps=800 -concurrency=1000 -warmup=30 -duration=120
old-dataset micro command: ./loadtest -mode=load -ops=reads -target-rps=20 -concurrency=20 -warmup=0 -duration=10
TXT
find "$DST" -maxdepth 2 -type f | sort
