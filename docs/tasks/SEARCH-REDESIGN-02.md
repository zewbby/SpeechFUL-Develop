# SEARCH-REDESIGN-02 — 搜索相关度阶段二：查询理解、校园词典、Cross-Encoder 重排与实验反馈

- 模式：常规
- 负责人／状态维护人：当前 Session（ZCode）
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/search-understanding-rerank`；工作区 `C:\Users\24237\.zcode\workspace\default\SpeechFUL-Develop-phase2`；基线 `origin/main` @ `0c0f4c7`（阶段一 PR #57 合并提交；`git fetch origin` 因网络不可达失败，但本地 `origin/main` 已位于 `0c0f4c7`）；实现提交 `5987991f2606a5f1e515cf7fd1776cf9fd8efe38`（本地，后续任务记录/证据文档提交见 `git log`）；未创建 PR、未 push、未合并、未部署
- 授权依据与边界：用户 2026-12-25 指令，按 `docs/design/search-relevance-v2-requirements.md` §5（阶段二）实现；只做阶段二，不混入阶段三/四（评论/OCR/结构化筛选分面/用户搜索/百万级/多模态/全局个性化）；允许本地提交，**不 push、不建 PR、不合并、不部署**；保留已有工作；不提交凭据/模型权重/Ollama 二进制/日志/缓存；外部托管 Embedding/重排/LLM 未授权、未使用，重排使用本地确定性 stub 与本机 `httptest` HTTP 适配器验证；未修改既有固定评测资产原始版本（阶段一 `search-eval-v2` SHA-256 不变）；新增阶段二评测资产使用独立版本且校准/留出查询归一化文本互不重叠，校准集选参、留出集验收。
- 需求确认：以 v2 需求 §5.2/§5.3 为验收口径；阶段一不变量保持（见 `SEARCH-REDESIGN-01.md`）：接口/`FeedPage`/游标/`sort=latest`/分类分组/历史/可选 `mode`/`X-Search-Mode`/`X-Search-Explanation` 兼容；字面精确与编号为权威真值；最终 C Gate 权限/可见性/屏蔽/拉黑/隐藏/审核/删除不可绕过；日志/指标/审计/反馈不保存原始查询词/正文/密钥；外部数据仅已发布可见内容；mock 校验约束保持；新增能力默认关闭且可回退。未决取舍：无（重排先用本地 stub、真实神经模型/外部 API 另行授权已按用户约束执行）。
- 更新日期：2026-12-25
- 状态：实现 已完成（本地提交见最终报告/`git log`）；验证 分项：Go 静态/单元/竞态、OpenAPI/契约、冻结理解标注集、真实本地 Ollama bge-m3 校准+留出离线评测、兼 v2 留出回归、迁移/授权/角色审计、真实 PG 阶段二端到端与阶段一全量回归、重排超时/熔断/回退/实验/反馈/词典演练 PASS；10 万真实 PG 性能（mock 稠密向量 + 本地重排 stub）阶段二门禁 `phase2Accepted=true`/`latestAccepted=true` PASS（最终复跑阶段一内部 broad 门禁因高命中 hybrid p95 抖动 `phase1Accepted=false`，上一轮同环境 `phase1Accepted=true`，如实记录）；Flutter analyze/test 因环境无 SDK 未执行（BLOCKED/NOT_RUN）；真实线上 A/B/影子流量未执行（NOT_RUN）；外部托管模型不适用/未执行；合并 未合并；发布 未发布

## 目标与范围

在阶段一混合检索与评测底座上交付：
1. 查询归一化（NFC/NFKC、繁简/全半角/空白）与结构化抽取（价格/预算、年级、学期、成色、状态、时间、楼栋/宿舍、课程代码、编号）；抽取失败回退原文字面。
2. 版本化校园词典（标准词—别名—拼音—首字母—课程代码—分类），查询最长匹配有界扩展，索引侧拼音/别名域（`post_search_alias_documents`，触发器同步），维护/版本记录/ADMIN 管理入口及零结果/重搜查询的进程内瞬态候选词条聚合（仅 ADMIN 审计查看，人工确认后 upsert+publish）。
3. 意图（求购/出售/拼车/失物招领/组队/求助/讨论/其他）与否定识别（不要/非/除…外/拒绝等，排除词与重排惩罚，不依赖 Embedding；否定属性不参与正向约束评分与 bigram/扩展特征）。
4. 拼音与错别字：标题/正文/标签拼音全拼/首字母索引字段与查询路由；拼音/同音/编辑距离 1 走低权重补充召回；优先返回“你是不是想找 X”建议（opt-in `X-Search-Suggestion: v1` / `FeedPage.suggestion`），不静默替换；短词/长自然句不过度纠正（仅整段短词纠错、等长/受限长度）。
5. 查询路由：编号/代码精确优先（语义关闭/重排跳过）；引号短语优先；长自然语句语义+重排；短词/宽泛词收紧语义阈值+有界同义扩展；乱码仅字面回退；阈值可配置、路由可观测。
6. Cross-Encoder 重排：融合后前 50–100 条（默认 80）候选重排；本地确定性 stub 与 HTTP 适配器（地址仅 HTTPS 或回环 HTTP；密钥文件 0600/不落日志）；输入原始查询+标题/标签/正文片段（≤800 字符）；仅 relevance；硬超时默认 120ms（校验 ≤500ms）；超时/错误/无效/熔断回退重排前排序；不破坏分类分组、游标快照与 C Gate 可见性校验；成功结果有界缓存。
7. 多样性与时效：近似重复/模板/同作者降权，并按频道分组对超过上限的非精确候选裁剪（跨频道不裁剪以保留频道多样性、避免误删其他频道核心结果）；按频道新鲜度衰减（时间桶绑定游标）；已售/已解决/已过期降权或按查询否定/显式状态豁免；不引入全局个性化。
8. 线上实验与反馈：匿名化搜索事件（仅归一化查询 SHA-256、长度、模式、路由、实验分组、重排状态、结果数、翻页/重搜标记、延迟；不存原始查询/正文/账号标识）；可选点击/停留/翻页反馈端点；按账号白名单/比例 A/B（control 保持阶段一配置）与一键回退；管理员看板含点击率/重搜率/零结果率/翻页继续率/延迟/降级率/重排失败率/成本估算。
9. 模型/词典治理：冻结校准集/留出集（查询归一化文本互不重叠）、校准集选参、留出集验收；每次模型/词典/阈值/路由变化要求重跑报告；保留本地 bge-m3 真实模型离线评测报告并明确标注本地重排 stub。
10. 阶段二性能：固定 10 万合成数据集 + 真实 PostgreSQL + 真实 `SearchPosts`/C Gate + mock 稠密向量（与阶段一同口径）测量阶段一 vs 阶段二 p95，验证整体 p95 ≤ 阶段一 p95 + 150ms、重排降级可观测、`sort=latest` 无退化。

不包含：阶段三评论/OCR/结构化筛选分面/用户搜索/词典自动学习发布闭环/双索引模型切换；阶段四百万级独立引擎/多模态/个性化；外部托管重排/LLM 调用与密钥写入。

## 接口与依赖

- 请求兼容：`POST /api/v1/post-search` 现有字段/语义不变；`mode`/`X-Search-Mode`/`X-Search-Explanation` 行为保持；新增可选请求头 `X-Search-Suggestion: v1`（返回可选 `FeedPage.suggestion`，缺省剥离/不返回，非法/重复 400；CORS preflight 允许）。
- 新增端点（OpenAPI 已同步）：
  - `POST /api/v1/post-search/feedback`（普通登录 Bearer；event click/dwell/page + keyword/mode/postId/position/dwellMs；仅存 SHA-256 与有界元数据）。
  - `POST /api/v1/moderation/search-dictionary`（ADMIN；action list/upsert/publish/candidates；审计 `dictionary_upsert`/`dictionary_publish`/`debug_search`；候选词条仅存在于进程内有界内存，不落库/日志）。
  - `POST /api/v1/moderation/search-experiment`（ADMIN；enabled/treatmentPercent/accountIds/name；审计 `set_experiment`）。
  - 扩展现有 `POST /api/v1/moderation/search-debug`（route/rerankStatus/rerankReason/rerankUsed/rerankModel/experimentGroup/negationCount/expansionCount/suggestionAvailable；候选 supplement/rerankScore/finalScore/adjustments）与 `search-metrics`（feedback/experimentGroups/guardrails）。
- 迁移：`services/api/migrations/0061_post_search_phase2.sql`（词典条目/版本、拼音字符表、别名/拼音索引投影与触发器、反馈事件、审计动作扩展、别名/拼音 GIN trigram 索引；文档内容补充召回复用既有 `post_search_documents.search_key` hex trigram 索引预筛）；`0062_post_search_pinyin_seed.sql`（静态拼音字符表 3756 条，来自 pypinyin 0.56.0 + 评测词表；OpenCC 静态繁简单字映射随 Go 二进制编译）。
- 权限/审计：`infra/postgres/grant-community.sql`（0061 段最小权限）、`services/api/authlab/privacy-role-audit.sql`（函数/表/序列清单）；`community_posts_schema_test.go` 与 legacy fixtures 清理同步。
- 核心代码：
  - `services/api/internal/searchrelevance/` 新增 `pinyin.go`、`pinyin_data.generated.go`、`dictionary.go`、`understanding.go`、`understanding_eval.go`、`rerank.go`、`ranking.go`、`eval_phase2.go`、`phase2_test.go`；扩展 `config.go`、`fusion.go`、`metrics.go`、`eval.go`。
  - `services/api/internal/authprivacy/community_post_search_phase2.go`（schema/词典加载/管理、实验分配、反馈记录/看板、瞬态候选挖掘、补充召回 SQL、重排内容加载与验证）与 `community_post_search_hybrid.go`/`community_post_search.go`/`community_post_search_engine.go`/`community_post_search_vectors.go` 集成；`community_post_search_phase2_test.go` 真实 PG 端到端。
  - HTTP：`post_search_endpoints.go`、`posts_endpoints.go`、`search_admin_endpoints.go`、`endpoints.go`、`posts/search.go`、`posts/model.go`、对应测试。
  - 工具：`cmd/search-eval-phase2-gen`、`cmd/search-eval-phase2`、`cmd/search-understanding-eval`；`cmd/search-eval-gen` 与阶段一 v2 资产未改动。
  - OpenAPI：`packages/openapi/post-api.yaml`、`packages/openapi/moderation-api.yaml`；`tools/check-community-text-contract.py` 操作计数 29→30。
  - 移动端：`apps/mobile/lib/src/posts/post_models.dart` 的 `PostsPage` 允许可选 `suggestion` 字段（环境无 Flutter SDK，未运行 analyze/test）。
- 说明文档：`docs/operations/search-relevance-phase2.md`、`docs/tasks/evidence/SEARCH-REDESIGN-02/`。

## 验收标准与结果

| 验收项（v2 §5.3） | 目标 | 实测（留出集/固定环境） | 结果 |
| --- | --- | --- | --- |
| 结构化抽取 F1 | ≥0.90 | 校准 1.0000 / 留出 1.0000 | **PASS** |
| 否定识别 precision / recall | ≥0.85 / ≥0.90 | 留出 1.0000 / 1.0000 | **PASS** |
| 意图分类准确率 | ≥0.85 | 留出 1.0000 | **PASS** |
| 精确/编号类相对阶段一不退化 | 不退化 | 新留出 exact/identifier nDCG@10=1.0、nondeg=1.0；v2 留出同样 1.0/1.0 | **PASS** |
| 否定/属性/多约束 nDCG@10 相对阶段一 | 提升 ≥15% | 新留出 0.655→1.000（**+52.7%**；校准 0.727→1.000，+37.5%） | **PASS** |
| 拼音/错字 Top-10 命中率或零结果率 | 命中率相对 +≥50% 或零结果明显下降 | 新留出命中率 0→1.0、零结果率 1.00→0.00；校准命中 0.08→1.0、零结果 0.92→0 | **PASS** |
| 整体混合集 nDCG@10、Recall@50 | nDCG 相对 +≥15%，Recall 不降 | 新留出 0.668→0.834（**+24.8%**）、Recall 0.75→0.90；校准 0.616→0.777（+26.1%）；与 v2 合并 118 查询口径 0.5755→0.6761（+17.5%）、Recall 0.708→0.848 | **PASS** |
| 乱码类无关结果 | 不上升 | 新留出/v2 garbage badRate=0、无关结果均值 0 | **PASS** |
| 固定 10 万 PG 性能 | 整体 p95 ≤ 阶段一 +150ms；`sort=latest` 无退化；降级可观测 | 最终报告 `phase2-perf-100k-report.json`：`phase2Accepted=true`、`latestAccepted=true`；阶段一 literal/hybrid p95 472.08/452.80ms；阶段二整体 p95 448.91ms（≤ 622.08ms 预算，**PASS**）；phase2 选择性 19.1–30.1ms；`sort=latest` lexical 478.01ms vs phase2 477.62ms；**PASS**。注：最终复跑 `phase1Accepted=false` 仅由阶段一高命中 hybrid p95 相对 literal +11.5%（>其 10% 门限）抖动导致（上一轮同环境 phase1 accepted=true、phase2 p95 458.34ms）；阶段二门禁与降级/超时 PG 测试 PASS | **PASS（阶段二门禁）**；阶段一内部门禁抖动见注 |
| 同模板/同作者首页占比与核心保留 | 占比达标、核心未误删 | 新留出 diversity 最大模板/作者占比 0.2/0.2（≤0.5），核心命中 1.0；v2 跨频道核心未误删（按频道裁剪）；PG 多样性测试 PASS | **PASS** |
| A/B 或影子护栏、回退演练 | 护栏不恶化、可回退 | 本地 PG 实验 control/treatment 分桶、看板守卫指标、实验/请求级/全局回退、重排超时熔断降级演练 PASS；**真实线上 A/B/影子流量未执行**（无线上环境/授权） | **部分 PASS；线上流量 NOT_RUN** |
| 兼容/隐私/安全 | 阶段一契约/权限/日志不变量 | 阶段一全量隔离 PG 回归 37 PASS / 2 预期 SKIP / 0 FAIL；隐藏/已售/否定/C Gate 验证；日志/审计/反馈无原始查询/正文/密钥；旧客户端默认响应无新增字段；未调用外部 API | **PASS** |
| Flutter/Dart analyze/test | 通过 | 环境未发现 Flutter/Dart SDK，模型增量改动未运行 | **BLOCKED / NOT_RUN** |
| 真实神经重排/外部托管模型 | 另行授权 | 未配置、未调用；仅本地 stub + 本地 HTTP 适配器测试（明确非真实模型） | **不适用 / NOT_RUN** |
| 合并/推送/PR/部署 | 用户另行授权 | 仅本地提交 | **未合并/未推送/未部署** |

详细指标表、分类结果与命令见 `docs/tasks/evidence/SEARCH-REDESIGN-02/verification-summary.md`；原始报告：
- `understanding-report.json`（冻结标注集校准+留出）
- `phase2-real-bge-m3-calibration.json`、`phase2-real-bge-m3-holdout.json`（本地 Ollama bge-m3 真实 Embedding，1024 维，Dmax=0.45，含 ANN 小语料 Recall@50）
- `v2-assets-holdout-phase2.json`（阶段一 v2 资产留出回归：整体 nDCG 0.486→0.523（+7.7%）、Recall 0.67→0.80、exact/identifier 1.0、typo Top-10 0→0.7、garbage 0；paraphrase 0.497→0.325 为已记录残余折衷）
- `phase2-perf-100k-report.json`（真实 PG 100k 3 轮 20 样本/轮，mock 稠密向量 + 本地重排 stub；最终复跑 `phase2Accepted=true`、`latestAccepted=true`；阶段一自身 `phase1Accepted=false` 仅因既有 high_hit hybrid p95 556.5ms 对 literal 499.3ms 的 +11.5% 抖动，上一轮同代码路径 `phase1Accepted=true`（literal/hybrid 480.40/452.89ms、phase2 p95 458.34ms）；以该文件最终实测为准）
- `asset-sha256.json`（固定资产哈希；v2 未变）
- `pg-regression-final.log`、`final-eval.log`、`go-race.log`（本地运行输出，按 `.gitignore` 不纳入 Git 提交）

### 选参与模型/词典治理

- 校准集（86 查询）冻结：`maxCosineDistance=0.45`、RRF k=60、等权（沿用阶段一）；阶段二 `rerankScoreScale=0.05`、重排超时 120ms/topN 80、扩展权重 0.45/纠错权重 0.35、`garbageCoverageThreshold=0.15`、默认模板/作者上限 2/3。留出集仅评估未调参。
- 本地重排为确定性 cross-encoder stub（`local-cross-encoder-stub-v1`）；HTTP 适配器仅用本地 `httptest` 验证成功/超时/错误/无效响应/熔断；未配置外部供应商/密钥，未向任何外部 API 发送查询或内容。真实神经重排效果与真实模型 100k 性能未验证。
- 任何后续模型/词典/阈值/路由变更必须重跑 `cmd/search-eval-phase2` 校准与留出报告；词典每次 upsert/publish 写入 `post_search_dictionary_versions` 并审计，运行时词典版本参与游标绑定。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 实现 | 分支 `codex/feat/search-understanding-rerank`，基线 `0c0f4c7`；本地提交（最终报告给出 SHA） | 完成阶段二代码、迁移 0061/0062、OpenAPI、Dart 模型、测试、运行说明与证据 |
| Go 格式/构建/静态/单元/竞态 | WSL2 Go 1.22.2 | `gofmt`（改动文件）、`go build ./...`、`go vet ./...`、`go test ./... -count=1` **PASS**；`go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy ./internal/authprivacyhttp -count=1` **PASS**（首次并行运行曾在既有 `TestDMGovernanceHTTPSPostgres` 无 DSN 路径出现一次 TLS 竞态，复跑通过，非阶段二代码） |
| 真实 PostgreSQL 阶段一回归 + 阶段二端到端 | 一次性隔离 PG 16.16 + Goose 62 迁移；`run-feed-isolated.sh`，`FEED_TEST_RACE=0` | 匹配 `TestPhase2.*|TestHybrid.*|TestPostSchema.*|TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres`：**37 PASS / 0 FAIL / 2 SKIP**（SKIP 为 opt-in 真实 HTTP 与 100k 性能）；阶段二 `TestPhase2SearchUnderstandingRerankDiversityFeedbackAndAdminPostgres`、`TestPhase2RerankTimeoutCircuitFallbackAndFreshnessPostgres` **PASS**；证据 `pg-regression-final.log`（本地输出）与 `verification-summary.md` |
| 迁移/授权/角色审计 | Goose 62 up + `grant-community.sql` + `authlab/privacy-role-audit.sql -v party=c` | **AUDIT_OK / RUNTIME_OK**（最小权限表/序列/函数、触发器、反馈/词典/别名读写探测）；`TestPostSchemaRestrictedRuntimePrivilegesPostgres` 等 PASS |
| 冻结理解标注集离线 | `search-understanding-v1` 150 条（90/60） | **PASS**：校准/留出 抽取 F1 1.0、否定 P/R 1.0、意图 1.0；证据 `understanding-report.json` |
| 真实模型离线评测（本地 Ollama bge-m3，1024 维） | `search-eval-phase2-v1` 131 docs/144 queries（86/58）；本地 Ollama 0.40.25 | **PASS**：校准全项 PASS；留出全项 PASS（exact/identifier nondeg 1.0、constraint 0.655→1.000 +52.7%、typo Top10 0→1.0、整体 nDCG 0.668→0.834 +24.8%、Recall 0.75→0.90、garbage 0、diversity max share 0.2/0.2 core 1.0、ANN 小语料 1.0）；证据 `phase2-real-bge-m3-calibration.json`、`phase2-real-bge-m3-holdout.json` |
| 阶段一固定 v2 资产回归（真实模型） | `search-eval-v2` 留出 60 查询，未修改资产 | 整体 nDCG@10 0.486→0.523（+7.7%）、Recall 0.67→0.80、命中 0.60→0.72、零结果 0.33→0.20、exact/identifier 1.0、typo Top10 0→0.7、garbage 0；paraphrase 0.497→0.325 下降（本地 stub 折衷，记录限制）；证据 `v2-assets-holdout-phase2.json`、`asset-sha256.json` |
| 10 万真实 PG 性能 | 固定 100k、真实 `SearchPosts`+C Gate、mock 稠密向量、本地 stub、反馈开启；3 轮 20 样本 | **阶段二门禁 PASS**（最终报告 `phase2-perf-100k-report.json`）：`phase2Accepted=true`、`latestAccepted=true`；阶段二整体 p95 448.91ms ≤ 阶段一 literal p95 472.08ms +150ms；选择性 19.1–30.1ms；`sort=latest` lexical 478.01ms vs phase2 477.62ms；最终复跑阶段一内部 `phase1Accepted=false` 为高命中 hybrid p95 556.5ms vs literal 499.3ms（+11.5%）抖动，上一轮同代码路径 phase1 accepted=true（literal/hybrid 480.40/452.89ms，phase2 p95 458.34ms）；100k 使用 mock 向量，非真实模型性能 | **PASS（阶段二门禁）**；阶段一自身门禁抖动如实记录 |
| OpenAPI/契约 | pinned PyYAML 6.0.1 + openapi-spec-validator 0.9.0；Py 契约脚本 | 13/13 specs **PASS**；`check-community-text-contract.py` **PASS**（30 protected ops） |
| Flutter/Dart | 环境无 Flutter/Dart SDK | 仅 `post_models.dart` 增量可选字段解析；`flutter analyze/test` **NOT_RUN/BLOCKED**，未伪造通过 |
| 外部托管模型/API | 未配置、未访问、未写密钥 | **不适用/未执行**；遵守授权 |
| 生产部署/推送/PR/合并 | 未授权 | **NOT_RUN/未执行** |

## 阻碍与下一步

- **真实线上 A/B/影子流量验证未执行**：无线上环境/流量授权；本地已完成实验分桶、回退、反馈写入与看板护栏指标验证，后续具备灰度环境时按 §5.3 执行 guardrail 观测与回退演练。
- **Flutter 环境缺失**：Dart 模型仅增量允许可选 `suggestion` 解析；需在具备 Flutter SDK 的主机运行 `flutter analyze` 与聚焦/完整测试复验（旧客户端不发送新头，响应字段不变）。
- **真实神经 Cross-Encoder 模型未配置**：本轮重排仅本地确定性 stub + 本地 HTTP 适配器；真实模型需另行授权并按模型治理流程重跑校准/留出、延迟与故障演练。100k 性能使用 mock 稠密向量与本地 stub，非真实生产硬件/真实模型口径。
- **v2 留出集 paraphrase 下降**：本地重排/有界扩展在语义已高位的旧资产上出现折衷（整体仍 +7.7%、Recall 上升）；阶段二新主留出集及混合 118 查询口径达标；后续如继续优化重排破折衷需重跑全部报告。
- **工作区行尾/状态提示**：Windows Git `core.autocrlf=true` 下 `git status` 可能对未改动文件显示 stat/行尾差异；`git diff --name-only` 与提交仅包含本任务 33 个受控修改文件与新增文件/证据，未覆盖其他工作。
- **合并/推送/PR/部署**：按用户要求未执行，等待复核与授权。
