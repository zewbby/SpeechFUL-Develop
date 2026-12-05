import csv
import sys
from pathlib import Path

for p in sys.argv[1:]:
    rows = list(csv.DictReader(open(p)))
    if not rows:
        print(p, "empty")
        continue
    def col(name):
        out = []
        for r in rows:
            v = r.get(name) or ""
            try:
                out.append(float(v))
            except ValueError:
                pass
        return out
    print(Path(p).name, "samples", len(rows),
          "app_cpu_max", max(col("app_cpu") or [0]),
          "pg_cpu_max", max(col("pg_cpu") or [0]),
          "db_active_max", max(col("db_active") or [0]),
          "db_conns_max", max(col("db_conns") or [0]),
          "waiters_max", max(col("active_waiters") or [0]),
          "locks_wait_max", max(col("locks_wait") or [0]))
