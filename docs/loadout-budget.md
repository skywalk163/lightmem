# 召回硬预算、token 适配与 Loadout 装配（T-1239）

本文档对应 lightmem 的 P2-B3 增量能力：为**显式启用的新召回/装配入口**提供硬预算、真实 tokenizer 适配器、版本化 Loadout 策略与治理安全的 Skill/记忆混合装配。

## 1. 默认关闭与兼容边界

- 新能力默认**关闭**：kernel 需要 `-loadout-budget` 或环境变量 `LIMS_LOADOUT_BUDGET=1` 才注册下列路由；未开启时 `routeHooks` 不变。
- 开启后会一起注册 T-1237 `/skills*`、T-1238 `/assets*`、T-1239 `/loadouts*` 与 `POST /tools/memory/recall/budget`。
- 旧端点 `POST /tools/memory/recall`、`GET /search` 的路由、参数、默认输出零改动；旧入口不读取新预算参数，也不返回新装配字段。
- MCP 仍是 T-1236 风格的薄适配：`lightmem_recall` 的原有参数与默认调用行为不变；工具 schema 新增可选参数，只有显式传 `max_items/max_chars/max_bytes/max_tokens/timeout_ms/loadout_id/loadout_version/task/team_id` 等新参数时才调用 `POST /tools/memory/recall/budget`。未开启路由时新参数返回明确工具错误（不会静默退回旧入口）。

## 2. 预算语义（`kernel/recall_budget.go`）

`RecallBudget` 字段：

| 字段 | 语义 |
|---|---|
| `max_items` | 最多装配条目数（含 Skill 与记忆） |
| `max_chars` | **UTF-8 rune 数**上限（明确不是字节，也不是 token） |
| `max_bytes` | **UTF-8 编码字节数**上限，实际执行并按 rune 边界截断，不产出非法 UTF-8 |
| `max_tokens` | 需要注入真实 `TokenCounter` 适配器；**没有适配器即报错，绝不把字符数改名成 token** |
| `timeout_ms` | 请求内超时（毫秒）；0 表示默认 10000ms |

规则：

- 负数/`timeout_ms` 为负、或没有任何硬上限（四项全 0）→ `ErrRecallBudgetInvalid`（HTTP 422 `recall_budget_invalid`）。
- 选择顺序：按 Loadout 显式 `priority` 降序，同优先级保持召回原顺序（记忆为 RRF 融合顺序，不改写 RRF 排名）；贪心尝试每个候选。
- 任一维度累计到上限即停止或在类别配额满时跳过该类别项；单个超长候选可截断，若 UTF-8 首字符都放不下则跳过并继续找可放入项，**不允许超长候选导致全空**。
- 预算计数只统计将注入的正文字段 `Text`；`Title/Summary/EvidenceRefs` 等 provenance 元数据不填充正文、也不扩大注入文本预算（若额外返回 trace 必须单独测量）。
- 输出始终带：稳定 `kind/id/version/category/priority/score/rank`、`truncated/truncation_reason`、`included_runes/included_bytes/included_tokens`、`evidence_refs`、预算 `usage`（含各维度剩余，-1 表示无限制）与显式 `degradations`/`timed_out`/`degraded`。
- 超时/取消：保留已经完整装好的已授权条目，标记 `timed_out`（DeadlineExceeded）或 `canceled` 降级原因，不把部分结果冒充完整成功；空结果始终为非 nil 空数组。

### 2.1 TokenCounter 适配器契约

**部署状态：** `lightmem-kernel` 的当前装配传入 `nil` counter，尚未内置/注入生产 tokenizer。因此 `max_tokens` 会明确失败；`max_items/max_chars/max_bytes` 可独立使用，真实 token 计数需部署方在嵌入代码中通过 `BudgetRecallService.SetTokenCounter` 注入适配器。

```go
type TokenCounter interface {
    Name() string
    Version() string
    Count(text string) (int, error)
}
```

- 生产部署必须注入真实 tokenizer 适配器（`BudgetRecallService.SetTokenCounter`）；本仓库不内置伪 tokenizer，也不提供字符近似兜底。
- `Name` 与 `Version` 必填，并在响应 `usage.tokenizer` / `usage.tokenizer_version` 与 `usage.tokenizer_basis` 中暴露计数口径。
- 适配器返回精确 token 数；无法计数、版本未知或返回负数都按错误处理：token 硬预算下该候选被跳过并记 `token_count_error` 降级；无 token 预算的可选测量失败时 `tokens_counted=false`、`tokens=0` 并显式降级（不伪装成真实计数）。
- 误差口径由注入适配器负责（`usage.tokenizer_basis` 明确声明“adapter-reported exact token count of injected Text field; adapter owns tokenizer version and error bound”）。
- 单元测试里的 `fixture-bpe@v1.0.0-test` 仅是可重复测试夹具，不是生产 tokenizer。

## 3. Loadout 配置（`kernel/loadout.go`）

Loadout 是轻量、版本化、不可变的策略配置（新表 `loadout_configs` / `loadout_heads`，幂等建表，不改旧迁移），不做大 DSL、不引入后台拉取或独立网络服务。

- 维度：`scope.tenant_id` 必填，可选 `team_id/agent_id/role/task/project_id` 匹配；`role` 比较不区分大小写。
- 类别：每个类别定义 `asset_kind`（`memory` 或 `skill`）、记忆类必须列 `memory_kinds`（类别间不得重叠且最多一个 skill 类别）、显式 `priority` 与可选 `max_items/max_chars/max_bytes` 配额。
- 预算：`default_budget` 在请求未指定字段时补齐；`max_budget` 是硬上限（请求超出或未指定时也会被限制并标 `loadout_max_budget_clamped` 降级）。
- 版本：semver，严格递增；同版本不可重复，旧版本永久保留可查；head 指向当前版本。
- 解析/匹配：显式 `loadout_id`/`loadout_version` 优先（仍受租户边界约束）；否则匹配当前 head，按 scope 非空维度数量取最高特定度。同一最高特定度多个匹配 → `ErrLoadoutAmbiguous`（HTTP 409）；仅当无普通匹配时才考虑 `is_default=true` 的显式回退；多个默认同样歧义；无匹配 → `ErrLoadoutNotFound`（HTTP 404），**绝不静默放开全量**。
- 权限/租户隔离：读取限定同租户；发布/编辑只允许认证令牌中的 `admin/governance/loadout_admin` 角色且 tenant 必须与 token 一致（伪造 `created_by` 也拒绝）。

### 3.1 Agent/角色选择契约

- 认证请求：`tenant_id`、`user_id`/`viewer`、`agent_id` 必须与 token 身份一致，否则 403；`role` 必须来自 token `roles`，否则 403。未显式传 `role` 时取 token 首个 role（顺序即 token 配置顺序）。
- 未认证兼容透传路径：可传 `tenant_id/user_id` 做租户/可见性透传，但**忽略 body/query 的 `role`**，不能凭空获得角色；要使用角色专属配置只能由认证请求选择，或显式指定 `loadout_id`（仍只读同租户）。
- 配置编辑/读取均按租户隔离；Loadout 只决定允许类别/优先级/配额/上限，不替代权限过滤。

## 4. 装配流程与安全边界

`BudgetRecallService.RecallWithBudget`：

1. 解析 Loadout（失败显式返回，不放开全量）。
2. 合并请求/默认/MaxBudget 预算并校验。
3. 记忆召回：把 Loadout 允许的 memory kinds 作为硬过滤传入既有 `RecallAndFuse`（保留 RRF 排序/请求级融合副本，权限/项目/时间在排序前过滤）。
4. Skill 召回：只从 T-1238 治理目录 `RecallGovernedActive` 取 `active + 证据有效 + 权限/租户/项目/触发匹配 + 未过期` 的候选，保留证据引用/摘要/trust；draft/deprecated/私有/跨项目/跨租户/过期/证据失效一律不进入候选，更不会因预算截断被重新装入。
5. 用同一排序与预算做 `AssembleContext`；所有 allowlist/配额/截断发生在权限与状态硬过滤之后。
6. 输出稳定 JSON，含 `memory_candidate_count`、`skill_candidate_count`、`skill_excluded_by_evidence`、`skill_excluded_by_governance` 等可观测计数。

常规 fact 仍走既有融合；Skill 只在治理通过且触发/权限匹配时作为 Loadout 可配置的高阶候选；不按温度 L2/L3 写死优先级。

## 5. 新增 HTTP 端点

- `POST /tools/memory/recall/budget`：新预算召回入口（严格 JSON，拒绝未知字段）。
  - 请求字段：`query`（或 `text`）、`tenant_id/viewer/user_id/agent_id/role`、`team_id/project_id/task`、`include_archived/as_of/fetch_top_k`、`loadout_id/loadout_version`、平铺预算 `max_items/max_chars/max_bytes/max_tokens/timeout_ms`。
  - 响应：`BudgetRecallResponse`（`items`、`usage`、`truncated_items`、`excluded_counts`、`degraded`、`degradations`、`timed_out`、`loadout_id/version` 等）。
  - 错误：400 未知字段/坏 JSON；403 身份/角色/租户伪造或无权限；404 无匹配 Loadout；409 Loadout 歧义；422 预算非法或 `tokenizer_unavailable`；503 能力未启用。
- `POST /loadouts`：发布不可变新版本（201；冲突 409；校验 422；非管理角色 403）。
- `GET /loadouts?tenant_id=...`：列出当前 head 版本（租户隔离）。
- `GET /loadouts/resolve?...`：按选择器解析当前 Loadout。
- `GET /loadouts/{loadout_id}?tenant_id=...&version=...`：读取指定/当前版本。
- `GET /loadouts/{loadout_id}/versions?tenant_id=...`：列出版本历史。

## 6. 可重复 A/B 度量与限制

`CompareAB` 辅助对同一候选排序与同一 Loadout 的“无预算全量基线”与“紧预算装配”做本地测量，输出：注入条目数、实际字符（rune）/UTF-8 字节/真实 tokenizer token 数与版本、截断条目数、被省略条目 ID、字符/字节/条目缩减比例、降级/超时标记；同时显式列出被省略的有用候选，不只报节省。

当前单测夹具 A/B 原始测量（`TestRecallBudgetABMeasurementAndRRFOrderUnchanged`，固定夹具 `fixture-bpe@v1.0.0-test`）：

- 基线：5 条，167 chars，383 UTF-8 bytes，120 tokens。
- 紧预算（max_items=3, max_chars=48, max_bytes=144, max_tokens=36）：2 条，46 chars，110 UTF-8 bytes，36 tokens；截断 1 条。
- 缩减：121 chars（72.46%）、273 bytes（71.28%）；省略条目 3/5（60%），被省略有用信息：`memory:mem-1@1`、`memory:mem-4@4`、`memory:mem-3@1`。
- 保留的高优先项：`skill:skill-release@1.1.0`、`memory:mem-2@2`（任务状态 goal，priority 70）；记忆相对 RRF 顺序未变。
- 局限：该夹具只能证明上下文装配层的节省与保留项；**端到端任务执行成功率与后续成本必须在真实任务链路单独 A/B 测量**，不能用本地 token 节省替代，也不能忽略被省略信息的影响。

其他限制：

- PG 后端走同一 SQL 与方言占位符重写，未在 CI 实机验证；SQLite 实测。
- 未新增第三方依赖/外部模型/代理进程；不改旧存储迁移；不重做 BM25/RRF/向量索引；不引入异步提炼 worker。
- 字符/字节预算仍是硬限制；没有注入真实 tokenizer 时不能宣称精确 token 预算。
- 默认关闭时旧协议完全不变；开启后新路由显式暴露，旧 `/tools/memory/recall` 与 `/search` 仍保持默认输出/参数不变。
- 本系列 T-1233～T-1240 已完成并合入，T-1241 独立评估 `defer`；没有新增异步提炼 worker、外部索引或在线模型依赖。默认启动仍为 Solo 单进程 + SQLite，运维与测试边界见 [验收报告](plans/lightmem-upgrade-20261223-results.md)。
