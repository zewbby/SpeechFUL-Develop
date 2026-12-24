# SEARCH-REDESIGN-01 验证摘要（含 PR #57 CI / pr-review 修复，2026-12-24）

被测代码：分支 `codex/feat/search-redesign`，基线 `aa6411c`；前序实现 `ba9081e`、`208b925`、返工 `67bca59`、`f6d0357`、`0f1797f`、`57dbfaf`；本轮 PR #57（head `d20690d`）CI/pr-review 修复提交 `ebb4b0915850f2e9abfbfdbf3cc89ba3d4c8d721`（本摘要与任务记录随后的 docs 提交）。
环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（一次性私有库、私有 socket）；Goose v3.22.1；Flutter 3.47.5 / Dart 3.13.4；本地 Ollama 0.40.25 + `bge-m3:latest`（1024 维）；PyYAML 6.0.1 + openapi-spec-validator 0.9.0。

## Go 格式/构建/静态检查/单元与竞态

- 修改/新增 Go 文件 `gofmt`：PASS（无格式差异）；`go build ./...`、`go vet ./...`：PASS。
- `go test ./... -count=1`（WSL，无 DSN；PG 集成测试按既有机制跳过）：PASS。
- `go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy -count=1`：PASS（含新增 `TestSearchServicesEffectiveConfigConcurrentRace`）。
- 新增/更新单测包括：`TestConfigDefaultsAndModePriority`（显式 0% 不提升）、`TestFusionDeterministicExactPriorityTieBreakAndGrouping`（exact boost 分数与排序）、`TestMetricsVectorDeadIsGauge`、`TestEvalEmbeddingCacheBatchingAndQueryReuse`、`TestOptionalSearchCacheRedisStartupFailureFallsBackToLRU`、HTTP opt-in/CORS/429/admin 409 测试等。

## 真实 PostgreSQL 搜索/模式/权限回归

- 聚焦回归（`run-feed-isolated.sh`，`FEED_TEST_PATTERN='^(TestHybrid.*|TestPostSchema.*|TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres)$'`，默认 `-race`）：**35 顶层 PASS / 0 FAIL / 2 SKIP**（SKIP 为 opt-in 性能测试与真实 HTTP e2e 默认跳过；后者用 env 单独 3/3 PASS）。本轮新增通过：`TestHybridAdminDebugLexicalBypassesEmbeddingPostgres`、`TestHybridLexicalFallbackWithTrgmFallbackCursorPostgres`、`TestHybridWorkerBudgetDeferralDoesNotConsumeAttemptsPostgres`、`TestHybridRuntimeZeroRolloutAndPrewarmGuardPostgres`、`TestHybridEmbeddingSettingsMismatchDegradesLexicalPostgres`、`TestHybridDeletePostAdvancesRevisionAndSnapshotExcludesPostgres`、`TestHybridDocumentQueryFailureFallsBackToLiteralPostgres`、`TestHybridDeadTaskMetricIsClearedAfterRequeuePostgres`、`TestHybridContentHashParityPostgres`（新增 `İSTANBUL`/希腊 final sigma/德语 ß）、全部 `TestPostSchema*`、`TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres`（旧 schema 清理完整移除 0060 对象）。
- 无角色库迁移验证：仅创建 `hnuhole_c`/`hnuhole_v` 角色的一次性 PG 集群运行 `TestPrivacyDatabaseDiagnosticsPostgres`：**PASS**（0060 可选角色动态 REVOKE；不再因缺少 `hnuhole_c_runtime` 失败）。
- 证据：`review-fix-verification.md`、`verification-summary.md`、`real-http-e2e-report.json`。

## 角色审计与 Goose 全量迁移

- `goose -dir migrations postgres <disposable-dsn> up`（Goose v3.22.1）：59 个迁移全量 up PASS。
- `infra/postgres/grant-community.sql`：PASS；`authlab/privacy-role-audit.sql -v party=c`：退出 0 PASS（含 0060 表/列/序列/函数与最小权限）。

## OpenAPI 与契约

- `PYTHONPATH=<pinned-python-validation> python3 packages/openapi/check-specs.py`：13 份 `*-api.yaml` 全部 **OpenAPI/contract passed**（新增 `X-Search-Explanation` 参数、rollout 0 说明、search-debug 路由说明、409 `SEARCH_NOT_PREWARMED`）。
- `python3 tools/check-community-text-contract.py`：**PASS（29 protected operations）**。

## Flutter/Dart

- `flutter analyze --no-pub`：PASS（No issues found）。
- `flutter test --no-pub test/post_models_test.dart test/post_search_test.dart test/post_api_test.dart`：**75 项 PASS**（含新增 `X-Search-Explanation` opt-in 头发送断言与 explanation 解析/拒绝测试）。
- 完整套件未在本轮重跑；此前同环境基线与分支均因存储/夹具环境失败（详见 `flutter-full-suite-comparison.md`）。

## 真实 bge-m3 离线评测与 v2 资产

- 旧 v1 资产 calibration/holdout 有 15 条归一化重复查询（paraphrase/colloquial/typo_pinyin 各 5 条）；已归档于 `search-eval-assets-v1/`。新 `search-eval-v2` 用同主题不同措辞替换 15 条 holdout 查询，生成器增加同/跨 split 重叠检测；语料未改，calibration 90 / holdout 60 跨 split 重叠 **0**；manifest `queriesSha256=abe4f474c3384685249acee815586a7afe52338aa171e5591febde0de3f4a815`。
- 新资产上重新校准（仅 calibration）冻结 Dmax=0.45、RRF k=60、等权；新 holdout 验收：总体 nDCG@10 `0.3333→0.4858`、nDCG@20 `0.3333→0.5041`、Recall@50 `0.3333→0.6667`、MRR@10 `0.3333→0.4503`、零结果率 `0.667→0.333`；paraphrase/colloquial nDCG@10 `0→0.4971/0.4174`、Recall@50 `0→1.0/1.0`；exact/identifier nDCG@10/Recall@50 `1.0` 且不退化率 `1.0`；garbage 无关率 `0`；semCount 均值 `5.53`；typo_pinyin 仍 `0`（阶段二范围）。真实模型小语料 ANN Recall@50 `0.999867`（真实 HTTP bge-m3）；100k ANN `0.951667`（明确标记 `mock-local-approximation`，非真实模型大语料测量）。
- mock 模式回归与既有 `offline-eval-report.json` 一致（不覆盖）。
- 证据：`real-bge-m3-calibration-sweep.json`、`real-bge-m3-calibration.json`、`real-bge-m3-holdout.json`、`real-bge-m3-calibration-record.md`、`real-bge-m3-ollama-install.md`、`real-bge-m3-http-latency.json`。

## 真实 HTTP 端到端

- `TestHybridRealHTTPEmbeddingEndToEndPostgres`（env `SEARCH_REAL_HTTP_E2E=1`，一次性 PostgreSQL + 本地 Ollama bge-m3 HTTP）：3/3 场景 PASS；worker 写回 3 条 1024 维向量（4096/1024/2048/128 字节），`SearchPosts` 返回 `hybrid` 且语义命中，约 38ms；不可达端口 `embedding_error`、超时 `embedding_timeout` 均 `lexical_fallback`。证据：`real-http-e2e-report.json`。

## 历史性能与故障演练（前序轮已记录）

- 真实 PostgreSQL 100k 三轮性能（mock 稠密向量）：`accepted=true` PASS（`hybrid-perf-100k-report.json`）；`search-eval` mock 报告与 `search-perf` 报告（`offline-eval-report.json`、`perf-100k-report.json`）保持可用。
- 本地 stub 故障注入/回滚演练 7/7 PASS（`drill-report.json`）；本地 Ollama 真实 HTTP 降级 2 场景 PASS。

## 未执行 / 限制

- 外部托管 Embedding 供应商合规与外部供应商故障演练：不适用/未执行（本地 Ollama 验收；未使用桌面 OpenCode Key，未配置外部 API）。
- 本地 Ollama 冷加载约 43.9s，超过配置最大超时 5s；启用前需预热/保持 keep-alive。
- 真实生产硬件/真实模型 100k 性能未验证；100k 性能仍按 mock 稠密向量验收；100k 真实模型逐条调用按要求未执行。
- 运行时开关/灰度仅进程内存（多实例需协调）；后台 sign+i8 快照刷新节流 5s（显式 Refresh 强制；最终元数据/可见性查询过滤旧候选）；完整 Flutter 套件未重跑（既有环境失败，聚焦 75 项通过）。
- 生产部署/合并/推送：NOT_RUN（用户要求本地提交，主 Session 复核后再 update PR #57）。
