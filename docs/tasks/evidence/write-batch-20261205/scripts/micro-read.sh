#!/usr/bin/env bash
set -u
cd /home/dev/hnuhole-loadtest
./loadtest -mode=load -ops=reads -target-rps=20 -concurrency=20 -warmup=0 -duration=10 > micro-read.out 2>&1
cp load-report.json load-report-micro-read.json
python3 -I -c "import json;d=json.load(open('load-report-micro-read.json'));print('achieved',d['achievedRPS']);[print(k,v.get('status'),v.get('p50'),v.get('p99'),v.get('max'),v.get('count')) for k,v in d['measured'].items() if k!='_total']"
