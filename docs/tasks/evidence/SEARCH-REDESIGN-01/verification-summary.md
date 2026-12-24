# SEARCH-REDESIGN-01 复核返工与本地 bge-m3 真实模型验证摘要（2026-12-24）

被测代码：分支 `codex/feat/search-redesign`，基线 `aa6411c`；前序实现 `ba9081e`、`208b925`，首轮返工 `67bca59`、`f6d0357`，本轮遗留项修复提交 `0f1797fca53576a51e9603eec07657fba332fe7f`；本地 bge-m3 真实模型评测/端到端提交 `57dbfaf55a6f2917a59bd00b189a84889889e159`（本摘要与任务记录随后的 docs 提交）。
环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（一次性私有库、私有 socket）；Goose v3.22.1（`/mnt/e/Hnuhole-env/linux/bin/goose`）；Flutter 3.47.5 / Dart 3.13.4；Python PyYAML 6.0.1 + openapi-spec-validator 0.9.0。

## Go 格式/构建/静态检查/单元与竞态

- 修改/新增 Go 文件 `gofmt -l`：无输出（PASS）。
- `go build ./...`、`go vet ./...`：PASS。
- `go test ./... -count=1`（WSL，无 DSN；PG 集成测试按既有机制跳过）：PASS。
- `go test -race ./internal/searchrelevance ./internal/posts -count=1`：PASS。
- 新增单测：`TestEmbeddingServiceClearCacheSameQueryMiss`、`TestSignIndexCoarseTopIDsAndFallback`、`TestHybridPerfAcceptanceGate`、`TestValidateForEnvironmentAndWorkerGate`（更新为非 dev/test 拒绝 mock 残留）、`TestEvalEmbeddingCacheBatchingAndQueryReuse` PASS；`57dbfaf` 后 `go test ./... -count=1` PASS。

## 真实 PostgreSQL 搜索/模式/权限回归

命令（在 `services/api`，WSL，PATH 含 `/usr/lib/postgresql/16/bin` 与 `/usr/lib/go-1.22/bin`）：

```sh
FEED_GOOSE=/mnt/e/Hnuhole-env/linux/bin/goose \
FEED_TEST_PATTERN='^(TestHybrid.*|TestPostSchema.*|TestFeedPostSearch.*|TestRealHTTPSPostSearch.*)$' \
sh authlab/run-feed-isolated.sh
```

结果：**44 个顶层测试 PASS / 0 FAIL / 4 SKIP**（含子测试共 74 PASS；`run-feed-isolated.sh` 默认 `FEED_TEST_RACE=1`，启用 `-race`）。SKIP 为 2 个 opt-in 性能测试（`TestHybridSearchPerformancePostgres`、`TestFeedPostSearchDocumentsPerformancePostgres`）与 2 个未编译 Dart 探针（`TestRealHTTPSPostSearchDartPostgres`、`TestRealHTTPSPostSearchDocumentsDartPostgres`）。
覆盖新增：`TestHybridRuntimeEnableRejectsMockOutsideDevPostgres`（启动拒绝 mock 残留；运行时 `SetSearchRuntime`/`SetSearchRuntimeAudited` 拒绝 mock 且不修改开关、不配置向量表、不写审计）、`TestHybridFaultInjectionAndRollbackDrillsPostgres`（7 个演练子测试全部 PASS）、全部既有 `TestHybrid*`/`TestPostSchema*`/`TestFeedPostSearch*`/`TestRealHTTPSPostSearch*`。
证据：`drill-report.json`（本地故障注入/回滚演练结果）。

## 角色审计与正式 Goose 全量迁移

- `goose -dir migrations postgres <disposable-dsn> up`（Goose v3.22.1）：59 个迁移文件全部 up，`goose_db_version` 计数 59，PASS。
- `psql ... -f infra/postgres/grant-community.sql`：PASS。
- `psql ... -v party=c -f authlab/privacy-role-audit.sql`：退出码 0（无异常；含新增 5 表、任务列级 UPDATE、2 个序列、私有/可执行函数清单），PASS。

## OpenAPI 与契约

- `PYTHONPATH=<pinned-python-validation> python3 packages/openapi/check-specs.py`：13 份 `*-api.yaml` 全部 **OpenAPI/contract passed**。
- `PYTHONPATH=<pinned-python-validation> python3 tools/check-community-text-contract.py`：**PASS（29 protected operations）**。

## Flutter/Dart

- `flutter pub get --enforce-lockfile` / 基线 worktree `flutter pub get --offline`：PASS。
- `flutter analyze --no-pub`：PASS（No issues found）。
- `flutter test --no-pub test/post_models_test.dart test/post_search_test.dart`：**31 项 PASS**。
- 完整套件 `flutter test --no-pub`：**FAIL**；当前分支 **1244 passed / 4 skipped / 172 failed**；同环境基线 `aa6411c` **1242 passed / 4 skipped / 173 failed**（同属存储不可用/夹具超时环境失败）。详见 `flutter-full-suite-comparison.md`。完整套件仍需在具备完整存储/设备环境的主机复验。

## 离线评测、合成性能工具与真实 PostgreSQL 100k 性能

- `go run ./cmd/search-eval -assets testdata/search-eval -out ...`：PASS（本地 mock 稠密向量）。总体 nDCG@10 `0.3333→0.4013`，Recall@50 `0.3333→0.4600`，MRR@10 `0.3333→0.3828`，exact/identifier 精确不退化率 `1.0`，garbage 零结果率 `1.0`；ANN Recall@50：小语料 `0.9999`、100k 合成语料 `0.9517`（≥0.95）。报告：`offline-eval-report.json`。
- `go run ./cmd/search-perf -docs 100000 -rounds 3 -dim 1024 -out ...`：工具口径 PASS；字面 p95 `6.91ms`，缓存命中 p95 `50.56ms`，冷缓存 p95 `53.20ms`，ANN Recall@50 `0.9517`（固定 100k 合成召回查询集）。报告：`perf-100k-report.json`。仅合成内存工具，不代表真实 SQL。
- 真实 PostgreSQL 100k 三轮 20 样本/轮（`SEARCH_HYBRID_PERF=1 SEARCH_HYBRID_PERF_ROWS=100000 SEARCH_HYBRID_PERF_OUTPUT=...hybrid-perf-100k-report.json`，真实 `SearchPosts`+C Gate，mock 稠密向量）：**accepted=true，PASS**；同查询缓存命中/冷缓存（每个冷样本前清空进程内查询向量缓存，关键字不变）均达标，详见 `hybrid-perf-100k-report.json` 与任务记录表格。

## 本地 bge-m3 真实模型验收（2026-12-24）

- 本地 Ollama v0.40.25（WSL 非 root，`/home/hnuhole/.local/ollama/bin/ollama`，PID 138514，`127.0.0.1:11434`）加载 `bge-m3:latest`（RTX 2060 SUPER GPU，VRAM 664MB）；OpenAI 兼容端点 `POST /v1/embeddings` 返回 **1024 维**、范数约 1 的向量；原始响应检查无敏感信息。证据：`real-bge-m3-ollama-install.md`、`real-bge-m3-http-latency.json`。首次冷加载约 43.9s；预热后 20 次单查询 p50 11.28ms / p95 25.17ms，16 条批量 157–175ms。
- `cmd/search-eval` 支持 `-embedding-client http|mock`、`-embedding-endpoint`、`-embedding-model`、`-embedding-dimension` 及融合参数覆盖；评估缓存批量预加载文档/查询；真实 HTTP 模式下 100k 合成大语料 ANN 使用 mock 近似并显式标记 `mock-local-approximation`，不逐条调用 Ollama；mock 模式回归结果与既有 `offline-eval-report.json` 完全一致。
- 真实模型校准（仅 calibration 90 查询）：`maxCosineDistance` 扫参 0.25–0.80，冻结 `D_max=0.45`（校准集总体 nDCG@10 最高 0.5106，exact/identifier 不退化=1，garbageBadRate=0，Recall@50=0.6444 > 基线 0.3333）；权重/RRF k 扫参保留默认等权/`k=60`。证据：`real-bge-m3-calibration-sweep.json`、`real-bge-m3-calibration.json`、`real-bge-m3-calibration-record.md`。
- 冻结参数后留出集 60 查询验收：总体 nDCG@10 `0.3333→0.4767`、nDCG@20 `0.3333→0.4997`、Recall@50 `0.3333→0.6500`、MRR@10 `0.3333→0.4484`；paraphrase/colloquial nDCG@10 `0→0.4707/0.3895`、Recall@50 `0→0.90/1.0`；exact/identifier nDCG@10/Recall@50 均 1.0、不退化率 1.0；garbageBadRate=0；零结果率 0.667→0.35；semCount 均值 5.52；typo_pinyin 仍为 0（阶段二范围）。真实模型小语料 ANN Recall@50 `0.999867`（HTTP 真实 bge-m3，120 文档/150 固定查询）；大语料 `0.951667` 明确标记为 mock 近似。证据：`real-bge-m3-holdout.json`。
- 真实 HTTP PostgreSQL 端到端（`TestHybridRealHTTPEmbeddingEndToEndPostgres`）：3 个 worker HTTP 向量任务写回，embedding/i8/i16/sign 字节数 4096/1024/2048/128 正确，`SearchPosts` 返回 `hybrid`、语义候选 1、语义命中 1 条，约 38ms；不可达端口 `lexical_fallback/embedding_error`、慢 stub 超时 `lexical_fallback/embedding_timeout` 全部 PASS。证据：`real-http-e2e-report.json`。

## 未执行 / 阻塞

- 本地 bge-m3 真实模型验收：**PASS**（本地 Ollama + 1024 维；校准/留出/真实 HTTP 端到端）；注意冷加载约 43.9s 超过配置最大超时 5s，启用前需预热/保持 keep-alive；100k 真实模型逐条 embedding 未执行（性能路径按要求使用 mock 稠密向量）。
- 外部托管 Embedding 供应商合规/外部供应商故障演练：**不适用、未执行**（2026-12-24 用户决定改用本地 Ollama；未配置/未访问外部托管 API，未使用桌面 OpenCode Key）。本地 stub 7 项演练与本地 Ollama HTTP 失败降级均已 PASS（`drill-report.json`、`real-http-e2e-report.json`）。
- 完整 Flutter 套件：**FAIL（基线同样失败，环境/既有存储问题）**，需在具备完整存储/设备环境的主机复验。
- 生产部署、合并、推送：NOT_RUN（按授权边界仅本地提交）。
