# SEARCH-REDESIGN-02 — 搜索相关度阶段二：查询理解、校园词典、Cross-Encoder 重排与实验反馈

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-understanding-rerank`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop-phase2`；基线 `origin/main` @ `0c0f4c7`（阶段一 PR #57 合并提交）；PR #58 已由主 Session 推送到本分支并在 head `af13c4d` 完成 pr-review（18 个 CI workflow 绿，含 Flutter analyze/test）；历史本地提交：`5987991`、`21a68b8`、`738e2d8`、`735b62c`、`7a51e52`、`5c6be6f`（文档收尾 `6763901`）；主 Session 提交：`f9dcb64`、`af13c4d`；2026-12-27 主 Session 复核 `5c6be6f` 后再次返工（P2-1 多内容词召回组覆盖阻塞点），本轮实现与证据提交：`1972f90`（随后文档收尾提交仅同步提交 SHA），**本轮及历史轮次均仅本地提交，不 push、不建/更新 PR、不合并、不部署**。
- 授权依据与边界：用户 2026-12-25 阶段二指令 + 2026-12-26 两轮 pr-review 返工指令 + 2026-12-27 主 Session 复核阻塞点返工指令；只做阶段二，不混入阶段三/四（评论/OCR/结构化筛选分面/用户搜索/百万级/多模态/全局个性化）；本地提交允许，不 push/PR/合并/部署；保留已有工作；不提交凭据/模型权重/Ollama 二进制/日志/缓存；外部托管模型/API 未授权、未调用；重排仅本地确定性 stub + 本地 `httptest` HTTP 适配器；阶段一 `search-eval-v2` 资产原始内容未修改；新增资产独立冻结、校准/留出归一化文本不重叠；模型/词典/阈值变更重跑评测。
- 更新日期：2026-12-27
- 状态：阶段二实现 + pr-review 复核返工完成；本轮最终验证：Go build/vet/单测/相关竞态、OpenAPI/契约、真实 bge-m3 校准/留出/v2/合并/首字母/独立标注报告、真实 PG 隔离回归（63 顶层 PASS/0 FAIL/3 预期 SKIP）、Goose 62 + Down 拒绝 + grant/角色审计（AUDIT_OK/RUNTIME_OK）、100k 性能 `accepted/phase2Accepted/latestAccepted=true`（见验证摘要 §4）；Flutter analyze/test 已在 PR #58 CI（head af13c4d）通过，本地无 SDK 未复跑；真实线上 A/B/影子流量 NOT_RUN；真实神经/外部重排 NOT_RUN；未合并/未发布。

## 目标与范围

阶段二在阶段一混合检索底座上交付：
1. 查询归一化与结构化抽取（价格/预算、年级、学期、成色、状态、时间、楼栋/宿舍、课程代码、编号），抽取失败回退原文；修正价格/年份/编号/状态边界。
2. 版本化校园词典（标准词—别名—拼音—首字母—课程代码—分类），最长匹配有界扩展；`post_search_alias_documents` 别名/拼音投影与 `alias_key` 双向召回；维护入口/版本/审计/零结果重搜瞬态候选；词典发布重置投影并由 Worker/显式回填。
3. 意图/否定规则（求购/出售/拼车/失物招领/组队/求助/讨论等；不要/非/除…外等），否定项不参与正向特征，不依赖 Embedding。
4. 拼音/错别字：标题/正文/标签 full pinyin + initials 索引与查询路由（token 间 AND、full/initials 均支持）；低权重补充召回；opt-in `X-Search-Suggestion` 建议（100 rune 有界、不静默替换）；错别字误纠防护。
5. 查询路由：编号/代码精确优先；引号短语；长自然语义+重排；短词收紧；仅显式噪声走垃圾字面回退；单字/OOV 中文/ASCII 英文词不误判垃圾。
6. Cross-Encoder 重排：完整候选池元数据加载、topN 80、本地 stub/HTTP 适配器（HTTPS/回环、密钥 0600）、超时 120ms、超时/错误/无效/熔断/配额回退；最大并发/全局账号 QPS/成本/半开探测；缓存键含词典版本/摘要+QueryAnalysis 指纹。
7. 多样性与时效：完整候选池模板/作者上限按频道裁剪、已售/已解决/过期降权（随 diversityEnabled 门控）、精确豁免；频道新鲜度桶起点锚点；不引入全局个性化。
8. 游标快照：`SearchRankBinding` 绑定查询分析/重排状态与归一化分数；超时/熔断/结果变化/跨时间桶翻页 `CURSOR_INVALID`；一致结果缓存过期可继续。
9. 在线实验与反馈：匿名事件 SHA-256；有界异步 writer 队列/丢弃指标/保留期清理；显式反馈端点受 `feedbackEnabled` 门控（关闭 409 `SEARCH_FEEDBACK_DISABLED`）、写入账号当前 `experiment_group`；实验 `enabled=false` 一键回退阶段一/control、旧游标失效、重开恢复；看板/护栏/成本。
10. 治理与评测：冻结资产 manifest SHA 校验/跨 split 归一化重叠；phase2-v2（修复 rune 切片）、combined-v1（117 唯一 holdout）、initials-v1（20 查询）与独立理解标注 50 条；本地 Ollama bge-m3 校准/留出/回归/合并/首字母报告；重排 stub 限制如实标注；CI 接入阶段二 PG 与 100k 性能。

不包含：阶段三评论/OCR/结构化筛选分面/用户搜索/双索引模型切换；阶段四百万级独立引擎/多模态/个性化；真实外部模型 API 与密钥。

## 接口与依赖

- 请求/响应兼容：`POST /api/v1/post-search` 原字段/语义/`FeedPage`/游标/`sort=latest`/分类分组/历史/`mode`/`X-Search-Mode`/`X-Search-Explanation` 保持；`X-Search-Suggestion: v1` 仅搜索路由校验并启用 `FeedPage.suggestion`。
- 新增端点：`POST /api/v1/post-search/feedback`（`feedbackEnabled=false` 时 409 `SEARCH_FEEDBACK_DISABLED`；OpenAPI 已声明）；`POST /api/v1/moderation/search-dictionary`；`POST /api/v1/moderation/search-experiment`（`enabled=false` 显式回退 control/阶段一）；`search-debug`/`search-metrics` 扩展。搜索管理端 CORS preflight 在 moderation 路由前放行。
- 迁移：`0061_post_search_phase2.sql`（词典/版本/拼音字符表/别名拼音投影 full+initials 双 GIN trigram 索引与 `alias_key`/反馈窗口索引/审计动作/触发器/回填/重置/拼音函数/最小权限；`Down` 抛异常不可回滚）、`0062_post_search_pinyin_seed.sql`（3756 条静态拼音；`Down` 抛异常），共 62 迁移。SECURITY DEFINER 函数：`sync_post_search_alias_document()`、`backfill_post_search_alias_documents(integer)`、`reset_post_search_alias_document_state()`；runtime 仅被授予 backfill/reset EXECUTE，`post_search_pinyin`/`refresh_post_search_alias_document` 仍无 EXECUTE。
- 核心代码：
  - `services/api/internal/searchrelevance/`：`pinyin.go`、`pinyin_data.generated.go`、`dictionary.go`、`understanding.go`、`understanding_eval.go`、`rerank.go`、`ranking.go`、`eval_phase2.go`、`eval.go`、`config.go`、`fusion.go`、`metrics.go`、测试。
  - `services/api/internal/authprivacy/community_post_search_phase2.go` 与 `community_post_search.go`/`_hybrid.go`/`_engine.go`/`_vectors.go`；`posts/cursor.go`。
  - HTTP：`post_search_endpoints.go`、`posts_endpoints.go`、`search_admin_endpoints.go`、`endpoints.go`、`posts/search.go`、`posts/model.go`；对应测试。
  - 工具：`cmd/search-eval-phase2-gen`、`cmd/search-eval-phase2`、`cmd/search-eval-combine`、`cmd/search-understanding-eval`。
  - OpenAPI：`packages/openapi/post-api.yaml`、`moderation-api.yaml`（feedback 409/描述、experiment 回退描述）；契约操作数 30。
  - 移动端：`apps/mobile/lib/src/posts/post_models.dart` 可选 `suggestion`（PR #58 CI Flutter analyze/test 通过）。
  - CI：`.github/workflows/feed-backend.yml` 增阶段二 PG 步骤；`.github/workflows/post-search-performance.yml` 增 `search-phase2-100k` job。
- 文档/证据：`docs/operations/search-relevance-phase2.md`、`docs/tasks/evidence/SEARCH-REDESIGN-02/`。

## 第一轮复核返工（已提交并被 PR #58 CI 覆盖）

- P1-1 垃圾路由显式噪声规则；P1-2 完整候选池元数据与缺内容显式回退；P1-3 新鲜度桶锚点 + `SearchRankBinding`；P1-4 别名 `alias_key` 双向召回；P1-5 rune 安全生成器/资产哈希 loader/combined 资产/独立理解标注/错别字误纠与过滤调优使 paraphrase/colloquial 恢复、v2 allPass；P2-6..P2-11；P3 边界均已修复并通过首轮本地回归。
- 首轮最终关键指标（本轮已复跑保持）：phase2-v2 holdout 0.668→0.850（+27.2%）、v2 holdout 0.486→0.570（+17.3%）allPass、combined 117 holdout 0.530→0.654（+23.3%）、理解主 holdout 1.0/1.0/1.0/1.0、独立 0.976/1.0/1.0/0.960。

## 第二轮 pr-review 返工（PR #58 head af13c4d）

| 项 | 修复内容 | 测试/证据 | 结果 |
| --- | --- | --- | --- |
| P2-2 首字母字段未参与 SQL 召回 | `0061` 新增 `post_search_alias_documents_initials_trgm_idx`（`title_initials||' '||body_initials||' '||tags_initials` GIN trigram）；`community_post_search_phase2.go` 候选 SQL / 打分 / 过滤 / 最终 C Gate 校验均对 full pinyin 与 initials 逐 token OR 匹配、token 间 AND；`eval_phase2.go` 索引同步 title/body/tags full+initials 并支持首字母补充；新增冻结 `search-eval-initials-v1` 资产与真实 bge-m3 报告 | 单测 `TestPhase2Round3OfflinePinyinInitialsRecall` / 资产 loader；PG `TestPhase2Round3PinyinInitialsRecallAndIndexPostgres`（`sstd` 与 `sushe taideng` 均命中“宿舍台灯”，无 U+FFFD，索引存在）；initials 真实报告 calibration/holdout `allPass=true`、Top-10 hit=1.0、Recall=1.0 | **PASS** |
| P2-3 experiment enabled=false 语义相反 | `searchServices` 增 `experimentRollback`；管理员 `SetSearchExperimentAudited(enabled=false)` 显式置 rollback，`experimentAssignment` 返回 control/phase1，`configForAccount` 剥离阶段二配置；启动未配置实验仍保持原全量阶段二；重新 `enabled=true` 清除 rollback 恢复分配 | 单/HTTP `TestSearchExperimentDisableHTTPForwarding`；PG `TestPhase2Round3ExperimentRollbackAndGroupedClicksPostgres`：50% 分桶找到 treatment/control 账号、treatment 建议存在/control 无、回滚后两者均无建议、Debug 无 route/rerank、metrics control 增加、旧 treatment 游标 `CURSOR_INVALID`、重开 50% 恢复 | **PASS** |
| P2-4 显式反馈端点未受 feedbackEnabled 约束 | `RecordSearchFeedback` 入口检查 `feedbackEnabled`，关闭返回 `PostError{SEARCH_FEEDBACK_DISABLED,409}` 不进入 DB；`posts_endpoints.go` 映射 409；OpenAPI/运行说明更新；关闭时不启动 writer/清理故无盲区 | HTTP `TestSearchFeedbackDisabledHTTPErrorAndBoundSuggestion` 409；PG `TestPhase2Round3FeedbackDisabledGatePostgres` 关闭拒绝且行数 0；首轮锁表异步测试仍 PASS（开启时搜索不被锁阻塞） | **PASS** |
| P2-1 多词典/意图词开头丢失 RecallTerms 与多内容词组覆盖 | `buildRecallTerms` 遍历全部非意图匹配（受 maxTerms 限制）并保留词典展开；`FilterPhase2SupplementCandidates` 的 full-dictionary 判断改为多匹配全覆盖（含意图前缀与多内容词）；新增 `ContentRecallGroups`/`ContentRecallGroupsCovered`，对 `MultiContentFullDictionaryQuery`（如 `高数 教材`、`求购 高数 教材`）要求每个非意图词典内容匹配组至少命中一个该组召回词，移除可被单组别名/字段重复抬高的 `matched/hits >= 3` 阈值；离线 `phase2SupplementCandidates`/`FilterPhase2SupplementCandidates`、生产 SQL 组过滤与最终 C Gate 使用等价组覆盖语义，生产 SQL 组条件只检查可见 `title_norm/body_norm/tags_norm`、不读取 `alias_text`（避免别名展开或子串污染），`alias_hits` 不参与门禁；SQL 补充召回预筛对内容/别名/拼音三个 UNION 分支各自 `LIMIT 1200`（外层 1200），防止高频别名（如“学习”）在 10 万语料上物化全表导致 p95 回归；`dictionaryMatchesCoverQuery`/`MultiContentFullDictionaryQuery` 单测；真实评测复跑 paraphrase/colloquial 不退化 | 单测 `TestPhase2Round3MultiMatchRecallTermsAndFullDictionaryCoverage`、`TestPhase2Round4MultiContentGroupCoverageOffline`（`高数 教材`/`求购 高数 教材` 直接走 `AnalyzeQuery` + `phase2MainLiteralCandidates`/`phase2SupplementCandidates`：召回标题 `高等数学 教材` + 正文 `九成新，无笔记` + 标签 `["教材"]` 目标；单组高数、教材及多别名弱候选在生成及语义稠密过滤中被拒绝）；真实 PG `TestPhase2Round4MultiContentGroupCoverageSQLPostgres`（自定义词典 publish 后 `alias_text` 展开多别名，单组弱帖不通过，目标帖对两道查询均返回）；phase2-v2/v2 holdout 保持 0.850/0.570 且 paraphrase 0.967/0.497、colloquial 0.965/0.417 不降，allPass | **PASS** |
| P2-5 实验分组点击率恒空 | `RecordSearchFeedback` 写入时用 `configForAccount(account, now)` 计算并保存 `experiment_group`；search-metrics 分组 clicks/searches 聚合 | PG 实验测试断言 click 行按 treatment/control 分别存储，`ExperimentGroups["treatment"/"control"].Clicks>=1` 且 `ClickRate>0` | **PASS** |
| P3 超长词典 suggestion 503 | `AnalyzeQuery` 生成 suggestion 时按 100 rune 截断（`truncateRunes` 带 `…`）；HTTP 闭集校验保持 ≤100/101 拒绝 | 单测 `TestPhase2Round3SuggestionBoundedTo100Runes`；HTTP `TestSearchFeedbackDisabledHTTPErrorAndBoundSuggestion` 100 rune 返回 200、101 返回 503 | **PASS** |
| P3 文档/权限/迁移/CI | 运行说明更新 SECURITY DEFINER 清单、runtime EXECUTE 边界、0061/0062 Down 拒绝策略、首字母/实验回退/反馈门禁/点击分组/CI；OpenAPI 更新；CI 接入阶段二 PG 与 100k 性能；`asset-sha256.json` 加入 initials 资产 | `feed-backend.yml` 阶段二 PG step；`post-search-performance.yml` `search-phase2-100k` job；Goose 62 + `goose down` 拒绝且 ledger 仍 62；`privacy-role-audit.sql` AUDIT_OK / runtime probe RUNTIME_OK | **PASS** |

## 2026-12-27 主 Session 复核阻塞点修复（P2-1 多内容词召回）

- 复核结论：提交 `5c6be6f` 中 `phase2SupplementCandidates` / 生产 SQL 使用 `matched/hits >= 3` 过滤多内容词（如 `高数 教材`），会误杀同时命中“高等数学/教材”的双组目标文档；生产 `alias_hits` 可被单组别名展开抬高且离线/生产阈值语义不一致。
- 修复：新增 `ContentRecallGroups`/`ContentRecallGroupsCovered`；`MultiContentFullDictionaryQuery` 按非意图词典内容匹配组数量判定；`phase2SupplementCandidates` 生成、`FilterPhase2SupplementCandidates`（带可见内容候选复核）、生产 SQL `__CONTENT_GROUP_FILTER__`（对 `title_norm/body_norm/tags_norm` 逐组 `EXISTS`，不读取 `alias_text`，避免单组别名/子串污染）与最终 `verifyPhase2SupplementMatch`（C Gate）统一要求每个非意图内容匹配组至少命中一个该组召回词；保留 SQL 三分支各自 `LIMIT 1200` 防止高频别名物化。
- 回归：单测 `TestPhase2Round4MultiContentGroupCoverageOffline`（`高数 教材`/`求购 高数 教材` 双组召回目标，单组高数/教材/多别名弱候选过滤）；真实 PG `TestPhase2Round4MultiContentGroupCoverageSQLPostgres`（自定义词典发布后 `alias_text` 展开多别名，单组弱帖不通过，目标帖两道查询均召回）；Go build/vet/test、核心 race、OpenAPI 13/13+30 ops 通过；真实 bge-m3 全部报告 `allPass=true`（指标保持）；隔离 PG 63 顶层 PASS/0 FAIL/3 SKIP（46 子 PASS）+ Goose 62 + Down 拒绝 + AUDIT_OK/RUNTIME_OK；100k 性能 `accepted/phase2Accepted/latestAccepted=true`（详见验证摘要 §3/§4）。

## 验收标准与结果（最终代码实测，详见 verification-summary.md）

| 验收项 | 目标 | 实测 | 结果 |
| --- | --- | --- | --- |
| 抽取/否定/意图（主集+独立集） | F1≥0.90；否定 P≥0.85 R≥0.90；意图≥0.85 | 主集 holdout 1.000/1.000/1.000/1.000；独立集 holdout 0.976 / 1.000 / 1.000 / 0.960 | **PASS** |
| 精确/编号不退化 | 不退化 | 新/ v2 / 合并留出 exact & identifier nDCG=1.0 nondeg=1.0 | **PASS** |
| 否定/属性/多约束 nDCG | +≥15% | 新留出 0.655→1.000（+52.7%）；合并 0.655→1.000 | **PASS** |
| 拼音/错字（全拼+首字母） | Top-10 相对+≥50% 或零结果明显下降 | phase2-v2 holdout hit 0→0.88 / 零 1→0.12；v2 hit 0→0.90 / 零 1→0；合并 hit 0→0.83 / 零 1→0.06；initials-v1 holdout hit 0→1.0、Recall 0→1.0、allPass；calibration hit 0→1.0 | **PASS** |
| 整体 nDCG/Recall/v2 回归 | nDCG +≥15%，Recall 不降 | phase2-v2 holdout 0.668→0.850（+27.2%）Recall 0.75→0.88；v2 holdout 0.486→0.570（+17.3%）Recall 0.67→0.83 allPass；combined 0.530→0.654（+23.3%）Recall 0.71→0.85；paraphrase/colloquial 保持不降 | **PASS** |
| 乱码 | 无关不上升 | 三资产 garbage badRate=0 | **PASS** |
| 10 万 PG 性能 | p95≤阶段一+150ms；latest 无退化；保留 raw samples | `accepted/phase2Accepted/latestAccepted=true`；阶段一 literal 494.68 / hit 407.46ms；阶段二 hit 415.52 / miss 409.96ms；latest lexical 481.61 vs phase2 479.49ms；rawSamples=1620（`phase2-perf-100k-report.json`，详见验证摘要 §4） | **PASS** |
| 多样性/核心 | 占比达标、核心不误删 | 新留出 max share 0.2/0.2 core 1.0；PG >topN 测试 PASS | **PASS** |
| 实验/回退/护栏/反馈 | 可回退、护栏/分组点击可用 | 本地 PG 50% 分桶/回退/恢复/旧游标失效/分组点击/看板/异步锁表/关闭 409 PASS；真实线上流量 **NOT_RUN** | **部分 PASS；线上 NOT_RUN** |
| 兼容/隐私/权限 | 阶段一不变量 | 隔离 PG 回归 0 FAIL；C Gate/隐藏/已售/权限；日志/反馈无原文；审计 AUDIT_OK/RUNTIME_OK；Down 拒绝 | **PASS** |
| CI / Flutter | CI 覆盖阶段二 | PR #58 at af13c4d 18 workflows 绿（含 Flutter analyze/test）；本轮新增阶段二 PG/100k CI 路径，当前本地提交未 push，由主 Session 后续复核/推送 | **CI@af13c4d PASS；本轮本地验证 PASS，未 push** |
| 真实神经/托管重排 | 另行授权 | 未配置/未调用，仅本地 stub + 本地 HTTP 适配器 | **NOT_RUN** |
| 合并/推送/部署 | 另行授权 | 本轮仅本地提交 | **未合并/未推送/未部署** |

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | 分支 `codex/feat/search-understanding-rerank`，起点 PR #58 `af13c4d` + 本轮本地提交 `1972f90`（此前返工提交 `5c6be6f`/`6763901`；文档收尾提交见 `git log`） | P2-1..P2-5/P3 及 2026-12-27 多内容词组覆盖阻塞点修复已完成 |
| 验证 | WSL2/Go 1.22.2/PG 16.16/Ollama bge-m3 本地/pinned Python；最终代码 | Go build/vet/单测/相关竞态；OpenAPI 13/13 + 30 ops；真实 bge-m3 报告 allPass；PG 63 top-level PASS/0 FAIL/3 SKIP（46 子 PASS）含 fixture/migration tests；Goose 62 + Down 拒绝 + grant/audit/runtime probe；100k `accepted/phase2Accepted/latestAccepted=true` |

## 阻碍与下一步

- Flutter：PR #58 CI（af13c4d）已跑通 Flutter analyze/test；本地环境无 Flutter SDK，本轮未本地复跑（仅少量 docs/CI 与 Dart 无关，无 Dart 代码改动）。
- 真实托管/神经 Cross-Encoder 与外部 LLM：NOT_RUN（授权边界；仅本地 stub/HTTP 适配器）。
- 真实线上 A/B/影子流量：NOT_RUN（无线上流量授权）。
- 100k 性能为 mock 稠密向量 + 本地 stub，非真实模型/生产硬件；最终结果见 verification-summary §4。
- 独立理解标注集保留残余差异（0.976/0.960）。
- 下一步由主 Session 复核后决定是否 push/更新 PR #58/合并；本 Session 不执行 push/PR/合并/部署。

## 证据文件（`docs/tasks/evidence/SEARCH-REDESIGN-02/`）

- `understanding-report.json`、`understanding-independent-report.json`
- `phase2-real-bge-m3-calibration.json`、`phase2-real-bge-m3-holdout.json`
- `v2-assets-holdout-phase2.json`、`phase2-combined-holdout.json`
- `phase2-initials-real-bge-m3-calibration.json`、`phase2-initials-real-bge-m3-holdout.json`
- `phase2-perf-100k-report.json`（含 rawSamples）
- `asset-sha256.json`（含 search-eval、phase2-v2、combined-v1、initials-v1、understanding、independent）
- `verification-summary.md`
- 本地忽略日志：`pg-regression-final.log`、`perf-100k-final.log`、`final-checks.log` 等（不提交）
