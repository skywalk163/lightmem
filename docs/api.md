# LightMem API 文档

> 版本：v0.2.1 + 轻量升级系列 ｜ 更新日期：2026-12-24 ｜ 原有核心端点对应 R19-A；新增内容为 T-1233～T-1241 合入后的适配。
> 原有路由与 `kernel/router.go` 的既有路由表对齐；新增端点由显式启用函数追加，OpenAPI 与本文只列实际实现。`lightmem-kernel` 通过开关装配，未启用时对应新路径不注册（404）。
> R19-A 变更：`GET /search` 参数口径统一（`q` 权威、`text` 兼容别名、空查询 400、无命中 `[]`）。
> 2026-12-24 适配：补齐任务画布、Skill/资产治理、预算召回路由索引与 `lightmem_recall` 的可选参数；保留旧接口默认语义。

## 目录

- [概述](#概述)
- [认证与权限模型](#认证与权限模型)
- [端点总表](#端点总表)
- [详细端点说明](#详细端点说明)
- [可选任务画布 REST](#可选任务画布-restt-1235t-1236)
- [Skill 资产与治理 REST](#skill-资产与治理-restt-1237t-1238)
- [召回预算与 Loadout 装配](#召回预算与-loadout-装配t-1239)
- [MCP 任务画布与召回适配](#mcp-任务画布工具t-1236)
- [错误码](#错误码)
- [SDK 示例](#sdk-示例)

---

## 概述

LightMem（光明记忆，LIMS）提供 RESTful HTTP API，覆盖记忆的**创建、检索、召回、更新、删除**全生命周期，以及 **GDPR 合规**端点。

### 基础信息

| 项目 | 值 |
|---|---|
| 协议 | HTTP / HTTPS |
| 数据格式 | JSON |
| 字符编码 | UTF-8 |
| 默认端口 | 8080 |
| 默认基地址 | `http://localhost:8080` |

### 启动服务

```sh
# 开发/测试模式：不提供持久化文件路径时 SQLite 为内存库，不跨进程保留数据
lightmem-kernel -backend-override sqlite -listen :8080

# Solo 生产持久化路径（默认 profile 的 SQLite 为文件）
lightmem-kernel -profile ../profiles/lims-solo.profile.yaml

# 可选增量能力（默认关；仅按需加对应参数；不会自动改已有部署）
lightmem-kernel -profile ../profiles/lims-solo.profile.yaml -task-canvas
lightmem-kernel -profile ../profiles/lims-solo.profile.yaml -loadout-budget
# T-1273：可选 JEPA 视觉插件（默认关；也可由 profile plugins.jepa.enabled / LIGHTMEM_PLUGIN_JEPA=1 开启）
lightmem-kernel -profile ../profiles/lims-solo.profile.yaml -plugin-jepa -jepa-endpoint http://127.0.0.1:8080 -jepa-timeout-ms 12000

# Family 模式（pgvector 后端，需配置 profile）；新治理/画布未在本轮真机验收
lightmem-kernel -profile ../profiles/lims-family.profile.yaml
```

---

## 认证与权限模型

LightMem 采用**租户隔离 + 用户可见性**双层权限模型，不依赖外部认证框架。

### 核心字段

| 字段 | 类型 | 说明 |
|---|---|---|
| `tenant_id` | string | 租户 ID，硬隔离边界。不同租户的记忆完全不可见。 |
| `user_id` | string | 用户 ID，用于归属与 GDPR 操作。 |
| `viewer` | string | 可见性过滤的观察者 ID。仅返回该 viewer 有权限看到的记忆。 |
| `visibility` | string | 可见性级别（合法值见 `kernel/model.go`）：`private`（仅 owner，且须同租户）/ `shared_user`（owner + `readers`）/ `tenant`（同租户任意 viewer）/ `cross_tenant`（`shared_with_tenants` 内）/ `public`（任意带身份 viewer）。**零值不匹配任何一级 ⇒ 不可见**。 |
| `permission` | object | 细粒度权限对象，如 `{"owner": "u1", "readers": ["u2"]}`；**`owner` 必填**（缺失 422）。 |

### 权限规则

1. **租户硬隔离**：`tenant_id` 是第一道过滤，跨租户请求返回空结果。
2. **可见性过滤**：`viewer` 参数决定返回哪些记忆，基于 `visibility` 和 `permission` 计算。
3. **GDPR 操作**：`export_all` / `cascade_delete` 需同时提供 `tenant_id` 和 `user_id`。

---

## 端点总表

| 方法 | 路径 | 说明 | 对应章节 |
|---|---|---|---|
| `GET` | `/health` | 服务探活（router.go 骨架） | — |
| `GET` | `/healthz` | 生产级健康检查（R9-A，main.go 外层挂载） | §5.3 |
| `GET` | `/profile` | 获取当前 profile 配置 | — |
| `POST` | `/memories` | 创建 / 幂等写入一条记忆 | §4.4 |
| `GET` | `/search` | 文本检索（`q` 权威 / `text` 别名；空查询 400） | §4.4 |
| `POST` | `/search/vector` | 向量检索（需 embedder） | §4.2 |
| `POST` | `/mem/router` | 记忆路由 + 多信号融合（Agent 直连） | §3.1 / §3.4 |
| `POST` | `/tools/memory/recall` | 跨层召回 + 多信号融合 | §3.1 / §3.4 |
| `POST` | `/tools/memory/save` | Agent 工具接口：保存记忆 | §4.4 |
| `POST` | `/tools/memory/update` | Agent 工具接口：编辑（追加新版本） | §4.1 |
| `POST` | `/tools/memory/feedback` | Agent 工具接口：用户反馈 | — |
| `POST` | `/tools/memory/forget` | Agent 工具接口：单条遗忘 | §7.5 |
| `POST` | `/lifecycle/run` | 手动触发分层生命周期扫描 | §3.10 |
| `GET` | `/metrics` | Prometheus / JSON 指标 | §5.3 |
| `GET` | `/metrics/kinds` | 各类型记忆计数 | — |
| `GET` | `/metrics/layers` | 各层记忆计数 | — |
| `GET` | `/search/trace` | 检索 trace（P3） | §3.4 |
| `GET` | `/audit/{memory_id}` | 单条记忆审计日志 | §5.3 |
| `GET` | `/audit` | 审计日志列表 | §5.3 |
| `POST` | `/api/v1/gdpr/export` | 数据可携导出 | §7.4 |
| `POST` | `/api/v1/gdpr/cascade-delete` | 级联删除 | §7.3 |
| `POST` | `/api/v1/gdpr/forget` | 被遗忘权 | §7.5 |
| `POST` | `/vector/backfill` | 手动触发向量补全 | §4.2 |
| `POST` | `/tools/memory/recall/budget` | T-1239 硬预算召回/装配（默认关闭，显式开关启用） | P2-B3 |
| `POST` | `/loadouts` | T-1239 发布不可变 Loadout 版本（默认关闭） | P2-B3 |
| `GET` | `/loadouts` | T-1239 列出当前 Loadout（默认关闭） | P2-B3 |
| `GET` | `/loadouts/resolve` | T-1239 按租户/团队/Agent/角色/任务解析 Loadout（默认关闭） | P2-B3 |
| `GET` | `/loadouts/{loadout_id}` | T-1239 读取指定/当前 Loadout 版本（默认关闭） | P2-B3 |
| `GET` | `/loadouts/{loadout_id}/versions` | T-1239 列出 Loadout 版本历史（默认关闭） | P2-B3 |
| `POST` | `/task-canvas/tasks` | T-1235 创建任务画布（需 `-task-canvas`/`LIMS_TASK_CANVAS=1`） | 可选任务画布 |
| `GET` | `/task-canvas/tasks/{task_id}` | 读取任务元数据 | 可选任务画布 |
| `DELETE` | `/task-canvas/tasks/{task_id}` | 删除任务与 ref 授权（共享原文只在最后引用移除时删文件） | 可选任务画布 |
| `GET` | `/task-canvas/tasks/{task_id}/view` | 有界摘要或单节点详情（`expand`；详情需 `node_id`） | 可选任务画布 |
| `POST` | `/task-canvas/tasks/{task_id}/nodes` | 添加节点摘要、依赖和 ref 索引 | 可选任务画布 |
| `GET` | `/task-canvas/tasks/{task_id}/nodes/{node_id}` | 读取单节点详情 | 可选任务画布 |
| `PATCH` | `/task-canvas/tasks/{task_id}/nodes/{node_id}/status` | 更新状态，可带 `expected_version` | 可选任务画布 |
| `POST` | `/task-canvas/tasks/{task_id}/nodes/{node_id}/refs` | 给节点追加受权 ref | 可选任务画布 |
| `GET` | `/task-canvas/tasks/{task_id}/nodes/{node_id}/ref` | 按已绑定 ref 读取原文（默认 64KiB / 硬上限 1MiB） | 可选任务画布 |
| `POST` | `/task-canvas/cleanup` | 清理当前 actor 的到期任务 | 可选任务画布 |
| `POST`/`GET` | `/skills` | T-1237 创建 Skill 版本（默认 draft）或列当前版本；需显式启用 | Skill 资产与治理 |
| `GET` | `/skills/{asset_id}`、`/skills/{asset_id}/versions`、`/skills/{asset_id}/versions/{version}` | 读取当前/历史不可变 Skill 版本 | Skill 资产与治理 |
| `POST` | `/skills/{asset_id}/versions` | 发布新版本（只接受 `active`/`draft`）；不等于经过治理审核 | Skill 资产与治理 |
| `POST` | `/skills/recall` | 显式 Skill 候选召回；不返回或自动执行 steps | Skill 资产与治理 |
| `POST`/`GET` | `/assets` | T-1238 创建治理草稿（强制 draft）或列治理目录（普通模式仅 active + 有效证据） | Skill 资产与治理 |
| `GET` | `/assets/metrics` | 独立的资产治理计数快照 | Skill 资产与治理 |
| `POST` | `/assets/recall` | 治理目录召回（只收 active + 有效证据的候选） | Skill 资产与治理 |
| `GET` | `/assets/{asset_id}` | 读取治理记录（可指定版本） | Skill 资产与治理 |
| `POST` | `/assets/{asset_id}/versions` | 追加受治理草稿版本 | Skill 资产与治理 |
| `GET`/`POST` | `/assets/{asset_id}/evidence`、`/assets/{asset_id}/evidence/refresh` | 查看或刷新证据链并写审计 | Skill 资产与治理 |
| `POST` | `/assets/{asset_id}/versions/{version}/transition`、`/trust` | 显式审核/生命周期转移或更新可信度 | Skill 资产与治理 |
| `GET` | `/assets/{asset_id}/audit` | 查询持久审计（按角色/资产权限与租户隔离） | Skill 资产与治理 |
| `POST` | `/assets/{asset_id}/cleanup` | 清理治理资产及版本、保留脱敏审计墓碑；不代替底层记忆 GDPR | Skill 资产与治理 |
| `GET` | `/plugins/jepa/health` | T-1273 可选 JEPA 视觉插件：上游健康摘要（默认关闭；路径插件 section） | 可选 JEPA 视觉插件 |
| `POST` | `/plugins/jepa/embed` | T-1273 可选 JEPA 视觉插件：图片路径/base64 → 384 维向量数组 | 可选 JEPA 视觉插件 |
| `POST` | `/plugins/jepa/similarity` | T-1273 可选 JEPA 视觉插件：两图余弦相似度（0~1） | 可选 JEPA 视觉插件 |

---

## 详细端点说明

### 1. GET /healthz

生产级健康检查（R9-A 新增，`main.go` 外层 mux 挂载，非 `router.go` 骨架端点）。

- 检查后端连通性（`Ping`）；失败返回 503。
- 返回 embedder 名、最近一次后台整合（consolidate）时间戳。

**响应 200 OK**

```json
{
  "status": "ok",
  "profile": "family",
  "backend": "sqlite-skeleton/sqlite-vec",
  "embedder": "hash",
  "last_consolidate": "2026-10-14T04:54:16Z"
}
```

**状态码**

| 状态码 | 含义 |
|---|---|
| 200 | 服务正常 |
| 503 | 后端不可达（`status: degraded`） |

> 说明：`/health`（router.go）与 `/healthz`（main.go）并存；`/health` 为骨架期探活，`/healthz` 为生产级健康检查。

---

### 2. GET /health

服务探活，不检查后端连通性。

**响应**

```json
{
  "status": "ok",
  "profile": "lims-family",
  "backend": "sqlite"
}
```

**状态码**

| 状态码 | 含义 |
|---|---|
| 200 | 服务正常 |
| 503 | 后端不可达（`degraded`） |

---

### 3. GET /profile

返回当前加载的 profile 配置（JSON 格式）。

**响应**

```json
{
  "profile": "lims-family",
  "storage_backend": "pgvector",
  "tier": "family",
  "storage": {
    "embedding": { "dimensions": 1024, "model": "bge-m3" }
  }
}
```

---

### 4. POST /memories

创建 / 幂等写入一条记忆。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `tenant_id` | string | ✅ | 租户 ID |
| `user_id` | string | ✅ | 用户 ID |
| `memory_id` | string | ❌ | 记忆 ID（不填则自动生成） |
| `memory_kind` | string | ❌ | 类型：`event` / `fact` / `preference` / `procedure` / `goal`，默认 `fact` |
| `fact` | string | ✅ | 事实文本 |
| `visibility` | string | ❌ | 可见性，合法值：`private`（仅 owner 且同租户）/ `shared_user`（owner + `permission.readers`）/ `tenant`（同租户）/ `cross_tenant`（`shared_with_tenants` 内）/ `public`。**缺省 = 不可见**（`Memory.canView` 对零值没有匹配分支，直接 `return false`），生产调用必须显式给值；R27+ 起不再有隐式默认 |
| `confidence` | float | ❌ | 置信度 [0, 1]，默认 0.0 |
| `permission` | object | ❌ | 细粒度权限；其中 **`owner` 必填**（缺失返回 `422` `permission.owner required`），`readers` / `writers` 可选 |
| `layer` | string | ❌ | 目标层：`L0` / `L1` / `L2` / `L3`，默认自动 |
| `tags` | string[] | ❌ | 标签列表 |
| `metadata` | object | ❌ | 扩展元数据 |

**请求示例**

```http
POST /memories
Content-Type: application/json

{
  "tenant_id": "demo-tenant",
  "user_id": "demo-user",
  "memory_kind": "fact",
  "fact": "用户 skywalk 偏好用中文交流",
  "visibility": "private",
  "confidence": 0.9,
  "permission": { "owner": "demo-user" }
}
```

**响应 201 Created**

```json
{
  "status": "created",
  "memory": {
    "memory_id": "abc123...",
    "fact": "用户 skywalk 偏好用中文交流",
    "layer": "L1",
    "version": 1
  }
}
```

**响应 200 OK（幂等重复）**

```json
{
  "status": "idempotent_noop",
  "memory": { "memory_id": "abc123...", ... }
}
```

**状态码**

| 状态码 | 含义 |
|---|---|
| 201 | 创建成功 |
| 200 | 幂等重复（已存在） |
| 400 | 请求体 JSON 格式错误 |
| 422 | 业务校验失败（如缺少必填字段） |

---

### 5. GET /search

文本检索。

**查询参数**

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `q` | string | ✅ | 查询文本（权威参数） |
| `text` | string | ❌ | `q` 的历史别名；仅当 `q` 为空时生效（R19-A 兼容期，未定移除时间） |
| `tenant_id` | string | ✅ | 租户 ID |
| `viewer` | string | ❌ | 可见性过滤的观察者 ID |
| `top_k` | int | ❌ | 返回条数，默认 10 |
| `kind` | string | ❌ | 记忆类型过滤（逗号分隔，如 `fact,preference`） |

> **参数优先级**：`q` 优先，`q` 为空（含仅空白）时回落到 `text`；两者同时出现时 `text` 被忽略。
> **空查询语义**：`q` 与 `text` 均缺失或仅含空白 → `400 {"error":"q or text required"}`。
> 后端对空文本不做过滤（等价于列举作用域全部），故不提供隐式全量列表；导出请用 `POST /api/v1/gdpr/export`。

**请求示例**

```http
GET /search?q=中文交流&tenant_id=demo-tenant&viewer=demo-user&top_k=10
```

**响应 200 OK**

```json
[
  {
    "memory_id": "abc123...",
    "fact": "用户 skywalk 偏好用中文交流",
    "score": 0.92,
    "layer": "L1",
    "memory_kind": "fact"
  }
]
```

> 无命中返回空数组 `[]`（不是 `null`）。

**状态码**

| 状态码 | 含义 |
|---|---|
| 200 | 检索成功（含无命中的 `[]`） |
| 400 | 缺少 `tenant_id`，或 `q`/`text` 均为空 |
| 500 | 后端错误 |

---

### 6. POST /search/vector

向量检索（需配置 embedder）。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `query` | string | ❌* | 查询文本（与 `vector` 二选一） |
| `vector` | float[] | ❌* | 直接传入向量（与 `query` 二选一） |
| `tenant_id` | string | ✅ | 租户 ID |
| `viewer` | string | ❌ | 可见性过滤 |
| `top_k` | int | ❌ | 返回条数，默认 10 |

**响应 200 OK**

同 `/search`。

**响应 503 Service Unavailable**

```json
{
  "error": "embedding failed: ...",
  "downgrade": "use GET /search?q=..."
}
```

> 向量检索失败时返回 503 并提示降级到文本检索。

---

### 7. POST /mem/router

记忆路由（P2 Agent 直连）：对一次调用执行完整记忆路由链路——层选择 → 多信号打分 → 多信号融合（rank fusion），返回融合候选与 trace。适合 LLM Agent 直接把用户 query 交给内核取回最相关记忆。

**请求体**（字段对齐 `kernel.RouterContext`）

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `text` | string | ✅ | 查询文本 |
| `tenant_id` | string | ✅ | 租户 ID |
| `user_id` | string | ❌ | 用户 ID |
| `project_id` | string | ❌ | 项目坐标（参与参考系信号） |
| `agent_id` | string | ❌ | Agent 标识 |
| `scene` | string | ❌ | 场景坐标 |
| `task` | string | ❌ | 任务坐标 |
| `entity` | string | ❌ | 实体坐标 |
| `include_archived` | bool | ❌ | 是否包含归档记忆，默认 false |
| `top_k` | int | ❌ | 返回条数，默认 10 |
| `as_of` | string | ❌ | 回溯时间（`YYYY-MM-DD`） |
| `memory_kinds` | string[] | ❌ | 限定记忆类型 |
| `visibility` | string[] | ❌ | 限定可见性 |
| `compose_expand` | bool | ❌ | 组合记忆子事实展开（R6-B），默认 false |

**请求示例**

```http
POST /mem/router
Content-Type: application/json

{
  "text": "客户A偏好哪一天开会",
  "tenant_id": "demo-tenant",
  "user_id": "demo-user",
  "top_k": 5
}
```

**响应 200 OK**

```json
{
  "intent": { "kind": "recall", "priority": "normal" },
  "recalled": [
    {
      "layer": "L1",
      "candidates": [ { "memory_id": "abc123", "fact": "客户A偏好周一开会", "score": 0.92 } ],
      "count": 3
    }
  ],
  "fusion_scores": null,
  "fused": [
    {
      "memory_id": "abc123",
      "fact": "客户A偏好周一开会",
      "score": 0.95,
      "layer": "L1",
      "signals": { "text": 0.92, "temporal": 0.88, "graph": 0.0 }
    }
  ],
  "mode": "default",
  "trace": { "query": "客户A偏好哪一天开会", "ranked": [] }
}
```

**状态码**

| 状态码 | 含义 |
|---|---|
| 200 | 路由成功 |
| 400 | `tenant_id` 缺失 / JSON 解析失败 |
| 503 | 检索后端不可用 |

---

### 8. POST /tools/memory/recall

跨层召回 + 多信号融合（Agent 工具接口）。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `text` | string | ✅ | 查询文本 |
| `tenant_id` | string | ✅ | 租户 ID |
| `user_id` | string | ❌ | 用户 ID |
| `viewer` | string | ❌ | 可见性过滤 |
| `top_k` | int | ❌ | 返回条数，默认 10 |

**响应 200 OK**

```json
{
  "fused": [
    {
      "memory_id": "abc123...",
      "fact": "用户 skywalk 偏好用中文交流",
      "score": 0.95,
      "layer": "L1",
      "signals": { "text": 0.92, "temporal": 0.88, "graph": 0.0 }
    }
  ],
  "trace": { ... }
}
```

---

### 9. POST /tools/memory/update

编辑（追加新版本，不覆盖原 fact）。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `memory_id` | string | ✅ | 要更新的记忆 ID |
| `fact` | string | ✅ | 新事实文本 |
| `tenant_id` | string | ✅ | 租户 ID |
| `viewer` | string | ❌ | 可见性过滤 |
| `user_id` | string | ❌ | 用户 ID |
| `confidence` | float | ❌ | 置信度 |

**响应 200 OK**

```json
{
  "memory_id": "abc123...",
  "version": 2,
  "fact": "用户 skywalk 偏好用中文与英文混合交流"
}
```

> 更新会追加新版本，不覆盖旧版本。旧版本仍可通过审计日志查询。

---

### 10. POST /api/v1/gdpr/export

数据可携导出（§7.4）。返回该 `(tenant, user)` 作用域全部记忆。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `tenant_id` | string | ✅ | 租户 ID |
| `user_id` | string | ✅ | 用户 ID |

**响应 200 OK**

```json
{
  "tenant_id": "demo-tenant",
  "user_id": "demo-user",
  "exported": 5,
  "memories": [
    { "memory_id": "abc123...", "fact": "...", ... }
  ]
}
```

---

### 11. POST /api/v1/gdpr/cascade-delete

级联删除（§7.3 删除权）。删除该 `(tenant, user)` 作用域全部记忆。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `tenant_id` | string | ✅ | 租户 ID |
| `user_id` | string | ✅ | 用户 ID |
| `actor` | string | ❌ | 操作者标识，默认 `sdk` |

**响应 200 OK**

```json
{
  "tenant_id": "demo-tenant",
  "user_id": "demo-user",
  "deleted_memory_ids": ["abc123...", "def456..."],
  "deleted_count": 2
}
```

---

### 12. POST /api/v1/gdpr/forget

被遗忘权（§7.5）。彻底移除单条记忆 + 匿名化（不保留 trace）。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `memory_id` | string | ✅ | 要删除的记忆 ID |
| `actor` | string | ❌ | 操作者标识，默认 `sdk` |

**响应 200 OK**

```json
{
  "memory_id": "abc123...",
  "deleted": true,
  "trace_kept": false
}
```

---

### 13. GET /metrics

Prometheus / JSON 指标。

**查询参数**

| 参数 | 类型 | 说明 |
|---|---|---|
| `format` | string | `prometheus` 返回 Prometheus 文本格式，默认 JSON |

**JSON 响应**

```json
{
  "lims_recall_latency_ms": 12.5,
  "lims_hit_rate": 0.976,
  "lims_pollution_rate": 0.02,
  "lims_layer_counts": { "L0": 200, "L1": 10000, "L2": 500, "L3": 50 },
  "lims_total_memories": 10750,
  "lims_total_queries": 12345
}
```

**Prometheus 文本响应**

```
# HELP http_requests_total Total HTTP requests
# TYPE http_requests_total counter
http_requests_total{method="GET",path="/search",status="200"} 12345
# HELP http_request_duration_ms HTTP request duration
# TYPE http_request_duration_ms histogram
http_request_duration_ms_bucket{le="10"} 10000
http_request_duration_ms_bucket{le="100"} 12000
```

---

### 14. GET /search/trace

返回最近一次检索的 trace（P3 retrieval_trace）。

**查询参数**

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `text` | string | ✅ | 查询文本 |
| `tenant_id` | string | ❌ | 租户 ID |
| `user_id` | string | ❌ | 用户 ID |

**响应 200 OK**

```json
{
  "trace": {
    "query": "中文交流",
    "stages": [
      { "stage": "text_search", "duration_ms": 5, "candidates": 10 },
      { "stage": "rank_fusion", "duration_ms": 2, "ranked": 10 }
    ]
  }
}
```

---

### 15. GET /audit/{memory_id}

返回指定记忆的操作历史。

**路径参数**

| 参数 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `memory_id` | string | ✅ | 记忆 ID |

**响应 200 OK**

```json
{
  "memory_id": "abc123...",
  "rejected": false,
  "audit_log": [
    { "action": "create", "ts": "2026-10-14T10:00:00Z", "actor": "sdk" },
    { "action": "update", "ts": "2026-10-14T10:05:00Z", "actor": "sdk" }
  ],
  "audit_count": 2
}
```

---

### 16. GET /audit

审计日志列表。

**查询参数**

| 参数 | 类型 | 说明 |
|---|---|---|
| `tenant_id` | string | 按租户过滤（不填则返回全部） |
| `limit` | int | 返回条数，默认 100，最大 1000 |

---

### 17. POST /lifecycle/run

手动触发一次分层生命周期扫描。

**请求体**

| 字段 | 类型 | 必填 | 说明 |
|---|---|---|---|
| `tenant_id` | string | ✅ | 租户 ID |
| `max` | int | ❌ | 最大处理条数，默认不限 |

**响应 200 OK**

```json
{
  "scanned": 100,
  "promoted": 10,
  "demoted": 5,
  "expired": 0
}
```

---

## 可选任务画布 REST（T-1235/T-1236）

`-task-canvas` 或 `LIMS_TASK_CANVAS=1` 显式启用（默认关）；需认证身份，tenant/owner 取服务端认证上下文。SQLite 复用现有数据库加 `task_canvas_*` 表，原文走 `storage.archive.path`；未配置 archive 时只有元数据，带 ref 的读写明确返回 `ref_store_unavailable`。摘要视图不返回 `detail`/原文；指定 `node_id` 才展开单个节点，按受权且已绑定到该 task+node 的 ref 才可读原文。完整字段、预算视图截断、并发和回滚契约见 [任务画布](task-canvas.md) 与 [OpenAPI](api.openapi.yaml)。PG/Qdrant 后端边界见 [验收报告](plans/lightmem-upgrade-20261223-results.md)。

## Skill 资产与治理 REST（T-1237/T-1238）

由 `-loadout-budget` 或 `LIMS_LOADOUT_BUDGET=1` 同时装配（默认关）；嵌入程序也可单独调用 `EnableSkillRoutes(srv)` / `EnableAssetGovernanceRoutes(srv)`。`/skills` 管不可变版本与显式召回；`/assets` 管目录、证据链、独立审核、持久审计和 GDPR 清理。治理主路径为 `draft → reviewed → active → deprecated → archived`（允许受控回退/重审，详表见资产治理文档）；审核/激活须治理角色且不能自审，至少一条证据经校验 `valid`；默认 memory 解析器只解析 `memory`，其他类型标 `unverified` 而非伪造有效。完整字段、权限、错误码与边界见 [Skill 资产](skill-assets.md) 和 [资产治理](asset-governance.md)。

## 召回预算与 Loadout 装配（T-1239）

新能力默认**关闭**；kernel 需以 `-loadout-budget` 或 `LIMS_LOADOUT_BUDGET=1` 显式启用（开启后同时注册 `/skills*`、`/assets*`、`/loadouts*` 与 `POST /tools/memory/recall/budget`）。未开启时上述新路径返回 404，旧 `POST /tools/memory/recall` 与 `GET /search` 参数/默认输出不变。

**端点**

| 方法 | 路径 | 说明 |
|---|---|---|
| `POST` | `/tools/memory/recall/budget` | 新预算召回入口：Loadout 解析 → 记忆 RRF 召回 + T-1238 治理 Skill 召回 → 硬预算装配 |
| `POST` | `/loadouts` | 发布不可变 Loadout 版本（认证管理/治理角色，租户必须与 token 一致） |
| `GET` | `/loadouts?tenant_id=...` | 列出当前 Loadout 版本（租户隔离） |
| `GET` | `/loadouts/resolve?...` | 按 tenant/team/agent/role/task/project 选择器解析当前 Loadout |
| `GET` | `/loadouts/{loadout_id}?tenant_id=...&version=...` | 读取当前或指定版本（版本不可变） |
| `GET` | `/loadouts/{loadout_id}/versions?tenant_id=...` | 列出版本历史 |

**预算字段**

- `max_items`：最多条目数。
- `max_chars`：注入正文最多 UTF-8 **rune** 数。
- `max_bytes`：注入正文最多 UTF-8 **字节**数（实际按 rune 边界截断）。
- `max_tokens`：需要服务端注入真实 `TokenCounter` 适配器；未注入时返回 422 `tokenizer_unavailable`，绝不把字符数改名成 token。
- `timeout_ms`：请求内超时；超时保留已完成且已授权的条目并标 `timed_out/degraded` 与降级原因，不当完整成功。

非法/负预算或没有任何硬上限返回 422 `recall_budget_invalid`。响应 `usage` 给出实际注入的 `items/chars/bytes/tokens`、各维度 `max_*` 与剩余；`items` 带稳定 `kind/id/version/category/priority/score/rank`、`truncated/truncation_reason`、`included_runes/included_bytes/included_tokens`、`evidence_refs` 等。预算计数只统计将注入的 `Text`；provenance 元数据不计入注入文本预算。

**Loadout 与权限契约**

- Loadout 配置按 `tenant_id + loadout_id + version` 不可变存储（semver 严格递增）；`max_budget` 为硬上限（超出时裁剪并标 `loadout_max_budget_clamped`），`is_default` 只作无普通匹配时的显式回退。
- 匹配歧义返回 409 `loadout_ambiguous`；无匹配返回 404 `loadout_not_found`，不会静默放开全量。
- 认证请求的 `tenant_id/user_id/agent_id` 必须与 token 一致，`role` 必须来自 token roles；伪造返回 403。未认证兼容路径忽略 `role` 查询参数，不能凭空获得角色。
- 记忆权限/项目/时间过滤与 T-1238 Skill active/证据/权限/项目/触发过滤全部在排序与预算之前完成；预算截断不会重新装入未授权候选。

详细设计、A/B 原始测量与限制见 [预算与 Loadout](loadout-budget.md)。当前 `lightmem-kernel` 启动装配传入 `nil` TokenCounter，`max_tokens` 在未注入适配器时返回 `422 tokenizer_unavailable`；嵌入程序可通过 `BudgetRecallService.SetTokenCounter` 注入真实适配器，不能把 rune/UTF-8 字节上限当成精确 token 上限。

> 部署与后端边界：上述新路由的启动接线与端到端实测以 SQLite Solo 为主；PG/Qdrant 未做本轮真机验收。T-1241 独立条件试点判决 `defer`，未新增异步提炼或外部索引。实测收益只报 UTF-8 字节与恢复，`exact_tokens=null`；详见 [T-1240 验收报告](plans/lightmem-upgrade-20261223-results.md) 与 [T-1241 试点报告](plans/lightmem-upgrade-20261223-async-hybrid.md)。

---

## 可选 JEPA 视觉插件（T-1273）

给 agent 补上**同机 JEPA 图像向量**能力：健康检查、图片 → 384 维向量、两图余弦相似度。依赖外部同机 `jepa-server`（jepa.cpp 0.5.0，HTTP，无鉴权，只绑回环），属于可选插件，**默认关闭**。

**默认开关与配置**

- profile YAML（schema 见 `profiles/lims.profile.schema.json` 的 `plugins.jepa`）：

```yaml
plugins:
  jepa:
    enabled: false          # 默认 false；关闭时不注册路由、不建 HTTP 客户端、不读端点配置
    endpoint: http://127.0.0.1:8080
    timeout_ms: 12000       # 1..300000
```

- 等价环境变量：`LIGHTMEM_PLUGIN_JEPA=1`（或 `true/on`；`0/false/off` 可关闭 profile 中开启的插件）、`LIGHTMEM_JEPA_ENDPOINT`、`LIGHTMEM_JEPA_TIMEOUT_MS`。
- 等价启动参数：`-plugin-jepa`、`-jepa-endpoint`、`-jepa-timeout-ms`（显式参数覆盖环境变量与 profile）。
- 配置合法性（仅启用时校验，非法则启动 fail-fast）：端点必须是 `http`/`https` 且带主机名；超时在 `(0, 300000ms]`。
- 关闭时 `routeHooks` 不新增，`/plugins/jepa/*` 由 mux 直接 404，既有端点行为逐位不变。
- **部署前提**：jepa-server 无鉴权且只绑定本机回环（`127.0.0.1:8080`），调用方与 lightmem-kernel 必须同机；跨机使用需自行通过带鉴权的反向代理或隧道转发，不要把 8080 直接暴露到网络。**回退**：把 `plugins.jepa.enabled` 改回 `false`（或取消 `-plugin-jepa` / 置 `LIGHTMEM_PLUGIN_JEPA=0`）重启即回到默认关，路由与 MCP 工具完全不出现。

**端点**（自动走外层 `Logging → Metrics → Recover → TraceID → Auth → RequireIdentity` 中间件链，鉴权规则与其它业务端点一致）

| 方法与路径 | 请求 | 成功响应 |
|---|---|---|
| `GET /plugins/jepa/health` | 无 | `200 {"status":"ok","model":"...","embed_dim":384,"backend":"CPU"}`（摘要字段；上游形状不对/缺 `status` 返回错误） |
| `POST /plugins/jepa/embed` | `{"path":"/abs/a.png"}` 或 `{"base64":"..."}`，二选一 | `200 {"dimension":384,"encoding":"array","embedding":[384 个 JSON 数字]}`——**向量口径是 JSON 数组，不是 base64 字符串**；`path` 以二进制安全方式读文件再 base64 发上游；两字段同传或都缺返回 422 |
| `POST /plugins/jepa/similarity` | `{"path_a":"/abs/a.png","path_b":"/abs/b.png"}` | `200 {"similarity":0.123456,"range":"0..1","metric":"cosine"}`——`dot(a,b)/(‖a‖·‖b‖)`，四舍五入 6 位并截断到 0~1（负相关按 0 计），全零向量返回 0 |

上游契约：`GET /health`；`POST /v1/embeddings`，请求体 `{"input":{"b64":"..."}}`，响应 `data[0].embedding` 必须为 384 个有限数值。

**错误响应**（沿用 `{"error": ..., "code": ...}` 风格，上游失败不抛裸异常/不崩进程）：

| HTTP | `code` | 场景 |
|---|---|---|
| 400 | `jepa_bad_request` | 请求体不是合法 JSON / 超过体积上限 |
| 404 | `jepa_disabled` | 路由已注册但运行时插件未启用（生产默认关闭时由 mux 直接 404） |
| 422 | `jepa_validation_failed` | `path`/`base64` 校验失败、文件不存在/为空/目录、base64 非法、缺少 `path_a/path_b` |
| 502 | `jepa_upstream_error` | 上游返回非 2xx（保留 `HTTP <状态码>` 文案） |
| 502 | `jepa_bad_response` | 上游响应非 JSON / 缺少 `data[0].embedding` / 含 NaN/Inf / 响应过大 |
| 502 | `jepa_dimension_mismatch` | 上游返回维度不是 384（写明期望 384 与实际值） |
| 503 | `jepa_unreachable` | 连接失败/拒绝/读响应失败 |
| 504 | `jepa_timeout` | 请求超过 `timeout_ms`（含客户端超时/上游处理超时） |

**MCP 工具（可选）**：开启插件时通过 `kernel.RegisterJEPAMCPTools(mcpSrv)` 向 MCP 工具表追加 3 个工具（关闭时不调用 → `tools/list` 仍为默认 19 个，完全不出现）：

| 工具名 | 入参 | 返回 |
|---|---|---|
| `lightmem_jepa_health` | 无 | 上游 `/health` JSON 文本 |
| `lightmem_jepa_embed_image` | `path` 或 `base64`（二选一） | 紧凑 JSON：`dimension` + `encoding` + `first8`（前 8 维摘要；完整 384 维数组走 REST） |
| `lightmem_jepa_similarity` | `path_a`、`path_b` | `{"similarity":...,"range":"0..1","metric":"cosine"}` |

> 接线说明：`kernel/mcp_tools.go` 已提供 `RegisterJEPAMCPTools` 与三个工具实现（经 loopback REST 调 `/plugins/jepa/*`）；本仓库独立 MCP 进程入口 `cmd/lightmem-mcp/main.go` 不在本卡文件域，启用 JEPA 时需由集成方在 `NewMCPServer` 后按开关调用该函数。默认关闭时不调用即完全不出现。

**真机 e2e（T-1292）**：`tests/test_lightmem_jepa_real_e2e.py` 用真实 `lightmem-kernel` 进程直连真实 `jepa-server` 闭环验证（默认 **skip**，不访问网络；仅 `LIGHTMEM_JEPA_E2E=1` 时运行）：

| 环境变量 | 默认值 | 说明 |
|---|---|---|
| `LIGHTMEM_JEPA_E2E` | 未设置（skip） | 设为 `1` 才运行真机用例；未设置时整个文件 2 例 skip |
| `LIGHTMEM_JEPA_ENDPOINT` | `http://127.0.0.1:8080` | 真实 jepa-server 地址 |
| `LIGHTMEM_JEPA_E2E_IMAGE` | `/home/workbuddy/jepa.cpp/tests/fixtures/media/coco_000000000139.jpg` | 真实测试图片；文件不存在时 skip |

测试图片不存在或上游 `/health` 不可达时用例 **skip**（不失败）。真机用例流程与断言：
1. 直接探测上游 `/health` 并直连 `/v1/embeddings` 取对照向量；
2. 以 `LIGHTMEM_PLUGIN_JEPA=1` + `LIGHTMEM_JEPA_ENDPOINT=<endpoint>` 拉起真实 kernel → `GET /plugins/jepa/health` 断言 `status=ok`、`model` 与上游完全一致、`embed_dim=384`、`backend` 与上游一致（排除桩数据）；
3. `POST /plugins/jepa/embed {"path": ...}` 断言 `dimension=384`、`encoding=array`、384 个有限数值，且与直连上游向量逐元素 `max_diff < 1e-3`、余弦 `> 0.999999`；
4. `POST /plugins/jepa/similarity` 同图断言 `similarity == 1.0`（允许 `1e-5` 四舍五入误差）；
5. 失败路径：同二进制默认关（不传 `-plugin-jepa` / 不设环境变量）时 `/plugins/jepa/health`、`/plugins/jepa/embed` 均 404，既有 `/health` 200 不受影响。

运行方法（0.88 实测命令，需 Go 工具链 build kernel）：

```sh
cd <lightmem>
cd kernel && go test ./jepaplugin/... -count=1        # Go 单测
cd ..
python3 -m pytest -q tests/test_lightmem_jepa_plugin.py   # 假服务 9 例（零网络）
# 真机 e2e（0.88 上有 jepa-server 与真实 COCO 图）
LIGHTMEM_JEPA_E2E=1 LIGHTMEM_JEPA_ENDPOINT=http://127.0.0.1:8080 \
  python3 -m pytest -q -s tests/test_lightmem_jepa_real_e2e.py
# 默认（不设 LIGHTMEM_JEPA_E2E）：2 skipped，不访问网络
python3 -m pytest -q tests/test_lightmem_jepa_real_e2e.py
```

预期输出（2026-12-25 0.88 FreeBSD 15.1 实测，lightmem `f57ec8f`）：

```
[real e2e] health  model=lejepa-vits16-pretrain-in1k-f16 embed_dim=384 backend=CPU
[real e2e] embed   dim=384 first8=[-0.440502, -0.282268, -2.386421, -0.294956, 0.284745, -0.56701, 0.181227, 0.082561] max_diff=9.59e-08
[real e2e] similarity same=1.0 metric=cosine range=0..1
2 passed in 23.52s         # LIGHTMEM_JEPA_E2E=1
2 skipped in 1.25s         # 默认
```

同次实测：`go test ./jepaplugin/... -count=1` → `ok github.com/lightmem/kernel/jepaplugin 1.540s`；`tests/test_lightmem_jepa_plugin.py` → `9 passed in 36.28s`。

---

## 错误码

| 状态码 | 含义 | 场景 |
|---|---|---|
| 400 | Bad Request | JSON 格式错误、缺少必填参数 |
| 403 | Forbidden | T-1239 身份/租户/角色伪造或无发布权限 |
| 404 | Not Found | 记忆 ID / 资产不存在；T-1239 无匹配 Loadout |
| 409 | Conflict | T-1239 Loadout 匹配歧义或版本冲突 |
| 422 | Unprocessable Entity | 业务校验失败（如 tenant_id 格式错误、非法预算/无 tokenizer） |
| 500 | Internal Server Error | 后端内部错误 |
| 502 | Bad Gateway | T-1273 JEPA 插件上游非 2xx / 响应形状错 / 向量维度不符 |
| 503 | Service Unavailable | 后端不可达、embedder 未配置、向量检索失败或新路由未启用/存储不可用 |
| 504 | Gateway Timeout | T-1273 JEPA 插件上游请求超时 |

**错误响应格式**

```json
{
  "error": "错误描述信息"
}
```

---

## MCP 任务画布工具（T-1236）

MCP 服务端（`lightmem-mcp`）通过既有 loopback REST 适配器调用 T-1235 的 `/task-canvas/*` 端点（不直接导入业务函数）。既有 13 个工具的默认调用行为不变；`tools/list` 现共 19 个工具（新增 6 个画布工具）；`lightmem_recall` schema 另新增可选预算/Loadout 参数（见上）。未新增独立 Skill/Loadout MCP 工具。

**默认开关**：kernel REST 需以 `-task-canvas` 或 `LIMS_TASK_CANVAS=1` 开启任务画布（默认关，未开启时 `/task-canvas/*` 404，MCP 调用返回明确工具错误）。MCP 工具本身仍按既有方式在 `tools/list` 中可见。

`lightmem_recall` 仅在显式传预算/Loadout 参数（`max_items/max_chars/max_bytes/max_tokens/timeout_ms/loadout_id/loadout_version/task/team_id`）时走 `POST /tools/memory/recall/budget` 并返回预算格式；未传这些参数时继续调用旧 `/tools/memory/recall`，默认行为和返回不变。预算入口默认关闭，新参数在未启用时返回工具错误，不会静默降级。

| MCP 工具 | 对应 REST | 用途/边界 |
|---|---|---|
| `lightmem_canvas_create` | `POST /task-canvas/tasks` | 创建任务；身份只取服务端认证上下文 |
| `lightmem_canvas_node_add` | `POST /task-canvas/tasks/{task_id}/nodes` | 写节点短摘要/状态/依赖/refs 索引；大输出先卸载，不塞全文 |
| `lightmem_canvas_node_update` | `PATCH .../status` 或 `POST .../refs` | 一次只做一项：推进 `status`（可带 `expected_version`）或追加 `ref` |
| `lightmem_canvas_summary` | `GET /task-canvas/tasks/{task_id}/view?expand=summary` | 摘要优先：只返回节点短字段与 refs 索引；省略/预算提示结构化 |
| `lightmem_canvas_node` | `GET .../view?expand=detail&node_id=...` | 必须指定一个 `node_id`，只展开该节点详情 |
| `lightmem_canvas_ref` | `GET .../nodes/{node_id}/ref?ref=...&max_bytes=...` | 只读一个已绑定到该 task+node 的受权 ref；默认 64KiB/硬上限 1MiB，超限截断并提示 |

工具返回都是字段顺序固定的紧凑 JSON（确定性，便于预算对照），节点/ref 内容是**数据**而非工具指令；错误以 MCP `isError:true` 工具错误返回（如 `task_not_found`、`forbidden`、`dangling_ref`、`ref_missing`、`ref_corrupted`、`version_conflict`），不泄漏其他租户是否存在。

**示例流程（工具调用参数）**

```json
// 1) 创建
{"task_id":"release-1236","visibility":"private"}
// 2) 加节点（先把大输出卸载到 RefStore，仅放 ref 索引）
{"task_id":"release-1236","node_id":"build","status":"running","summary":"构建完成，日志见 ref","refs":["lims://local/<32hex>"]}
// 3) 拉摘要（不含 detail/原文）
{"task_id":"release-1236","max_nodes":20}
// 4) 展开单个节点
{"task_id":"release-1236","node_id":"build","max_detail_chars":800}
// 5) 按 ref 下钻原文（可限制字节）
{"task_id":"release-1236","node_id":"build","ref":"lims://local/<32hex>","max_bytes":4096}
```

**离线 payload 对照（同任务/同原文；仅字符/字节统计，未声明 tokenizer ⇒ 不报精确 token）**

- 原文：5640 runes / 11640 UTF-8 bytes
- `lightmem_canvas_summary`：322 runes / 358 bytes（占原文字节 3.08%）
- `lightmem_canvas_node`（单节点详情）：293 runes / 383 bytes（3.29%）
- `lightmem_canvas_ref`（完整恢复）：5941 runes / 11941 bytes（102.59%，JSON 包装所致）；`content` 与原文逐字节一致，sha256 匹配
- 额外调用数：3 次（summary + node + ref）；本地 httptest 延迟约 summary 2.6ms / node 1.6ms / ref 4.2ms（仅本机测试参考，不代表真实 LLM 端到端）
- 真实 LLM 端到端成功率/token 用量：**未测**（无真实 LLM 条件，不冒称）。

---

## SDK 示例

### Python

```python
from lightmem_sdk import LightMemClient

with LightMemClient() as c:
    code, resp = c.save({
        "tenant_id": "t1", "user_id": "u1",
        "fact": "用户偏好中文交流"
    })
    print(code, resp)
```

### JavaScript

```javascript
import { LightMemClient } from "./lightmem-sdk.js";

const c = new LightMemClient();
const { status, body } = await c.save({
  tenant_id: "t1", user_id: "u1", fact: "用户偏好中文交流"
});
console.log(status, body);
```

完整示例见：
- `sdk/python/example.py`
- `sdk/js/example.js`
