#!/usr/bin/env python3
"""Summarize matrix rounds: latency, errors, gate_upd delta, backlog deltas."""
import json
import re
import sys
from pathlib import Path

DIR = Path("/home/dev/hnuhole-loadtest")


def counters(tag):
    path = DIR / f"counters-{tag}.txt"
    vals = {}
    if not path.exists():
        return vals
    for line in path.read_text().splitlines():
        m = re.match(r"^(before|after) .*gate_upd=(\d+) acc_post=(\d+) pub_posts=(\d+) acc_comment=(\d+) pub_comment=(\d+) dm=(\d+)$", line)
        if m:
            vals[m.group(1)] = {
                "gate_upd": int(m.group(2)), "acc_post": int(m.group(3)),
                "pub_posts": int(m.group(4)), "acc_comment": int(m.group(5)),
                "pub_comment": int(m.group(6)), "dm": int(m.group(7)),
            }
    return vals


def main():
    tags = list(sys.argv[1:])
    if not tags:
        tags = [p.name[len("stats-"):-len(".json")] for p in sorted(DIR.glob("stats-hints2-*.json"))]
    agg = {}
    for tag in tags:
        d = json.load(open(DIR / f"stats-{tag}.json"))
        t = d["total"]
        rps = int(d["targetRPS"])
        c = counters(tag)
        gu = c["after"]["gate_upd"] - c["before"]["gate_upd"] if c else -1
        print(f"{tag} achieved={d['achievedRPS']:.2f} errors={t['errors']} "
              f"gate_upd_delta={gu}")
        for op in ("post_publish", "comment_publish", "dm_send"):
            v = d["ops"][op]
            print(f"  {op:16s} n={v['count']:5d} err={v['errors']:4d} p50={v['p50']:7.2f} p90={v['p90']:7.2f} p99={v['p99']:8.2f} max={v['max']:8.2f}")
            a = agg.setdefault((rps, op), [])
            a.append(v["p99"])
        cp = d["comments"]["publish_ms"]
        print(f"  comment accept->published n={cp['n']} p50={cp['p50']:.2f} p99={cp['p99']:.2f} max={cp['max']:.2f}")
        b = d["backlog"]
        if c:
            print(f"  backlog before posts_acc={c['before']['acc_post']} after={c['after']['acc_post']} "
                  f"published+={c['after']['pub_posts']-c['before']['pub_posts']} "
                  f"comments_acc={c['after']['acc_comment']} dm+={c['after']['dm']-c['before']['dm']}")
        else:
            print(f"  backlog posts_acc={b['posts_accepted']} comments_acc={b['comments_accepted']}")
    print("--- averages of per-round p99 ---")
    for (rps, op), xs in sorted(agg.items()):
        print(f"{rps} {op:16s} avg_p99={sum(xs)/len(xs):8.2f} rounds={[round(x,2) for x in xs]}")


if __name__ == "__main__":
    main()
