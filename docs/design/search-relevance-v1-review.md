# SpeechFUL 搜索相关度增强方案 V1 评审

- 评审对象：《SpeechFUL 搜索相关度增强需求说明（V1）》
- 评审基线：`origin/main` @ `aa6411c`
- 评审分支：`codex/feat/search-redesign`
- 评审日期：2026-12-21
- 范围：只读评审，未修改实现；本文为方案评审记录，不是任务验收记录

## 0. 结论

方向可行，异步化、RRF、灰度降级的思路是对的；但现稿与当前 `main` 的实际基线偏差很大，按原文直接实施会无法落地，并会破坏现有授权、可见性、分页和字面搜索契约。

建议先解决 **P0-1 至 P0-6**，再进入实现设计。第 5 节给出建议的 V2 骨架和需要确认的取舍。

---

## 1. 流程梳理

### 1.1 方案描述的链路

**写链路**

发帖 / 编辑 / 改标签 → 同一事务内刷新 `search_tsv` 与 `search_content_hash` → hash 变化时写入 `post_embedding_tasks` → 事务提交（不调外部 HTTP）。Worker 用 `FOR UPDATE SKIP LOCKED` 抢任务 → 批量调用 Embedding API → 校验维度/数值 → 按 `(post_id, content_hash)` 条件写回 → 条件删除任务；失败指数退避，满 5 次进入 `dead`；`processing` 超 5 分钟回收为 `retry`。

**存量回填**

`search-backfill` CLI 按 `id` 游标扫描已发布帖中缺向量、hash 过期或模型变更的记录，分批 `ON CONFLICT DO NOTHING` 入队 → Worker 异步消费；支持 `--batch-size`、`--qps`、`--dry-run`。

**查询链路**

`q` 归一化（1–100 字符）→ 全局开关 / `mode` → Redis 查 Query 向量（Key 含 model + 规范化查询 SHA-256，Value 为小端 float32 裸字节，TTL 24h）→ 未命中 `singleflight` 合并并发回源，硬超时 200ms → 校验/写缓存；连续失败或失败率触发熔断 30s → `SET LOCAL hnsw.ef_search=100` → 字面路（`tsvector` + `pg_jieba`，权重 A/B/C，`ts_rank_cd`）与语义路（`pgvector` HNSW + 最大余弦距离）→ RRF 融合 → 分页返回；任意失败/超时/熔断降级为纯字面或 `pg_trgm`，HTTP 仍 200；响应头 `X-Search-Mode` + 结构化日志。

**灰度**

默认关 → 迁移/索引/回填/校验/离线评测 → 开全局开关 → 可随时用请求参数 `mode=lexical` 回退。

### 1.2 实际仓库里必须套进的链路

现有搜索不是“单条 SQL 查表返回”，而是两阶段：

1. `SearchPosts` 校验参数 → 未锁的会话预检 → **`preparePostSearch`**：在 C Gate 外的只读事务里生成候选、首屏 publication ceiling、分类组序、游标位置。
2. **`withPostSessionAt` 最终 C Gate 事务**：重新校验会话/封禁/feed 偏好/拉黑/隐藏帖/内容 revision，重新投影卡片，最多在候选变化时重试一次；`recordHistory` 也在同一最终事务记录。
3. 返回 `FeedPage{items, nextCursor}`。

对应实现见 [`community_post_search.go:27`](../../services/api/internal/authprivacy/community_post_search.go#L27) 和 [`community_post_search.go:121`](../../services/api/internal/authprivacy/community_post_search.go#L121)。方案里的“查 `post_read_models` 直接 RRF 排序返回”绕过了第 2 步，这是最需要先修的架构点。

---

## 2. 与当前 main 的事实对齐

| 方案假设 | 仓库实际 | 影响 |
| --- | --- | --- |
| `GET /api/v1/posts/search`，参数 `q/category/page/page_size` | 实际是 `POST /api/v1/post-search`，JSON body `{keyword, channelId, postId, sort, cursor, limit, recordHistory}`，响应 `{items, nextCursor}`。见 [post_search_endpoints.go](../../services/api/internal/authprivacyhttp/post_search_endpoints.go)、[post-api.yaml](../../packages/openapi/post-api.yaml) | 不只是改名：`GET→POST`、`q→keyword`、`category→channelId`、`page/page_size→cursor/limit` 都会破坏现有 OpenAPI 严格契约和移动端调用；`mode` 新参数也需更新 HTTP 字段白名单、OpenAPI 和契约检查 |
| `post_read_models` 表，含 `status/category/created_at` | 实际是 `c_posts.post_search_documents`：`post_id uuid, channel_id uuid, published_at, publication_ordinal, source_version, content_revision, title_norm, body_norm, tags_norm, search_key`；且只保留当前已发布可见帖，没有 `status/category/created_at`。见 [0049_post_search_documents.sql](../../services/api/migrations/0049_post_search_documents.sql) | 方案 SQL/DDL 需整体重写；方案“下架只改 status”的前提不成立 |
| 现有 `pg_trgm` 用于模糊兜底 | GIN 建在**小写 UTF-8 十六进制编码**的 `search_key` 上，仅作字面子串候选索引；`postSearchHasTrigram` 要求连续 ≥3 个 Unicode 字母/数字，再按采样选择性决定走索引还是全量扫描；短词和高命中词**故意绕过 GIN**。见 [community_post_search_documents.go](../../services/api/internal/authprivacy/community_post_search_documents.go) | 方案“2–3 字短词触发 trigram 兜底”“命中少于 20 条触发 trigram 兜底”与实际路由正好冲突；现有 trigram 是精确子串候选，不是 fuzzy 相似度，也不存在按命中数切换的机制 |
| 直接读写 `post_search_documents`，扩展 `search_tsv`、`embedding` 列 | 该表由触发器维护；运行时角色 `hnuhole_c_runtime` 对该表只有 `SELECT`，无 `INSERT/UPDATE/DELETE/TRIGGER`，也不能执行维护函数。函数为 owner-only，且 Go 侧有 SQL 函数 SHA-256 digest 校验。见 [community_post_search_documents_schema.go](../../services/api/internal/authprivacy/community_post_search_documents_schema.go)、[privacy-role-audit.sql](../../services/api/authlab/privacy-role-audit.sql) | Worker 不能以运行时角色直接更新读模型或维护表；现有 schema 测试会拒绝写权限变化 |
| `posts.searchDocuments` 默认可用 | 配置项 `SearchDocuments` 默认关闭（JSON 配置），开启时还要求 `ready` 且归一化版本匹配，否则返回授权不可用；`preparePostSearch` 仅在 `searchDocuments=true` 时走读模型。见 [config.go](../../services/api/internal/authprivacyruntime/config.go)、[community_post_search.go](../../services/api/internal/authprivacy/community_post_search.go) | 混合模式必须门控在 `searchDocuments` 开启且 ready 之上；否则需要显式降级，不能假设读模型总是存在 |
| PostgreSQL 已具备 `pg_jieba`/`pgvector` | 当前迁移只启用过 `pg_trgm`；[docker-compose.yml](../../infra/docker-compose.yml) 使用库存 `postgres:16.6-alpine`，仓库内没有安装脚本/CI 镜像；`pgvector` 不是 trusted 扩展，普通数据库 owner 不能自行 `CREATE EXTENSION` | PR-1 不能只写 SQL；需要所有环境（开发/authlab/CI/生产）的镜像与 DBA 前置步骤 |
| 迁移可随意加索引和列 | 最新迁移已是 `0059_daily_sharing.sql`，`0049` 已上线且 Down 明确禁止回滚；`CREATE INDEX CONCURRENTLY` 需要 `-- +goose NO TRANSACTION`（仓库已有 0045 先例）。扩列会改变 `current_post_search_documents` 返回列、函数 digest、表清单和权限审计 | 新迁移必须从 0060 起；不能修改 0049；需同步更新 Go digest、schema 测试、`grant-community.sql`、role audit |
| 分页 `page/page_size`，最大 10 页 | 现有 cursor 绑定账号、范围、关键词、排序、limit、feed 偏好 revision、内容 revision；首屏固定 publication ceiling 和分类组序；全部分类按分类分组连续展示。移动端 API 已按 `cursor/limit/channelId/sort/recordHistory` 实现。见 [community_post_search.go](../../services/api/internal/authprivacy/community_post_search.go)、[navigation.md](modules/navigation.md)、[post_search_api.dart](../../apps/mobile/lib/src/posts/post_search_api.dart) | 直接换成 OFFSET 分页会破坏分组、游标一致性和移动端无限滚动，也会造成翻页重复/漏帖 |
| 性能目标“缓存命中 p95≤50ms、降级≤250ms” | REQ-005 在 10 万篇、固定词集下的实测：选择性词首屏 p95 约 42–65ms，但短词/高命中词约 405–526ms。见 [REQ-005-POST-SEARCH.md](../tasks/REQ-005-POST-SEARCH.md) | 50ms 目标对全量查询不成立，需要按查询类别定义目标，否则验收必然争议 |
| 服务端用 `SEARCH_HYBRID_ENABLED` 等环境变量 | 当前服务端配置是 JSON 文件 + 密钥文件路径（如 `PostsConfig`、`ThumbnailRedis`）；Redis 已有 go-redis 与评论快照/缩略图配置模式 | 开关和密钥注入方式需对齐现有配置体系，或明确只对独立 Worker CLI 使用环境变量 |

补充两个事实：

- `post_search_documents` 当前没有 `search_content_hash`，用的是 `search_key` + `content_revision` + `source_version`；新增 hash 必须说明与现有三者的关系，避免双源漂移。
- 现有搜索还支持 `postId` 定向重查（编辑后用同一可见性和关键词规则重验单帖）、`sort=latest`、`recordHistory`、隐藏帖/拉黑作者/屏蔽分类过滤；方案完全没有覆盖这些分支。

---

## 3. 方案值得保留的优点

- **不在写事务里调用外部 HTTP**，用同库任务表 + 异步 Worker，符合现有主链路原则。
- **双键条件写回**的思路正确，能防 A→B 编辑后旧向量覆盖新内容。
- **RRF 融合简单、可解释**，不引入独立向量库，运维面较小。
- **灰度开关 + 请求级 `mode=lexical` 回退 + 自动降级**方向正确，符合仓库对可回滚性的要求。
- 方案已经注意到 HNSW 过滤、稀疏分类、`plainto_tsquery` AND、UTF-8 截断、单飞防取消传染等实际坑，说明考虑得比较深。

---

## 4. 缺陷分级

### P0（阻断，必须先解决）

#### P0-1. 基线映射后仍是契约级冲突，不只是改名

`GET/POST`、`keyword/channelId`、`page/page_size`、`page 上限 10`、`category` 与现有 `POST /api/v1/post-search` + `cursor` 不一致；响应体“兼容现有帖子列表字段”的说法与“请求改分页”自相矛盾。方案顶部的“按 OpenAPI 对齐”需要展开成逐字段的契约补丁，否则 OpenAPI 严格校验、`check-community-text-contract.py` 和移动端都会失败。

#### P0-2. 直接查读模型会绕过最终 C Gate 与账号可见性

方案 SQL 只过滤 `status='published'`，缺少：账号级屏蔽分类、拉黑作者、隐藏帖、会话代次/封禁、feed 偏好 revision、内容 revision、`postId` 定向重查，以及 `withPostSessionAt` 的最终重验和同事务历史写入。现有读模型本身也不保证账号级可见性。

修正方向：语义/字面都只负责生成候选与排序元数据，仍走现有 `preparePostSearch → withPostSessionAt → finishPostSearch` 两阶段；候选集生成阶段就要带账号过滤，最终 Gate 再复验。

#### P0-3. 用 `tsvector + pg_jieba` 替换“字面子串”会改变产品契约

当前 OpenAPI 与实现明确是“不区分大小写的字面子串匹配标题/正文/标签”，`plainto_tsquery('jiebacfg', ...)` 是全词 AND 分词匹配，会出现：短词/部分词/编号/英文词干/多词自然句零命中或误召回；分词字典变化导致结果变化；标签部分串匹配行为改变。

方案也误读了 `pg_trgm` 的定位（它是 hex `search_key` 上的子串候选索引，不是 fuzzy 相似度）。建议：保留现有字面子串为权威字面路；jieba `tsvector` 最多作为排序加权或候选召回辅助，不能直接替换匹配语义；如确要改语义，必须作为产品契约变更单独确认并改 OpenAPI/导航文档/测试。

#### P0-4. 分页/排序契约与 RRF 动态排名冲突

`page/page_size + OFFSET` 在 RRF 分数随 embedding 回填、模型切换、新帖、下架、屏蔽变化时会漂移，造成重复/漏帖；现有游标还承担“首屏 ceiling、分类组序固定、跨页续组、内容 revision 失效”等职责。

方案没有定义混合模式下的游标键、并列排序 tie-break（`id`）、`sort=latest` 是否保持原样、全部分组是否保留。修正方向：保留 cursor 协议；游标绑定 mode、模型版本、排序参数和独立的 hybrid/embedding revision；或首屏固定候选快照/排名边界；最终排序必须保留稳定 `post_id DESC` 次级键；明确 `sort=latest` 不受混合排序影响。

#### P0-5. 外部 Embedding 的数据合规是待决门槛

帖子标题、标签、正文和用户搜索词会发送到外部 1024 维托管 Embedding API。对校园匿名社区，这是数据治理问题而不是普通技术选型：需要明确供应商/是否允许自部署、数据保留与训练条款、删除内容绝不发送、查询词和内容不入日志、密钥只走密钥文件/环境注入、失败时不能把请求内容写进错误日志。这个决定不确认，PR-2 之后都不该开工。

#### P0-6. 旧向量会继续参与语义检索，造成长期错排

方案只写了 Worker 按 `(post_id, content_hash)` 条件写回，但语义查询 SQL 只判断 `embedding IS NOT NULL`，没有要求 `embedding_content_hash = search_content_hash` 且 `embedding_model = 当前模型`。编辑 A→B 后旧 A 向量仍保留在行上，Worker 失败进 `dead` 或延迟期间会一直用旧向量排序；模型切换期间还会混用不同模型向量（距离不可比）。

修正方向：内容变化时同步清空/失效旧向量，或查询侧强制 hash+model 双匹配；模型切换要有分代/过滤和并行回填策略，不能边混边查。

### P1（高，需在实现/合并前解决）

#### P1-1. 数据模型与权限/测试体系耦合被低估

`embedding` 若加在 `post_search_documents` 上，Worker 写入需要新角色或 owner-only 函数，不能复用只读 runtime；现有 `checkPostSearchDocumentSchema` 明确校验 runtime 只能 SELECT、不能执行维护函数。加列会改变 `current_post_search_documents` 的返回列、`refresh_post_search_document` SQL、Go digest 常量（[community_post_search_documents_schema.go](../../services/api/internal/authprivacy/community_post_search_documents_schema.go)），还要更新 `community_posts_schema_test.go` 的关系清单、`privacy-role-audit.sql`、`grant-community.sql`。任务表里 `post_id bigint` 与实际的 uuid 不符；建议把向量放独立表或由 owner 函数维护，避免把运行时可写权限开给读模型。

#### P1-2. 任务/Worker 的版本与并发保护不足

`post_embedding_tasks` 缺少 `embedding_model`/格式版本/prompt 版本、lease/claim token、`claimed_at` 等字段；仅靠 `(post_id, content_hash)` 无法阻止僵尸任务被回收后两个 Worker 互相覆盖状态/attempts，应加 `status='processing' AND attempts=claimed_attempts` 条件。`ON CONFLICT DO NOTHING` 无法把 `dead` 任务重新入队或处理模型变更/重复回填；批量调用要处理部分失败与单条 poison 拆分；未发布/已删除帖不应继续调 API，需要清理/取消其任务；`dead` 任务需要告警和人工重排入口。

#### P1-3. 写链路应复用现有触发器，而不是再造一条双源

实际维护都在 `refresh_post_search_document` / `sync_post_search_document` 触发器与 `advance_search_content_revision` 中。方案再引入 `search_content_hash` 和独立写入逻辑，会与现有 `search_key`、`content_revision`、`source_version` 产生双源风险；而且加 `tsvector` 应在读模型刷新函数中由 `title_norm/body_norm/tags_norm` 派生，不要放回 `posts` 表。

`post_search_documents` 只保留已发布行，删帖/下架会直接删除行，不是“只改 status”；重新发布要重新入队。发帖事务内新增 `to_tsvector` 的耗时和锁范围也要压测，不能只看最终 p95。

#### P1-4. 与现有搜索优化/功能开关回归风险

REQ-005 已经做了基于采样选择的 GIN / 全量规范文档双路径，并把短词/高命中词 p95 作为硬门槛；方案的三路 SQL 必须保留这两个既有路径的语义和性能指标（不劣化超过 10%），否则 hybrid 开关一开就把已有优化打回原形。`posts.searchDocuments` 关闭/未 ready、`typedSearchEnabled`、`hiddenPostsEnabled`、`query.PostID` 定向重查、`sort=latest`、搜索历史与分类隔离都需要明确的行为和回归用例；hybrid 模式不能在 `searchDocuments=false` 时静默查空表。

#### P1-5. Cursor/排序稳定性需要独立的索引版本

现有 `search_content_revision` 只在标题/正文/标签编辑时递增；embedding 写入完成、模型切换、新帖发布（在首屏 ceiling 之外的新帖虽被 ceiling 挡住，但已有帖的向量从无到有会改变排名）、下架/可见性变化都可能改变混合排名。需要独立的 `search_index_revision` 或快照机制，并把 `mode`、模型版本、RRF 参数、阈值纳入游标 digest；否则续页与首屏使用不同排名。

#### P1-6. 性能/容灾指标与成本控制不成立

按 REQ-005 基线，短词与高命中词当前 p95 已远超 50ms；“缓存命中 ≤50ms、降级 ≤250ms”需要限定查询类别和环境，否则是伪目标。顺序执行“200ms embedding 超时 + 混合 SQL”会叠加延迟，至少应并行发起 lexical 与 semantic 查询，或准备阶段并发执行；HNSW 过滤后可能凑不满 50，需要迭代扫描/扩大 ef_search/分区策略的实验数据；随机唯一查询可以无限放大外部 API 调用量，需要按账号/IP 的搜索 embedding 配额、全局限流、负缓存与成本熔断；熔断器要包含半开探测、最小样本量、超时计入失败、每实例 vs 全局口径；Redis 故障要即时退回本地 LRU，且 LRU 需有容量/过期上限。

#### P1-7. 环境、迁移和配置落地成本

`pgvector`/`pg_jieba` 需要所有环境的镜像/包/扩展安装方案，`pgvector` 非 trusted 需要管理员权限，`CREATE INDEX CONCURRENTLY` 必须单独 `NO TRANSACTION` 迁移并处理失败后的无效索引；HNSW 在 10 万×1024 维上的构建时间、`maintenance_work_mem`、写入放大需要实测；`SEARCH_*` 环境变量与现有 JSON 配置/密钥文件模式需要统一设计，Redis 配置和 TLS/密码文件也需纳入现有配置验证。

#### P1-8. 评测与验收需要前置冻结

80–100 条查询集、相关性标注、qrels、分层抽样、乱码类判定标准目前都没有在仓库中；`SEARCH_SEM_MAX_DISTANCE=0.55`、`k=60`、双路 1.0 权重不能先拍脑袋再评测。建议先建立可重复的离线评测夹具（含 lexical 基线、ANN Recall@50、每类查询的 Recall@10/MRR@10、延迟口径），沿用 REQ-005 的固定数据集/三轮测量/环境描述方式，再实现参数搜索。

### P2（中，完善设计与实现时处理）

- **RRF SQL 细节**：`created_at` 应为 `published_at`；外层 ORDER BY 缺 `post_id` 稳定次级键；`lexical_hits` 对高命中词需要对全部命中计算 `ts_rank_cd` 后排序，可能无法满足延迟，应评估先 top-N 候选再精确排序；`hnsw.ef_search` 是会话级参数，用 `SET LOCAL` 要确保只在只读 prepare 事务内生效；`LIMIT 50`、阈值、权重硬编码应配置化；`semantic_hits` 的 `dist <= $4` 放在 top-50 外会导致稀疏分类/过滤后候选不足，需要记录 `sem_count` 并实测。
- **归一化与哈希同源**：`search_content_hash` 的生成规则必须与真正发给 Embedding API 的字节完全一致（Unicode NFC、trim、大小写、空白折叠、tags 排序、前缀格式、prompt/format 版本、模型名）；否则改了格式不触发重算。`char(64)` 需明确长度/编码校验；`2000 runes` 截断会丢失长帖尾部语义，应说明标题/标签/正文的截断优先级并实测。
- **向量与校验**：入库和进缓存前校验维度、`NaN/Inf`、零范数；`vector` 字符串只由服务端格式化产生，不能拼接用户输入；查询向量缓存 key 需包含部署命名空间/模型/维度；`--dry-run` 校验输出但不能打印正文/密钥。
- **可观测性**：只列日志字段不够，应补 Prometheus 指标/告警：队列积压、`dead` 增量、Worker 失败率、熔断状态、`X-Search-Mode` 比例、缓存命中率、embedding 调用 p95/错误率、HNSW/字面路耗时、语义候选数；日志明确禁止记录查询词、帖子内容和密钥。
- **回填与任务运维**：回填扫描应基于 `post_search_documents` 或同样的 owner-only 规范化函数，不能自己再算一套 hash；qps 是全局限速而非只 sleep；恢复游标时要处理任务已 dead、模型变更、帖子已下架；`post_embedding_tasks` 需清理/归档策略。
- **接口与语义细节**：`mode` 非法值/大小写处理；全局开关关闭时请求 `mode=hybrid` 的优先级；“任意失败仍 200”与现有 4xx/503 契约的边界（语义路失败不应吞掉鉴权/参数错误）；`X-Search-Mode` 是否对公网暴露及 CORS/文档；OpenAPI schema 的 `additionalProperties:false` 和 HTTP 请求白名单需要同步加 `mode`；历史记录与查询词不入日志的约定保持不变。
- **测试与文档**：新增迁移/表/函数会触发 authlab schema 清单、角色审计、OpenAPI 规范检查、产品 CI 和性能 workflow 的连锁更新；应新增真实 PostgreSQL 用例（向量写回竞态、僵尸回收、模型切换、游标漂移、屏蔽/隐藏/编辑/下架、HNSW 过滤召回），并写任务记录。

### P3（低/整理）

- 统一术语与命名：`category → channelId`、`status → visibility='PUBLISHED'`、`post_read_models → post_search_documents`、`search_content_hash` 与现有 `search_key/content_revision` 的关系写清楚；输出里不要出现不存在的列名。
- `pg_jieba` vs `zhparser` 的选型、分词字典与版本策略记录为 ADR；如果选 `zhparser`，`shared_preload_libraries` 需要重启，和 `pg_jieba` 的部署方式不同。
- 内存估算可评估 `halfvec(1024)` / 压缩向量降低 HNSW 占用，但需先确认 pgvector 版本与精度影响。
- PR 拆分建议把“镜像/扩展/权限前置”“评测集与基线”“迁移/读模型改造”“Worker/回填”“读链路/灰度”分开，其中 PR-1 不应同时承担 DBA 安装和业务迁移；PR-5 的评测夹具最好在实现前先落地，避免用评测结果反向挑参数。

---

## 5. 建议的 V2 骨架与待确认取舍

### 5.1 建议骨架

1. **不动现有搜索契约**：继续用 `POST /api/v1/post-search` + cursor/limit/sort/channelId；`mode` 只作为可选扩展参数，默认行为完全不变；先更新 OpenAPI、HTTP 严格字段白名单和契约测试，再改实现。
2. **字面路保留真值**：现有字面子串匹配和 REQ-005 双路径路由是 ground truth；把 `pg_trgm` 继续定位为候选索引，不做 fuzzy 语义；`tsvector/jieba` 若保留，只作为排序特征或显式开启的扩展召回，不能替换字面子串契约。
3. **语义路接入现有两阶段架构**：语义只产出候选/排序元数据，仍经过账号过滤与最终 C Gate 复验；候选与 RRF 分数不直接返回内部字段；`sort=latest`、`postId`、屏蔽/隐藏/历史等分支逐项对齐。
4. **数据层最小改动**：从迁移 `0060+` 开始；优先把 embedding 存到独立表（或由 owner-only 函数维护），任务表用 uuid `post_id`、增加 `embedding_model`、`content_hash`、`lease/attempts`；查询要求当前 hash+model 匹配；同步更新 schema digest、grant、role audit、schema 清单和迁移测试。
5. **观测与验收前置**：先冻结 80–100 条评测集和 qrels、确定第三方/自部署 Embedding 方案、按 REQ-005 口径测基线；再实现 Worker、缓存与降级；最后加 `X-Search-Mode`、指标与灰度开关。

### 5.2 需要先确认的取舍

1. **字面路**：必须保留当前“不区分大小写字面子串”契约，还是接受 `jieba` 分词 AND 带来的结果变化？
2. **分类分组**：混合排序后是否仍保留“全部分类按分类分组连续”的现有产品规则，还是改成全站统一排序？
3. **分页**：保留 cursor 无限滚动，还是接受 page/page_size + 最多 10 页的接口变更？
4. **Embedding 合规**：是否允许把帖子内容和查询词发往第三方托管 API？是否要求自部署/指定供应商？
5. **模型切换**：V1 是否锁定单一模型（切换时全量重做并短期关闭混合），还是需要多模型并行回填？

---

## 6. 方案本身的缺陷（不讨论落地实现）

以下只看搜索方案作为设计本身的问题，不涉及仓库现状、迁移、权限、CI 等实现约束。

### 6.1 字面路的设计不成立

- 用 `tsvector + pg_jieba + plainto_tsquery` 替代“字面子串匹配”，等于把字面路做成第二套模糊匹配：
  - `plainto_tsquery` 默认对分词后的所有词做 AND，多词中文长句几乎必然 0 命中，方案把它交给语义路兜底，意味着字面路在长查询上直接失效；
  - 分词拆开完整短语：搜“二手教材转让”变成“二手 / 教材 / 转让”，正文只含“转让”的无关帖也会命中；
  - 词内子串、编号、缩写、英文词形变化（如“微积”“大二上”“二手书”）分词后可能完全不命中；
  - 分词结果受词典和扩展版本影响，同一查询在不同环境/版本下结果会漂移，与“字面路稳定可解释”的定位矛盾。
- `ts_rank_cd` 承担不了“统一相关度排序”：它衡量覆盖密度，不是可靠的长度归一化相关度模型；默认不做长度归一化，正文反复堆关键词即可压过标题命中；A/B/C 只是线性常数权重，没有词频饱和。
- 字面路没有最低门槛：只要 `@@` 命中就能进入 top-50 参与 RRF，正文顺带提及一次也会获得名次分；方案想用权重压掉“跑题帖”，但没有机制保证它进不了融合候选。

### 6.2 语义路没有可信边界

- 一个全局固定阈值（如 `0.55`）对查询长度、查询类型、领域词、口语化程度非常敏感：阈值松则乱码、宽泛词、模板帖混入；阈值紧则专业词、长句、低频表达被截掉。方案没有按查询类型分层、没有动态阈值、也没有分布依据。
- 语义相似不等于搜索意图：Embedding 最近邻擅长找“话题/表达相近”的帖子，分不清“求拼车”和“出拼车”“求教材”和“出教材”；校园社区里同模板的拼车、失物招领、二手帖天然靠近，语义路会把大量同模板但意图无关的帖子拉到前排。
- HNSW 只保证近似 top-k，不保证召回率；带分类过滤后召回更差，冷门分类可能凑不满候选，方案只给出“调大 ef_search”的对策，没有召回保障。
- 模型假设未验证：`BAAI/bge-m3` 对校园口语、缩写、同音字、黑话、拼写变体是否有效没有数据支撑；没有 query 指令、领域适配或误召回分析，等于把通用语义相似直接当成社区搜索相关度。
- 长文处理粗糙：固定按 2000 字符截断会丢失长帖尾部语义；单个向量是整段文本的均值表示，长帖主题被稀释，短帖/标题帖被放大；标题、标签、正文混成一段，没有比例设计。

### 6.3 RRF 融合有明显缺陷

- 只看名次，不看置信度：语义路第 1 名可能是距离 `0.05` 的强匹配，也可能是 `0.54` 勉强过线的弱匹配，在 RRF 中权重相同；字面路精确标题命中的第 1 名和正文蹭词的第 1 名等价。结果是“勉强及格的双路命中”可能压过“单路非常强”的结果。
- 两路都平庸不等于共识可信：宽泛词在字面路和语义路都可能中等命中一片模板帖，RRF 给它们双份加分，反而压过真正的精确结果；没有逐路最低分、没有分数归一化。
- 每路固定截断 50 条再融合：第 50 名与第 51 名的差距在 RRF 里消失，候选池边缘一有变化（新帖、下架、向量更新）结果就跳变。
- 第三路（`pg_trgm`）没有真正参与同一次融合：只在“字面命中少于 20 条”时启用，19 条和 20 条会走出两套结果集；补出来的候选如何参与 RRF、算哪一路 rank、怎样去重，方案未定义；2–3 字短词和编码类查询恰恰是误召回风险最高的场景，此时放开 trgm 补足风险大于收益。
- 融合只对“相关度排序”成立：`sort=latest`、分类分组与全局 RRF 的关系未定义，每次请求实时重算也没有排名快照。

### 6.4 降级、分页与一致性设计互相冲突

- 中途降级会打断同一列表：第一页走 hybrid、第二页 Embedding 超时走 lexical，两套排名体系完全不同，翻页必然重复或漏帖；方案只说“任意失败自动降级”，没有说同一搜索会话要固定模式或排名快照。
- `page/page_size + 最大 10 页` 与动态排名天然冲突：OFFSET 分页要求排名稳定，而 RRF 排名随 embedding 回填、模型更新、下架、可见性变化持续变化；没有游标或快照，翻页一致性无法保证；最多 10 页直接截断深翻需求。
- 全分类分组与全局 RRF 不自洽：现有产品规则要求全部分类按分类分组连续展示，方案的 SQL 是全局 RRF 排序后直接分页，没有定义分组与组内/组间顺序。
- 向量与当前内容不一致时仍可能参与检索：方案只设计了“写回时防止旧任务覆盖新内容”，查询时却只判断 `embedding IS NOT NULL`，没有强制“向量 hash = 当前内容 hash、向量模型 = 当前模型”；编辑后、Worker 延迟/失败/进 `dead`、模型切换期间，旧向量或异构模型向量会继续影响排序。
- 删除/下架/新发布的生命周期不完整：下架只靠查询过滤会让 HNSW 过滤后召回更差，旧向量长期留在索引；新帖发布、审核通过、重新公开是否入队方案未覆盖；任务状态机缺少 lease/claim 标记，僵尸回收后两个 Worker 仍可能互相覆盖状态；`dead` 后无自动恢复路径，退避没有 jitter，多实例会同时重试。

### 6.5 缓存、熔断与成本控制缺位

- 只防“API 失败/超时”，不防“API 被调用太多次”：任意唯一查询都能触发外部 embedding 调用，没有按账号/全局 QPS 或成本配额，`singleflight` 只在单实例有效。
- 缓存 key 的“规范化查询”没有定义（大小写、全半角、空白、NFC、标点）：过松会让不同查询共享错误向量，过紧会失去缓存收益。
- 缓存 value 没有版本/维度/完整性校验，模型或维度变化时旧缓存可能被当成有效数据。
- 熔断器缺少半开、最小样本量、超时是否计入失败、每实例还是全局等定义。
- 降级链顺序是反的：把依赖新分词扩展的 `tsvector` 路当作主字面路，把现有精确搜索降级为“trgm 兜底”；一旦分词扩展或向量回填有问题，降级后的“字面”反而比现在更差。

### 6.6 产品行为与评测设计不成立

- 排序契约从确定性规则（精确标题 > 标题包含 > 正文包含，同级按时间）变成不可解释的黑盒分数：为什么某帖排前面无法解释，也无法写稳定的行为验收；方案示例中的“正文顺带提及的跑题帖排末位或被拦截”没有机制保证。
- 缺少查询路由：不是所有查询都适合混合检索。编号、精确词、短词、引号短语应禁用或降权语义路；长句、口语化、描述型查询才该放开语义。当前设计对所有查询一律 hybrid，带来“精确查询被语义噪声干扰”和“长查询字面零命中”两头问题。
- 评测集与指标设计不足：80–100 条样本太小、来源与标注协议不明；`Recall@10/MRR@10` 不适配“分页 + 分类分组 + 首屏展示”的实际体验；baseline 若用新实现的 lexical 路对比，会掩盖相对现有线上排序的回归；阈值/权重在评测集上校准没有留出集，过拟合风险高；只测“缓存命中 p95”回避了冷缓存和长尾查询；没有线上灰度指标（零结果率、重搜率、翻页继续率、点击）与回滚判据。

**小结：需要先重构的三点**

1. **三路各自的目标和边界**：字面路保持精确匹配；语义路只对适合语义的查询补充召回；trgm 是精确回退，而不是“20 条阈值”的第三路。
2. **排序融合的置信度与稳定性**：不能只看名次；需要阈值/归一化、稳定 tie-break，以及同一搜索会话内的排名快照或游标一致性。
3. **降级与生命周期闭环**：同一次搜索不能中途换排名体系；向量必须与当前内容 hash、模型版本强一致；下架/新发布/模型切换/任务恢复需要明确状态机。

---

## 7. 方案能满足什么与能力边界

### 7.1 能满足什么

在 10 万级帖子、中文文本、单 PostgreSQL 的校园社区场景里，可以支撑：

1. **帖子文本的关键词检索**：标题、正文、标签命中，标题/标签/正文有字段权重区分，能返回一页可用的结果。
2. **有限的语义泛化**：对通用中文的同义、近义、口语化描述能召回字面零重合的帖子（如“出大二微积分课本”对“二手教材转让”），效果取决于通用 embedding 对语料的适配程度。
3. **分类范围 + 相关度/最新排序 + 分页 + 历史**等现有搜索产品能力（需按现有契约正确接入）。
4. **基础容错与灰度**：Embedding 服务超时/故障/熔断时可退回字面检索，接口仍可用；全局开关和请求级模式可回滚；写帖子不被外部调用阻塞；向量异步补齐。
5. **低组件数量、小规模可运维**：无需引入 Elasticsearch/向量数据库，单库加 HNSW 索引和任务表即可运行；10 万篇量级内存约 1GB 级，便于回填、调参和排查。
6. **够用的搜索增强**：对“找闲置、找搭子、找教材”这类短文本社区搜索，能做到“能搜到、大致排序合理、偶有语义惊喜”。

### 7.2 结构性局限

以下是选择“字面 + 单向量 embedding + RRF + 单 PostgreSQL”后必然存在的上限，即使实现完全正确也存在。

1. **语义理解只有一层向量，理解不了真正的搜索意图**
   - 没有查询理解层：拼写纠错、拼音/同音字、繁简转换、缩写/黑话词典、同义词扩展、意图识别、实体/课程/楼栋/编号抽取都没有，全部压给通用 embedding。
   - 单 dense 向量分不清意图方向（“出二手教材”与“求二手教材”）、否定/限定（“不要大二的”“无中介”“期末用”）、属性与数值（价格、年级、课程代码、宿舍号、学期、成色）、数字大小与时间先后。
   - 没有 Cross-Encoder / LLM 重排（V1 明确不做），排序上限是“通用向量相似度 + 词面排名”，不是理解查询后的重排。
   - 校园黑话、新梗、缩写、课程绰号、当学期热点不在通用模型分布里，语义路要么召不回，要么泛化过头；模型固定后质量基本固定，换模型又要全量重 embedding。
2. **召回池和结果集有硬上限，热门查询与深翻页能力弱**
   - 两路各取 top-50 再 RRF：热门词可能有几千条匹配，只有前 50 条有机会进入排序，第 51 条以后全部丢弃；翻几页后基本只剩两路 50 条的残差，结果很快变差或“搜空”，不支持“把所有相关结果按好顺序翻完”。
   - 每路截断 + RRF 只看名次不看置信度，排序精度上限低：没有 BM25 类概率模型、没有学习排序、没有用户点击/停留/互动反馈；阈值、`k=60` 只是经验常数。
   - 没有多样性、去重、折叠、同作者/同模板降权：模板化的拼车、失物招领、转让帖容易占满候选，语义近邻尤其会“同模板互相拉高”。
   - 没有时效衰减、新鲜度、热度或个性化（V1 明确不做）：上学期教材转让、过期拼车、已解决招领仍可能长期排前，满足不了“现在有用”的隐含需求。
   - HNSW 是近似检索，没有召回率保证；带分类过滤后召回进一步下降，系统也无法说明语义路实际漏了多少。
3. **搜索范围和模态很窄**
   - 只搜已发布帖子的标题/标签/正文：评论/回复（很多有效信息在评论里）、作者、图片 OCR、链接、用户、私信都不在范围内；不做以图搜帖/多模态。
   - 只有“关键词 + 可选分类”一种查询形态：没有时间范围、价格、状态、是否解决、作者、精确标签、排除词、布尔逻辑、引号短语、通配符、搜索建议/自动补全、错别字纠正、结果高亮片段。
   - 以中文分词为主：英文词形变化、中英混合、代码/编号类查询、繁体、拼音输入、纯符号/短串表现都弱；编号类只靠“trgm 兜底”，效果和覆盖不稳定。
   - 没有搜索摘要/高亮/解释：用户看不出这条为什么被搜出来，也看不到命中了哪一句；语义命中尤其难以判断是否跑题。
   - 它是“检索帖子”，不是“回答问题/做知识聚合”：没有实体汇聚、统计、聚合、问答能力。
4. **时效与一致性只能是最终一致，做不到强实时/强一致**
   - 向量异步生成：新帖/编辑后存在窗口期内“字面能搜到、语义搜不到”，或旧向量仍参与排序；外部 API 退避、进 `dead`、模型切换时窗口可能拉长。
   - 删帖/下架若只靠查询过滤，物理向量仍在索引里：过滤后 HNSW 候选更少、召回更差，数据保留与合规上也没有真正删除。
   - 模型切换需要全量重算；切换期间新旧模型向量共存距离不可比，方案没有并行版本/灰度切换机制，基本只能“关语义 → 重算 → 再开”。
   - RRF 排名每次查询实时重算：向量回填、新帖、下架都会改变排序，同一搜索翻页/刷新时顺序会漂移；要稳定分页就必须快照或游标，这是查询时融合动态索引的固有代价。
   - 降级策略天然是模式切换：hybrid 降到 lexical 会换一套排名，同一列表续页无法保证一致（需会话内固定模式/快照，方案未涉及）。
5. **规模、延迟与成本上限**
   - 定位是 10 万级单库：10 万 × 1024 维 HNSW 约 0.8–1.2GB 内存，加上 GIN、tsvector、任务表和页缓存都挤在同一个 PostgreSQL 里；到百万级、频繁编辑/大流量写入时，索引重建、写入放大、内存、连接池都会成为瓶颈，方案没有分区/多副本/分片的演进路径。
   - 只有缓存命中的查询可能达到低延迟；规范化后未命中的查询要直接走外部 Embedding API（硬超时 200ms）+ 数据库查询；长尾查询没有缓存收益，延迟由外部服务和网络决定。
   - 外部 Embedding API 的可用性、限流、延迟、并发直接绑定语义路质量；断网、配额用尽、供应商故障时语义能力等于消失，只剩字面路。
   - 文档向量表示受限：正文按 2000 字符截断 + 单向量，长帖和后半段信息会丢失/被稀释；没有段落级召回和聚合，长文召回质量不可控。
   - 成本随“唯一查询数 × 时间”增长（24h 缓存只是缓解），若没有全局 embedding QPS 预算/按账号限流，长尾或恶意随机查询会直接放大外部调用成本。
6. **效果演进和可运营性受限**
   - 没有行为反馈闭环：点击、重搜、零结果、翻页继续率、停留等信号都没有进入排序或评测；质量只能靠离线 80–100 条标注集校准，小样本、易过拟合，语料/黑话/热点一变就漂移。
   - RRF 融合结果不透明：出问题时很难解释是哪一路召回错、阈值错还是权重错，只能看总排名，难以按查询类别定位。
   - 阈值、权重、`ef_search`、截断 50 都强依赖语料分布；换模型/扩容/词库变化都要重新校准和回归，长期维护成本在方案里没有体现。
   - 隐私与合规限制：帖子和查询词发到第三方托管 API 时，隐私敏感内容、不想外发的校园数据都不能用这套语义路；方案默认依赖外部服务，没有自部署/离线模型的备选路径。
7. **明确不在范围内（V1 设计边界，不是缺陷但要知道）**
   - 不做 Cross-Encoder 重排、不做多模态/图搜、不做个性化推荐、不做热度/时间衰减混排、不做独立搜索引擎/向量库；
   - 不搜评论、用户、图片内容、私信；
   - 不提供查询语法、纠错、联想、自动补全、结果高亮、知识问答、聚合统计；
   - 不提供严格的实时语义可搜、强一致排名和百万级以上扩展方案。

### 7.3 一句话能力边界

这套方案能做到的是：

> **在 10 万级校园帖子文本里，关键词查得到，同义/口语描述能捞到一部分，相关的大体能排到前面，模型或服务挂了还能退回字面检索不崩。**

它做不到的是：

> **真正理解“我要什么”（意图、否定、属性、编号、错字、拼音、校园黑话）；保证召回全/排序准；跨评论/图片/用户/多模态；百万级扩展；强实时强一致；可解释且会随使用反馈进化的搜索。**

定位一句话：它是**单库 + 通用 embedding 的“够用型关键词搜索增强”**，不是一个“懂校园语义的搜索引擎”。这是 V1 的合理取舍，但产品预期不能超过这个边界。
