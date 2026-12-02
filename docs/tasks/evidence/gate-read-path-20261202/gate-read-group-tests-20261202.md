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
