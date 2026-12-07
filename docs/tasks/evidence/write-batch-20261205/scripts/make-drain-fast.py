import json
from pathlib import Path

src = Path("/home/dev/hnuhole-dev/material/c.drain.json")
dst = Path("/home/dev/hnuhole-dev/material/c.drain-fast.json")
cfg = json.loads(src.read_text())
cfg["workerBatch"] = 100
cfg["workerIntervalSeconds"] = 1
cfg["workerConcurrency"] = 4
cfg["workerTimeoutSeconds"] = 30
dst.write_text(json.dumps(cfg, indent=2) + "\n")
print(dst, cfg["workerBatch"], cfg["workerIntervalSeconds"], cfg["workerConcurrency"], cfg["workerTimeoutSeconds"])
