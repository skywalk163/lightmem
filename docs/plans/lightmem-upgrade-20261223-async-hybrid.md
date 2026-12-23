# lightmem P4 条件试点评估：异步提炼 / 混合检索（T-1241）

- 系列：`lightmem-async-hybrid-probe`（独立系列，P3，**不纳入** `lightmem-upgrade-20261223` 主线门禁；2026-12-24 已合入并查收，判决仍为 `defer`）
- 状态：**评估 / 探索，尚未实现**任何异步提炼插件、常驻 worker 或外部/独立混合检索索引
- 判决：**`defer`（暂缓）** —— 准入证据未满足；前置证据未达到准入条件时，`defer` 是合格交付
- 零默认变更：未改 `kernel/`、未改 `go.mod/go.sum`、未改任何 profile / 部署 / 凭据；未新增第三方 Go 或 Python 运行依赖；无外部服务、无常驻 worker
- 证据来源：T-1240 真实 `lightmem-kernel` 实测结果（`eval/context_assets/results/{raw_results.json,request_traces.json}`）+ 本卡离线只读探针 `scripts/probe_lightmem_plugins.py`（产物只落隔离临时目录）

---

## 1. 判决摘要

**结论：`defer`。**

1. **准入关口未开**：T-1240 对真实 Solo 内核的 45 条回环 HTTP 请求中，200 召回端点共 7 条，实测 **p50 = 2.485 ms / p95 = 3.185 ms / max = 3.357 ms**，远低于事前声明的 `> 100 ms` 规模瓶颈阈值；T-1240 与当前证据中**没有人工标注的召回缺口**（`labeled_recall_gap = null`），C 组按需下钻可恢复 16/16 关键细节，预算召回按 `keyword:lightmem` 命中 active Skill。语料只是 4 画布节点 / 4 ref / 1 Skill 的小夹具，无生产规模统计。
2. **候选未证明收益**：确定性故障注入下，假设的异步候选在 5/5 故障中虽可借助幂等键保持正确，但最差尾延迟 **26.6 ms** 高于同步基线 **2.4 ms**，且在进程重启 / 任务取消下出现 **1** 条队列积压并新增 **1** 个 worker 进程；固定 12 条中英双语语料 / 8 条小样本查询上，独立 lexical BM25 + dense trigram 混合候选相对既有八路 RRF 的 **recall@3 提升 0.0**（0.875 → 0.875，MRR 同为 1.0），却需要额外 **30,534 B** 持久化索引。
3. **零默认变更**：探针只读现有源文件与 T-1240 证据，全部实验写入 `--out` 指定临时目录；`implemented_plugins = []`、`production_default_changed = false`、`external_services_added = []`、`third_party_dependencies_added = []`、`skill_auto_activation_allowed = false`。

因此当前**不实施异步插件、不引入外部索引服务、不把任何实验候选写进默认路线**。

---

## 2. 实际命令与可复算产物

```sh
# 隔离临时目录运行探针（stdlib only，只读生产默认与 T-1240 证据）
python3 scripts/probe_lightmem_plugins.py --out <tmp_dir>

# 验收测试（调用隔离临时目录中的探针并核对报告与零默认变更）
python3 -m pytest -q tests/test_lightmem_plugin_probe.py
```

探针产物（全部在 `<tmp_dir>` 内）：

| 文件 | 内容 |
|---|---|
| `probe_result.json` | 判决、准入关口、两类候选全量测量、源码能力核对、声明分类 |
| `t1240_evidence_snapshot.json` | 从 T-1240 原始数据提取的实测快照 |
| `async_stub/{baseline_journal,candidate_queue,candidate_done}.jsonl`、`async_stub/evidence/` | 故障注入日志与逐字节原文证据 |
| `hybrid_index/{lexical_bm25_index,dense_trigram_index}.json` | 独立候选的两个可插拔索引文件 |

---

## 3. 三类陈述严格区分

### 3.1 已实测数字（来自真实运行，非推断）

| 指标 | 实测值 | 来源 |
|---|---|---|
| T-1240 硬不变量 / 判决 | 9/9 通过；`GO` | `raw_results.json`（真实 `lightmem-kernel` 启停 + 45 请求） |
| A→B / A→C UTF-8 字节降幅 | 95.19% / 54.01%（3 次重复 sd=0.0） | 同上；精确 token 未测（`exact_tokens=null`） |
| 全部 45 请求延迟分位 | p50 2.485 ms / p95 28.624 ms / p99 93.368 ms / max 140.589 ms | `request_traces.json`（含写画布、资产治理等冷启动写请求） |
| **200 召回端点延迟分位**（7 条） | **p50 2.485 ms / p95 3.185 ms / max 3.357 ms** | `request_traces.json`（`/tools/memory/recall/budget`、`/assets/recall` 的 200 响应） |
| 运行期资源 | 1 进程；SQLite 225,280 B；归档 48,480 B；profile 1,898 B；日志 14,990 B；整轮 2.9 s | `raw_results.json.runtime_audit` |
| 异步 stub 故障注入（5 类） | 基线 5/5 状态正确、恢复率 1.0、积压 0、最差尾延迟 2.4 ms、额外进程 0；候选 5/5 正确、恢复率 1.0、积压 1、最差尾延迟 26.6 ms、额外进程 1 | 本探针（**确定性 stub 模拟，非生产内核实测**） |
| 混合检索固定小样本（12 语料 / 8 查询） | 基线 recall@3 = 0.875、recall@5 = 0.875、MRR = 1.0；候选 recall@3 = 0.875、recall@5 = 0.9375、MRR = 1.0；Δrecall@3 = **0.0**；候选额外索引 30,534 B；第三方依赖 0 | 本探针（**离线代理实现 + 探针专用标注，非生产人工标注**） |

> 口径声明：异步故障注入与混合检索的耗时/延迟数字来自确定性离线 stub 与本地代理实现，只用于评估**结构成本与相对趋势**，不代表生产内核的异步或外部索引性能；生产延迟数字仅取 T-1240 的真实内核 trace。

### 3.2 源码已有能力（只读静态核对，5/5 验证为真）

| 源文件 | 已有能力 | 对 P4 判据的含义 |
|---|---|---|
| `kernel/consolidate.go` | 进程内后台整合 worker `DefaultConsolidateInterval = 5 * time.Minute`；`RunOnce` 合并重复记忆、生成 procedure、过期清理、投毒复核 | 不是「没有异步/后台提炼」；无需新建常驻提炼 worker 即可覆盖现有整合需求 |
| `kernel/scheduler.go` | 维护调度器：窗口准入、单轮预算、single-flight 去重、退避重试（默认关） | 故障注入所需的调度硬化原语已存在，且默认关保持轻量 |
| `kernel/rank_fusion.go` | 八路信号 RRF（`semantic / keyword / entity / value / freshness / source_trust / reference_frame / feedback`），`RRFK=60`；`signalKeywordBM25` 用 `k1=1.2, b=0.75` 与 IDF 公式对候选打分，汉字单字+二元组、ASCII 词分词 | **已有 BM25 公式的词法打分信号，但作用于已召回候选的重排，不是全库独立 BM25 索引**；不能把「字符 bigram/token 重叠加权」误报为「已实现独立 BM25 检索」，也不能忽略已有 BM25 公式而宣称「毫无词法能力」 |
| `kernel/sqlite_vector.go` | SQLite BLOB + Go 侧暴力余弦；向量表为空时降级文本；明确排除 C 扩展 `sqlite-vec` 以守住 Solo 零外部依赖 | 个人档（≤10 万条）已覆盖稠密余弦路径；**SQLite 全量余弦不等于外部向量服务不可替代** |
| `kernel/embedder_tfidf.go` | 确定性 char n-gram TF-IDF embedder（默认 trigram），不调在线 LLM | 已有零在线模型的确定性语义代理；本探针的 dense 腿与它同类，未引入真实大模型向量 |

### 3.3 尚未测的假设（明确不写入「已支持」）

1. 真实生产规模（≥ 1000 条记忆）与在线召回延迟分布、尾延迟成因。
2. 人工标注的真实召回缺口（精确词 / 语义失败案例）与固定版本 tokenizer 的精确 token 降幅。
3. 真实在线 LLM 端到端任务成功率，以及异步提炼在真实并发下的崩溃恢复与队列积压。
4. 真实 dense embedding 模型质量、外部向量索引（PG / Qdrant）的收益与运维成本。
5. 浏览器人工体感与多后端真机（PG / Qdrant 实例未连接）。

---

## 4. 准入关口（事前固定阈值，不随结果调整）

| 关口 | 阈值 | 实测 | 是否满足 |
|---|---|---|---|
| 在线召回延迟瓶颈 | 200 召回 p95 `> 100 ms` | `3.185 ms` | ❌ |
| 人工标注召回缺口 | `labeled_recall_gap >= 0.10` | `null`（无标注缺口；C 组 16/16 可恢复） | ❌ |
| 规模压力语料 | `>= 1000 memories` | 无生产统计；夹具下界 21 项（4 节点 / 4 ref / 1 Skill / 16 关键细节） | ❌ |

`admission_met = false`。T-1240 的结论亦为「未观测到需要异步化或外部索引的规模瓶颈，建议 T-1241 维持 `defer`」。

---

## 5. 异步提炼候选实验（确定性故障注入 stub）

对照：**基线** = 同步写先落持久化 journal 再 ack + 既有进程内 consolidate/scheduler；**候选（假设、未实现）** = 持久化任务表 + 独立异步 worker。用确定性 stub 替代在线 LLM；每个操作都记录 `(op_id, input_sha256) → idempotency_key` 与 `output_sha256`，原始证据逐字节 sha256 落盘校验，Skill 生命周期恒为 `draft`（不允许 confidence 自动激活）。

| 故障注入 | 幂等键保留 | 原文 sha256 一致 | 基线状态正确 / 恢复率 / 积压 / 尾延迟 | 异步候选状态正确 / 恢复率 / 积压 / 尾延迟 |
|---|---|---|---|---|
| `process_restart` | ✅ | ✅ | ✅ / 1.0 / 0 / 2.4 ms | ✅ / 1.0 / **1** / **26.6 ms** |
| `task_cancelled` | ✅ | ✅ | ✅ / 1.0 / 0 / 1.8 ms | ✅ / 1.0 / **1** / 7.6 ms |
| `retry` | ✅ | ✅ | ✅ / 1.0 / 0 / 2.4 ms | ✅ / 1.0 / 0 / 6.6 ms |
| `duplicate_delivery` | ✅ | ✅ | ✅ / 1.0 / 0 / 2.4 ms | ✅ / 1.0 / 0 / 6.6 ms |
| `concurrent_update` | ✅ | ✅ | ✅ / 1.0 / 0 / 2.0 ms | ✅ / 1.0 / 0 / 7.4 ms |

- 结论：异步候选**可以**靠幂等键与租约恢复做对（5/5 状态正确、恢复率 1.0、原文零丢失、零自动激活），但在该规模下**没有收益**：最差尾延迟从 2.4 ms 增至 26.6 ms，新增 1 条队列积压与 1 个 worker 进程、1 张持久任务表。收益定义（尾延迟下降 ∧ 无新增积压 ∧ 不增运维进程）不成立。
- 失败模式记录：进程重启后的租约恢复窗口会产生积压与长尾；任务取消发生在 dequeue 与 commit 之间时必须依赖幂等键与租约回收；重复投递必须去重；并发更新需要 CAS/单飞；任何「异步化」都不允许丢掉原始证据或绕过 `draft→reviewed→active` 审核状态机。

---

## 6. 混合检索候选实验（固定小样本、先测基线）

先核对现有实现是否满足精确词 / 语义需求：基线用与 `kernel/rank_fusion.go` 对齐的八路 RRF 代理（`keyword` = BM25 公式，`semantic` = char trigram TF-IDF 余弦，其余 6 路为确定性静态元数据信号）；候选为可插拔的**独立** lexical BM25 全语料索引 + dense trigram 余弦索引（权重 0.5/0.5，stdlib only，**不含外部向量服务**）。样本为 12 条中英记忆与 8 条固定查询，标注为**探针专用合成标注**，不是生产人工标注的召回缺口。

| 指标 | 基线（八路 RRF 代理） | 独立 lexical+dense 候选 | Δ |
|---|---|---|---|
| recall@3 | 0.875 | 0.875 | **0.0** |
| recall@5 | 0.875 | 0.9375 | +0.0625 |
| MRR | 1.0 | 1.0 | 0.0 |
| 常驻索引磁盘 | 0 B（候选重排，无独立索引） | 30,534 B（lexical + dense 两文件） | +30,534 B |
| 第三方依赖 / 外部索引服务 | 0 / 0 | 0 / 0 | 0 / 0 |

- 8 条查询中已有 RRF 的 MRR 为 1.0、recall@3 为 0.875；独立混合候选在 recall@3 上**零提升**（阈值 `>= +0.10` 未达），却在 recall@5 仅多命中 0.0625，同时引入独立索引的构建、同步与磁盘成本。
- 口径纠偏：字符 bigram / token 重叠加权**不等于**已实现 BM25；但 `kernel/rank_fusion.go` 确实已有 BM25 公式词法信号（仅作用于候选重排，非全库独立索引）。SQLite 全量余弦已覆盖个人档（≤10 万条），**不构成引入外部向量服务的充分理由**。探针的 dense 腿为确定性 trigram 代理，未测真实 embedding 模型质量。

---

## 7. 重启/继续评估的规模条件与成本门槛

仅当**同时**满足以下条件，才另立不超过一个独立插件的实现卡（并要求 `cd kernel && go test ./... -count=1`、兼容旧接口、显式启停证明、默认关）：

1. 真实负载下在线召回 p95 > 100 ms，且可复现地归因于同步写 / 融合检索本身；
2. 有人工标注的召回缺口 ≥ 0.10（recall@3），证明单靠现有八路融合/过滤无法解决；
3. 语料达到 ≥ 1000 条记忆或等价真实规模，候选收益超过额外 worker / 索引 / 运维与降级复杂度成本；
4. 任何默认依赖或外部基础设施改变都须退回重新评审；常驻 worker、外部索引服务与在线模型只作为实验备选，不预设通过。

当前 4 条均不成立 → `defer`。

---

## 8. 零默认变更声明与回滚

- 生产默认零变化：未改 `kernel/`、profiles、`go.mod/go.sum`、部署与凭据；无新增运行依赖与外部服务；`git diff --name-only HEAD` 仅包含卡面允许的 3 个路径。
- 回滚：删除 `scripts/probe_lightmem_plugins.py`、`tests/test_lightmem_plugin_probe.py`、本报告即可完全回滚；探针运行产物位于隔离临时目录，不落仓库。

---

## 9. 下一步建议（非本卡实现）

1. 补齐固定版本 tokenizer 适配器，把 T-1240 的字节降幅升级为精确 token 降幅；
2. 在真实 PG / Qdrant 实例复跑 T-1240 脚本，收敛跨后端未测项；
3. 接入生产可观测性（在线召回延迟分位、人工标注召回缺口），待真实数据到位后再按 §7 门槛重审 P4；
4. 在此之前保持 Solo 单进程 + SQLite 轻量默认，不建设常驻 worker 与外部索引。
