# 搜索相关度阶段一运行与回退说明

适用于 [SEARCH-REDESIGN-01](../tasks/SEARCH-REDESIGN-01.md) 阶段一实现。默认配置不启用混合检索；未配置 `search` 时保持现网字面搜索与原有响应。

## 配置与默认值

运行时 `community.config.json` 新增可选 `search` 与 `searchRedis` 字段（严格拒绝未知字段）：

- `search.enabled` 默认 `false`；开启后默认 `rolloutPercent: 100`（显式设置 `rolloutPercent` 或 `rolloutAccountIds` 可灰度）。
- `search.embeddingClient` 默认 `mock`（本地确定性 stub，不访问网络）；`http` 时必须配置 `embeddingEndpoint`（HTTPS，或本机回环 HTTP 仅用于本地 stub），模型/维度默认 `BAAI/bge-m3` / `1024`。
- `embeddingApiKeyFile` 指向权限为 `0600` 的独立密钥文件（也支持环境变量 `HNUHOLE_SEARCH_EMBEDDING_API_KEY_FILE`），密钥不写入仓库、配置、日志或数据库。
- `searchRedis` 可选；未配置时使用进程内有界 LRU 查询向量缓存（Redis 故障按未命中处理）。
- 其余阈值（超时 200ms、候选池 200、语义 TopK 200、距离阈值 0.55、RRF k=60、熔断/预算/Worker 重试参数）见 `internal/searchrelevance/config.go` 的默认值，均可通过配置覆盖并在启动时校验。

启动时执行迁移 `0060_post_search_hybrid.sql` 与 `infra/postgres/grant-community.sql`；`WithPosts` 会校验向量 schema 与权限，并调用 `configure_post_search_vectors` 同步格式版本/模型/维度。未变更时为空操作；变更会清空旧向量/任务并为可见帖子重新入队。

## 开关与回退

1. **全局硬关闭**：将 `search.enabled=false`（或调用管理员接口 `POST /api/v1/moderation/search-rollout`，`{"enabled":false,"rolloutPercent":0}`）。新搜索立即返回 `X-Search-Mode: lexical_only`；已开始的 hybrid 游标按 FR-1.5.4 返回 `CURSOR_INVALID`，不静默切换排序。
2. **请求级回退**：请求体增加 `"mode":"lexical"`，始终返回纯字面结果（`lexical_only`），用于 A/B 或手动回退。
3. **灰度**：`rolloutPercent` 按账号哈希分桶，或 `rolloutAccountIds` 白名单；管理员接口 `POST /api/v1/moderation/search-rollout` 可动态调整并写入 `c_posts.post_search_debug_audit`。
4. 回退后如需确认字面结果一致性，使用 `mode=lexical` 与 `search-eval` 的 `baseline`/`hybrid` 报告对比；搜索历史、参数校验与错误码不受模式影响。

## 运维入口

- 向量回填：`go run ./cmd/search-backfill -dsn <runtime-dsn> -batch-size 100 -qps 5 [-dry-run] [-after-id <uuid>] [-max-batches N]`，输出扫描/入队/跳过数量与断点 `lastPostId`，可重复执行。
- 死任务与队列：`go run ./cmd/searchctl -dsn <runtime-dsn> -op stats|list-dead|requeue-dead|tasks [-state dead] [-limit 100]`。
- 管理调试视图（需要现有审核 `ADMIN` 角色与 Bearer）：
  - `POST /api/v1/moderation/search-debug`：请求同搜索字段（`keyword` 必填，可选 `mode/channelId/sort/limit`），返回模式、降级原因、候选计数、各路排名/融合分数/参数与阶段耗时；不返回正文、原始查询词或内部敏感分数给普通搜索客户端；访问写入审计表（仅保存查询 SHA-256）。
  - `POST /api/v1/moderation/search-rollout`：动态开关/灰度。
  - `POST /api/v1/moderation/search-metrics`：指标快照与告警列表。
- 指标/日志：每次搜索输出结构化 `post_search` 日志（仅 `q_len`、模式、降级、候选数、耗时等，不含查询词/正文/标签/密钥）；Worker 输出任务结果与队列指标，告警以 `post_search_alert` 记录。

## 故障演练要点

- Embedding 超时/错误/无效向量/预算耗尽/熔断打开：返回 HTTP 200 与字面结果，`X-Search-Mode: lexical_fallback`，游标绑定降级模式。
- 文档索引状态不可用：字面路回退全量扫描，`X-Search-Mode: trgm_fallback` 并输出 `post_search_trgm_fallback` 警告。
- Redis 故障：按未命中处理，不导致搜索失败。
- 删除/下架/隐藏/擦除：触发器立即删除向量与未完成任务；Worker 写回前再次校验可见性，条件写回失败即丢弃旧结果。
