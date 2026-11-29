# RELEASE-V1.3.3-20261129 — SpeechFUL Android v1.3.3

- 常规模式，由当前 Session 维护。分支 `codex/build/release-v1-3-3-20261129`，Worktree `D:/SpeechFUL/.worktrees/release-v1.3.3`。
- 用户授权合并 #46，并将 v1.3.2 之后合入主线的改动打包并正式发布为 v1.3.3。
- 上个发布标签 `v1.3.2@eb24f3cfcd8bee6706e37a2b34b0e5fa9b33ec63`，对应主线基线 `a20a45e`。本次主线基线 `fb1878766425a852b765a66fdeed6faa5b21219a`，包括 #36、#37、#38、#39、#40、#41、#43、#44、#46。#40 撤回 #39，发布以主线最终状态为准。
- Android ARM64 试用包为 `1.3.3+2026112901`。沿用 v1.3.2 的安装包名、签名和试用入口。关于页采用 #37 定稿文案。服务端改动随源码标签收录，交付范围为 Android Release。
- 基线已合并，签名构建与 GitHub Latest 发布待验证。

## 验证与发布

| 项目 | 结果与证据 |
| --- | --- |
| #46 合并 | PASS，[PR #46](https://github.com/zewbby/SpeechFUL-Develop/pull/46) 的 11 个工作流成功。Squash 提交源码树与被测 head `d079c7072a4555512e8088a3f1d0d17a1e109ce3` 一致。 |
| Windows Flutter 3.47.5 | 被测 PR 源码树上 `flutter analyze --no-pub` 零问题，`flutter test --no-pub --concurrency=4 --reporter expanded` 1,413 PASS、4 SKIP。 |
| Android APK 与 GitHub Latest | 构建、签名、版本包名、ABI 和下载摘要待核对。 |
| 真机 | NOT_RUN。 |
