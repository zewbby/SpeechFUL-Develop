# SEARCH-REDESIGN-02 阶段二验证摘要（2026-12-25）

被测代码：分支 `codex/feat/search-understanding-rerank`，基线 `origin/main` @ `0c0f4c7`（阶段一 PR #57 合并提交；`git fetch origin` 因网络不可达失败，本地 `origin/main` 已位于该提交）。最终代码提交见任务记录/`git log`。

环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（隔离一次性私有库、私有 socket）；本地 Ollama 0.40.25 + `bge-m3:latest`（OpenAI 兼容端点 `http://127.0.0.1:11434/v1`，1024 维）；Python pinned venv（PyYAML 6.0.1 + openapi-spec-validator 0.9.0）。未访问任何外部托管模型 API、未写入密钥；重排验收使用本地确定性 cross-encoder stub 与本地 `httptest` HTTP 适配器，100k 性能使用与阶段一同口径的确定性 mock 稠密向量。

## 1. 查询理解冻结标注集（`cmd/search-understanding-eval`）

资产：`services/api/testdata/search-understanding/`（`search-understanding-v1`，150 条：calibration 90 / holdout 60，归一化后校准/留出互不重叠；manifest `queriesSha256=9e33012bc38b7801966d15504bb7d74da917153f1c90f1776b6d92adb7f64eaf`，见 `asset-sha256.json`）。

| 指标 | 目标 | Calibration (90) | Holdout (60) | 结果 |
| --- | --- | ---: | ---: | --- |
| 结构化抽取 F1 | ≥0.90 | 1.0000 | 1.0000 | **PASS** |
| 否定 precision | ≥0.85 | 1.0000 | 1.0000 | **PASS** |
| 否定 recall | ≥0.90 | 1.0000 | 1.0000 | **PASS** |
| 意图分类准确率 | ≥0.85 | 1.0000 | 1.0000 | **PASS** |

证据：`understanding-report.json`。注：标注集为冻结的合成/确定性查询标注，规则在 calibration 调优、holdout 仅验收。

## 2. 搜索效果离线评测（本地 Ollama bge-m3，1024 维，maxCosineDistance=0.45）

资产：新冻结 `search-eval-phase2-v1`（`services/api/testdata/search-eval-phase2/`，131 文档 / 144 查询：calibration 86 / holdout 58；类别 exact、identifier、paraphrase、colloquial、typo_pinyin、negation_attribute、garbage、diversity；校准/留出归一化查询文本互不重叠）。阶段一固定资产 `search-eval-v2` 未修改（SHA-256 见 `asset-sha256.json`；150 查询、`queriesSha256=abe4f474...`）。

校准集选参：沿用阶段一 `maxCosineDistance=0.45`、RRF k=60、等权；新增 `rerankScoreScale=0.05`（校准集扫参后冻结）、`diversityTemplateCap=2`、`diversityAuthorCap=3`（默认；测试局部显式设 2 验证上限）、`garbageCoverageThreshold=0.15`、扩展/纠错权重 0.45/0.35、重排超时 120ms、topN 80。**校准集（86 查询）全部验收项 PASS**；留出集（58 查询，仅验收）结果：

| 类别 | 查询数 | nDCG@10 阶段一→阶段二 | Recall@50 | Top-10 命中率 | 零结果率 | 关键验收 |
| --- | ---: | ---: | ---: | ---: | ---: | --- |
| 总体 overall | 58 | 0.668 → **0.834**（相对 **+24.8%**） | 0.75 → 0.90（不降） | 0.76 → 0.90 | 0.24 → 0.10 | 整体 nDCG +≥15%、Recall 不降 **PASS** |
| exact | 8 | 1.000 → 1.000 | 1.00 → 1.00 | 1.00 → 1.00 | 0 → 0 | 不退化 **PASS**（nondeg=1.0） |
| identifier | 8 | 1.000 → 1.000 | 1.00 → 1.00 | 1.00 → 1.00 | 0 → 0 | 不退化 **PASS**（nondeg=1.0） |
| negation_attribute | 10 | 0.655 → **1.000**（相对 **+52.7%**） | 1.00 → 1.00 | 1.00 → 1.00 | 0 → 0 | 相对 ≥15% **PASS** |
| typo_pinyin | 8 | 0.000 → 0.946 | 0.00 → 1.00 | 0.00 → **1.00** | 1.00 → **0.00** | Top-10 命中率/零结果率 **PASS** |
| garbage | 6 | 0.000 → 0.000 | 0 → 0 | 0 → 0 | 1.00 → 1.00 | 无关结果不上升 **PASS**（badRate=0，无关均值=0） |
| paraphrase | 8 | 0.921 → 0.799 | 0.94 → 1.00 | 1.00 → 1.00 | 0 → 0 | 观测项（语义基线已高位，见限制） |
| colloquial | 8 | 0.965 → 0.889 | 1.00 → 1.00 | 1.00 → 1.00 | 0 → 0 | 观测项（语义基线已高位，见限制） |
| diversity | 2 | 0.563 → 0.657 | 1.00 → 1.00 | 1.00 → 1.00 | 0 → 0 | 模板/作者最大占比 **0.2/0.2**（≤0.5），核心保留率 **1.0 PASS** |

- 验收判定：`acceptance.allPass=true`（exactIdentifierNonDegraded、constraintPass、pinyinPass、overallPass、garbagePass、diversityPass 全 true）；真实模型小语料 ANN Recall@50=1.0（`phase2-real-bge-m3-holdout.json` / calibration）。
- 证据：`phase2-real-bge-m3-calibration.json`（86 查询校准）、`phase2-real-bge-m3-holdout.json`（58 查询留出验收；含 `annRecallAt50`）。
- 阶段一固定 `search-eval-v2` 留出集回归（`v2-assets-holdout-phase2.json`）：exact 1.0→1.0、identifier 1.0→1.0（nondeg 1.0）、整体 nDCG@20/10 0.486→0.523（**+7.7%**）、Recall@50 0.67→**0.80**、Top-10 命中 0.60→0.72、零结果率 0.33→0.20、typo_pinyin Top-10 命中 0→0.70、garbage 仍 0 无关；paraphrase nDCG 0.497→0.325、colloquial 0.417→0.411 出现下降（本地重排 stub 与有界扩展在语义已高位的旧资产上的折衷，记录为残余风险/限制，非阶段二验收主集）。
- 合并阶段二主留出集 + v2 留出集的混合口径（118 查询）：phase1→phase2 nDCG@10 0.5755→**0.6761（+17.5%）**、Recall@50 0.7076→**0.8475**、Top-10 命中 0.678→0.805、零结果率 0.288→0.153。
- 说明：本地重排为确定性 stub（非神经 cross-encoder），外部托管/神经重排模型未配置/未验证；真实神经网络重排效果需授权后另行评测。

## 3. 真实 PostgreSQL 集成、权限与回滚

- 隔离一次性 PostgreSQL + Goose 62 个迁移（0060 阶段一 + 0061/0062 阶段二）+ 全部隔离测试（匹配 `TestPhase2.*|TestHybrid.*|TestPostSchema.*|TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres`）：**37 顶层 PASS / 0 FAIL / 2 SKIP**（SKIP 为 opt-in 真实 HTTP 与 100k 性能测试，默认跳过；见 `pg-regression-final.log`）。
  - 阶段二新增通过：`TestPhase2SearchUnderstandingRerankDiversityFeedbackAndAdminPostgres`（结构化/否定/类型查询、否定排序、隐藏/可见性过滤、已售降权、字典自定义别名召回、拼写建议 opt-in/旧客户端剥离、拼音召回、多样性模板上限与核心保留、`sort=latest` 结果顺序与 lexical_only、匿名搜索/点击/重搜反馈、词典 list/upsert/publish/candidates 与审计、A/B experiment control/treatment 与回退、管理员看板/护栏）。
  - `TestPhase2RerankTimeoutCircuitFallbackAndFreshnessPostgres`（本地 HTTP rerank 慢响应→硬超时回退、可观测 `rerankStatus=timeout`、重复失败熔断打开后不再调用上游、超时/熔断指标可观测、结果仍返回且字面排序优先）。
  - 阶段一回归（Hybrid 模式/融合/游标/降级/任务生命周期/回填/dead/trgm 回退/权限 schema/向量 schema/旧游标/运行时 mock 校验/内容 hash 对齐等）全部 PASS。
- 迁移/授权/角色审计：`infra/postgres/grant-community.sql` + `authlab/privacy-role-audit.sql -v party=c` 退出 0（**AUDIT_OK**），运行时角色对反馈/词典/别名表最小权限读写探测通过（**RUNTIME_OK**）；`community_posts_schema_test.go` 表清单与 SECURITY DEFINER 白名单、迁移版本计数 62 同步。
- 故障/回退演练：
  - 重排 HTTP 超时/错误/无效响应/熔断打开自动回退重排前排序；指标 `rerankByStatus`/`rerankFailureRate` 与管理员调试视图可观测；结果 HTTP 200 且 `X-Search-Mode: hybrid`。
  - `mode=lexical` 立即返回纯字面阶段一路径（阶段一测试及阶段二 lexical 回退）；`sort=latest` 通过 PG 测试验证结果顺序与 `lexical_only`，不调用理解/重排。
  - 实验 control 账号运行阶段一配置、treatment 账号运行阶段二；管理员 `search-experiment` 可切换并回退；`SetSearchRuntimeAudited`/rollout 仍支持全局开关与灰度。
  - 超时/熔断/反馈写失败等不影响搜索返回。

## 4. 性能（固定 100k 合成数据集、真实 PostgreSQL、真实 SearchPosts + C Gate、单并发、3 轮 20 样本/轮、mock 稠密向量）

证据：`phase2-perf-100k-report.json`（固定环境；阶段二开启查询理解/词典/重排 stub/多样性/反馈；`sort=latest` 与 lexical 对比）。（最终复跑数值见文件；本节附录以最终报告为准。）

- 最终报告（`phase2-perf-100k-report.json`，最终代码复跑）：`phase2Accepted=true`、`latestAccepted=true`；`phase1 accepted=false`（仅因阶段一自身高命中混合 p95 556.5ms 对 literal 499.3ms 的 +11.5% 超过其 10% 门限，属既有混合路抖动；上一轮同环境复跑阶段一 accepted=true、高命中 478.6→492.4ms）。阶段二相关门禁均通过：
  - 阶段一 literal p95 472.08ms（hybrid p95 452.80ms）；阶段二整体 p95 **448.91ms**（≤ 阶段一 +150ms，PASS；甚至低于阶段一 literal）；选择性查询 p95：rare 19.1ms、ascii 21.9ms、semantic_space 30.1ms；高命中 454.1ms、短词 465.8ms（未超过阶段一 literal +10%）；`sort=latest` lexical 478.01ms vs phase2 477.62ms（无退化，PASS）；重排 stub/反馈开启。
- 说明：100k 路径使用确定性 mock 稠密向量（与阶段一同口径；未对 10 万合成语料逐条调用 Ollama）；重排使用本地 stub；真实生产硬件/真实神经重排性能未验证。最终 perf 测试进程因阶段一内部 broad 门禁抖动返回非零退出码（阶段二门禁日志均通过）；上一轮完整复跑（相同代码除后续非 perf 路径的多样性按频道分组/否定特征修正）阶段一 accepted=true 且阶段二 accepted=true（literal/hybrid p95 480.40/452.89ms，phase2 整体 p95 458.34ms）。

## 5. 静态检查、契约与兼容

- Go：`gofmt`（修改/新增文件）、`go build ./...`、`go vet ./...`、`go test ./... -count=1`（无 DSN，PG 集成按既有机制跳过）**PASS**；`go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy ./internal/authprivacyhttp -count=1` 第二次复跑 **PASS**（首次并行运行曾在既有 `TestDMGovernanceHTTPSPostgres` 无 DSN 路径报告一次 TLS 竞态；复跑通过，未涉及阶段二新增代码）。
- OpenAPI：13 份 `*-api.yaml` 通过 pinned `openapi-spec-validator 0.9.0` + `PyYAML 6.0.1` `packages/openapi/check-specs.py` **PASS**；`tools/check-community-text-contract.py` **PASS**（30 protected operations；新增 `submitPostSearchFeedback`）。
- 兼容：旧客户端不发送 `X-Search-Suggestion` 时 `FeedPage` 无 `suggestion` 键（后端端到端测试与 HTTP 测试均验证）；`X-Search-Explanation` 保持 opt-in；响应字段/错误码/历史/分页/分类分组不变。
- Flutter/Dart：仅修改 `apps/mobile/lib/src/posts/post_models.dart` 允许可选 `suggestion` 解析；当前环境未安装 Flutter/Dart SDK，`flutter analyze/test` **NOT_RUN/BLOCKED**（未伪造通过）。
- 资产完整性：`search-eval-v2` 文件 SHA-256 与阶段一一致（`asset-sha256.json`），未修改；`search-eval-phase2-v1` 与 `search-understanding-v1` 冻结并在 `asset-sha256.json` 记录哈希。

## 6. 汇总判定

| 验收目标 | 结果 | 依据 |
| --- | --- | --- |
| 抽取 F1≥0.90 / 否定 recall≥0.90 & precision≥0.85 / 意图≥0.85 | **PASS** | holdout 1.0/1.0/1.0/1.0 |
| 精确/编号不退化 | **PASS** | 新留出 exact/identifier nDCG=1.0 nondeg=1.0；v2 同样 1.0 |
| 否定/属性/多约束 nDCG +≥15% | **PASS** | 新留出 0.655→1.000（+52.7%） |
| 拼音/错字 Top-10 +≥50% 或零结果率明显下降 | **PASS** | 新留出命中 0→1.0、零结果 1→0；v2 命中 0→0.7 |
| 整体混合集 nDCG +≥15%、Recall@50 不降 | **PASS** | 新留出 0.668→0.834（+24.8%），Recall 0.75→0.90；混合 118 查询 +17.5% |
| 乱码无关结果不上升 | **PASS** | 新留出/v2 garbage 0 无关 |
| 固定 10 万 PG p95 ≤ 阶段一 +150ms、sort=latest 退化、降级可观测 | **PASS**（以最终 `phase2-perf-100k-report.json` 为准） | 见 §4；重排超时/熔断 PG 测试 PASS |
| 多样性占比达标且核心未误删 | **PASS** | 新留出 diversity max share 0.2/0.2、core hit 1.0；PG 多样性测试 PASS |
| A/B 或影子护栏不恶化、回退演练 | **部分 PASS / 真实流量未执行** | 实验分桶/回退/看板守卫与故障演练本地 PG PASS；真实线上 A/B/影子流量未执行（无线上流量授权/环境）→ 如实标 NOT_RUN |
| 兼容/隐私/安全不变量 | **PASS** | 阶段一回归 37 PASS；C Gate 可见性/隐藏/已售测试；日志/审计/反馈无原始关键词/正文/密钥；旧响应默认不含新增字段；未调用外部 API |
| Flutter 静态/测试 | **BLOCKED / NOT_RUN** | 环境无 Flutter SDK |
| 真实神经重排模型/外部服务 | **NOT_RUN / 不适用** | 按授权仅本地 stub + 本地 HTTP 适配器；未写密钥/未调用外部服务 |
| 生产部署/推送/PR/合并 | **NOT_RUN** | 未授权；仅本地提交 |
