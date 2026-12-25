# SEARCH-REDESIGN-01 — 搜索相关度阶段一：基础可靠性与可评测的混合检索

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-redesign`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop`；未创建 PR
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户 2026-12-22 指令，按 `docs/design/search-relevance-phase1-requirements.md` 实现阶段一；只做阶段一；不 push、不建 PR、不合并、不部署；保留现有三份未跟踪 `docs/design` 文档；默认功能开关关闭；Embedding 使用可配置客户端与本地 mock/stub，不访问真实外部 API、不写真实密钥；按模板建立/更新本记录。2026-12-22 主 Session 复核后按返工清单继续修复（未推送、未合并、未部署）；本轮继续处理复核遗留项并本地提交。2026-12-24 用户决定放弃 OpenCode 外部 Embedding，改用本机本地 Ollama + bge-m3（1024 维）完成阶段一真实模型验收；桌面的 OpenCode Key 不使用、不写入任何文件/日志/报告。
- 需求确认：以阶段一需求文档为验收口径；保留不区分大小写字面子串、分类分组连续展示、游标分页、`sort=latest`/`postId` 既有行为；新增 `mode`、`X-Search-Mode`、可选解释字段均为向后兼容扩展；`enabled=false` 且 `workerEnabled=false` 时不配置向量表/不入队/Worker 不抢占任务，预热使用显式 `workerEnabled`；非开发/测试环境禁止 mock 配置残留（即使启动时 `enabled=false`），运行时开启 hybrid 再次校验环境与实际 Embedding 客户端。2026-12-24 已用本地 self-hosted Ollama bge-m3 完成真实模型离线评测/阈值校准与真实 HTTP 端到端验收；外部托管 Embedding 供应商未使用，其数据合规与成本口径不适用于本次本地模型验收，且不以 mock 结果冒充真实模型结果。真实生产硬件性能口径仍未确认。
- 更新日期：2026-12-24
- 状态：实现 已完成（阶段一 + 两轮复核返工 + 本地 bge-m3 真实模型验收 + PR #57 CI/pr-review 修复轮；代码提交 `0f1797fca53576a51e9603eec07657fba332fe7f`、`57dbfaf55a6f2917a59bd00b189a84889889e159`、`ebb4b0915850f2e9abfbfdbf3cc89ba3d4c8d721`）；验证 分项：Go 构建/静态/单元/race、真实 PG 搜索与模式回归、角色审计与 Goose 全量迁移、OpenAPI/契约、Flutter 聚焦测试、mock 离线评测、真实 PostgreSQL 100k 三轮性能（mock 稠密向量）、本地故障注入与回滚演练、本地 Ollama bge-m3 安装/维度验证、真实模型校准集/留出集离线评测（v2 不重叠资产）、真实 HTTP PostgreSQL 端到端与降级验证、PR #57 CI 修复与 pr-review 全部必修项验证 PASS；完整 Flutter 套件此前 FAIL（同环境基线 `aa6411c` 同样失败，属既有存储/夹具环境问题；本轮聚焦 75 项通过）；外部托管 Embedding 供应商未使用（合规/外部供应商故障演练不适用、未执行）；合并 未合并；发布 未发布

## 目标与范围

交付阶段一基础混合检索：字面检索真值不变；可配置 Embedding 客户端（默认本地 mock，可选 OpenAI 兼容 HTTP）、查询向量缓存/合并/超时/熔断/预算与降级；语义候选、距离阈值与持久化 ANN 预筛；RRF 融合与确定性并列规则；分类分组与游标会话绑定；向量内容 hash、任务状态机（pending/processing/retry/dead）、Worker 与回填/重排 CLI；结构化日志、进程内指标、告警与管理员调试接口；固定合成评测资产、离线评测与性能工具。

不包含阶段二及以后：查询理解/词典/拼音/错别字、Cross-Encoder 重排、评论/OCR/用户搜索、结构化筛选、独立检索引擎/向量库、多模态、A/B 平台与生产部署。

## 接口与依赖

- 接口：`POST /api/v1/post-search` 新增可选 `mode=hybrid|lexical`；所有搜索响应新增 `X-Search-Mode`（`hybrid`/`lexical_only`/`lexical_fallback`/`trgm_fallback`）；`PublicPostCard` 新增可选 `explanation`（`matchedFields`/`snippet`/`semantic`）；OpenAPI `packages/openapi/post-api.yaml`、`packages/openapi/moderation-api.yaml` 与移动端 `PostCard` 已同步。既有字段、错误码、搜索历史、分类分组、`sort=latest`、`postId` 行为不变。
- 新增管理接口（需现有审核 `ADMIN` 角色，写入审计表；已写入 OpenAPI 并测试）：`POST /api/v1/moderation/search-debug`、`POST /api/v1/moderation/search-rollout`、`POST /api/v1/moderation/search-metrics`。运行时开启配置校验失败返回 `400 SEARCH_CONFIGURATION_INVALID`，不修改状态、不写审计。
- 迁移：`services/api/migrations/0060_post_search_hybrid.sql`（向量设置/状态/向量/任务/调试审计表、规范化 hash 函数、写链路触发器、条件写回 RPC、配置 RPC、索引版本序列；向量表含 `embedding` float32、`embedding_i8` int8 粗排载荷、`embedding_i16` int16 重排载荷与 128 字节 `sign_bits` 预筛码）；`infra/postgres/grant-community.sql` 与 `services/api/authlab/privacy-role-audit.sql` 同步最小权限与审计清单。
- 运行时：`community.config.json` 新增可选 `search`、`searchRedis`；`search.enabled` 默认 `false`，`workerEnabled` 默认 `false`；`embeddingClient` 默认 `mock`（非 dev/test 环境即使 `enabled=false` 也拒绝 mock 配置残留；运行时开启再次按保存的环境与实际客户端校验）；密钥仅从权限文件/环境变量读取；Worker 随 C 进程启动但无活动开关时为空转。
- 基线：`origin/main` @ `aa6411c`；实现提交 `ba9081e879846db150842cd5f855c2b3c872da80`；首轮文档提交 `208b925`；首轮返工提交 `67bca59fd070d3b924f0fb05167756d6457ed93b`、`f6d0357`；本轮遗留项修复提交 `0f1797fca53576a51e9603eec07657fba332fe7f`；本地 bge-m3 真实模型评测/端到端提交 `57dbfaf55a6f2917a59bd00b189a84889889e159`；PR #57 CI/pr-review 修复提交 `ebb4b0915850f2e9abfbfdbf3cc89ba3d4c8d721`（本任务记录随后的 docs 提交）。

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
| 3. 故障注入与回滚演练 | 新增 `TestHybridFaultInjectionAndRollbackDrillsPostgres`：一次性 PostgreSQL + 本地 `httptest` stub + 本地 mock 演练 Embedding 超时、500、网络失败、Redis/缓存故障（回退 LRU）、预算耗尽、全局关闭（含旧 hybrid 游标 `CURSOR_INVALID` 与重新开启恢复）、请求级 `mode=lexical` 回退；输出 `drill-report.json`；2026-12-24 增补本地 Ollama 真实 HTTP 端点端到端与不可达/超时降级 | 7 个本地 stub 演练子测试全部 **PASS**；真实 HTTP e2e 与降级 3 场景 PASS（`real-http-e2e-report.json`）；外部托管供应商未使用，外部供应商故障演练不适用/未执行 |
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

结论：真实 PostgreSQL 10 万行、3 轮、20 样本/轮固定环境下，选择性查询缓存命中/冷缓存、高命中与短词相对基线劣化全部达到要求，`accepted=true`，性能门禁 PASS；该 10 万性能路径使用 mock 稠密向量（按要求未对 10 万合成语料逐条调用 Ollama），本地 bge-m3 已用于离线评测和小规模真实端到端，真实生产硬件性能口径仍未验证。

## 本地 bge-m3 真实模型验收（2026-12-24）

### 安装与维度验证

- WSL 非 root 安装官方 Ollama Linux 包 v0.40.25 到 `/home/hnuhole/.local/ollama`；进程 `ollama serve` PID `138514`，监听 `127.0.0.1:11434`，RTX 2060 SUPER CUDA 识别，`bge-m3:latest` 加载于 GPU VRAM（664MB）。
- OpenAI 兼容端点 `POST http://127.0.0.1:11434/v1/embeddings`，model=`bge-m3`：返回 1024 维向量（2 条校验，向量范数≈1，语义近邻余弦相似度 0.7538/距离 0.2462）。首次冷加载约 43.9s（超过配置最大超时 5s）；预热后 20 次单查询 p50 11.28ms / p95 25.17ms，16 条批量 157–175ms。
- 证据：`real-bge-m3-ollama-install.md`、`real-bge-m3-http-latency.json`。未使用/未写入桌面 OpenCode Key；外部托管供应商未访问。

### search-eval 真实 HTTP 支持

- `services/api/cmd/search-eval` 新增 `-embedding-client http|mock`、`-embedding-endpoint`、`-embedding-model`、`-embedding-dimension`、超时/批量/并发/QPS 及融合参数 flags；通过现有 `searchrelevance.NewHTTPEmbeddingClient` 接入本地 Ollama。
- 评估缓存支持文档/查询批量预加载与复用；真实 HTTP 模式下 100k 合成大语料 ANN 默认改用 mock 稠密向量近似并在报告显式标记 `annRecallAt50LargeSource=mock-local-approximation` 与说明，不逐条调用 Ollama；mock 模式经回归校验指标与既有 `offline-eval-report.json` 完全一致（nDCG@10 0.4013 / Recall@50 0.4600 / ANN 小 0.9999、大 0.9517）。

### 校准与留出集结果（bge-m3，120 文档 / 150 查询）

- **评测资产 v2（PR #57 修复）**：旧 `search-eval-v1` 的 holdout 有 15 条查询文本与 calibration 归一化后重叠（paraphrase/colloquial/typo_pinyin 各 5 条循环 topic），留出验收不独立。`cmd/search-eval-gen` 为第 25 条 holdout 改用同主题不同措辞的 5 组 alt 文本并增加同/跨 split 归一化重叠检测失败即退出；资产升级为 `search-eval-v2`（语料未改，qrels 目标保持；旧 v1 完整归档于 `search-eval-assets-v1/`）。新资产 calibration 90 / holdout 60，归一化跨 split 重叠 **0**；queriesSha256=`abe4f474c3384685249acee815586a7afe52338aa171e5591febde0de3f4a815`。
- 使用新 v2 资产以本地 Ollama bge-m3 重新校准（仅 calibration 90 查询）：`maxCosineDistance` 扫参 0.25–0.80；按“校准集总体 nDCG@10 最大且满足总体/召回不低于基线、精确/编号不退化率=1、乱码无关率=0”冻结 **D_max=0.45**（校准集 nDCG@10 0.5106、Recall@50 0.6444、精确/编号不退化=1、garbageBadRate=0）；权重/RRF k 扫参（semanticWeight 0.5/1.0/1.5/2.0、RRF k 30/60/100）在校准集指标一致，保留默认 `lexicalWeight=1`、`semanticWeight=1`、`RRFK=60`、`semanticTopK=200`、`candidatePool=200`。校准明细：`real-bge-m3-calibration-sweep.json`、`real-bge-m3-calibration-record.md`、`real-bge-m3-calibration.json`。
- 冻结后在新 v2 留出集 60 查询验收（`real-bge-m3-holdout.json`）：

| 类别 | 查询数 | nDCG@10 基线→hybrid | Recall@50 基线→hybrid | 零结果率 基线→hybrid | exact/identifier 不退化 | 乱码无关率 | semCount 均值 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 总体 | 60 | 0.3333→0.4858 | 0.3333→0.6667 | 0.667→0.333 | 1.0 | 0 | 5.53 |
| exact | 10 | 1.0000→1.0000 | 1.0000→1.0000 | 0→0 | 1.0 | — | 14.30 |
| identifier | 10 | 1.0000→1.0000 | 1.0000→1.0000 | 0→0 | 1.0 | — | 0.00 |
| paraphrase | 10 | 0→0.4971 | 0→1.0000 | 1.0→0.000 | — | — | 8.70 |
| colloquial | 10 | 0→0.4174 | 0→1.0000 | 1.0→0.000 | — | — | 10.20 |
| typo_pinyin | 10 | 0→0 | 0→0 | 1.0→1.0 | — | — | 0.00 |
| garbage | 10 | 0→0 | 0→0 | 1.0→1.0 | — | 0 | 0.00 |

- 新留出集总体 nDCG@20 0.3333→0.5041、MRR@10 0.3333→0.4503；paraphrase/colloquial nDCG@10 分别提升 0.4971/0.4174（基线 0，满足绝对提升≥0.03 且 Recall@50 不下降），阶段一离线目标 **PASS**；typo_pinyin 仍为 0（阶段二范围，如实记录）。
- 真实模型小语料 ANN Recall@50（120 文档 / 150 固定查询，真实 HTTP bge-m3）：**0.999867**；大语料 ANN Recall@50：**0.951667**（明确标记为 `mock-local-approximation` 100k 合成向量近似，非真实模型测量）。

### 真实 HTTP PostgreSQL 端到端与降级

- `TestHybridRealHTTPEmbeddingEndToEndPostgres`（一次性 PostgreSQL + 本地 Ollama HTTP 端点 + bge-m3/1024 维）：worker 通过真实 HTTP 完成 3 个向量任务并写回（embedding 4096B、i8 1024B、i16 2048B、sign 128B）；`SearchPosts` 返回 `X-Search-Mode: hybrid`、语义候选 1、语义命中 1 条，耗时约 38ms。
- 不可达端口 `127.0.0.1:1`：`lexical_fallback` / `embedding_error`；本地慢 stub 超过 50ms 超时：`lexical_fallback` / `embedding_timeout`；均返回字面结果。
- 证据：`real-http-e2e-report.json`。

## PR #57 CI / pr-review 修复轮（2026-12-24）

代码提交：`ebb4b0915850f2e9abfbfdbf3cc89ba3d4c8d721`（修复/测试/证据/运行说明）；详细验证摘要见 `docs/tasks/evidence/SEARCH-REDESIGN-01/review-fix-verification.md`。

| PR #57 项 | 修复内容 | 验证结果 |
| --- | --- | --- |
| CI-1 `TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres` | `internal/authprivacyruntime/moderation_lifecycle_postgres_test.go` 旧 schema 清理完整移除 0060 的 2 个 trigger、7 个函数、5 张表与 revision 序列；其他 legacy 清理继续使用 `removePreparedReadFixture` 的 0060 清理 | 真实 PG 聚焦回归 PASS（`TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres` 及子测试） |
| CI-2 `TestPrivacyDatabaseDiagnosticsPostgres` | 迁移 0060 仅对 PUBLIC 无条件 REVOKE；runtime/recovery/business 角色按 `pg_roles` 存在性动态 REVOKE，保留角色存在时的权限/审计结果 | 无 runtime/recovery/business 角色的一次性 PG 集群运行 `TestPrivacyDatabaseDiagnosticsPostgres` PASS；含角色 Goose 全量 59 迁移 + grant + `privacy-role-audit.sql` PASS |
| P1-3 calibration/holdout 15 条重复查询 | 生成器为 holdout 第 25 条使用同主题不同措辞 alt 文本并强制校验归一化后同/跨 split 无重叠；资产升级 v2；旧 v1 归档到 `search-eval-assets-v1/`；mock 报告不覆盖 | v2 cal 90 / hold 60 跨 split 重叠 0；重新完成 bge-m3 校准/holdout（上表）：留出集 nDCG@10 0.3333→0.4858、Recall@50→0.6667，阶段一目标 PASS；证据 `real-bge-m3-*` |
| P1-4 `enabled=true, rolloutPercent=0` 被提升 100 | 删除 `Effective()` 自动 100 推断；显式 0 即 0%（无白名单无人 eligible，有白名单仅白名单生效）；OpenAPI/运行说明更新 | `TestConfigDefaultsAndModePriority`、`TestHybridRuntimeZeroRolloutAndPrewarmGuardPostgres` PASS（无白名单 lexical_only；白名单账号 hybrid、其他账号 lexical_only） |
| P1-5 `explanation` 破坏旧 Flutter DTO | 默认响应不返回/防御性剥离 `explanation`；新增 opt-in 请求头 `X-Search-Explanation: v1`（非法/重复 400）；Go SearchQuery/HTTP/OpenAPI/Flutter discovery 客户端与测试同步 | `TestPostSearchHTTPModeHeaderAndExplanation`（无头不泄露、v1 返回、v2 400）、`TestHybridSearchModeFusionAndCursorPostgres`（默认 nil、opt-in 返回）PASS；Flutter analyze PASS、聚焦 75 项 PASS |
| P2-6 Unicode 规范化不一致 | Go 改用 `golang.org/x/text/cases` full lower（`cases.Lower(language.Und)`）对齐 SQL ICU lower | 新增 `İSTANBUL`、希腊 final sigma、德语 ß 对照，`TestHybridContentHashParityPostgres` PASS |
| P2-7 Worker 批次/QPS 预算冲突 | 预算/熔断拒绝改为 `deferSearchVectorTask`：不消耗 attempts、回 pending + 250ms 延迟；默认 `WorkerBatch=8` ≤ 默认账号 QPS 10 | `TestHybridWorkerBudgetDeferralDoesNotConsumeAttemptsPostgres`（WorkerMaxAttempts=1、QPS=1）PASS：pending attempts=0、无 dead，窗口后成功提交 |
| P2-8 `effectiveConfig` 切片数据竞争 | 每次调用分配/复制新的 `RolloutAccountIDs` 切片 | `TestSearchServicesEffectiveConfigConcurrentRace` + `go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy` PASS |
| P2-9 Redis 启动 Ping 失败阻断启动 | 新增 `optionalSearchCache`：Ping 失败告警并返回 nil 回退 LRU；运行期故障语义不变 | `TestOptionalSearchCacheRedisStartupFailureFallsBackToLRU` PASS |
| P2-10 `search-debug` 忽略 mode/sort/postId 且 lexical 仍可能 Embedding | `mode=lexical`、`sort=latest`、`postId` 走纯字面调试路径不调用 Embedding；OpenAPI 说明同步 | `TestHybridAdminDebugLexicalBypassesEmbeddingPostgres`（stub 调用计数 0，3 组合均 lexical_only）PASS |
| P2-11 lexical_fallback + trgm_fallback 续页切回 hybrid | `preparePostSearchBound` 在 `lexical_fallback` 会话保留排序模式，不被 trgm_fallback 覆盖；续页绑定词法且不重试 Embedding | `TestHybridLexicalFallbackWithTrgmFallbackCursorPostgres` PASS |
| P2-12 dead 指标每 tick 重复累加 | `RecordVectorTaskGauge` 覆盖当前 dead 数量（不再累加），事件计数拆分为 `RecordVectorTaskEvent`；Refresh 用 gauge | `TestMetricsVectorDeadIsGauge`、`TestHybridDeadTaskMetricIsClearedAfterRequeuePostgres` PASS（重复刷新仍为 1，重排后 0） |
| P2-13 删除/下架与 index revision | `refresh_post_search_embedding_state` 的 NOT FOUND 删除分支无条件推进 revision（覆盖 ON DELETE CASCADE 先删 state）；补删除/下架快照验证 | `TestHybridDeletePostAdvancesRevisionAndSnapshotExcludesPostgres` PASS（visibility DELETED 后向量删除、revision 推进、RefreshSignIndex 后快照不含旧帖） |
| P2/P3-14 其他高影响项 | 后台快照刷新节流 5s（显式 Refresh 强制）；客户端 model/dim 与 DB settings/task 一致性校验（不匹配搜索降级 `embedding_config_mismatch`、worker 延迟不写错向量）；admin rollout 启用前校验已预热（未 configured 返回 409 `SEARCH_NOT_PREWARMED`，不在 C Gate 内 configure）；`X-Search-Mode` 覆盖 429/提前失败并加 CORS expose，preflight 允许 `X-Search-Explanation`；文档索引查询失败真实回退全量字面扫描并标 `trgm_fallback`；补 exact boost 分数/排序断言；运行说明记录单实例/多实例灰度协调约束 | `TestHybridEmbeddingSettingsMismatchDegradesLexicalPostgres`、`TestHybridRuntimeZeroRolloutAndPrewarmGuardPostgres`（409/不写审计）、`TestPostSearchCORSExposeAndOptInPreflight`、`TestPostSearchRateLimitedCarriesModeHeader`、`TestHybridDocumentQueryFailureFallsBackToLiteralPostgres`、`TestFusionDeterministicExactPriorityTieBreakAndGrouping`、admin HTTP 409 映射测试 PASS |

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | `ba9081e` + `67bca59` + `0f1797f` + `57dbfaf` + `ebb4b0915850f2e9abfbfdbf3cc89ba3d4c8d721` | 完成阶段一代码、迁移、CLI、OpenAPI、移动端模型、运行说明、两轮复核返工、本地 bge-m3 真实模型评测与 PR #57 CI/pr-review 修复 |
| Go 格式/构建/静态检查 | `ebb4b09`；WSL2 Ubuntu 24.04，Go 1.22.2 | 修改/新增 Go 文件 `gofmt` 已执行；`go build ./...`、`go vet ./...` PASS |
| Go 单元测试（无数据库） | `ebb4b09` | `go test ./... -count=1` PASS（PG 集成测试无 DSN 时按既有机制跳过） |
| 单元竞态测试 | `ebb4b09` | `go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy -count=1` PASS（含 `TestSearchServicesEffectiveConfigConcurrentRace`） |
| 真实 PostgreSQL 集成/回归 | `ebb4b09`；一次性私有库 + 隔离脚本（`-race`） | 聚焦 `TestHybrid*|TestPostSchema*|TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres` 真实 PG 回归 **35 顶层 PASS / 0 FAIL / 2 SKIP**（SKIP 为 opt-in 性能/真实 e2e 默认；真实 HTTP e2e 经 env 单独 3/3 PASS）；无角色库 `TestPrivacyDatabaseDiagnosticsPostgres` PASS；证据 `verification-summary.md`、`review-fix-verification.md`、`real-http-e2e-report.json` |
| 角色审计 | `ebb4b09`；Goose v3.22.1 全量 59 迁移 + grant-community.sql + `privacy-role-audit.sql` | Goose 全量 up PASS（59 迁移）；grant PASS；audit 退出 0 PASS；无角色库 migration/privacy diagnostics PASS；证据 `verification-summary.md` |
| 离线评测（本地 mock，历史基线） | `57dbfaf`；固定合成资产 120 文档/150 查询/六类 | 工具执行 PASS：总体 nDCG@10 0.3333→0.4013，Recall@50 0.3333→0.4600，MRR@10 0.3333→0.3828，exact/identifier 精确不退化率 1.0，garbage 零结果率 1.0，ANN Recall@50 小语料 0.9999 / 100k 0.9517；mock 回归与既有 `offline-eval-report.json` 完全一致；证据 `offline-eval-report.json` |
| 真实模型离线评测（本地 Ollama bge-m3，1024 维，v2 不重叠资产） | `ebb4b09`；校准集 90 查询，留出集 60 查询（跨 split 重叠 0） | **PASS**：Dmax=0.45、RRF k=60、等权；留出集总体 nDCG@10 0.3333→0.4858、Recall@50 0.3333→0.6667、MRR@10 0.3333→0.4503；paraphrase/colloquial nDCG@10 0→0.4971/0.4174；exact/identifier 不退化率 1.0；乱码无关率 0；真实模型小语料 ANN Recall@50 0.999867；证据 `real-bge-m3-calibration-sweep.json`、`real-bge-m3-calibration.json`、`real-bge-m3-holdout.json`、`real-bge-m3-calibration-record.md`，旧 v1 归档 `search-eval-assets-v1/` |
| 真实 HTTP PostgreSQL 端到端与降级 | `57dbfaf`/`ebb4b09`；一次性 PG + 本地 Ollama + bge-m3 | **PASS**：3 worker 任务/3 向量写回/1024 维载荷正确，hybrid 语义命中 1 条，约 38ms；不可达端口 `embedding_error` 与超时 `embedding_timeout` 均 `lexical_fallback`；证据 `real-http-e2e-report.json` |
| 合成性能工具（100k/3 轮/1024 维/单并发） | `0f1797f`；本地 mock 稠密向量 + 持久化投影模拟 | 工具执行 PASS：字面 p95 6.91ms，缓存命中 p95 50.56ms，冷缓存 p95 53.20ms，ANN Recall@50 0.9517；仅工具口径，不代表真实 SQL；证据 `perf-100k-report.json` |
| 真实 PostgreSQL 100k 性能 | `0f1797f`；WSL2 PG16.16，真实 SearchPosts+Gate，3 轮 20 样本/轮 | **PASS（accepted=true）**：选择性命中 26.48–30.83ms（≤基线+30ms 且 ≤100ms）、同查询冷缓存 25.85–31.05ms（≤基线+250ms）；高命中/短词相对基线劣化 -38.3%/-24.2%（≤10%）；证据 `hybrid-perf-100k-report.json` |
| 本地故障注入与回滚演练 | `0f1797f`/`57dbfaf`；一次性 PG + httptest stub + 本地 mock/本地 Ollama | 7/7 本地 stub 子测试 PASS；真实 Ollama HTTP 端到端及 2 种失败降级 3/3 场景 PASS；证据 `drill-report.json`、`real-http-e2e-report.json`；外部托管供应商未使用、其故障演练不适用/未执行 |
| OpenAPI/契约 | `ebb4b09`；PyYAML 6.0.1 + openapi-spec-validator 0.9.0 | 全部 13 份 `*-api.yaml` 完整校验 PASS；`check-community-text-contract.py` PASS（29 操作） |
| 协作检查 | 提交前暂存区 | `python tools/check-collaboration.py --staged` PASS（策略检查） |
| Flutter/Dart | `ebb4b09`；WSL Flutter 3.47.5 / Dart 3.13.4 | `flutter analyze --no-pub` PASS；聚焦 `post_models_test.dart` + `post_search_test.dart` + `post_api_test.dart` **75 项 PASS**；完整套件此前 FAIL（同环境基线 `aa6411c` 同样失败，属既有存储/夹具环境问题）；证据 `review-fix-verification.md` |
| 本地 Ollama 安装/端点维度验证 | `57dbfaf`；WSL 非 root，Ollama 0.40.25，bge-m3:latest | **PASS**：PID 138514、127.0.0.1:11434、OpenAI `/v1/embeddings` 返回 1024 维；预热 p50 11.28ms/p95 25.17ms，冷加载约 43.9s；证据 `real-bge-m3-ollama-install.md`、`real-bge-m3-http-latency.json` |
| 外部托管供应商合规/外部供应商故障演练 | 未使用/未配置 | 不适用、未执行（未访问外部托管 API、未使用桌面 OpenCode Key） |
| 生产部署/合并/推送 | 未授权 | NOT_RUN |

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
- NFR-1/2/3/4/5/6/7/8：最终 SQL/Gate 可见性复核、仅可见已发布内容外发、日志与密钥脱敏、输入/向量校验、外部依赖失败降级、缓存/熔断/预算保护、OpenAPI/移动端模型/运行说明同步、Go 格式/构建/vet/单元/race/真实 PG 集成、可配置参数与回滚说明。真实模型验收使用本地 self-hosted Ollama（不向外部托管供应商外发数据），外部托管供应商未使用。

## 阻碍与下一步

- **本地 bge-m3 模型运行限制（非阻塞验收，需运维注意）**：首次冷加载约 43.9s，超过配置最大超时 5s 与默认 200ms；启用 hybrid 前需启动并预热 Ollama（或保持 keep-alive），空闲卸载后的首个查询会降级为字面结果并在后续请求恢复。本地 GPU 为 RTX 2060 SUPER；真实生产硬件与真实模型 100k 性能口径未验证（100k 性能仍按 mock 稠密向量验收，未按要求对 10 万合成语料逐条调用 Ollama）。
- **typo_pinyin 类别仍为 0**：属于阶段二查询理解/词典/拼音范围；阶段一离线目标（改写/口语化提升、精确/编号不退化、乱码无关、总体不下降）已由本地 bge-m3 校准+留出验收通过，已如实记录该差距。
- **外部托管 Embedding 供应商与外部供应商故障演练（不适用/未执行）**：用户 2026-12-24 决定改用本地 Ollama bge-m3；未配置/未访问外部托管 API、未使用桌面 OpenCode Key，外部供应商数据合规确认与外部供应商故障演练不适用于本次本地模型验收（若未来上线外部托管供应商需另行确认）。
- **完整 Flutter 套件（FAIL，环境/既有范围）**：当前分支 1244 passed / 4 skipped / 172 failed；同环境基线 `aa6411c` 1242 passed / 4 skipped / 173 failed，失败集中于 `Business storage unavailable` 与合成夹具超时；搜索相关 Dart 模型测试 31 项与 analyze 通过。需在具备完整存储/设备环境的主机复验完整套件。
- **运行时开关/多实例与快照刷新约束（已文档化，非阻塞）**：全局开关/灰度仅保存在进程内存，且进程 Embedding 客户端必须与 DB vector settings 一致；多实例需协调滚动/灰度更新；后台 sign+i8 快照刷新节流 5s，极端删除/发布后最多 5s 内可能出现短暂旧候选（最终元数据/可见性查询会过滤），显式 Refresh 强制刷新。
- **完整 Flutter 套件**：本轮未重跑完整套件；此前同环境基线与当前分支均因存储/夹具环境失败（见 `flutter-full-suite-comparison.md`），本轮 Dart 改动已通过 analyze + 聚焦 75 项。
- **生产部署/合并/推送**：按要求保持本地提交；PR、合并、部署、独立审查均未执行。
