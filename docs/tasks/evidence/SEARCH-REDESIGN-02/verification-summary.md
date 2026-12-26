# SEARCH-REDESIGN-02 阶段二验证摘要（2026-12-26 复核返工后）

被测代码：分支 `codex/feat/search-understanding-rerank`，基线 `origin/main` @ `0c0f4c7`（阶段一 PR #57）；首轮实现 `5987991`；复核返工提交见任务记录/最终报告。**未 push、未建 PR、未合并、未部署**；未访问外部托管模型 API、未写入密钥；重排验收仅本地确定性 cross-encoder stub 与本地 `httptest` HTTP 适配器，100k 性能使用 mock 稠密向量 + 本地 stub，明确不代表真实神经模型效果/性能。

环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（隔离一次性私有库、私有 socket）；本地 Ollama 0.40.25 + `bge-m3:latest`（`127.0.0.1:11434/v1`，1024 维）；pinned Python venv（PyYAML 6.0.1 + openapi-spec-validator 0.9.0）。

## 1. 查询理解冻结标注集与独立去同源标注集

- 主标注集：`services/api/testdata/search-understanding/`（`search-understanding-v1`，150 条：calibration 90 / holdout 60，生产归一化后互不重叠；manifest SHA 校验）。
- 独立标注集：`services/api/testdata/search-understanding-independent/`（`search-understanding-independent-v1`，50 条：25/25，独立手写措辞与新边界，未用于规则调参；保留真实错误，不追求 100% 自证）。
- 命令：`go run ./cmd/search-understanding-eval -assets=<dir> -out <json>`。

| 指标 | 目标 | 主集 calibration(90) | 主集 holdout(60) | 独立集 calibration(25) | 独立集 holdout(25) | 结果 |
| --- | --- | ---: | ---: | ---: | ---: | --- |
| 结构化抽取 F1 | ≥0.90 | 1.0000 | 1.0000 | 0.976 | 0.976 | **PASS** |
| 否定 precision | ≥0.85 | 1.0000 | 1.0000 | 1.000 | 1.000 | **PASS** |
| 否定 recall | ≥0.90 | 1.0000 | 1.0000 | 1.000 | 1.000 | **PASS** |
| 意图分类准确率 | ≥0.85 | 1.0000 | 1.0000 | 0.960 | 0.960 | **PASS** |

独立集残余差异（如实保留）：`宿舍` 未作为结构化楼栋抽取、`大二下` 非完整“下学期”词、`只收/只想要` 未命中求购意图、`研一新生` 同时命中研究生/新生年级。证据：`understanding-report.json`、`understanding-independent-report.json`。

## 2. 搜索效果离线评测（本地 Ollama bge-m3，1024 维，maxCosineDistance=0.45）

资产：
- 阶段一 `services/api/testdata/search-eval`（`search-eval-v2`）原始数据未改；manifest LF 规范化哈希与加载器校验一致。
- 阶段二 `services/api/testdata/search-eval-phase2`（`search-eval-phase2-v2`，131 文档 / 144 查询，calibration 86 / holdout 58；生成器修复中文 rune 切片，无 `U+FFFD`；manifest 哈希更新）。
- 合并冻结 `services/api/testdata/search-eval-combined-v1`（251 文档 / 117 唯一 holdout 查询；合并阶段一 v2 + phase2-v2 留出查询，1 个同文本重复查询合并 qrels；跨资产 calibration/holdout 归一化冲突通过仅合并 holdout 规避；`cmd/search-eval-combine` 可复算）。
- `LoadEvalAssets` 现在校验 manifest SHA-256（LF 规范化）并用生产 `normalizePhase2` 校验跨 split 文本不重叠；篡改/缺失/重叠会拒绝加载。

最终模型结果：

| 数据集/切片 | 查询数 | nDCG@10 阶段一→阶段二 | Recall@50 | Top-10 命中率 | 零结果率 | acceptance |
| --- | ---: | --- | --- | --- | --- | --- |
| phase2-v2 calibration | 86 | 0.617 → **0.800（+29.7%）** | 0.74 → 0.88 | 0.78 → 0.90 | 0.26 → 0.12 | **allPass=true** |
| phase2-v2 holdout | 58 | 0.668 → **0.850（+27.2%）** | 0.75 → 0.88 | 0.76 → 0.90 | 0.24 → 0.12 | **allPass=true** |
| 阶段一 v2 holdout 回归 | 60 | 0.486 → **0.570（+17.3%）** | 0.67 → 0.83 | 0.60 → 0.73 | 0.33 → 0.17 | **allPass=true** |
| combined-v1 holdout | 117 | 0.530 → **0.654（+23.3%）** | 0.71 → 0.85 | 0.68 → 0.80 | 0.29 → 0.15 | **allPass=true** |

phase2-v2 holdout 类别细分：
- exact 8：nDCG 1.000→1.000，nondeg=1.0；identifier 8：1.000→1.000，nondeg=1.0。
- negation_attribute 10：**0.655→1.000（+52.7%）**，命中/Recall=1.0。
- typo_pinyin 8：nDCG 0.000→**0.828**，Top-10 命中 **0→0.88**，零结果 **1.0→0.12**（移除“周末→期末”等误纠后仍达标）。
- paraphrase 8：0.921→**0.967**；colloquial 8：0.965→0.965（下降已修复）；garbage 6：badRate=0；diversity 2：max template/author share **0.2/0.2**，core hit=1.0。
- 小语料 ANN Recall@50=1.0（calibration/holdout 均含 `-skip-ann=false`）。

阶段一 v2 holdout 回归：
- exact/identifier 1.000→1.000；paraphrase **0.497→0.497**（不再下降）；colloquial **0.417→0.417**（不再下降）；typo_pinyin nDCG 0→0.505、Top-10 命中 0→0.90、零结果 1→0；garbage badRate 0；overall +17.3%、Recall 0.67→0.83、`acceptance.allPass=true`。
- 合并 117 留出：exact/identifier 1.0；negation 0.655→1.000；typo Top-10 0→0.83；paraphrase 0.597→0.591（-0.006 轻微观测差异）、colloquial 0.450→0.527；overall +23.3%、allPass=true。

说明：重排器为本地确定性 stub（非神经交叉编码器），外部模型/真实神经重排未配置/未验证；上述收益不能解读为真实 Cross-Encoder 模型效果。证据：`phase2-real-bge-m3-calibration.json`、`phase2-real-bge-m3-holdout.json`、`v2-assets-holdout-phase2.json`、`phase2-combined-holdout.json`。

## 3. 真实 PostgreSQL 集成、权限与回滚

隔离一次性 PostgreSQL + Goose 62 迁移 + 隔离回归模式 `^(TestPhase2.*|TestHybrid.*|TestPostSchema.*|TestModerationLifecycleCommonCStartupWithoutFeaturesPostgres)$`（`FEED_TEST_RACE=0`）：**41 顶层 PASS / 0 FAIL / 2 预期 SKIP**（19 子测试 PASS；SKIP 为 opt-in 真实 HTTP 与 100k 性能测试）。

新增/覆盖的复核场景：
- `TestPhase2ReviewBackfillPinyinParityAndRetentionPostgres`：SQL/Go 拼音 8 组样例一致（含 ASCII/数字/未知汉字/繁体/emoji/空格）；回填锁冲突返回 -1 且游标不动、partial batch 不 ready、尾部 ready；词典发布重置 ready；45 天前反馈被保留期清理而近期保留。
- `TestPhase2ReviewCursorRerankTimeoutCircuitAndFreshnessBucketPostgres`：页1 重排成功后缓存命中翻页成功；缓存过期但上游结果一致仍成功；缓存过期后超时/熔断使 `SearchRankBinding` 变化，继续翻页返回 `CURSOR_INVALID`（不静默换排序）。
- `TestPhase2ReviewFreshnessBucketCursorInvalidPostgres`：同桶内锚点稳定、跨 2 秒时间桶翻页返回 `CURSOR_INVALID`。
- `TestPhase2ReviewDiversityBeyondTopNAsyncFeedbackAndLockPostgres`：`rerankTopN=8` 下 10 个模板候选（不同作者）+核心保留+售出候选在 topN 外仍受模板上限/状态降权（debug 可见 `closed_status`）；对反馈表持 `ACCESS EXCLUSIVE` 锁时搜索响应 <400ms 返回，释放后异步 writer 写入事件。
- 首轮阶段二 PG 测试增强：词典发布重置 ready 后显式 `RefreshSearchAliasDocuments` 回填；文档含别名“专属微积分”，查询标准词“专属高数”或别名“专属数学”均经 `alias_key`/`alias_text` 双向召回。
- 首轮回归：否定/已售/隐藏/C Gate、建议 opt-in 与旧客户端剥离、拼音召回、多样性/核心、`sort=latest`、A/B control/treatment/回退、看板/护栏、慢响应硬超时/熔断/刷新后恢复、阶段一 Hybrid/游标/降级/任务/回填/权限等全部 PASS。
- 权限/审计：Goose v3.22.1 全量 **62** 迁移成功；`infra/postgres/grant-community.sql` 应用成功；`authlab/privacy-role-audit.sql -v party=c` 通过（**AUDIT_OK**）；runtime 角色实际探测 `SELECT/INSERT/DELETE` 反馈事件（事务回滚）与查询别名/词典表通过（**RUNTIME_OK**）。`TestPostSchemaRestrictedRuntimePrivilegesPostgres` PASS。
- 故障/回退：重排超时/错误/无效/熔断/配额拒绝回退、`mode=lexical`、`sort=latest`、实验/请求级/全局回退、反馈写失败/队满丢弃不影响搜索均本地验证 PASS。真实线上流量 NOT_RUN。

证据：`docs/tasks/evidence/SEARCH-REDESIGN-02/pg-regression-final.log`（本地忽略日志，不提交）；命令与脚本见任务记录/运行说明。

## 4. 性能（固定 100k 合成数据集、真实 PostgreSQL、真实 SearchPosts + C Gate、单并发、3 轮 20 样本/轮、mock 稠密向量 + 本地重排 stub）

证据：`phase2-perf-100k-report.json`（含 1620 条逐样本 `rawSamples`；测试增加每类 `runtime.GC()` 卫生以降低跨类 GC 抖动，不修改验收阈值）。

最终复跑结果（`TestHybridSearchPerformancePostgres` PASS，耗时 687.60s）：
- `accepted=true`、`phase2Accepted=true`、`latestAccepted=true`；`rawSamples=1620`（阶段一 literal/hit/miss + 阶段二 hit/miss + latest lexical/phase2 全量逐样本）。
- 阶段一整体 p95：literal **486.06ms**、cache hit **432.10ms**、cache miss **435.76ms**；分项：selective_rare literal/hit 12.86/28.00ms、selective_ascii 12.37/25.91ms、high_hit 587.78/461.28ms（hit ≤ literal×1.10，PASS）、short 477.18/432.10ms（hit ≤ literal×1.10，PASS）、semantic_space 6.91/25.24ms。
- 阶段二整体 p95：hit **440.05ms**、miss **441.20ms**（hit ≤ max(阶段一 literal 486.06, hit 432.10)+150=636.06ms，PASS；且低于阶段一 literal）；分项：phase2 selective_rare 33.89ms、selective_ascii 40.65ms、semantic_space 24.29ms、high_hit 446.10ms、short 443.96ms。
- `sort=latest`：lexical p95 **458.84ms** vs phase2 p95 **454.93ms**（≤ lexical×1.10+2ms，PASS），顺序与 lexical-only 结果一致。
- 本轮使用 mock 稠密向量 + 本地 stub + 异步反馈开关；不代表真实神经模型/生产硬件性能。性能复跑在全部性能相关生产代码改动完成后进行；其后仅补充了一处 C-Gate 补充召回拼音首字母校验分支（要求 `PinyinTokens`，本性能 5 类查询均未触发，不进入性能路径），随后完成 gofmt、单元/竞态、PG 全量回归与角色审计在最终提交上的复跑。

## 5. 静态检查、契约与兼容

- Go：`gofmt -l` 修改/新增文件无输出；`go vet ./...` 通过；`go test ./... -count=1` 通过；`go test -race ./internal/searchrelevance ./internal/posts ./internal/authprivacy ./internal/authprivacyhttp -count=1` 通过（见本地忽略日志 `go-race.log`）。
- OpenAPI：13 份 `*-api.yaml` 通过 pinned `openapi-spec-validator 0.9.0`/PyYAML 6.0.1（13/13 PASS）；`tools/check-community-text-contract.py` PASS（30 protected operations）。
- 兼容：旧客户端缺省无 `suggestion`；`X-Search-Suggestion` 只在搜索路由校验；`X-Search-Explanation` 保持 opt-in；响应/错误码/历史/分页/分类分组不变；`SearchRankBinding` 仅新混合游标携带，旧 lexical 游标兼容。
- Flutter/Dart：仅 `apps/mobile/lib/src/posts/post_models.dart` 允许可选 `suggestion` 解析；环境无 Flutter/Dart SDK，**analyze/test NOT_RUN/BLOCKED**，未伪造通过。
- 资产完整性：`search-eval-v2` 原始内容未改，manifest LF SHA 校验一致；`search-eval-phase2-v2` 无 U+FFFD 且哈希冻结；`search-eval-combined-v1`、`search-understanding-independent-v1` 冻结并记录在 `asset-sha256.json`。

## 6. 汇总判定

| 验收目标 | 结果 | 依据 |
| --- | --- | --- |
| 抽取 F1/否定/意图 | **PASS** | 主集恒 1.0；独立集 holdout 0.976 / 1.0 / 0.96，非自证 |
| 精确/编号不退化 | **PASS** | 三个留出集 nDCG=1.0 nondeg=1.0 |
| 否定/属性/多约束 +≥15% | **PASS** | 新留出 +52.7%；合并 +52.7% |
| 拼音/错字 Top-10/零结果 | **PASS** | 新留出 0→0.88 / 1→0.12；v2 0→0.90 / 1→0；合并 0→0.83 |
| 整体 nDCG +≥15%、Recall 不降、v2 回归 | **PASS** | 新留出 +27.2%；v2 +17.3% allPass；合并 +23.3%；paraphrase/colloquial 不再下降 |
| 乱码无关结果不上升 | **PASS** | 三资产 garbage badRate 0 |
| 固定 10 万 PG p95 与 sort=latest | **PASS** | `accepted=true`、`phase2Accepted=true`、`latestAccepted=true`；阶段一 literal 486.06 / hit 432.10ms；阶段二 hit 440.05ms；latest lexical 458.84 vs phase2 454.93ms；rawSamples=1620 |
| 多样性占比/核心保留（含 >topN） | **PASS** | 新留出 0.2/0.2 core 1.0；PG >topN 测试 PASS |
| A/B/护栏/回退 | **部分 PASS / 真实线上 NOT_RUN** | 本地 PG 通过；线上流量未执行 |
| 兼容/隐私/安全 | **PASS** | PG 41 PASS、C Gate 测试、无原始查询/正文/密钥、外部 API 未调用 |
| Flutter/真实神经重排/部署 | **BLOCKED/NOT_RUN/未执行** | 无 SDK/未授权/仅本地提交 |
