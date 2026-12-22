# SEARCH-REDESIGN-01 复核返工验证摘要（2026-12-22）

被测代码：分支 `codex/feat/search-redesign`，基线 `aa6411c`；前序实现 `ba9081e`、`208b925`，首轮返工 `67bca59`、`f6d0357`，本轮遗留项修复提交 `0f1797fca53576a51e9603eec07657fba332fe7f`（本摘要与任务记录随后的 docs 提交）。
环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（一次性私有库、私有 socket）；Goose v3.22.1（`/mnt/e/Hnuhole-env/linux/bin/goose`）；Flutter 3.47.5 / Dart 3.13.4；Python PyYAML 6.0.1 + openapi-spec-validator 0.9.0。

## Go 格式/构建/静态检查/单元与竞态

- 修改/新增 Go 文件 `gofmt -l`：无输出（PASS）。
- `go build ./...`、`go vet ./...`：PASS。
- `go test ./... -count=1`（WSL，无 DSN；PG 集成测试按既有机制跳过）：PASS。
- `go test -race ./internal/searchrelevance ./internal/posts -count=1`：PASS。
- 新增单测：`TestEmbeddingServiceClearCacheSameQueryMiss`、`TestSignIndexCoarseTopIDsAndFallback`、`TestHybridPerfAcceptanceGate`、`TestValidateForEnvironmentAndWorkerGate`（更新为非 dev/test 拒绝 mock 残留）PASS。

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

## 未执行 / 阻塞

- 真实 Embedding 供应商合规与真实模型校准：**BLOCKED**（仅使用本地 mock/stub，未访问外部 API）。
- 真实外部供应商故障注入：**BLOCKED**（未配置外部端点/密钥）；本地 stub 的超时/500/网络失败/缓存故障/预算耗尽/全局与请求级回滚演练已 PASS（`drill-report.json`）。
- 完整 Flutter 套件：**FAIL（基线同样失败，环境/既有存储问题）**，需在具备完整存储/设备环境的主机复验。
- 生产部署、合并、推送：NOT_RUN（按授权边界仅本地提交）。
