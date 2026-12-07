# combined-read1000-write300-batchfix 证据说明

任务记录：`docs/tasks/WRITE-BATCH-20261205.md` “读 1000 + 写 300 组合优化：prepared 读 leader 有界等待（2026-12-07）”。

## 被测版本

- 源码：`eff2263`（`perf/write-batch-20261205`，`E:\speechful-read800`）。
- 二进制：`community.read-batchfix` sha256 `f9dccf1d1f0cd08e0190d274b121db5584af978a94222de67f5e2ee9f38ccc74`；从提交后的工作树 `go build -trimpath` 重建哈希一致。
- 常配：`material/c.read-opt-20261205.json` sha256 `d483a9a55e11e5f2f057182e66ebff7d42416f2e92d4611112e99645cbf038c0`。
- harness：`loadtest` `688b96bb…`、`loadtest.single` `f18b6115…`、`scripts/main.go` `a876c830…`。
- 环境：WSL2 Ubuntu-24.04、PostgreSQL 16.15（socket `/home/dev/hnuhole-dev/sock:55432`，库 `hnuhole_c`）、应用 `https://127.0.0.1:8443`；goose 最大已应用版本 54。

## 轮次有效性

| 轮次 | 有效性 | 说明 |
| --- | --- | --- |
| batchfix-r1..r4 | 调试 | 修复后早期轮次，环境仍有积压/累积读证据行，不作为结论 |
| clean-r5/r6 | 无效 | 数据集未恢复（snapshots/版本表/发布积压），读 admission 崩溃 |
| clean-r7/r8 | 有效 | 恢复数据集后常配两轮，轮前清 `c_comments.snapshots` |
| timing-batchfix | 诊断 | 同二进制、timing 打开，恢复前脏环境；用于对照 admission/gate_session_batch |
| timing-clean | 有效 | timing 打开（实际配置 `c.read-timing.json` sha256 `84490154…`），恢复后一轮 |
| readonly-batchfix | 无效 | 脏环境只读对照，评论读大面积 429（20,660），仅留档 |
| readonly-clean | 有效对照 | 再次排空/清 snapshots/ANALYZE 后 1000 rps 只读：999.95 rps，评论 P99 10.10ms、详情 4.12ms |

## 命令

- 组合写：`./loadtest.single -mode=load -ops=writes -target-rps=300 -concurrency=500 -warmup=30 -duration=60`
- 组合读：`./loadtest -mode=load -ops=reads -target-rps=1000 -concurrency=1000 -warmup=30 -duration=60 -detail-share=50`
- 两进程同时启动；轮间不重启应用。恢复/排空/清 snapshots/ANALYZE 步骤见任务记录。

## 文件

- `read-report-*.json` / `write-report-*.json`：每轮分位数与状态码；`*.out` 为原始输出。
- `counters-*.txt`：轮前后 ACCEPTED/PUBLISHED/DM 计数。
- `sampler-*.csv`：4s 采样的 CPU/DB 活动/等待锁。
- `version-info-*.txt`：二进制、配置、harness 哈希与进程号。
- `timing-summary-*.txt`：阶段 P50/P99/Max（由逐请求 timing 行汇总；45MB 原始行未入库）。
  - `timing-summary-preopt-nowait-r2.txt` 来自候选修复前诊断目录 `combined-read1000-write300-nowait` 的 `timing-timing-r2.txt`。
- `gate-tests-batchfix.out`：`run-gate-prepared-tests.sh` 输出，13/13 PASS。
- `final-state.txt`：实验结束后的部署与数据状态。

## 勘误

- `version-info-timing-clean.txt` 沿用了轮次脚本硬编码的 `c.read-opt-20261205.json` 路径；该轮实际部署的是 `c.read-timing.json`（`observeReadTimings=true`，sha256 `84490154…`）。`read-report-timing-clean.json` 与 `timing-summary-timing-clean.txt` 可证明 timing 已开启。
