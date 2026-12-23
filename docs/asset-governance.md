# Skill 资产治理：目录、证据链、状态机与持久审计（T-1238 / P2-B2）

本文档描述 T-1238 在 T-1237 Skill 资产模型之上的治理层。实现位于：

- `kernel/asset_governance.go`：治理记录、证据解析、状态机、可信度、审计、GDPR 清理
- `kernel/asset_catalog.go`：目录可见性、证据链视图、治理过滤召回、可观测计数
- `kernel/asset_governance_http.go`：`/assets*` HTTP 路由（显式 `EnableAssetGovernanceRoutes` 启用）
- 复用 T-1237：`SkillStore`、不可变版本表 `skill_asset_versions`、状态表 `skill_asset_states`、指针表 `skill_asset_heads`

> 兼容性：不改旧 `MemoryKind`（event/fact/preference/procedure/goal）、旧 `/memories` `/search` `/tools/memory/recall` 路由与旧表结构；未调用 `EnableAssetGovernanceRoutes` 时 `routeHooks` 不变、零回归。T-1239 已在 `main.go` 接线：`-loadout-budget` 或 `LIMS_LOADOUT_BUDGET=1` 同时启用 `/assets*` 等新路由，默认仍关。

## 1. 治理数据表（新增，幂等创建）

| 表 | 用途 |
| --- | --- |
| `asset_governance` | 每个 `(tenant_id, asset_id, version)` 的治理元数据 JSON：范围快照、生命周期状态、可信度、证据链状态、审核/激活/弃用/归档人及时间、原因 |
| `asset_audit` | 只追加的持久审计：`audit_id`、租户、资产、版本、操作者、动作、前后状态、脱敏原因、最小化 detail、时间 |

生命周期状态仍写回 `skill_asset_states`，因此 T-1237 的普通 Skill 召回、`GetCurrent` 与治理目录看到同一份状态，不维护两份真源。`skill_asset_versions` 正文保持不可变。

## 2. 证据链（Evidence Chain）

每条 Skill 保存至少一条 `evidence_refs`（T-1237 校验）。治理层为每条证据维护独立状态：

| 状态 | 含义 |
| --- | --- |
| `valid` | 来源可访问且与当前租户权限匹配（默认解析器支持 `kind=memory`，通过 `StorageBackend.Get(tenant)` 校验，跨租户/不存在不可伪造） |
| `missing` | 来源未找到或当前租户无权访问 |
| `stale` | 来源存在但快照超过验证器允许时效（由注入的 `EvidenceResolver` 返回） |
| `deleted` | 之前为 `valid`，刷新时来源已不可访问 |
| `unverified` | 该 `kind` 未配置真实验证器（例如 `doc`/`url`），**不会**伪造 `valid` |

- 默认解析器 `BackendEvidenceResolver`：只有 `kind=memory` 会查存储后端；其他 kind 诚实标记 `unverified`。
- 可注入自定义 `EvidenceResolver`（`NewAssetGovernanceService(store, backend, resolver)`）实现任务/文档/审计证据的真实校验；`Describe()` 写入证据链视图。
- 审核（`reviewed`）与激活（`active`）前会刷新证据；至少一条 `valid` 才允许通过，否则返回 `ErrGovernanceEvidenceInvalid`（HTTP 409 `evidence_invalid`）。
- 召回结果与证据链视图返回证据引用 ID/kind/ref/title/摘要/digest/状态，**不返回步骤正文**。

## 3. 生命周期状态机

```
draft ──► reviewed ──► active ──► deprecated ──► archived
  │           │             ▲            │             │
  │           ├──► draft    │            ├──► draft    ├──► draft
  │           └──► archived │            └──► archived │
  └──► archived / reviewed  └──────────────────────────┘（仅重审路径 draft→reviewed→active）
```

合法转移白名单（`AssetTransitionAllowed`）：

| from \ to | draft | reviewed | active | deprecated | archived |
| --- | --- | --- | --- | --- | --- |
| draft | - | ✅ | ❌ | ❌ | ✅ |
| reviewed | ✅ | - | ✅ | ❌ | ✅ |
| active | ❌ | ❌ | - | ✅ | ❌ |
| deprecated | ✅ | ❌ | ❌ | - | ✅ |
| archived | ✅ | ❌ | ❌ | ❌ | - |

- 不允许 `draft→active` 跳过审核，不允许 `deprecated/archived→active` 静默恢复；必须走 `draft→reviewed→active` 显式重审。
- 所有转移 `reason` 必填（HTTP 422 `reason_required`）。
- 审核/激活需要 `reviewer`、`governance` 或 `admin` 角色（仅写权限/owner 不行）；且审核者不得是版本作者（`ErrGovernanceSelfReview`，HTTP 403 `self_review_forbidden`）。
- 激活新版本时，同资产其他 `active` 版本自动置为 `deprecated`（原因 `superseded by <version>`），写 `superseded` 审计，并把 `skill_asset_heads.current_version` 指向新版本。
- 非审核转移（deprecated/archived/draft）允许 owner/writer 或治理角色；跨租户一律禁止。
- 新版本通过 `PublishGovernedDraft` 追加为 `draft`，不会自动替换当前 active；owner/tenant 跨版本不可改。

## 4. 目录与历史可见性

`CatalogService.ListCatalog`：

- **普通模式（默认）**：仅返回当前 `active`、调用方在 `scope`/可见性/权限范围内、未过期、治理记录存在且至少一条 `valid` 证据的资产。
- **历史模式（`include_history=true`）**：仅 `admin`/`reviewer`/`governance`/`auditor` 角色可用，返回全部版本（仍受 `SkillCanRead` 约束，跨租户/私有不可见），并携带真实状态（含未通过审核、证据已失效、已过期等），`current` 仅在 head 的 `current_version` 明确指向该版本时为真（仅草稿资产不会被标为 current）。
- 项目过滤匹配 `scope.project_id` 或 `triggers.projects`。
- `GetEvidenceChain`：active 版本普通读者可读；非 active 版本（草稿/历史/弃用/归档）需要治理角色或资产写权限。
- `RecallGovernedActive`：先复用 T-1237 `SkillStore.Recall` 完成权限/状态/过期/触发匹配与排序（`rank_fusion_adapter`），再过滤掉治理记录缺失或无有效证据的候选，最后应用 `top_k`；因此无效候选不会挤掉有效候选。返回证据引用、摘要、可信度与排除计数。

## 5. 可信度（Trust）

`AssetTrust{level: untrusted|provisional|trusted, score, verification_count, last_verified_at, verified_by}`：

- 默认新草稿为 `provisional`、score 0；独立于权限与是否可执行，修改可信度不会改变生命周期或权限。
- 只有 `admin`/`reviewer`/`governance` 可更新；`reason` 必填；`score` 必须在 `[0,1]`。
- 设为 `trusted` 时记录 `last_verified_at` 与 `verified_by`，并写审计 `trust_update`。

## 6. 持久审计与脱敏

动作：`register`、`register_version`、`transition`、`superseded`、`trust_update`、`refresh_evidence`、`cleanup`。

- 记录租户、操作者（token 身份优先）、动作、资产 ID/版本、前后状态、时间、原因与最小化 detail（例如 `evidence_valid=1;evidence_total=2`）。
- **永不写入** Skill 摘要/步骤正文/证据正文；`reason` 与 `detail` 统一脱敏：邮箱→`[redacted-email]`、11 位手机号→`[redacted-phone]`、`token/secret/password/api_key/密码` 等赋值→`[redacted]`，并限制长度（换行折叠为空格）。
- 查询 `ListAudit`：必须同租户；`admin`/`auditor`/`reviewer`/`governance` 可查，或资产 owner/writer 可查自身资产审计；跨租户即使 admin 也返回 `ErrGovernanceForbidden`。
- 审计写入与状态/治理记录更新在同一 SQL 事务中提交；跨重启持久化（SQLite 文件测试覆盖）。

## 7. GDPR / 清理墓碑

`CleanupAsset(ctx, principal, tenant, assetID, reason)`：

- 权限：同租户的 owner/writer，或 `admin`/`governance`；
- 在同一事务删除 `asset_governance`、`skill_asset_states`、`skill_asset_versions`、`skill_asset_heads` 中该资产全部版本；
- 保留 `asset_audit` 全部历史（含一条 `cleanup` 墓碑，detail 仅写删除版本数与证据数，reason 脱敏）；
- 清理后资产从目录/召回/显式读取中消失，重复清理返回 `ErrGovernanceNotFound`。
- 注意：仅清理本治理层资产与证据记录；被证据引用的底层 memory 需由既有 GDPR 端点单独清理。

## 8. HTTP 端点

启用：`lightmem-kernel` 以 `-loadout-budget` 或 `LIMS_LOADOUT_BUDGET=1` 启用（同时装配 `/skills*`、`/assets*`、`/loadouts*` 与硬预算召回）；嵌入程序可在 `NewAPIServer` 后显式调用 `EnableAssetGovernanceRoutes(srv)`（单独调用仅追加该治理路由，默认不改变 `routeHooks`）。与 `/skills` 路径不冲突。

| 方法 | 路径 | 说明 |
| --- | --- | --- |
| POST | `/assets` | 创建治理草稿（强制 draft） |
| GET | `/assets` | 目录（`include_history` / `status` / `project_id`） |
| GET | `/assets/metrics` | 新增治理计数快照（不改变旧 `/metrics`） |
| POST | `/assets/recall` | 治理目录召回（仅 active 且证据有效） |
| GET | `/assets/{asset_id}` | 读取治理记录（`version` 可选） |
| POST | `/assets/{asset_id}/versions` | 追加治理草稿版本 |
| GET | `/assets/{asset_id}/evidence` | 证据链与摘要（历史需权限） |
| POST | `/assets/{asset_id}/evidence/refresh` | 刷新证据状态并写审计 |
| POST | `/assets/{asset_id}/versions/{version}/transition` | 状态机转移（`to_status` + `reason`） |
| POST | `/assets/{asset_id}/versions/{version}/trust` | 更新可信度 |
| GET | `/assets/{asset_id}/audit` | 查询持久审计 |
| POST | `/assets/{asset_id}/cleanup` | GDPR 清理并保留审计墓碑 |

安全语义沿用 T-1237：请求体 1MB 限制、未知字段 400；认证身份（ctx `Identity`）的 tenant 为硬边界，body/query 伪造 tenant/owner 返回 403；角色只来自 token，不能从 body/query 伪造。错误码：403 `governance_forbidden`/`self_review_forbidden`，404 `governance_not_found`，409 `invalid_transition`/`evidence_invalid`，422 `reason_required`/`governance_validation_failed`。

## 9. 可观测指标（新增，不改旧指标语义）

`GovernanceMetricsSnapshot()` / `GET /assets/metrics` 返回进程级计数器：

- `assets_registered_total`
- `transitions_total`、`transition_to_<status>`
- `trust_updates_total`
- `evidence_refresh_total`
- `recall_excluded_evidence_total`、`recall_returned_total`

这些计数与既有 `MetricsCollector` / `/metrics` 隔离；响应带 `legacy_untouched: true` 标记。

## 10. 测试与已知边界

- 测试文件：`asset_governance_test.go`（状态机/权限/证据状态/反伪造/GDPR 清理/重启持久化）、`asset_catalog_test.go`（目录范围/历史权限/项目过滤/治理召回）、`asset_governance_http_test.go`（HTTP 权限/伪造/错误码/默认关闭零回归）。
- 重点用例：`TestAssetGovernance*`、`TestGovernanceState*`、`TestEvidenceChain*`。
- PG 后端走同套 SQL（`?`→`$n` 重写），但本机未连接 PostgreSQL 实机验证；SQLite 文件重启持久化已实测。
- `evidence.ResolvedAt` 取刷新时间；`stale` 语义依赖注入解析器；默认 memory 解析器只判定 valid/missing/deleted/unverified。
- 后续 T-1239 已交付硬预算/Loadout，并在预算装配入口过滤到 active + 有效证据；显式 `/assets/recall` 与 `/skills/recall` 的接口和触发匹配语义仍保留，不保证任意查询命中（T-1240 夹具中的部分查询即为 0 命中）。
- 独立条件试点 T-1241 已合入评估报告，结论 `defer`：不新增异步自动审核、外部索引或后台 worker。
