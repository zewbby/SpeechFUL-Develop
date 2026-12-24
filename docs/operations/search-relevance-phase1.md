# 搜索相关度阶段一运行与回退说明

适用于 [SEARCH-REDESIGN-01](../tasks/SEARCH-REDESIGN-01.md) 阶段一实现。默认配置不启用混合检索；未配置 `search` 时保持现网字面搜索与原有响应。

## 配置与默认值

运行时 `community.config.json` 新增可选 `search` 与 `searchRedis` 字段（严格拒绝未知字段）：

- `search.enabled` 默认 `false`；`rolloutPercent` 必须显式配置，**不存在省略后自动改为 100 的推断**：显式 `0` 表示 0% 灰度（仅 `rolloutAccountIds` 白名单账号可用；无白名单即无人 eligible）。全量开启示例：`{"enabled":true,"rolloutPercent":100}`。
- `search.workerEnabled` 默认 `false`，是独立的向量预热开关。`enabled=false` 且 `workerEnabled=false` 时不调用 `configure_post_search_vectors`、不为存量/新帖入队、Worker 不抢占任务；需要先回填/预热向量但暂不开放读路径时显式设置 `workerEnabled: true`。
- `search.embeddingClient` 默认 `mock`（本地确定性 stub，不访问网络）；`http` 时必须配置 `embeddingEndpoint`（HTTPS，或本机回环 HTTP 仅用于本地 stub），模型/维度默认 `BAAI/bge-m3` / `1024`。**非 dev/test 环境禁止 mock 配置残留（即使 `enabled=false` 启动也会被拒绝）**；运行时通过管理员接口开启 hybrid 时会再次按启动环境与实际 Embedding 客户端校验，失败返回 `400 SEARCH_CONFIGURATION_INVALID`，不修改开关、不配置向量表、不写审计。开发/测试环境可使用 mock。
- `embeddingApiKeyFile` 指向权限为 `0600` 的独立密钥文件（也支持环境变量 `HNUHOLE_SEARCH_EMBEDDING_API_KEY_FILE`），密钥不写入仓库、配置、日志或数据库。
- **本地 self-hosted Ollama（已用于阶段一真实模型验收）**：使用现有 HTTP Embedding 客户端，配置 `embeddingClient: "http"`、`embeddingEndpoint: "http://127.0.0.1:11434/v1"`（客户端会追加 `/embeddings`，对应 Ollama OpenAI 兼容端点 `/v1/embeddings`）、`embeddingModel: "bge-m3"`、`embeddingDimension: 1024`。本机回环 HTTP 仅用于本地 Ollama；远程端点仍要求 HTTPS。本地 Ollama 需预先启动并预热模型（首次冷加载实测约 44s，超过配置最大超时 5s 与默认 200ms）；预热后单条查询实测 p50 约 11ms、p95 约 25ms，16 条批量约 157–175ms。默认 keep-alive 5 分钟后模型可能卸载，空闲后的首个查询会按设计降级为字面结果并在后续请求恢复；生产使用时应保持 Ollama 服务/模型预热（或由向量回填先行加载）。本地模型实测参数：`maxCosineDistance: 0.45`、`rrfK: 60`、`lexicalWeight: 1`、`semanticWeight: 1`（仅校准集选择，留出集验收）。
- `searchRedis` 可选；未配置时使用进程内有界 LRU 查询向量缓存。启动时 Ping 失败会记录告警并回退 LRU（不再阻止服务启动）；运行期 Redis 故障同样按未命中回退 LRU。
- 候选池：字面路与语义路初始各 200（`candidatePool`/`semanticTopK`，可配置），按 `postId` 去重后融合；精确字面保护、融合权重、RRF `k=60`、距离阈值 `0.55`（本地 bge-m3 校准后实测 `0.45`）均可配置并在启动时校验。
- 其余阈值（查询 Embedding 硬超时 200ms、单查询缓存 TTL 24h、熔断/预算/Worker 重试参数）见 `internal/searchrelevance/config.go` 的默认值。Worker 默认批量 `8` 且不超过默认 vector-worker 账号 QPS `10`；预算/熔断拒绝不消耗任务 attempts，任务回到 `pending` 并以 250ms 短延迟等待配额（避免回填/批量首次 configure 产生重试风暴或 dead）。

启动时执行迁移 `0060_post_search_hybrid.sql` 与 `infra/postgres/grant-community.sql`；`WithPosts` 会校验向量 schema 与权限，并在 `enabled || workerEnabled` 时调用 `configure_post_search_vectors` 同步格式版本/模型/维度。未变更时为空操作；变更会清空旧向量/任务并为可见帖子重新入队。**运行时开关/灰度仅保存在进程内存，且进程 Embedding 客户端模型/维度必须与 DB vector settings 一致**：多实例部署需逐实例协调更新灰度（或保持单实例/前置控制面），滚动升级时模型/维度不一致的实例会拒绝写错模型向量并对搜索降级为字面结果（`embedding_config_mismatch`）。管理员接口 `POST /api/v1/moderation/search-rollout` 启用前要求向量设置已按当前客户端配置预热，否则返回 `409 SEARCH_NOT_PREWARMED`（不会在 C Gate 事务内执行长 configure）；首次开启请先在启动配置使用 `enabled:true` 或 `workerEnabled:true`/回填预热。

## 向量与 ANN 索引架构

- 每条有效向量在 `c_posts.post_search_embeddings` 持久化 `embedding`（float32 原始字节）、`embedding_i8`（归一化 int8 粗排载荷）、`embedding_i16`（归一化 int16 重排载荷）、`sign_bits`（128 字节符号位预筛码），并绑定 `content_hash`、`embedding_model`、`dimension`。
- 查询路径不在请求事务内加载或重建全量 float32 向量/LSH 索引。Worker 在后台按索引版本（`post_search_index_revision_seq`，未调用前逻辑版本为 0，首次 `nextval` 为 1）预热紧凑快照：`sign_bits` + `embedding_i8`（100k×1024 约 115MB/进程）。请求路径先在快照内做 Hamming 预筛（最多 5000 个候选），再对候选做 int8 余弦粗排保留 512 个，随后仅从 PostgreSQL 读取这 512 条 `embedding_i16` 重排，并只对最多 400 条候选做可见性/频道/屏蔽元数据查询；绝不读取全量 float32 向量。快照未就绪或过期时回退为从 PostgreSQL 读取紧凑 `sign_bits` 与候选 `embedding_i8`，算法与结果一致。
- 字面候选查询与语义 Embedding/候选查询并发执行（两个只读事务，各自复核内容/配置 revision），避免语义开销叠加在高命中和短词字面查询上；事务内使用 `plan_cache_mode=force_custom_plan`，字面标签匹配在一次 `unnest` 扫描中同时计算包含与精确匹配。
- 小规模语料（≤4096 条有效向量）使用 float32 精确扫描，避免小语料上的 ANN 召回损失；大规模语料走持久化预筛。固定 100k 评测的 ANN Recall@50 为 0.9517（小语料 0.9999），见评测报告。

## 开关与回退

1. **全局硬关闭**：将 `search.enabled=false`（或调用管理员接口 `POST /api/v1/moderation/search-rollout`，`{"enabled":false,"rolloutPercent":0}`）。新搜索立即返回 `X-Search-Mode: lexical_only`；已开始的 hybrid 游标按 FR-1.5.4 返回 `CURSOR_INVALID`，不静默切换排序。
2. **请求级回退**：请求体增加 `"mode":"lexical"`，始终返回纯字面结果（`lexical_only`），用于 A/B 或手动回退。
3. **灰度**：`rolloutPercent` 按账号哈希分桶，或 `rolloutAccountIds` 白名单；管理员接口 `POST /api/v1/moderation/search-rollout` 可动态调整并写入 `c_posts.post_search_debug_audit`。
4. 回退后如需确认字面结果一致性，使用 `mode=lexical` 与 `search-eval` 的 `baseline`/`hybrid` 报告对比；搜索历史、参数校验与错误码不受模式影响。

## 运维入口

- 向量回填：`go run ./cmd/search-backfill -dsn <runtime-dsn> -batch-size 100 -qps 5 [-dry-run] [-after-id <uuid>] [-max-batches N]`，输出扫描/入队/跳过数量与断点 `lastPostId`，可重复执行。
- 死任务与队列：`go run ./cmd/searchctl -dsn <runtime-dsn> -op stats|list-dead|requeue-dead|tasks [-state dead] [-limit 100]`。
- 管理调试视图（需要现有审核 `ADMIN` 角色与 Bearer；已写入 `packages/openapi/moderation-api.yaml`）：
  - `POST /api/v1/moderation/search-debug`：请求同搜索字段（`keyword` 必填，可选 `mode/channelId/sort/limit`），返回模式、降级原因、候选计数、各路排名/融合分数/参数与阶段耗时；`mode=lexical`、`sort=latest` 或带 `postId` 时走纯字面诊断路径，不调用 Embedding 客户端；不返回正文、原始查询词或内部敏感分数给普通搜索客户端；访问写入审计表（仅保存查询 SHA-256）。
  - `POST /api/v1/moderation/search-rollout`：动态开关/灰度。
  - `POST /api/v1/moderation/search-metrics`：指标快照与告警列表。
- 指标/日志：每次搜索输出结构化 `post_search` 日志（仅 `q_len`、模式、降级、候选数、耗时等，不含查询词/正文/标签/密钥）；Worker 输出任务结果与队列指标，告警以 `post_search_alert` 记录。`TaskDead` 是当前 DB dead 队列 gauge（每次刷新覆盖而非累加，重排后告警消除）。
- **响应兼容与 opt-in**：旧客户端默认响应不含 `explanation` 字段；只有请求头 `X-Search-Explanation: v1` 才返回 `PublicPostCard.explanation`（非法/重复头返回 400），CORS 暴露 `X-Search-Mode` 并在 preflight 允许 `X-Search-Explanation`；`X-Search-Mode` 也覆盖 429 与提前失败响应。
- **死任务与索引 revision**：post 下架（`visibility='DELETED'`）/隐藏会删除向量并推进 `post_search_index_revision_seq`；删除路径同样无条件推进 revision，Worker 强制刷新或后台刷新后快照不包含已移除帖子。后台 Worker 快照刷新节流为至少 5 秒（显式 `RefreshSignIndex` 强制刷新），避免 100k 回填期间每 tick 全量重载。

## 故障演练要点

- Embedding 超时/500/网络失败/无效向量/预算耗尽/熔断打开：返回 HTTP 200 与字面结果，`X-Search-Mode: lexical_fallback`，游标绑定降级模式。
- 文档索引状态不可用：字面路回退全量扫描，`X-Search-Mode: trgm_fallback` 并输出 `post_search_trgm_fallback` 警告。
- Redis 故障：按未命中处理并回退进程内 LRU，不导致搜索失败。
- 删除/下架/隐藏/擦除：触发器立即删除向量与未完成任务；Worker 写回前再次校验可见性，条件写回失败即丢弃旧结果。
- 已在一次性 PostgreSQL + 本地 httptest stub/本地 mock 上执行超时、500、网络失败、缓存故障、预算耗尽、全局关闭与请求级回退演练，结果见 `docs/tasks/evidence/SEARCH-REDESIGN-01/drill-report.json`。
- 已用本地 Ollama `bge-m3` 真实 HTTP 端点执行一次性 PostgreSQL + `SearchPosts` 小规模端到端（worker 通过 HTTP 写回 1024 维向量、hybrid 语义候选与 `X-Search-Mode: hybrid`），并验证不可达端口/HTTP 超时下 `lexical_fallback`；证据见 `docs/tasks/evidence/SEARCH-REDESIGN-01/real-http-e2e-report.json`。真实模型离线校准/留出报告见 `real-bge-m3-calibration-sweep.json`、`real-bge-m3-calibration.json`、`real-bge-m3-holdout.json`、`real-bge-m3-calibration-record.md`；安装与维度验证见 `real-bge-m3-ollama-install.md`。
- 外部托管 Embedding 供应商未使用（未配置外部端点/密钥）；外部供应商数据合规与外部供应商故障演练不适用于本次本地 Ollama 验收，未执行。
