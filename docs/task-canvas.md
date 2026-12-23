# 可选持久任务画布（Task Canvas, T-1235）

默认关闭的、可选的、持久化且权限受控的任务画布：用短摘要与依赖组织长任务进度，
大工具输出只通过 `RefStore` 的 ref 索引按需读取，不复制进 `memories`，也不在摘要视图里
返回原文全文。本卡不做前端、Memory Hub、LLM 总结器、常驻提炼服务或异步队列；节点不会
被自动写入 L0–L3 记忆，也不会改变普通 Recall 排序。

## 1. 启动开关与存储路径

默认关：不传开关时 `routeHooks` 保持为空，`/task-canvas/*` 不存在，旧流程零变化。

- CLI：`lightmem-kernel -profile profiles/lims-solo.profile.yaml -task-canvas`
- 环境变量：`LIMS_TASK_CANVAS=1`
- 两者任一为真即显式 opt-in（`--task-canvas` 优先/等价）。

开启后：

| 项 | 取值 / 行为 |
|---|---|
| 元数据存储 | **复用现有 SQLite 后端的 `*sql.DB`**（`storage.sqlite.path`，默认 `./data/lims.sqlite`）；只创建 additive 新表 `task_canvas_tasks`、`task_canvas_nodes`、`task_canvas_refs`（全部 `CREATE TABLE/INDEX IF NOT EXISTS`），不新建 DB 文件、不改旧表/旧 SQL。 |
| 原文存储 | `storage.archive.path` 创建的 `LocalRefStore`（`lims://local/<sha256前32位>`）；只存 ref 索引与授权行，不把原文写入 `memories`。未配置 archive 时画布仍可做纯元数据操作，带 ref 的写入/读取会明确返回 `ref_store_unavailable`。 |
| 认证 | 所有 `/task-canvas/*` 路由要求认证中间件已注入身份（`AuthMiddleware` + `RequireIdentity`，或回环身份头）；`tenant_id` / `owner_id` 只取认证上下文，body 中的同名字段被忽略。未认证返回 401。 |
| 兼容性 | SQLite 使用现有 `*sql.DB` 单连接与连接串行约束；画布服务内部再加互斥锁串行化读写。旧 `ArchiveWithRef` 行为未改动。 |

profile 示例说明（`profiles/lims-solo.profile.yaml` 的 features 注释）与
`profiles/lims.profile.schema.json` 的 `features.task_canvas` 字段同步记录该开关（默认 `false`）。
当前版本的显式启用入口是启动参数/环境变量；profile 中的 `features.task_canvas` 只是预留声明，不参与自动接线。需要原文能力时确保 `storage.archive.path` 指向可持久目录。

## 2. HTTP 路由清单

全部路由（完整 OpenAPI 见 `docs/api.openapi.yaml`）：

| 方法 | 路径 | 作用 |
|---|---|---|
| POST | `/task-canvas/tasks` | 创建任务 `{task_id, visibility?, expires_at?}`；`task_id` 在 tenant 内唯一 |
| GET | `/task-canvas/tasks/{task_id}` | 读取任务元数据（tenant/owner/scope/version/updated_at/expires_at） |
| DELETE | `/task-canvas/tasks/{task_id}` | 删除任务、节点与 ref 授权；仅无其他引用时删除 RefStore 文件 |
| GET | `/task-canvas/tasks/{task_id}/view?expand=summary` | 有界摘要视图（节点短字段 + refs 索引/计数，拓扑稳定顺序） |
| GET | `/task-canvas/tasks/{task_id}/view?expand=detail&node_id=...` | 单节点详情视图 |
| POST | `/task-canvas/tasks/{task_id}/nodes` | 添加节点 `{node_id, parent_id?, depends_on?, status?, summary, detail?, refs?}` |
| GET | `/task-canvas/tasks/{task_id}/nodes/{node_id}` | 读取单节点详情（`expand=detail` 的便捷入口） |
| PATCH | `/task-canvas/tasks/{task_id}/nodes/{node_id}/status` | 更新状态 `{status, expected_version?}`（乐观并发） |
| POST | `/task-canvas/tasks/{task_id}/nodes/{node_id}/refs` | 给节点追加受权 ref `{ref}`（幂等） |
| GET | `/task-canvas/tasks/{task_id}/nodes/{node_id}/ref?ref=...&max_bytes=...` | 沿受权 ref 读取原文（默认/硬上限见下，超限截断并标记） |
| POST | `/task-canvas/cleanup` | 显式清理 `actor` 自己 tenant+owner 下已到期任务 `{before?}` |

约束：

- 摘要/详情视图只返回节点级短字段（`node_id`、`summary`、`status`、`depends_on`、
  `ref_count`/`refs` 索引、`version`、`scope`）及预算截断原因；不返回 `detail`（summary 视图）
  或 ref 原文。`expand=detail` 必须且只能指定一个 `node_id`。
- 原文读取独立于节点详情：`ref` 必须已绑定在该 task+node 的授权表里；默认上限 64 KiB，
  硬上限 1 MiB（`max_bytes` 只能收紧）。
- 默认不提供“整图原文导出”。

### 示例

```bash
# 1) 启动（默认关；显式开启）
lightmem-kernel -profile profiles/lims-solo.profile.yaml \
  -listen 127.0.0.1:18443 -task-canvas

# 2) 认证 token 示例（LIMS_AGENT_TOKENS 或 profile auth.agent_tokens）
export TOKEN=...  # 由部署方提供，勿提交真实 token

# 3) 创建任务
curl -sS -X POST http://127.0.0.1:18443/task-canvas/tasks \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"task_id":"release-1235","visibility":"private"}'

# 4) 给节点写短摘要 + 引用大输出 ref（原文已由 OffloadToolOutput 写入 RefStore）
curl -sS -X POST http://127.0.0.1:18443/task-canvas/tasks/release-1235/nodes \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"node_id":"build","status":"running","summary":"构建日志已卸载，见 ref","refs":["lims://local/<32hex>"]}'

# 5) 拉摘要（不含 detail / 原文）
curl -sS "http://127.0.0.1:18443/task-canvas/tasks/release-1235/view?expand=summary" \
  -H "Authorization: Bearer $TOKEN"

# 6) 展开单节点 / 沿 ref 取原文
curl -sS http://127.0.0.1:18443/task-canvas/tasks/release-1235/nodes/build \
  -H "Authorization: Bearer $TOKEN"
curl -sS "http://127.0.0.1:18443/task-canvas/tasks/release-1235/nodes/build/ref?ref=lims%3A%2F%2Flocal%2F<32hex>&max_bytes=4096" \
  -H "Authorization: Bearer $TOKEN"

# 7) 推进状态（expected_version 防止丢更新）
curl -sS -X PATCH http://127.0.0.1:18443/task-canvas/tasks/release-1235/nodes/build/status \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' \
  -d '{"status":"done","expected_version":1}'

# 8) 显式删除 / 过期清理
curl -sS -X DELETE http://127.0.0.1:18443/task-canvas/tasks/release-1235 \
  -H "Authorization: Bearer $TOKEN"
curl -sS -X POST http://127.0.0.1:18443/task-canvas/cleanup \
  -H "Authorization: Bearer $TOKEN" -H 'Content-Type: application/json' -d '{}'
```

## 3. 权限与租户语义

- 身份只来自 `IdentityFromContext(ctx)`（`AuthMiddleware`/回环身份头注入），
  `CanvasActorFromContext` 要求非空 `tenant_id` 且 `user_id`/`agent_id` 至少一个；
  **绝不读取 body 里的 tenant/user**。节点 `scope` 一律由服务端从任务派生。
- 所有任务/节点查询都带 `tenant_id` 过滤；跨租户访问按 `404 task_not_found` 处理，
  不泄漏其他租户是否存在；不同租户可以使用相同的 `task_id` / `node_id` 而不冲突。
- `private`（默认）：仅 owner 可读可写；同租户其他用户也得到 `task_not_found`。
- `tenant` / `shared_user` / `cross_tenant` / `public`：仅同一 tenant 内放宽读；
  写/删仍仅 owner（`403 forbidden`）。**任何可见性都不会跨租户暴露任务**（`public`
  也不例外）。
- 猜 `node_id`（跨任务/不存在）→ `404 node_not_found`；猜未绑定到该节点的 `ref`
  （即使全局内容寻址池里存在）→ `404 ref_not_found`；不会返回内容或摘要。
- 外部 ref 摘要/索引只出现在受权任务的节点响应中；内容寻址共享池不提供按 `ref`
  的公开读取入口，必须先通过 task+node 授权检查。

## 4. 错误码（机器可读 `code`）

| code | HTTP | 语义 |
|---|---:|---|
| `unauthorized` | 401 | 缺少/无效认证身份，或缺 tenant/owner |
| `invalid_request` | 400 | JSON body 不合法 |
| `invalid_task_id` / `invalid_node_id` | 400 | id 不符合 `^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$` |
| `invalid_ref` | 400 | ref 必须是 `lims://local/<32位小写hex>`（拒绝路径穿越字符） |
| `invalid_status` / `invalid_expand_mode` / `detail_node_required` | 400 | 状态/展开参数缺失或不合法 |
| `invalid_visibility` | 400 | 可见性值非法 |
| `invalid_cleanup_time` | 400 | `before` 时间格式非法 |
| `task_not_found` | 404 | 任务不存在、跨租户、或 private 非 owner |
| `node_not_found` | 404 | 节点不存在于该任务 |
| `ref_not_found` | 404 | ref 未授权给该节点（未绑定或猜 ref） |
| `ref_missing` | 404 | ref 已授权但 RefStore 原文缺失/不可读（绝不返回空串冒充） |
| `forbidden` | 403 | 同租户非 owner 尝试修改/删除 |
| `task_exists` | 409 | 同 tenant 内 `task_id` 重复 |
| `duplicate_node` / `unknown_parent` / `unknown_dependency` / `self_reference` / `cycle_detected` | 409 | DAG 校验失败（含持久化快照里的非法环） |
| `version_conflict` | 409 | `expected_version` 与当前节点版本不一致 |
| `dangling_ref` | 409 | 写入时引用了 RefStore 中不存在的 ref |
| `ref_corrupted` | 409 | 原文长度/digest/地址与记录不一致 |
| `ref_store_unavailable` | 503 | 未配置 RefStore |
| `backend_unsupported` | 503 | qdrant / 未暴露 DB 的 pgvector 等后端（明确拒绝，不静默空操作） |
| `persistence_failed` | 500 | SQL 执行/提交失败 |

所有错误响应形如 `{"code":"...","error":"...","message":"..."}`。

## 5. 持久化、重启、并发与生命周期

- **SQLite additive schema**（直接在既有 `*sql.DB` 上执行，不在 `memories` 里存原文）：

```sql
CREATE TABLE IF NOT EXISTS task_canvas_tasks (
  tenant_id TEXT NOT NULL, task_id TEXT NOT NULL, owner_id TEXT NOT NULL,
  visibility TEXT NOT NULL, scope_json TEXT NOT NULL,
  version INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL, expires_at TEXT,
  PRIMARY KEY (tenant_id, task_id)
);
CREATE INDEX IF NOT EXISTS idx_task_canvas_tasks_tenant_owner
  ON task_canvas_tasks (tenant_id, owner_id);
CREATE TABLE IF NOT EXISTS task_canvas_nodes (
  tenant_id TEXT NOT NULL, task_id TEXT NOT NULL, node_id TEXT NOT NULL,
  parent_id TEXT NOT NULL DEFAULT '', depends_on TEXT NOT NULL DEFAULT '[]',
  status TEXT NOT NULL, summary TEXT NOT NULL DEFAULT '',
  detail TEXT NOT NULL DEFAULT '', refs TEXT NOT NULL DEFAULT '[]',
  scope_json TEXT NOT NULL, version INTEGER NOT NULL DEFAULT 1,
  created_at TEXT NOT NULL, updated_at TEXT NOT NULL,
  PRIMARY KEY (tenant_id, task_id, node_id)
);
CREATE INDEX IF NOT EXISTS idx_task_canvas_nodes_task
  ON task_canvas_nodes (tenant_id, task_id);
CREATE TABLE IF NOT EXISTS task_canvas_refs (
  tenant_id TEXT NOT NULL, task_id TEXT NOT NULL, node_id TEXT NOT NULL,
  ref TEXT NOT NULL, digest TEXT NOT NULL DEFAULT '',
  size_bytes INTEGER NOT NULL DEFAULT 0, created_at TEXT NOT NULL,
  PRIMARY KEY (tenant_id, task_id, node_id, ref)
);
CREATE INDEX IF NOT EXISTS idx_task_canvas_refs_ref ON task_canvas_refs (ref);
```

- **重启恢复**：重启后从同一 SQLite 文件读回任务/节点/版本/摘要/依赖/ref 索引，
  原文从 `storage.archive.path` 的 ref 文件读回；字段不变（见
  `TestTaskCanvasPersistenceRestartAndViews`，先关闭连接再重开同一路径验证）。
- **更新与版本**：每次节点变更 `version+1` 并刷新 `updated_at`，同时任务 `version+1`；
  `PATCH status` 可带 `expected_version` 做乐观并发（并发同版本只有一个成功，其余
  `version_conflict`）。同 node/task 的所有写操作在服务互斥锁内串行，SQL 事务保证
  “节点 + 授权表 + 任务版本”原子提交。
- **删除与引用计数**：删除任务在同一事务内删除 `task_canvas_refs` → `task_canvas_nodes`
  → `task_canvas_tasks`（无孤儿节点）；随后对每个 ref 统计全局 `task_canvas_refs`
  引用数，存在其他任务/节点共享时保留原文并计入 `kept_shared_refs`，归零时才
  `RefStore.Delete` 并计入 `deleted_refs`。
- **过期清理**：`POST /task-canvas/cleanup` 只清理认证 actor 自己 tenant+owner 下
  `expires_at <= now/before` 的任务，走与删除相同的级联与引用计数；不会碰其他租户或未到期任务。
- **原文完整性**：`GetRefContent` 读取后重算 sha256 并校验记录的长度与 digest；
  文件缺失 → `ref_missing`，内容被改/长度不符 → `ref_corrupted`，返回 `nil` 结果
  而不是空字符串/摘要冒充。ref 形状白名单 + `LocalRefStore.refToPath` 只允许 32 位 hex，
  无路径穿越；HTTP 请求带 15s 超时，大小有 64KiB 默认上限 / 1MiB 硬上限。
- **任务生命周期与记忆隔离**：任务 `done`/`cancelled`/删除都不会自动把节点变成
  长期召回 fact，也不写入 L0–L3；没有后台 worker / 队列。

## 6. PostgreSQL / Qdrant 边界

- **Qdrant**：不支持任务画布；`NewTaskCanvasService` 对 qdrant 后端明确返回
  `backend_unsupported`，不做静默空操作（见 `TestTaskCanvasBackendUnsupportedAndNilRefStore`）。
- **PostgreSQL**：`kernel/task_canvas_pg.go` 提供独立 additive schema 文本
  `TaskCanvasPGSchemaSQL`（只含 `CREATE TABLE/INDEX IF NOT EXISTS`，无 DROP/ALTER）
  与 `NewTaskCanvasPGService(ctx, *sql.DB, refStore, opts)` 显式入口，SQL 用 `$n`
  占位符（`rebindTaskCanvasPlaceholders`）。
  - 验证方式：对已有 PG 库执行 `TaskCanvasPGSchemaSQL`（或逐条 schema 语句），
    设置 `LIMS_TASK_CANVAS_PG_DSN=...` 后运行
    `go test -run TestTaskCanvasPGLive ./... -count=1`。
  - **本轮未在真实 PG 环境运行**：`TestTaskCanvasPGSchemaAdditive` 只验证 schema 文本
    的 additive 性，`TestTaskCanvasPGLive` 在未设置 DSN 时明确 Skip，不报真机 PASS。
  - 后续 `kernel/skill_store.go` 已补充 `pgBackend.DB()` 供同系列新服务复用，但任务画布的通用构造器
    `NewTaskCanvasService(backend=pgvector)` 仍明确返回 `backend_unsupported`，`lightmem-kernel` 的
    `-task-canvas` 启动接线实测为 SQLite Solo；PG 仍需显式 `NewTaskCanvasPGService` 并经独立真机验证。

## 7. 迁移与回滚

- **迁移**：无需停机改表；开启开关后首次创建服务执行 `CREATE ... IF NOT EXISTS`，
  只在现有 SQLite DB 上新增 3 张 `task_canvas_*` 表与 3 个索引。
- **回滚**：关掉 `-task-canvas` / `LIMS_TASK_CANVAS=1` 并重启即可；旧路由与旧数据完全
  不受影响（`routeHooks` 为空）。如需彻底清理，先通过 API 删除任务（处理 ref 引用计数），
  再手工 `DROP TABLE task_canvas_refs / task_canvas_nodes / task_canvas_tasks`。
- **旧数据/默认关证明**：`TestTaskCanvasLegacySwitchOffZeroChange` 验证不调用
  `EnableTaskCanvas` 时 `routeHooks` 长度不变且 `/task-canvas/tasks/x` 返回 404；
  调用后仅追加一个 hook，未带身份访问返回 401。

## 8. 测试与未覆盖项

历史 T-1235 交付时的 macOS 实跑命令（Go 1.25.14）；合入后完整 Solo 重启/权限/预算验收见 [T-1240 报告](plans/lightmem-upgrade-20261223-results.md)，不把本节单卡测试当成跨后端真机通过：

```bash
cd kernel
go test -run 'TestTaskCanvas' ./... -count=1
go test -race -run 'TestTaskCanvas' ./... -count=1
go test ./... -count=1          # 卡面 verify
```

测试覆盖（均位于 `kernel/task_canvas*_test.go`）：

- `TestTaskCanvasPersistenceRestartAndViews`：创建→加节点/依赖/ref→状态推进→重启恢复；
  摘要视图无 detail/原文、顺序确定；detail 只单节点；ref 原文完整/截断；
- `TestTaskCanvasTenantIsolationAndGuessing`：跨租户全部 404、同租户 private 隐藏、
  同租户 tenant 可见可读不可写、public 不跨租户、同 task_id 跨租户不冲突、猜 node/ref 拒绝；
- `TestTaskCanvasValidationAndDAG`：重复/未知父/未知依赖/自引用/非法状态/非法环（持久化
  快照注入环）/悬空 ref/非法 ref/非法 id/detail 必须指定节点；
- `TestTaskCanvasConcurrency`：并发同节点状态更新（乐观并发 1 成功其余 conflict）、
  并发 append ref 不丢更新；`-race` 通过；
- `TestTaskCanvasDeleteCleanupAndRefCount`：共享 ref 保留/最后引用删除、无孤儿节点、
  过期清理只清本 actor 到期任务；
- `TestTaskCanvasRefIntegrityErrors`：原文缺失 `ref_missing`、同长度篡改 `ref_corrupted`；
- `TestTaskCanvasBackendUnsupportedAndNilRefStore`：qdrant/pgvector 显式 unsupported、
  nil RefStore 的元数据模式与显式错误；
- `TestTaskCanvasLegacySwitchOffZeroChange`：默认关零回归 + Enable 仅加一个 hook；
- `TestTaskCanvasHTTPAuthIsolationAndFlow`：真实 `AuthMiddleware`+`RequireIdentity`+Bearer
  token 全链路（body 伪造 tenant 被忽略、跨租户/越权、预算视图、截断 ref、缺失 ref、
  删除与清理）；
- `TestTaskCanvasPGSchemaAdditive` / `TestTaskCanvasPlaceholderRebind`：PG schema additive
  文本与占位符；`TestTaskCanvasPGLive` 未设置 DSN 时 Skip。

未覆盖/已知限制（明确写出，不冒称完成）：

- 真实 PostgreSQL 未跑（仅 schema 文本 + 可跳过的 live test）；
- Qdrant 不支持（显式错误）；
- 未做前端/Memory Hub/LLM 总结器/常驻提炼/异步队列/召回策略改动；
- 本卡只交付服务与契约；T-1236 已补齐 MCP 闭环与离线 payload 对照（见 `docs/api.md`），T-1240 已补充 Solo 端到端压缩/恢复实测；真实在线 LLM 的 token 用量与成功率仍未测。本卡未引入任何第三方 Go 依赖，未改 `go.mod` / `go.sum` / 旧 SQL。

## 9. MCP 适配实现与调用约定（T-1236 已合入）

MCP 工具（`kernel/mcp_tools_canvas.go`）通过现有 loopback REST 适配器调用
上述 `/task-canvas/*` 路由，不复制 HTTP handler、不绕过认证/租户过滤；摘要视图只输出
短字段，展开/取原文必须显式指定节点/ref。既有 13 个工具的默认行为不变，新增 6 个
`lightmem_canvas_*` 工具随 `tools/list` 可见，kernel 未启用画布时调用返回明确工具错误。
本文的单卡实测只代表画布与 MCP 画布契约；预算/Loadout 的独立测试证据见 [预算与 Loadout](loadout-budget.md)。
