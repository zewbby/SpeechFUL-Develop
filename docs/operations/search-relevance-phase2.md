# 搜索相关度阶段二运行、配置与回退说明

适用于 [SEARCH-REDESIGN-02](../tasks/SEARCH-REDESIGN-02.md)（查询理解、校园词典、拼音/错字、查询路由、Cross-Encoder 重排、多样性/时效、灰度实验与反馈）。阶段二所有新增能力默认关闭，缺省行为与阶段一一致。

## 配置与默认值

`community.config.json` 的 `search` 字段在阶段一配置基础上新增（均为可选，省略即关闭）：

- `understandingEnabled`（默认 `false`）：查询理解（归一化/繁简/全半角、价格/年级/学期/成色/状态/时间/楼栋/课程代码/编号抽取、否定、意图、路由、建议）。
- `dictionaryEnabled`（默认 `false`）：校园词典扩展、拼音/错字建议与补充召回。
- `rerankEnabled`（默认 `false`）、`rerankClient`（`local` 默认 / `http`）、`rerankEndpoint`、`rerankModel`、`rerankApiKeyFile`、`rerankTimeoutMs`（默认 `120`，校验上限 `500`，建议 ≤150）、`rerankTopN`（默认 `80`，校验 8–100）、`rerankScoreScale`（默认 `0.05`，校准集选定）。
  - `local` 是本地确定性 cross-encoder stub（`local-cross-encoder-stub-v1`，无网络调用，**仅 dev/test 环境允许**，非 dev/test 配置会在启动/运行时校验被拒绝）。它不是神经重排模型，验收报告中明确标注。
  - `http` 适配自部署/托管 rerank 服务，仅接受 HTTPS 或本机回环 HTTP；密钥从 `rerankApiKeyFile`（权限必须为 0600）或环境变量 `HNUHOLE_SEARCH_RERANK_API_KEY_FILE` 读取，不写入配置/日志/数据库。当前验收未调用任何外部托管 API。
- `diversityEnabled`（默认 `false`）、`diversityTemplateCap`（默认 `2`）、`diversityAuthorCap`（默认 `3`，校验 1–50）、`templatePenalty`（默认 `0.65`）、`authorPenalty`（默认 `0.75`）、`closedStatusPenalty`（默认 `0.5`）。
- `freshnessEnabled`（默认 `false`）、`freshnessHalfLifeHours`（默认 `720`）、`channelFreshnessHours`（`{channelId: hours}`，仅配置频道衰减；未配置时使用默认半衰期）、`freshnessMinFactor`（默认 `0.35`）、`freshnessBucketSeconds`（默认 `3600`，参与游标绑定，跨桶返回 `CURSOR_INVALID`）。
- 路由/扩展参数：`longQueryRunes`（默认 12）、`shortQueryRunes`（默认 2）、`maxExpansions`（默认 4，上限 16）、`expansionWeight`（默认 0.45）、`typoWeight`（默认 0.35）、`shortRouteDistanceFactor`（默认 0.7）、`garbageCoverageThreshold`（默认 0.15）。
- 反馈/实验：`feedbackEnabled`（默认 `false`）、`experimentEnabled`（默认 `false`）、`experimentName`（默认 `phase2`）、`experimentTreatmentPercent`、`experimentTreatmentAccountIds`。
- 护栏阈值：`rerankFailureRateAlert`（默认 0.2）、`zeroResultRateAlert`（默认 0.8）、`reSearchRateAlert`（默认 0.3）。

阶段二只在 `mode` 解析为 `hybrid` 且开关开启时生效；`mode=lexical`、`sort=latest`、`postId` 定向重查保持阶段一行为。实验为 `control` 的账号使用阶段一 hybrid 配置（不注入查询理解/重排/多样性/时效参数），绑定摘要不同，游标不会混用两套排序。

## 迁移与索引

- `services/api/migrations/0061_post_search_phase2.sql`：词典条目/版本、拼音字符表、别名与拼音索引投影（触发器同步）、反馈事件表、扩展审计动作、补充召回/重排所需 GIN trigram 索引（`post_search_documents` 标题/正文/标签文本，`post_search_alias_documents` 拼音/别名）。`0062_post_search_pinyin_seed.sql` 写入静态拼音字符表（来自 pypinyin 0.56.0，GB2312 一级字及评测词表）。
- 首次启用或词典发布后，如存在历史帖子，运行（或由运维/回填流程执行，直至返回 0 且 `post_search_alias_document_state.ready=true`）：
  ```sql
  SELECT c_posts.backfill_post_search_alias_documents(1000);
  ```
  新发布/编辑/删除由触发器在同事务内维护 `post_search_alias_documents`；隐藏/删除立即移除。
- 权限：最小权限模式见 `infra/postgres/grant-community.sql` 的 0061 段。仅 `c_posts.sync_post_search_alias_document()` 为 SECURITY DEFINER 触发器函数；回填/刷新/拼音函数不对 runtime 授予 EXECUTE（由触发器/所有者调用）。`authlab/privacy-role-audit.sql` 已复核。补充召回复用 `post_search_documents.search_key` 既有 hex trigram 索引做候选预筛（只对少量候选计算命中次数），拼音/别名补充召回使用 `post_search_alias_documents` 的拼音/别名字段与 GIN trigram 索引。

## 查询理解与词典维护

- 查询归一化仅用于理解与补充召回：原文保留为字面匹配权威（含标点/空格/繁体），不做静默改写；补充召回独立命中且低权重，最终 C Gate 投影会重新验证当前可见内容。
- 否定、属性/多约束、意图使用规则 + 校园内置词典；不调用外部 LLM。未批准不使用可选小模型/LLM 路径。
- 查询建议通过请求头 `X-Search-Suggestion: v1` 启用，返回 `FeedPage.suggestion`（"你是不是想找 X"）；未带该头的旧客户端响应结构与阶段一完全一致；非法/重复头返回 400。
- 管理入口（ADMIN 角色，Bearer，写入审计）：
  - `POST /api/v1/moderation/search-dictionary`：`{"action":"list"}` 查看维护条目与生效版本；`{"action":"upsert","entryId":"...","standard":"...","aliases":[...],"pinyin":[...],"initials":[...],"courseCode":"...","category":"...","enabled":true}` 写入条目并生成版本；`{"action":"publish","description":"..."}` 记录发布版本并刷新运行时快照；`{"action":"candidates"}` 查看进程内有界内存中零结果/重搜查询瞬态聚合的候选词条（不写普通日志/数据库，仅 ADMIN 审计可见；人工确认后通过 upsert+publish 发布）。停用条目（`enabled:false`）可覆盖隐藏内置条目。
  - 词典版本表 `c_posts.post_search_dictionary_versions` 记录每次 upsert/publish；运行时字典版本参与游标绑定，变更后旧游标返回 `CURSOR_INVALID`（需刷新第一页）。
  - 多实例：其他实例通过 Worker tick 的 `refreshDictionaryIfChanged` 获取新发布版本（或重启/重新加载）；发布后的词典立即对本实例生效。

## Cross-Encoder 重排与排序修正

- 仅对融合后前 `rerankTopN`（默认 80）条候选重排；输入为原始查询分析结果 + 标题/标签/正文片段（≤800 字符，HTTP 适配器截断 400 字符）。只改变 relevance 排序，`sort=latest` 不经过。
- 硬超时默认 120ms（校验 ≤500ms）；超时/上游错误/无效响应/熔断打开均回退到重排前顺序；`X-Search-Mode` 仍为 `hybrid`，降级状态在 `post_search` 日志 `rerank_status/rerank_reason/rerank_ms`、指标 `rerankByStatus/rerankFailureRate`、管理员 `search-debug` 的 `rerankStatus/rerankUsed` 中可观测。
- 熔断：连续失败阈值/窗口/失败率/最小样本/打开时长沿用阶段一熔断配置；半开单次探测。
- 结果缓存：按模型+查询+候选内容哈希缓存成功结果（默认 3600s/2048 条），失败不缓存。
- 多样性：同模板/同作者重复（非精确命中）先降权，并按频道分组统计并对超过 `diversityTemplateCap`/`diversityAuthorCap` 的重复候选做上限裁剪（只裁剪同频道内非精确候选；跨频道不裁剪以保留频道多样性，精确命中豁免，核心结果保留）；`closedStatusPenalty` 对已售/已解决/已过期帖降权（查询显式要求该状态或否定时豁免）。
- 时效：按频道半衰期指数衰减（下限 `freshnessMinFactor`）；时间桶参与游标绑定以保证翻页一致。

## 实验、反馈与看板

- 实验管理：`POST /api/v1/moderation/search-experiment`，请求 `{"enabled":true,"treatmentPercent":50,"accountIds":[...],"name":"phase2"}`（ADMIN，审计 action `set_experiment`，进程内状态，多实例协调约束同 rollout）。按 `experimentName` + 账号稳定哈希分桶；白名单优先；`treatmentPercent=0` 即全 control；`enabled=false` 立即退出实验。
- 匿名反馈：
  - 搜索成功且 `feedbackEnabled=true` 时写入 `c_posts.post_search_feedback_events`：`event_type='search'`，仅保存 `query_sha256`、查询长度、模式、路由、实验分组、重排状态、结果数、是否翻页、是否重搜、延迟；不保存原始查询词、正文或账号标识。
  - `POST /api/v1/post-search/feedback`（普通登录 Bearer）：`{"event":"click|dwell|page","keyword":"...","mode":"hybrid|lexical","postId":"...","position":0,"dwellMs":1200}`；后端只保存归一化关键词 SHA-256 与有界元数据，不保存明文。
  - 重搜由进程内有界最近搜索状态检测（同账号同归一化查询 10 分钟内、非翻页），仅存内存，不落库。
- 看板/护栏：`POST /api/v1/moderation/search-metrics` 返回 `metrics`（含重排/路由/实验/反馈计数与失败率）、`alerts`、`feedback`（搜索/点击/停留/翻页/零结果/重搜率）、`experimentGroups` 与 `guardrails`（点击率、重搜率、零结果率、翻页继续率、重排失败率、降级率）。告警新增 `rerank_failure_rate`、`zero_result_rate`、`re_search_rate`。

## 评测与模型/词典治理

- 固定评测资产（不修改既有 v2 阶段一资产）：
  - `services/api/testdata/search-eval-phase2/`（version `search-eval-phase2-v1`，131 文档 / 144 查询，7 类：exact、identifier、paraphrase、colloquial、typo_pinyin、negation_attribute、garbage、diversity；calibration 86 / holdout 58，归一化查询文本互不重叠）；生成器 `cmd/search-eval-phase2-gen`。
  - `services/api/testdata/search-understanding/`（version `search-understanding-v1`，150 条冻结标注：90 calibration / 60 holdout，抽取标签 F1、否定 precision/recall、意图准确率）；`cmd/search-understanding-eval`。
- 复跑命令（WSL，在 `services/api` 下）：
  ```sh
  go run ./cmd/search-understanding-eval -out ../evidence/understanding-report.json
  go run ./cmd/search-eval-phase2 -split=calibration -embedding-client=http \
    -embedding-endpoint=http://127.0.0.1:11434/v1 -embedding-model=bge-m3 \
    -embedding-dimension=1024 -max-cosine-distance=0.45 -ann-docs=0 -out cal.json
  go run ./cmd/search-eval-phase2 -split=holdout -embedding-client=http \
    -embedding-endpoint=http://127.0.0.1:11434/v1 -embedding-model=bge-m3 \
    -embedding-dimension=1024 -max-cosine-distance=0.45 -ann-docs=0 -out holdout.json
  ```
  任何模型、词典、阈值、路由或重排参数变更都必须重新跑校准/留出并留存报告；未在留出集达标不得上线。
- 本轮选型：本地 Ollama `bge-m3`（1024 维，`maxCosineDistance=0.45`、RRF k=60、等权沿用阶段一）；阶段二新增 `rerankScoreScale=0.05`、`diversityTemplateCap=2`、`diversityAuthorCap=2`（配置默认值见前文）、`garbageCoverageThreshold=0.15`。重排验收仅使用本地确定性 stub 与本地 HTTP 适配器测试，真实神经重排模型未配置/未验证（外部 API 未调用，按约束如实标注）。

## 回退与故障演练

1. 全局关闭阶段二：移除/关闭 `understandingEnabled/dictionaryEnabled/rerankEnabled/diversityEnabled/freshnessEnabled/feedbackEnabled`（或实验 `enabled=false`）。新搜索回到阶段一 hybrid/lexical 行为；实验分桶变化/绑定摘要变化会使旧游标返回 `CURSOR_INVALID`，要求刷新第一页。
2. 请求级回退：`{"mode":"lexical"}` 直接走纯字面阶段一路径，不调用 Embedding/重排/补充召回。
3. 重排故障：超时/HTTP 错误/无效 JSON/索引越界/熔断打开自动回退到重排前排序并继续返回 HTTP 200；指标/日志/调试视图记录状态；熔断半开探测成功后恢复。
4. 词典故障/回退：upsert/publish 失败不改运行时快照；可用 `list` 查看版本并重新发布/停用条目；停用某条目后自动从运行时构建中隐藏（需刷新/Worker tick）。
5. 反馈表/写失败：搜索不因反馈写入失败而失败（异步语义，记录错误忽略并保持响应）。
6. 已执行演练与证据：本地 PG + httptest 慢/500 重排演练（超时、熔断打开后不再调用上游、结果回退、指标可观测）；本地 PG 管理/实验/反馈/词典/否定/多样性端到端；详见 `docs/tasks/evidence/SEARCH-REDESIGN-02/verification-summary.md` 与 `phase2-integration.log`。

## 已知限制

- 本地重排 stub 仅验证管线与规则特征，不代表神经交叉编码器效果；外部托管重排/LLM 未授权、未使用。
- 未配置 SQL 侧全文检索以外的独立搜索引擎；语料规模口径仍按阶段一固定 10 万合成数据集评估。
- Flutter 模型新增了可选 `PostsPage.suggestion` 解析，但当前环境缺少 Flutter SDK，未运行 `flutter analyze/test`（如实记录为 BLOCKED/NOT_RUN）。
- 多实例运行时开关/实验为进程内状态，需沿用阶段一的逐实例协调/滚动更新约束。
- 词典管理为单步 upsert/publish 版本模型，不提供草稿-审核-发布多阶段工作流；历史版本以 `post_search_dictionary_versions` 与审计记录追溯。
