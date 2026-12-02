# PERF-GATE-READ-PATH-20261202 — 授权 Gate 读路径与会话写入优化

- 模式：常规
- 负责人／状态维护人：当前 Session
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`perf/gate-read-path-20261202`；`E:\speechful-gate-perf`；PR 未创建（未推送）
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户指令「按照这个优化，优化好之后直接再跑一轮测试」；要求报告只输出接口与参数；「我不发布先」。范围：本机实现、定向测试、200 VU 本地隔离压测。未授权 push、PR、合并、GitHub Release，未改动线上试用环境；`E:\SpeechFUL-build-v1.3.6` 的 APK 构建改动保持原样。
- 需求确认：按用户引用清单执行：候选预检不再取独占行锁（仅写路径保留）、候选预检每请求只读一次 Gate 行、`last_activity_at` 超过 60s 才写、发布 worker 独立于请求路径、核对网络配额。无未决产品取舍。
- 更新日期：2026-12-02
- 状态：实现 已完成；验证 PASS（定向测试）／FAIL（全量套件超时及环境依赖）；合并 未合并；发布 未发布

## 目标与范围

缩短受保护读路径的 Gate 预检与 `c_auth.sessions` 写入，同时保持 `CommitAuthorized` 为唯一最终授权点。覆盖 feed、帖子详情、评论列表、私信目录、私信发送、评论发布、帖子发布。不改变 Gate 安全语义，不绕过认证、冻结、代次或证据检查，不修改正式数据。

实现（`65bc490`，8 files，+130/−7）：

- `community_post_candidate_gate.go`：`postCandidateDecision` 先走共享只读路径；SQL Gate 行 `FOR SHARE`，anchor 文件 `flock(LOCK_SH)`；遇 checkpoint 回放、freeze 持久化或任何不一致时回退原独占路径。
- `authorization_evidence.go`：新增 `withReadLocked`，共享锁读取 anchor，保持行→文件锁顺序；共享持有者不写 anchor。
- `authorization_gate.go`：新增 `readGateRowShared` 与 `recheckSharedGateRow`；最终 `CommitAuthorized` 仍读 Gate 行、校验 generation/证据/冻结，并在推进 checkpoint 后才提交。
- `read_timing.go`：共享 anchor 读取沿用 `anchor_lock_read_verify` 计时 span。
- `community_credentials.go`、`community_authorized.go`、`community_sessions.go`：`last_activity_at` 按 60s 节流；到期续期仍按原窗口精确执行；撤销与代次检查不变。
- `community_posts_lifecycle.go`：帖子发布与 payload 清理改用只读候选决定，去掉每任务 `Snapshot`；评论批量发布在 PR #53 已采用该方式。
- 未新增独立 worker 池：现有 `DurableWorker` 已独立于 HTTP 请求路径运行，评论发布有独立唤醒通道；本轮只去除每任务 Snapshot 写。

## 接口与依赖

无跨模块契约变化。所有受保护业务仍在一个最终 `CommitAuthorized` 事务内完成权威校验与提交。

## 验收标准

- 200 VU 混合读写无错误，HTTP 仅 200/202；Gate 保持 OPEN 且 generation 不漂移。
- 定向测试覆盖：候选回退/冻结/回滚边界、最终事务冻结与续期、评论批量并发发布、会话最终复验、账号锁不跨冻结。
- 压测报告只包含接口与参数。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | `65bc490` | 完成上述 8 文件改动 |
| 定向测试 | `65bc490`；WSL Ubuntu 24.04 / Go 1.22.2 / PostgreSQL 16.15 一次性集群；`COMMENT_SNAPSHOT_REDIS_SERVER=/usr/bin/redis-server`；`go test -race -count=1 -v -p 1 -run '<7 组 pattern>' ./internal/authprivacy` | PASS：20 tests，143.439s；日志 `docs/tasks/evidence/gate-read-path-tests-20261202.txt` |
| 全量套件 | `65bc490`；同一环境 `go test -race ./internal/authprivacy` | FAIL：1200s 超时于 `TestFeedPostSearchHistorySchemaAndGatePostgres`（pgxpool 目录查询栈）。未归因于本改动；同名定向测试通过。 |
| 环境依赖测试 | `65bc490` | BLOCKED：`TestCommentSnapshotHTTPSPostgres`（缺少 owned Redis）、`TestSharedRateRealTLSRuntimeNewSameKeyAndFaultIsolationPostgres`（owned Goose migration）、`TestSharedRateFourUploadPathsRealTLSWireBytesAndRetransmission`（pinned image fixture）。 |
| 二进制部署 | `65bc490` | `community.new` sha256 `8dbc2171…41d3`；`verifier.new` sha256 `9a6416cc…f683`；8443 readiness 200；计时开关关闭。 |
| 200 VU 压测 | `65bc490`（13:24 轮）／`24c5241`（13:38 轮） | 优化 43,395 req / 143.9 RPS / 0.00% 错误 / feed P50 994.9 / P99 2,034.1；基线 40,679 req / 135.0 RPS / 0.00% / P50 1,119.7 / P99 1,451.8。同基线代码 11:31 轮为 155.7 RPS / P50 901.0，顺序漂移大于构建差异。证据：`docs/tasks/evidence/gate-read-path-20261202/`。 |
| 并发梯度 | 同上 | ≤100 VU 基本重合；200 VU：优化 139.3 vs 基线 148.0 RPS（10s 窗口；优化 13:33、基线 11:45）。 |
| 网络配额 | 200 VU 轮 | 全部 200/202，无 429/5xx；每客户端 IP 低于 `networkMutationCapacity=120/min`、`networkQueryCapacity=240/min`。 |

## 阻碍与下一步

- 最终 `CommitAuthorized` 的每请求持久化提交仍是串行上限；本轮安全子集未消除该提交。
- 同代码不同时段 RPS 漂移 13.3%，跨时间轮次不能直接归因；需要固定宿主状态的多轮交错 A/B 才能给出统计结论。
- 未推送、未创建 PR、未发布。
