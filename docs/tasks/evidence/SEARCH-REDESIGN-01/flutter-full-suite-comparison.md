# Flutter 完整套件基线对照（2026-12-22）

环境：WSL2 Ubuntu 24.04；Flutter 3.47.5 / Dart 3.13.4；同一主机、同一 pub cache；基线 worktree `aa6411c`（当前分支基线提交）与 `codex/feat/search-redesign` 工作区分别执行。

## 命令

```sh
cd apps/mobile
flutter pub get --offline          # 基线 worktree；当前工作区已有 .dart_tool
flutter analyze --no-pub
flutter test --no-pub test/post_models_test.dart test/post_search_test.dart
flutter test --no-pub              # 完整套件
```

## 结果

| 对象 | 聚焦搜索模型/搜索测试 | 完整 `flutter test --no-pub` | 失败特征 |
| --- | --- | --- | --- |
| 当前分支工作区（含本阶段改动） | `flutter analyze` PASS；31 项全部 PASS | **FAIL：1244 passed / 4 skipped / 172 failed** | 58 处 `Business storage unavailable`；29 处超时（TimeoutException/timed out）；其余为依赖加密 SQLite/文件存储的既有夹具 |
| 基线 `aa6411c` worktree | 同一搜索测试未新增本阶段用例；既有模型测试通过 | **FAIL：1242 passed / 4 skipped / 173 failed** | 58 处 `Business storage unavailable`；28 处超时；失败测试名单高度重合 |

结论：完整 Flutter 套件失败在未包含本阶段改动的基线提交 `aa6411c` 上同样存在（173 项，当前 172 项），属于当前无头/存储环境（SQLite/文件存储不可用、合成夹具超时）的既有环境失败，不是本阶段搜索改动引入；搜索相关的 Dart 模型/解析测试与 `flutter analyze` 通过。完整套件仍需在具备完整存储/设备环境的主机复验。
