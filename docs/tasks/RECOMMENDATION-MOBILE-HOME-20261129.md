# RECOMMENDATION-MOBILE-HOME-20261129 — App 首页推荐接入与容量过期修复

- 模式：常规
- 负责人／状态维护人：当前 Session
- 执行 Session（指挥模式）：无
- 分支／Worktree／PR：`codex/feat/recommendation-mobile-home`；`E:/speechful-recommendation-mobile`；基线 `develop/main@01def80bcff0532f9138cf0153d42ad05f092604`（Merge PR #45，含 #43 推荐算法、#45 推荐后端与 #46）；已按用户授权推送至 `develop` 远端（`zewbby/SpeechFUL-Develop`）；PR 未创建
- 本轮规则版本（指挥模式）：不适用
- 授权依据与边界：用户 2026-11-29 指令：基于最新 main 新建任务分支，实现 App 首页推荐接入、容量测量过期修复、正式环境启用路径，并保留原首页续页；跑移动端首页推荐与原续页回归，以及隔离 PostgreSQL／HTTPS 后端测试；交付基线 SHA、实现提交、测试命令和结果，标明跳过或未运行项。项目服务器原生 J 验收、300 活跃账号共享出口 1 小时、整请求 SQL、P95、72 小时曝光保留、到限拒绝与清理积压在用户服务器隔离副本单独验收。本次仅代码与隔离环境验证；不合并、不部署、不操作生产库。
- 需求确认：
  - 仓库已确认要求（[导航模块 ENTRY-01／NAV-01](../design/modules/navigation.md)）：首页选择器“推荐”第一，启动默认“推荐”；“推荐”为跨通道入口，具体频道页面保留“最新发布”排序。移动端入口、默认模式和选中态依此实现，未另造产品取舍。
  - 本次实现解释（工具内询问未获用户选择，按最佳判断落地，供复核）：服务端 `Recommendation-Available: true` 时，“推荐”跨通道 scope 显示算法轮次；关闭或暂不可用时在**同一位置**回退现有时间序 Feed；“最新”和具体频道 scope 始终时间序。卡片与视口相交即视为已展示，按交付页回执分批上报。
  - 无阻塞实现的未决取舍；若复核要求“推荐”在算法不可用时改变入口或提示，需单独调整。
- 更新日期：2026-11-30
- 状态：实现 已完成；验证 PASS（隔离与本地范围）；合并 未合并；发布 未发布

## 目标与范围

- App 首页按现有 Feed OpenAPI 读取 `Recommendation-Version`／`Recommendation-Available`／`Recommendation-Context`／`Recommendation-Issued-At`／`Recommendation-Create-Before`，串起建轮、游标翻页和曝光反馈；只反馈实际进入视口的帖子。
- 建轮超时或结果未知时，以原意图（同一 nonce、createdAt 与 context）重试，避免重复建轮；推荐关闭或暂不可用时回退现有时间序 Feed。
- 普通与预备 Feed 在签发推荐上下文前，用最终授权事务的可信时间检查容量测量有效性；过期时返回 `Recommendation-Available: false` 且省略上下文与签发时间字段。
- 容量测量在签发后、首次建轮前过期时，建轮返回 503；保留已提交意图的合法重试和既有轮次授权检查。
- 正式环境支持显式开启推荐且默认关闭；启用仍要求 C 服务、有效且经过校准的容量配置、独立传输密钥和 C Safety Gate；完整配置可启动，缺失或过期配置安全拒绝。
- 保留时间序 Feed 的游标、刷新和续页；`previews-v1` 随下一页返回互动与图片预览，缺缩略图走原有只读补取。
- 不包含：项目服务器原生 J 验收、真机推荐体验、生产容量结论、合并、部署、生产库操作。

## 接口与依赖

- Feed：`GET /api/v1/feed`（普通与预备计划）在最终授权后返回推荐 Header；响应体、游标和刷新语义不变。
- 推荐：`POST /api/v1/feed/recommendation/start`、`/page`、`/feedback`；加密上下文、游标和回执，`start` 同一意图可重放。
- 续页：`X-Feed-Continuation-Extras: previews-v1`、`X-Post-Preview: thumbnail-v1` 与缺缩略图时的只读补取。
- 依赖：#43、#45 已合入 `develop/main@01def80`；移动端此前无推荐代码。

## 验收标准

- 首页在推荐可用时进入推荐模式并可建轮、翻页、反馈；只对实际展示的帖子提交反馈；不可用时仍能按现有时间序 Feed 浏览、刷新和续页。
- 建轮超时/未知结果以原意图重试，服务端返回同一轮次，不产生重复轮次。
- 容量测量过期时普通与预备 Feed 均返回 `Available=false` 且无上下文/签发时间；签发后过期时首次建轮返回 503；已提交意图重试与既有轮次仍按授权检查工作。
- 正式环境完整配置可启动并启用推荐；默认关闭；缺失、未校准或过期配置被安全拒绝。
- 频道选中态、入口和默认模式符合仓库已确认的产品要求。
- 移动端首页与续页回归通过；隔离 PostgreSQL／HTTPS 后端测试覆盖开关、建轮重试、翻页、曝光落库、容量过期切换、正式配置校验和 Gate 拒绝。

## 当前进度与证据

| 项目 | 被测版本／环境 | 结果与证据 |
| --- | --- | --- |
| 基线 | `develop/main@01def80bcff0532f9138cf0153d42ad05f092604`；`origin/main@f5e77b3` | `origin/main` 不含 `services/api/internal/recommendation`；`develop/main` 含 PR #45 merge、#46。Worktree 从该提交创建。 |
| 后端容量过期修复 | `7d7cd28 fix(recommendation): refuse contexts after capacity expiry` | 普通与预备 Feed 共用的 `recommendationFeedCapability` 在最终授权事务的 `TrustedAt` 上校验容量测量，过期即不签发上下文；`recommendationControl` 将过期／畸形测量映射为 `rw.ErrUnavailable`，新轮建轮返回 503，已提交意图在检查前重放。 |
| 后端正式环境启用 | `ee97a41 feat(recommendation): allow explicit production C startup` | 仅 C 接受 `environment: production`，V 仍仅 dev；未配置推荐时保持默认关闭；启用校验 C posts、传输密钥、容量 profile／测量窗口／最小速率及 Gate 配置；新增 `TestRecommendationFormalProductionConfiguration`、`TestFormalProductionCommunityConfigStarts`、`TestFormalProductionCommunityConfigDefaultsRecommendationOff`、`TestFormalConfigRefusesVerifierAndUnsupportedEnvironment`、`TestFormalConfigSafelyRefusesIncompleteRecommendation`。 |
| 预备 Feed 过期测试 | `6320243 test(recommendation): cover prepared feed capacity expiry` | 新增 `TestRecommendationCapacityExpiryPreparedFeedPostgres`，与普通 Feed 用例共用过期断言。 |
| 移动端接入 | `1ad62de feat(mobile): 首页接入推荐轮次与曝光反馈` | Header 严格解析（闭合家族、版本 1、`Create-Before − Issued-At = 10m`）；`start/page/feedback` 客户端与错误码；`FeedController` 推荐轮次、游标翻页、未知结果同意图重试、明确拒绝回退时间序、轮次结束保留已交付行；首页默认“推荐”、频道/`最新`时间序；视口相交曝光按交付页回执分组、10 条分片、串行幂等重放。 |
| 移动端全量回归 | `1ad62de`；Windows 主机 Flutter（`/d/dev/flutter`）；`cd apps/mobile && flutter test --reporter expanded` | PASS：`+1422 ~4`，`All tests passed!`，退出码 0。4 项跳过均为既有环境夹具：DM P2 真实 TLS/PostgreSQL、DM P3 真实 TLS/PostgreSQL、`DM_HOST_FIXTURE` 独占 `TestDMDevicePostgres`、`AVATAR_REPRO_INPUT` 本机头像复现输入；不涉及推荐。 |
| 移动端推荐与续页聚焦 | 同 `1ad62de`；`flutter test test/feed_recommendation_test.dart test/feed_incremental_test.dart test/feed_ui_test.dart test/post_api_test.dart` | PASS：110 项。含建轮一次、同意图三次重放、翻页回执、明确 503 回退、不可用/频道/最新保持时间序、轮次中 409 保留已交付行、视口内上报与滚动后补报；既有增量续页、刷新、游标和预览测试全部通过。 |
| 静态检查 | `1ad62de` 移动端文件；WSL2 Ubuntu-2404 Go 1.22.2；`services/api` | PASS：`go build -mod=readonly ./...`；`go vet -mod=readonly ./internal/authprivacy ./internal/authprivacyruntime ./internal/authprivacyhttp`；移动端 `flutter analyze` 相关文件无问题；`git diff --check` 无输出。 |
| 隔离 PostgreSQL／HTTPS 后端 | Go 源码 `6320243`（后端内容即 `7d7cd28`+`ee97a41`+`6320243`）；WSL2 Ubuntu-2404 Linux 文件系统；PostgreSQL 16.15；Goose 3.22.1；`FEED_TEST_RACE=1 FEED_TEST_TIMEOUT=30m FEED_TEST_PATTERN='^(TestRecommendation\|TestFormal)' sh authlab/run-feed-isolated.sh`；一次性私有 Unix socket 集群、隔离角色、`-p 1` | PASS：`RUNNER_EXIT=0`；`authprivacy` ok 151.6s、`authprivacyruntime` ok 1.1s；55 个顶层 PASS、0 FAIL、0 SKIP；`authprivacyhttp`／`rankings` 因 pattern 不匹配显示 no tests to run。覆盖推荐开关与未安装无 Header、建轮同意图重放、翻页、曝光原子落库与 TTL、普通/预备 Feed 容量过期、已提交轮次跨过期、正式环境完整配置启动/默认关闭/缺失或过期拒绝、Gate 拒绝、受限角色与 SQL 计数。 |
| 合并／发布 | 未执行 | 按授权边界保持未合并、未部署、未操作生产库。 |

## 阻碍与下一步

- 无代码或环境阻碍。建议复核本次“推荐 scope 算法优先、同位置时间序回退”的解释是否符合产品预期。
- 另行授权的验收仍未执行并保持 NOT_RUN：项目服务器原生 J、300 活跃账号共享出口连续 1 小时、整请求 SQL 与 P95、72 小时曝光保留、到限拒绝、清理积压；真机安装与体验亦未执行。本地与隔离结果不代表上述生产或设备结论。
- 分支已按用户选择推送至 `develop` 远端（head 见 `develop/codex/feat/recommendation-mobile-home`）；本机无 `gh` CLI／token，PR 需在 GitHub 网页从该分支创建，目标 `main`。合并、部署与生产库操作仍未授权、未执行。
