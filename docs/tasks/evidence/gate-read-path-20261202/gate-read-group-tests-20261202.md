# Gate 读路径组提交 — 定向测试补充证据（2026-12-02）

被测代码：`e1cd9db842e8c79e0f4cd44adebef5762e15b3a1`
环境：WSL2 Ubuntu 24.04 / Go 1.22.2 / PostgreSQL 16.15 / 一次性 authlab 集群（Unix socket，端口 55432）

## 定向套件

命令：

```
go test -race -count=1 -v -timeout=30m \
  -run "TestComment|TestDM|TestFeedPostSession|TestAuthorizationGate|TestGateReadGroup" \
  ./internal/authprivacy
```

结果：PASS 66 / FAIL 1 / SKIP 17（环境依赖：dedicated real validator、owned Goose fixture 等）。
完整日志：`gate-read-group-targeted-20261202.txt`。

失败项：`TestCommentSnapshotRedisSQLPublicationCompatibilityAndRecovery`
（`community_comment_snapshots_test.go:302: failed SQL transaction exposed snapshot`）。

## 失败归因

该测试注入的 deferred COMMIT 触发器依赖 `UPDATE c_auth.sessions` 发生；`65bc490` 引入的
60s `last_activity_at` 写入节流在同一测试内跳过了该 UPDATE，因此触发器不触发、COMMIT 成功。
该测试提交早于节流提交（`git log -S snapshot_fail_commit` → `4e7b0fb`；
`git log -S sessionActivityWriteInterval` → `65bc490`）。

在 `65bc490` 控制源码树上单独复跑，结果相同：

```
cd /mnt/e/speechful-gate-ctl-src/services/api   # git archive 65bc490
go test -race -count=1 -v -timeout=5m \
  -run "TestCommentSnapshotRedisSQLPublicationCompatibilityAndRecovery" \
  ./internal/authprivacy
--- FAIL: TestCommentSnapshotRedisSQLPublicationCompatibilityAndRecovery (3.47s)
    community_comment_snapshots_test.go:302: failed SQL transaction exposed snapshot
```

结论：FAIL 为 `65bc490` 既有失败，不由本次组提交改动引入；本次不改动该测试。

## 测试口径修正（`c74d72a`）

组提交后，同一进程 1s 窗口内的第二个受保护读是 follower，不写 checkpoint。以下测试在断言
「每次读恰好一次 anchor 写」前改为强制 leader 窗口（`forceLabReadGroupLeader`）：

- `community_prepared_batch_test.go`：`TestFeedPreparedBatchRestrictedRuntimePostgres`、
  `checkNativePreparedProjection`（覆盖 `TestFeedBatchSixListsPostgres` 等调用方）
- `community_feed_continuation_test.go`：`TestFeedContinuationPreviewsPostgres`
- `community_feed_prepared_test.go`：`TestFeedPreparedTimelinePostgres`
- `community_comments_prepared_test.go`：`TestCommentPreparedPagesPostgres`
- `community_unified_block_prepared_compat_test.go`：`TestUnifiedDMBlockPreparedReadCompatibilityPostgres`

follower 契约仍由 `authorization_gate_read_group_test.go` 与
`community_read_group_wiring_test.go` 覆盖。

复跑（`-race -count=1 -p 1`，`HNULIMIT_GOOSE=/home/dev/hnuhole-dev/bin/goose`）：

- `TestFeedBatchSixListsPostgres` PASS
- `TestFeedPreparedBatchRestrictedRuntimePostgres` PASS
- `TestFeedPreparedTimelinePostgres` PASS
- `TestCommentPreparedPagesPostgres` PASS
- `TestFeedBatchNineImagesAndEditedOrderPostgres` / `TestFeedContinuationPreviewsPostgres` /
  `TestUnifiedDMBlockPreparedReadCompatibilityPostgres` SKIP：`POST_MEDIA_PYTHON` 未配置；
  配置后因脚本位于 Windows 挂载、`0022` 权限校验不通过而返回 `ErrUnavailable`，属环境限制。

## 全量套件（`c74d72a`）

命令：

```
cd services/api
source /tmp/authlab-env.sh
HNULIMIT_GOOSE=/home/dev/hnuhole-dev/bin/goose \
  go test -race -count=1 -v -timeout=60m -p 1 ./internal/authprivacy
```

结果：RUN 1091 / PASS 445 / FAIL 2 / SKIP 112，耗时 1950.5s。
日志：`gate-read-group-full-20261202.txt`。

失败项：

1. `TestCommentSnapshotRedisSQLPublicationCompatibilityAndRecovery`（3.51s，`community_comment_snapshots_test.go:302`）：
   已在 `65bc490` 控制树复现，属既有失败。
2. `TestPrivacyDatabaseDiagnosticsPostgres`（2.33s）：一次性集群未设置
   `log_min_error_statement=panic`、`log_error_verbosity=terse`、`log_parameter_max_length=0`。
   对该一次性集群执行 `ALTER SYSTEM` + `pg_reload_conf()` 后单独复跑 PASS
   （`gate-read-group-full-privacy-rerun-20261202.txt`）。

环境跳过：`POST_MEDIA_PYTHON`/图像校验权限、`HNULIMIT_REDIS_SERVER`、推荐/Goose 专用 fixture 等。

## 速率用例失败归因

- `TestSharedRateNewSameKeyConcurrentUsesOneQuotaWithRuntimeRole`、
  `TestSharedRateVerifierFallbackKeepsOriginalSQLBudgetAndDirtyAtomicity`：
  未提供 `goose` 可执行文件时在 `newLab` 迁移阶段 FAIL；设置 `HNULIMIT_GOOSE` 后，
  前者 PASS，后者因 authlab 集群缺少 `hnuhole_v_recovery` 角色失败。
- 后者在控制树 `65bc490` 复现相同错误
  （`community_rate_admission_test.go:574: ERROR: role "hnuhole_v_recovery" does not exist`），
  且该用例还要求 `AUTHLAB_V_RUNTIME_DSN`；与本改动无关。