# SEARCH-REDESIGN-01 — 搜索相关度阶段一：基础可靠性与可评测的混合检索

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-redesign`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop`；未创建 PR
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户 2026-12-22 指令，按 `docs/design/search-relevance-phase1-requirements.md` 实现阶段一；只做阶段一；不 push、不建 PR、不合并、不部署；保留现有三份未跟踪 `docs/design` 文档；默认功能开关关闭；Embedding 使用可配置客户端与本地 mock/stub，不访问真实外部 API、不写真实密钥；按模板建立/更新本记录。2026-12-22 主 Session 复核后按返工清单继续修复（未推送、未合并、未部署）。
- 需求确认：以阶段一需求文档为验收口径；保留不区分大小写字面子串、分类分组连续展示、游标分页、`sort=latest`/`postId` 既有行为；新增 `mode`、`X-Search-Mode`、可选解释字段均为向后兼容扩展；`enabled=false` 且 `workerEnabled=false` 时不配置向量表/不入队/Worker 不抢占任务，预热使用显式 `workerEnabled`；非开发/测试环境禁止 `enabled=true` + mock。真实 Embedding 供应商合规、真实模型阈值校准、真实生产硬件性能口径未确认，列为待确认项，不以 mock 结果冒充真实模型验收。
- 更新日期：2026-12-22
- 状态：实现 已完成（阶段一 + 复核返工修复，修复提交 `67bca59fd070d3b924f0fb05167756d6457ed93b`）；验证 分项：核心功能/真实 PG 集成/角色审计/OpenAPI/Flutter 聚焦 PASS，真实 PG 100k 性能相对目标 FAIL，真实模型校准与供应商合规 BLOCKED，真实故障演练与部署 NOT_RUN；合并 未合并；发布 未发布

## 目标与范围

交付阶段一基础混合检索：字面检索真值不变；可配置 Embedding 客户端（默认本地 mock，可选 OpenAI 兼容 HTTP）、查询向量缓存/合并/超时/熔断/预算与降级；语义候选、距离阈值与持久化 ANN 预筛；RRF 融合与确定性并列规则；分类分组与游标会话绑定；向量内容 hash、任务状态机（pending/processing/retry/dead）、Worker 与回填/重排 CLI；结构化日志、进程内指标、告警与管理员调试接口；固定合成评测资产、离线评测与性能工具。

不包含阶段二及以后：查询理解/词典/拼音/错别字、Cross-Encoder 重排、评论/OCR/用户搜索、结构化筛选、独立检索引擎/向量库、多模态、A/B 平台与生产部署。

## 接口与依赖

- 接口：`POST /api/v1/post-search` 新增可选 `mode=hybrid|lexical`；所有搜索响应新增 `X-Search-Mode`（`hybrid`/`lexical_only`/`lexical_fallback`/`trgm_fallback`）；`PublicPostCard` 新增可选 `explanation`（`matchedFields`/`snippet`/`semantic`）；OpenAPI `packages/openapi/post-api.yaml`、`packages/openapi/moderation-api.yaml` 与移动端 `PostCard` 已同步。既有字段、错误码、搜索历史、分类分组、`sort=latest`、`postId` 行为不变。
- 新增管理接口（需现有审核 `ADMIN` 角色，写入审计表；已写入 OpenAPI 并测试）：`POST /api/v1/moderation/search-debug`、`POST /api/v1/moderation/search-rollout`、`POST /api/v1/moderation/search-metrics`。
- 迁移：`services/api/migrations/0060_post_search_hybrid.sql`（向量设置/状态/向量/任务/调试审计表、规范化 hash 函数、写链路触发器、条件写回 RPC、配置 RPC、索引版本序列；向量表含 `embedding` float32、`embedding_i16` 重排载荷与 128 字节 `sign_bits` 预筛码）；`infra/postgres/grant-community.sql` 与 `services/api/authlab/privacy-role-audit.sql` 同步最小权限与审计清单。
- 运行时：`community.config.json` 新增可选 `search`、`searchRedis`；`search.enabled` 默认 `false`，`workerEnabled` 默认 `false`；`embeddingClient` 默认 `mock`（非 dev/test 环境启用时配置校验拒绝 mock）；密钥仅从权限文件/环境变量读取；Worker 随 C 进程启动但无活动开关时为空转。
- 基线：`origin/main` @ `aa6411c`；实现提交 `ba9081e879846db150842cd5f855c2b3c872da80`；文档提交 `208b925`；返工修复提交 `67bca59fd070d3b924f0fb05167756d6457ed93b`。

## 验收标准

- 契约兼容：关闭开关或 `mode=lexical` 时与现网字面结果一致；`sort=latest` 与 `postId` 不经过语义；非法 `mode` 返回 `400 MALFORMED_REQUEST`；所有搜索响应带 `X-Search-Mode`；解释字段不改变旧客户端字段且通过严格 DTO 校验。
- 字面真值：大小写不敏感子串覆盖标题/正文/标签；精确标题/标签/编号保护；索引候选最终在当前可见内容上复核；字面主路径不可用时 `trgm_fallback` + 告警。
- 语义与融合：文档规范化 `标题\n标签\n正文` + 格式版本、码点截断；仅有效向量参与；查询向量校验与降级；距离阈值、候选池 200、RRF 等权 k=60 与确定性并列规则；分类分组连续、首屏组序固定。
- 会话一致：游标绑定账号/关键词/分类/排序/limit/模式/参数/模型/维度/索引版本/feed revision/内容 revision/ceiling/组序/边界；续页降级沿用绑定模式；不一致返回 `CURSOR_INVALID`。
- 向量生命周期：写链路事务内更新内容 hash 与任务；仅内容 hash 变化重算；删除/下架/隐藏立即使向量与任务失效；任务多实例租约/attempt 条件写回、指数退避+抖动、僵尸回收、dead 告警与重排；回填 CLI 支持批量/限速/dry-run/断点/幂等。
- 可观测与评测：结构化日志脱敏；指标与告警；管理员调试视图；固定合成评测集（150 查询、六类、qrels、calibration/holdout）与 100k 真实链路性能测试。

## 复核返工处理结果

| 返工项 | 修复内容 | 验证结果 |
| --- | --- | --- |
| 1. 真实 PostgreSQL 回归与角色审计 | 更新 `community_posts_schema_test.go` 的 5 张新表与 3 个 SECURITY DEFINER 函数清单；更新 `privacy-role-audit.sql` 的 c_posts 表/列/序列/私有函数清单；更新 legacy fixture 清理逻辑移除 0060 对象（不绕过权限校验） | `run-feed-isolated.sh`（`FEED_TEST_PATTERN="^(TestHybrid.*|TestPostSchema.*|TestFeedPostSearch.*|TestRealHTTPSPostSearch.*)$"`，WSL2 PG16.16 + Goose v3.22.1）64 PASS / 0 FAIL / 2 SKIP（Dart 探针缺失）；`privacy-role-audit.sql`（goose 全量 60 迁移 + grant-community.sql）PASS；证据 `evidence/SEARCH-REDESIGN-01/verification-summary.md` |
| 2. 索引架构、revision 与真实性能 | 删除请求事务内全量向量/内存 LSH 重建；改为持久化 `sign_bits` + `embedding_i16`，Worker 后台预热 sign 快照，请求路径用快照 Hamming 预筛（≤5000）后仅读取候选 int16 重排；小语料 ≤4096 走精确扫描；快照未就绪仅读取紧凑 sign 码；序列 revision 用 `CASE WHEN is_called THEN last_value ELSE 0 END` 修复初始值（新增回归测试） | 架构与 revision 回归 PASS；真实 PostgreSQL 100k 三轮测试已执行但**相对性能目标 FAIL**（见下表），证据 `hybrid-perf-100k-report.json` |
| 3. ANN Recall@50 报告 | 删除 `report.ANNRecallAt50 = 1` 硬编码与 exact-brute-force 注释；小语料与 100k 大语料均用生产预筛+int16 重排路径实测；`search-eval`/`search-perf` 输出真实值 | 固定 120 篇评测小语料 Recall@50 0.9999；100k 合成语料（12 条固定查询，本地 mock 稠密向量）Recall@50 **0.9517 ≥ 0.95**；证据 `offline-eval-report.json`、`perf-100k-report.json` |
| 4. 默认 mock 与关闭开关的 Worker/配置 | 新增 `ValidateForEnvironment`：非 dev/test 环境 `enabled=true`+mock 配置失败；新增 `workerEnabled` 显式预热开关；`enabled=false && workerEnabled=false` 时不配置向量表、不入队、Worker 不抢占/不回收；`enabled=true` 动态开启时执行 schema 校验与配置 | 单测 `TestValidateForEnvironmentAndWorkerGate`、DB 测试 `TestHybridDisabledConfigDoesNotConfigureOrEnqueuePostgres` PASS |
| 5. 管理接口契约与测试 | `moderation-api.yaml` 新增 `searchDebug`/`setSearchRollout`/`readSearchMetrics` 路径与 schemas；补 HTTP 契约测试（鉴权/方法/非法输入/字段转发/不泄露关键词/disabled 拒绝）与 DB 管理员权限/审计测试 | `TestSearchAdminHTTPContract`、`TestHybridAdminDebugRolloutMetricsAndAuditPostgres` PASS；完整 OpenAPI 13 份规范 PASS；`check-community-text-contract.py` 29 操作 PASS |
| 6. `isIdentifierKeyword` 范围过宽 | 收窄为仅含数字或大写代码标记的 ASCII 字母数字/编号（普通小写英文短词不再判为 identifier）；同步离线评测实现 | 单测 `TestHybridIdentifierKeywordNarrow` PASS；离线评测精确不退化率 1.0 |
| 7. 规范化一致性 | 新增 `TestHybridContentHashParityPostgres` 覆盖 ASCII/全角空格/不换行空格/分解 Unicode/emoji 码点截断/大小写与标签排序；修复 SQL 空白折叠未覆盖 Unicode 空白的问题 | 一致性测试 PASS |
| 8. 其他 | 运行说明写入候选池 200 与开关/架构/回滚；固定工具完整 OpenAPI 校验、Goose 全量迁移、Flutter analyze/聚焦测试已执行 | OpenAPI 13 份完整校验 PASS；Goose 60 迁移全量 up PASS；Flutter analyze PASS、`post_models_test.dart` + `post_search_test.dart` 31 项 PASS；完整 Flutter 套件 FAIL（71 项存储/夹具环境失败，非本次搜索改动范围，详见阻碍） |

### 真实 PostgreSQL 100k 性能结果（三轮，单并发，WSL2 PostgreSQL 16.16，真实 SearchPosts + C Gate，mock 稠密向量）

证据：`docs/tasks/evidence/SEARCH-REDESIGN-01/hybrid-perf-100k-report.json`（实现提交 `67bca59`）。

| 场景 | 字面基线 p95 | 缓存命中 hybrid p95 | 冷缓存 hybrid p95 | 目标判定 |
| --- | --- | --- | --- | --- |
| selective_rare（稀有词） | 15.32ms | 80.99ms | 100.72ms | 绝对值 ≤100ms PASS；相对基线+30ms（≤45.32ms）FAIL；冷缓存 ≤基线+250ms PASS |
| selective_ascii（needle） | 13.71ms | 76.59ms | 75.93ms | 绝对值 ≤100ms PASS；相对基线+30ms（≤43.71ms）FAIL；冷缓存 PASS |
| semantic_space（无字面空间词） | 7.21ms | 70.14ms | 70.87ms | 绝对值 ≤100ms PASS；相对基线+30ms（≤37.21ms）FAIL；冷缓存 PASS |
| high_hit（高命中） | 523.08ms | 738.03ms | 70.09ms | 相对基线劣化 41% > 10% FAIL |
| short（短词） | 534.20ms | 749.40ms | 695.30ms | 相对基线劣化 40% > 10% FAIL |

结论：真实 PG 100k 选择性查询绝对 p95 达标（70–81ms ≤100ms）、冷缓存预算达标，但相对基线与高命中/短词劣化目标未达标，**性能验收 FAIL**；不以合成内存工具结果替代。主要耗时在候选 int16 向量读取/重排与高命中字面候选路径。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | `ba9081e` + `67bca59fd070d3b924f0fb05167756d6457ed93b` | 完成阶段一代码、迁移、CLI、OpenAPI、移动端模型、运行说明与返工修复 |
| Go 格式/构建/静态检查 | `67bca59`；WSL2 Ubuntu 24.04，Go 1.22.2 | `gofmt`、`go build ./...`、`go vet ./...` PASS |
| Go 单元测试（无数据库） | `67bca59` | `go test ./... -count=1` PASS（PG 集成测试无 DSN 时按既有机制跳过） |
| 单元竞态测试 | `67bca59` | `go test -race ./internal/searchrelevance ./internal/posts -count=1` PASS |
| 真实 PostgreSQL 集成/回归 | `67bca59`；一次性私有库 + Goose v3.22.1 全量迁移 | `run-feed-isolated.sh` 搜索/模式/权限回归 64 PASS / 0 FAIL / 2 SKIP（Dart 探针缺失）；证据 `verification-summary.md` |
| 角色审计 | `67bca59`；Goose 60 迁移 + grant-community.sql + `privacy-role-audit.sql` | PASS（`ROLE_AUDIT_PASS`）；证据 `verification-summary.md` |
| 离线评测（本地 mock） | `67bca59`；固定合成资产 120 文档/150 查询/六类 | 工具执行 PASS：总体 nDCG@10 0.3333→0.4013，Recall@50 0.3333→0.4600，exact/identifier 精确不退化率 1.0，garbage 零结果率 1.0，ANN Recall@50 小语料 0.9999 / 100k 0.9517；证据 `offline-eval-report.json`。真实 Embedding 模型校准 BLOCKED |
| 合成性能工具（100k/3 轮/1024 维/单并发） | `67bca59`；本地 mock 稠密向量 + 持久化投影模拟 | 工具执行 PASS：字面 p95 5.77ms，缓存命中 p95 33.17ms，冷缓存 p95 32.15ms，ANN Recall@50 0.9517；仅工具口径，不代表真实 SQL；证据 `perf-100k-report.json` |
| 真实 PostgreSQL 100k 性能 | `67bca59`；WSL2 PG16.16，真实 SearchPosts+Gate | **FAIL**（相对基线与高命中/短词劣化未达标；选择性绝对值 ≤100ms PASS）；证据 `hybrid-perf-100k-report.json` |
| OpenAPI/契约 | `67bca59`；PyYAML 6.0.1 + openapi-spec-validator 0.9.0 | 全部 13 份 `*-api.yaml` 完整校验 PASS；`check-community-text-contract.py` PASS（29 操作） |
| 协作检查 | 提交前暂存区 | `python tools/check-collaboration.py --staged` PASS（策略检查） |
| Flutter/Dart | `67bca59`；WSL Flutter 3.47.5 / Dart 3.13.4 | `flutter pub get --enforce-lockfile` PASS；`flutter analyze --no-pub` PASS；聚焦 `post_models_test.dart` + `post_search_test.dart` 31 项 PASS；完整套件 FAIL（71 项存储/夹具环境失败，见阻碍） |
| 真实故障演练（超时/500/断网/Redis/预算耗尽/回滚演练） | 当前仅单元/集成覆盖 | 部分 PASS（单测覆盖超时/错误/熔断/预算/缓存损坏/降级）；真实故障注入与回滚演练 NOT_RUN |
| 外部供应商合规、真实模型评测、生产部署 | 未授权/未提供 | BLOCKED / NOT_RUN |

## 已实现 FR/NFR 映射（摘要）

- FR-1.1：`mode` 白名单/校验/优先级、`X-Search-Mode` 全响应头、可选 `explanation`、`sort=latest`/`postId` 绕过语义、错误语义保持。
- FR-1.2：保留字面子串与精确/包含层级；可配置权重且保持层级校验；精确标题/标签/编号（收窄后的字母数字编号）保护；最终 SQL 复核当前可见内容；文档索引不可用时 `trgm_fallback` + 告警。
- FR-1.3：配置化模型/维度/端点/密钥文件；固定文档格式、NFC/Unicode 空白折叠/标签排序/码点截断/格式版本 hash；可见性复核；有效向量匹配；查询缓存键、200ms 超时、向量校验；距离阈值、TopK、持久化 sign-bit Hamming 预筛 + int16 重排、真实 ANN Recall 报告、`sem_count`。
- FR-1.4：200 候选池、postId 去重、等权 RRF k=60 + 可配置精确保护、确定性并列规则、分类分组与首屏组序、内部排名不进入普通响应。
- FR-1.5：游标绑定扩展（模式/请求模式/参数模型索引 digest/融合分数/lastId，压缩编码保持 ≤1024）、降级模式续页、内容/索引/配置变化 `CURSOR_INVALID`、并发/权限最终复核。
- FR-1.6：触发器同事务内容 hash/任务、标签顺序等 hash 不变不重算、删除/隐藏立即失效、任务状态机/租约/attempt 条件写回、指数退避+抖动/上限/dead、僵尸回收、条件清理、Worker、回填 CLI（批量/限速/dry-run/断点/幂等）、向量滞后指标。
- FR-1.7：缓存键/TTL/Redis+LRU/损坏按未命中、singleflight 独立超时与有界并发、熔断三态、全局/账号预算与成本、降级矩阵、默认关闭/请求级/账号灰度/管理端动态切换。
- FR-1.8：命中字段/安全片段/语义标记、结构化脱敏日志、进程内指标快照与告警评估、管理员调试/指标接口与审计。
- FR-1.9：固定合成语料/查询/qrels/manifest（150 查询六类/校准留出）、线上字面基线模型、nDCG/Recall/MRR/不退化/乱码/零结果/ANN 指标、参数与报告、100k 真实链路性能测试、功能测试覆盖契约/权限/编辑删除/任务竞态/僵尸/dead/标签顺序/降级/游标/脱敏/Unicode 一致性/管理员审计。
- NFR-1/2/3/4/5/6/7/8：最终 SQL/Gate 可见性复核、仅可见已发布内容外发、日志与密钥脱敏、输入/向量校验、外部依赖失败降级、缓存/熔断/预算保护、OpenAPI/移动端模型/运行说明同步、Go 格式/构建/vet/单元/race/真实 PG 集成、可配置参数与回滚说明。

## 阻碍与下一步

- **真实 PostgreSQL 100k 相对性能目标（FAIL）**：选择性查询绝对 p95 70–81ms 达标，但相对字面基线 +30ms 目标及高命中/短词劣化 ≤10% 目标未达标；后续需进一步优化候选读取/重排（如更小量化载荷、按账号/频道预过滤、持久化 ANN 索引或 SQL 侧向量距离）或调整硬件/口径后重新验收，不得以合成内存工具结果替代。
- **真实 Embedding 模型与供应商合规（BLOCKED）**：当前按要求只用本地 mock/stub，未访问外部 API；需确认供应商、数据条款、密钥文件与真实模型后，在固定评测集校准 `maxCosineDistance`/权重/RRF 参数并冻结阈值。
- **真实故障注入与回滚演练（NOT_RUN）**：超时/500/断网/Redis 故障/预算耗尽/回滚演练未在真实环境执行。
- **完整 Flutter 套件（FAIL，环境/既有范围）**：`flutter test --no-pub` 运行出现 71 项失败，集中在 `Business storage unavailable`（SQLite/文件存储不可用）与合成夹具超时；聚焦搜索模型测试 31 项与 analyze 通过。未以基线复跑证明这些失败完全独立，需在具备完整存储/设备环境的主机复跑。
- **生产部署/合并/推送**：按要求保持本地提交；PR、合并、部署、独立审查均未执行。
