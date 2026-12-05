# WRITE-BATCH-20261205 — 写侧批量 checkpoint（300 rps / P99 ≤100ms）

- 模式：常规
- 负责人／状态维护人：当前 Session
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`perf/write-batch-20261205` @ `d7974cc`（基于 `1771155`；基线 `470be28`，含读优化 `b1be4be`）；`E:\speechful-read800`；PR 未创建
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户 2026-12-05 明确选择“按 10–20ms 窗口实施（推荐）”，授权把 C Safety Gate 内容写提交改为窗口内共享 checkpoint 的批量推进，并复测 300/400/500 rps。授权不含 Push/PR/合并/部署；不含 V Gate、认证/凭据/恢复等账号写路径的批量改造；不含正式数据修改；不含数据库 schema 变更。
- 需求确认：目标为三条内容写接口（帖子/评论/DM）合计 300 rps 时 P99 ≤100ms。已确认取舍：窗口内写共享同一 anchor 推进点，回滚检测粒度从逐写变为 ≤10–20ms；业务数据仍由 PostgreSQL WAL 持久化。窗口取值 20ms（用户批准区间上界，优先吞吐）。读路径现有 1s checkpoint 粒度可作先例。未决：无。
- 更新日期：2026-12-06
- 状态：实现 完成；验证 完成（300 rps 用户目标 PASS；400/500 记录在案；800 读回归 P99/错误 PASS、Max 未达标且同环境基线同样超限，见“800 rps 读回归”；已知限制见“检查点推进速率与偏差”）；合并 未合并；发布 未发布

## 目标与范围

把 C Safety Gate 的内容写提交从“每次写独占 gate 行 + 一次 anchor fsync”改为“每 20ms 一个窗口刷新 checkpoint，其余写在业务事务内共享校验并直接提交”。目标是 300 rps 下 P99 ≤100ms，并保留 freeze/recovery 与已校验写之间的互斥。

包含：
- `PostgresAuthorizationGate` 新增 `CommitAuthorizedWrite`：内容写在业务事务内对 gate 行 `FOR SHARE`、anchor 共享 flock 下校验并随业务事务提交；`writeCommitDue()` 每 20ms 选举一个调用者，在本业务事务提交后用独立短事务推进 checkpoint；共享校验分歧时回退独占路径（replay/freeze）。
- 检查点刷新改为脱钩单飞：被选举的调用者只启动一个后台 goroutine（单飞 CAS），在 200ms 预算内以 `FOR UPDATE NOWAIT` 尝试独占 gate 行，SQLSTATE 55P03 时每 2ms 重试；刷新不跨业务工作持锁，也不排在共享写者之前。
- 内容写会话路径接入批量写：帖子/评论/DM 受理与帖子/评论异步发布。
- 评论发布提示改由独立协程消费，长维护轮次不再阻塞已提交评论的发布；发布批 16→4，缩短单次共享 Gate 持锁。
- 新增门控测试：窗口推进、共享写并发、freeze 互斥、pending advance 回退、窗口失败重试；更新评论提示调度测试。

不包含：
- 账号/凭据/Passkey/恢复/outbox 等直接 `CommitAuthorized` 的写路径；
- V Gate；
- 读路径 800 rps 目标调整；
- 协议格式、数据库 schema 变更。

## 实现摘要

- `CommitAuthorizedWrite`（`authorization_gate.go`）：每次内容写在业务事务内 `SELECT ... FROM c_auth.authorization_gate WHERE singleton_id=1 FOR SHARE`，在 anchor 共享 flock 下执行 `commitAuthorizedSharedFollower`，校验通过后随业务事务直接提交；成功返回时业务事务已 WAL 持久化。
- 选举与刷新：`writeCommitDue()` 每 `authorizationWriteCommitInterval=20ms` 选举一个调用者；选举成功者在业务提交后调用 `scheduleWriteRefresh`，以 `writeRefresh` 原子 CAS 保证单飞。后台 goroutine 在 `context.WithTimeout(200ms)` 内循环执行 `refreshWriteCheckpointOnce`：独立事务 `FOR UPDATE NOWAIT` 读 gate 行，忙（55P03）则回滚并以 2ms 间隔重试；成功则执行既有 `commitAuthorizedWithGateRow`（reconcile pending read advance → inspect → anchor 写 → `SET LOCAL synchronous_commit=on` → UPDATE gate 行 → commit）。
- 失败语义：刷新是 best effort，失败只记录 trace（`gate_write_refresh_failure`），不改变已提交业务结果；下一次选举重新尝试。共享校验发现 anchor/行分歧时返回 `errSharedAuthorizationUnavailable`，升级为独占路径并重读行，由独占路径负责 replay/freeze。
- 评论提示：`runCommentHints` 独立协程消费，`commentPublicationBatchSize=4`，与维护轮次解耦。
- 测试适配：新增 `waitWriteCheckpoint`/`waitTraceCalls` 轮询辅助，覆盖“业务返回后后台刷新才完成”的时序。

## 接口与依赖

- 复用 `authorizationAnchor`、`gateRow`、`pendingReadAdvance`、`inspect` 与共享校验的现有语义，不新增数据库列。
- 业务提交仍使用 `begin`（`synchronous_commit` 默认 on），业务 WAL 持久化不变；checkpoint 推进是额外的 anchor fdatasync + gate 行 UPDATE + 提交 fsync。
- 环境：WSL2 Ubuntu 24.04、Go 1.22.2、PostgreSQL 16.15（socket `/home/dev/hnuhole-dev/sock`，端口 55432，库 `hnuhole_c`）、Community HTTPS `127.0.0.1:8443`。
- 压测配置 `material/c.read-opt-20261205.json` sha256 `d483a9a5…`（`databasePoolMaxConns=24`、`workerBatch=16`、`workerIntervalSeconds=2`）；harness `loadtest.write500` sha256 `19bdd51b…`（500 VU、500 账号 1:1，post 14% / comment 29% / DM 57%）。
- 标准构建：`cd /mnt/e/speechful-read800/services/api && go build -trimpath -o /home/dev/hnuhole-dev/bin/community.batch-hints2 ./cmd/api`，sha256 `aad9376b…`，与源码 `d7974cc` 逐字节可复现。

## 验收标准

- 300 目标 rps × 3 轮（30s 预热 + 60s 测量）：实际 ≥300 rps，三条接口 P99 ≤100ms（按用户要求取三轮平均），0 错误、无 5xx/429/超时。
- 400/500 档复测记录实际吞吐与尾延迟，确认余量；800 rps 读接口回归不退化（详情/评论 P99 ≤20ms、Max ≤50ms、0 错误）。
- 带载期间帖子/评论发布不再完全停滞（记录排水量与积压）。
- 门控测试覆盖：窗口选举推进；两个共享写可并发校验提交；freeze 等待已校验写提交；pending advance 时回退独占并完成 replay；共享校验失败不改变 checkpoint 且下一窗口可重试。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | `d7974cc`（`E:\speechful-read800`） | PASS：`authorization_gate.go` 脱钩单飞 NOWAIT 刷新；`community_posts.go`、`community_posts_lifecycle.go` 内容写接入；`workers.go` 独立提示协程 |
| 编译／可复现 | WSL Ubuntu-24.04 / Go 1.22.2 | PASS：`go build -trimpath` 产出 `community.batch-hints2` sha256 `aad9376b…`，与部署二进制一致 |
| 门控与业务写测试 | authlab PostgreSQL（`/tmp/sf-authlab-sock:55440`） | PASS：13/13，`ok … 35.645s`；5 写组 + 5 读组 + 评论并发发布/帖子受理/会话预检 |
| 300 rps × 3 | `community.batch-hints2` sha256 `aad9376b…`；配置 `d483a9a5…`；`loadtest.write500` `19bdd51b…` | PASS：299.83 / 299.95 / 299.94 rps，0 错误；三轮平均 P99 post 61.82 / comment 84.19 / DM 61.29ms |
| 400 rps × 3 | 同上 | 吞吐 PASS：399.86 / 399.88 / 399.81 rps，0 错误；P99 平均 post 116.07 / comment 160.80 / DM 119.79ms |
| 500 rps × 3 | 同上 | 吞吐 499.63 / 499.83 / 498.41 rps，0 错误；P99 平均 post 221.98 / comment 265.71 / DM 230.27ms；第 2 轮 413–462ms（PG 峰值 14 核） |
| 800 rps 读回归 | `d7974cc` / `community.batch-hints2` `aad9376b…`；`loadtest` `688b96bb…`；重建 500 帖 × 3 评论数据集 | P99/吞吐/错误 PASS：799.97 rps ×2，详情 P99 4.33 / 4.76ms、评论 11.40 / 12.15ms，0 错误；Max FAIL：详情 80.72 / 76.97ms、评论 94.51 / 128.40ms。同环境基线二进制两轮同样超限（详情 Max 60.36 / 75.49ms、评论 57.65 / 77.97ms），判定为环境尾延迟，不判定为本改动的读路径回退 |
| 带载发布观测 | 300 rps 三轮 | 帖子发布 FAIL（每轮仅 +2..+4，维护轮次被独占 Gate 饥饿）；评论 PASS（结束积压 0）；属既有发布容量限制，非本次写接口回归 |

## 300 rps 验收结果（PASS）

- 每轮 30s 预热 + 60s 测量；三轮依次衔接，未重新部署；`errors=0`，无 5xx/429/超时。

| 轮次 | 实际 rps | post P99 | comment P99 | DM P99 | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 | 299.83 | 83.15 | 101.67 | 76.83 | 0 |
| 2 | 299.95 | 56.32 | 77.13 | 54.38 | 0 |
| 3 | 299.94 | 45.99 | 73.77 | 52.65 | 0 |
| **平均** | **299.91** | **61.82** | **84.19** | **61.29** | **0** |

- 评论 accept→published（异步发布提示）：P99 105.51 / 100.19 / 100.39ms；每轮结束时 `c_comments.attempts` ACCEPTED 为 0，评论无积压。
- 单轮说明：第 1 轮 comment P99 101.67ms 略高于 100ms（冷启动轮，后两轮 77.13/73.77）；按用户要求的三轮平均值 84.19ms 判定 PASS。其余单轮各项均 ≤100ms。
- 资源（sampler 峰值）：app CPU 126–150%、PG CPU 574–668%、DB active 15–21、连接 27–32；未出现连接池饱和，失败锁等待 ≤3。
- 计数器差分（每轮约 87s）：`authorization_gate` UPDATE +3 / +1 / +2；帖子 PUBLISHED +4 / +3 / +2；评论 PUBLISHED +8,115 / +8,114 / +8,110。
- 证据：`evidence/write-batch-20261205/write-hints2-300/`（version-info、stats、counters）。

## 400 rps 复测

- 条件同 300 档（`d7974cc` / `community.batch-hints2` / `d483a9a5…`），起测前帖子积压排空到每账号平均 54.6。

| 轮次 | 实际 rps | post P99 | comment P99 | DM P99 | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 | 399.86 | 99.31 | 150.30 | 109.63 | 0 |
| 2 | 399.88 | 122.65 | 163.99 | 123.52 | 0 |
| 3 | 399.81 | 126.25 | 168.10 | 126.22 | 0 |
| **平均** | **399.85** | **116.07** | **160.80** | **119.79** | **0** |

- 吞吐 PASS：三轮均 ≥399.8 rps、0 错误、无 429/5xx；400 档可承载。
- 尾延迟：comment 平均 160.80ms、DM 119.79ms，已明显高于 300 rps 的 100ms 目标（该目标只约束 300 档）；PG CPU 峰值 910–1095%（约 9–11 核）、DB active 20–29、连接 32–35、失败锁等待 ≤4，400 档已进入容量拐点。
- 评论 accept→published P99 339.96 / 212.87 / 144.91ms；轮末 ACCEPTED 为 0（异步发布能追平，但排队显著）。
- 计数器：gate 行 UPDATE +5 / +2 / +4（每轮约 87s）；帖子 PUBLISHED +3 / +3 / +2，积压每轮增加约 5,170（每账号 +10.3）。
- 证据：`evidence/write-batch-20261205/write-hints2-400/`。

## 500 rps 复测

- 条件同 300 档（`d7974cc` / `community.batch-hints2` / `d483a9a5…`），起测前帖子积压排空到每账号平均 54。

| 轮次 | 实际 rps | post P99 | comment P99 | DM P99 | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: |
| 1 | 499.63 | 164.71 | 205.28 | 166.39 | 0 |
| 2 | 499.83 | 413.40 | 461.67 | 432.92 | 0 |
| 3 | 498.41 | 87.82 | 130.17 | 91.51 | 0 |
| **平均** | **499.29** | **221.98** | **265.71** | **230.27** | **0** |

- 吞吐：前两轮达成目标，第 3 轮 498.41（-0.3%）；三轮 0 错误，响应码仅 202/200，无 429/5xx/超时。
- 尾延迟波动大：第 2 轮三接口 P99 413.40 / 461.67 / 432.92ms、Max 519.31 / 569.49 / 521.05ms，同轮 PG CPU 峰值 1418%（约 14 核）；第 3 轮回落至 87.82 / 130.17 / 91.51ms。500 档吞吐可达，但尾延迟不可控，已超出稳定容量。
- 资源（sampler 峰值）：app CPU 149–157%、PG CPU 1075–1418%、DB active 22–28、连接 31–33、失败锁等待 ≤3。
- 评论 accept→published P99 258.59 / 343.37 / 281.57ms（Max 341.57 / 515.45 / 365.32ms）；轮末 ACCEPTED 均为 0，每轮发布约 13,330 条，异步发布仍能追平（排队约 0.3–0.5s）。
- 计数器：gate 行 UPDATE +3 / +1 / +1；帖子 PUBLISHED +2 / +2 / +2，每轮新增 ACCEPTED 约 6,436（每账号 +12.9），积压单调增长。
- 证据：`evidence/write-batch-20261205/write-hints2-500/`。

## 800 rps 读回归

判定：**P99 / 吞吐 / 错误率 PASS；Max ≤50ms FAIL**。两轮 Max 均超限，但同环境基线二进制（`b1be4be` 构建）同样超限，且 P99 与基线同级，不判定为本次改动引入的读路径回退。

- 被测：`d7974cc` / `community.batch-hints2` sha256 `aad9376b…`；配置 `material/c.read-opt-20261205.json` sha256 `d483a9a5…`；harness `loadtest` sha256 `688b96bb…`；1000 VU。
- 数据集：按 READ-800 验收原条件重建 500 帖 × 3 评论（2026-12-06 02:30，`seed-posts` 500/500、`seed-comments` 1500/1500，0 失败）；每轮前清空 `c_comments.snapshots`。
- 命令：`./loadtest -mode=load -ops=reads -target-rps=800 -concurrency=1000 -warmup=30 -duration=120`；连续两轮。

| 轮次 | 实际 rps | 详情 P99 | 详情 Max | 评论 P99 | 评论 Max | 请求数 | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 799.97 | 4.33 | 80.72 | 11.40 | 94.51 | 96,997 | 0 |
| 2 | 799.97 | 4.76 | 76.97 | 12.15 | 128.40 | 96,995 | 0 |
| 目标 | 800 | ≤20 | ≤50 | ≤20 | ≤50 | — | 0 |

- P99：详情 4.33 / 4.76ms、评论 11.40 / 12.15ms，均 ≤20ms；P999：详情 17.07 / 27.63ms、评论 24.14 / 46.52ms；全部 200，无 429/5xx/超时。
- Max：两轮共 4 项均超过 50ms（76.97–128.40ms），属 48k 请求中的个位数离群；sampler 峰值 DB active 5–8、连接 27–28，未出现池饱和。
- A/B（同数据集、同配置、同环境，基线 `community.read-opt-20261205`，`b1be4be` 构建）：799.96 / 799.97 rps，0 错误；详情 P99 4.10 / 4.27ms、Max 60.36 / 75.49ms；评论 P99 11.02 / 11.43ms、Max 57.65 / 77.97ms。基线同样不满足 Max ≤50ms，P99 与本次改动同级（差值 ≤0.8ms）。
- 补充复测（起测前无并发诊断）：`d7974cc` 799.97 rps，详情 P99 4.26 / Max 73.21ms、评论 P99 11.00 / Max 65.39ms；基线 799.93 rps，详情 P99 4.32 / Max 78.76ms、评论 P99 12.08 / Max 106.30ms。两构建仍同样超限。
- 结论：本环境（WSL2 + 当前大库状态）存在 60–130ms 的偶发尾延迟，基线与改动版均复现；Max ≤50ms 的绝对阈值在当前环境无法判定通过，但不能归因于批量写路径。写路径在该读负载下不参与：读回归全程无内容写，`CommitAuthorizedWrite` 未被触发。
- 证据：`evidence/write-batch-20261205/read-800/`（两轮报告与 sampler、`baseline-ab/`、`clean-recheck/`、`version-info.txt`）。

### 旧数据集导致的首次失败与排除

首次 800 回归在写矩阵使用过的原 500 帖数据集上失败，与本次改动无关：

- 写矩阵（300/400/500 rps 多轮）向原读帖累计写入约 1,000 条评论/帖；`orderedCommentIDs`（评论快照构建，含逐条 likes 计数与受限账号判定）在单帖上 EXPLAIN ANALYZE 为 23.46ms / 1,057 行 / 12,262 buffer hits + 467 reads。
- 旧数据集 20 rps 低载微测（基线二进制）：评论 P50 40.47ms / P99 49.60ms，详情 P50 3.26ms / P99 8.32ms；说明评论路径单请求成本随评论数增长约 8–10 倍，详情路径不受影响。
- 800 rps 旧数据集（含约 4.56 万 ACCEPTED 积压）：645.36 / 633.75 rps，评论 P50 1560.92 / 1581.91ms、详情 P50 1527.17 / 1547.13ms，503 共 137 / 139；排水到 0 后基线二进制 30s 探针仍仅 725.56 rps（评论 P50 701.62ms、详情 P50 675.40ms，各 15 个 503），排除 d7974cc 代码回退。
- 重建 3 评论/帖数据集后，20 rps 评论 P50 回落至 9.91ms，800 rps 恢复至本表结果。证据：`read-800/dirty-dataset/`（dirty 报告、sampler、基线探针、旧数据集微测、EXPLAIN 输出）。

## 检查点推进速率与偏差

- 实测（`d7974cc`，300 rps 三轮）：gate 行 UPDATE 每 87s 仅 +3 / +1 / +2，即约 0.01–0.03 次/s；按 20ms 窗口应有约 50 次/s。
- 诊断（临时日志/临时阻塞变体，均未提交）：
  - NOWAIT 诊断构建下约 458 次/s 的独占尝试几乎全部返回 55P03（30s 内 13,668 次 busy、23 次成功），单次尝试约 0.77ms；成功集中在部署后低并发的冷启动阶段。
  - 把刷新改为 `lock_timeout=30ms` 的阻塞尝试后，稳态下 `checkpoint_id` 在 25s 内只变化 1 次；启动阶段 533 次成功不能代表稳态。
  - `pg_locks`/`pg_stat_activity` 采样：写者在 gate 行 `FOR SHARE` 上被 `transactionid` 等待，持锁事务包含 DM `SELECT count(*) FROM c_dm.messages WHERE conversation…`、`UPDATE c_auth.sessions`、评论 attempt INSERT、帖子发布查询等；共享锁覆盖整个 finalize + commit。
- 根因：内容写的 gate 行 SH 从 `commitContentWrite` 一直持有到业务事务提交，finalize 包含业务插入、会话续期与 DM 计数查询；300 rps 下 gate 行几乎不存在“零共享持有者”的瞬时窗口。按 300 写/s × 约 30ms 持锁估算，稳态并发 SH 持有者约 9 个，零持有者的瞬时概率约 e⁻⁹≈0.01%，与诊断构建约 43,500 次 NOWAIT 尝试仅 1–3 次成功一致。NOWAIT 只能机会式成功；改为阻塞（或带 lock_timeout）会让新写者排在独占刷新之后，以 P99 为代价，且 30ms 预算下稳态仍几乎无法推进。
- 结论与影响：本实现满足用户 300 rps / P99 ≤100ms 的目标，但“≤10–20ms 回滚检测粒度”在持续写载下未达成——检查点实际按秒到分钟级机会式推进（本轮 300 rps 实测约 0.01–0.03 次/s），负载停止或出现独占写（登录/账号操作/freeze）时立即推进并覆盖全部已提交 WAL。业务数据仍由 WAL 持久化，freeze/recovery 与读路径 1s checkpoint 不受影响。
- 后续（未授权，不实施）：若 ≤20ms 必须作为硬保证，需要缩短 finalize 的 SH 持锁（把业务插入/会话续期移出 Gate 临界区）或把 checkpoint 拆到独立行/表（schema 变更）；两者都超出本任务授权边界。

## 带载发布观测（已知限制）

- 300 rps 期间标准配置的帖子维护轮次几乎不运行：0 错误轮内 `task=posts` 仅约 1 次/分钟（空载约 26–27 次/分钟，每次 16 条），帖子 PUBLISHED 仅 +2..+4/轮，而每轮新增 ACCEPTED 约 3,900。
- 评论发布不受影响：独立提示协程每轮发布全部已受理评论，轮末 ACCEPTED 为 0。
- 负载停止后用排空配置（`workerBatch=100`；`workerIntervalSeconds` 2→1、`workerConcurrency` 1→4）可排空：实测约 31–46 条/s，积压从每账号 85 降到 69 约用 3 分钟。该饥饿是既有发布容量/独占 Gate 排队限制，不是本次写接口的延迟回归；若需写载下持续发布，需要单独的发布路径改造。

## 阻碍与下一步

- 用户目标（300 rps、P99 ≤100ms 取三轮平均）已达成；400/500 与读回归按上表记录。
- 已知偏差两处：检查点推进为机会式（≤20ms 未达成，见上节）；帖子发布在持续写载下停摆（既有容量限制）。
- 未执行：Push、PR、合并、部署；P2-1 类 schema/协议变更未获授权。
