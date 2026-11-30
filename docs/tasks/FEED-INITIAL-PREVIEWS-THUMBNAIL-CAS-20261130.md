# 首页首屏合并请求与缩略图回填 CAS

- 用户授权包含本项实现和验证，以及向 SpeechFUL-Develop 的 `main` 提交 PR。
- 分支为 `codex/perf/feed-initial-previews-and-thumbnail-cas`，基线为 `01def80bcff0532f9138cf0153d42ad05f092604`。产品差异摘自已验证提交 `f741e5f56809914b33fccd2852420e5dbfeeaabd`，按文件与来源提交的 Git blob 核对。

## 实现与验收

首页可在同一受保护响应中取得同页互动和至多前三个有图帖的缩略图清单。支持旧服务端补读。缩略图回填使用 CAS 预占字节，工作完成、入队失败或关停丢弃时归还预算。

## 验证

真实 PostgreSQL 和 HTTPS 覆盖普通与准备读、频道屏蔽和最终授权。真实 Redis、竞态检测与 50 轮回填并发回归通过。完整 OpenAPI 校验、Flutter analyze、148 个 Flutter 测试及 Android arm64 Debug 构建通过。十帖首屏服务端 p95 为 98.49 → 59.30 ms。四 worker 的回填入队及归还预算为 192.4 → 163.8 ns/op。

## 交付状态

实现完成。本地验证通过。GitHub Actions 记录当前 PR 的检查结果。单 worker 且预算已满时拒绝入队从 63.76 升至 79.05 ns/op。真机与整站吞吐待测。
