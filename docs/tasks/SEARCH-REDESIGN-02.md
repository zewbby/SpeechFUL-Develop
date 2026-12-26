# SEARCH-REDESIGN-02 — 搜索相关度阶段二：查询理解、校园词典、Cross-Encoder 重排与实验反馈

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-understanding-rerank`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop-phase2`；基线 `origin/main` @ `0c0f4c7`（阶段一 PR #57 合并提交；`git fetch origin` 因网络不可达失败，本地 `origin/main` 已在 `0c0f4c7`）；首轮实现提交 `5987991f2606a5f1e515cf7fd1776cf9fd8efe38`、任务记录提交 `21a68b8`；复核返工实现/资产/证据提交 `738e2d8eea2dbccf462d69638955bc4cfc922cd0`（本地；本任务记录更新随后提交，见 `git log`）；**未 push、未建 PR、未合并、未部署**
- 授权依据与边界：用户 2026-12-25 阶段二指令 + 2026-12-26 复核返工指令；只做阶段二，不混入阶段三/四（评论/OCR/结构化筛选分面/用户搜索/百万级/多模态/全局个性化）；允许本地提交；**不 push、不建 PR、不合并、不部署**；保留已有工作；不提交凭据/模型权重/Ollama 二进制/日志/缓存；外部托管模型/API 未授权、未调用；重排仅本地确定性 stub + 本地 `httptest` HTTP 适配器；阶段一 `search-eval-v2` 资产原始内容未修改；新增阶段二/组合/独立标注资产独立版本、校准/留出归一化文本互不重叠；模型/词典/阈值变化重跑报告。
- 更新日期：2026-12-26
- 状态：首轮实现 + 复核返工已完成并本地提交；验证分项：Go 静态/单元/竞态、OpenAPI/契约、冻结理解标注集（含独立标注集）、真实本地 Ollama bge-m3 校准/留出 + v2 回归 + 合并 holdout、迁移/授权/角色审计、真实 PG 阶段二/阶段一回归与复核场景、10 万性能见验证摘要；Flutter analyze/test 因环境无 SDK 未执行（BLOCKED/NOT_RUN）；真实线上 A/B/影子流量未执行（NOT_RUN）；外部托管/真实神经重排未执行（NOT_RUN）；未合并/未发布。

## 目标与范围

在阶段一混合检索与评测底座上交付并复核加固：
1. 查询归一化（NFKC、繁简/全半角/空白）与结构化抽取（价格/预算、年级、学期、成色、状态、时间、楼栋/宿舍、课程代码、编号）；抽取失败回退原文字面；价格/年份/编号/状态边界修正。
2. 版本化校园词典（标准词—别名—拼音—首字母—课程代码—分类），查询最长匹配有界扩展；索引侧 `post_search_alias_documents`（`alias_text`/`alias_key` 双 trigram + 触发器同步）支持双向别名召回；后台 list/upsert/publish/candidates 与审计；词典发布重置投影并由 Worker/显式回填；投影未 ready 时搜索不依赖旧别名/拼音索引。
3. 意图与否定（求购/出售/拼车/失物招领/组队/求助/讨论/其他；不要/非/除…外/拒绝等，排除词与重排惩罚，不依赖 Embedding；否定项不参与正向特征）。
4. 拼音与错别字：标题/正文/标签拼音全拼/首字母索引；SQL 与 Go 拼音规则一致（ASCII/未知汉字/首字母）；拼音/错别字低权重补充召回；opt-in `X-Search-Suggestion: v1` / `FeedPage.suggestion` 建议；错别字建议过滤已知结构化词和远拼音候选，短词/长句有限制。
5. 查询路由：编号/代码精确优先；引号短语精确；长自然语义+重排；短词收紧阈值；**仅显式噪声**走垃圾字面回退；单字/OOV 中文/ASCII 英文词不被误判垃圾；阈值可配置、路由可观测。
6. Cross-Encoder 重排：融合后完整候选池加载元数据，前 50–100（默认 80）重排；本地 stub + HTTP 适配器（HTTPS 或回环 HTTP，密钥 0600/不落日志）；仅 relevance，`sort=latest` 不变；硬超时默认 120ms；超时/错误/无效/熔断/配额回退；最大并发、全局/账号 QPS、成本统计、半开探测；缓存键含词典版本/摘要与查询分析指纹，词典重载清缓存。
7. 多样性与时效：模板/同作者降权与按频道上限裁剪（针对完整候选池，>=topN 之外候选也受控）；按频道新鲜度衰减并使用**时间桶起点锚点**；已售/已解决/已过期降权（`diversityEnabled=false` 时不执行）；精确匹配豁免；不引入全局个性化。
8. 游标快照：`SearchRankBinding` 绑定查询分析指纹、实际重排状态与归一化重排分数摘要；翻页中途重排成功/超时/熔断/无效/配额拒绝切换或结果变化返回 `CURSOR_INVALID`；跨时间桶返回 `CURSOR_INVALID`；缓存过期但结果一致可继续。
9. 在线实验与反馈：匿名化事件（仅归一化查询 SHA-256、长度、模式、路由、分组、重排状态、结果数、翻页/重搜、延迟）；有界异步反馈队列 + 后台 writer + 丢弃指标；点击/停留/翻页端点；反馈保留期清理与时间窗口索引；按账号白名单/比例 A/B（control 保持阶段一配置）与回退；管理员看板与护栏（含重排成本/丢弃数）。
10. 模型/词典治理：冻结校准/留出资产，加载器校验 manifest SHA-256（LF 规范化）与跨 split 生产归一化重叠；合并冻结 holdout 资产（阶段一 v2 + phase2-v2，117 唯一留出查询）与可复算报告；独立理解标注集 50 条；校准集选参、留出集验收；保留本地 bge-m3 报告并明确标注重排 stub。
11. 性能：固定 10 万数据集 + 真实 PostgreSQL + 真实 `SearchPosts`/C Gate + mock 稠密向量测量阶段一 vs 阶段二 p95、`sort=latest` 无退化、保留逐样本 rawSamples 与可复算报告（见验证摘要）。

不包含：阶段三评论/OCR/结构化筛选分面/用户搜索/双索引模型切换；阶段四百万级独立引擎/多模态/个性化；真实外部模型 API 调用与密钥。

## 接口与依赖

- 兼容请求/响应：`POST /api/v1/post-search` 现有字段/语义不变；`mode`/`X-Search-Mode`/`X-Search-Explanation` 保持；`X-Search-Suggestion: v1` 仅在搜索路由校验并启用 `FeedPage.suggestion`（非搜索路由忽略）。
- 新增端点：`POST /api/v1/post-search/feedback`；`POST /api/v1/moderation/search-dictionary`；`POST /api/v1/moderation/search-experiment`；扩展 `search-debug`/`search-metrics`。搜索管理端 CORS preflight 在 moderation 路由前按 search-admin 允许 POST。
- 迁移：`0061_post_search_phase2.sql`（词典/版本/拼音字符表/别名拼音投影含 `alias_key`/反馈时间窗口索引/审计动作/触发器/回填函数/拼音函数/最小权限）、`0062_post_search_pinyin_seed.sql`（3756 条静态拼音，共 62 迁移）。
- 核心代码：
  - `services/api/internal/searchrelevance/`：`pinyin.go`、`pinyin_data.generated.go`、`dictionary.go`、`understanding.go`、`understanding_eval.go`、`rerank.go`、`ranking.go`、`eval_phase2.go`、`eval.go`（hash/规范化校验）、`config.go`、`fusion.go`、`metrics.go`、测试。
  - `services/api/internal/authprivacy/community_post_search_phase2.go`（schema/词典/别名补充 SQL/实验/异步反馈/保留清理/回填刷新）与 `community_post_search.go`/`_hybrid.go`/`_engine.go`/`_vectors.go` 集成；`posts/cursor.go` 新 `SearchRankBinding`。
  - HTTP：`post_search_endpoints.go`、`posts_endpoints.go`、`search_admin_endpoints.go`、`endpoints.go`、`posts/search.go`、`posts/model.go`。
  - 工具：`cmd/search-eval-phase2-gen`、`cmd/search-eval-phase2`、`cmd/search-eval-combine`、`cmd/search-understanding-eval`。
  - OpenAPI：`packages/openapi/post-api.yaml`、`moderation-api.yaml`；契约操作计数 30。
  - 移动端：`apps/mobile/lib/src/posts/post_models.dart` 可选 `suggestion`（无 Flutter SDK，未测）。
- 说明/证据：`docs/operations/search-relevance-phase2.md`、`docs/tasks/evidence/SEARCH-REDESIGN-02/`。

## 复核返工修复映射（主 Session P1/P2/P3）

| 项 | 修复内容 | 测试/证据 | 结果 |
| --- | --- | --- | --- |
| P1-1 垃圾路由过宽 | `looksGarbage` 仅判显式噪声（无有效字符/控制字符/符号占比高/重复周期/键盘串/占位/低熵长串）；中文单字/未收录词/英文词走短词/标准；垃圾路由不依赖内置词典覆盖率 | `TestPhase2GarbageRouteExplicitNoiseOnly`；离线和留出 garbage 仍 0 无关；`understanding.go` | **PASS** |
| P1-2 topN 外绕过多样性/状态 | 融合后完整候选池加载标题/正文/标签/作者后再重排与 `AdjustRanking`；内容失败/缺失显式 `content_error`/`content_missing` 并回退融合顺序（不静默跳过） | PG `TestPhase2ReviewDiversityBeyondTopNAsyncFeedbackAndLockPostgres`（10 模板+核心+8 开放+已售，`rerankTopN=8`，模板≤2、核心保留、已售调整可观测） | **PASS** |
| P1-3 翻页排序不稳定 | 新鲜度用桶起点锚点；新增 `SearchRankBinding` 绑定分析指纹+重排状态/归一化分数；超时/熔断/结果变化或跨桶翻页 `CURSOR_INVALID`；一致结果缓存过期可继续 | `TestPhase2FreshnessBucketAnchorAndCursorBinding`；PG `TestPhase2ReviewCursorRerankTimeoutCircuitAndFreshnessBucketPostgres`（缓存命中/过期同结果/超时失效/熔断失效）、`TestPhase2ReviewFreshnessBucketCursorInvalidPostgres` | **PASS** |
| P1-4 别名投影未参与召回 | 迁移增加 `alias_key`（alias_text 的 UTF-8 hex）GIN trigram；补充 SQL 候选筛选加入 `alias_key LIKE hex(term)`；`buildRecallTerms` 纳入同词典标准词/别名（有界）；最终 C Gate 内容复核；整词词典查询保留双向别名召回 | PG 首测：文档含“专属微积分”，查询“专属高数/专属数学”均召回；`TestPhase2BidirectionalAliasRecallAndSupplementFilter`；`TestPhase2Review...` | **PASS** |
| P1-5 证据/质量门禁不闭合 | 生成器 rune 安全（`stripPrefixRunes`）并重新生成 `search-eval-phase2-v2`（无 U+FFFD，manifest 哈希更新）；`LoadEvalAssets` 校验 LF 规范化 SHA-256 与生产归一化跨 split 重叠；新增 `search-eval-combined-v1`（117 唯一 holdout 查询，合并重复 qrels）与真实模型合并报告；独立理解标注集 50 条；修正错别字误纠/补充召回过滤后 paraphrase/colloquial 恢复且 v2 整体 +17.3% PASS；重排明确为本地 stub | 假名/篡改 loader 单测；`phase2-real-bge-m3-{calibration,holdout}.json`、`v2-assets-holdout-phase2.json`、`phase2-combined-holdout.json`、`understanding-independent-report.json` | **PASS（重排 stub 限制如实标注）** |
| P2-6 回填 ready/词典刷新 | 回填仅扫到尾部置 ready；遇锁保持游标返回 -1；词典 upsert/publish 重置 `ready=false,last_post_id=0` 并刷新运行时；Worker tick `RefreshSearchAliasDocuments` 分批回填；搜索检查 ready，未 ready 不用旧别名/拼音投影 | PG `TestPhase2ReviewBackfillPinyinParityAndRetentionPostgres`（锁冲突 -1、partial batch 不 ready、尾部 ready、publish 重置、backfill 后 ready） | **PASS** |
| P2-7 SQL/Go 拼音一致性 | SQL `post_search_pinyin` 对齐 Go：ASCII/数字保留、已知汉字转写、未知汉字全拼回退原字/首字母跳过、其他字符跳过 | PG 同测 `C语言`、`b站`、`Python3`、`龘`、`宿舍台灯`、`a😀b`、`圖書館`、空格 | **PASS** |
| P2-8 结构化抽取误判 | identifier 数字规则加入局部价格/年份/动词线索；价格区间改局部 clue；`1000出` 价格线索；状态文本最长非重叠扫描避免“未售出”冲突 | `TestPhase2StructuredExtractionMisjudgmentEdges`、`TestPhase2StatusTextNoConflictingOnSaleAndSold`；独立标注覆盖 | **PASS** |
| P2-9 重排治理 | 缓存键加入词典版本/摘要+QueryAnalysis 指纹，词典重载清缓存；HTTP/本地统一 Budget（maxInFlight/globalQps/accountQps）、`budget_rejected` 回退、成本累计、半开探测；prod 拒绝 local stub | `TestPhase2RerankGovernanceCacheBudgetCostAndHalfOpen`、`TestPhase2RerankMaxInFlightAndAccountQps`（并发限流/账号 QPS/成本/半开） | **PASS** |
| P2-10 反馈同步/保留 | 搜索事件改为有界异步队列+单 writer goroutine（非阻塞入队、写超时/队满丢弃指标），保留期清理与 `(event_type,created_at)` 索引，DELETE 最小权限同步；显式反馈端点保持独立同步响应 | PG 锁表测试（ACCESS EXCLUSIVE 下搜索 <400ms 返回，释放后写入）；保留清理 PG 断言；`TestPhase2...` 全量 PG | **PASS** |
| P2-11 性能报告 | 性能测试增加 `runtime.GC()` 测试卫生、逐样本 `rawSamples` 保留；最终复跑结果见验证摘要/`phase2-perf-100k-report.json` | 最终复跑 PASS：`accepted=true`、`phase2Accepted=true`、`latestAccepted=true`，rawSamples=1620，阶段二 hit p95 440.05ms ≤ 636.06ms 预算，latest 454.93 vs 458.84ms | **PASS** |
| P3 边界 | 搜索管理端 CORS preflight 优先 path；suggestion 头仅搜索路由校验；子开关解耦（仅重排不跑抽取/路由；understanding-only 不跑词典；`DiversityEnabled=false` 不执行 closed penalty）；状态标签冲突修复 | `TestSearchAdminPhase2PreflightAllowed`、`TestSearchSuggestionHeaderValidatedOnlyOnSearchRoute`、`TestPhase2SubSwitchesAndDiversityClosedStatusGate`、`TestPhase2StatusTextNoConflictingOnSaleAndSold` | **PASS** |

## 验收标准与结果（详细证据见 verification-summary.md）

| 验收项（v2 §5.3） | 目标 | 实测（最终代码） | 结果 |
| --- | --- | --- | --- |
| 结构化抽取 F1 / 否定 / 意图 | F1≥0.90；否定 P≥0.85 R≥0.90；意图≥0.85 | 主标注集 holdout 1.000/1.000/1.000/1.000；独立去同源标注集 holdout 0.976 / 1.000 / 1.000 / 0.960（calibration 同） | **PASS** |
| 精确/编号不退化 | 不退化 | 新留出 exact/identifier nDCG=1.0 nondeg=1.0；v2 留出 1.0/1.0；合并留出 1.0/1.0 | **PASS** |
| 否定/属性/多约束 nDCG +≥15% | ≥15% | 新留出 0.655→1.000（+52.7%）；校准 0.727→1.000（+37.5%）；合并留出 0.655→1.000 | **PASS** |
| 拼音/错字 Top-10/零结果 | 命中相对+≥50% 或零结果明显下降 | 新留出命中 0→0.88、零结果 1.0→0.12、NDCG 0→0.828（校准命中 0.08→1.0/零 0.92→0）；v2 命中 0→0.90、零结果 1→0；合并命中 0→0.83、零 1→0.06 | **PASS** |
| 整体 nDCG@10 / Recall@50 | nDCG +≥15%，Recall 不降 | 新留出 0.668→0.850（+27.2%），Recall 0.75→0.88；v2 留出 0.486→0.570（+17.3%），Recall 0.67→0.83，`allPass=true`；合并 117 留出 0.530→0.654（+23.3%），Recall 0.71→0.85；新留出 paraphrase 0.921→0.967、colloquial 0.965→0.965；v2 paraphrase 0.497→0.497、colloquial 0.417→0.417 | **PASS** |
| 乱码无关结果 | 不上升 | 新/合并/v2 garbage badRate=0、无关均值 0 | **PASS** |
| 10 万 PG 性能 | p95≤阶段一+150ms；`sort=latest` 无退化；超时/失败可观测 | **PASS**（最终 `phase2-perf-100k-report.json`，含 1620 条 rawSamples）：`accepted=true`、`phase2Accepted=true`、`latestAccepted=true`；阶段一 literal/hit p95 486.06/432.10ms；阶段二整体 hit p95 **440.05ms**（≤636.06ms 预算且低于 literal）；`sort=latest` lexical 458.84ms vs phase2 454.93ms；阶段二选择性 24.29–40.68ms；mock 向量+本地 stub |
| 多样性占比/核心保留 | 占比达标、核心不误删 | 新留出 max share 0.2/0.2，core hit 1.0；PG >topN 模板/状态/核心测试 PASS | **PASS** |
| A/B/护栏/回退 | 护栏不恶化、可回退 | 本地 PG 实验 control/treatment、看板/护栏/异步反馈/词典/实验回退、重排超时熔断半开/缓存过期/跨桶游标失效 PASS；真实线上流量 **NOT_RUN** | **部分 PASS；线上 NOT_RUN** |
| 兼容/隐私/安全 | 阶段一契约/权限日志不变量 | 阶段一+阶段二隔离 PG 回归 0 FAIL；C Gate 可见性/隐藏/已售/拒绝跨用户；日志/审计/反馈无原始查询/正文/密钥；旧响应无新增字段；未调用外部 API | **PASS** |
| Flutter/Dart | analyze/test | 无 SDK，模型改动未运行 | **BLOCKED/NOT_RUN** |
| 真实神经/托管重排 | 另行授权 | 未配置/未调用；仅本地 stub + 本地 HTTP 适配 | **NOT_RUN** |
| 合并/推送/PR/部署 | 另行授权 | 仅本地提交 | **未合并/未推送/未部署** |

## 证据文件（`docs/tasks/evidence/SEARCH-REDESIGN-02/`）

- `understanding-report.json`、`understanding-independent-report.json`
- `phase2-real-bge-m3-calibration.json`、`phase2-real-bge-m3-holdout.json`（本地 Ollama bge-m3，1024 维，Dmax=0.45，含小语料 ANN）
- `v2-assets-holdout-phase2.json`、`phase2-combined-holdout.json`
- `phase2-perf-100k-report.json`（含 rawSamples）
- `asset-sha256.json`（canonical LF SHA-256；`search-eval-v2` 哈希与 manifest 一致）
- `verification-summary.md`
- 本地忽略日志：`pg-regression-final.log`、`go-race.log` 等（按 `.gitignore` 不提交）

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | 首轮 `5987991` + 复核返工 `738e2d8eea2dbccf462d69638955bc4cfc922cd0`（本地） | 阶段二全部范围与复核 P1/P2/P3 修复已完成 |
| 验证 | WSL2/Go 1.22.2/PG 16.16/本地 Ollama bge-m3；复核返工最终代码 | Go build/vet/单元/竞态 PASS；OpenAPI 13/13 + 契约 30 ops PASS；真实模型校准/留出/v2/合并报告 PASS（均 allPass）；PG 隔离回归 41 PASS/0 FAIL/2 SKIP（19 子测试 PASS）；Goose 62 + grant + 角色审计 AUDIT_OK/RUNTIME_OK；100k 性能 accepted/phase2Accepted/latestAccepted 均 true 且保留 rawSamples；详见 `docs/tasks/evidence/SEARCH-REDESIGN-02/verification-summary.md`；真实线上流量/真实神经重排/Flutter 未执行项如实标注 |

## 阻碍与下一步

- **BLOCKED/NOT_RUN**：Flutter/Dart SDK 缺失，`apps/mobile/lib/src/posts/post_models.dart` 可选 `suggestion` 解析未运行 analyze/test，需具备 SDK 的环境补测。
- **NOT_RUN（按授权边界）**：真实托管/神经 Cross-Encoder、外部 LLM 与线上 A/B/影子流量未授权/未执行；当前收益与超时/熔断/降级仅代表本地 stub/本地 HTTP 适配器与隔离 PG 验证，不代表真实神经模型效果。
- **环境限制**：100k 性能使用 mock 稠密向量 + 本地 stub，非真实模型/生产硬件性能；`sort=latest`/`phase2Accepted`/阶段一 broad 门禁结果以最终 `phase2-perf-100k-report.json` 与验证摘要为准。
- 下一步：主 Session 复核后决定是否 push/PR；本 Session 不执行 push/PR/合并/部署。
