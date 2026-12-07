import json
import sys


def main(paths):
    for p in paths:
        d = json.load(open(p))
        t = d["measured"]["_total"]
        ops = []
        for k, v in d["measured"].items():
            if k == "_total":
                continue
            ops.append("%s n=%d p50=%.2f p99=%.2f p999=%.2f max=%.2f" % (
                k, v["count"], v["p50"], v["p99"], v.get("p999", 0), v["max"]))
        print("%-46s rps=%7.2f err=%d win=%.2fs %s" % (
            p.rsplit("/", 1)[-1], d["achievedRPS"], t["errors"],
            d["measuredWindowSeconds"], "; ".join(ops)))
        for key in ("posts", "comments"):
            st = d.get(key, {}).get("states")
            if st:
                print("   %s states=%s" % (key, st))


if __name__ == "__main__":
    main(sys.argv[1:])
