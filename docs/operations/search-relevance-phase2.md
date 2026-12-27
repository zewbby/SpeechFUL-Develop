# 搜索相关度阶段二运行、配置与回退说明

适用于 [SEARCH-REDESIGN-02](../tasks/SEARCH-REDESIGN-02.md)（查询理解、校园词典、拼音/错字、查询路由、Cross-Encoder 重排、多样性/时效、灰度实验与反馈）。阶段二所有新增能力默认关闭，缺省行为与阶段一一致。

## 配置与默认值

`community.config.json` 的 `search` 字段在阶段一配置基础上新增（均为可选，省略即关闭）：

- `understandingEnabled`（默认 `false`）：查询理解（归一化/繁简/全半角、价格/年级/学期/成色/状态/时间/楼栋/课程代码/编号抽取、否定、意图、路由、建议）。关闭时不会运行结构化抽取/否定/路由/类型判定，即使启用重排或词典。
- `dictionaryEnabled`（默认 `false`）：校园词典匹配、双向别名补充召回、拼音/错字建议与补充召回；关闭时不会生成扩展、拼音/错字建议或补充召回。
- `rerankEnabled`（默认 `false`）、`rerankClient`（`local` 默认 / `http`）、`rerankEndpoint`、`rerankModel`、`rerankApiKeyFile`、`rerankTimeoutMs`（默认 `120`，校验上限 `500`，建议 ≤150）、`rerankTopN`（默认 `80`，校验 8–100）、`rerankScoreScale`（默认 `0.05`）。
  - `local` 是本地确定性 cross-encoder stub（`local-cross-encoder-stub-v1`，无网络调用，**仅 dev/test 环境允许**，非 dev/test 配置会在启动/运行时校验被拒绝）。它不是神经重排模型，验收报告中明确标注。
  - `http` 适配自部署/托管 rerank 服务，仅接受 HTTPS 或本机回环 HTTP；密钥从 `rerankApiKeyFile`（权限必须为 0600）或环境变量 `HNUHOLE_SEARCH_RERANK_API_KEY_FILE` 读取，不写入配置/日志/数据库。本轮验收未调用任何外部托管 API。
  - 重排治理：`rerankMaxInFlight`（默认 `8`）、`rerankGlobalQps`（默认 `50`）、`rerankAccountQps`（默认 `10`）、`rerankCostPerCall`（HTTP 默认 `0.0005`，本地 stub 默认 `0`）。缓存键包含模型、查询分析指纹、词典版本/摘要与候选内容；词典重载时清空缓存。超配额返回 `rerank_status=budget_rejected` 并回退重排前排序。
- `diversityEnabled`（默认 `false`）、`diversityTemplateCap`（默认 `2`）、`diversityAuthorCap`（默认 `3`，校验 1–50）、`templatePenalty`（默认 `0.65`）、`authorPenalty`（默认 `0.75`）、`closedStatusPenalty`（默认 `0.5`，仅在 `diversityEnabled=true` 时生效）。
- `freshnessEnabled`（默认 `false`）、`freshnessHalfLifeHours`（默认 `720`）、`channelFreshnessHours`（`{channelId: hours}`，仅配置频道衰减；未配置时使用默认半衰期）、`freshnessMinFactor`（默认 `0.35`）、`freshnessBucketSeconds`（默认 `3600`，稳定按桶起点计算并参与游标绑定，跨桶返回 `CURSOR_INVALID`）。
- 路由/扩展参数：`longQueryRunes`（默认 12）、`shortQueryRunes`（默认 2）、`maxExpansions`（默认 4，上限 16）、`expansionWeight`（默认 0.45）、`typoWeight`（默认 0.35）、`shortRouteDistanceFactor`（默认 0.7）、`garbageCoverageThreshold`（保留兼容配置字段；垃圾判定已改为显式噪声规则，不再以是否命中内置词典覆盖率判定）。
- 反馈/实验：`feedbackEnabled`（默认 `false`）、`feedbackRetentionDays`（默认 `30`）、`feedbackQueueCapacity`（默认 `512`）、`experimentEnabled`（默认 `false`）、`experimentName`（默认 `phase2`）、`experimentTreatmentPercent`、`experimentTreatmentAccountIds`。
- 护栏阈值：`rerankFailureRateAlert`（默认 0.2）、`zeroResultRateAlert`（默认 0.8）、`reSearchRateAlert`（默认 0.3）。

阶段二只在 `mode` 解析为 `hybrid` 且开关开启时生效；`mode=lexical`、`sort=latest`、`postId` 定向重查保持阶段一行为。实验为 `control` 的账号使用阶段一 hybrid 配置（不注入查询理解/重排/多样性/时效参数），绑定摘要不同，游标不会混用两套排序。启动时未配置实验（`experimentEnabled=false` 且无百分比/白名单）保持既有全量阶段二配置；管理员显式调用 `search-experiment enabled=false` 则进入 `rollback` 状态，所有账号按阶段一 hybrid/control 运行并使旧阶段二游标失效。

## 迁移与索引

- `services/api/migrations/0061_post_search_phase2.sql`：词典条目/版本、拼音字符表、别名/拼音索引投影（触发器同步；含 full pinyin 与 initials 拼接表达式各一 GIN trigram 索引、`alias_text`/`alias_key` 索引）、反馈事件表（`created_at`、`(event_type, created_at)` 时间窗口索引）、扩展审计动作。`0062_post_search_pinyin_seed.sql` 写入静态拼音字符表（pypinyin 0.56.0 + 评测词表）。
- 迁移回退策略：`0061`/`0062` 的 `goose Down` 故意 `RAISE EXCEPTION`，不允许通过 Goose ledger 回退并保留已写入的词典/反馈/别名状态；运行时回退使用配置开关/请求 `mode=lexical`/实验 `enabled=false`，schema 退役须走单独评审迁移。
- 拼音投影 SQL 与 Go 规则一致：`a-z0-9` 保留；已知汉字转拼音/首字母；未知汉字全拼回退原字符、首字母跳过；其他字符跳过。`title_pinyin/body_pinyin/tags_pinyin` 与 `title_initials/body_initials/tags_initials` 同时参与补充召回：查询 token 对 full 与 initials 做逐 token OR 匹配、token 之间保持 AND；SQL 候选筛选、最终 C Gate 复核与离线评测索引一致支持两套字段。
- 别名投影 `alias_text` 包含文档中出现的词典条目的标准词与全部别名；查询时标准词/别名展开均通过 `alias_key` hex trigram 预筛，实现双向别名召回；最终 C Gate 投影后按当前可见标题/正文/标签+当前分析再次验证。
- 回填 `c_posts.backfill_post_search_alias_documents(batch_size)`：仅在确认真实扫描到表尾时置 `ready=true`；遇到 `SKIP LOCKED` 冲突保持游标并返回 `-1`；`processed==batch_size` 时保持 `ready=false` 等待下一批确认尾部。首次启用、迁移或词典 upsert/publish 后 `post_search_alias_document_state.ready=false,last_post_id=0`，由 Worker tick 的 `RefreshSearchAliasDocuments` 分批推进；在 `ready=false` 时搜索主字面路仍工作，但隐藏使用旧别名/拼音投影（仅保留不经别名的内容补充分支）。
- 权限：最小权限模式见 `infra/postgres/grant-community.sql` 的 0061 段。SECURITY DEFINER 函数为 `sync_post_search_alias_document()`（触发器）、`backfill_post_search_alias_documents(integer)` 与 `reset_post_search_alias_document_state()`；runtime 仅对 backfill/reset 授予 EXECUTE，对 `post_search_pinyin(text,boolean)`、`refresh_post_search_alias_document(uuid)`、`sync_post_search_alias_document()` 无可执行权限。反馈表对 runtime 允许 `SELECT/INSERT/DELETE`（保留期清理）。`authlab/privacy-role-audit.sql` 与 schema SECURITY DEFINER 白名单已同步。

## 查询理解与词典维护

- 查询归一化仅用于理解与补充召回：原文保留为字面匹配权威（含标点/空格/繁体），不做静默改写；补充召回独立命中且低权重，最终 C Gate 投影会重新验证当前可见内容。
- 路由：编号/代码精确优先（关闭语义/重排）；引号短语优先；长自然语句语义+重排；短词/宽泛收紧阈值；仅**显式噪声**（无有效字符、控制/替换字符、符号占比过高、重复/周期/键盘串/占位词等）走垃圾字面回退。单字中文、未收录中文短词/课程名、纯 ASCII 英文词（如 `python`）正常走短词/标准路由，不因未命中内置词典而判为垃圾。
- 结构化抽取：`预算1000`、`价格1000手机`、`1000出` 等价格/预算语境不误判为编号；`2026考研` 等年份语境不判编号；价格区间需局部货币/价格线索，`3-4人拼单，预算50元` 不再把 `3-4` 当价格区间。状态文本采用最长非重叠扫描，避免“未售出”同时产出生“在售/已售”冲突标签。
- 意图/否定/错别字：规则+词典；错别字建议跳过已知结构化词（如“周末”不当成“期末”），并要求拼音距离约束；不依赖向量，不调用外部 LLM。
- 补充召回：遍历全部非意图词典匹配（受 maxTerms 预算限制）并保留词典展开；`RecallTerms` 不再因首个匹配是意图词或 `DictionaryMatches[0]` 而丢失内容词/后续匹配。已被语义路召回的候选不重复叠加补充词法分；语义候选充足（≥3）时仅拼音/错字查询或整词全覆盖词典查询（单内容词可带意图前缀，如 `高等数学`、`求购台灯`、`求购高数`；多内容词如 `高数 教材`）保留补充召回。对 `MultiContentFullDictionaryQuery` 不再使用可被单个词别名/字段重复抬高的 `matched/hits >= 3` 总命中阈值，而是要求每个非意图词典内容匹配组至少命中一个该组召回词（例如 `高数 教材` 必须同时覆盖“高数组”与“教材组”中的词/别名，目标文档 `高等数学 教材` + `教材` 标签可通过，仅含“高数”的弱候选被过滤）；离线 `phase2SupplementCandidates`、`FilterPhase2SupplementCandidates`、生产 SQL 组过滤与最终 C Gate 均采用该组覆盖语义。生产 SQL 组条件检查可见的 `title_norm/body_norm/tags_norm`，不读取 `alias_text`，避免单个词别名展开或别名子串（如 `高数教材` 含 `教材`）污染另一组，`alias_hits` 仅保留用于补充打分/排序；离线与生产保持一致。SQL 预筛对内容/别名/拼音三个 UNION 分支各自 `LIMIT 1200`（外层总 `LIMIT 1200`），避免高频词典别名（如“学习”）在 10 万语料上物化全表。
- 查询建议通过请求头 `X-Search-Suggestion: v1` 启用，返回 `FeedPage.suggestion`（"你是不是想找 X"）；该请求头只在搜索路由校验/生效，非搜索路由忽略；未带该头的旧客户端响应结构与阶段一完全一致；非法/重复头在搜索路由返回 400。建议文本在生成时按 100 rune 截断（超长词典词条以 `…` 结尾），确保满足闭集 `FeedPage` 校验而不会触发 503。
- 管理入口（ADMIN 角色，Bearer，写入审计）：
  - `POST /api/v1/moderation/search-dictionary`：`list`/`upsert`/`publish`/`candidates`。`upsert`/`publish` 写入版本、审计、重置别名投影 `ready=false` 并刷新运行时快照；`candidates` 返回进程内有界瞬态零结果/重搜候选（不落库/日志）。停用条目（`enabled:false`）可覆盖隐藏内置条目。
  - 词典版本参与游标绑定，变更后旧游标返回 `CURSOR_INVALID`。
  - 多实例：Worker tick 的 `refreshDictionaryIfChanged` 拉取新发布版本、清空重排缓存并重置/回填别名投影；发布后的词典立即对本实例查询理解生效。

## Cross-Encoder 重排与排序修正

- 在融合排序和最终裁剪前，对**完整融合候选池**加载轻量标题/正文/标签/作者元数据（仅重排输入正文截断 ≤800 字符）；内容查询失败或候选缺失时显式将 `rerank_status` 记为 `error`/`rerank_reason=content_error|content_missing`、标记降级 `phase2_ranking_fallback`，回退到融合顺序，不静默跳过多样性/状态修正。
- 重排仅作用于融合后前 `rerankTopN`（默认 80）条候选；输入为查询分析指纹+原始查询 + 标题/标签/正文片段。只改变 relevance，`sort=latest` 不经过。
- 硬超时默认 120ms（校验 ≤500ms）；超时/上游错误/无效响应/熔断/配额拒绝均回退到重排前顺序；指标 `rerankByStatus`（`ok/timeout/error/invalid/circuit_open/budget_rejected`）、`rerankFailureRate`、`rerankCost`、管理员 `search-debug` 可观测。
- 熔断半开单次探测；全局/账号 QPS 与最大并发由 `Budget` 限制，缓存命中不消耗外部配额；成功调用累计 `rerank_cost`（并计入总 `estimatedCost`）。
- 结果缓存：键包含模型、`QueryAnalysis` 指纹（词典版本/摘要、路由、意图、结构化标签、否定、扩展、拼音/建议）、候选内容；默认 3600s/2048 条，失败不缓存；词典重载清空缓存。
- 多样性：同模板/同作者重复（非精确命中）先降权，并按频道分组统计并对超过 `diversityTemplateCap`/`diversityAuthorCap` 的重复候选做上限裁剪（只裁剪同频道内非精确候选；跨频道不裁剪以保留频道多样性，精确命中豁免，核心结果保留）；`closedStatusPenalty` 对已售/已解决/已过期帖降权（查询显式要求该状态或否定时豁免）；`diversityEnabled=false` 时不执行模板/作者/状态降权。
- 时效：按频道半衰期指数衰减（下限 `freshnessMinFactor`）；同一时间桶内使用桶起点锚点，分数不随请求时刻漂移；时间桶参与游标绑定，跨桶翻页返回 `CURSOR_INVALID`。
- 游标快照：混合会话游标新增 `SearchRankBinding`，包含查询分析指纹、实际重排状态/是否生效及归一化重排分数摘要；翻页时若重排从成功变为超时/熔断/无效/配额拒绝或结果变化，返回 `CURSOR_INVALID`，不会静默换排序；缓存过期但上游返回相同结果时仍可继续。响应返回 `suggestion`、`X-Search-Mode`、分页/分组语义保持阶段一兼容。

## 实验、反馈与看板

- 实验管理：`POST /api/v1/moderation/search-experiment`，请求 `{"enabled":true,"treatmentPercent":50,"accountIds":[...],"name":"phase2"}`（ADMIN，审计 action `set_experiment`，进程内状态，多实例协调约束同 rollout）。按 `experimentName` + 账号稳定哈希分桶；白名单优先；`treatmentPercent=0` 即全 control；`enabled=false` 为**显式一键回退**：所有账号转 control/阶段一 hybrid，旧阶段二游标绑定失效（`CURSOR_INVALID`），管理员再次 `enabled=true`（可带新的百分比/白名单）恢复实验分配。
- 匿名反馈：
  - 搜索成功且 `feedbackEnabled=true` 时，仅入有界异步队列（容量 `feedbackQueueCapacity`，默认 512），后台 writer 写入 `c_posts.post_search_feedback_events`（`event_type='search'`，仅 SHA-256、长度、模式、路由、分组、重排状态、结果数、翻页/重搜标记、延迟）；搜索响应不等待写库。队列满/写失败/超时丢弃并增加 `feedbackDropped` 指标，不保存原始查询/正文/账号标识。
  - `POST /api/v1/post-search/feedback`（普通登录 Bearer）：`click|dwell|page`，仅当 `feedbackEnabled=true` 可用；关闭时返回 409 `SEARCH_FEEDBACK_DISABLED` 且不写任何行（OpenAPI 已声明）；启用时只保存归一化关键词 SHA-256 与有界元数据，不保存明文，并按账号当前实验配置写入 `experiment_group`，用于管理员看板的 control/treatment 分组点击率。
  - 重搜由进程内有界最近搜索状态检测（同账号同归一化查询 10 分钟内、非翻页），仅存内存，不落库。
  - 保留期：仅在 `feedbackEnabled=true` 时启动后台 writer/小时级清理，另提供 `PruneSearchFeedback(ctx, retentionDays)`（默认 30 天，删除超期行；`(event_type, created_at)` 索引支持窗口统计/清理）；关闭期间端点拒绝写入，不产生无清理盲区。
- 看板/护栏：`POST /api/v1/moderation/search-metrics` 返回 `metrics`（含重排/路由/实验/反馈计数与失败率、成本）、`alerts`、`feedback`、`experimentGroups`、`guardrails`（点击率、重搜率、零结果率、翻页继续率、重排失败率、降级率、`rerankCost`、`feedbackDropped`、`estimatedCost`）。告警包含 `rerank_failure_rate`、`zero_result_rate`、`re_search_rate`。
- CORS preflight：搜索管理端 `/api/v1/moderation/search-*` 由 `isSearchAdminPath` 先于 moderation 路由判定为 POST 允许，预检不再被 moderation 路由拦截；`X-Search-Suggestion` 仅搜索路由允许并校验。

## 评测与模型/词典治理

- 固定评测资产（既有阶段一 v2 原始数据未修改；manifest SHA-256 在加载时按 LF 规范化校验，并做生产归一化跨 split 重叠校验）：
  - `services/api/testdata/search-eval-phase2/`（version `search-eval-phase2-v2`，131 文档 / 144 查询，8 类：exact、identifier、paraphrase、colloquial、typo_pinyin、negation_attribute、garbage、diversity；calibration 86 / holdout 58；生成器修复 rune 切片并使用生产归一化校验）。重新生成命令：`go run ./cmd/search-eval-phase2-gen -out testdata/search-eval-phase2`。
  - `services/api/testdata/search-eval-combined-v1/`（冻结组合 holdout 资产，251 文档 / 117 查询；合并阶段一 v2 与 phase2-v2 留出查询，1 个重复同文本查询合并 qrels，避免跨资产校准/留出归一化冲突；由 `go run ./cmd/search-eval-combine -part1 testdata/search-eval -part2 testdata/search-eval-phase2 -out testdata/search-eval-combined-v1` 生成）。
  - `services/api/testdata/search-eval-initials-v1/`（version `search-eval-initials-v1`，131 文档 / 20 查询：calibration 10 / holdout 10，10 个主题 × 首字母/全拼成对查询；用于真实模型首字母召回回归）。
  - `services/api/testdata/search-understanding/`（version `search-understanding-v1`，150 条冻结标注：90 calibration / 60 holdout，规则校准/留出验收）；`services/api/testdata/search-understanding-independent/`（version `search-understanding-independent-v1`，50 条独立人工标注：25 calibration / 25 holdout，用于去同源自查）。
- 复跑命令（WSL，在 `services/api` 下）：
  ```sh
  go run ./cmd/search-understanding-eval -out ../evidence/understanding-report.json
  go run ./cmd/search-understanding-eval -assets=testdata/search-understanding-independent -out ../evidence/understanding-independent-report.json
  go run ./cmd/search-eval-phase2 -split=calibration -embedding-client=http \
    -embedding-endpoint=http://127.0.0.1:11434/v1 -embedding-model=bge-m3 \
    -embedding-dimension=1024 -embedding-timeout-ms=5000 -embedding-max-batch=16 \
    -max-cosine-distance=0.45 -skip-ann=false -ann-docs=0 -out cal.json
  go run ./cmd/search-eval-phase2 -split=holdout -embedding-client=http ... -out holdout.json
  go run ./cmd/search-eval-phase2 -assets=testdata/search-eval -split=holdout ... -out v2.json
  go run ./cmd/search-eval-phase2 -assets=testdata/search-eval-combined-v1 -split=holdout ... -out combined.json
  go run ./cmd/search-eval-phase2 -assets=testdata/search-eval-initials-v1 -split=holdout ... -out initials.json
  ```
  任何模型、词典、阈值、路由或重排参数变更都必须重新跑校准/留出并留存报告；未在留出集达标不得上线。
- 本轮选型：本地 Ollama `bge-m3`（1024 维，`maxCosineDistance=0.45`、RRF k=60、等权沿用阶段一）；阶段二新增 `rerankScoreScale=0.05`、`diversityTemplateCap=2`、`diversityAuthorCap=2`（配置默认值见前文）。重排验收仅使用本地确定性 stub 与本地 HTTP 适配器测试，真实神经重排模型未配置/未验证（外部 API 未调用，按约束如实标注）。

## 回退与故障演练

1. 全局关闭阶段二：移除/关闭 `understandingEnabled/dictionaryEnabled/rerankEnabled/diversityEnabled/freshnessEnabled/feedbackEnabled`（或实验 `enabled=false`）。新搜索回到阶段一 hybrid/lexical 行为；实验分桶变化/绑定摘要变化会使旧游标返回 `CURSOR_INVALID`，要求刷新第一页。
2. 请求级回退：`{"mode":"lexical"}` 直接走纯字面阶段一路径，不调用 Embedding/重排/补充召回。
3. 重排故障：超时/HTTP 错误/无效 JSON/索引越界/熔断/配额拒绝自动回退到重排前排序并继续返回 HTTP 200；指标/日志/调试视图记录状态；熔断半开探测成功后恢复；翻页中途状态/结果变化返回 `CURSOR_INVALID`。
4. 词典故障/回退：upsert/publish 失败不提交版本；重置投影失败可由 Worker/显式 `RefreshSearchAliasDocuments` 重试；停用条目后从运行时构建隐藏；投影未 ready 时不会使用旧别名/拼音索引做隐藏召回。
5. 反馈表/写失败：异步队列写失败/超时/队满只增加 `feedbackDropped`，不影响搜索响应；保留期清理失败只记结构化警告。
6. 反馈关闭回退：`feedbackEnabled=false` 时显式反馈端点拒绝 409 且搜索事件不入队；重开需重新加载服务配置（进程内配置）。
7. CI 覆盖：`.github/workflows/feed-backend.yml` 增加阶段二 PostgreSQL 步骤（`TestPhase2*|TestHybrid*|TestPostSchema*|TestModerationLifecycle...`，含 runtime 权限/首字母/实验回退/反馈门禁/点击分组）；`.github/workflows/post-search-performance.yml` 增加 `search-phase2-100k` job（`TestHybridSearchPerformancePostgres`，保留 raw samples artifact）。Flutter analyze/test 由既有 `feed-ui.yml` 覆盖。真实 Ollama 离线评测因 CI 无本地模型仍由最终 head 本地复跑并留证。
8. 已执行演练与证据：本地 PG + httptest 慢/500/无效重排演练（超时、熔断半开探测/打开后不再调用上游、回退、指标可观测）；本地 PG 翻页中途超时/熔断/缓存过期/跨时间桶 `CURSOR_INVALID`；本地 PG 完整候选元数据下 >topN 模板上限/状态降权/核心保留；本地 PG 反馈表锁表时搜索不被阻塞、释放后异步写入；词典发布重置/回填锁冲突/partial batch/别名双向召回；SQL/Go 拼音一致性；首字母 `sstd`/全拼召回；实验 50% 分桶/点击分组/回滚/恢复；反馈关闭拒绝；详见 `docs/tasks/evidence/SEARCH-REDESIGN-02/verification-summary.md`。

## 已知限制

- 本地重排 stub 仅验证管线与规则特征，不代表神经交叉编码器效果；外部托管重排/LLM 未授权、未使用。
- 未配置 SQL 侧全文检索以外的独立搜索引擎；语料规模口径仍按阶段一固定 10 万合成数据集评估（性能报告为 mock 稠密向量 + 本地 stub，非真实神经模型/生产硬件性能）。
- Flutter 模型新增了可选 `PostsPage.suggestion` 解析；PR #58 在 head `af13c4d` 的 18 个 CI workflow（含 Flutter analyze/test）已通过；本轮本地环境缺少 Flutter SDK 且无 Dart 代码改动，本地未复跑（如实记录为 NOT_RUN）。
- 多实例运行时开关/实验为进程内状态，需沿用阶段一的逐实例协调/滚动更新约束；词典投影刷新依赖 Worker tick 或显式运维调用。
- 词典管理为单步 upsert/publish 版本模型，不提供草稿-审核-发布多阶段工作流；历史版本以 `post_search_dictionary_versions` 与审计记录追溯。
- 独立理解标注集显示规则对个别自然口语表达（如“只收/只想要”、泛称“宿舍”作为结构化楼栋）仍未覆盖，保留如实指标而不为 100% 自证回改标注。
