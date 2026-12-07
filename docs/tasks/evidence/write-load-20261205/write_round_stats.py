#!/usr/bin/env python3
"""Per-round write-load statistics: API accept metrics from the report JSON,
async accept->published latency and backlog from PostgreSQL."""
import json
import subprocess
import sys

DEV = "/home/dev/hnuhole-dev"
PSQL = ["psql", "-h", DEV + "/sock", "-p", "55432", "-U", "hnuhole_c_runtime",
        "-d", "hnuhole_c", "-At", "-F", "|"]


def q(sql):
    out = subprocess.run(PSQL + ["-c", sql], capture_output=True, text=True).stdout.strip()
    return [line for line in out.splitlines() if line]


def scalar(sql):
    rows = q(sql)
    if not rows:
        return 0
    return rows[0]


def ts(value):
    # RFC3339Nano from the harness report; value is local output, not user input.
    return "'" + value + "'::timestamptz"


def quantiles(table, start, end):
    sql = (
        "SELECT count(*),"
        " coalesce(percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM (terminal_at-accepted_at))*1000),0),"
        " coalesce(percentile_cont(0.9) WITHIN GROUP (ORDER BY extract(epoch FROM (terminal_at-accepted_at))*1000),0),"
        " coalesce(percentile_cont(0.99) WITHIN GROUP (ORDER BY extract(epoch FROM (terminal_at-accepted_at))*1000),0),"
        " coalesce(max(extract(epoch FROM (terminal_at-accepted_at))*1000),0)"
        " FROM " + table + " WHERE state='PUBLISHED'"
        " AND accepted_at >= " + ts(start) + " AND accepted_at < " + ts(end)
    )
    rows = q(sql)
    if not rows:
        return {"n": 0, "p50": 0, "p90": 0, "p99": 0, "max": 0}
    n, p50, p90, p99, mx = rows[0].split("|")
    return {"n": int(n), "p50": round(float(p50), 2), "p90": round(float(p90), 2),
            "p99": round(float(p99), 2), "max": round(float(mx), 2)}


def states(table, start, end):
    rows = q("SELECT state, count(*) FROM " + table +
             " WHERE accepted_at >= " + ts(start) + " AND accepted_at < " + ts(end) +
             " GROUP BY state")
    return {row.split("|")[0]: int(row.split("|")[1]) for row in rows}


def main():
    report_path, tag = sys.argv[1], sys.argv[2]
    rep = json.load(open(report_path))
    start, end = rep["measuredStart"], rep["measuredEnd"]

    out = {
        "tag": tag,
        "targetRPS": rep["profile"]["targetRPS"],
        "achievedRPS": rep["achievedRPS"],
        "measuredWindowSeconds": rep["measuredWindowSeconds"],
        "ops": {k: v for k, v in rep["measured"].items() if k != "_total"},
        "total": rep["measured"]["_total"],
    }

    out["posts"] = {
        "states": states("c_posts.publication_attempts", start, end),
        "publish_ms": quantiles("c_posts.publication_attempts", start, end),
    }
    out["comments"] = {
        "states": states("c_comments.attempts", start, end),
        "publish_ms": quantiles("c_comments.attempts", start, end),
    }

    out["backlog"] = {
        "posts_accepted": int(scalar(
            "SELECT count(*) FROM c_posts.publication_attempts WHERE state='ACCEPTED'")),
        "posts_published": int(scalar(
            "SELECT count(*) FROM c_posts.publication_attempts WHERE state='PUBLISHED'")),
        "comments_accepted": int(scalar(
            "SELECT count(*) FROM c_comments.attempts WHERE state='ACCEPTED'")),
        "comments_published": int(scalar(
            "SELECT count(*) FROM c_comments.attempts WHERE state='PUBLISHED'")),
        "max_accepted_posts_per_account": int(scalar(
            "SELECT coalesce(max(c),0) FROM ("
            " SELECT t.owner_account_id, count(*) AS c"
            " FROM c_posts.publication_attempts a"
            " JOIN c_posts.publication_tasks t ON t.task_id=a.task_id AND t.latest_attempt_version=a.version"
            " WHERE a.state='ACCEPTED' GROUP BY 1) s")),
        "dm_messages": int(scalar("SELECT count(*) FROM c_dm.messages")),
    }

    json.dump(out, sys.stdout, ensure_ascii=False, indent=1)
    print()


if __name__ == "__main__":
    main()
