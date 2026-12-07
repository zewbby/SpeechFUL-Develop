# WRITE-BATCH-20261205 — 写侧批量 checkpoint（300 rps / P99 ≤100ms）

- 模式：常规
- 负责人／状态维护人：当前 Session
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`perf/write-batch-20261205`（代码 head `eff2263`，组合载读 leader 有界等待；此前 `984372b`，功能基线 `d7974cc`，含 post 复测文档 `f0726fa`；基线 `470be28`，含读优化 `b1be4be`）；`E:\speechful-read800`；[PR #56](https://github.com/zewbby/SpeechFUL-Develop/pull/56)（base `main`，创建时 head `764bab1`，本记录提交后顺延，open，未合并）
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户 2026-12-05 明确选择“按 10–20ms 窗口实施（推荐）”，授权把 C Safety Gate 内容写提交改为窗口内共享 checkpoint 的批量推进，并复测 300/400/500 rps。用户 2026-12-06 追加批准评论 live 计数的推荐修复（含该计数表的 schema 变更）并复测 2 轮，该授权覆盖上述“不含数据库 schema 变更”的限制。用户 2026-12-06 将评论单接口目标收紧为 P99 ≤50ms，并批准按计划修复 post 发布成功后的冗余 Gate Abort、复测 2 轮。用户 2026-12-06 要求读 1000 rps 与写 300 rps 同时压测、观察性能；该任务为观测性，不新增或调整验收门。用户 2026-12-07 要求“给出优化方案并执行”，授权修复组合载下 elected 读 leader 在 prepared 批次中的 Gate 行排队（仅 `services/api` 代码与测试，无 schema、无协议、无认证/授权语义变更），并在恢复后的数据集上复测组合负载；该复测仍为观测性，不新增验收门。用户 2026-12-07 要求“提pr”，授权推送本任务分支并创建 PR；合并与正式部署仍未授权。其余边界不变：不含 V Gate、认证/凭据/恢复等账号写路径的批量改造；不含正式数据修改。
- 需求确认：目标为三条内容写接口（帖子/评论/DM）合计 300 rps 时 P99 ≤100ms。已确认取舍：窗口内写共享同一 anchor 推进点，回滚检测粒度从逐写变为 ≤10–20ms；业务数据仍由 PostgreSQL WAL 持久化。窗口取值 20ms（用户批准区间上界，优先吞吐）。读路径现有 1s checkpoint 粒度可作先例。2026-12-06 用户将评论单接口 300 rps 的验收目标单独收紧为 P99 ≤50ms（其余接口与档位不变）。未决：无。
- 更新日期：2026-12-07
- 状态：实现 完成；验证 完成（混合 300 rps 用户目标 PASS；400/500 记录在案；800 读回归 P99/错误 PASS、Max 未达标且同环境基线同样超限，见“800 rps 读回归”；单接口 300 rps 见“单接口 300 rps × 3”：DM PASS、post 3/5 轮 PASS（第 3、5 轮 429）；comment 根因修复后 2 轮 PASS（P99 50.67–84.31ms），随后目标收紧至 P99 ≤50ms，冗余 Abort 修复后 2 轮 PASS（32.54/33.40ms），见“评论单接口 P99 ≤50ms 优化”；2026-12-06 读 1000 + 写 300 组合观测完成（稳态合计约 1,298 rps；读 P99 129–654ms，未达既有 ≤20ms），见“读 1000 rps + 写 300 rps 组合观测”；2026-12-07 读 leader 有界等待优化后复测，读 P99 降至 24.18–64.81ms（仍高于 ≤20ms）、写除 r7 comment 150.58ms 外均 ≤100ms，见“读 1000 + 写 300 组合优化”；已知限制见“检查点推进速率与偏差”）；合并 未合并（[PR #56](https://github.com/zewbby/SpeechFUL-Develop/pull/56) open）；发布 未发布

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
- 单接口复测（用户 2026-12-06 追加）：post / comment / DM 各自 100% 负载、300 rps × 3 轮，协议同上，按接口单独判定 P99 ≤100ms、0 错误。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | `d7974cc`（`E:\speechful-read800`） | PASS：`authorization_gate.go` 脱钩单飞 NOWAIT 刷新；`community_posts.go`、`community_posts_lifecycle.go` 内容写接入；`workers.go` 独立提示协程 |
| 编译／可复现 | WSL Ubuntu-24.04 / Go 1.22.2 | PASS：`go build -trimpath` 产出 `community.batch-hints2` sha256 `aad9376b…`，与部署二进制一致 |
| 门控与业务写测试 | authlab PostgreSQL（`/tmp/sf-authlab-sock:55440`） | PASS：13/13，`ok … 35.645s`；5 写组 + 5 读组 + 评论并发发布/帖子受理/会话预检 |
| 300 rps × 3 | `community.batch-hints2` sha256 `aad9376b…`；配置 `d483a9a5…`；`loadtest.write500` `19bdd51b…` | PASS：299.83 / 299.95 / 299.94 rps，0 错误；三轮平均 P99 post 61.82 / comment 84.19 / DM 61.29ms |
| 单接口 300 rps × 3 | 同二进制／配置；harness `loadtest.single` `f18b6115…` | post：追加 2 轮后 3/5 轮 PASS（通过轮 P99 26.80–37.53ms），第 3、5 轮 429 上限 FAIL；comment：211.98–235.39 rps、P99 2.94–3.19s FAIL；DM：299.98–299.99 rps、P99 11.23–20.46ms PASS。详见“单接口 300 rps × 3” |
| 评论单接口 P99 ≤50ms | `984372b` / `community.post-abort` `c561cf48…`；配置 `d483a9a5…`；harness `loadtest.single` `f18b6115…` | PASS：两轮 299.98/299.99 rps、P99 32.54/33.40ms、0 错误；轮末 ACCEPTED=0、live 计数 drift 0\|0。详见“评论单接口 P99 ≤50ms 优化” |
| 400 rps × 3 | 同上 | 吞吐 PASS：399.86 / 399.88 / 399.81 rps，0 错误；P99 平均 post 116.07 / comment 160.80 / DM 119.79ms |
| 500 rps × 3 | 同上 | 吞吐 499.63 / 499.83 / 498.41 rps，0 错误；P99 平均 post 221.98 / comment 265.71 / DM 230.27ms；第 2 轮 413–462ms（PG 峰值 14 核） |
| 800 rps 读回归 | `d7974cc` / `community.batch-hints2` `aad9376b…`；`loadtest` `688b96bb…`；重建 500 帖 × 3 评论数据集 | P99/吞吐/错误 PASS：799.97 rps ×2，详情 P99 4.33 / 4.76ms、评论 11.40 / 12.15ms，0 错误；Max FAIL：详情 80.72 / 76.97ms、评论 94.51 / 128.40ms。同环境基线二进制两轮同样超限（详情 Max 60.36 / 75.49ms、评论 57.65 / 77.97ms），判定为环境尾延迟，不判定为本改动的读路径回退 |
| 带载发布观测 | 300 rps 三轮 | 帖子发布 FAIL（每轮仅 +2..+4，维护轮次被独占 Gate 饥饿）；评论 PASS（结束积压 0）；属既有发布容量限制，非本次写接口回归 |
| 读 1000 + 写 300 组合观测 | `984372b` / `community.post-abort` `c561cf48…`；配置 `d483a9a5…`；harness `loadtest` `688b96bb…` / `loadtest.single` `f18b6115…` | 观测（非验收门）：稳态读 998.47 / 998.13 rps、写 299.70 / 299.66 rps；读 P99 129–654ms（对照读单测 ≤20ms 未达）、约 0.3% 429；写 P99 r2 48–70ms、r3 89–109ms（post 略超 100ms）；r1 冷启动瞬态读 820.58 rps。帖子发布仍停摆（ACCEPTED +3,808..3,840/轮），评论追平。详见“读 1000 rps + 写 300 rps 组合观测” |
| 组合优化（读 leader 有界等待） | `eff2263` / `community.read-batchfix` `f9dccf1d…`；配置 `d483a9a5…`；harness 同上；重建二进制哈希一致 | 观测（非验收门）：干净数据集三轮读 999.43 / 999.88 / 999.88 rps，评论 P99 24.18–64.81ms、详情 13.79–50.11ms、Max 123.62–174.23ms，429 119–219；写 299.63–299.98 rps、0 错误，comment P99 46.39–150.58ms（r7 超 100ms）、post 71.22–91.77ms、DM 40.22–60.20ms。只读对照 999.95 rps，评论 P99 10.10ms、详情 4.12ms。回归 13/13 PASS。详见下节 |
| DM 40P01 重试修复 | `a0b7d18`；WSL Ubuntu-24.04 / Go 1.22.2；一次性 authlab PostgreSQL fixture | PASS：修复后 DM 双向阻塞并发测试 15/15（`-race`）、Gate 读写组 10/10、新增契约单测 PASS；公开错误文本与 `errors.Is` 契约不变。详见“DM 并发测试 40P01 死锁修复” |
| PR #56 / CI | `aac23b1`；GitHub Actions | 24/26 通过；`reliable-chat-sql` 的 DM op2 已由 `a0b7d18` 修复并在本地 15/15；`feed-postgres` 仅冻结 feed 性能门禁失败，本地对冻结基线复核 21/21 PASS（增益 83.35%–96.45%）。详见“PR #56 与 CI”“冻结基线 feed 性能门禁” |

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

## 单接口 300 rps × 3（2026-12-06 复测）

- 目的：按用户要求把三条写接口分开，各自独立跑 300 rps × 3 轮。协议与混合档一致：30s 预热 + 60s 测量、固定全局 300 rps、500 并发/账号、`community.batch-hints2` sha256 `aad9376b…`、配置 `d483a9a5…`、harness `f18b6115…`；三轮依次衔接，未重新部署。
- harness 新增 `-ops=post|comment|dm` 单接口模式（100% 该接口）；`-dm-shift` 用于新建 DM 会话（原因见 DM 小节）。数据集 500 账号 / 500 帖 / 每帖 3 评论。
- 证据：`evidence/write-batch-20261205/single-iface-300/`（9 份 load-report / stats / counters / sampler / out）。

### 帖子（100% post publish，202 ACCEPTED）

| 轮次 | 实际 rps | P50 (ms) | P99 (ms) | P999 (ms) | Max (ms) | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 299.97 | 8.64 | 31.97 | 168.81 | 208.32 | 0 |
| 2 | 299.96 | 9.12 | 37.53 | 211.14 | 253.97 | 0 |
| 3 | 298.23 | 59.93 | 400.15 | 453.92 | 482.69 | 18,136 × HTTP 429 |
| **前三轮平均** | **299.39** | **25.90** | **156.55** | **277.96** | **314.99** | — |
| 4（追加） | 299.97 | 10.61 | 26.80 | 74.86 | 103.86 | 0 |
| 5（追加） | 275.18 | 15.89 | 2,177.05 | 2,235.29 | 2,270.63 | 7,493 × HTTP 429 |

- 第 1/2 轮 PASS（P99 31.97 / 37.53ms，0 错误）；第 3 轮 FAIL：18,136/18,392 请求 429，仅 256 条受理。
- 根因：`postLiveBudget` 每账号未发布（ACCEPTED/FAILED）帖子达到 128 即 429（RetryAfter 60）。带载发布仍被饥饿：r1/r2 每轮发布仅 +2 / +21 条，`max accepted posts/account` 57 → 113 → 128。属既有发布吞吐限制，不是批量写提交延迟回退。
- 追加复测（2026-12-06 11:52–11:55，起测前积压已排空至 17,015 ≈34/账号）：第 4 轮 299.97 rps、P99 26.80ms、0 错误，结束时 91/账号；第 5 轮起于 90/账号，7,493/17,027（44.01%）429、实际 275.18 rps、P99 2,177.05ms，结束时 63,978（=128/账号）。两轮内发布仅 +4 / +28 条，连续第二轮即耗尽剩余配额；成功请求 P50 仍为 15.89ms。
- 佐证：后续评论/DM 阶段无帖子写入，发布积压由 63,968 降至 38,362（`max accepted/account` 128 → 78），追加复测前进一步排至 17,015，说明 429 为暂时性积压上限。
- 结论：单接口持续 300 rps 受每账号未发布上限约束：5 轮中 3 轮 PASS，第 3、5 轮在积压接近 128/账号时 429；通过轮次的写路径 P99 为 26.80–37.53ms。
- 证据：`evidence/write-batch-20261205/single-iface-300/rerun-post/`（报告、sampler、计数器、版本信息）。

### 评论（100% comment publish，202 ACCEPTED）

| 轮次 | 实际 rps | P50 (ms) | P99 (ms) | P999 (ms) | Max (ms) | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 211.98 | 1340.80 | 3185.84 | 3237.12 | 3295.89 | 0 |
| 2 | 235.39 | 1958.40 | 3036.15 | 3099.23 | 3251.16 | 0 |
| 3 | 223.57 | 2103.08 | 2939.37 | 3005.41 | 3239.64 | 0 |
| **平均** | **223.65** | **1800.76** | **3053.79** | **3113.92** | **3262.23** | **0** |

- FAIL：吞吐仅 212–235 rps（目标的 71–78%），P99 2.94–3.19s（目标的约 30 倍）；0 错误/429/409，是延迟而非拒绝。
- 资源：PG CPU 峰值 1,592–1,663%（约 14–16 核，整机 24 核）、db_active 32–33 且其中 3–22 个处于等待、未授予锁 ≤3、app CPU 73–86%。不是 429/409 拒绝或应用侧锁竞争；瓶颈在评论路径的 PG 侧开销与等待（accept+发布均消耗 PG），24 核仍有名义余量，说明不是单纯核数不足。
- 积压：`c_comments.attempts` ACCEPTED 结束值 0 → 12,106 → 25,654 → 38,405，三轮持续增长；停载后自然排空至 0。
- 判定：100% 评论在 300/s 时 accept+发布链路把 PG 推到 14–16 核并持续排队，固定速率下客户端等待使实际完成率降到约 224 rps；单接口评论 300 rps 在本环境不达标。混合档 300 rps（评论约占 87/s）不受影响。
- 补充：若吞吐真能维持 300/s 而发布仍滞后，每账号 live 任务 128 的上限（409 `TASK_LIMIT_REACHED`）也会在约 3.5 分钟后开始触发；本轮因实际受理仅约 224/s，结束积压约 77/账号，未触发该上限。

### DM（100% dm send，200 同步回执）

| 轮次 | 实际 rps | P50 (ms) | P99 (ms) | P999 (ms) | Max (ms) | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 299.99 | 5.53 | 12.33 | 45.79 | 53.86 | 0 |
| 2 | 299.98 | 5.66 | 20.46 | 112.47 | 172.36 | 0 |
| 3 | 299.99 | 5.00 | 11.23 | 43.55 | 56.51 | 0 |
| **平均** | **299.99** | **5.40** | **14.67** | **67.27** | **94.24** | **0** |

- PASS：吞吐 299.98–299.99 rps、P99 11.23–20.46ms（平均 14.67ms）、0 错误；每轮 18,499 条 command 全部 `SENT`，无 FAILED / `PENDING_LIMIT` 回执。
- 第 2 轮 P999 112.47ms / Max 172.36ms 为单次尾延迟尖峰，P99 仍 20.46ms；另两轮 P999 ≤45.79ms。
- 资源：PG CPU 89–121%、db_active 4–8；gate 行 UPDATE 约 19–23 次/s（DM 写持有 gate 行 SH 仅约 5ms，存在零持有者空窗，刷新按 20ms 窗口正常推进，与 300 rps 下约 1.5 个并发持有者的估算一致）。
- 数据前提：历史 250 个会话每会话已有 4,096 条未确认消息，会触发 `PENDING_LIMIT`。未删改历史数据，改用 `-dm-shift=250` 新建 250 个跨半区会话（i ↔ i+250）用于本轮；结束后新会话每会话未确认 340–345 条、发送方未确认最大 2,303 条（含历史），均低于 4,096。

### 单接口汇总

| 接口 | 实际 rps（3 轮） | P99（3 轮） | 结论 |
| --- | --- | --- | --- |
| post | 275.18–299.97 | 通过轮 26.80–37.53ms；429 轮 2,177.05ms | 3/5 轮 PASS；第 3、5 轮 429（每账号 128 未发布上限）→ 单接口持续 300 FAIL |
| comment | 211.98–235.39 | 2,939–3,186ms | FAIL（吞吐 71–78%，P99 约 30 倍） |
| DM | 299.98–299.99 | 11.23–20.46ms | PASS |

- 总体结论：现有实现在“混合 300 rps”下达标；拆成单接口 300 rps 时仅 DM 稳定达标。评论受其 PG 侧开销/等待限制，帖子受发布吞吐与每账号未发布上限限制；两者均非批量写提交路径的延迟回退（post r1/r2 与 DM 的 P99 均 ≤37.53ms）。

### 评论轮次根因（2026-12-06 诊断，未改代码）

结论：上限来自每次评论 accept 执行的 `owner live task` 计数查询对 `c_comments.attempts` 的全表扫描。它把 PG 推到约 16/24 核并制造读放大，使单次 accept 占用连接约 110ms；24 个池连接对应约 220/s 容量，500 个并发客户端在该上限前排队，形成 P50 约 2s、P99 约 3s。不是 429/锁拒绝，也不是 `d7974cc` 引入。

- 查询：`community_comments.go:413-417`（`tasks JOIN attempts` + `x.version=(SELECT max(version)…)`），仅 `Create` 操作执行；`git blame` 指向 `24c52413`（2026-12-01），早于本任务提交。
- `EXPLAIN (ANALYZE, BUFFERS)`：`attempts` 走 Parallel Seq Scan，603k 行、过滤 `state IN ('ACCEPTED','FAILED')`，单次 15–25ms、8.7k 磁盘页（约 70MB）；负载下原始采样 50–170ms。`attempts` 堆 78MB、总 166MB，大于 `shared_buffers=128MB`。
- 短诊断（300 rps offered、500 VU、10s 预热 + 40s 测量、采样 58s）：实现 219.93 rps、P50 2,196.23ms、P99 2,673.09ms；`attempts` seq_scan +19,819、idx_scan +14.4M、insert +11,912（含发布）；917 条活跃查询采样中 804 条是该计数查询。
- 容量账：24 连接 ÷ 约 110ms/请求 ≈ 218/s，与三轮 212–235 rps 吻合；500 VU ÷ 220/s ≈ 2.3s 周转，与 P50 1.34–2.10s、P99 约 3s 一致。PG CPU 1,592–1,663%（14–16 核）说明是吞吐饱和，不是核数余量。
- 次要因素：gate 行刷新在持有 `FOR UPDATE` 时以 `synchronous_commit=on` 提交，58s 内 gate 行 UPDATE +12；等待采样 WALSync 48.4%、Lock:transactionid 52.7%（1–2 个等待者）、IO:DataFileRead 15–19%、BufferMapping 11.8%，共享 gate 查询 70/82 条采样 ≥1s。全表扫描的 IO/buffer 争用放大这些尾等待，但 gate 查询在活跃采样中约 0.9 条/次，池未被整体卡死，主约束仍是计数查询的连接占用。
- 发布：ACCEPTED 每轮净增约 12–13k（0→38,405），发布轮询的 `ORDER BY (x.image IS NULL OR EXISTS…)` 用不上 `comment_pending` 部分索引，加重 WAL/IO；混合 300 rps 下评论仅约 87/s（约为上限的 40%），故达标。
- 可行修复：① 维护每账号 live 可见任务计数（schema 变更，O(1)）——2026-12-06 已获用户批准并实施，见“评论单接口修复”；② live 任务覆盖/部分索引 + 按 task 的 latest-version 探测（单独改写仍需扫每账号约 1,426 条历史 task，实测 25ms，不够，未采用）；③ 将 `shared_buffers` 提到大于 `attempts` 工作集以减少读放大（环境调参，未采用）。
- 证据：诊断脚本与输出在 `E:\speechful-loadtest`（`diag-comment.sh`、`diag-comment/`、`explain-live*.sql`），未复制进任务证据目录。

## 评论单接口修复：维护式 live 计数（2026-12-06）

- 授权：用户 annotation「按你的来把修复后再跑两轮」批准推荐方案①（新增每账号 live 计数、O(1) 读取）并复测 2 轮；该授权明确覆盖计数表的 schema 变更，仍不含 Push/PR/合并/发布。
- 实现（`58eb356`）：
  - migration 0060 新增 `c_comments.owner_live_counts(owner_account_id PK, live_count int CHECK>=0)`；`SECURITY DEFINER SET search_path=pg_catalog` 单函数 + 两个触发器维护 live 定义（`owner_visible` 且最新 attempt 版本为 `ACCEPTED`/`FAILED`）。迁移按该定义回填。
  - 运行时仅授予 SELECT；启动校验新增表、两个触发器与最小权限断言；accept 路径以 `COALESCE(live_count,0)` 替代原对 603k 行 `attempts` 的扫描，128/账号上限与 `TASK_LIMIT_REACHED → PERMISSION_DENIED` 回执词表不变。
  - 锁序：accept 先锁 `c_auth.accounts` 再写 attempt 计数行；发布侧按账号 UUID 排序持 `FOR NO KEY UPDATE`，同账号 accept/发布串行，无计数行死锁环。
  - 测试（全部 PASS）：`TestCommentLiveCountMaintenancePostgres`（0→2、FAILED 重试不重复计数、发布 −2、放弃 −1、上限拒绝、回落再受理）；完整评论/帖子 schema 隔离套件（authprivacy 57.2s + authprivacyhttp 9.4s）；DM、收件箱、身份头像、feed、推荐 goose 与 runtime closure。
- 迁移 Up SQL sha256 `7f84ea0a…`（3,695 B）；Down 有意禁止（需前向修复）。
- 开发库应用：只应用 0060 对象，0055–0059 保持未应用以固定 0054 基线。首次把账本写成 60 触发启动 `database_schema`——推荐 schema 校验要求“已应用版本 ≥56 必须存在 `c_recommendation`”；撤销该账本行（对象保留）后 `CheckDatabase` 全项通过。该库为一次性压测库；全量重建须从 0054 正常执行 goose。
- 部署：`community.live-count-0060` sha256 `97f2d619…`（23,154,085 B），`https://127.0.0.1:8443/health/ready` = 200。

### 修复后评论单接口 300 rps × 2

- 条件：100% comment publish、500 并发、30s 预热 + 60s 测量、配置 `d483a9a5…`、harness `f18b6115…`；两轮衔接，未重启服务。

| 轮次 | 实际 rps | P50 (ms) | P99 (ms) | P999 (ms) | Max (ms) | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 299.81 | 6.75 | 84.31 | 163.38 | 203.07 | 0 |
| 2 | 299.85 | 6.41 | 50.67 | 160.84 | 198.38 | 0 |

- PASS：两轮吞吐 299.81/299.85 rps、P99 84.31/50.67ms、0 错误（全部 202）；对比修复前 211.98–235.39 rps、P99 2,939–3,186ms。
- 积压与计数：每轮结束 `c_comments.attempts` ACCEPTED=0；`owner_live_counts` 500 行、0 删除、111,786 次 UPDATE，`max/sum live_count=0`，与 canonical 查询零偏差（0|0）。
- 资源（sampler 峰值）：PG CPU r1 963.7% / r2 166.0%（修复前 1,592–1,663%）、db_active 21/5、未授予锁 2/1、app CPU 100%/92%。
- 评论 accept→publish（异步提示）P99 998.39 / 137.19ms、Max 1,034.12 / 234.62ms。
- 证据：`evidence/write-batch-20261205/single-iface-300-livecount/`（version-info、2×load-report/stats/counters/sampler/out）。

## 评论单接口 P99 ≤50ms 优化：post 发布成功后的冗余 Abort（2026-12-06）

- 授权：用户 2026-12-06 将评论单接口 300 rps 目标收紧为 P99 ≤50ms；在根因分析后以「按照计划优化」「继续呀」批准本修复与复测。范围仅开发机实现、测试、部署与压测，不含 Push/PR/合并/正式部署。
- 根因（已确认）：`publishPostCandidate`（`community_posts_lifecycle.go`）在 `commitContentWrite` 成功提交后仍执行 `defer c.gate.Abort`。`Abort` 会新开事务、对全局 Gate 行 `FOR UPDATE`、取 anchor 独占 flock 后提交。上一轮 r1/r2 期间约 1 万条 ACCEPTED 帖子积压排空，每个候选（含图片未就绪的 no-op）都多一次排他 Gate 事务；该事务通常不 UPDATE gate 行，因此两轮 `gate_upd` 仅 +48/+42，未暴露在计数器里，但会排在大量 `FOR SHARE` 提交者后面并反过来阻塞后续共享提交者。评论发布批次已有 `finished` 保护（`community_comments_worker.go`），post 路径漏掉了同一写法。
- 实现（`984372b`）：`publishPostCandidate` 引入 `finished`，仅 `!finished` 时 Abort；`commitContentWrite` 返回 nil 后置 `finished=true`；`errPostProtocolIntegrity` 的显式 Abort + freeze 与其他错误路径行为不变。`CleanupPostPayloads` 的同类无条件 Abort 未改动，记录为后续项。
- 回归测试：新增 `TestPostPublicationSuccessDoesNotAbortGatePostgres`（`community_posts_test.go`），以 `postSessionCommitGate` 委托真实 Gate 并计数。未修复代码下 FAIL：`successful publication opened 1 gate aborts`；修复后 PASS（`aborts == 0`）。
- 相邻回归（隔离 fixture，`run-comment-text-isolated.sh`）：13/13 PASS（新增测试 + post 原子受理 + post Gate freeze/stale session + 5×WriteGroup + 5×ReadGroup），`ok … 36.120s`；证据 `test-post-abort.txt`。
- 构建/部署（仅开发机）：`community.post-abort` sha256 `c561cf48…`（23,155,352 B）；配置 `d483a9a5…`、harness `f18b6115…` 不变；readiness 200；goose 账本保持 54（0054），未改 schema。
- 测前归一：posts/comments ACCEPTED=0；`owner_live_counts` 500 行、max/sum=0、canonical drift 0|0；以 owner 角色手动 ANALYZE 6 张热表（20:14:33），`n_mod_since_analyze` 清零。
- 条件：100% comment publish、500 并发、30s 预热 + 60s 测量；两轮衔接，未重启服务。

| 轮次 | 实际 rps | P50 (ms) | P90 (ms) | P95 (ms) | P99 (ms) | P999 (ms) | Max (ms) | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | 299.98 | 6.26 | 8.24 | 9.29 | 32.54 | 176.73 | 237.45 | 0 |
| 2 | 299.99 | 6.37 | 8.47 | 9.62 | 33.40 | 169.20 | 203.59 | 0 |
| 目标 | ≥299.5 | — | — | — | ≤50 | — | — | 0 |

- PASS：两轮 rps 299.98/299.99、错误 0（全部 202）、P99 32.54/33.40ms，均 ≤50ms；轮末 posts/comments ACCEPTED=0，live 计数 max/sum=0 且 drift 0|0。
- r2 测量窗口（20:16:43–20:17:44）内 `c_comments.attempts` 仍发生一次 autoanalyze（20:16:56），P99 仍为 33.40ms；`owner_live_counts` 的 autoanalyze（20:17:58）在测量结束后。
- 计数器：gate 行 UPDATE r1 +24 / r2 +15（修复前同参数 +48/+42）；posts PUBLISHED 全程 +0，comments PUBLISHED 每轮 +27,996（= 9,497 预热 + 18,499 测量；r2 为 9,499 + 18,497）。
- 资源（sampler 峰值）：app CPU 78%/70%、PG CPU 343%/149%、db_active 13/5、active_waiters 9/3、未授予锁 1/1。
- 残余尾部：P999 169–177ms、Max 204–237ms；与修复前两轮（P999 163/161ms、Max 203/198ms）同量级，P99 已由 84.31/50.67ms 降至 32.54/33.40ms。
- 边界说明：稳态 comment-only 不产生 post 候选，本轮两轮不会触发被修路径；被修路径由回归测试覆盖，两轮验证的是稳态 P99 目标。`CleanupPostPayloads` 的同类 Abort 未在本次授权范围。
- 证据：`evidence/write-batch-20261205/single-iface-300-tailfix/`（version-info、2×load-report/stats/counters/sampler/out、test-post-abort.txt、postcheck.txt）。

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

## 读 1000 rps + 写 300 rps 组合观测（2026-12-06）

判定：**观测任务，不新增验收门**。稳态轮（r2/r3）读 998.47 / 998.13 rps、写 299.70 / 299.66 rps，合计约 1,298 rps 可达；但读 P99 129–654ms（对照读单测 ≤20ms）与读 429（约 0.3%）不满足既有读目标，写尾延迟 r2 48–70ms 基本达标、r3 post 109.25ms 略超 100ms；r1 为冷启动瞬态（读仅 820.58 rps、10 个 503、P99 5,139ms）。

- 指令与口径：用户要求“读接口 1000rps 写接口 300rps 将读接口和写接口一起测，观察性能”。未补充选择时采用此前混合写验收的同口径：写混合 post 14% / comment 29% / DM 57%，读混合 post detail 50% / comment list 50%，500 帖 × 3 评论 × 250 会话，读 1000 VU、写 500 VU，每轮 30s 预热 + 60s 测量；计划 2 轮，为确认稳态追加第 3 轮。三轮衔接，不重启应用。
- 被测版本：`984372b`（含评论 live 计数 0060 对象与 post 发布冗余 Abort 修复）部署二进制 `community.post-abort` sha256 `c561cf48…`；配置 `material/c.read-opt-20261205.json` sha256 `d483a9a5…`（`databasePoolMaxConns=24`、worker 4）；harness `loadtest` `688b96bb…`、`loadtest.single` `f18b6115…`、`main.go` `a876c830…`；WSL2 Ubuntu-24.04 + PostgreSQL 16.15，应用 `127.0.0.1:8443`。
- 命令：读 `./loadtest -mode=load -ops=reads -target-rps=1000 -concurrency=1000 -warmup=30 -duration=60 -detail-share=50`；写 `./loadtest.single -mode=load -ops=writes -target-rps=300 -concurrency=500 -warmup=30 -duration=60`，两个进程同时启动。

### 数据集归一与 DM 重置

- 前序写矩阵的合成数据让 250 个会话全部停在应用上限：每 sender `outstanding >= 4096`、每会话 `pending >= 4096`（`community_direct_messages.go`），实测 1,109,732 条未确认消息、每会话恰 4,096 条，`seed-dm` 与 DM 写全部返回 `PENDING_LIMIT`，dataset 会话数为 0。
- 原地确认过慢（逐行 revision 触发器，>4 分钟未完成），改为对一次性压测库的合成 DM 数据 `TRUNCATE c_dm.messages, c_dm.media, c_dm.controls`（media/controls 有外键引用 messages），再 `VACUUM (ANALYZE)`、`seed-dm` 250/250。该操作只清理本任务压测生成的开发库数据；应用代码未修改，上限行为符合设计。
- 起测前 posts/comment ACCEPTED 均为 0，live 计数 drift 0|0；数据集 500 用户 / 500 帖 / 1,500 评论 / 250 会话；热表手动 ANALYZE，测量窗口内无 autoanalyze。

### 读接口结果

| 轮次 | 实际 rps | 详情 P50 | 详情 P99 | 详情 P999 | 详情 Max | 评论 P50 | 评论 P99 | 评论 P999 | 评论 Max | 错误（码） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| 1 | 820.58 | 2.32 | 5,135.71 | 5,641.07 | 10,001.46 | 6.42 | 5,139.42 | 5,628.94 | 7,849.69 | 10（503） |
| 2 | 998.47 | 1.98 | 129.22 | 1,225.79 | 4,477.79 | 5.74 | 131.82 | 1,054.78 | 3,888.32 | 183（429） |
| 3 | 998.13 | 2.39 | 650.18 | 2,760.24 | 6,154.21 | 8.02 | 653.62 | 2,851.53 | 5,501.81 | 197（429×190，503×7） |

- 参考线（读单测 800 rps）：详情 P99 4.33 / 4.76ms、评论 11.40 / 12.15ms，0 错误。组合载下 P99 放大 10–50 倍。
- r1 在预热段即出现排队（预热 P50 209ms、P99 9.8s），测量段 P90 约 975ms；r2 预热正常（P50 5.6ms），r3 测量段 P95 已达 480ms、P99 650ms。
- 429 为共享限流规则 `RATE_LIMITED`（约 3 次/s），503 为共享限流容量路径 `SHARED_RATE_UNAVAILABLE`（r1 10 次、r3 7 次）；跑后 `c_rate_limit.admissions` 为空，无泄漏。

### 写接口结果

| 轮次 | 实际 rps | post P50 | post P99 | post Max | comment P50 | comment P99 | comment Max | DM P50 | DM P99 | DM Max | 错误（码） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| 1 | 296.61 | 23.22 | 598.33 | 2,978.22 | 32.67 | 654.35 | 8,152.70 | 8.79 | 580.09 | 10,046.78 | 2（DM 503） |
| 2 | 299.70 | 20.61 | 70.21 | 2,188.55 | 10.14 | 60.66 | 2,657.08 | 6.50 | 48.43 | 3,627.76 | 0 |
| 3 | 299.66 | 28.64 | 109.25 | 3,114.73 | 12.47 | 89.48 | 4,363.55 | 7.84 | 89.86 | 6,166.63 | 1（DM 503） |

- 写单测参考（300 rps 三轮平均）：P99 post 61.82 / comment 84.19 / DM 61.29ms，0 错误。r2 与参考同级；r3 三条均抬升约 30–45ms，post 109.25ms 略超 100ms；r1 尾延迟与读同时恶化。

### 积压、发布与资源

| 轮次 | gate_upd Δ | ACCEPTED 变化 | post PUBLISHED Δ | comment 结束积压 | comment PUBLISHED Δ | DM 新增 | 读错误率 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 1 | +181 | 0→3,840 | +48 | 621 | +7,448 | +15,837 | 0.02% |
| 2 | +120 | 3,840→7,648 | +112 | 0 | +8,692 | +15,947 | 0.30% |
| 3 | +185 | 6,576→10,407 | +89 | 0 | +8,114 | +15,957 | 0.32% |

- 帖子发布在持续组合载下仍停摆：按受理约 62 条/s 增长，发布仅 0.8–1.8 条/s；停止负载后按约 7 条/s 回落（22:04 10,407 → 22:09 8,208）。与“带载发布观测”一致，属既有独占 Gate 发布容量限制。
- 评论发布保持追平（轮末 0）；DM 约 260 条/s，符合 57% 份额。live 计数 drift 0|0。
- sampler 峰值（4s 采样）：r1 app CPU 245% / PG CPU 860.5% / DB active 31 / 连接 34 / 活动等待者 24 / 未授予锁 21；r2 383% / 661% / 25 / 29 / 24 / 20；r3 265% / 546.6% / 25 / 28 / 21 / 20。连接峰值超过应用池 24，含 4 个 worker 与采样会话。

### 解读

- 读尾延迟的机制与“检查点推进速率与偏差”一致：内容写在 gate 行上持 `FOR SHARE` 直到业务事务提交（finalize 含会话续期、DM 计数等，约 30ms），读路径同样在事务内对 gate 行取 `FOR SHARE`（`preparedGateLock.queue`），而 1s 一次的读 leader 会升级为 `FOR UPDATE`。300 写/s 时约 9 个并发 SH 持有者，leader 的排他请求长期排队，后续读 SH 请求又排在未授予的排他锁之后（PostgreSQL 锁队列公平），形成队头阻塞；sampler 中 20–21 个未授予锁、20–24 个等待者与此吻合。读单测无内容写，故 P99 仅 4–12ms。
- 吞吐层面，目标 1000/300 在稳态可达（998.1+299.7）；但读 P99 ≤20ms 的既有目标在同时 300 写/s 下不成立，且 r3 比 r2 更差（429 略增、P95/P99 抬高），说明当前“读放大 + 写”组合已接近该开发机的门控行容量边界。
- 若要同时满足读尾延迟与写吞吐，需要缩短写事务对 gate 行的 SH 持锁（把 finalize 移出临界区）或拆分 checkpoint 行/表（schema 变更）；两者均未获授权，本次仅记录。
- 2026-12-07 已按用户指令实施读 leader 有界等待并复测（见下节）：多秒队头阻塞已消除，稳态读 P99 降至 24.18–64.81ms；本节数字保留为优化前基线。
- 限制：单台 WSL2 开发机；观测性结果，不作为产品 CI 或验收门；二进制含未合并的 0060 对象与 `984372b`；数据集为合成开发数据。
- 证据：`evidence/write-batch-20261205/combined-read1000-write300/`（三轮 read/write 报告与原始输出、sampler、counters、postcheck、version-info、seed-dm、final-state）。

## 读 1000 + 写 300 组合优化：prepared 读 leader 有界等待（2026-12-07）

判定：**优化后复测，不新增验收门**。组合观测暴露的读尾延迟由 elected 读 leader 的 gate `FOR UPDATE` 在 prepared 批次中排在会话行锁之后、被持续 `FOR SHARE` 饿死至 5s `lock_timeout` 驱动。修复后在恢复的数据集上复测：读 P99 降至 24.18–64.81ms（详情 13.79–50.11ms）、Max 123.62–174.23ms；写 299.63–299.98 rps、0 错误，P99 post 71.22–91.77ms、DM 40.22–60.20ms、comment 46.39–150.58ms（仅 clean-r7 超 100ms）。同二进制、同数据集的 1000 rps 只读对照为评论 P99 10.10ms、详情 4.12ms，说明组合载下读 ≤20ms 仍未达成的残余来自读写共享 Gate/提交排队，而非读路径本身；读单测 800 rps 的结论不受影响。

- 授权：用户 2026-12-07 要求“给出优化方案并执行”。本次只改 `services/api` 的 Gate 读 leader 等待上界、prepared 批次的排队方式和 feed 组的条件扫描；无 schema、无协议、无认证/授权语义变更；组合复测仍为观测性，不新增或调整验收门。
- 根因（实测）：prepared 读在 `lockPreparedPostSessionWithGate` 中把 gate 行锁作为批次最后一条 SQL：follower 为 `FOR SHARE`，elected leader 为 `FOR UPDATE`。leader 此时已持 account/restriction/session 行 `FOR UPDATE`；300 写/s 下 gate 行持续有内容写共享持有者，PostgreSQL 行锁允许新 `FOR SHARE` 与等待中的 `FOR UPDATE` 共存（公平排队），leader 可一直等到事务级 `lock_timeout=5s`，期间会话行被钉住，同账号后续请求全部排队。组合观测采样中的 20–24 个等待者与未授予锁、以及候选修复前诊断轮（`community.read-nowait`，23:19）`gate_session_batch` Max 6,006.14ms、total P99 913.15ms 与此一致。feed 组另有一处：leader 不再排队后仍无条件 `scan` 一个未排队的批次结果。

### 改动

- `authorization_gate.go`：新增 `authorizationReadLeaderLockTimeout=5ms` 与 `commitAuthorizedReadLeader`。leader 在 `SAVEPOINT gate_read_leader` 内 `SET LOCAL lock_timeout='5ms'` 后执行 `readGateRow`（`FOR UPDATE`）；55P03 时 `ROLLBACK TO SAVEPOINT`、恢复事务级 5s，返回 `leader=false`，调用方在同一事务改为 `readGateRowShared` + `commitAuthorizedReadFollower`。非锁定类错误仍按 `ErrAuthorizationUnavailable` fail-closed；释放后下一窗口的 leader 可正常推进 checkpoint。
- `community_prepared_batch.go`：`preparedGateLock.queue` 只对 follower 排队 `FOR SHARE` 并返回是否实际排队；leader 不在会话批次中排队（避免在已持会话行时再等 gate 行），改在 `commit` 末尾走有界 leader 尝试；`queued` 标志保证只 scan 实际排队的行。
- `community_feed_final_group.go`：仅当 `gate.queue` 返回 true 时才 `scan` 该批次结果。
- 回归测试：新增 `TestGateReadLeaderBusyFallsBackToFollowerPostgres`（外部 `FOR SHARE` 持行时 leader 不写 anchor、不推进 checkpoint，1s 内返回；释放后下一 leader 正常推进）与 `TestPreparedReadLeaderBusyFallsBackWithoutPinningSessionRowsPostgres`（忙时 prepared leader 不排队、不钉住会话行、不写 anchor；时钟推进 2s 后 leader 成功）。命令：`run-gate-prepared-tests.sh`（覆盖上述两个 + Gate 读组/写组 + comment 读组），13/13 PASS，`ok … 37.762s`；证据 `gate-tests-batchfix.out`。

### 构建与部署（仅开发机）

- 源码 `eff2263`；`cd services/api && go build -trimpath -o community.read-batchfix ./cmd/api` 产出 sha256 `f9dccf1d1f0cd08e0190d274b121db5584af978a94222de67f5e2ee9f38ccc74`，从提交后的工作树重建哈希一致；复测期间进程 pid 22460（r7/r8）、30739（timing-clean），只读对照及最终常配 pid 1159，readiness 200；配置 `material/c.read-opt-20261205.json` sha256 `d483a9a55e11e5f2f057182e66ebff7d42416f2e92d4611112e99645cbf038c0`；goose 最大已应用版本 54。
- 测量 harness `loadtest` `688b96bb…`、`loadtest.single` `f18b6115…`、`main.go` `a876c830…`；WSL2 Ubuntu-24.04、PostgreSQL 16.15、应用 `127.0.0.1:8443`。

### 数据集恢复与有效轮次

- 连续组合轮会累积读证据行与发布积压：本轮前 `c_comments.snapshots` 约 228k、`read_*_versions` 385k–1.2M、`c_posts.publication_attempts` ACCEPTED 约 16k；worker 发布事务与读路径的会话/Gate 等待叠加，出现 `locks_wait` 20+、读 admission 长时间等待，`clean-r5/r6` 因此无效并弃用。
- 恢复协议（仅一次性压测库）：临时排空配置 `workerBatch=96`、`workerIntervalSeconds=1`（配置校验上限 100；128 会导致应用启动失败）把 ACCEPTED 从 15,282 排到 0（约 5.5 分钟，~96/s）；`seed-posts`/`seed-comments` 重建 500 帖 × 3 评论；`TRUNCATE c_dm.messages/media/controls` 后 `seed-dm` 250 会话；`TRUNCATE c_comments.snapshots`；对 attempts/tasks/owner_live_counts/publication_attempts/publication_tasks/authorization_gate 手动 `ANALYZE`；恢复常配后开测。
- 有效轮次：`clean-r7`、`clean-r8`（常配）与 `timing-clean`（仅打开 `comments.observeReadTimings` 采集阶段，实际部署配置为 `c.read-timing.json` sha256 `84490154c1ff492e394c7bf4619e4c6f078b509dba2d33cfd81e1c29f090b0e3`；轮次脚本的 `version-info` 沿用了常配路径，特此记录）。轮间不重启应用；r7/r8 每轮前清 `snapshots`。

### 读接口结果（组合载，1000 rps）

| 轮次 | 实际 rps | 详情 P50 | 详情 P99 | 详情 Max | 评论 P50 | 评论 P99 | 评论 Max | 错误（码） |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| clean-r7 | 999.43 | 2.26 | 50.11 | 174.23 | 6.30 | 64.81 | 170.01 | 146（429×146） |
| clean-r8 | 999.88 | 2.21 | 39.31 | 141.48 | 6.74 | 53.34 | 123.62 | 219（429×219） |
| timing-clean | 999.88 | 2.29 | 13.79 | 150.76 | 7.53 | 24.18 | 158.40 | 119（429×119） |

- 优化前同口径稳态（r2/r3）：详情 P99 129.22/650.18ms、评论 131.82/653.62ms、Max 3.9–6.2s，见上一节。三轮读错误率 0.20–0.36%，全部为共享限流的 429，无 5xx。
- 只读对照（同二进制、常配、干净数据集、1000 rps，非验收门）：999.95 rps；评论 P50/P99/P999/Max 4.49/10.10/20.94/57.47ms，详情 1.39/4.12/10.27/47.03ms；429×124（0.20%），无 5xx。对照说明组合载下的读尾部放大来自 300 写/s 的 Gate/提交竞争。

### 写接口结果（组合载，300 rps）

| 轮次 | 实际 rps | post P50 | post P99 | post Max | comment P50 | comment P99 | comment Max | DM P50 | DM P99 | DM Max | 错误 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | --- |
| clean-r7 | 299.63 | 22.31 | 84.54 | 169.17 | 19.33 | 150.58 | 218.44 | 7.35 | 49.34 | 213.27 | 0 |
| clean-r8 | 299.98 | 24.99 | 91.77 | 161.84 | 12.08 | 65.87 | 149.04 | 7.13 | 60.20 | 172.32 | 0 |
| timing-clean | 299.96 | 29.84 | 71.22 | 181.76 | 12.54 | 46.39 | 171.04 | 7.47 | 40.22 | 184.79 | 0 |

- 写吞吐稳定在目标值，0 错误；除 clean-r7 的 comment P99 150.58ms 外均在 100ms 内。clean-r7 同轮 comment Max 218.44ms，r8/timing 回到 65.87/46.39ms，按轮次方差记录，不挑选轮次。

### 阶段耗时（timing-clean，45,998 条评论读请求）

| 阶段 | P50 | P99 | Max |
| --- | ---: | ---: | ---: |
| total | 6.98 | 28.95 | 158.17 |
| gate_hold | 6.01 | 15.19 | 153.84 |
| gate_commit_authorized | 5.80 | 14.92 | 153.67 |
| business_action | 5.24 | 13.19 | 151.82 |
| gate_session_batch | 0.24 | 1.95 | 43.65 |
| gate_row_lock | 0.14 | 0.52 | 10.44 |
| ordered_ids | 1.44 | 4.08 | 140.03 |
| list_read_admission | 0.00 | 0.01 | 115.67 |
| sql_commit | 0.16 | 0.69 | 11.66 |

- 阶段分布表明读时间主要花在请求事务内的 `gate_hold`/`gate_commit_authorized`/`business_action`，而不是等待 leader 取行；`gate_read_leader_attempt` 53–58 次/轮（约 1 次/s 的选举窗口），`gate_read_leader_failure` 同次数且未出现 `gate_read_leader_success`，说明该窗口内 leader 均未推进 checkpoint：共享持有者挡住时 5ms 内退化为 follower，checkpoint 由写组刷新机会式推进，这是有界等待的取舍。
- 对照 `timing-batchfix`（同一二进制，恢复前脏环境）：total P99 148.44ms、admission P99 102.86ms、`gate_session_batch` Max 232.46ms；恢复后 total P99 28.95ms、admission P99 0.01ms、`gate_session_batch` Max 43.65ms。对照候选修复前诊断轮（`community.read-nowait`）：total P99 913.15ms、admission P99 707.46ms、`gate_session_batch` Max 6,006.14ms。残留尾部主要随环境/队列变化，而非 leader 排队本身。

### 解读与残余

- 修复移除了多秒 convoy：修复前稳态读 P99 129–654ms、Max 3.9–6.2s；修复后三轮读 P99 24.18–64.81ms、Max 123.62–174.23ms。`gate_session_batch` 从候选修复前诊断轮最大 6,006.14ms 降到 232.46ms（脏环境）/43.65ms（干净环境）。
- 读 P99 ≤20ms 在同时 300 写/s 下仍未达成：最干净的一轮仍有 P99 24.18ms；读与写提交共享 gate 行 `FOR SHARE`，读请求总 P99 28.95ms，其中 `gate_hold` P99 15.19ms、`business_action` P99 13.19ms 已占主要部分。另有约 0.2–0.4% 的 admission 429（`listReadAdmissionLimit=32`），不计入 P99 但说明容量已满。只读 1000 rps 对照的评论 P99 10.10ms、详情 4.12ms，确认读路径本身仍在 ≤20ms 内；读单测 800 rps 的目标不在此组合载范围内。
- 写目标：post/DM 三轮均 ≤100ms；comment 仅 clean-r7 150.58ms 超线，r8/timing 为 65.87/46.39ms。组合载下写尾部仍受读事务队列影响，按观测记录。
- 限制：单台 WSL2 开发机、合成数据、二进制含未合并的 0060 对象；组合测试为观测性，不作为产品 CI 或验收门。若要组合载下读 P99 也稳定 ≤20ms，需缩短写 finalize 对 Gate 行的共享持锁、减少读路径的 gate 行往返或拆分 checkpoint；均超出本次授权，未实施。
- 证据：`evidence/write-batch-20261205/combined-read1000-write300-batchfix/`（clean-r7/r8/timing-clean 与 `readonly-clean` 的 read/write 报告与原始输出、sampler、counters、version-info、`timing-summary-*.txt`、`gate-tests-batchfix.out`、`final-state.txt`；45MB 原始逐请求 timing 行未入库，仅保留阶段分位汇总）。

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

## DM 并发测试 40P01 死锁修复（2026-12-07）

- 现象：`aac23b1` 的 `reliable-chat-sql` 在 `TestDMGovernanceBlocksCrossMaskAndPendingPostgres` 失败，错误 `op2: authorization safety gate unavailable`；本地同测试复现率约 2/6～2/12 轮。
- 诊断（临时 DBGX 栈，已全部移除）：失败发生在 `withPostSessionAtPreparedMode` 的发送账号行 `SELECT … FOR UPDATE`，PostgreSQL 报 `deadlock detected (SQLSTATE 40P01)`。该分支把错误统一映射为 `ErrAuthorizationUnavailable` 并丢弃 SQLSTATE，而 `SendDMText` 未像 `ChangeDMBlock` 一样重试，一次死锁牺牲即永久失败。
- 修复（`a0b7d18`）：
  - `unavailableCause`／`markUnavailable`：`Error()` 文本与 `errors.Is(ErrAuthorizationUnavailable)` 契约不变，`Unwrap() []error` 保留原始原因；账户、限制、会话锁以及 Gate 共享行读取改用该包装。
  - `SendDMText`／`SendDMImage` 的最终事务包 `retryPostDeadlock`（仅 40P01、3 次、20ms 间隔）。命令 ID、指纹与永久回执保证整事务重试幂等；速率 admission 仍在重试外层，不会重复准备。
  - 新增 `community_deadlock_retry_test.go`：锁定公开错误文本／`errors.Is` 契约与 40P01-only 重试分类。
- 验证（`a0b7d18`，WSL Ubuntu-24.04，Go 1.22.2）：
  - 修复前 `run-dm-blocks-loop.sh` 6 轮失败 2 轮（第 5、6 轮，均为 op2）；修复后 15/15 PASS（`-race`、`^TestDMGovernanceBlocksCrossMaskAndPendingPostgres$`、每轮独立一次性 PostgreSQL）。
  - `TestGateWriteGroup|TestGateReadGroup` 10/10 PASS（`ok … 23.759s`）。
  - 新增契约单测 PASS（`TestUnavailableCausePreservesDeadlockClassification`、`TestRetryPostDeadlockRetriesOnlyDeadlockVictims`）。

## PR #56 与 CI（`aac23b1`，2026-12-07）

- `perf/write-batch-20261205` 推送至 `zewbby/SpeechFUL-Develop`，[PR #56](https://github.com/zewbby/SpeechFUL-Develop/pull/56)（base `main`）。
- 26 项检查：24 通过、2 失败：
  - `reliable-chat-sql`：`TestDMGovernanceBlocksCrossMaskAndPendingPostgres`（op2）失败；根因与修复见上节。
  - `feed-postgres`：隔离 feed SQL 套件与 `^(TestAuthorization|TestGate|TestVerifier)` 步骤均通过；仅 “Frozen feed batch HTTPS performance (35 percent hard gate)” 失败。作业日志与 `feed-batch-performance` 产物需 GitHub 认证，改为本地对冻结基线复跑复核。

## `14c61f4` CI 与 feed 测试竞态修复（`67dc7bb`，2026-12-07）

- `14c61f4`（含 `a0b7d18` DM 修复与文档）的 26 项检查：24 通过、1 跳过、1 失败。`reliable-chat-sql` 通过，确认 40P01 重试修复在 CI 生效；`feed-postgres` 在步骤 9（隔离 feed SQL 套件）失败，其后的性能门禁步骤未运行。与 `aac23b1` 的性能门禁失败不是同一原因。
- 失败用例：`TestFeedRankingsRedisPostgres`，断言 `private ranking build changed the authorization checkpoint`。`build()` 带 `t.Helper()`，CI 注解将行号归到调用处（合并引用文件第 155 行），实际断言在其内部。
- 根因：elected 内容写在业务事务提交后由 `scheduleWriteRefresh` 启动脱离的 checkpoint 刷新（single-flight `writeRefresh`），该 goroutine 可能在测试读取 anchor 的 `before` 与 `after` 之间落盘，改写 `CheckpointID`。ranking build 自身只走共享读授权，不写 anchor；失败来自此前发布的写组刷新与 build 窗口重叠。本地同提交通过（`TestFeedRankingsRedisPostgres` 5.46s），CI 该 build 窗口约 1241ms，使重叠概率上升。
- 修复（`67dc7bb`，仅测试）：新增 `waitLabWriteRefresh`，轮询 single-flight 标志至清零（上限 `authorizationWriteRefreshWindow + 5s`），再比较 anchor；`TestFeedRankingsRedisPostgres` 的 `build()` 与 `TestFeedPostSearchPreparationPreservesCheckpointAndFinalCommitPostgres`（同样假设 anchor 字节不变）在读取 `before` 前调用。
- 验证（WSL Ubuntu-24.04，隔离 fixture）：`gofmt -l` 空、`go vet ./internal/authprivacy` OK、包编译 OK；三个测试 5/5 轮 PASS（每轮 `TestFeedRankingsRedisPostgres` 5.18–5.29s、`TestFeedRankingWindowAndPendingPublicationPostgres` 3.19–3.36s、`TestFeedPostSearchPreparationPreservesCheckpointAndFinalCommitPostgres` 2.17–2.56s）。最终 CI 结果见“最终 CI（`04d63f0`）”节。

## 冻结基线 feed 性能门禁（本地复核，2026-12-07）

- 背景：CI `feed-postgres` 仅 “Frozen feed batch HTTPS performance (35 percent hard gate)” 失败，日志与 `feed-batch-performance` 产物需认证无法下载，故在本地按脚本原协议对冻结基线复跑。
- 环境与命令（WSL Ubuntu-24.04，Go 1.22.2，PostgreSQL 16；`REQ002_SOURCE` 取自 `git rev-parse HEAD`）：
  - 基线 worktree `E:\speechful-baseline-1d829b2`（detached `1d829b2623a6c32830ee1b74fae6c99a436ad3b3`），含 `.req002-frozen-baseline` 标记。
  - `REQ002_BASELINE_SOURCE=/mnt/e/speechful-baseline-1d829b2 REQ002_SOURCE=a0b7d18ca8f9f1374b5c7209f4b41bf36e939105 REQ002_PERFORMANCE_DIRECTORY=/tmp/feed-perf-a0b7d18 sh services/api/authlab/run-feed-performance.sh`
  - 协议：3 轮 × {legacy 在冻结基线树，batch 在当前树}，10 次预热 + 80 样本，`CLOCK_MONOTONIC_RAW` 区间夹在 Go 时钟读取之间并逐样本校验，21 项 cohort 比较全部要求 batch P95 提速 ≥35%。
- 结果：PASS。`comparison.json`：`Complete=true`、`PASS=true`、21/21 比较通过、`CurrentSource=a0b7d18…`、cohort 错误 0；增益区间 83.35%–96.45%。
- 分轮增益（7 个 cohort 的最小/最大）：第 1 轮 83.35%/96.45%，第 2 轮 88.09%/95.13%，第 3 轮 86.52%/92.92%；batch P95 1.55–4.70ms，legacy P95 15.41–45.40ms。
- 首轮诊断（未计入通过）：全部样本与 cohort 数据完整，但第 3 轮 batch `home10` 第 27 个样本的 Go 时钟区间因调度抖动扩大到 155µs（容差 50µs），被门禁判为无效 cohort 并整体中止；协议不允许剔除样本，保留原始数据为 `/tmp/feed-perf-a0b7d18-attempt1`（未提交），整洁重跑后全部 PASS。
- 证据：`docs/tasks/evidence/write-batch-20261205/feed-perf-a0b7d18/`（`comparison.json` 含全部样本与时钟校验、`run.log`、6 个 per-run 日志）。

## 最终 CI（`04d63f0`，2026-12-07）

- 26 项检查：25 通过、1 跳过、0 失败。`feed-postgres` 通过，确认 `67dc7bb` 的 anchor 等待修复消除了步骤 9 竞态；`frozen-comparison`、`reliable-chat-sql`、`go-postgres` 等均通过。
- 首轮 `flutter-and-android` 失败为基础设施网络错误：Gradle 下载 `kotlin-gradle-plugins-bom:2.2.20` 等依赖时 Maven Central 返回 HTTP 429（日志含 8 处相同原因），与本次代码无关；重跑失败作业后通过。
- `actual-process-acceptance` 跳过（既有条件）。
- `04d63f0` 的代码与 `67dc7bb` 相同；其后仅追加本文档的最终 CI 记录。
- `73ac52c`（含 CI 镜像修复）的 `feed-postgres` 因第 3 轮 `incrementalHome10` 第 22 个样本 Go 时钟区间 75µs 超过 50µs 容差被判 `clock_interval_invalid_22`（`Complete=false`，未进入 35% 比较）；按脚本协议不剔除样本、不静默重试，保留产物后整轮重跑。

## Android CI 限流修复（`a4b88cb`，2026-12-07）

- 现象：`04d63f0`/`d07eb49` 的 `flutter-and-android`、`e99034d` 的 `candidate`、`57d244d` 的 `flutter-and-android` 均在 Gradle 解析依赖时被 Maven Central HTTP 429 拒绝；新 runner 重跑可过，属共享 runner 出口 IP 被 Maven Central 限流，与产品代码无关。
- 首版（`73ac52c`）把 Google 托管的 Maven Central 镜像置于 `pluginManagement` 首位，并把瞬态仓库错误重试提高到 6 次、初始退避 2000ms（Gradle 默认 3 次/1000ms）；首版在项目级 `allprojects` 添加仓库被 Flutter 拒绝，已移除。
- 第二处（`e99034d`）：仅声明镜像使 Flutter included build 的插件仓库收窄为镜像，`org.gradle.kotlin.kotlin-dsl:6.4.2`（仅 Plugin Portal 提供）解析失败；`a512577` 补 `google()`/`gradlePluginPortal()`/`mavenCentral()` 作为回退，镜像仍居首。
- 第三处（`57d244d`）：included build 的 `:gradle:compileClasspath`（`kotlin-stdlib:2.2.21` 等）仍从 `repo.maven.apache.org` 被 429。`a4b88cb` 的 init script 覆盖三层仓库：`pluginManagement`（镜像 + google/portal/central 回退）、`dependencyResolutionManagement`（镜像 + google/central，供只允许 settings 级依赖仓库的 included build）、根构建的项目仓库（把镜像插到首位供 app 依赖；用 `project.gradle.parent == null` 跳过 included build，避免项目级仓库被 `FAIL_ON_PROJECT_REPOS` 拒绝）。
- `candidate`（`android-prerelease.yml`）使用独立的 `GRADLE_USER_HOME=$RUNNER_TEMP/prerelease-gradle`；`a512577` 起在候选构建前把同一 init script 与重试配置写入该目录。
- 本地验证（Gradle 9.3.1，全新 `GRADLE_USER_HOME`，直接使用 workflow 提取的 init script）：多项目 app `:app:compileJava` 的 `kotlin-stdlib:2.2.21` 从镜像下载；included build（`FAIL_ON_PROJECT_REPOS`）同样从镜像下载且 `BUILD SUCCESSFUL`；`kotlin-dsl:6.4.2` 经 Portal 回退解析成功；镜像对 `kotlin-gradle-plugins-bom:2.2.20` 返回 200、对仅 Portal 提供的 marker 返回 404（证明回退必要）；两个 workflow YAML 解析通过。
- 影响范围：仅 CI 作业的仓库选择与重试；不改产品构建配置、依赖版本或运行时行为。
- 最终 CI（`a4b88cb`）：26 项检查 25 通过、1 跳过（`actual-process-acceptance`）、0 失败；`candidate`、`flutter-and-android`、`feed-postgres`、`frozen-comparison`、`reliable-chat-sql` 等均 SUCCESS。其后仅追加本记录（文档）提交，代码与 CI 配置同 `a4b88cb`。

## 阻碍与下一步

- 用户目标（300 rps、P99 ≤100ms 取三轮平均）已达成；400/500 与读回归按上表记录。
- 评论单接口上限已由 `58eb356` 修复；目标收紧为 P99 ≤50ms 后，`984372b` 修复 post 发布成功后的冗余 Gate Abort 并两轮 PASS（299.98/299.99 rps、P99 32.54/33.40ms）。migration 0060 仅应用于一次性压测库与测试环境，未进入任何正式环境。
- 已知偏差三处：检查点推进为机会式（≤20ms 未达成，见上节）；帖子发布在持续写载下停摆（既有容量限制）；同时 300 写/s 时读 P99 由 129–654ms 降至 24.18–64.81ms，仍高于 ≤20ms（见组合优化节）。
- 组合观测显示读尾延迟由 gate 行 SH 持有与读 leader FOR UPDATE 的队头阻塞驱动；2026-12-07 已实施读 leader 有界等待（`eff2263`），多秒阻塞消除；进一步达标需缩短 Gate 临界区或拆分 checkpoint（schema 变更），未获授权，未实施。
- 2026-12-07 已推送 `perf/write-batch-20261205` 并创建 [PR #56](https://github.com/zewbby/SpeechFUL-Develop/pull/56)（base `main`）。DM 并发失败已由 `a0b7d18` 修复；`14c61f4` 的 `feed-postgres` 步骤 9 竞态已由 `67dc7bb` 测试修复；冻结 feed 性能门禁本地复核 21/21 PASS；`flutter-and-android` 与 `candidate` 的 Maven Central 429 已由 `a4b88cb` 的 CI 镜像、插件源回退与重试修复。`a4b88cb` 的 26 项检查 25 通过、1 跳过、0 失败。未执行：合并、部署（含正式库迁移）；其余 schema/协议变更未获授权。
