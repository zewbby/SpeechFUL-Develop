# SEARCH-REDESIGN-01 返工验证摘要（2026-12-22）

被测提交：`67bca59fd070d3b924f0fb05167756d6457ed93b`（分支 `codex/feat/search-redesign`，基线 `aa6411c`）。
环境：WSL2 Ubuntu 24.04；Go 1.22.2；PostgreSQL 16.16（一次性私有库、私有 socket）；Goose v3.22.1（`/mnt/e/Hnuhole-env/linux/bin/goose`）；Flutter 3.47.5 / Dart 3.13.4；Python PyYAML 6.0.1 + openapi-spec-validator 0.9.0。

## Go 构建/静态检查/单元与竞态

- `gofmt`（修改/新增 Go 文件）、`go build ./...`、`go vet ./...`：PASS。
- `go test ./... -count=1`（WSL，无 DSN；PG 集成测试按既有机制跳过）：PASS。
- `go test -race ./internal/searchrelevance ./internal/posts -count=1`：PASS。

## 真实 PostgreSQL 搜索/模式/权限回归

命令（在 `services/api`）：

```sh
FEED_GOOSE=/mnt/e/Hnuhole-env/linux/bin/goose \
FEED_TEST_PATTERN='^(TestHybrid.*|TestPostSchema.*|TestFeedPostSearch.*|TestRealHTTPSPostSearch.*)$' \
sh authlab/run-feed-isolated.sh
```

结果：**64 PASS / 0 FAIL / 2 SKIP**（2 项 Dart 探针因未编译探针按既有逻辑 SKIP）；`go test -race` 启用。
覆盖：`TestHybrid*`（模式/融合/游标、降级、任务 A→B/僵尸/dead/删除、回填、schema 权限、trgm fallback、管理员审计、关闭开关、Unicode 一致性、identifier 收窄、revision 初始化、真实 100k 性能测试默认 SKIP）、全部 `TestPostSchema*`（含 party inventory 与受限角色权限）、既有 `TestFeedPostSearch*`、`TestRealHTTPSPostSearchHistoryPostgres`、`TestRealHTTPSPostSearchDocumentsPostgres`。

## 角色审计与正式 Goose 全量迁移

- `goose -dir migrations postgres <disposable-dsn> up`：全量 60 个迁移 PASS（Goose v3.22.1）。
- `psql ... -f infra/postgres/grant-community.sql`：PASS。
- `psql -v party=c ... -f authlab/privacy-role-audit.sql`：**PASS（`ROLE_AUDIT_PASS`）**，含新增 5 表、任务列级 UPDATE、2 个序列与私有/可执行函数清单。

## OpenAPI 与契约

- `PYTHONPATH=<pinned-python-validation> python3 packages/openapi/check-specs.py`：13 份 `*-api.yaml` 全部 **OpenAPI/contract passed**（含新增 `moderation-api.yaml` 搜索管理接口）。
- `PYTHONPATH=<pinned-python-validation> python3 tools/check-community-text-contract.py`：**PASS（29 protected operations）**。

## Flutter/Dart

- `flutter pub get --enforce-lockfile`：PASS。
- `flutter analyze --no-pub`：PASS（No issues found）。
- `flutter test --no-pub test/post_models_test.dart test/post_search_test.dart`：**31 项 PASS**（含新增可选 `explanation` 解析/拒绝私有字段测试）。
- `flutter test --no-pub`（完整套件）：**FAIL（71 项失败）**，失败集中于 `Business storage unavailable`（SQLite/文件存储不可用）与合成夹具超时；未以基线复跑证明完全独立，需在具备完整存储/设备环境的主机复验。

## 离线评测与性能

- `go run ./cmd/search-eval -assets testdata/search-eval -out ...`：PASS（本地 mock 稠密向量）。总体 nDCG@10 `0.3333→0.4013`，Recall@50 `0.3333→0.4600`，exact/identifier 精确不退化率 `1.0`，garbage 零结果率 `1.0`，ANN Recall@50：小语料 `0.9999`、100k 合成语料 `0.9517`。报告：`offline-eval-report.json`。
- `go run ./cmd/search-perf -docs 100000 -rounds 3 -dim 1024 -out ...`：工具口径 PASS；字面 p95 `5.77ms`，缓存命中 p95 `33.17ms`，冷缓存 p95 `32.15ms`，ANN Recall@50 `0.9517`（固定 100k 合成召回查询集）。报告：`perf-100k-report.json`。仅合成内存工具，不代表真实 SQL。
- 真实 PostgreSQL 100k 三轮（`SEARCH_HYBRID_PERF=1 SEARCH_HYBRID_PERF_ROWS=100000 ... -run TestHybridSearchPerformancePostgres`）：**相对目标 FAIL**，选择性查询绝对 p95 ≤100ms 与冷缓存预算 PASS；详见 `hybrid-perf-100k-report.json` 与任务记录表格。

## 未执行 / 阻塞

- 真实 Embedding 供应商合规与真实模型校准：BLOCKED（仅使用本地 mock/stub）。
- 真实故障注入（超时/500/断网/Redis 故障/预算耗尽）与回滚演练：NOT_RUN（单测覆盖超时/错误/熔断/预算/缓存损坏/降级）。
- 生产部署、合并、推送：NOT_RUN（按授权边界仅本地提交）。
