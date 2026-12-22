# SEARCH-REDESIGN-01 — 搜索相关度阶段一：基础可靠性与可评测的混合检索

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-redesign`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop`；未创建 PR
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户 2026-12-22 指令，按 `docs/design/search-relevance-phase1-requirements.md` 实现阶段一；只做阶段一；不 push、不建 PR、不合并、不部署；保留现有三份未跟踪 `docs/design` 文档；默认功能开关关闭；Embedding 使用可配置客户端与本地 mock/stub，不访问真实外部 API、不写真实密钥；按模板建立/更新本记录。
- 需求确认：以阶段一需求文档为验收口径；阶段一基线保留不区分大小写字面子串、分类分组连续展示、游标分页、`sort=latest`/`postId` 既有行为；新增 `mode`、`X-Search-Mode`、可选解释字段均为向后兼容扩展；真实 Embedding 供应商合规、真实模型阈值校准、生产硬件性能口径未确认，列为待确认项，不以 mock 结果冒充真实模型验收。
- 更新日期：2026-12-22
- 状态：实现 已完成（阶段一代码与本地验证）；验证 PASS（已执行范围，未执行项见下）；合并 未合并；发布 未发布

## 目标与范围

交付阶段一基础混合检索：字面检索真值不变；可配置 Embedding 客户端（默认本地 mock，可选 OpenAI 兼容 HTTP）、查询向量缓存/合并/超时/熔断/预算与降级；语义候选、距离阈值与 ANN LSH 预筛；RRF 融合与确定性并列规则；分类分组与游标会话绑定；向量内容 hash、任务状态机（pending/processing/retry/dead）、Worker 与回填/重排 CLI；结构化日志、进程内指标、告警与管理员调试接口；固定合成评测资产、离线评测与性能工具。

不包含阶段二及以后：查询理解/词典/拼音/错别字、Cross-Encoder 重排、评论/OCR/用户搜索、结构化筛选、独立检索引擎/向量库、多模态、A/B 平台与生产部署。

## 接口与依赖

- 接口：`POST /api/v1/post-search` 新增可选 `mode=hybrid|lexical`；所有搜索响应新增 `X-Search-Mode`（`hybrid`/`lexical_only`/`lexical_fallback`/`trgm_fallback`）；`PublicPostCard` 新增可选 `explanation`（`matchedFields`/`snippet`/`semantic`）；OpenAPI `packages/openapi/post-api.yaml` 与移动端 `PostCard` 已同步。既有字段、错误码、搜索历史、分类分组、`sort=latest`、`postId` 行为不变。
- 新增管理接口（需现有审核 `ADMIN` 角色，写入审计表）：`POST /api/v1/moderation/search-debug`、`POST /api/v1/moderation/search-rollout`、`POST /api/v1/moderation/search-metrics`。
- 迁移：`services/api/migrations/0060_post_search_hybrid.sql`（向量设置/状态/向量/任务/调试审计表、规范化 hash 函数、写链路触发器、条件写回 RPC、配置 RPC、索引版本序列）；`infra/postgres/grant-community.sql` 同步最小权限。
- 运行时：`community.config.json` 新增可选 `search`、`searchRedis`；`search.enabled` 默认 `false`；`embeddingClient` 默认 `mock`；密钥仅从权限文件/环境变量读取；Worker 随 C 进程启动。
- 基线：`origin/main` @ `aa6411c`；实现提交 `ba9081e879846db150842cd5f855c2b3c872da80`。

## 验收标准

- 契约兼容：关闭开关或 `mode=lexical` 时与现网字面结果一致；`sort=latest` 与 `postId` 不经过语义；非法 `mode` 返回 `400 MALFORMED_REQUEST`；所有搜索响应带 `X-Search-Mode`；解释字段不改变旧客户端字段且通过严格 DTO 校验。
- 字面真值：大小写不敏感子串覆盖标题/正文/标签；精确标题/标签/编号保护；索引候选最终在当前可见内容上复核；字面主路径不可用时 `trgm_fallback` + 告警。
- 语义与融合：文档规范化 `标题\n标签\n正文` + 格式版本、码点截断；仅有效向量参与；查询向量校验与降级；距离阈值、候选池、RRF 等权 k=60 与确定性并列规则；分类分组连续、首屏组序固定。
- 会话一致：游标绑定账号/关键词/分类/排序/limit/模式/参数/模型/维度/索引版本/feed revision/内容 revision/ceiling/组序/边界；续页降级沿用绑定模式；不一致返回 `CURSOR_INVALID`。
- 向量生命周期：写链路事务内更新内容 hash 与任务；仅内容 hash 变化重算；删除/下架/隐藏立即使向量与任务失效；任务多实例租约/attempt 条件写回、指数退避+抖动、僵尸回收、dead 告警与重排；回填 CLI 支持批量/限速/dry-run/断点/幂等。
- 可观测与评测：结构化日志脱敏；指标与告警；管理员调试视图；固定合成评测集（150 查询、六类、qrels、calibration/holdout）与 100k 合成性能工具。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | `ba9081e879846db150842cd5f855c2b3c872da80` | 完成阶段一代码、迁移、CLI、OpenAPI、移动端模型与运行说明 |
| Go 格式/构建/静态检查 | 同上；WSL2 Ubuntu 24.04，Go 1.22.2 | `gofmt`、`go build ./...`、`go vet ./...` PASS |
| Go 单元测试（无数据库） | 同上 | `go test ./... -count=1` PASS（各包 ok；PG 集成测试因无 DSN 在默认命令中跳过） |
| 单元竞态测试 | 同上 | `go test -race ./internal/searchrelevance ./internal/posts -count=1` PASS |
| 真实 PostgreSQL 集成回归 | 同上；WSL2 PostgreSQL 16.16 一次性私有库（`initdb` + 全量迁移 + 私有 socket） | `TestHybrid*`（5 项：模式/融合/游标、降级游标、任务 A→B/僵尸/dead/删除、回填幂等、schema 权限）、`TestFeedPostSearchDocumentsSchemaAndPrivilegesPostgres`、`TestFeedPostSearchDocumentsExistingScenariosPostgres`、`TestRealHTTPSPostSearchHistoryPostgres`、`TestRealHTTPSPostSearchDocumentsPostgres` PASS；`TestHybrid* -race` PASS |
| 离线评测（本地 mock） | 同上；固定合成资产 `services/api/testdata/search-eval`（120 文档、150 查询、六类、calibration/holdout）；报告 `docs/tasks/evidence/SEARCH-REDESIGN-01/offline-eval-report.json` | PASS（工具执行）：总体 nDCG@10 0.3333→0.4136，Recall@50 0.3333→0.4733，exact/identifier 精确不退化率 1.0，garbage 零结果率 1.0，ANN Recall@50 1.0；paraphrase 0→0.0852、colloquial 0→0.3966。真实 Embedding 模型校准与阈值冻结为 BLOCKED（见下） |
| 性能工具（合成 100k/3 轮/1024 维/单并发） | 同上；本地 mock + ANN LSH；报告 `docs/tasks/evidence/SEARCH-REDESIGN-01/perf-100k-report.json` | PASS（工具口径）：字面基线 p95 8.4ms，缓存命中 hybrid p95 30.4ms（≤基线+30ms 且 ≤100ms），冷缓存 p95 36.2ms（≤基线+250ms）。未测真实 PostgreSQL/SQL/网络与生产硬件，真实 SQL 性能为 NOT_RUN |
| OpenAPI 结构校验 | 同上；WSL Python PyYAML 6.0.1 | `python3 packages/openapi/check-specs.py --yaml-only packages/openapi/post-api.yaml` PASS；完整 `openapi-spec-validator 0.9.0` 未安装，完整规范校验 NOT_RUN |
| 协作规范检查 | 同上；提交前暂存区 | `python tools/check-collaboration.py --staged` PASS（策略检查，不代表产品验收） |
| Flutter/Dart 分析与测试 | 当前环境未提供 Flutter/Dart | NOT_RUN（仅更新 `PostCard` 可选解释字段解析；未运行 analyze/test） |
| 正式 Goose 迁移链/升级回归 | 需固定 Goose v3.22.1 环境 | NOT_RUN（已用 authlab 全量迁移与真实 PG 集成测试验证迁移内容；既有测试中的迁移计数断言已由 59 更新为 60） |
| 生产故障演练（真实超时/500/断网/Redis 故障/预算耗尽/回滚演练记录） | 当前仅单元/集成覆盖 | 部分 PASS（单测覆盖超时/错误/熔断/预算/缓存损坏/降级；真实故障注入与 Redis 故障演练 NOT_RUN） |
| 外部供应商合规、真实模型评测、真实 100k SQL 性能、部署 | 未授权/未提供 | BLOCKED / NOT_RUN |

## 已实现 FR/NFR 映射（摘要）

- FR-1.1：`mode` 白名单/校验/优先级、`X-Search-Mode` 全响应头、可选 `explanation`、`sort=latest`/`postId` 绕过语义、错误语义保持。
- FR-1.2：保留字面子串与精确/包含层级；可配置权重且保持层级校验；精确标题/标签/编号（含字母数字编号正文命中）保护；最终 SQL 复核当前可见内容；文档索引不可用时 `trgm_fallback` + 告警。
- FR-1.3：配置化模型/维度/端点/密钥文件；固定文档格式、NFC/空白折叠/标签排序/码点截断/格式版本 hash；可见性复核；有效向量匹配；查询缓存键、200ms 超时、向量校验；距离阈值、TopK、ANN LSH + Recall 报告、`sem_count`。
- FR-1.4：200 候选池、postId 去重、等权 RRF k=60 + 可配置精确保护、确定性并列规则、分类分组与首屏组序、内部排名不进入普通响应。
- FR-1.5：游标绑定扩展（模式/请求模式/参数模型索引 digest/融合分数/lastId）、降级模式续页、内容/索引/配置变化 `CURSOR_INVALID`、并发/权限最终复核、长度上限沿用 1024。
- FR-1.6：触发器同事务内容 hash/任务、标签顺序等 hash 不变不重算、删除/隐藏立即失效、任务状态机/租约/attempt 条件写回、指数退避+抖动/上限/dead、僵尸回收、条件清理、Worker、回填 CLI（批量/限速/dry-run/断点/幂等）、向量滞后指标。
- FR-1.7：缓存键/TTL/Redis+LRU/损坏按未命中、singleflight 独立超时与有界并发、熔断三态、全局/账号预算与成本、降级矩阵、默认关闭/请求级/账号灰度/管理端动态切换。
- FR-1.8：命中字段/安全片段/语义标记、结构化脱敏日志、进程内指标快照与告警评估、管理员调试/指标接口与审计。
- FR-1.9：固定合成语料/查询/qrels/manifest（150 查询六类/校准留出）、线上字面基线模型、nDCG/Recall/MRR/不退化/乱码/零结果/ANN 指标、参数与报告、100k 合成性能工具、功能测试覆盖契约/权限/编辑删除/任务竞态/僵尸/dead/标签顺序/降级/游标/脱敏。
- NFR-1/2/3/4/5/6/7/8：最终 SQL/Gate 可见性复核、仅可见已发布内容外发、日志与密钥脱敏、输入/向量校验、外部依赖失败降级、缓存/熔断/预算保护、OpenAPI/移动端模型/运行说明同步、Go 格式/构建/vet/单元/race/真实 PG 集成、可配置参数与回滚说明。

## 阻碍与下一步

- **真实 Embedding 模型与供应商合规（BLOCKED）**：当前按要求只用本地 mock/stub，未访问外部 API；需确认供应商、数据条款、密钥文件与真实模型后，在固定评测集校准 `maxCosineDistance`/权重/RRF 参数并冻结阈值。
- **真实 PostgreSQL 100k 性能与故障注入演练（NOT_RUN）**：已交付合成性能工具与报告，但尚未在固定生产口径硬件/真实 SQL/Redis 上执行 3 轮与超时/500/断网/熔断/预算/Redis 故障演练。
- **Flutter/Dart 验证（NOT_RUN）**：当前环境无 Flutter/Dart；移动端仅做了可选 `explanation` 解析兼容，需在具备工具链环境执行 `flutter analyze`/`flutter test`。
- **OpenAPI 完整校验与正式 Goose 升级回归（NOT_RUN）**：环境缺少固定 `openapi-spec-validator 0.9.0` 与 Goose v3.22.1；YAML 结构检查与真实 PG 全量迁移已通过。
- **未合并/未推送/未部署**：按要求保持本地提交；PR、合并、部署与独立审查均未执行。
