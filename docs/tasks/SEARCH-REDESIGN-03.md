# SEARCH-REDESIGN-03 — 搜索相关度阶段三：范围扩展与反馈进化

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-scope-feedback`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop-phase3`；基线 `origin/main` @ `2f9562991c209a9b47c060ddf2c814d368db10b7`（PR #58 阶段二合并提交）；远端 `git fetch` 连接被重置，按用户指令以内容等价的本地提交 `85f5bc0a23abafdad0b9f1f00c40cffa53492f97` 创建 Worktree；本地提交批次：`4f5185c`（任务记录基线）、`4b25b68`（0063–0066 迁移/权限/审计/测试夹具/CI）、`782ba6e`（阶段三搜索核心：筛选/分面/用户/评论/OCR/反馈运营/索引版本与测试/评测资产）、`75004e7`（HTTP 路由/OpenAPI/契约/移动端模型与测试）、`2d9773a`（主 Session 复核返工：0067 迁移、v1 元数据 canonical 同步、反馈保留期清理、OCR 修正/租约竞态修复、未用配置清理与回归测试；**最终代码 SHA**）；随后本地提交仅文档与验证证据；**仅本地提交，不 push、不建/更新 PR、不合并、不部署**。
- 授权依据与边界：用户 2026-12-27 阶段三指令及 2026-12-28 主 Session 复核返工指令。只做阶段三（FR-3.1～FR-3.7），不启动阶段四（百万级独立引擎、图像向量/多模态/以图搜帖、全局个性化、跨语言）；保留阶段一/二全部既有接口语义、游标分页、分类分组、历史记录、`sort=latest`、`mode=lexical|hybrid`、解释/建议开关、反馈/实验/词典/重排能力与权限模型；不修改 0061/0062 迁移历史语义，新增迁移 0063–0067；不调用外部托管模型/API、不读取或输出桌面密钥、不提交凭据/模型权重/缓存/日志/构建产物；所有新增搜索范围经过最终权限与可见性校验，不绕过 C Safety Gate。
- 需求确认（用户 2026-12-27 集中确认）：
  - **价格/状态筛选**：现有 `c_posts.posts` 数据模型与发布/编辑表单无价格区间、已售/已解决等状态字段；用户确认**暂不新增字段，保留扩展点**；本阶段只实现数据模型支持的时间范围、精确标签、有图筛选与分面。
  - **入口形态**：评论搜索与用户/作者搜索均**仅交付独立后端接口**（OpenAPI + 移动端模型解析兼容），不改动现有页面信息架构与旧 `POST /api/v1/post-search` 缺省响应。
  - **OCR**：用户选择**安装/接入本地 OCR 引擎**。已在 WSL2 用户目录离线解包 Tesseract 5.3.4 + `chi_sim`/`eng`（不提交二进制/训练数据），真实本地样图识别报告见证据；外部托管 OCR 未授权、不调用。
  - **热门/前缀建议**：**默认关闭并做隐私聚合**（仅聚合归一化词计数、阈值过滤、无账号/会话/个人历史）。
  - 评论/回复搜索沿用帖子同一套可见性、屏蔽、拉黑、审核、擦除、删除传播与 C Safety Gate 最终业务事务校验；不搜索私信、仅自己可见或其他私有内容。
  - 模型/索引演进不调用外部托管模型 API，使用本地确定性 mock embedding + 本地重排 stub 与真实 PG 回填/切换/回滚/导出导入演练；真实神经模型/线上 A/B/影子流量如实 NOT_RUN。
- 更新日期：2026-12-28
- 状态：实现 已完成（含主 Session 复核返工，各子批次见下）；验证 **PASS**（最终代码 `2d9773a`：gofmt/build/vet/test/race 聚焦、OpenAPI 13/13、contract 33 ops、Flutter 11 tests、真实 PG 隔离回归 **90 PASS/0 FAIL/2 SKIP**、Goose **67** + Down 拒绝 + 角色审计 AUDIT_OK、真实本地 OCR 94.98%、冻结离线评测 allPass、新增 retention/OCR lease race/v1 metadata PG 用例；100k 性能报告沿用 `75004e7`，返工仅涉管理/OCR/清理/启动配置路径未改搜索热路径，依据见验证摘要；真实线上 A/B/影子/真实神经/外部 API 为 NOT_RUN）；合并 未合并；发布 未发布。

## 目标与范围

按 V2 阶段三 §6/§8 交付，所有新增能力默认关闭、显式配置启用，旧客户端缺省请求/响应不变：

1. **FR-3.1 结构化筛选与分面**：`filters`（`publishedAfter/publishedBefore/tags/hasImages`）+ `includeFacets`；进入搜索会话与加密游标绑定（`SearchFilters`），应用到 lexical/hybrid 候选、分面、最终 C Gate 投影与分页重试；分面返回 `total/tags/hasImages`；`X-Search-Reasons: v1` 返回公开原因标签与来源/OCR 片段；管理端 `search-debug` 返回过滤前/后候选、过滤原因、来源与导出审计。价格/状态保留扩展点。
2. **FR-3.2 评论/回复搜索**：`0064` 评论投影表 + 触发器（任务删除/审核隐藏、根楼层扇出、attempt 发布/更新、帖子可见性/审核、内容擦除）+ 回填/状态；独立 `POST /api/v1/comment-search`，卡片包含所属帖子/标题/频道/`rootCommentId`/公开作者/命中片段/发布时间与稳定游标；最终 Gate 重新校验帖子、评论、根楼层、作者/帖子作者拉黑、频道屏蔽、隐藏帖、审核、擦除/删除；不搜索私信/未发布；`ready=false` 时退化为直接源表查询并继续回填。
3. **FR-3.3 图片 OCR 搜索**：`0065` OCR 文档/任务/回填状态与同步失效触发器；仅当前已发布可见帖子的选中且未擦除/已验证图片（原图+编辑媒体）可入库；worker 领取/租约/指数退避/重试/dead；`0067` 返工后人工修正同事务取消同源全部排队/处理中任务，worker 提交必须携带当前 `lease_owner+attempts` token 且仅当前 `processing` 任务可写、返回值以文档 upsert 结果为准，过期/被取消/错 token 的提交不覆盖人工修正也不删除他人任务；HTTP `search-ocr` 审计状态/列表/人工修正/重新识别；帖子搜索纳入 OCR 命中并返回来源/片段；真实本地 Tesseract 样本报告与确定性 fake OCR 集成测试；不启用图像向量/多模态。
4. **FR-3.4 用户/作者搜索**：独立 `POST /api/v1/user-search`，仅活跃公开身份且有当前可见锚点帖；`PublicAuthor` 公开投影 + `anchorPostId`；排除无可见帖/注销/删除/拉黑/屏蔽频道/隐藏帖作者；独立游标绑定。
5. **FR-3.5 反馈闭环与查询建议**：`0063` 聚合趋势/候选表（归一化词+查询哈希+日聚合，无账号/会话/正文）；搜索异步 writer 写入匿名事件同时聚合；`PruneSearchFeedback` 按保留期在单事务清理事件、UTC 日桶趋势与待审/已发布/已拒绝候选（随复核返工补齐）；`POST /api/v1/moderation/search-insights` 提供 `dashboard/candidates/review/promote/export_eval`（候选审核/提升词典发布/审计、脱敏聚合导出）；可选 `POST /api/v1/post-search/suggest` 聚合前缀/热门建议（阈值+默认关闭）；普通日志不记录原始查询/正文/密钥。
6. **FR-3.6 模型与索引版本演进**：`0066` 版本注册表（部分唯一 active 索引）、版本化向量/状态/任务/回填/评测表；非 v1 版本双写触发器；`0067` 返工后 `configure_post_search_vectors` 在配置变更/重复配置时同步 `v1` 注册行，status/coverage/export/evaluate 对 v1 统一解析 `post_search_vector_settings` canonical 元数据；`POST /api/v1/moderation/search-index` 支持 `status/register/backfill/evaluate/switch/rollback/cleanup/export/import`；`evaluate` 以冻结离线资产运行阶段二全套指标并记录报告 SHA；切换/回滚原子且校验评测通过+覆盖率 100%，游标绑定摘要包含 active 版本并在切换/回滚后失效；worker 处理版本化任务并重试/退避；v1 兼容旧阶段一/二表。
7. **FR-3.7 可解释性升级**：解释公开 `reasons/snippetSource/ocrSnippet`（仅新头 opt-in，不含内部分数）；评论/OCR 来源与片段；管理端调试视图扩展 `queryType/filters/filterKey/filteredCandidates/sources/exported/generatedAt`，`exportReport:true` 审计 `export_diagnostics`。

不包含：阶段四全部内容；价格/状态字段新增；前端信息架构改造；真实外部托管模型/OCR/向量 API 调用；真实线上 A/B/影子流量；真实神经重排模型效果。

## 接口与依赖

- 迁移：`services/api/migrations/0063_post_search_phase3_ops.sql`、`0064_post_search_comments.sql`、`0065_post_search_ocr.sql`、`0066_post_search_index_versions.sql`、`0067_post_search_phase3_rework.sql`；全部 `Down` 显式 `RAISE EXCEPTION`（沿用阶段二冻结/前向修复策略）。同步 `infra/postgres/grant-community.sql`（0067 将 OCR commit 授权更新为 9 参新签名）、`services/api/authlab/privacy-role-audit.sql`、`community_posts_schema_test.go` 关系清单与 SECURITY DEFINER 白名单、历史 schema 测试夹具清理、迁移版本计数 **67**。
- 公开接口：`POST /api/v1/post-search` 可选 `filters`/`includeFacets`/`X-Search-Reasons`；新增 `POST /api/v1/comment-search`、`POST /api/v1/user-search`、`POST /api/v1/post-search/suggest`。
- 管理接口：`POST /api/v1/moderation/search-insights`、`/search-ocr`、`/search-index`（ADMIN + 审计，默认关闭配置门控）；`search-debug` 可选 `filters`/`exportReport`。
- 配置：`searchrelevance.Config` 新增 `filtersEnabled/facetsEnabled/userSearchEnabled/suggestionsEnabled/feedbackOpsEnabled/commentSearchEnabled/ocrSearchEnabled/indexVersioningEnabled` 及 OCR/建议/索引批次参数（默认关闭/默认值见运行说明）；复核返工移除了未使用/预留字段（`commentCandidatePool`、`ocrCandidatePool`、`ocrWorkerIntervalMs`、`ocrMinConfidence`、`shadowIndexEnabled`、`shadowIndexVersion`、`activeIndexVersion`、`indexCleanupEnabled`）。
- 客户端/契约：`packages/openapi/post-api.yaml`（33 protected operations）、`moderation-api.yaml`；`tools/check-community-text-contract.py` 与测试更新；`apps/mobile/lib/src/posts/post_models.dart` 可选新字段解析与 `apps/mobile/test/post_models_test.dart` 兼容测试。
- 运行说明：[搜索阶段三运行、配置与回退](../operations/search-relevance-phase3.md)。

## 验收标准与结果

| 验收项 | 目标 | 实测/证据 | 结果 |
| --- | --- | --- | --- |
| 结构化筛选/分面/游标/无泄漏 | 条件正确、无权限泄漏、分页稳定、筛选入游标、旧响应不变 | PG `TestPhase3FiltersFacetsReasonsUserSearchAndInsightsPostgres`（时间/标签/有图/隐藏帖/游标篡改拒绝/分面/原因/legacy 剥离/debug 导出）；HTTP `TestPhase3SearchHTTPFiltersFacetsReasonsAndNewRoutes`；全量 Go 测试 | **PASS** |
| 用户搜索 | 独立接口、公开可见/隐私/拉黑与无帖排除、分页 | PG 同上（无帖身份排除、block 排除、游标续页）；HTTP 同上 | **PASS** |
| 评论/回复搜索 | 可见性/屏蔽/拉黑/审核/擦除/删除/C Gate、跳转定位、游标、失效 | PG `TestPhase3CommentSearchVisibilityCursorAndInvalidationPostgres`（隐藏帖/恢复、回复删除、根隐藏/恢复、拉黑/解除、频道/帖子过滤、游标绑定）；HTTP；离线资产 `TestPhase3CommentSearchOfflineEvalHoldsFrozenAssets`（holdout nDCG@10 0.5835、Top-10 hit 0.6、zero=2，冻结基线） | **PASS** |
| OCR 搜索/修正/失效 | 抽取/索引/来源片段、隐藏/删除/擦除失效、人工修正/重识别、真实引擎准确率；修正/重识别竞态不覆盖人工修正 | PG `TestPhase3OCRSearchCorrectionReprocessAndInvalidationPostgres`（fake OCR 全链路 + 隐藏/恢复/删除 + 人工修正/重识别 + 审计/门禁）；`TestPhase3OCRManualCorrectionAndLeaseTokenRacePostgres`（修正取消任务、stale/过期/错误 lease token 提交拒绝、新 worker 回收过期租约、合法 token 提交消费任务）；真实本地 Tesseract 10 样本整体字符准确率 **0.9498**（≥0.85，逐样本 0.6667–1.0，报告 `ocr-local-tesseract-report.json`） | **PASS**（真实引擎仅本地环境，CI 无引擎 SKIP） |
| 反馈运营/建议/保留期 | 看板覆盖零结果/重搜/点击/停留/翻页/无点击；候选审核发布审计；脱敏导出；聚合建议隐私；趋势/候选不长期滞留 | PG `TestPhase3FiltersFacetsReasonsUserSearchAndInsightsPostgres`（零结果写入趋势/候选、click 事件、dashboard/noClick、review/promote 词典版本与审计、export_eval 聚合脱敏、prefix suggest 阈值）；`TestPhase3FeedbackOpsRetentionCleanupPostgres`（事件/UTC 日趋势/pending+published+rejected 候选按保留期清理、近期数据保留、二次清理幂等）；HTTP；反馈 writer 不阻塞 | **PASS** |
| 模型/索引双写演进 | 回填/进度/重试幂等、影子评测全套指标、原子切换/回滚/清理/导出导入、单版本查询、游标失效；v1 元数据与运行时 vector 配置一致 | PG `TestPhase3IndexVersioningShadowSwitchRollbackExportImportPostgres`（v2 注册/回填/worker/幂等、mock 全套 phase2 报告 allPass、切换后 v2 无 legacy 混合 semCount=0、回滚 v1 semCount>0、旧游标 CURSOR_INVALID、retire/清理、v3 导入覆盖率 100%、未评测切换 409、审计；非默认 `mock-model/16` 下 v1 注册行/status/coverage/export 元数据与 `post_search_vector_settings` 一致）；离线 `offline-*.json` allPass=true | **PASS** |
| 可解释性升级 | 原因标签/片段/来源、评论/OCR 来源、调试过滤/降权/重排/来源、导出审计、无内部分数 | PG 上述测试 + debug 断言；HTTP `TestPhase3SearchHTTP...`；OpenAPI 契约 | **PASS** |
| 通用契约/权限/迁移/清理 | gofmt/build/vet/test/race；Goose **67** 全量、Down 拒绝；GRANT/角色审计；OpenAPI/文本契约；无外部 API/密钥/日志泄漏 | 见验证摘要：最终代码 `2d9773a` gofmt/build/vet/test、race 聚焦、OpenAPI 13/13、contract 33 ops、Goose 67 + Down 拒绝 + `privacy-role-audit.sql` 通过（AUDIT_OK）、runtime 9 参 commit 探针、隔离 PG 全量回归 **90 PASS/0 FAIL/2 SKIP**、Dart 11 tests（返工未触及） | **PASS**（见证据） |
| 10 万 PG 性能 raw samples | 复跑固定 10 万数据集并保留 raw samples，无回归 | 报告运行于初始代码 `75004e7`：`TestHybridSearchPerformancePostgres` PASS 762.43s；`phase3-perf-100k-report.json`：rows=100000，rawSamples=1620，accepted/phase2Accepted/latestAccepted=true；literal p95 485.46ms，phase2 hit p95 461.26ms，latest lexical 486.77ms / phase2 491.99ms。返工 `2d9773a` 仅改启动配置清理、管理员索引元数据治理、OCR worker/修正、反馈清理及测试/迁移，未改普通搜索候选 SQL/排序/游标/版本解析热路径，仍适用（见验证摘要 §5） | **PASS** |
| 真实线上 A/B / 影子流量 / 真实神经模型 / 外部 API | 另行授权 | 未执行 | **NOT_RUN** |
| 合并/发布 | 另行授权 | 仅本地提交 | **未合并/未发布** |

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | 分支 `codex/feat/search-scope-feedback`，基线 `85f5bc0`；任务记录初始提交 `4f5185c`；实现/文档/证据提交见后文与 `git log` | 阶段三 FR-3.1～FR-3.7 已完成；新能力默认关闭；**最终代码 SHA `2d9773a`**；0063–0067 迁移与权限/审计/测试/OpenAPI/移动端模型同步 |
| 验证 | 最终代码 `2d9773a`；WSL2 Ubuntu 24.04 / Go 1.22.2 / PostgreSQL 16.16 / Goose v3.22.1 / 本地 Tesseract 5.3.4（用户目录）/ Flutter SDK（镜像源） | 见 `docs/tasks/evidence/SEARCH-REDESIGN-03/verification-summary.md` 与原始 JSON 报告：Go/OpenAPI/契约/Flutter PASS；隔离真实 PG Phase3 7 个顶层 PG 测试 + 2 个 HTTP 测试 + Phase2/Hybrid/Schema 回归 **90 PASS/0 FAIL/2 SKIP**；Goose 67 + Down 拒绝 + AUDIT_OK；OCR 94.98%；评论冻结基线；100k 报告沿用并给出适用性依据；真实线上/外部模型 NOT_RUN |

## 主 Session 复核返工（2026-12-28）

| 复核项 | 修复 | 验证 |
| --- | --- | --- |
| P2-1 v1 索引版本元数据未与运行时 vector 配置同步 | `0067` 中 `configure_post_search_vectors` 在配置更新/重复配置时同步 `post_search_index_versions` 的 v1 行（缺失则插入 active v1），迁移内回填既有 v1 行；Go 侧 `loadSearchIndexVersionMeta` 对 v1 统一读取 canonical `post_search_vector_settings`，用于 status 显示、`searchIndexCoverage`、`exportSearchIndex` 与 evaluate | `TestPhase3IndexVersioningShadowSwitchRollbackExportImportPostgres` 在非默认 `mock-model/16` 配置下断言 v1 注册行、status 元数据、coverage（visiblePosts=totalDocs）、export 顶层/条目元数据一致；真实 PG 回归 PASS |
| P2-2 反馈 trends/candidates 无保留期清理 | `PruneSearchFeedback` 改为单事务同时删除过期 events、UTC 日桶 trends 与 candidates（按 `last_seen_at`，含 pending/published/rejected）；运行说明补齐保留策略与词典独立说明 | 新增 `TestPhase3FeedbackOpsRetentionCleanupPostgres`：三类过期数据删除（deleted≥5）、近期数据保留、二次调用幂等；真实 PG 回归 PASS；运行说明/证据已同步 |
| P2-3 OCR 人工修正与重识别竞态、commit 返回/租约校验缺失 | `0067` 替换 `correct_post_search_ocr`：更新文档后同事务删除该源全部 OCR 任务；替换 9 参 `commit_post_search_ocr`：仅当前 `processing` 且 lease_owner/attempts 匹配的 token 可提交，失效源仅清理该 token，返回值基于文档 upsert；worker 提交传 workerID+attempts，失败不再无条件删任务；失败重试更新同样绑定 lease/token；grant/白名单/夹具/计数同步 | 新增 `TestPhase3OCRManualCorrectionAndLeaseTokenRacePostgres`：人工修正取消 processing 任务且 stale commit 被拒；过期租约被新 worker 回收；旧/错 token 被拒不干扰 active 任务；合法 token 提交成功并消费任务；真实 PG 回归 PASS |
| P3 未使用配置字段 | 移除 `CommentCandidatePool`、`OCRCandidatePool`、`ShadowIndexEnabled`、`ShadowIndexVersion`、`ActiveIndexVersion`、`IndexCleanupEnabled`（以及未使用的 `OCRWorkerIntervalMS`、`OCRMinConfidence`）的 Config 字段/默认/校验，同步运行说明与已知限制 | go build/vet/test PASS；运行说明清理 |
| 重跑与证据 | 返工最终代码 `2d9773a` 上重跑 Go 单测/vet/race 聚焦、OpenAPI/contract、真实隔离 PG Phase3/Phase2/Hybrid/Schema/角色审计回归、Goose 67 迁移/Down 拒绝、本地 Tesseract 真实准确率；100k 性能影响分析与依据写入验证摘要与任务记录 | 见 `verification-summary.md`；证据绑定最终代码 `2d9773a` |

## 阻碍与下一步

- 远端 fetch 不可用（连接重置），按用户指令基于 `85f5bc0`（等价 `origin/main@2f956299`）本地提交；不 push。
- 价格/状态筛选未实现（用户确认暂不新增字段）、真实外部托管模型/OCR API 未调用、真实线上 A/B/影子流量未执行（NOT_RUN）；本地 OCR 引擎位于 WSL 用户目录非仓库，CI 无引擎时真实 OCR 用例 SKIP。真实神经重排/模型效果不在阶段三本地证据范围。
- 筛选/评论/OCR 专用性能预算尚未在 10 万数据集上单独冻结（默认关闭路径的 10 万性能报告运行于 `75004e7`；返工 `2d9773a` 未改搜索热路径，依据见验证摘要；启用新范围的大规模性能需在授权环境按运营规模验证）。
- 下一步由主 Session 复核本地提交（含返工 `2d9773a` 与文档提交）后决定推送/PR/合并流程；本 Session 不执行 push/PR/合并/部署。

## 本轮子批次与提交对应

| 子批次 | 提交 | 内容 |
| --- | --- | --- |
| 事实核查与任务记录 | `4f5185c` | 基线/需求确认/未决取舍/范围与验收记录 |
| 数据库与权限层 | `4b25b68` | 0063–0066 迁移、grant/role audit、schema 清单/安全定义函数白名单、历史 fixture 清理、迁移版本 66、CI Phase3 PG 覆盖 |
| 阶段三核心后端 A/B/C | `782ba6e` | 筛选/分面/原因/调试、用户搜索、反馈运营/候选/建议、评论文档+触发器+搜索、OCR 管线/修正/失效、索引版本双写/评估/切换/回滚/清理/导出导入、OCR 适配器与冻结样本、评论离线资产与测试 |
| HTTP/契约/移动端 | `75004e7` | 公开/管理路由与严格校验、OpenAPI 33 protected ops、契约测试、Dart 可选字段解析与 11 tests |
| 主 Session 复核返工 | `2d9773a`（最终代码 SHA） | 0067 迁移与 grant/schema/夹具/计数 67 同步；v1 元数据注册行同步 + canonical 解析；反馈 events/trends/candidates 保留期清理；OCR 修正取消任务 + 9 参 lease/attempt 条件提交；未用配置字段移除；index/retention/OCR race PG 测试；运行说明更新 |
| 文档/证据（本提交） | 见最终 `git log` | 更新阶段三验证摘要、任务记录、OCR 报告时间戳；证据绑定 `2d9773a` |

## 证据文件（`docs/tasks/evidence/SEARCH-REDESIGN-03/`）

- `asset-sha256.json`（冻结离线评测资产 + 新增评论评测资产 + OCR 样本原图/清单哈希）
- `offline-phase2-v2-mock-calibration.json`、`offline-phase2-v2-mock-holdout.json`、`offline-combined-v1-mock-holdout.json`（allPass=true）
- `comments-offline-report.json`
- `ocr-local-tesseract-report.json`（返工后 2026-12-28 复跑）
- `phase3-perf-100k-report.json`（含 rawSamples；运行于 `75004e7`，返工未改搜索热路径）
- `verification-summary.md`（2026-12-28 复核返工复验版）
