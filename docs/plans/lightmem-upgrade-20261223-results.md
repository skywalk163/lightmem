# lightmem 升级验收报告（T-1240）

- 系列：`lightmem-upgrade-20261223`（本卡 `series_role: verify`；2026-12-24 查收：T-1233～T-1240 done，独立 T-1241 done/`defer`；[查收与运维边界](lightmem-upgrade-20261223.md#lightmem-upgrade-acceptance)）
- 结论：**GO**（9 项硬性不变量全部通过 + 相对全文基线有可重复的正向压缩收益）
- 环境：FreeBSD 15.1-RELEASE-p1 / Go 1.25.14 / Python 3.12.13
- 基线 commit：`0c760f8782e0a1193c00f583761a268948f48036`（T-1239 合入后的 main）
- 复现命令见 §2；原始数据见 `eval/context_assets/results/{raw_results.json,request_traces.json,fixture_manifest.json}`

> 本报告不含任何硬编码结论：所有数字均由 `scripts/verify_lightmem_upgrade.py` 对**真实 `lightmem-kernel` 进程**
> （临时目录 / 独立回环端口 / 隔离 profile）发真实 REST 请求后统计得出。

---

## 1. 前置就绪性核对

| 依赖卡 | 状态 | 证据 |
|---|---|---|
| T-1236（MCP 画布摘要→节点展开→Ref 下钻→重启恢复） | done | `hive_get_task` `state=done`，`verify` rc=0 |
| T-1238（Skill 资产目录、证据链、状态机、持久审计） | done | 同上 |
| T-1239（召回硬预算、token 适配、Loadout 装配） | done | 同上 |

三者合入点均在基线 commit 内（`git log --oneline -4` 可见 `0c760f8`/`9411ffc`/`d7b458d`）。
Go 1.25.14 可用（本机 `go version` 实测），因此**不需要**标注「无 Go 阻塞」。

---

## 2. 实际命令

```sh
# 1) 构建被测二进制
cd kernel && go build -o ../eval/context_assets/lightmem-kernel ./cmd/lightmem-kernel

# 2) 运行对照实验（3 次重复，取均值与离散度）
python3 scripts/verify_lightmem_upgrade.py \
    --kernel-bin eval/context_assets/lightmem-kernel \
    --profile profiles/lims-solo.profile.yaml \
    --repo-root . \
    --out eval/context_assets/results \
    --repeats 3

# 3) 验收测试（真实起服务 + 反证）
python3 -m pytest -q tests/test_lightmem_upgrade_acceptance.py

# 4) Go 全量测试
cd kernel && go test ./... -count=1
```

实测结果：

| 命令 | 结果 |
|---|---|
| `go test ./... -count=1` | **rc=0**：`ok kernel 82.865s` / `ok cmd/oidc-stub 2.818s` / `ok frontend 6.198s` / `ok i18n 0.007s` |
| `python3 -m pytest -q tests/test_lightmem_upgrade_acceptance.py` | **15 passed**（含 1 条反证用例） |
| 实验脚本 | verdict=**GO**，9/9 硬不变量通过，45 条真实请求，耗时 2.9s |

---

## 3. 夹具（固定、可审计、中英双语）

`eval/context_assets/fixtures.py` 生成的多分支长任务（4 个节点、链式依赖、12 条关键细节）：

| 节点 | 语言 | 依赖 | 字符 | UTF-8 字节 | 关键细节数 |
|---|---|---|---|---|---|
| `branch-a-build` | en | — | 5095 | 5095 | 4 |
| `branch-b-migrate` | zh | a | 2886 | **7128** | 4 |
| `branch-c-recall` | en | a,b | 5893 | 5893 | 4 |
| `branch-d-verify` | zh | c | 2450 | **6124** | 4 |
| 合计 | 2 中 + 2 英 | 链式 | 16324 | **24240** | 16 |

第二个「记住做法」任务：`eval-skill-upgrade-procedure@1.1.0`，含 3 步 instruction、
1 条 `validation_rules`、1 条**真实 memory 证据**（经后端解析器校验为 `valid`）。
中文分支字节数显著高于字符数（7128 vs 2886），用于覆盖多字节最坏情况，避免平均值掩盖。

---

## 4. A/B/C/D 对照（同夹具、同排序、同请求序列、3 次重复）

核心预算指标 = **最终注入的可见 payload**；`A` 为删除任何工具输出前的全文基线。

| 组 | 构造 | 字符 | UTF-8 字节 | proxy_units（非 tokenizer） |
|---|---|---|---|---|
| **A** | 全量工具输出直接拼上下文（旧行为） | 16434 | **24350** | 11053 |
| **B** | 仅卸载：短摘要 + ref 索引（真实画布视图） | 1065 | **1171** | 356 |
| **C** | 卸载 + 画布 + 按需下钻（1 节点详情 + 1 原文） | 6700 | **11198** | 5639 |
| **D** | 治理 + 预算/Loadout 召回（单独计量，不混入 A/B/C 平均） | 1832 | **1992** | 601 |

3 次重复的离散度：A/B/C 的 `utf8_bytes` 标准差均为 **0.0**（min=max=mean）——
夹具与请求固定，因此结果确定、可重复；这不是「只挑最好一次」。

压缩比例（相对 A 的全文基线）：

| 对照 | 字符降幅 | UTF-8 字节降幅 | 是否达 30% 阈值 |
|---|---|---|---|
| B vs A | 93.52% | **95.19%** | 是 |
| C vs A（均值） | 59.23% | **54.01%** | 是 |
| C vs A（最差一次） | 59.23% | **54.01%** | 是 |

> **不冒称 token 目标**：未捆绑固定版本 tokenizer，`exact_tokens` 一律为 `null`，
> 报告里只有字符/字节 + 明确标注为代理口径的 `proxy_units`。
> 字节降幅作为**降级证据**满足 30% 目标（`benefit_pass_with_byte_degradation_evidence=true`），
> 但报告中 `exact_token_target_verified` 保持 `false`。

### 4.1 完整性与额外成本

| 指标 | 实测 |
|---|---|
| A 中可见的关键细节 | 16 / 16 |
| B（仅摘要+索引）可见的关键细节 | 0 / 16（设计如此：只留摘要与 ref 指针） |
| C 按需下钻后可恢复的关键细节 | 16 / 16 |
| 选中分支（中文 `branch-b-migrate`）当次可见细节 | 4 / 4 |
| **原文逐字节恢复** | `true`（`ref` 返回内容与夹具 body 全等） |
| 所有 ref 都在摘要索引中 | `true` |
| 额外下钻调用 | 2 次（node_detail + ref_content） |
| 额外下钻延迟 | **2.901 ms**（1.67 ms + 1.23 ms） |
| 下钻响应体 | 2454 B / 7369 B |

即：**B 压缩最狠但不含细节**；**C 用 2 次极廉价的按需调用换回全部 16 条关键细节与逐字节原文**，
而注入体积仍只有全文基线的 46%。

---

## 5. 硬性不变量（9/9 通过）

| 不变量 | 证据 | 结果 |
|---|---|---|
| Solo 无额外服务可运行 | 单进程 `lightmem-kernel`；`external_services_required=[]`；healthz `status=ok` | ✅ |
| 默认兼容（可选路由关闭） | 不带 flag 启动：`/task-canvas/*`、`/tools/memory/recall/budget`、`/assets` 均 **404**，且日志无 `task canvas enabled`；带 flag 后同一路由 200 | ✅ |
| SQLite 重启恢复 | 停进程后用同一 DB + archive 重启：`state_restored=true`，4 个节点状态与摘要全等 | ✅ |
| 原文可验证（逐字节） | 重启后 4 条 ref 的 `content_match=true`，sha256 与夹具一致 | ✅ |
| 权限/状态隔离 | 跨租户画布 403/404、跨租户 ref 403/404、陈旧 `expected_version` → 409、悬空 ref → 409 | ✅ |
| 治理证据 + 状态机 | `draft→reviewed→active` 均 200，证据 `state=valid`；反证 `draft→active` → **409**；`POST /loadouts` → 201 | ✅ |
| 持久审计 + 权限隔离 | 重启后治理角色读到 **3 条**审计；普通用户读审计 → **403** | ✅ |
| 预算不超限 + 负预算拒绝 | `max_items=2/max_chars=48/max_bytes=144` → `items=1, chars=48, bytes=88`；负预算 → 400/422；`tokens_counted=false`（不伪造 token） | ✅ |
| 未新增第三方依赖 | `new_third_party_dependencies=[]`；`go.mod`/`go.sum` 未改动 | ✅ |

---

## 6. 轻量运行审计（同环境实测）

| 项 | 实测值 |
|---|---|
| 进程数 | 1（仅 `lightmem-kernel`；无 PG / Redis / RabbitMQ / MinIO / Qdrant） |
| SQLite 文件 | 225,280 B |
| 归档（RefStore）盘占用 | 48,480 B（4 条原文，含共享别名文件） |
| profile | 1,898 B |
| 进程日志 | 14,990 B |
| 整轮实验耗时 | 2.9 s（含 2 次启停 + 45 条 HTTP 请求） |
| 新增依赖 | 无 |

部署与维护复杂度对比：Solo 档为**单二进制 + 一个 SQLite 文件 + 一个归档目录**，
对比 PG/Qdrant 多后端（需独立服务、连接池、迁移与运维），复杂度差异是数量级的，
本卡的全部收益均在零额外服务的前提下取得。

---

## 7. 明确未测（不写入「已支持」）

1. **真实模型 tokenizer / 精确 token 降幅** —— 无固定版本 tokenizer，只报字符/字节（§4）。
2. **PostgreSQL / Qdrant 跨后端真机** —— 未连接真实实例；PG 路径沿用 T-1238/T-1239 的未测边界。
3. **真实在线 LLM 端到端任务成功率与 token 用量** —— 无在线模型条件，未跑。
4. **异步提炼 / 混合检索插件** —— 明确不在本卡范围，交由 T-1241 的条件试点评估。
5. 浏览器端人工体感（画布/摘要的阅读体验）—— 未做人工实测。

---

## 8. 已知限制与失败模式

- `LocalRefStore` 的路径解析以 **ref 的 32 位十六进制**为文件名（`<archive>/<hex[:2]>/<hex32>`），
  而源码注释写的是 `<hex[2:]>`。夹具按实际实现落盘（同时写全 digest 别名以向前兼容）。
  这是**注释与实现不一致**，不影响正确定义（`Stat` 会重算并校验完整 digest），但建议后续统一注释。
- `go.mod` 将 `gopkg.in/yaml.v3` 标为 `// indirect`，而 `kernel/go.mod` 直接依赖它 —— 属既有状态，本卡未改动。
- 预算在 `max_chars=48` 时对单条中文 Skill 摘要做 rune 边界截断（`truncated=true`，
  `truncation_reason=max_chars+max_bytes`），这是**期望行为**，且不影响不超限。
- 治理召回 `/assets/recall` 返回 0 条（查询词未命中该 Skill 的触发词），
  但同一 Skill 在预算召回中按 `keyword:lightmem` 命中并正确注入
  （`budgeted_recall_skill_items=["eval-skill-upgrade-procedure"]`）。
  如实记录，未为凑数调夹具。

## 9. 回滚方式

全部为本卡新增文件，删除即可完全回滚，无生产状态变更：

```
scripts/verify_lightmem_upgrade.py
tests/test_lightmem_upgrade_acceptance.py
eval/context_assets/{fixtures.py,results/}
docs/plans/lightmem-upgrade-20261223-results.md
```

未改 `kernel/` 任何源码、未改 `go.mod/go.sum`、未改部署与凭据。

---

## 10. 判决与下一步建议

**GO。** 依据：9/9 硬性不变量通过；相对全文基线 B 降 95.19% 字节、C 降 54.01% 字节（含最差重复），
且 C 能通过 2 次共约 2.9 ms 的下钻完整恢复 16/16 关键细节与逐字节原文。
收益在轻量前提（单进程 + SQLite）下取得，未新增任何依赖或外部服务。

下一阶段建议：

1. 补齐 **固定版本 tokenizer** 适配器（T-1239 已有 `TokenCounter` 注入点，缺的是生产注入），
   届时可把「字节降幅」升级为**精确 token 降幅**结论。
2. 在真实 PG/Qdrant 实例上复跑本脚本（脚本已支持 `--profile` 切换），把跨后端从「未测」变「已测」。
3. 把本脚本接入 CI 作为**回归门禁**（`--repeats 3`，约 3 s + 一次 16 s 级构建），
   并保留反证用例（本卡已实现，破坏证据即 `NO_GO`）。
4. 异步提炼 / 混合检索（T-1241）应在上述 tokenizer 与真实负载数据到位后再判准入，
   本报告不构成其上线依据。
