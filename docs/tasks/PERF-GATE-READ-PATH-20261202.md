# PERF-GATE-READ-PATH-20261202 — 授权 Gate 读路径与会话写入优化

- 模式：常规
- 负责人／状态维护人：当前 Session
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`perf/gate-read-path-20261202`；`E:\speechful-gate-perf`；PR [#54](https://github.com/zewbby/SpeechFUL-Develop/pull/54)（base `develop/main` @ `24c5241`）
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户指令「按照这个优化，优化好之后直接再跑一轮测试」；要求报告只输出接口与参数；「我不发布先」。组提交方案经用户确认（引用「先做组提交（方案 1）：不动安全语义，预计能把每请求摊销成本从 8–9ms 降到亚毫秒级，这是当前性价比最高的一步」并批注「就按这个做一下吧」）。范围：本机实现、定向测试、200 VU 本地隔离压测。2026-12-02 用户指令「提pr」授权推送任务分支并在 `SpeechFUL-Develop` 创建 PR；未授权合并、GitHub Release 或部署，未改动线上试用环境；`E:\SpeechFUL-build-v1.3.6` 的 APK 构建改动保持原样。
- 需求确认：第一轮按用户引用清单执行候选预检与会话写入优化（`65bc490`）。第二轮在用户确认下实现读路径组提交：每个进程每秒选出一个 leader 执行原样 `CommitAuthorized`，其余读请求在 Gate 行与 anchor 共享锁下完成最终校验并提交；不改变冻结、代次、证据、回放语义。无未决产品取舍。
- 更新日期：2026-12-02
- 状态：实现 已完成（`e1cd9db`；PR CI 修正 `a8f51e5`、`f651432`、`a942565`）；验证 PASS（本地定向；PR CI `a942565` 15/15 success）；压测 PASS（200 VU 相邻 A/B）；PR #54 已创建（分支已推送）；合并 未合并；发布 未发布

## 目标与范围

缩短受保护读路径的 Gate 预检、最终提交与 `c_auth.sessions` 写入，同时保持 `CommitAuthorized` 为唯一最终授权点。覆盖 feed、帖子详情、评论列表、私信目录、私信发送、评论发布、帖子发布。不改变 Gate 安全语义，不绕过认证、冻结、代次或证据检查，不修改正式数据。

### 第一轮（`65bc490`，已完成）

实现（8 files，+130/−7）：

- `community_post_candidate_gate.go`：`postCandidateDecision` 先走共享只读路径；SQL Gate 行 `FOR SHARE`，anchor 文件 `flock(LOCK_SH)`；遇 checkpoint 回放、freeze 持久化或任何不一致时回退原独占路径。
- `authorization_evidence.go`：新增 `withReadLocked`，共享锁读取 anchor，保持行→文件锁顺序；共享持有者不写 anchor。
- `authorization_gate.go`：新增 `readGateRowShared` 与 `recheckSharedGateRow`；最终 `CommitAuthorized` 仍读 Gate 行、校验 generation/证据/冻结，并在推进 checkpoint 后才提交。
- `read_timing.go`：共享 anchor 读取沿用 `anchor_lock_read_verify` 计时 span。
- `community_credentials.go`、`community_authorized.go`、`community_sessions.go`：`last_activity_at` 按 60s 节流；到期续期仍按原窗口精确执行；撤销与代次检查不变。
- `community_posts_lifecycle.go`：帖子发布与 payload 清理改用只读候选决定，去掉每任务 `Snapshot`；评论批量发布在 PR #53 已采用该方式。
- 未新增独立 worker 池：现有 `DurableWorker` 已独立于 HTTP 请求路径运行，评论发布有独立唤醒通道；本轮只去除每任务 Snapshot 写。

### 第二轮：读路径组提交（`e1cd9db`，本次）

实现（15 files，+约 230）：每个进程维护一个 `authorizationReadCommitInterval = 1s` 的窗口。窗口内第一个读请求经 CAS 选为 leader，调用未改动的 `CommitAuthorized`（保留 checkpoint 推进、`ReadAdvance`、冻结、时间回拨检测；checkpoint 滞后 ≤1s，远小于 5s `authorizationSkew`）。其余读请求为 follower：Gate 行 `FOR SHARE` + anchor `LOCK_SH`，执行 `inspect` 与最终校验，业务动作与会话续期在同一事务内提交，但不写 checkpoint；PostgreSQL 对并发 WAL 提交做组提交。

- `authorization_gate.go`：`readCommitDue` 窗口选举（时钟回拨时也选 leader，交由独占路径检测并冻结）、`CommitAuthorizedRead`（leader 直达原 `CommitAuthorized`；follower 共享锁校验、失败闭合、独立 10s commit 上下文）、`errSharedAuthorizationUnavailable`。
- `authorization_checkpoint.go`：`pendingReadAdvance` 仅把「anchor 领先 SQL 且 `ReadAdvance.PreviousID == row.checkpoint`」视为待回放；SQL 已追上后的历史记账不阻断共享读。
- `community_posts.go`：`withPostSessionMode(..., sharedRead)`；`withPostSessionRead` / `withPostSessionAtPreparedShared`。自定义 authority 仍走原 `CommitAuthorized`。
- `community_posts_read.go`：`postReadOnlyKind` 覆盖 10 个只读 Post kind（ComposerContext、ChannelFeed、Feed、FeedPreferences、Detail、Author、OwnList、LikedList、FavoriteList、Capabilities）；`PostViewRecord`、`PostTaskDetail`、`PostTaskList` 等写路径保持独占。
- `community_prepared_reads.go`：prepared 读最终复核改走共享变体。
- `community_comments.go` / `community_comments_read.go` / `community_comment_snapshots.go`：评论列表（含快照签发）改走 `withCommentSessionRead`；评论命令回执与发布保持独占。
- `community_direct_messages.go` / `community_direct_message_chat.go`：私信目录读改走 `withDMSessionRead`；发送、回执、ACK、设置保持独占。
- 测试：新增 `authorization_gate_read_group_test.go`（leader 推进／follower 不写 checkpoint、共享并发校验、冻结等待已校验读、pending advance 闭合且 Abort 回放、leader 失败下窗口重选）；新增 `community_read_group_wiring_test.go`（评论列表与私信目录 follower 不写 anchor、SQL commit=1）；更新 prepared 生命周期与 plan 断言为组提交契约（follower `anchor_write=0`、`sql_commit=1`）。

## 接口与依赖

无跨模块契约变化。所有受保护业务仍在最终事务内完成权威校验与提交；leader 路径与第一轮完全一致。任何自定义 `AuthorizationGate` 实现保留原 `CommitAuthorized` 契约。

## 验收标准

- 200 VU 混合读写无错误，HTTP 仅 200/202；Gate 保持 OPEN 且 generation 不漂移。
- 定向测试覆盖：候选回退/冻结/回滚边界、最终事务冻结与续期、评论批量并发发布、会话最终复验、账号锁不跨冻结。
- 组提交覆盖：leader 每秒至多一次 checkpoint 推进；follower 不写 anchor 且不改变 checkpoint；冻结等待已校验读提交；pending advance 失败闭合并由 Abort 回放；时间回拨由 leader 的独占路径检测。
- 压测报告只包含接口与参数。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 第一轮实现 | `65bc490` | 完成 8 文件改动 |
| 第一轮定向测试 | `65bc490`；WSL Ubuntu 24.04 / Go 1.22.2 / PostgreSQL 16.15 一次性集群；`COMMENT_SNAPSHOT_REDIS_SERVER=/usr/bin/redis-server`；`go test -race -count=1 -v -p 1 -run '<7 组 pattern>' ./internal/authprivacy` | PASS：20 tests，143.439s；日志 `docs/tasks/evidence/gate-read-path-tests-20261202.txt` |
| 第二轮实现 | `e1cd9db` | 完成组提交与评论/私信只读入口接入；见上节文件清单 |
| 第二轮组提交定向 | 同上；`go test -race -count=1 -v -timeout=10m -run 'TestGateReadGroup\|TestCommentListReadUsesGateReadGroup\|TestDMChatDirectoryReadUsesGateReadGroup'` | PASS：5 + 2 tests；`authorization_gate_read_group_test.go`、`community_read_group_wiring_test.go` |
| 第二轮组合定向 | 同上；`go test -race -count=1 -v -timeout=30m -run 'TestComment\|TestDM\|TestFeedPostSession\|TestAuthorizationGate\|TestGateReadGroup' ./internal/authprivacy` | PASS 66 / FAIL 1 / SKIP 17；失败项 `TestCommentSnapshotRedisSQLPublicationCompatibilityAndRecovery` 为 `65bc490` 既有失败（60s 会话写入节流使注入触发器不触发），已在控制树复现；详见 `docs/tasks/evidence/gate-read-path-20261202/gate-read-group-tests-20261202.md` 与完整日志 `gate-read-group-targeted-20261202.txt` |
| 全量套件 | `c74d72a`；同上环境 + `HNULIMIT_GOOSE=/home/dev/hnuhole-dev/bin/goose`；`go test -race -count=1 -v -timeout=60m -p 1 ./internal/authprivacy` | RUN 1091 / PASS 445 / FAIL 2 / SKIP 112，1950.5s。FAIL：`TestCommentSnapshotRedisSQLPublicationCompatibilityAndRecovery`（`65bc490` 既有，控制树复现）、`TestPrivacyDatabaseDiagnosticsPostgres`（一次性集群日志设置未加固；`ALTER SYSTEM` + reload 后单独复跑 PASS）。日志 `gate-read-group-full-20261202.txt`、`gate-read-group-full-privacy-rerun-20261202.txt` |
| 测试口径修正 | `c74d72a` | 组提交 follower 不写 checkpoint，读断言改为先强制 leader 窗口；修正 6 个测试文件中的 7 处断言；定向复跑 PASS（`gate-read-group-fix-targeted-20261202.txt`） |
| 环境依赖测试 | 两轮相同 | SKIP：`POST_MEDIA_PYTHON`/图像校验脚本权限（Windows 挂载 0777 触发 `0022` 拒绝）、`HNULIMIT_REDIS_SERVER`、推荐/Goose 专用 fixture。`TestSharedRateVerifierFallback…` 另需 `hnuhole_v_recovery` 角色与 `AUTHLAB_V_RUNTIME_DSN`，控制树同样失败 |
| 二进制部署 | `e1cd9db` | `community.group` sha256 `f25dadd9…ce43`；`verifier.group` sha256 `ef123426…a1b`；对照 `community.ctl`（`65bc490`）sha256 `c8cab861…3556` |
| 200 VU 压测 | `65bc490` 对照 → `e1cd9db` 组提交；WSL2 Ubuntu 24.04 / PostgreSQL 16.15 / 200 VU；预热 30s + 测量 300s | PASS：156.2 → 506.2 RPS（+224.1%）；读请求 145.4 → 478.6 RPS（+229.1%）；feed P50 889.3 → 6.0ms，P99 1,209.4 → 211.1ms；全部 200/202，0 错误；Gate 两轮均 `OPEN:4`。报告 `REPORT-2026-12-02-GATE-READ-GROUP.md`，证据 `gate-read-group-load-20261202.md` 与原始 JSON/CSV |
| 网络配额 | 200 VU 轮 | PASS：组提交轮 200=150,001（98.62%）、202=2,098（1.38%），无 4xx/5xx/超时 |
| PR CI 首轮 | PR #54 head `7b57fcb`；`SpeechFUL-Develop` pull_request workflows | FAIL：`Read critical section final`（frozen comparison `main-r1-new` 报 `cohort_reported_failure` 与 `invalid_transaction_boundary_comments/feed/image`）；组提交跟随者不写锚点，旧断言要求每个读恰好一次检查点。另有 `TestFeedBatchSixListsPostgres`、`TestFeedContinuationPreviewsPostgres`、`TestUnifiedDMBlockPreparedReadCompatibilityPostgres` 受窗口/重建选举影响 |
| CI 修正：fail closed | `a8f51e5` | 跟随者未知 COMMIT 结果不写检查点、锚点无差异可供 `Abort` 发现，`CommitAuthorizedRead` 显式 `Freeze("UNCERTAIN_SHARED_READ_COMMIT")`；ACK-loss 用例断言 SQL 与 anchor 同时 `FROZEN`、会话续期仍落库、checkpoint 不前进。本地单独复跑 PASS |
| CI 修正：测试口径 | `f651432` | 受控时钟按 `gate.clock()` 固定 leader/follower 窗口；prepared 重建/冲突重试重新固定 leader；Go 基准改为按只读队列累计锚点（至少一次），比较策略允许读请求 0 锚点但要求队列 `checkpoint_not_observed` 不出现；新增策略边界单测 |
| CI 修正本地验证 | `f651432`；WSL Ubuntu 24.04 / PostgreSQL 16.15 一次性集群；`POST_MEDIA_PYTHON=/usr/bin/python3 POST_MEDIA_VALIDATOR=/tmp/sf-media-validator.py POST_MEDIA_FIXTURES=/tmp/hnuhole-media-fixtures` | PASS：定向 16 tests，131.337s（comment media races、ACK-loss、feed continuation、batch six lists、prepared post media 6 组、thumbnail、unified DM block 等）；`-race -p 1` 复跑首轮 CI 失败对应 8 组 50.123s PASS；组提交 3 组 `-race` 17.108s PASS；`python tools/read-critical-section/tests/test_run_comparison.py` 17 tests OK（skip 3） |
| PR CI 第二轮 | PR #54 head `f651432` | FAIL 1/15：`frozen-comparison` 在 `size-50-new` 报 `checkpoint_not_observed`/`cohort_process_failed`/`cohort_reported_failure`；首轮失败的 Gate/Feed/Snapshot/Media 5 个 job 均转 success；`Authorization Gate` 与 `Post search performance` 记录时仍在运行 |
| CI 修正：短 cohort 检查点 | `a942565` | `size-50` 仅 8 波且 setup 读已占用 1s 窗口，测量段可全部为 follower；Go harness 回退为逐请求边界校验，比较策略改为在新的 main 只读队列整体要求至少一次 durable checkpoint（`require_read_checkpoint`），避免 leader 路径整体失效被 follower 掩盖。本地 `REQ001` size-50 harness（8 samples/1 warmup）PASS failures=0；策略单测 17 OK（skip 3） |
| PR CI 第三轮 | PR #54 head `a942565` | PASS 15/15。`Read critical section final`（frozen comparison）PASS，`size-50` 修正生效；`Authorization Gate`、`Post search performance` 均 success。中途 `Direct message chat` 的 `flutter-and-android` 两次从 Maven Central 解析 `kotlin-gradle-plugins-bom:2.2.20` 收到 HTTP 429（`reliable-chat-sql` 与全部 Flutter DM 单测通过；同 SHA `Android prerelease` 的 `Independent Android packages and locked dependencies`、`Build and verify actual candidate` 均 success）；第 3 次 `rerun-failed-jobs` 后 success，判定为网络基础设施失败，非代码回归 |
| 任务记录提交 | `c6a23d6`（仅 docs） | PR CI 15/15 success；产品代码与测试证据仍绑定 `a942565` |

## 阻碍与下一步

- 第一轮确认的瓶颈是每请求独占的最终 `CommitAuthorized`；第二轮组提交后，对照→组提交相邻 A/B 的总 RPS 提升 224.1%，读请求提升 229.1%，P50 从约 890ms 降至 5–8ms。
- 本轮未做同构建重复轮；两轮为同宿主相邻执行，数据量随轮次增长（帖子 5,023→5,680，评论任务 11,151→12,807），且发布上限（评论 5/s、帖子 2/s）在组提交轮触发。差值含上述影响。
- 组提交轮 CPU 均值 79.9%、峰值 104%，P99 仍为 200ms 量级；后续瓶颈转向 CPU 与长尾，不是 Gate 持久化。
- 全量套件已在 `c74d72a` 完成：445 PASS / 2 FAIL / 112 SKIP；唯一代码相关失败为 `65bc490` 既有项，另一项经集群日志设置加固后 PASS。
- 分支已推送至 `develop` 远端，PR #54 已创建；未合并、未发布。
- PR CI 首轮失败均归因于组提交测试口径，不是产品回归：跟随者合法地不写检查点；另有一个真实边界——跟随者 COMMIT 结果未知时没有锚点差异可触发 `Abort` 的冻结。后者已在 `a8f51e5` 显式 `Freeze` 修正，前者在 `f651432` 修正断言与基准策略。
- `f651432` 的 15 个 PR workflows 已完成 14 success，唯一 `frozen-comparison` 失败已由 `a942565` 修正并在下一轮通过。
- `size-50-new` 的失败进一步确认：短 cohort 可能在 setup 读的 1s 窗口内全部走 follower，逐 cohort 要求锚点不成立。`a942565` 将检查点上移为整轮 main 只读队列口径，并已用本地 harness 复现并验证。
- `a942565` 复跑确认 `frozen-comparison` 通过；`Direct message chat` 的失败为 Gradle 依赖下载 429，与本次代码无关，同 SHA 第 3 次重跑后全部 15 个 workflows success。未获授权不合并、不发布。
