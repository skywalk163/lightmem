# Skill 资产模型与最小召回（T-1237 / P1-B1）

> 状态：T-1237 已完成并合入，**默认关闭**。旧 `/search`、`/tools/memory/recall`、MemoryKind
> (`event/fact/preference/procedure/goal`) 与 `PkgSkill` 语义均未改动；`lightmem-kernel` 仅在
> `-loadout-budget` 或 `LIMS_LOADOUT_BUDGET=1` 时调用 `EnableSkillRoutes(srv)` 并挂载 `/skills*`；
> 也可在嵌入程序中显式调用。本页的 `/skills` 契约不等于已经过资产治理审核（见 [资产治理](asset-governance.md)）。

## 1. 模型（`kernel/skill_asset.go`）

一条 `SkillAsset` 是一个可版本化的「候选做法」，不是应用包、不是自动执行脚本：

| 字段 | 说明 |
|---|---|
| `asset_id` | 稳定资产标识（创建时可省略，由服务端生成 `skill-<16hex>`） |
| `version` | 严格 semver `MAJOR.MINOR.PATCH`，不可变版本号 |
| `name` / `summary` | 名称（≤128 rune）与摘要（≤1000 rune） |
| `scope` | `tenant_id`、`owner`、`project_id`、`roles`、`visibility`、`permission`、`shared_with_tenants` |
| `triggers` | 确定性触发条件：`keywords` / `projects` / `tasks` / `tags`（至少一项非空） |
| `boundary` | `exclude_keywords` / `exclude_projects` / `require_confirmation` / `notes` |
| `steps` | 有序步骤（`order>0` 唯一、`title`/`instruction` 非空，≤50 步） |
| `validation_rules` | 验证规则（`id` 唯一、`description` 非空、`kind` ∈ `contains|equals|regex|manual`） |
| `evidence_refs` | 至少一条来源证据引用：`kind` ∈ `memory|task|doc|url|verification|audit`、`ref` 非空且不含换行 |
| `lifecycle_status` | `draft|reviewed|active|deprecated|archived`（T-1237 创建默认 `draft`） |
| `confidence` | `[0,1]` 仅作展示/排序辅助，不能绕过状态与权限过滤 |
| 时间戳 | `created_at`、`updated_at`、`published_at`、`expires_at`（过期不召回） |

校验失败返回 `*SkillValidationError`（带字段定位）并包装 `ErrSkillValidation`，
HTTP 映射 422；重复/冲突版本映射 409；越权映射 403；不存在 404。

说明：`PkgSkill`（应用包类型）与 `MemoryKind=procedure` 是既有语义，本功能不覆盖、
不混用 `Memory.Version`。`SourceEvidence`（origin/snippet）也不替代 `evidence_refs`。

## 2. 不可变版本与存储（`kernel/skill_store.go`）

使用现有 SQLite/PG 连接的**新表**（`CREATE TABLE IF NOT EXISTS`，不改旧 migrations、
不新增第三方依赖）：

| 表 | 作用 |
|---|---|
| `skill_asset_versions` | `(tenant_id, asset_id, version)` 主键，`data` 为完整版本 JSON；只 INSERT，不改写 |
| `skill_asset_states` | `(tenant_id, asset_id, version)` 主键，保存有效生命周期状态/原因/操作者/时间 |
| `skill_asset_heads` | `(tenant_id, asset_id)` 主键，`latest_version` 与 `current_version` 指针 |

- `CreateVersion`：创建资产首个版本，资产已存在返回 `ErrSkillAssetExists`。
- `PublishVersion`：仅允许版本号**严格大于**当前 latest；重复版本 `ErrSkillVersionExists`，
  旧版本号 `ErrSkillVersionNotNewer`；跨版本不得修改 `tenant_id` / `owner`。
  默认 `active`（显式 `draft` 时只更新 latest，不替换 `current_version`）。
- `SetStatus`：只改状态表，不删正文；`active` 会同步 `current_version`。
- `ListVersions` 按 semver 升序返回当前与历史，历史正文保持不变。
- SQLite 已用真实文件重启测试；PG 分支使用同一 SQL 与 `$n` 占位符重写，但本卡
  执行环境无 PG 实例，**PG 未实测**（重启/隔离以 SQLite 为准）。

## 3. 范围与权限

沿用现有 tenant/visibility/permission/roles 模型：

| visibility | 可读条件 |
|---|---|
| `private` | 同租户且 actor 是 owner |
| `shared_user` | 同租户且 owner / permission.readers / writers |
| `tenant` | 同租户 |
| `cross_tenant` | 同租户，或本租户在 `shared_with_tenants` 且有身份 actor |
| `public` | 任意有身份 actor（写/改仍须 owner/同租户） |

- `scope.roles` 非空时主体角色必须命中。
- 写/发布：同租户 + owner / `permission.writers` / `admin`；跨租户一律拒绝。
- 审核/治理：`SkillCanGovern` 需 `admin|reviewer|governance|auditor` 角色，写权限不等于审核权限。
- 已认证请求的 tenant/owner 以 token 为准；body/query 伪造不同 tenant/owner 返回 403。
- 响应未知 JSON 字段拒绝（`DisallowUnknownFields`，防止 body 注入 `roles` 等）。

## 4. 显式 Skill 召回

`SkillStore.Recall`（HTTP `POST /skills/recall`）：

1. 租户/可见性/角色硬过滤在排序前；跨租户未授权资产不进入统计（防存在性泄漏）。
2. 仅返回当前版本中 `lifecycle_status == active` 且未过期的资产；draft / reviewed /
   deprecated / archived 不静默召回。
3. 触发匹配是声明的确定性规则：每个非空维度都必须满足（项目、任务、标签、关键词）；
   `boundary` 排除关键词/项目命中直接拒绝。同项目命中、不同项目不命中。
4. 排序复用请求级 `RankFusion` 适配器（不复制 RankFusion、不改共享状态）。
5. 仅返回候选摘要、版本、触发依据与证据引用，**不返回/不自动执行 steps**。

## 5. HTTP 端点与启停

启用（内核生产入口已接线到 `cmd/lightmem-kernel/main.go`；也可在嵌入程序或测试中显式调用）：

```go
kernel.EnableSkillRoutes(srv) // 追加一条 routeHook；不调用则旧 Handler 完全不变
```

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/skills` | 创建 Skill 版本（默认草稿；返回 201） |
| `GET` | `/skills?tenant_id=&viewer=&project_id=&status=` | 列出当前版本（按权限过滤） |
| `GET` | `/skills/{asset_id}?tenant_id=&viewer=&version=` | 读取当前或指定版本 |
| `GET` | `/skills/{asset_id}/versions?tenant_id=&viewer=` | 列出当前与历史版本 |
| `GET` | `/skills/{asset_id}/versions/{version}?tenant_id=&viewer=` | 读取指定版本 |
| `POST` | `/skills/{asset_id}/versions` | 发布新版本（只接受 `active`/`draft`） |
| `POST` | `/skills/recall` | 显式 Skill 召回，返回候选摘要与证据引用 |

认证模式下使用 `Identity`（token）：`tenant_id` 与 owner/viewer 必须与身份一致。
未启用鉴权的透传路径显式使用 `tenant_id` / `owner` / `viewer`，但无法获得角色权限。
响应中的证据引用是来源标识（如 memory_id），读取方应按原记忆的权限再获取内容。

## 6. 验证与回退

- 测试：`cd kernel && go test ./... -count=1`（新增 `TestSkill*`/`TestAssetVersion*`）。
- 回退：不调用 `EnableSkillRoutes` 即无新路由；Skill 新表独立，不影响旧表；
  如需清理可删除三张 `skill_asset_*` 表，旧记忆数据不受影响。
- 后续已在同系列交付：T-1238 审核状态机、证据与持久审计（`/assets*`），T-1239 预算/Loadout（同一 `-loadout-budget` 开关）；它们仍是默认关，详见对应文档。
- 未覆盖：PG/Qdrant 实机验证；启动接线与端到端实测以 SQLite Solo 为主。未注入真实 tokenizer 时预算入口的 `max_tokens` 明确返回 `tokenizer_unavailable`。
