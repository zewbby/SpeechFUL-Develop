# 搜索相关度阶段三运行、配置与回退说明

适用于 [SEARCH-REDESIGN-03](../tasks/SEARCH-REDESIGN-03.md)（范围扩展与反馈进化：结构化筛选与分面、评论/回复搜索、图片 OCR 文本搜索、用户/作者搜索、反馈运营、模型/索引版本演进、可解释性升级）。阶段三所有新增能力默认关闭并显式配置启用；缺省请求与阶段一/二完全一致，旧客户端不发送新字段/不请求新头时响应 DTO 不变。

## 配置开关（`community.config.json` 的 `search` 字段）

以下均为可选，省略即关闭（默认 `false`），并由 `searchrelevance.Config.Validate` 做取值范围校验：

| 开关 | 作用 | 默认/取值 |
| --- | --- | --- |
| `filtersEnabled` | 帖子/评论搜索结构化筛选（时间范围、精确标签、有图） | `false` |
| `facetsEnabled` | 帖子搜索分面（标签计数、有图计数、总数）；需请求 `includeFacets:true` | `false` |
| `userSearchEnabled` | 独立用户/作者搜索接口 | `false` |
| `suggestionsEnabled` | 聚合热门/前缀查询建议接口（启用后搜索事件聚合写入趋势表，无账号/会话标识；显式 click/dwell/page 反馈端点仍需 `feedbackEnabled=true`） | `false` |
| `feedbackOpsEnabled` | 反馈运营看板、零结果/重搜候选池、审核发布、脱敏评测导出（启用后搜索事件聚合写入趋势/候选表；显式 click/dwell/page 反馈端点仍需 `feedbackEnabled=true`） | `false` |
| `commentSearchEnabled` | 独立评论/回复搜索接口 | `false` |
| `ocrSearchEnabled` | 图片 OCR 文本索引与帖子搜索 OCR 命中 | `false` |
| `indexVersioningEnabled` | 模型/索引版本双写、影子评估、原子切换、回滚、清理、导出/导入 | `false` |
| `suggestionMinCount` | 热门/前缀建议的最小聚合计数阈值 | 默认 `5` |
| `ocrBinPath` / `ocrTessdataPrefix` / `ocrLanguages` | 本地 Tesseract 可执行文件绝对路径、tessdata 目录、语言列表 | 空 / 空 / `chi_sim+eng` |
| `ocrTimeoutMs` / `ocrMaxImageBytes` / `ocrWorkerBatch` | OCR 单图超时、最大图片字节与每轮 worker 批大小 | 默认 8000ms / 10MiB / 4 |
| `shadowEvalAssetsDir` | 影子评估使用的冻结离线评测资产目录 | 默认 `testdata/search-eval-phase2` |
| `indexBackfillBatch` | 版本化索引回填批次 | 默认 `100` |

阶段三开关不改变阶段一 `enabled`/rollout 或阶段二 `understandingEnabled/dictionaryEnabled/rerankEnabled/diversityEnabled/freshnessEnabled/feedbackEnabled/experimentEnabled` 语义；阶段三能力默认按全局开关生效（实验 `enabled=false` 仍只回退阶段二排序配置）。停用开关或请求级 `mode=lexical` 可立即回退到阶段一/二字面路径。

## 新增公开接口（均保留旧接口）

- `POST /api/v1/post-search` 可选扩展：
  - 请求体新增 `filters`（`publishedAfter`/`publishedBefore` RFC3339、`tags` 最多 5 个精确标签、`hasImages` 布尔）与 `includeFacets: true`；未配置 `filtersEnabled`/`facetsEnabled` 时分别返回 409 `SEARCH_FILTERS_DISABLED` / `SEARCH_FACETS_DISABLED`。
  - 请求头 `X-Search-Reasons: v1`（仅允许单值；代替/包含解释 opt-in）在结果解释中附加 `reasons`（`title/tags/body/ocr/semantic`）、`snippetSource`、`ocrSnippet`；旧客户端不带该头时防御性剥离这些字段，仅保留原 `matchedFields/snippet/semantic`。`includeFacets` 响应仅请求时出现 `facets`（`total/tags/hasImages`）。
  - 筛选条件规范化后写入加密游标 `SearchFilters` 绑定；继续翻页携带相同筛选才有效，修改筛选或配置后旧游标返回 400 `CURSOR_INVALID`。错误值（未知字段、越界时间、>5 标签、非布尔）返回 400。
  - 价格区间/帖子状态（已售/已解决等）字段不在当前数据模型/发布表单中，经用户确认阶段三不新增字段，仅保留扩展点。
- `POST /api/v1/comment-search`（`commentSearchEnabled`）：`{keyword, channelId?, postId?, sort?: relevance|latest, cursor?, limit?, filters?}` → `{items:[{commentId, postId, rootCommentId?, postChannelId, postTitle, author, snippet, hitSource:"comment", publishedAt}], nextCursor}`。结果只来自已发布且当前可见的评论/回复文档（含根楼层可见性、帖子可见性、作者/帖子作者拉黑、频道屏蔽、隐藏帖、审核隐藏、擦除、删除与 C Gate 最终会话事务校验）；不搜索私信、仅自己可见/未发布内容；不返回内部 ID/分数。游标绑定关键词/排序/频道/帖子/筛选/偏好修订/评论发布时间上界；删除/隐藏/恢复通过数据库触发器同步更新文本投影。
- `POST /api/v1/user-search`（`userSearchEnabled`）：`{keyword, cursor?, limit?}` → `{items:[{author, anchorPostId}], nextCursor}`。仅返回存在当前可见锚点帖的活跃公开身份，采用 `PublicAuthor` 公开投影；不返回账号/身份 ID；排除注销/删除身份、无可见帖身份、被拉黑作者、屏蔽频道/隐藏帖作者。
- `POST /api/v1/post-search/suggest`（`suggestionsEnabled`）：`{prefix?, limit?}` → `{items:[{query,count}]}`。仅读取聚合趋势表（阈值过滤、无账号/会话标识/个人历史），空前缀返回热门查询，有前缀返回前缀聚合。

## 管理端接口（ADMIN + 审计，不记录原始查询/正文/密钥）

- `POST /api/v1/moderation/search-insights`（`feedbackOpsEnabled`）：
  - `dashboard`（`windowDays` 1–90）：返回搜索/点击/停留/翻页/零结果/重搜/无点击查询计数与分查询聚合（querySha256+聚合 term，无账号/会话）。
  - `candidates`（`status?`）：零结果/重搜候选池分页；`review` 审核 `approve|reject`；`promote` 将候选项提升为词典条目并发布新词典版本（复用词典版本/审计/别名投影重置/运行时重载）。审计动作：`insights_view`、`candidate_review`、`candidate_promote`、`dictionary_publish`。
  - `export_eval`：按最小聚合计数脱敏导出归一化聚合查询及零结果/重搜/翻页计数，供离线评测集周期补充；返回 `privacy: aggregated-normalized-queries-no-account-or-session`。审计动作 `export_eval`。
- `POST /api/v1/moderation/search-ocr`（`ocrSearchEnabled`）：`status`、`list`（按 postId 返回最多 20 条 OCR 文档摘要）、`correct`（人工修正有效文本并写 `corrected_by`）、`reprocess`（重新入队 OCR 任务，支持新 `ocrVersion`）；审计动作 `ocr_view`、`ocr_correct`、`ocr_reprocess`。隐藏/擦除/删除后的图片无当前 OCR 文档，修正/重识别返回 404 而不复活索引。
- `POST /api/v1/moderation/search-index`（`indexVersioningEnabled`）：
  - `status`：版本列表、状态（shadow/active/inactive/retired）、覆盖率、任务状态、回填进度、最新评测。
  - `register`：创建 shadow 版本（`version` 不能为 `v1`，声明模型/维度/格式/最大码点）。
  - `backfill`：调用 `backfill_post_search_versioned_embeddings(version,batchSize)` 并行回填（幂等，可重复调用；进度通过 status 观察）。
  - `evaluate`：在冻结离线评测资产上以确定性本地 mock embedding + 本地重排 stub 运行阶段二全套指标（`baseline/phase1/phase2/phase2Overall/acceptance/params`），记录报告 JSON 与 SHA-256（不调用外部 API）。
  - `switch` / `rollback`：原子切换 active 版本（先校验目标版本存在、非 retired、非 v1 必须有通过的最新评测且可见帖覆盖率 100%；SQL 函数加锁切换，部分唯一索引保证最多一个 active 版本）；切换/回滚会改变游标绑定摘要，使旧版本游标返回 `CURSOR_INVALID`；查询只读取 active 版本对应的向量表/模型维度，绝不在一次查询中混用不同版本向量。
  - `cleanup`：退役非 active、非 v1 版本并删除其版本化向量/状态/任务/回填进度。
  - `export` / `import`：按 postId 游标分批导出/导入版本化向量（最多 100 条/批，导入以当前内容 hash 校验并幂等 upsert）。
- `POST /api/v1/moderation/search-debug` 扩展：支持可选 `filters` 与 `exportReport:true`。响应新增 `queryType`、`filters`、`filterKey`、`filteredCandidates`（含 `stage/reasons`，如 `structured_filter/has_images/tags/published_after`）、候选 `sources`（title/tags/body/ocr/semantic/supplement）、`exported/generatedAt`；当 `exportReport:true` 审计动作为 `export_diagnostics`（否则 `debug_search`）。调试响应不包含原始关键词或帖子正文。

## 迁移、触发器与权限（Goose 0063–0067）

- `0063_post_search_phase3_ops.sql`：`post_search_query_trends`（按 UTC day + 查询 SHA-256 聚合归一化词，无账号/会话）、`post_search_query_candidates`（候选池状态/审核/发布版本）、扩展 `post_search_debug_audit.action` 检查约束。
- `0064_post_search_comments.sql`：`post_search_comment_documents` + 状态表；同步函数 `current/refresh/sync_post_search_comment_document(s)` 与 floor/post 扇出触发器（任务 deleted/moderation_hidden、attempts 发布/更新、posts 可见性/审核、attempt_contents 擦除）；`backfill_post_search_comment_documents(integer)` 与 `reset_post_search_comment_document_state()`（SECURITY DEFINER，runtime 可 EXECUTE）。Worker tick 在 `commentSearchEnabled` 时每轮回填 200 批；搜索结果本身始终在最终 C Gate 事务重查当前可见性，不依赖索引存在性做授权。
- `0065_post_search_ocr.sql`：`post_search_ocr_documents`、`post_search_ocr_tasks`、`post_search_ocr_backfill_state`；`current_post_search_ocr_sources(uuid)` 仅选择当前已发布可见帖子的选中且未擦除/已验证图片（原图 + 编辑选中 `edited_image_ids`/`post_edit_media`）；触发器在帖子可见性/审核/图片选择/图片擦除/验证变化时同步删除失效 OCR 文档与任务；`commit_post_search_ocr`、`correct_post_search_ocr`、`requeue_post_search_ocr`、`backfill_post_search_ocr_tasks` 为 SECURITY DEFINER（runtime EXECUTE）。Worker 通过 `FOR UPDATE SKIP LOCKED` 认领任务、租约 120s、指数退避重试、最多 5 次后 `dead`；`commit` 再次核验当前源 digest 与租约后才写文档（ stale 结果不会复活已删除/隐藏内容）。运行时角色仅可读文档/状态、读写任务有限列与调用上述 RPC；`refresh/sync/current` 函数无 runtime EXECUTE。
- `0066_post_search_index_versions.sql`：`post_search_index_versions`（含部分唯一 active 索引）、`post_search_versioned_embeddings`/`_state`/`_vector_tasks`/`_backfill_state`、`post_search_index_evaluations`；`refresh_post_search_versioned_*` 触发器对非 v1 非 retired 版本双写内容 hash/任务；`register/backfill/commit/switch/retire/record_evaluation/import` SECURITY DEFINER RPC 授予 runtime EXECUTE。`v1` 继续使用阶段一/二旧表，避免全量复制与存量中断。
- `0067_post_search_phase3_rework.sql`（复核返工）：替换 `configure_post_search_vectors`，在运行时 `embeddingModel/dimension/format/maxCodePoints` 变化或重复配置时同步 `post_search_index_versions` 的 `v1` 行（并回填迁移时已有 `v1` 行）；所有 v1 治理路径（status 覆盖率、export 元数据、evaluate）统一从 `post_search_vector_settings` 解析 canonical 元数据。替换 OCR 修正/提交函数：`correct_post_search_ocr` 同事务删除该图全部排队/处理中任务；`commit_post_search_ocr(..., lease_owner, attempts)` 仅接受当前 `processing` 任务的 lease/attempt token，返回值基于文档 upsert 结果，过期/被取消/错 token 的 worker 不能覆盖人工修正或删除他人任务。迁移 `Down` 仍显式拒绝；runtime 仅获新签名 commit EXECUTE。
- 所有新迁移的 `Down` 沿用阶段二显式拒绝策略（`RAISE EXCEPTION`），不允许通过 Goose ledger 回滚已写入的词典/反馈/OCR/索引状态；运行时回退用开关/`mode=lexical`/版本回滚，schema 退役走单独评审迁移。
- 每个迁移自带 `REVOKE/GRANT`，同时更新 `infra/postgres/grant-community.sql`、`services/api/authlab/privacy-role-audit.sql`、`internal/authprivacy/community_posts_schema_test.go` 关系清单、SECURITY DEFINER 白名单与列更新边界。不得修改 0061/0062 历史语义。

## 本地 OCR 引擎与运营流程

- 本地/CI 默认不依赖系统 OCR。启用 `ocrSearchEnabled` 时必须在 `ocrBinPath` 配置绝对路径的可执行文件；本地开发可用用户目录解包的 Tesseract 5.3.4 + `chi_sim`/`eng`（不提交二进制/训练数据到仓库）：
  - 运行环境需提供 `LD_LIBRARY_PATH`（若解包到用户目录）与 `TESSDATA_PREFIX`/`ocrTessdataPrefix`；本地验证脚本可在用户目录包装一个设置 `LD_LIBRARY_PATH` 后 exec 的 wrapper，并把该 wrapper 路径作为 `ocrBinPath`。
  - Worker 调用 `tesseract stdin stdout -l chi_sim+eng --psm 6`，超时 `ocrTimeoutMs`，输出经 `SanitizeOCRText` 清洗/截断（最多 10000 runes）；图片字节、OCR 原文只入库/返回管理端或搜索片段，不写普通日志。
  - 无本地引擎环境（含默认 CI）真实 OCR 用例会 `SKIP`；配置 `ocrSearchEnabled=true` 但未提供 `ocrBinPath`/注入客户端会在启动校验失败（`SEARCH_CONFIGURATION_INVALID`）。本地真实识别准确率流程：冻结样本 `services/api/testdata/ocr-samples/` + `go test ./internal/postmedia -run TestLocalTesseractOCRAccuracy`（设置 `POST_OCR_TESSERACT_BIN`、`POST_OCR_TESSDATA_PREFIX`、可选 `POST_OCR_EVAL_OUT`）。
  - 人工修正：`search-ocr action=correct` 更新 `text_content/body_norm/search_key` 并记录 `corrected_by/corrected_at`、`manually_corrected=true`，**同事务删除同图全部排队/处理中的 OCR 任务**；`reprocess` 重新入队（重置 attempt/lease token），新识别完成会覆盖为最新 OCR 文本（`manually_corrected=false`）。Worker 提交必须携带认领时的 `lease_owner` 与 `attempts`，任务已被修正删除、租约过期被回收、被重新排队或 token 不匹配时提交被拒绝且不写文档、不删除他人任务；`commit` 成功与否以文档 upsert 结果为准。修正/重识别之后，帖子搜索/OCR 片段与关键词匹配立即基于新文本；图片/帖子隐藏/删除/擦除触发同步删除文档，之后 `correct`/`reprocess` 返回 404。
- 评论搜索容量评估（运营口径）：每条已发布评论约 1 行 0.5–2KB（正文归一化+trgm 索引），索引存储约为评论正文 2–3 倍；一篇 100 评论热帖约 100–300KB；按 100 万评论估算约 0.5–2GB 投影表 + GIN 索引，需纳入 PostgreSQL 容量预算；评论写链路通过触发器同事务同步，不新增外部队列。
- 反馈运营：`feedbackEnabled` 或 `feedbackOpsEnabled`/`suggestionsEnabled` 启用时，搜索异步 writer 在写入匿名事件的同时聚合 `post_search_query_trends`；仅 `feedbackOpsEnabled` 时零结果/重搜额外进入 `post_search_query_candidates`（归一化 term，无账号/会话/正文）。候选审核/发布走 ADMIN + 审计；普通日志仍只输出长度/模式/计数，不输出原始查询/正文/密钥。
- **反馈保留期清理**：`PruneSearchFeedback(retentionDays)`（默认 `feedbackRetentionDays=30`，合法 1–3650，仅显式开启 feedback/ops/suggestions 后由异步 writer 小时级触发，也可运维显式调用）在一个事务中删除：`post_search_feedback_events.created_at < now()-retention`；`post_search_query_trends.day < UTC今天-retention`（UTC 日桶，最坏多保留不足 1 天）；`post_search_query_candidates.last_seen_at < now()-retention`（待审、已批准、已拒绝、已发布候选统一按最近出现时间清理；重复出现会刷新 `last_seen_at`；已发布到词典的条目属于独立词典状态，不受候选清理影响）。审计表仅保留查询 SHA-256/动作，不保存原始词。
- 离线评测集周期补充流程：运营按周/月调用 `search-insights action=export_eval`（设置最小聚合计数阈值，输出归一化聚合词与计数，无账号/会话），人工审核/去重并排除敏感或个人信息查询后，按既有阈值与冻结 manifest SHA 规范追加到新的冻结评测资产版本（不得原地修改既有资产）；评论/OCR/索引版本变更同样以新冻结资产/报告留痕，所有校准与留出集需经生产归一化检查不重叠。

## 回退与故障演练

1. 关闭阶段三全局开关（`filtersEnabled/facetsEnabled/userSearchEnabled/suggestionsEnabled/feedbackOpsEnabled/commentSearchEnabled/ocrSearchEnabled/indexVersioningEnabled`）即可回到阶段一/二行为；搜索新字段/新头不会出现在缺省响应。
2. 请求级回退：`mode=lexical` 绕过混合/语义/重排（OCR/筛选仍只在显式启用时作用于字面路）；`sort=latest` 保持字面最新排序。
3. 筛选/分面故障：损坏筛选游标返回 `CURSOR_INVALID`；分面只在请求 `includeFacets` 时计算，失败不返回部分结果。
4. 评论索引故障：搜索 SQL 在 `post_search_comment_document_state.ready=false` 时退化为直接源表字面查询（同一可见性/屏蔽/审核/C Gate 条件），回填 worker 继续推进；删除/隐藏/恢复触发同步。
5. OCR 任务故障：识别超时/错误/无效输出按 `pending/processing/retry/dead` 重试（指数退避，5 次后 dead 可观察）；OCR 源失效/摘要不匹配任务被取消且不写文档；重启/再跑 `backfill_post_search_ocr_tasks` 幂等补全。
6. 索引版本故障/回退：切换失败/未评估/覆盖率不足返回 409；`rollback` 可回到之前版本（如 v1）；切换后旧游标返回 `CURSOR_INVALID`；`cleanup` 仅退役非 active 且非 v1 版本；导入按内容 hash 校验并幂等。向量 worker 失败按 `retry/dead` 指数退避，租约过期回收。
7. 演练与证据：见 `docs/tasks/evidence/SEARCH-REDESIGN-03/verification-summary.md`（本地 PG 隔离回归、权限/角色审计、Goose 67 迁移、OCR 本地真实准确率报告、冻结离线评测、100k 性能 raw samples 等）。

## 已知限制

- 价格区间/帖子状态筛选未实现（数据模型与产品字段未确认，经用户确认保留扩展点）。
- 未启用图片向量/多模态/以图搜帖（阶段四未授权）；OCR 仅印刷体中文文本索引，表格/复杂排版准确率有限（真实本地样本报告含逐样本准确率）。
- 影子评估使用确定性本地 mock embedding 与本地重排 stub，不代表真实神经模型/线上 A/B/影子流量效果；真实外部托管模型 API 未调用，真实线上 A/B/影子流量 NOT_RUN。
- 评论搜索仅支持独立后端接口与卡片/片段/定位信息，前端页面形态未改；用户搜索仅独立后端接口，未改现有信息架构；热门/前缀建议为聚合隐私模式，默认关闭。
- 筛选项时间范围/标签/有图未新增专用数据库索引（当前 10 万合成数据集性能基线使用默认无筛选路径复跑；启用筛选/评论/OCR 的性能预算需按线上规模另行冻结）。
- 版本化索引双写通过触发器同步任务；影子版本在 `inactive` 状态仍随内容变更保持任务同步以支持回滚，`retired` 后不再更新。`v1` 注册行元数据由 `configure_post_search_vectors` 与 `post_search_vector_settings` 同步，status/coverage/export/evaluate 对 v1 统一读取 canonical settings。
- 未使用/预留的配置字段（`commentCandidatePool`、`ocrCandidatePool`、`ocrWorkerIntervalMs`、`ocrMinConfidence`、`shadowIndexEnabled`、`shadowIndexVersion`、`activeIndexVersion`、`indexCleanupEnabled`）已在复核返工中移除，避免运维误配；实际行为仅由上方表中字段控制。
