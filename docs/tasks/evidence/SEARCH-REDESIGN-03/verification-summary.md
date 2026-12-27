# SEARCH-REDESIGN-03 阶段三验证摘要（2026-12-27）

被测代码：分支 `codex/feat/search-scope-feedback`，基线 `origin/main @ 2f95629` 的本地等价提交 `85f5bc0`（远端 fetch 连接被重置，按用户指令创建 Worktree）。实现与证据提交清单见任务记录 `docs/tasks/SEARCH-REDESIGN-03.md` 与 `git log`；最终验证绑定最终提交 SHA（证据文档随最终提交更新）。

环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（隔离一次性私有库、私有 socket）；Goose v3.22.1；本地用户目录解包 Tesseract 5.3.4（`chi_sim`/`eng`，未提交二进制/训练数据）；Flutter/Dart SDK（镜像源临时 `pub get`，随后恢复 `pubspec.lock`，未提交依赖锁变更）；真实外部托管模型/OCR API 未授权、未调用，真实线上 A/B/影子流量未执行（NOT_RUN）。

## 1. 静态检查、构建、测试与契约

- Go：改动/新增文件 `gofmt -l` 无输出；`go build ./...`、`go vet ./...`、`go test ./... -count=1` 全部通过。
- Race：`go test -race ./internal/searchrelevance ./internal/postmedia ./internal/posts ./internal/authprivacyhttp -run 'TestPhase3|TestPostSearchHTTPContract|TestSearchAdmin|TestOCR|TestSanitize|TestLocalTesseract' -count=1` 通过（`internal/authprivacy` 竞态聚焦见 §3 说明/或 `go test -race` 相关 PG 测试）。
- OpenAPI：`python packages/openapi/check-specs.py` 13/13 份 `*-api.yaml` 通过；`python tools/check-community-text-contract.py` 通过 **33 protected operations**（新增 suggest/user-search/comment-search 后更新契约计数）；`tools/tests/test_community_text_contract.py` 同步更新为 `(33, 9, 2)`。
- Flutter/Dart：`flutter test --no-pub test/post_models_test.dart` **11 tests passed**（新增 phase3 可选 `reasons/snippetSource/ocrSnippet` 与 `facets` 解析/拒绝非法值兼容测试；使用镜像源 pub get 后恢复 `pubspec.lock`，无 Dart 依赖/锁提交）。

## 2. 真实 PostgreSQL 集成、迁移、权限与审计

- **PG 回归（隔离一次性库，真实迁移 + C Gate）**：最终代码 `75004e7`，模式 `^(TestPhase3.*|TestPhase2.*|TestHybrid.*|TestPostSchema.*|TestPostSearch.*|TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres|TestFeedGooseFreshAndUpgradePostgres)$`：**88 顶层 PASS / 0 FAIL / 2 SKIP**（SKIP 为 opt-in 的 `TestHybridSearchPerformancePostgres`（单独执行见 §5）与 `TestHybridRealHTTPEmbeddingEndToEndPostgres`）。首轮发现 2 个历史 schema fixture 因新增 0065/0066 触发器/函数依赖 `posts.tags` 无法删列，已扩展测试夹具清理 phase3 对象并复跑通过；最终全量无 FAIL。全部 Phase3 四个 PG 测试、HTTP 合约测试、历史 fixture 与 Phase1/2 回归均通过。
  - `TestPhase3FiltersFacetsReasonsUserSearchAndInsightsPostgres`：时间范围/精确标签/有图筛选、隐藏帖排除、分面计数、游标筛选绑定与篡改拒绝、opt-in 原因标签/snippet source、旧解释字段不泄漏 reasons、用户搜索公开投影/无帖排除/分页/拉黑、零结果趋势与候选池异步写入、dashboard/noClick、review→promote 词典发布与审计、export_eval 脱敏聚合、prefix suggest 聚合、debug export/filteredCandidates/sources + `export_diagnostics` 审计。
  - `TestPhase3CommentSearchVisibilityCursorAndInvalidationPostgres`：评论/回复命中卡片与所属帖子/根楼层/片段、postId/channelId 过滤、游标绑定与关键字篡改拒绝、隐藏帖/恢复、回复删除、根隐藏/恢复楼层失效、作者拉黑/解除、sort=latest。
  - `TestPhase3OCRSearchCorrectionReprocessAndInvalidationPostgres`：fake OCR worker 入队/处理/提交、OCR-only 帖子搜索与 `sources/ocrSnippet/snippetSource`、status/list/correct/reprocess、修正后旧文本不再命中/新文本命中、重识别覆盖恢复、隐藏后文档删除且修正/重识别 404、恢复重跑、删除帖失效。
  - `TestPhase3IndexVersioningShadowSwitchRollbackExportImportPostgres`：v1 active、v2 shadow 注册/回填/版本化 worker/幂等、影子评估报告覆盖 phase2 全套字段且 passed=true、导出、切换 v2 后旧游标 `CURSOR_INVALID`、删光 v2 向量后 hybrid semCount=0（证明无 v1/v2 混用）、回滚 v1 后旧 v2 游标失效且 semCount>0、v2 cleanup 退役并清空数据、v3 注册+导入导出向量覆盖率 100%、未评测切换 409、审计行覆盖全部 index 动作。
- **Goose 全量迁移**：隔离一次性 PG 执行 `goose ... up` 成功到 **66**；`SELECT count(*),max(version_id) FROM public.goose_db_version` = `66,66`；`goose down` 执行 0066 被显式 `RAISE EXCEPTION` 拒绝，ledger 仍为 66。
- **最小权限/角色审计**：应用 `infra/postgres/grant-community.sql` 后执行 `services/api/authlab/privacy-role-audit.sql -v party=c` 通过（AUDIT_OK，无 operational role 越权异常）；runtime 角色 `SET ROLE hnuhole_c_runtime` 可读 `post_search_ocr_documents/post_search_query_trends/post_search_index_versions` 等新表；`TestPostSchemaRestrictedRuntimePrivilegesPostgres` 等 schema/权限测试通过；`community_posts_schema_test.go` 关系清单与 SECURITY DEFINER 白名单已同步阶段三对象。
- **删除/隐藏传播**：评论与 OCR 触发器的隐藏/恢复/删除/擦除失效由上述 PG 测试覆盖；OCR 源 digest/租约条件提交防止 stale 任务复活。

## 3. 离线评测资产与指标

- 冻结资产哈希：`asset-sha256.json` 记录阶段一/二既有资产、`search-eval-phase3-comments-v1`（新增评论评测资产）与 `ocr-samples-v1`（10 张冻结中文样图 + manifest）原始字节 SHA-256。既有 phase2 资产内容未修改；所有加载器校验 manifest SHA（LF 规范化）与校准/留出归一化文本不重叠。
- 回归离线评测（本地确定性 mock embedding 16 维 + 本地重排 stub，无外部 API）：
  - `offline-phase2-v2-mock-calibration.json`：`search-eval-phase2-v2` calibration allPass=true，phase2 overall nDCG@10=0.6737 / Recall@50=0.7442。
  - `offline-phase2-v2-mock-holdout.json`：holdout allPass=true，phase2 overall nDCG@10=0.7024 / Recall@50=0.7845。
  - `offline-combined-v1-mock-holdout.json`：`search-eval-combined-v1` holdout allPass=true，phase2 overall nDCG@10=0.5887 / Recall@50=0.7662。
  - 说明：mock 指标仅用于回归/可复现性；阶段二真实 bge-m3 指标见 `SEARCH-REDESIGN-02` 证据，本轮未改评测算法/阈值。
- 评论搜索冻结基线（`TestPhase3CommentSearchOfflineEvalHoldsFrozenAssets` → `comments-offline-report.json`）：`search-eval-phase3-comments-v1`（12 评论 / 10 查询，calibration 5 / holdout 5）：calibration nDCG@10 **0.9336** / Top-10 hit **1.0** / zero 0；holdout nDCG@10 **0.5835** / Top-10 hit **0.6** / zero 2；all nDCG@10 0.7585 / hit 0.8 / zero 2。测试拒绝资产 SHA 不匹配及校准/留出归一化文本重叠；holdout 低分来自无同义词扩展的纯字面评论查询（q7/q9 为冻结留出中的改写/组合查询），如实保留并作为未来阶段改进基线。
- OCR 真实本地引擎样本（`ocr-local-tesseract-report.json`，`POST_OCR_TESSERACT_BIN` 指向用户目录 Tesseract 5.3.4 wrapper，`chi_sim+eng`）：10 张冻结样图（教材封面/通知/表格）整体字符准确率 **0.9498（94.98%）≥ 0.85 门槛**；逐样本 0.6667–1.0（`table-prices` 表格线干扰 0.6667，`cover-physics` 0.8696，其余 ≥0.9211 或 1.0）。真实引擎仅本地用户目录环境；无引擎 CI/环境测试 `SKIP`（文件/Sanitize 测试仍运行）。

## 4. 权限/隐私/回退复核

- 所有新增搜索/评论/OCR/用户接口在最终 `withPostSession` C Safety Gate 事务内查询/投影；无原始查询/正文/密钥进入普通日志（日志仅长度/模式/计数；管理端审计记录 query SHA-256/细节哈希/动作）。
- 反馈趋势/候选仅保存归一化词+哈希+日聚合，无账号/会话/正文；suggest 仅返回达到阈值的聚合词；export_eval 明确 `privacy` 字段且无账号/会话。
- 旧客户端缺省响应不变：`filters/includeFacets`、`X-Search-Reasons`、新字段都在缺省请求中剥离（HTTP 合约测试断言 `facets/reasons/explanation` 不出现）；原 `PostSearchInput`/`FeedPage`/`PostSearchExplanation` 现有字段语义未变。
- 回退：所有阶段三能力默认关闭；请求级 `mode=lexical`、`sort=latest` 保持原行为；索引版本 switch/rollback 使旧游标 `CURSOR_INVALID`；OCR/评论/索引失败路径与重试见运行说明。
- 真实外部托管模型 API：未配置/未调用（NOT_RUN）；本地 mock 仅测试/影子评估。
- 真实线上 A/B/影子流量：NOT_RUN（无授权/无线上环境）。

## 5. 固定 10 万 PostgreSQL 性能复跑

代码版本/环境：最终代码提交 `75004e7`（`codex/feat/search-scope-feedback`）；WSL2 Ubuntu 24.04、Go 1.22.2、PostgreSQL 16.16 隔离一次性库、Goose v3.22.1；命令 `FEED_TEST_PATTERN='^TestHybridSearchPerformancePostgres$' SEARCH_HYBRID_PERF=1 SEARCH_PHASE2_PERF=1 SEARCH_HYBRID_PERF_OUTPUT=.../phase3-perf-100k-report.json sh services/api/authlab/run-feed-isolated.sh`；运行耗时 **762.43s，PASS**（`PERF_EXIT=0`）。

证据：`phase3-perf-100k-report.json`（247,326 bytes，含 **1620** 条逐样本 `rawSamples`；`rows=100000`、`accepted=true`、`phase2Accepted=true`、`latestAccepted=true`）。使用 mock 稠密向量 + 本地重排 stub（非真实神经模型/生产硬件），所有阶段三新能力默认关闭，测量默认阶段一/二路径无回归：

- 阶段一：literal p50 **9.71ms** / p95 **485.46ms**；cache hit p50 25.52ms / p95 **466.34ms**；cache miss p50 24.57ms / p95 **456.83ms**。
- 阶段二：cache hit p50 51.53ms / p95 **461.26ms**；cache miss p50 51.44ms / p95 **461.50ms**；`phase2Accepted=true`（hit p95 ≤ max(阶段一 literal 485.46, hit 466.34)+150ms）。
- `sort=latest`：lexical p50 449.44ms / p95 **486.77ms** vs phase2 p50 454.33ms / p95 **491.99ms**；`latestAccepted=true`。
- 说明：阶段三新增的筛选/分面/评论/OCR/索引版本能力全部为显式 opt-in 且默认关闭，本复跑验证其对默认搜索 SQL/性能无回归；启用新范围的大规模 p95 预算尚未在固定 10 万集上单独冻结（见任务记录阻碍）。


## 6. 汇总判定

| 验收目标 | 结果 | 依据 |
| --- | --- | --- |
| 静态/构建/单测/契约 | **PASS** | gofmt/build/vet/test/race；OpenAPI 13/13；contract 33 ops；Flutter 11 tests |
| 真实 PG 迁移/权限/审计/集成 | **PASS** | 隔离 PG 全量回归 88 PASS/0 FAIL/2 SKIP；Goose 66 + Down 拒绝；privacy-role-audit AUDIT_OK；runtime probe |
| 评论离线评测冻结资产 | **PASS（基线冻结）** | `comments-offline-report.json`；calibration/holdout 指标与重叠/SHA 校验 |
| OCR 真实本地引擎准确率 | **PASS（本地真实 Tesseract）** | `ocr-local-tesseract-report.json` 整体 94.98% ≥85%；无引擎 CI SKIP |
| 10 万 PG 性能 | **PASS** | `phase3-perf-100k-report.json`：accepted/phase2Accepted/latestAccepted=true，rows=100000，rawSamples=1620；literal p95 485.46ms / phase2 hit p95 461.26ms / latest lexical p95 486.77ms |
| 结构化/评论/OCR/用户/反馈/索引/可解释性功能 | **PASS** | §2 四个 Phase3 PG 测试 + HTTP 测试 |
| 真实线上 A/B/影子流量 / 真实神经模型 / 外部 API | **NOT_RUN** | 未授权/未配置 |
| 合并/发布 | **未合并/未发布** | 仅本地提交 |
