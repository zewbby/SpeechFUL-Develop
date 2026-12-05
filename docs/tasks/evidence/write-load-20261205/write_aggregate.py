#!/usr/bin/env python3
"""Aggregate the 9-round write matrix: per-tier averages across 3 rounds."""
import csv
import glob
import json
import os
import statistics
import sys

DIR = sys.argv[1] if len(sys.argv) > 1 else "/home/dev/hnuhole-loadtest"
TIERS = [300, 400, 500]
ROUNDS = [1, 2, 3]
OPS = ["post_publish", "comment_publish", "dm_send"]


def load_json(path):
    with open(path) as f:
        return json.load(f)


def mean(values):
    vals = [v for v in values if v is not None]
    return round(sum(vals) / len(vals), 2) if vals else 0


def mean_measured(values, ns):
    pairs = [(v, n) for v, n in zip(values, ns) if n > 0]
    return round(sum(v for v, _ in pairs) / len(pairs), 2) if pairs else 0


def sampler_rows(tag):
    path = os.path.join(DIR, "sampler-%s.csv" % tag)
    with open(path) as f:
        return list(csv.DictReader(f))


def counters(tag):
    path = os.path.join(DIR, "counters-%s.txt" % tag)
    out = {}
    with open(path) as f:
        for line in f:
            parts = line.split()
            if not parts:
                continue
            phase = parts[0]
            out[phase] = {}
            for pair in parts[1:]:
                if "=" in pair:
                    k, v = pair.split("=", 1)
                    out[phase][k] = v
    return out


result = {"tiers": {}}
md = []
for rate in TIERS:
    stats = [load_json(os.path.join(DIR, "stats-write-%d-r%d.json" % (rate, n))) for n in ROUNDS]
    reports = [load_json(os.path.join(DIR, "load-report-write-%d-r%d.json" % (rate, n))) for n in ROUNDS]

    per_round = []
    for n, (st, rep) in enumerate(zip(stats, reports), 1):
        tag = "write-%d-r%d" % (rate, n)
        rows = sampler_rows(tag)
        samples = {
            "app_cpu_peak": max(float(r["app_cpu"] or 0) for r in rows),
            "pg_cpu_peak": max(float(r["pg_cpu"] or 0) for r in rows),
            "load_cpu_peak": max(float(r["load_cpu"] or 0) for r in rows),
            "db_active_peak": max(int(r["db_active"] or 0) for r in rows),
            "conns_peak": max(int(r["db_conns"] or 0) for r in rows),
            "locks_wait_peak": max(int(r["locks_wait"] or 0) for r in rows),
            "gate_upd_delta": int(rows[-1]["gate_upd"] or 0) - int(rows[0]["gate_upd"] or 0),
            "samples": len(rows),
        }
        ctr = counters(tag)
        diff = {}
        for key in ("acc_post", "pub_posts", "acc_comment", "pub_comment", "dm"):
            try:
                diff[key] = int(ctr["after"][key]) - int(ctr["before"][key])
            except (KeyError, ValueError):
                diff[key] = None
        per_round.append({
            "round": n,
            "achievedRPS": rep["achievedRPS"],
            "windowSeconds": rep["measuredWindowSeconds"],
            "requests": rep["measured"]["_total"]["requests"],
            "errors": rep["measured"]["_total"]["errors"],
            "ops": {op: {k: st["ops"][op][k] for k in
                         ("count", "errors", "mean", "p50", "p75", "p90", "p95", "p99", "p999", "max")}
                    for op in OPS},
            "status": {op: st["ops"][op]["status"] for op in OPS},
            "async": {"posts": st["posts"], "comments": st["comments"]},
            "backlog": st["backlog"],
            "sampler": samples,
            "counterDiff": diff,
        })

    tier = {
        "targetRPS": rate,
        "rounds": per_round,
        "avgAchievedRPS": mean([r["achievedRPS"] for r in per_round]),
        "totalRequests": sum(r["requests"] for r in per_round),
        "totalErrors": sum(r["errors"] for r in per_round),
        "ops": {},
    }
    for op in OPS:
        tier["ops"][op] = {
            "avgP50": mean([r["ops"][op]["p50"] for r in per_round]),
            "avgP95": mean([r["ops"][op]["p95"] for r in per_round]),
            "avgP99": mean([r["ops"][op]["p99"] for r in per_round]),
            "avgMax": mean([r["ops"][op]["max"] for r in per_round]),
            "worstMax": max(r["ops"][op]["max"] for r in per_round),
            "count": sum(r["ops"][op]["count"] for r in per_round),
            "errors": sum(r["ops"][op]["errors"] for r in per_round),
        }
    tier["async"] = {
        kind: {
            "accepted": sum(r["async"][kind]["states"].get("PUBLISHED", 0) +
                            r["async"][kind]["states"].get("ACCEPTED", 0) +
                            r["async"][kind]["states"].get("FAILED", 0) +
                            r["async"][kind]["states"].get("CANCELLED", 0) for r in per_round),
            "publishedAtStats": sum(r["async"][kind]["states"].get("PUBLISHED", 0) for r in per_round),
            "acceptedAtStats": sum(r["async"][kind]["states"].get("ACCEPTED", 0) for r in per_round),
            "failedAtStats": sum(r["async"][kind]["states"].get("FAILED", 0) for r in per_round),
            "publishP50": mean_measured([r["async"][kind]["publish_ms"]["p50"] for r in per_round],
                                        [r["async"][kind]["publish_ms"]["n"] for r in per_round]),
            "publishP90": mean_measured([r["async"][kind]["publish_ms"]["p90"] for r in per_round],
                                        [r["async"][kind]["publish_ms"]["n"] for r in per_round]),
            "publishP99": mean_measured([r["async"][kind]["publish_ms"]["p99"] for r in per_round],
                                        [r["async"][kind]["publish_ms"]["n"] for r in per_round]),
            "publishMax": mean_measured([r["async"][kind]["publish_ms"]["max"] for r in per_round],
                                        [r["async"][kind]["publish_ms"]["n"] for r in per_round]),
        } for kind in ("posts", "comments")
    }
    result["tiers"][str(rate)] = tier

    # markdown
    md.append("## %d rps\n" % rate)
    md.append("| 轮次 | 实际 rps | 测量窗口 s | 请求数 | 错误 |")
    md.append("|---|---:|---:|---:|---:|")
    for r in per_round:
        md.append("| %d | %.2f | %.2f | %d | %d |" % (
            r["round"], r["achievedRPS"], r["windowSeconds"], r["requests"], r["errors"]))
    md.append("| 平均 | %.2f | — | — | %d |" % (tier["avgAchievedRPS"], tier["totalErrors"]))
    md.append("")
    md.append("| 接口 | 平均 P50 | 平均 P95 | 平均 P99 | 平均 Max | 最差单轮 Max | 请求合计 | 错误 |")
    md.append("|---|---:|---:|---:|---:|---:|---:|---:|")
    for op in OPS:
        o = tier["ops"][op]
        md.append("| %s | %.2f | %.2f | %.2f | %.2f | %.2f | %d | %d |" % (
            op, o["avgP50"], o["avgP95"], o["avgP99"], o["avgMax"], o["worstMax"], o["count"], o["errors"]))
    md.append("")
    md.append("| 轮次 | app CPU峰值 % | PG CPU峰值 % | DB active峰值 | 连接峰值 | 锁等待峰值 | gate 更新增量 |")
    md.append("|---|---:|---:|---:|---:|---:|---:|")
    for r in per_round:
        s = r["sampler"]
        md.append("| %d | %.1f | %.1f | %d | %d | %d | %d |" % (
            r["round"], s["app_cpu_peak"], s["pg_cpu_peak"], s["db_active_peak"],
            s["conns_peak"], s["locks_wait_peak"], s["gate_upd_delta"]))
    md.append("")
    md.append("| 轮次 | 受理帖子 | 发布帖子 | 受理评论 | 发布评论 | DM 消息 |")
    md.append("|---|---:|---:|---:|---:|---:|")
    for r in per_round:
        d = r["counterDiff"]
        md.append("| %d | %s | %s | %s | %s | %s |" % (
            r["round"], d["acc_post"], d["pub_posts"], d["acc_comment"], d["pub_comment"], d["dm"]))
    md.append("")
    a = tier["async"]
    md.append("异步发布（窗口内受理，统计时状态）：帖子受理 %d / 已发布 %d / 待发布 %d / 失败 %d；"
              "评论受理 %d / 已发布 %d / 待发布 %d / 失败 %d。" % (
                  a["posts"]["accepted"], a["posts"]["publishedAtStats"], a["posts"]["acceptedAtStats"],
                  a["posts"]["failedAtStats"], a["comments"]["accepted"], a["comments"]["publishedAtStats"],
                  a["comments"]["acceptedAtStats"], a["comments"]["failedAtStats"]))
    md.append("")
    md.append("| 类型 | 发布延迟平均 P50 | 平均 P90 | 平均 P99 | 平均 Max |")
    md.append("|---|---:|---:|---:|---:|")
    for kind, label in (("posts", "帖子"), ("comments", "评论")):
        k = a[kind]
        md.append("| %s | %.0f | %.0f | %.0f | %.0f |" % (
            label, k["publishP50"], k["publishP90"], k["publishP99"], k["publishMax"]))
    md.append("")
    md.append("说明：发布延迟仅统计该轮窗口内有 PUBLISHED 样本的轮次；全为 0 表示窗口内无完成样本（全部积压）。")
    md.append("")
    md.append("| 轮次 | 帖子待发布积压 | 评论待发布积压 | 单账号最大待发布帖子 |")
    md.append("|---|---:|---:|---:|")
    for r in per_round:
        b = r["backlog"]
        md.append("| %d | %d | %d | %d |" % (
            r["round"], b["posts_accepted"], b["comments_accepted"], b["max_accepted_posts_per_account"]))
    md.append("")

result["markdown"] = "\n".join(md)
out = os.path.join(DIR, "write-matrix", "aggregate.json")
os.makedirs(os.path.dirname(out), exist_ok=True)
with open(out, "w") as f:
    json.dump(result, f, ensure_ascii=False, indent=1)
with open(os.path.join(DIR, "write-matrix", "aggregate.md"), "w") as f:
    f.write(result["markdown"])
print(result["markdown"])
