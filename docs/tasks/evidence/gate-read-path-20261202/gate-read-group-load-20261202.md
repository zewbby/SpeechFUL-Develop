# Gate 读路径组提交 — 200 VU A/B 压测证据（2026-12-02）

被测代码：组提交 `e1cd9db842e8c79e0f4cd44adebef5762e15b3a1`；对照 `65bc490`（第一轮优化）
环境：WSL2 Ubuntu 24.04 / Go 1.22.2 / PostgreSQL 16.15 / 一次性 load 栈 `/home/dev/hnuhole-dev`（Unix socket 55432）/ 200 VU（127.0.0.2–201）

## 部署

| 二进制 | 构建 | sha256 |
|---|---|---|
| `bin/community.group` | `e1cd9db` | `f25dadd995db737ed10193b6657a02a5905c890760b5bb062de54123f007ce43` |
| `bin/verifier.group` | `e1cd9db` | `ef1234265c5edf81d06bf2382c37df130d8d832a8202bb088123e84096eeba1b` |
| `bin/community.ctl` | `65bc490` | `c8cab861df052c9fe3da08bbd8c7ca1e11ff7f2621962d73579cdf21925a3556` |
| `bin/verifier.ctl` | `65bc490` | `f8cd8de46744c9403a644edda2cb9c13fa7c83641f24d9d32cd93374b35bb6a5` |

切换命令：`bash /mnt/e/speechful-loadtest/swap-generic.sh group group`；就绪检查 `GET /health/ready` = 200。

## 压测命令

```
cd /home/dev/hnuhole-loadtest
bash /mnt/e/speechful-loadtest/run-ab.sh ctl      # 对照轮
bash /mnt/e/speechful-loadtest/swap-generic.sh group group
bash /mnt/e/speechful-loadtest/run-ab.sh group    # 组提交轮
```

`run-ab.sh`：预热 30s + 测量 300s；`./loadtest -mode=load -concurrency=200 -warmup=30 -duration=300`；采样间隔 4s。

## 结果

| 参数 | `65bc490` 对照 | `e1cd9db` 组提交 |
|---|---:|---:|
| 测量窗口 | 301.32s | 300.49s |
| 总请求 / RPS | 47,062 / 156.2 | 152,099 / 506.2 |
| 错误率 | 0.00% | 0.00% |
| 200 / 202 | 45,699 / 1,363 | 150,001 / 2,098 |
| feed P50 / P99 | 889.3 / 1,209.4 | 6.0 / 211.1 |
| 私信发送 P50 | 894.0 | 20.0 |
| CPU 均值/峰值 | 45.5% / 52.0% | 79.9% / 104.0% |
| Gate | `OPEN:4` | `OPEN:4` |

完整参数见 `REPORT-2026-12-02-GATE-READ-GROUP.md`；原始数据：

- `load-report-ctl.json` / `load-report-group.json`
- `sampler-ctl.csv` / `sampler-group.csv`
- `publish-ctl.txt` / `publish-group.txt`

## 口径

发布上限（评论 5/s、帖子 2/s）在组提交轮触发，对照轮未触发；两轮为同宿主相邻执行，未做同构建重复轮。
