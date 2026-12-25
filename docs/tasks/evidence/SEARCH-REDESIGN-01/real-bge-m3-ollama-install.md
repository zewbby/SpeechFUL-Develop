# 本地 Ollama + bge-m3 安装与验证记录（2026-12-24）

环境：WSL `HnuHole-Ubuntu-24.04`，用户 `hnuhole`（非 root），12 CPU / 15GB RAM / RTX 2060 SUPER 8GB，根分区约 792GB 空闲。全程未使用桌面 `SpeechFUL_search_key` 下的 OpenCode Key，也未写入任何密钥/凭据；未访问外部托管 Embedding API。

## 安装

- 官方 Linux 包：`ollama-linux-amd64.tar.zst` v0.40.25（下载到 `~/.cache/ollama-linux-amd64.tar.zst`）。
- 非 root 解压工具：从 Ubuntu `zstd` 包提取的 `/tmp/zstd-root/usr/bin/zstd` 复制到 `~/.local/bin/zstd`（未执行 sudo/系统安装）。
- 解压目录：`/home/hnuhole/.local/ollama`（约 2.6GB）；可执行文件：`/home/hnuhole/.local/ollama/bin/ollama`。
- 版本验证：

```text
$ ~/.local/ollama/bin/ollama --version
ollama version is 0.40.25
```

- 模型存储：`/home/hnuhole/.ollama/models`（约 1.1GB 模型 blob）。
- 模型 manifest/config/license/model blob 通过官方 registry 的 `curl` 下载并校验 SHA-256（`daec91ffb5dd...3062c` 与 manifest digest 一致）；本机 WSL 透明代理将 registry 重定向域名解析到 `198.18.0.51`，Ollama 自带下载器的公网 IP 校验会拒绝该重定向，因此采用 manifest + blobs 手工落盘方式。`ollama list` 已识别：

```text
NAME             ID              SIZE      MODIFIED
bge-m3:latest    790764642607    1.2 GB    15 minutes ago
```

## 启动与进程

启动命令（后台，监听 `127.0.0.1:11434`）：

```sh
OLLAMA_HOST=127.0.0.1:11434 \
OLLAMA_MODELS=$HOME/.ollama/models \
nohup $HOME/.local/ollama/bin/ollama serve \
  > $HOME/.ollama/ollama-serve.log 2>&1 &
```

- 进程 PID：`138514`（`ps -o pid,etime,cmd -p 138514` → `/home/hnuhole/.local/ollama/bin/ollama serve`）。
- 日志：`/home/hnuhole/.ollama/ollama-serve.log`。
- 版本接口：`GET http://127.0.0.1:11434/api/version` → `{"version":"0.40.25"}`。
- GPU 识别（服务日志）：`library=CUDA compute=7.5 name=CUDA0 description="NVIDIA GeForce RTX 2060 SUPER" total="8.0 GiB"`。
- `GET /api/ps`：`bge-m3:latest` runner `llamacpp`，`size_vram=664000265`（模型加载在 GPU VRAM），`expires_at` 显示 keep-alive 5 分钟。

## OpenAI 兼容端点与维度验证

验证请求（本地，无鉴权头/无密钥）：

```sh
curl -sS --fail http://127.0.0.1:11434/v1/embeddings \
  -H 'Content-Type: application/json' \
  -d '{"model":"bge-m3","input":["图书馆自习","阅览室安静学习"]}'
```

验证输出摘要：

- HTTP 200，`object`/`data`/`model`/`usage` 字段存在。
- 返回 2 条数据，向量维度均为 **1024**；首条向量前 5 维 `[-0.016888449, 0.03130292, -0.0404436, -0.0114296675, -0.012516856]`，L2 范数 ≈ `0.999999834`，全部有限值。
- 两条向量余弦相似度 `0.7538`（余弦距离 `0.2462`），符合语义近邻。
- 首次请求（含模型冷加载/CUDA 初始化）约 43.9s；预热后 20 次单条中文查询 p50 `11.28ms`、p95 `25.17ms`；16 条短文档批量请求约 `157–175ms`，详见 `real-bge-m3-http-latency.json`。

## 配置与限制（本地 self-hosted）

- 后端配置使用现有 HTTP Embedding 客户端：`embeddingClient: "http"`、`embeddingEndpoint: "http://127.0.0.1:11434/v1"`（客户端会追加 `/embeddings`）、`embeddingModel: "bge-m3"`、`embeddingDimension: 1024`。本机回环 HTTP 仅用于本地 Ollama；远程端点仍使用 HTTPS。
- 默认超时 200ms、最大可配置 5000ms（`Validate` 限制）；冷加载约 44s，超过最大超时。启用 hybrid 前应启动 Ollama 并保持模型预热（例如 `OLLAMA_KEEP_ALIVE` 设置为覆盖服务生命周期，或由预热请求/向量回填先加载模型）；空闲卸载后的首个查询会按设计降级到字面结果并在后续请求恢复。
- 本地 Ollama 模型仅用于阶段一自托管真实模型验收与本地环境；未配置外部托管供应商/外部密钥，外部供应商数据合规结论仍不适用。
