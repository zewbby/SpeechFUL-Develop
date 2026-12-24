# 真实 bge-m3 离线评测校准记录（2026-12-24）

- 模型：本地 self-hosted Ollama `bge-m3:latest`（1024 维，OpenAI 兼容端点 `http://127.0.0.1:11434/v1`），不使用外部托管供应商。
- 评测资产：`services/api/testdata/search-eval` v2（120 文档 / 150 查询 / 六类；校准集 90 查询、留出集 60 查询；校准/留出归一化查询文本完全不重叠，15 条重复 holdout 改为同主题不同措辞；旧 v1 资产归档于 `search-eval-assets-v1/`，语料未改动）。
- 校准仅使用校准集；留出集在参数冻结后才运行。

## 选择规则

On calibration split only: require hybridOverall.ndcgAt10 >= baseline, recallAt50 >= baseline, exact/identifier exactNonDegraded == 1, garbage garbageBadRate == 0; among candidates satisfying all constraints choose the maximum hybridOverall.ndcgAt10 (tie-break: higher recallAt50, then lower maxCosineDistance). Lexical/semantic weights and RRF k were checked on calibration at Dmax=0.45 and retained at defaults (1/1, k=60) because they did not change calibration metrics; holdout was not used for selection.

## `maxCosineDistance` 校准扫参（校准集，90 查询）

| Dmax | 总体 nDCG@10 | nDCG@20 | Recall@50 | MRR@10 | 零结果率 | 精确/编号不退化 | 乱码无关率 | paraphrase nDCG@10 | colloquial nDCG@10 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| 0.25 | 0.3376 | 0.3376 | 0.3444 | 0.3356 | 0.6333 | 1/1 | 0.000 | 0.0000 | 0.0258 |
| 0.30 | 0.3729 | 0.3729 | 0.4111 | 0.3611 | 0.5444 | 1/1 | 0.000 | 0.0258 | 0.2119 |
| 0.35 | 0.4417 | 0.4417 | 0.5333 | 0.4128 | 0.4556 | 1/1 | 0.000 | 0.1461 | 0.5043 |
| 0.40 | 0.4786 | 0.4786 | 0.5889 | 0.4439 | 0.4111 | 1/1 | 0.000 | 0.2674 | 0.6043 |
| 0.45 | 0.5106 | 0.5137 | 0.6444 | 0.4719 | 0.3444 | 1/1 | 0.000 | 0.4818 | 0.5816 |
| 0.50 | 0.4971 | 0.5090 | 0.6667 | 0.4620 | 0.3333 | 1/1 | 0.000 | 0.4943 | 0.4882 |
| 0.55 | 0.4699 | 0.4898 | 0.6667 | 0.4449 | 0.3222 | 1/1 | 0.000 | 0.4427 | 0.3770 |
| 0.60 | 0.4320 | 0.4374 | 0.6333 | 0.4217 | 0.2556 | 1/1 | 0.400 | 0.3050 | 0.2867 |
| 0.70 | 0.4197 | 0.4303 | 0.6000 | 0.4156 | 0.0111 | 1/1 | 1.000 | 0.2000 | 0.2667 |
| 0.80 | 0.4197 | 0.4252 | 0.6222 | 0.4156 | 0.0000 | 1/1 | 1.000 | 0.2000 | 0.2667 |

权重/RRF k 扫参（Dmax=0.45，校准集）：semanticWeight `0.5/1.0/1.5/2.0` 与 RRF k `30/60/100` 的校准集总体指标均一致（nDCG@10=0.5106、Recall@50=0.6444），因此保留默认等权 `lexicalWeight=1`、`semanticWeight=1`、`RRFK=60`；明细见 `real-bge-m3-calibration-sweep.json`。

## 冻结参数

```json
{
  "maxCosineDistance": 0.45,
  "rrfK": 60.0,
  "lexicalWeight": 1.0,
  "semanticWeight": 1.0,
  "semanticTopK": 200,
  "candidatePool": 200,
  "exactMatchBoost": 1.0,
  "titleExactWeight": 3.0,
  "titleContainsWeight": 2.0,
  "bodyTagWeight": 1.0,
  "embeddingModel": "bge-m3",
  "embeddingDimension": 1024,
  "formatVersion": "v1"
}
```

## 校准集最终结果（Dmax=0.45）

### 校准集

| 类别 | 查询数 | 基线 nDCG@10 | hybrid nDCG@10 | 基线 nDCG@20 | hybrid nDCG@20 | 基线 Recall@50 | hybrid Recall@50 | 基线 MRR@10 | hybrid MRR@10 | 零结果率（基线→hybrid） | 精确/编号不退化 | 乱码无关率 | semCount 均值 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| overall | 90 | 0.3333 | 0.5106 | 0.3333 | 0.5137 | 0.3333 | 0.6444 | 0.3333 | 0.4719 | 0.667 → 0.344 | 1 | 0 | 4.06 |
| exact | 15 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.000 → 0.000 | 1 | 0 | 10.60 |
| identifier | 15 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.000 → 0.000 | 1 | 0 | 0.00 |
| paraphrase | 15 | 0.0000 | 0.4818 | 0.0000 | 0.5004 | 0.0000 | 0.8667 | 0.0000 | 0.3811 | 1.000 → 0.067 | - | 0 | 6.13 |
| colloquial | 15 | 0.0000 | 0.5816 | 0.0000 | 0.5816 | 0.0000 | 1.0000 | 0.0000 | 0.4506 | 1.000 → 0.000 | - | 0 | 7.60 |
| typo_pinyin | 15 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 1.000 → 1.000 | - | 0 | 0.00 |
| garbage | 15 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 1.000 → 1.000 | - | 0 | 0.00 |

## 留出集验收（参数冻结后运行）

### 留出集

| 类别 | 查询数 | 基线 nDCG@10 | hybrid nDCG@10 | 基线 nDCG@20 | hybrid nDCG@20 | 基线 Recall@50 | hybrid Recall@50 | 基线 MRR@10 | hybrid MRR@10 | 零结果率（基线→hybrid） | 精确/编号不退化 | 乱码无关率 | semCount 均值 |
| --- | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: | ---: |
| overall | 60 | 0.3333 | 0.4858 | 0.3333 | 0.5041 | 0.3333 | 0.6667 | 0.3333 | 0.4503 | 0.667 → 0.333 | 1 | 0 | 5.53 |
| exact | 10 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.000 → 0.000 | 1 | 0 | 14.30 |
| identifier | 10 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 1.0000 | 0.000 → 0.000 | 1 | 0 | 0.00 |
| paraphrase | 10 | 0.0000 | 0.4971 | 0.0000 | 0.5250 | 0.0000 | 1.0000 | 0.0000 | 0.3736 | 1.000 → 0.000 | - | 0 | 8.70 |
| colloquial | 10 | 0.0000 | 0.4174 | 0.0000 | 0.4994 | 0.0000 | 1.0000 | 0.0000 | 0.3283 | 1.000 → 0.000 | - | 0 | 10.20 |
| typo_pinyin | 10 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 1.000 → 1.000 | - | 0 | 0.00 |
| garbage | 10 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 0.0000 | 1.000 → 1.000 | - | 0 | 0.00 |

- 真实模型小语料 ANN Recall@50：`0.9998666666666668`（来源 `http`，120 文档 / 150 固定查询，HTTP 真实 embedding）。
- 100k 合成语料 ANN Recall@50：`0.9516666666666667`（来源 `mock-local-approximation`；说明：synthetic 100k corpus uses local deterministic mock vectors (not the real HTTP model); real HTTP large-corpus recall was not measured）。
- 留出集结论：同义改写 + 口语化 nDCG@10 分别由 0 提升至 0.4971 / 0.4174（绝对提升均 ≥0.03，基线为 0），Recall@50 不下降；精确/编号 nDCG@10 与 Recall@50 均为 1.0 且不退化率 1.0；乱码无关率 0（零结果率 1.0）；总体 nDCG@10 0.3333→0.4858，Recall@50 0.3333→0.6667，达标。typo_pinyin 仍为 0（阶段二查询理解范围，非阶段一目标）。
