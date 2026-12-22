# SEARCH-REDESIGN-01 — 搜索相关度阶段一：基础可靠性与可评测的混合检索

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-redesign`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop`；未创建 PR
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户 2026-12-22 指令，按 `docs/design/search-relevance-phase1-requirements.md` 实现阶段一；只做阶段一；不 push、不建 PR、不合并、不部署；保留现有三份未跟踪 `docs/design` 文档；默认功能开关关闭；Embedding 使用可配置客户端与本地 mock/stub，不访问真实外部 API、不写真实密钥；按模板建立/更新本记录。2026-12-22 主 Session 复核后按返工清单继续修复（未推送、未合并、未部署）；本轮继续处理复核遗留项并本地提交。
- 需求确认：以阶段一需求文档为验收口径；保留不区分大小写字面子串、分类分组连续展示、游标分页、`sort=latest`/`postId` 既有行为；新增 `mode`、`X-Search-Mode`、可选解释字段均为向后兼容扩展；`enabled=false` 且 `workerEnabled=false` 时不配置向量表/不入队/Worker 不抢占任务，预热使用显式 `workerEnabled`；非开发/测试环境禁止 mock 配置残留（即使启动时 `enabled=false`），运行时开启 hybrid 再次校验环境与实际 Embedding 客户端。真实 Embedding 供应商合规、真实模型阈值校准、真实生产硬件性能口径未确认，列为待确认项，不以 mock 结果冒充真实模型验收。
- 更新日期：2026-12-22
- 状态：实现 已完成（阶段一 + 两轮复核返工；本轮代码提交 `0f1797fca53576a51e9603eec07657fba332fe7f`）；验证 分项：Go 构建/静态/单元/race、真实 PG 搜索与模式回归、角色审计与 Goose 全量迁移、OpenAPI/契约、Flutter 聚焦测试、离线评测、真实 PostgreSQL 100k 三轮性能、本地故障注入与回滚演练 PASS；真实模型校准与供应商合规 BLOCKED；真实外部供应商故障演练 BLOCKED；完整 Flutter 套件 FAIL（同环境基线 `aa6411c` 同样失败，属既有存储/夹具环境问题）；合并 未合并；发布 未发布

## 目标与范围

交付阶段一基础混合检索：字面检索真值不变；可配置 Embedding 客户端（默认本地 mock，可选 OpenAI 兼容 HTTP）、查询向量缓存/合并/超时/熔断/预算与降级；语义候选、距离阈值与持久化 ANN 预筛；RRF 融合与确定性并列规则；分类分组与游标会话绑定；向量内容 hash、任务状态机（pending/processing/retry/dead）、Worker 与回填/重排 CLI；结构化日志、进程内指标、告警与管理员调试接口；固定合成评测资产、离线评测与性能工具。

不包含阶段二及以后：查询理解/词典/拼音/错别字、Cross-Encoder 重排、评论/OCR/用户搜索、结构化筛选、独立检索引擎/向量库、多模态、A/B 平台与生产部署。

## 接口与依赖

- 接口：`POST /api/v1/post-search` 新增可选 `mode=hybrid|lexical`；所有搜索响应新增 `X-Search-Mode`（`hybrid`/`lexical_only`/`lexical_fallback`/`trgm_fallback`）；`PublicPostCard` 新增可选 `explanation`（`matchedFields`/`snippet`/`semantic`）；OpenAPI `packages/openapi/post-api.yaml`、`packages/openapi/moderation-api.yaml` 与移动端 `PostCard` 已同步。既有字段、错误码、搜索历史、分类分组、`sort=latest`、`postId` 行为不变。
- 新增管理接口（需现有审核 `ADMIN` 角色，写入审计表；已写入 OpenAPI 并测试）：`POST /api/v1/moderation/search-debug`、`POST /api/v1/moderation/search-rollout`、`POST /api/v1/moderation/search-metrics`。运行时开启配置校验失败返回 `400 SEARCH_CONFIGURATION_INVALID`，不修改状态、不写审计。
- 迁移：`services/api/migrations/0060_post_search_hybrid.sql`（向量设置/状态/向量/任务/调试审计表、规范化 hash 函数、写链路触发器、条件写回 RPC、配置 RPC、索引版本序列；向量表含 `embedding` float32、`embedding_i8` int8 粗排载荷、`embedding_i16` int16 重排载荷与 128 字节 `sign_bits` 预筛码）；`infra/postgres/grant-community.sql` 与 `services/api/authlab/privacy-role-audit.sql` 同步最小权限与审计清单。
- 运行时：`community.config.json` 新增可选 `search`、`searchRedis`；`search.enabled` 默认 `false`，`workerEnabled` 默认 `false`；`embeddingClient` 默认 `mock`（非 dev/test 环境即使 `enabled=false` 也拒绝 mock 配置残留；运行时开启再次按保存的环境与实际客户端校验）；密钥仅从权限文件/环境变量读取；Worker 随 C 进程启动但无活动开关时为空转。
- 基线：`origin/main` @ `aa6411c`；实现提交 `ba9081e879846db150842cd5f855c2b3c872da80`；首轮文档提交 `208b925`；首轮返工提交 `67bca59fd070d3b924f0fb05167756d6457ed93b`、`f6d0357`；本轮遗留项修复提交 `0f1797fca53576a51e9603eec07657fba332fe7f`（本任务记录随后的 docs 提交）。

## 验收标准

- 契约兼容：关闭开关或 `mode=lexical` 时与现网字面结果一致；`sort=latest` 与 `postId` 不经过语义；非法 `mode` 返回 `400 MALFORMED_REQUEST`；所有搜索响应带 `X-Search-Mode`；解释字段不改变旧客户端字段且通过严格 DTO 校验。
- 字面真值：大小写不敏感子串覆盖标题/正文/标签；精确标题/标签/编号保护；索引候选最终在当前可见内容上复核；字面主路径不可用时 `trgm_fallback` + 告警。
- 语义与融合：文档规范化 `标题\n标签\n正文` + 格式版本、码点截断；仅有效向量参与；查询向量校验与降级；距离阈值、候选池 200、RRF 等权 k=60 与确定性并列规则；分类分组连续、首屏组序固定。
- 会话一致：游标绑定账号/关键词/分类/排序/limit/模式/参数/模型/维度/索引版本/feed revision/内容 revision/ceiling/组序/边界；续页降级沿用绑定模式；不一致返回 `CURSOR_INVALID`。
- 向量生命周期：写链路事务内更新内容 hash 与任务；仅内容 hash 变化重算；删除/下架/隐藏立即使向量与任务失效；任务多实例租约/attempt 条件写回、指数退避+抖动、僵尸回收、dead 告警与重排；回填 CLI 支持批量/限速/dry-run/断点/幂等。
- 可观测与评测：结构化日志脱敏；指标与告警；管理员调试视图；固定合成评测集（150 查询、六类、qrels、calibration/holdout）与 100k 真实链路性能测试。

## 复核返工处理结果（首轮）

| 返工项 | 修复内容 | 验证结果 |
| --- | --- | --- |
| 1. 真实 PostgreSQL 回归与角色审计 | 更新 `community_posts_schema_test.go` 的 5 张新表与 3 个 SECURITY DEFINER 函数清单；更新 `privacy-role-audit.sql` 的 c_posts 表/列/序列/私有函数清单；更新 legacy fixture 清理逻辑移除 0060 对象（不绕过权限校验） | `run-feed-isolated.sh` 回归 0 FAIL；`privacy-role-audit.sql`（Goose 全量迁移 + grant-community.sql）退出 0 PASS；证据 `evidence/SEARCH-REDESIGN-01/verification-summary.md` |
| 2. 索引架构、revision 与真实性能 | 删除请求事务内全量向量/内存 LSH 重建；改为持久化 `sign_bits` + `embedding_i16`，Worker 后台预热 sign 快照，请求路径用快照 Hamming 预筛（≤5000）后读取候选 int16 重排；小语料 ≤4096 走精确扫描；序列 revision 用 `CASE WHEN is_called THEN last_value ELSE 0 END` | 架构与 revision 回归 PASS；首轮真实性能相对目标 FAIL，本轮继续优化后已达标（见下表） |
| 3. ANN Recall@50 报告 | 删除 `report.ANNRecallAt50 = 1` 硬编码与 exact-brute-force 注释；小语料与 100k 大语料均用生产预筛+int16 重排路径实测；`search-eval`/`search-perf` 输出真实值 | 小语料 Recall@50 0.9999；100k 合成语料 Recall@50 **0.9517 ≥ 0.95**；证据 `offline-eval-report.json`、`perf-100k-report.json` |
| 4. 默认 mock 与关闭开关的 Worker/配置 | 新增 `ValidateForEnvironment`、`workerEnabled` 显式预热开关；`enabled=false && workerEnabled=false` 时不配置向量表、不入队、Worker 不抢占/不回收；`enabled=true` 动态开启时执行 schema 校验与配置 | 单测与 DB 测试 PASS；本轮补强运行时开启环境/客户端复核（见下） |
| 5. 管理接口契约与测试 | `moderation-api.yaml` 新增 `searchDebug`/`setSearchRollout`/`readSearchMetrics` 路径与 schemas；补 HTTP 契约测试（鉴权/方法/非法输入/字段转发/不泄露关键词/disabled 拒绝）与 DB 管理员权限/审计测试 | `TestSearchAdminHTTPContract`、`TestHybridAdminDebugRolloutMetricsAndAuditPostgres` PASS；OpenAPI 13 份 PASS；`check-community-text-contract.py` 29 操作 PASS |
| 6. `isIdentifierKeyword` 范围过宽 | 收窄为仅含数字或大写代码标记的 ASCII 字母数字/编号（普通小写英文短词不再判为 identifier）；同步离线评测实现 | 单测 `TestHybridIdentifierKeywordNarrow` PASS；离线评测精确不退化率 1.0 |
| 7. 规范化一致性 | 新增 `TestHybridContentHashParityPostgres` 覆盖 ASCII/全角空格/不换行空格/分解 Unicode/emoji 码点截断/大小写与标签排序；修复 SQL 空白折叠未覆盖 Unicode 空白的问题 | 一致性测试 PASS |
| 8. 其他 | 运行说明写入候选池 200 与开关/架构/回滚；固定工具完整 OpenAPI 校验、Goose 全量迁移、Flutter analyze/聚焦测试已执行 | OpenAPI 13 份 PASS；Goose 全量 up PASS；Flutter analyze PASS、聚焦 31 项 PASS；完整 Flutter 套件 FAIL（基线同样失败，见下） |

## 本轮遗留项处理结果

| 遗留项 | 修复内容 | 验证结果 |
| --- | --- | --- |
| 1. 真实 PostgreSQL 100k 性能 FAIL 与测试口径 | ① 冷缓存改为**同一关键字查询**：每个冷样本前调用 `ClearSearchQueryCache()` 清空进程内查询向量缓存，不再拼接轮次/序号改变查询；报告新增 `cacheMissMethod`。② 门禁修复：`hybridPerfAcceptance` 统一计算阈值；`SEARCH_HYBRID_PERF=1` 且 `accepted=false` 时在 defer 中 `t.Errorf` 失败（仅显式 `SEARCH_HYBRID_PERF_DIAGNOSTIC=1` 诊断模式不失败）；新增 `TestHybridPerfAcceptanceGate`。③ 生产路径优化：持久化 `embedding_i8`，Worker 后台预热 `sign_bits + embedding_i8` 紧凑快照；请求路径 Hamming 预筛 5000 → int8 粗排 512 → 仅读取 512 条 `embedding_i16` 重排 → 仅对最多 400 条候选做元数据查询（拆分 rerank/metadata 查询）；字面候选查询与 Embedding/语义候选并发（两个只读事务各自复核 revision）；事务 `SET LOCAL plan_cache_mode=force_custom_plan`；标签包含/精确匹配合并为单次 `unnest` 扫描；`samplesPerRound=20`、3 轮固定环境 | 真实 PG 100k 三轮 **accepted=true PASS**（见下表）；`TestHybridPerfAcceptanceGate` PASS；`TestEmbeddingServiceClearCacheSameQueryMiss` PASS；`TestSignIndexCoarseTopIDsAndFallback` PASS |
| 2. 运行时开启绕过 `ValidateForEnvironment` | `PostConfig` 新增 `SearchEnvironment`，运行时服务器传入 `c.Environment`；启动时保存环境并在 `newSearchServices` 调用 `ValidateForEnvironment`（非 dev/test 即使 `enabled=false` 也拒绝 mock 配置残留）；`SetSearchRuntime`/`SetSearchRuntimeAudited` 开启前用保存环境 + 实际 Embedding 客户端类型再次校验，失败返回 `400 SEARCH_CONFIGURATION_INVALID`，且不修改开关、不配置向量表、不写审计（`SetSearchRuntimeAudited` 将校验移到审计写入之前）；HTTP 层映射该错误码为 400 | `TestHybridRuntimeEnableRejectsMockOutsideDevPostgres`（启动拒绝残留；运行时 `SetSearchRuntime` 与 `SetSearchRuntimeAudited` 均拒绝且状态/向量配置/审计不变）PASS；`TestSearchAdminHTTPContract` 新增 400 映射 PASS；`TestValidateForEnvironmentAndWorkerGate` 更新 PASS |
| 3. 故障注入与回滚演练 | 新增 `TestHybridFaultInjectionAndRollbackDrillsPostgres`：一次性 PostgreSQL + 本地 `httptest` stub + 本地 mock 演练 Embedding 超时、500、网络失败、Redis/缓存故障（回退 LRU）、预算耗尽、全局关闭（含旧 hybrid 游标 `CURSOR_INVALID` 与重新开启恢复）、请求级 `mode=lexical` 回退；输出 `drill-report.json` | 7 个演练子测试全部 **PASS**；真实外部供应商演练仍 **BLOCKED**（未配置、未访问） |
| 4. Flutter 完整套件 FAIL | 在同一环境复跑基线 `aa6411c` worktree 完整套件，与当前分支对照；聚焦搜索模型测试与 `flutter analyze` 重跑 | 当前 **1244 passed / 4 skipped / 172 failed**；基线 **1242 passed / 4 skipped / 173 failed**（同属 `Business storage unavailable`/超时环境失败）；聚焦 31 项 PASS、analyze PASS；证据 `flutter-full-suite-comparison.md`；完整套件仍需完整存储/设备环境复验 |
| 5. 任务记录与证据 | 更新运行说明、验证摘要、性能报告、故障演练报告、Flutter 对照证据；保留三份未跟踪 `docs/design` 文档未改动 | `docs/operations/search-relevance-phase1.md`、`docs/tasks/evidence/SEARCH-REDESIGN-01/*` 已更新；三份 `docs/design` 文档未写入 |

### 真实 PostgreSQL 100k 性能结果（三轮，20 样本/轮，单并发，WSL2 PostgreSQL 16.16，真实 SearchPosts + C Gate，mock 稠密向量）

证据：`docs/tasks/evidence/SEARCH-REDESIGN-01/hybrid-perf-100k-report.json`（代码提交 `0f1797f`；`accepted=true`；`cacheMissMethod="same keyword query with in-process query-vector cache cleared before each cold sample"`）。

| 场景 | 字面基线 p95 | 缓存命中 hybrid p95 | 冷缓存（同查询）hybrid p95 | 目标判定 |
| --- | --- | --- | --- | --- |
| selective_rare（稀有词） | 14.90ms | 30.83ms | 31.05ms | 命中 ≤基线+30ms（44.90ms）PASS；≤100ms PASS；冷缓存 ≤基线+250ms（264.90ms）PASS |
| selective_ascii（needle） | 13.03ms | 28.47ms | 27.55ms | 命中 ≤43.03ms PASS；≤100ms PASS；冷缓存 ≤263.03ms PASS |
| semantic_space（无字面空间词） | 6.96ms | 26.48ms | 25.85ms | 命中 ≤36.96ms PASS；≤100ms PASS；冷缓存 ≤256.96ms PASS |
| high_hit（高命中） | 766.34ms | 472.48ms | 453.76ms | 相对基线劣化 -38.3% ≤10% PASS |
| short（短词） | 608.43ms | 461.04ms | 451.78ms | 相对基线劣化 -24.2% ≤10% PASS |
| 合计（所有样本） | 604.94ms | 454.47ms | 436.71ms | — |

结论：真实 PostgreSQL 10 万行、3 轮、20 样本/轮固定环境下，选择性查询缓存命中/冷缓存、高命中与短词相对基线劣化全部达到要求，`accepted=true`，性能门禁 PASS；真实 Embedding 模型与真实生产硬件仍未验证（见阻碍）。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | `ba9081e` + `67bca59` + `0f1797fca53576a51e9603eec07657fba332fe7f` | 完成阶段一代码、迁移、CLI、OpenAPI、移动端模型、运行说明与两轮复核返工 |
| Go 格式/构建/静态检查 | `0f1797f`；WSL2 Ubuntu 24.04，Go 1.22.2 | 修改/新增 Go 文件 `gofmt -l` 无输出；`go build ./...`、`go vet ./...` PASS |
| Go 单元测试（无数据库） | `0f1797f` | `go test ./... -count=1` PASS（PG 集成测试无 DSN 时按既有机制跳过） |
| 单元竞态测试 | `0f1797f` | `go test -race ./internal/searchrelevance ./internal/posts -count=1` PASS |
| 真实 PostgreSQL 集成/回归 | `0f1797f`；一次性私有库 + 隔离脚本（`-race`） | `run-feed-isolated.sh` 搜索/模式/权限/演练回归 **44 顶层 PASS / 0 FAIL / 4 SKIP**（含子测试 74 PASS；SKIP 为 2 个 opt-in 性能测试与 2 个 Dart 探针）；证据 `verification-summary.md` |
| 角色审计 | `0f1797f`；Goose v3.22.1 全量 59 迁移 + grant-community.sql + `privacy-role-audit.sql` | Goose 全量 up PASS（`goose_db_version`=59）；grant PASS；audit 退出 0 PASS；证据 `verification-summary.md` |
| 离线评测（本地 mock） | `0f1797f`；固定合成资产 120 文档/150 查询/六类 | 工具执行 PASS：总体 nDCG@10 0.3333→0.4013，Recall@50 0.3333→0.4600，MRR@10 0.3333→0.3828，exact/identifier 精确不退化率 1.0，garbage 零结果率 1.0，ANN Recall@50 小语料 0.9999 / 100k 0.9517；证据 `offline-eval-report.json`。真实 Embedding 模型校准 BLOCKED |
| 合成性能工具（100k/3 轮/1024 维/单并发） | `0f1797f`；本地 mock 稠密向量 + 持久化投影模拟 | 工具执行 PASS：字面 p95 6.91ms，缓存命中 p95 50.56ms，冷缓存 p95 53.20ms，ANN Recall@50 0.9517；仅工具口径，不代表真实 SQL；证据 `perf-100k-report.json` |
| 真实 PostgreSQL 100k 性能 | `0f1797f`；WSL2 PG16.16，真实 SearchPosts+Gate，3 轮 20 样本/轮 | **PASS（accepted=true）**：选择性命中 26.48–30.83ms（≤基线+30ms 且 ≤100ms）、同查询冷缓存 25.85–31.05ms（≤基线+250ms）；高命中/短词相对基线劣化 -38.3%/-24.2%（≤10%）；证据 `hybrid-perf-100k-report.json` |
| 本地故障注入与回滚演练 | `0f1797f`；一次性 PG + httptest stub + 本地 mock | 7/7 子测试 PASS（超时、500、网络失败、Redis/缓存故障、预算耗尽、全局关闭/旧游标失效/恢复、请求级回退）；证据 `drill-report.json`；真实外部供应商 BLOCKED |
| OpenAPI/契约 | `0f1797f`；PyYAML 6.0.1 + openapi-spec-validator 0.9.0 | 全部 13 份 `*-api.yaml` 完整校验 PASS；`check-community-text-contract.py` PASS（29 操作） |
| 协作检查 | 提交前暂存区 | `python tools/check-collaboration.py --staged` PASS（策略检查） |
| Flutter/Dart | `0f1797f`；WSL Flutter 3.47.5 / Dart 3.13.4 | `flutter analyze --no-pub` PASS；聚焦 `post_models_test.dart` + `post_search_test.dart` 31 项 PASS；完整套件 FAIL（当前 1244/4/172；同环境基线 `aa6411c` 1242/4/173，属既有存储/夹具环境失败，证据 `flutter-full-suite-comparison.md`） |
| 真实外部供应商合规、真实模型评测、生产部署 | 未授权/未提供 | BLOCKED / NOT_RUN |

## 已实现 FR/NFR 映射（摘要）

- FR-1.1：`mode` 白名单/校验/优先级、`X-Search-Mode` 全响应头、可选 `explanation`、`sort=latest`/`postId` 绕过语义、错误语义保持。
- FR-1.2：保留字面子串与精确/包含层级；可配置权重且保持层级校验；精确标题/标签/编号（收窄后的字母数字编号）保护；最终 SQL 复核当前可见内容；文档索引不可用时 `trgm_fallback` + 告警。
- FR-1.3：配置化模型/维度/端点/密钥文件；固定文档格式、NFC/Unicode 空白折叠/标签排序/码点截断/格式版本 hash；可见性复核；有效向量匹配；查询缓存键、200ms 超时、向量校验；距离阈值、TopK、持久化 `sign_bits` Hamming 预筛 + `embedding_i8` 粗排（shortlist 512）+ `embedding_i16` 重排、真实 ANN Recall 报告、`sem_count`。
- FR-1.4：200 候选池、postId 去重、等权 RRF k=60 + 可配置精确保护、确定性并列规则、分类分组与首屏组序、内部排名不进入普通响应。
- FR-1.5：游标绑定扩展（模式/请求模式/参数模型索引 digest/融合分数/lastId，压缩编码保持 ≤1024）、降级模式续页、内容/索引/配置变化 `CURSOR_INVALID`、并发/权限最终复核。
- FR-1.6：触发器同事务内容 hash/任务、标签顺序等 hash 不变不重算、删除/隐藏立即失效、任务状态机/租约/attempt 条件写回、指数退避+抖动/上限/dead、僵尸回收、条件清理、Worker、回填 CLI（批量/限速/dry-run/断点/幂等）、向量滞后指标。
- FR-1.7：缓存键/TTL/Redis+LRU/损坏按未命中、singleflight 独立超时与有界并发、熔断三态、全局/账号预算与成本、降级矩阵、默认关闭/请求级/账号灰度/管理端动态切换、运行时环境与客户端再次校验。
- FR-1.8：命中字段/安全片段/语义标记、结构化脱敏日志、进程内指标快照与告警评估、管理员调试/指标接口与审计。
- FR-1.9：固定合成语料/查询/qrels/manifest（150 查询六类/校准留出）、线上字面基线模型、nDCG/Recall/MRR/不退化/乱码/零结果/ANN 指标、参数与报告、100k 真实链路性能测试、功能测试覆盖契约/权限/编辑删除/任务竞态/僵尸/dead/标签顺序/降级/游标/脱敏/Unicode 一致性/管理员审计。
- NFR-1/2/3/4/5/6/7/8：最终 SQL/Gate 可见性复核、仅可见已发布内容外发、日志与密钥脱敏、输入/向量校验、外部依赖失败降级、缓存/熔断/预算保护、OpenAPI/移动端模型/运行说明同步、Go 格式/构建/vet/单元/race/真实 PG 集成、可配置参数与回滚说明。

## 阻碍与下一步

- **真实 Embedding 模型与供应商合规（BLOCKED）**：当前按要求只用本地 mock/stub，未访问外部 API；需确认供应商、数据条款、密钥文件与真实模型后，在固定评测集校准 `maxCosineDistance`/权重/RRF 参数并冻结阈值，再复测真实模型下的性能与召回。
- **真实外部供应商故障演练（BLOCKED）**：超时/500/网络/预算耗尽/回滚已在本地 stub + 一次性 PostgreSQL 上演练通过（`drill-report.json`），但未对真实外部供应商端点执行；需在获得合规端点与密钥后补验。
- **完整 Flutter 套件（FAIL，环境/既有范围）**：当前分支 1244 passed / 4 skipped / 172 failed；同环境基线 `aa6411c` 1242 passed / 4 skipped / 173 failed，失败集中于 `Business storage unavailable` 与合成夹具超时；搜索相关 Dart 模型测试 31 项与 analyze 通过。需在具备完整存储/设备环境的主机复验完整套件。
- **生产部署/合并/推送**：按要求保持本地提交；PR、合并、部署、独立审查均未执行。
