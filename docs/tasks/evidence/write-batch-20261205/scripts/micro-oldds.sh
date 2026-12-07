#!/usr/bin/env bash
set -u
cd /home/dev/hnuhole-loadtest
cp -f dataset.json dataset.fresh-500x3.json
cp -f dataset.write-matrix-20261206.json dataset.json
echo "old dataset restored for micro probe"
./loadtest -mode=load -ops=reads -target-rps=20 -concurrency=20 -warmup=0 -duration=10 > micro-read-oldds.out 2>&1
cp load-report.json load-report-micro-read-oldds.json
python3 -I -c "import json;d=json.load(open('load-report-micro-read-oldds.json'));print('achieved',d['achievedRPS']);[print(k,v.get('status'),'p50',v.get('p50'),'p99',v.get('p99'),'max',v.get('max'),'n',v.get('count')) for k,v in d['measured'].items() if k!='_total']"
bash /mnt/e/speechful-loadtest/plan-read.sh > plan-read-oldds.txt 2>&1
cp -f dataset.fresh-500x3.json dataset.json
echo "fresh dataset restored"
python3 -I -c "import json;d=json.load(open('dataset.json'));print('posts',len(d['posts']),'comments',len(d['comments']))"
