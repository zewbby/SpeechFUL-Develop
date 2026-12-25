# PR #57 CI / pr-review 修复验证（2026-12-24）

基线：PR #57 head `d20690d`；修复提交见 `docs/tasks/SEARCH-REDESIGN-01.md` 本轮记录。环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（一次性私有库）；Ollama 0.40.25 + `bge-m3:latest`（1024 维，本地）；Flutter 3.47.5 / Dart 3.13.4；PyYAML 6.0.1 + openapi-spec-validator 0.9.0。本地提交，未 push/PR/合并/部署。

## CI 阻断修复

- `TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres`：`services/api/internal/authprivacyruntime/moderation_lifecycle_postgres_test.go` 旧 schema 清理完整移除 0060 的 2 个 trigger、7 个函数（含新 commit RPC 签名）、5 张表与序列；`TestPostSchemaPreModerationNeedsNoCleanupGrantPostgres` 继续通过 `removePreparedReadFixture` 清理。真实 PG 聚焦回归 PASS。
- `TestPrivacyDatabaseDiagnosticsPostgres` / 0060 迁移：`migrations/0060_post_search_hybrid.sql` 仅对 PUBLIC 无条件 REVOKE；`hnuhole_c_runtime`/`hnuhole_c_recovery`/`hnuhole_business` 用 `pg_roles` 存在性循环动态 REVOKE，保留角色存在时的最小权限。使用**无 runtime/recovery/business 角色**的一次性 PG 集群运行 `TestPrivacyDatabaseDiagnosticsPostgres` PASS（1.44s）；含角色时 Goose 全量 59 迁移 + grant + `privacy-role-audit.sql` PASS。

## 评测资产重复修复与重新验收

- `cmd/search-eval-gen` 修正：paraphrase/colloquial/typo_pinyin 的第 25 条（holdout）改用同主题但不同措辞的 5 组 alt 文本；生成器增加归一化后同 split 重复与 calibration/holdout 跨 split 重叠检测（失败即退出）。版本升级为 `search-eval-v2`；语料未改动；旧 v1 资产原样归档在 `search-eval-assets-v1/`。
- 新资产 manifest：version=`search-eval-v2`，corpusSha256=`45f258aea90ef41dab4dd0288011917ac05788cd650629118ff43d5102265468`，queriesSha256=`abe4f474c3384685249acee815586a7afe52338aa171e5591febde0de3f4a815`，qrelsSha256=`47afd8ad8a7c530d54da189f8452c2d776152d38f07317064bd96737ddda8c50`。calibration 90 / holdout 60 查询，归一化文本跨 split 重叠 0。
- 使用本地 Ollama bge-m3 重新完成校准（仅 calibration 90 查询，Dmax 0.25–0.80；权重/RRF k 扫参）与冻结后 holdout 验收。冻结参数仍为 `Dmax=0.45`、`lexicalWeight=1`、`semanticWeight=1`、`RRFK=60`、`semanticTopK=200`、`candidatePool=200`。
- 新 holdout（60 查询）：总体 nDCG@10 `0.3333→0.4858`，nDCG@20 `0.3333→0.5041`，Recall@50 `0.3333→0.6667`，MRR@10 `0.3333→0.4503`，零结果率 `0.667→0.333`；paraphrase nDCG@10 `0→0.4971`/Recall@50 `0→1.0`；colloquial nDCG@10 `0→0.4174`/Recall@50 `0→1.0`；exact/identifier nDCG@10/Recall@50 均 `1.0`、不退化率 `1.0`；garbage 无关率 `0`；semCount 均值 `5.53`；typo_pinyin 仍为 `0`（阶段二范围）。真实模型小语料 ANN Recall@50 `0.999867`（HTTP 真实 bge-m3）；100k 合成大语料 ANN `0.951667`（显式标记 `mock-local-approximation`）。证据：`real-bge-m3-calibration-sweep.json`、`real-bge-m3-calibration.json`、`real-bge-m3-holdout.json`、`real-bge-m3-calibration-record.md`。
- mock 模式回归：与既有 `offline-eval-report.json` 指标一致（不覆盖既有 mock 报告）。

## 其余 pr-review 项

- rolloutPercent=0：`searchrelevance.Config.Effective()` 删除 `Enabled && RolloutPercent==0 && no accounts -> 100` 推断；显式 0 无人 eligible（白名单仅白名单生效）。测试 `TestConfigDefaultsAndModePriority`、`TestHybridRuntimeZeroRolloutAndPrewarmGuardPostgres` PASS；OpenAPI/运行说明更新。
- explanation opt-in：默认响应剥离/不返回 `explanation`；请求头 `X-Search-Explanation: v1` 才返回（非法/重复返回 400）；`SearchQuery.IncludeExplanation`、HTTP strip、OpenAPI 参数、Flutter discovery 发 opt-in 头、Go/Dart 测试同步（Flutter 聚焦模型/搜索/API 共 75 项 PASS；`flutter analyze` PASS）。旧严格 DTO 语义在无 explanation 字段时保持通过。
- Unicode 规范化：Go 改用 `golang.org/x/text/cases` full lower（`cases.Lower(language.Und)`），与 SQL ICU lower 对齐；真实 PG 对照用例新增 `İSTANBUL`/`İ`/希腊 final sigma/德语 ß，`TestHybridContentHashParityPostgres` PASS。
- Worker 预算：`ErrEmbeddingBudget`/`ErrEmbeddingCircuit` 不再计失败 attempts，任务回到 pending（attempts-1、250ms 可用延迟、last_error=budget_exhausted/circuit_open）；默认 `WorkerBatch=8` ≤ 默认账号 QPS 10；新增 `TestHybridWorkerBudgetDeferralDoesNotConsumeAttemptsPostgres`（WorkerMaxAttempts=1、QPS=1）PASS。
- effectiveConfig DATA RACE：每次新建并复制 `RolloutAccountIDs` 切片；新增并发 `-race` 测试 `TestSearchServicesEffectiveConfigConcurrentRace` PASS；`go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy` PASS。
- Redis 启动故障：新增 `optionalSearchCache`：Ping 失败记录 `search_redis_unavailable_fallback_lru` 告警并返回 nil，社区回退 LRU，不阻止启动；新增 `TestOptionalSearchCacheRedisStartupFailureFallsBackToLRU` PASS。
- search-debug：`mode=lexical`、`sort=latest`、`postId` 走纯字面调试路径且不调用 Embedding；新增 `TestHybridAdminDebugLexicalBypassesEmbeddingPostgres`（stub client 调用数 0）PASS；OpenAPI 说明更新。
- lexical_fallback + trgm_fallback：`preparePostSearchBound` 在 `lexical_fallback` 会话中不再把排序模式覆盖为 trgm_fallback；续页保持词法排序且不重试 Embedding；新增 `TestHybridLexicalFallbackWithTrgmFallbackCursorPostgres` PASS。
- dead 任务指标：`RecordVectorTaskGauge` 覆盖当前 dead 队列数量（不再累加），`RecordVectorTaskEvent` 记录迁移；`RefreshSearchVectorMetrics` 使用 gauge；新增 `TestMetricsVectorDeadIsGauge`、`TestHybridDeadTaskMetricIsClearedAfterRequeuePostgres` PASS。
- 删除/下架与 revision：`refresh_post_search_embedding_state` 对 NOT FOUND 删除分支无条件 `nextval` revision（覆盖 ON DELETE CASCADE 已先删 state 的情况）；新增 `TestHybridDeletePostAdvancesRevisionAndSnapshotExcludesPostgres`（visibility→DELETED/删除向量/revision 推进/RefreshSignIndex 后快照不含该帖）PASS。
- 其他兜底：快照刷新对后台 Worker 节流 5 秒（显式 `RefreshSignIndex` 强制刷新）；`matchesVectorSettings` 校验客户端 model/dimension 与 DB settings/task，不一致时搜索降级 `embedding_config_mismatch`、worker 延迟任务而不写错向量（测试 `TestHybridEmbeddingSettingsMismatchDegradesLexicalPostgres` PASS）；`SetSearchRuntimeAudited` 启用前校验已预热（未 configured 返回 `409 SEARCH_NOT_PREWARMED`、不写审计/不改状态、不在 C Gate 内执行 configure；测试 PASS）；`X-Search-Mode` 覆盖提前失败/429 并加入 CORS expose，preflight 允许 `X-Search-Explanation`（HTTP 测试 PASS）；文档索引查询失败时字面/混合均回退全量字面扫描并标 `trgm_fallback`（`TestHybridDocumentQueryFailureFallsBackToLiteralPostgres` PASS）；exact boost 分数/排序断言补齐（`TestFusionDeterministicExactPriorityTieBreakAndGrouping` PASS）。

## 命令与结果

- `gofmt`（修改/新增 Go 文件）、`go build ./...`、`go vet ./...`、`go test ./... -count=1`：PASS。
- `go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy -count=1`：PASS。
- 聚焦真实 PG（`run-feed-isolated.sh` 模式 `^(TestHybrid.*|TestPostSchema.*|TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres)$`，`-race`）：**35 顶层 PASS / 0 FAIL / 2 SKIP**（SKIP 为 opt-in 性能测试与真实 HTTP e2e 默认跳过；后者用 env 单独实跑 3/3 PASS）。
- 无角色库 `TestPrivacyDatabaseDiagnosticsPostgres`：PASS；含角色 Goose v3.22.1 全量 **59** 迁移 + grant-community.sql + `privacy-role-audit.sql`：PASS。
- OpenAPI：13 份规范全部 PASS；`check-community-text-contract.py`：PASS（29 operations）。
- Flutter：`flutter analyze --no-pub` PASS；`post_models_test.dart` + `post_search_test.dart` + `post_api_test.dart` **75 项 PASS**。
- 真实 HTTP e2e（env `SEARCH_REAL_HTTP_E2E=1` + 本地 Ollama bge-m3）：3/3 场景 PASS，证据 `real-http-e2e-report.json`。
- 未执行/说明：外部托管供应商合规与外部供应商故障演练未执行（本地 Ollama 验收）；真实生产硬件/真实模型 100k 性能未测（100k 仍按 mock 稠密向量）；完整 Flutter 套件未在本轮重跑（此前同环境基线同样因存储/夹具环境失败，聚焦 75 项已覆盖本轮 Dart 改动）；生产部署/合并/推送未执行。
