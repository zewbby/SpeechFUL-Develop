# 评论发布事务锁顺序与 C Safety Gate 独立审查

- 用户授权包含本项实现和验证，以及向 SpeechFUL-Develop 的 `main` 提交 PR。
- 分支为 `codex/fix/comment-publication-account-lock-order`，基线为 `01def80bcff0532f9138cf0153d42ad05f092604`。产品差异摘自已验证提交 `f741e5f56809914b33fccd2852420e5dbfeeaabd`，按文件与来源提交的 Git blob 核对。

## 实现与验收

先解析通知收件账号，按与管理事务一致的 UUID 升序锁定账号。评论发布、通知资格和冻结检查在最终业务事务内完成。

## 验证

真实 PostgreSQL 竞态回归验证收件账号被占用时，发布事务在锁定 Gate 前等待。三级回复在等待期间遭遇 Gate 冻结，任务保持待发布且通知未写入。独立 AI 复核确认双账号顺序与管理事务一致。

## 交付状态

实现完成。本地验证通过。GitHub Actions 记录当前 PR 的检查结果。另一路径的评论点赞通知仍存在类似锁顺序风险。独立 AI 审查已完成，GitHub 成员审批待定。
