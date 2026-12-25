# lightmem 蓝绿热替换设计与契约（第二层，2026-12-24）

> 对应系列：`lightmem-safe-upgrade`（Hive 计划：`hive/docs/plans/lightmem-safe-upgrade-20261224.md`）
> 状态：**B1～B4 已实现（网关/控制面、单写者、切流/排空/回滚、一键升级接线与 handoff 写门控修复 T-1295）；T-1271 隔离真机验收历史结论为 NO-GO（handoff 窗口 46 次 `503 E_READ_ONLY`）；修复后 T-1296 在 0.88 隔离真机复验为 GO（仅限常规 switch/rollback 范围；原始读写 5xx=0、断连=0、单写者 0 违反）**。当前仍默认不部署、不接管、不切生产、禁止用于生产，0.88 生产入口未启用第二层；0.88 生产服务与默认直连部署未因验收而修改。实现/隔离验收细节、T-1271 历史 NO-GO 与 T-1296 复验证据见 `docs/plans/lightmem-bluegreen-results.md`（§6/§8 为 T-1271 原文，§10 为修复后复验）；下面 §1～§6 保留 B1 设计原文，后续实现与真机结果见 §9～§11。
> 适用：PostgreSQL Family 的内核二进制 **routine** 热替换；不承诺 Solo SQLite 严格零中断、首次接管零停机、网关/MCP 自身二进制升级零中断。

## 1. 目标与边界

本层在既有直连部署之外，提供一个**可选**的本地稳定入口 `lightmem-gateway`：

- 对外仍是一个稳定本地端口（计划 0.88 默认 `18443`），由网关持有；蓝/绿两个内核实例监听各自仅回环的内部端口（计划 `18501` / `18502`），共用同一 PostgreSQL 数据源与既有权限/模型。
- 网关只做最小透明 HTTP 代理、受保护控制面、切换状态机与连接排空；**不复制业务 handler**、不缓存记忆/权限、不改召回排序、不改写响应。
- 默认**不部署、不自动启动、不接管端口**。未显式启用时，现有 `lightmem-kernel` 直接监听语义逐位不变。

### 非目标（明确不做）

- 不重写 SQLite，不新增 Redis/RabbitMQ/Kafka/外部负载均衡器/编排器，不新增第三方 Go 依赖。
- 不做进程内代码注入/内存迁移，不把重启伪装成热更新。
- 不自动修改生产配置、不自动重启 0.88、不做 schema 迁移。
- 不承诺：Solo SQLite 严格零中断、首次部署/接管零停机、网关或 MCP 自身二进制升级零中断、跨大版本不可逆数据迁移。
- **B1 不实现真实切流**：`/control/v1/switch` 与 `/control/v1/takeover` 返回 501；不得把 B1 称为“已完成蓝绿热替换”。

## 2. 组件与文件

```
客户端 ──> lightmem-gateway frontend (稳定入口 / 计划 :18443)
                │  最小透明反向代理（按当前 active slot 路由）
                ├──> blue  upstream  127.0.0.1:18501  (lightmem-kernel)
                └──> green upstream  127.0.0.1:18502  (lightmem-kernel)
本机运维 ──> lightmem-gateway control (仅回环 / 计划 127.0.0.1:18510)
                └── state-dir/state.json + control.lock（同机单写者 flock）
```

代码位置（B1）：

| 路径 | 职责 |
|---|---|
| `kernel/cmd/lightmem-gateway/main.go` | CLI `serve`、显式未接管启动、优雅退出 |
| `kernel/cmd/lightmem-gateway/internal/config` | 回环 upstream allowlist、控制面回环校验、token 文件权限校验（0600） |
| `kernel/cmd/lightmem-gateway/internal/state` | 版本化状态、单写者 flock、原子落盘、generation/操作 ID 去重 |
| `kernel/cmd/lightmem-gateway/internal/proxy` | 最小透明代理、每槽独立 Transport、在途计数、连接排空 |
| `kernel/cmd/lightmem-gateway/internal/check` | 只读 `/healthz` `/livez` `/readyz` 预检（禁重定向） |
| `kernel/cmd/lightmem-gateway/internal/control` | 受保护控制面（status / precheck / switch dry-run / rollback / 501 switch/takeover） |

## 3. 代理契约

1. **稳定入口**：仅当状态为 `taken_over=true` 且 active slot 合法时转发；B1 启动强制显式 `taken_over=false`（若 state 被标成已接管则拒绝启动），所有请求返回
   `503 {"error":"...","code":"gateway_not_taken_over"}`，**不接触任何 upstream**。
2. **upstream 白名单**：`--blue` / `--green` 只接受 `127.0.0.1` / `::1` / `localhost` 的 `host:port`；拒绝 scheme、path、userinfo、query、非回环地址、0 端口、相同双槽。拨号层再校验一次目标为回环（纵深防御）。
3. **透明转发**：保留 HTTP 方法、路径、query、请求体、`Authorization` 与 `X-Lightmem-{User,Tenant,Agent}` 等头、上游状态码（含 4xx/5xx）与响应体/关键响应头；只使用 Go 标准库 `httputil.ReverseProxy` 的最小改写。
4. **禁自动重定向**：代理不跟随 3xx，原样返回 `Location`；只读预检的 HTTP 客户端设置 `CheckRedirect = ErrUseLastResponse`，遇到 3xx 记为 `redirect_blocked` 且不判定就绪。
5. **流式**：`FlushInterval = -1`，SSE/慢响应按块即时刷新，不被整体缓冲；`ResponseHeaderTimeout=30s` 只约束响应头等待，不设整体请求超时（不切断长流）。
6. **连接与 keep-alive**：每个槽独立 `http.Transport`（`Proxy=nil`、`IdleConnTimeout=60s`、最多 32 空闲连接/主机）。空闲 keep-alive 不得永久拖住退出：排空完成后 `CloseIdleConnections()`，在途连接不受影响。
7. **排空（为 B3 准备）**：`Router.DrainSlot(ctx, slot, timeout)` 先标记 draining，再有界轮询该槽在途请求计数直到归零，随后关闭空闲连接；超时返回 `ErrDrainTimeout`，**不 kill 在途请求、不重放非幂等写**。B3 必须在切流后调用它，不能把 SIGTERM 当作排空。
8. **错误语义**：上游不可达/连接失败返回 `502 {"error":"upstream request failed","code":"upstream_unavailable"}`；请求被客户端取消不误写 502。错误日志只记录槽名、方法与通用原因，**不记录 token、请求头、query、正文或响应正文**。

## 4. 受保护控制面契约

控制面只绑定回环地址（配置校验 + 监听后二次校验绑定 IP 为 loopback）。所有端点要求：

- **鉴权**：`Authorization: Bearer <token>` 或 `X-Lightmem-Control-Token: <token>`；常量时间比较；缺失/错误返回 `401 E_UNAUTHORIZED`。token 从 `--token-file` 读取，文件必须是常规文件且权限不得含 group/other 位（如 0600），长度 ≥16。
- **CSRF 边界**：带 `Origin` 头的请求一律 `403 E_ORIGIN_FORBIDDEN`；写操作要求 `Content-Type: application/json`（否则 415）；请求体 ≤8KB 且严格 JSON（未知字段拒绝）。
- **显式操作 ID**：所有 POST 必须带 `X-Lightmem-Operation-Id`，格式 `[A-Za-z0-9][A-Za-z0-9._-]{0,63}`；重复操作 ID 返回 `409 E_DUPLICATE_OPERATION`（内存最近 32 条记录于 state）。
- **generation 校验**：所有 POST 必须带 `X-Lightmem-Generation`；与当前 `state.generation` 不一致返回 `409 E_GENERATION_MISMATCH`（响应带 `current_generation`）。校验在 `flock` 临界区内与写入一起完成，防止并发 TOCTOU。
- **同机单写者锁**：`state-dir/control.lock` 上 `flock(LOCK_EX|LOCK_NB)`，拿不到返回 `409 E_BUSY`；同一时刻只有一个控制操作能读改写状态。
- **原子持久化**：`state-dir` 强制 0700，状态写临时文件 0600 → `fsync` → `rename` → 目录 `fsync`；版本不匹配、缺字段、未知字段、非法状态均拒绝加载。
- **操作映射**：

| 方法与路径 | 行为 |
|---|---|
| `GET /control/v1/status` | 返回 state + 代理 active/inflight 证据 |
| `POST /control/v1/precheck` `{"slot":"blue\|green"}` | 对指定槽做只读 `/healthz` `/livez` `/readyz` 预检（2s 预算），记录版本/健康/只读模式/数据身份；成功 `phase=prechecked`，失败 `phase=failed` + `last_error`；generation +1 |
| `POST /control/v1/switch/dry-run` `{"slot":"blue\|green"}` | 只读校验：未接管 / 无预检证据 / 未就绪 / 非只读 / 后台任务未禁 / 已是 active 均给出 reasons；**不改流量、不改 generation** |
| `POST /control/v1/rollback` `{}` 或 `{"slot":"..."}` | 未接管模式下为受审计 no-op（`rolled_back=false, traffic_changed=false`），记录 `phase=rolled_back`；若状态为已接管则 501 拒绝（B3 实装切回） |
| `POST /control/v1/switch` | B1 固定 `501 E_SWITCH_NOT_IMPLEMENTED_B1`，不改状态、不改流量 |
| `POST /control/v1/takeover` | B1 固定 `501 E_TAKEOVER_NOT_IMPLEMENTED_B1` |

## 5. 状态模型

`state.json`（version=1）字段：

- `taken_over`：是否已接管入口；B1 恒为 false。
- `active_slot`：`blue|green`，未接管时必须为空。
- `generation`：单调递增；每次成功 mutation +1（dry-run 不 bump）。
- `phase`：`untakeover → prechecked → dry_run_ok → taken_over → switching → draining → rolled_back/failed`（B1 只发生 `untakeover/prechecked/failed/rolled_back`）。
- `slots.{blue,green}`：`upstream`、`role`、`health`（检查时间、健康结论、`/livez`、`/readyz`、`version`、`write_mode`、`background_tasks`、`data_identity`、错误）、`draining`。
- `rollback_point`：上次可回滚的 generation / active slot / 操作 ID / 原因 / 时间。
- `draining`：退场槽、开始时间、截止时间、在途数、是否完成、错误。
- `last_operation_id` / `last_error` / `recent_operations` / `updated_at`。

## 6. 上生产前硬门槛（B1 阶段的设计清单；B2/B3 实现与验收状态见 §9～§11）

以下约束不能因某张实现卡 done 就视为已满足。B1 交付时仅记录契约与检查位；后续 B2/B3 实现与 T-1271 真机结果及仍未达标项，以 §9～§11 和 `docs/plans/lightmem-bluegreen-results.md` 为准：

1. **两实例不双写后台任务**：候选实例在接管前必须是明确的只读/不启后台任务模式（或可验证的维护租约保证全库单写者）。覆盖 `consolidate`、access-flush、生命周期/维护、drift/flush 等现有后台循环。不得靠文档约定，必须有代码强制 + 健康状态可观察（计划 `/healthz` 暴露 `write_mode` / `background_tasks`）。
2. **写者所有权交接**：接管前旧 active 仍负责后台任务；交接/排空按明确顺序转移。两个候选同时抢占必须被阻止或严格只有一个合法写者；候选只读时读请求可用但无后台写入。
3. **PG 数据兼容**：新/旧二进制必须能读同一 PG schema；不兼容的数据格式/迁移必须拒绝并退回第一层维护窗口，不自动迁移。切换前需校验同一 PG 数据身份与只读哨兵/旧记忆可读。允许隔离/fake PG 测试，真机由后续验收卡补齐。
4. **切流判据**（B3）：只有新候选启动完成、版本正确、`/livez` `/readyz` 通过、鉴权/关键路由通过、只读哨兵与旧记忆可读、同 PG 身份、后台所有权合规，才允许把新请求切到新槽；仅 `/healthz` 200 不得切流；慢/坏/未就绪/错版本候选必须保留旧 active。
5. **失败回切**：失败/超时保留状态与错误证据，按契约切回旧槽；不得用 kill 代替 drain；不对非幂等写自动重放。

## 7. 首次接管受控步骤草案（仅文档，未执行）

首次接管是一次**受控维护窗口**，不宣称零停机；routine 热替换只在接管完成后成立。

1. 维护窗口前：确认内核 health/version/鉴权/旧记忆哨兵；按第一层 `lightmem-upgrade plan` 预演并完成经校验备份。
2. 端口规划（示例，实际以实现/部署单为准）：
   - 稳定入口：`0.0.0.0:18443`（网关持有，替代原内核直连端口）
   - blue：`127.0.0.1:18501`，green：`127.0.0.1:18502`
   - 控制面：`127.0.0.1:18510`（仅回环）
   - 状态目录：如 `/var/lib/lightmem-gateway`（0700），token 文件 0600
3. 先启动新内核到内部槽（候选只读模式，同 PG），验证 `/livez` `/readyz` `/healthz`、版本、鉴权、只读哨兵。
4. 启动网关（显式未接管），用控制面 `precheck` → `switch/dry-run` 留证据；确认 `taken_over=false` 时入口返回 503，不影响原直连。
5. 批准窗口内切流：B3 实现后由显式操作 ID 执行 switch + drain；更新 rc.d 使网关常驻、原内核实例改用内部端口；验证旧记忆可读、新写可见、单写者与鉴权。
6. 失败则按契约切回旧槽并保留证据；路由/MCP 自身升级另行安排短暂重启，不纳入本层零中断承诺。

## 8. 测试方法与已覆盖证据（B1）

命令（Go 1.25，POSIX）：

```sh
cd kernel && go test ./cmd/lightmem-gateway/... -count=1
```

B1 测试覆盖：

- `config`：回环 upstream allowlist（拒绝 scheme/path/非回环/0 端口）、控制面仅回环、双槽必须不同、token 文件 0600 权限与长度。
- `state`：显式未接管初始态、generation/操作 ID 去重、失败回调不落盘、16 并发 mutation 仅一个胜出、非法/未知字段拒绝、状态文件 0600 与目录 0700、深拷贝。
- `proxy`：未接管 503 且不触达上游、非回环 upstream 拒绝、方法/路径/query/Authorization/租户头/状态码/响应头/正文透传、SSE 流式不被缓冲、3xx 原样返回不跟随、上游失败 502 JSON、切换后新请求走新槽且旧在途请求完成、有界排空超时不杀在途、8 并发混合请求跨切换无错误、keep-alive 空闲连接被排空关闭、未知槽拒绝。
- `check`：仅 GET 的只读预检、健康/就绪/版本/只读模式/数据身份解析、degraded/503 不通过、3xx 不跟随、非回环拒绝、慢上游超时。
- `control`：鉴权/Origin/方法拒绝、precheck 成功与失败落状态、dry-run 未接管不可切且无副作用、缺 operation id/generation/错 generation/非法槽/任意 URL/未知字段/错 Content-Type 拒绝、重复操作拒绝、12 并发仅一个胜出、switch/takeover 固定 501 且不改状态、rollback 未接管 no-op。
- `main`：真实子进程启动、显式未接管入口 503、控制面鉴权/预检/501、SIGINT 优雅退出码 0。

### 未测 / 未实现边界（如实记录）

- B2 交付时未在 0.88 FreeBSD 真机运行；T-1271 后续已在 0.88 隔离环境使用真实 PostgreSQL Family 克隆库、真实内核二进制与网关完成验收，见 `docs/plans/lightmem-bluegreen-results.md`。实测 handoff 窗口出现写请求 `503 E_READ_ONLY`（46 次），当时严格零停机为 **NO-GO**；未验证复制延迟/连接池隔离/实际 schema 迁移元数据。T-1295 修复 handoff 写门控后，T-1296 在 0.88 隔离真机复验为 **GO（仅限常规 switch/rollback 范围）**，见 §11。
- 未实现流量切换、首次接管、候选只读模式、单写者后台所有权强制、PG 数据兼容门槛实现（B2/B3）。
- 网关/MCP 自身二进制升级不在零中断承诺内。
- 当前仅在 macOS Go 1.25 环境真实跑通上述 Go 测试；FreeBSD 构建与运行由后续卡/真机验收补齐。
---

## 9. B2 单写者与数据兼容门槛（T-1269 实现）

> 本节记录已落地的代码强制机制与不变量；B1 的“未实现”说明由本节取代，但真机 PG 验收仍由后续卡补齐。

### 9.1 写者角色与单写者 lease

新增共享包 `kernel/cmd/lightmem-kernel/ownership`：同机互斥 `flock(LOCK_EX|LOCK_NB)` 写者租约文件（如 `state-dir/../writer.lock`，0600）。成功持有者写入 `owner/role/pid/acquired_at` 元数据；进程退出/崩溃时内核自动释放锁，不存在永久死锁。`Inspect` 仅作诊断证据。

`lightmem-kernel` 新增显式参数（缺省为空 = 旧单进程行为逐位不变）：

| 参数 | 语义 |
|---|---|
| `-writer-role=active` | 启动时立刻抢 `-writer-lease-file`；被占用则拒绝启动（防双写者）。持有 lease 时启动后台任务且允许写。 |
| `-writer-role=standby` | 只读候选：不抢已持有的 lease、不启后台任务、拒绝写请求；lease 变空后 100ms 内自动获取 lease、启动后台任务并转为可写（`standby_promoted`）。 |
| `-writer-role=candidate` | 严格只读候选：永不获取 lease、不启任何后台任务、持续拒绝写请求；用于预检/只读验证。 |
| `-writer-lease-file PATH` | active/standby 必填，candidate 可选；`-writer-role` 为空时禁止单独指定（避免误配）。 |

后台任务范围（只有 writer 才启动，候选只读完全不创建这些 goroutine）：

- `consolidate` 整合 worker（`cons.Start`）
- access-flush 定时器（`LIMS_ACCESS_FLUSH_INTERVAL`）
- maintenance/lifecycle 调度器（`LIMS_LIFECYCLE_INTERVAL` / `LIMS_MAINTENANCE_INTERVAL`，覆盖生命周期/维护/drift/flush 等维护引擎集）

写入闸门（`writerGate.Middleware`）在鉴权/身份中间件之后、业务 handler 之前：非 writer 时仅允许 `GET/HEAD/OPTIONS` 与只读 POST 白名单（`/search/vector`、`/mem/router`、`/tools/memory/recall`、`/tools/memory/recall/budget`、`/assets/recall`、`/skills/recall`）；其余写方法/路径返回 `503 {"code":"E_READ_ONLY"}` 与 `X-Lightmem-Write-Mode: read_only`。`/mcp` POST 不在白名单内（候选只读时拒绝，避免 JSON-RPC 混写）。

`/healthz` 仅在 writer 模式追加字段（缺省模式输出与旧版一致）：

- `write_mode`: `read_only` | `read_write`
- `background_tasks`: `disabled` | `enabled`
- `writer_role`: `active` | `candidate_read_only` | `standby_read_only` | `standby_promoted`
- `writer_lease_held`: bool
- `data_identity`: 非敏感存储身份摘要（PG family: `pgvector:<sha256(host|port|db|user)[:8]>`，不含口令；SQLite 返回 `sqlite:<hash>` 或 `sqlite:memory` 明确不可持久化）

### 9.2 写者所有权交接契约（受控顺序）

接管前旧 active 继续负责后台任务，新候选严格只读；切换时按以下顺序交接（B3 编排调用）：

1. 候选以 `-writer-role=standby`（或 `candidate` 做纯预检）启动：读到旧 active 持有的 lease → `write_mode=read_only`、`background_tasks=disabled`、`writer_lease_held=false`。
2. 网关完成候选预检（版本/`livez`/`readyz`/只读模式/无后台/lease 未持有/同一 `data_identity`）并切流准备就绪。
3. 网关向旧 active 发送 `SIGUSR2`（quiesce）：旧 active 先把自身闸门置只读（新写立刻 `E_READ_ONLY`），停止当前一代后台任务（`maint.Stop`/`Wait`、取消并等待 consolidate/access-flush），再释放 writer lease；HTTP 服务保持存活以排空已在途请求。
4. 候选 `standby` 轮询到 lease 空闲后获取 lease、启动后台任务并转为 `write_mode=read_write`/`standby_promoted`；网关等到此状态后才把新请求切到候选槽。
5. 旧 active 的在途请求完成后由网关 `DrainSlot` 确认归零，再发送 `SIGTERM` 退出；全程只有一个 writer。

不变量与反证：

- 两个 `active` 同时启动：只有一个能拿到 flock，另一个以非零退出并在日志给出 `another writer holds lease ... refusing to start second writer`（单写者反证，自带 subprocess 测试）。
- 两个 `candidate` 同时存在：均只读、均不持有 lease、均不启动后台 goroutine，读请求可用，写请求全部 `E_READ_ONLY`。
- 候选在 lease 释放前保持 `standby_read_only`，释放后严格只有一个 `standby` 晋升为 writer。
- 旧 active 收到 `SIGUSR2` 后即使仍有 HTTP 请求也不能再写库；lease 释放前后台任务已停止，避免“新 writer 已启动、旧后台仍在写”的重叠窗口。

### 9.3 PG schema / 数据格式兼容门槛

新增 `kernel/cmd/lightmem-gateway/internal/compat`（纯 Go，无第三方依赖）：

- `Snapshot{backend, schema_digest, data_format_version, applied_migrations, pending_migrations, requires_migration, kernel_version, rollback_safe}` 描述单槽只读观察。
- `DigestSchema(columns, migrations)` 对规范化（大小写/空白折叠、顺序无关）列定义与已应用迁移计算 SHA-256；`SchemaDiff` 给出差异键。
- `Evaluate(oldSnap, newSnap, policy)` 规则：
  1. 双槽必须是 PostgreSQL Family（`pgvector` 或 `pgvector+shard`）且同变体；SQLite/Solo/Qdrant 直接拒绝 `E_BACKEND_NOT_SUPPORTED`；
  2. `new.requires_migration=true` 或 `pending_migrations` 非空 → `E_MIGRATION_PENDING`；
  3. 已应用迁移集合不一致 → `E_MIGRATION_STATE_MISMATCH`；
  4. `schema_digest` 缺失或不相等 → `E_SCHEMA_DIGEST_MISMATCH`（任何 schema 变更都不自动迁移）；
  5. `data_format_version` 不相等 → `E_DATA_FORMAT_INCOMPATIBLE`；
  6. `rollback_safe=false` → `E_ROLLBACK_UNSAFE`（旧二进制不能安全读新数据）；
  7. 配置了版本白名单时新内核版本不在白名单 → `E_KERNEL_VERSION_NOT_ALLOWED`。
- 任一不满足返回 `OK=false`、`code`、`reasons` 与 `fallback="first_layer_maintenance_window"`：必须退回第一层维护窗口，禁止自动迁移或强行切流。真实 PG 元数据读取与真机证据由后续验收卡接入；当前纯 Go 测试覆盖全部拒绝分支与 digest 确定性。

### 9.4 网关预检收紧

`control` 的 switch dry-run 现在要求候选健康证据同时满足：`health.write_mode=="read_only"`、`health.background_tasks=="disabled"`、`writer_lease_held==false`、`data_identity` 非空、`healthz ok`、`livez`、`readyz`。缺字段（旧内核/未启用 writer 模式）或任何一项不满足都会使 `eligible=false` 并给出对应 reason；B1 的显式未接管门 `gateway_not_taken_over` 仍然保留。

### 9.5 B2 测试与回归

- `cd kernel && go test ./cmd/lightmem-kernel/... ./cmd/lightmem-gateway/... -count=1`
- 新测试覆盖：lease 互斥/并发仅一个赢家/持有进程退出自动释放；候选只读闸门（写拒绝、读与只读 POST 放行）；`/healthz` writer 字段；后台 runner 启停与重启；active 冲突拒绝启动；candidate 永不抢 lease/不启后台；standby 仅在 lease 释放后晋升并可 quiesce；真实子进程（临时 SQLite profile）验证 candidate 无后台（`last_consolidate` 为空）、active 冲突失败、SIGUSR2 交接后老实例只读/新实例可写且能读旧记忆；compat 全部分支；控制面 dry-run 对非只读/有后台/持 lease/缺 data_identity 的拒绝。
- 缺省 `-writer-role=""` 不新增任何中间件、不包装 `/healthz`、不改变启动/关闭路径；`go test ./...` 全量回归见交付总结。

### 9.6 边界与未测项

- 真实 PostgreSQL Family 双实例共享 schema / advisory 之外的真机单写者证据未测（当前 lease 为同机 flock；跨机部署不在本层承诺内），由后续真机验收卡补齐。
- `candidate` 模式下 `/mcp` 整体拒绝，MCP 只读工具查询未做 JSON-RPC 级拆分。
- 候选只读期间读请求走 SQLite/PG 读路径；真实 PG 读写会话隔离、连接池与复制延迟未在真机验证。
- 网关自身/MCP 自身二进制升级仍不纳入零中断承诺。

---

## 10. B3 切流、排空、回滚与可选一键升级接线（T-1270 实现）

> 本节记录第二层切换闭环的已落地契约。默认直连单进程部署与第一层 `lightmem-upgrade` 默认路径未被替换；蓝绿路径必须显式配置才启用。

### 10.1 首次接管与切换前校验（`switchover.Validator`）

- `POST /control/v1/takeover`：仅在未接管状态可用，必须同时提供 `confirm_maintenance_window=true` 与 `expected_version`（缺省取网关 `--expected-version`），否则分别返回 `400 E_MAINTENANCE_WINDOW_REQUIRED` / `400 E_EXPECTED_VERSION_REQUIRED`。首次接管是一次性维护窗口，不承诺零中断；已接管后再次 takeover 返回 `409 E_ALREADY_TAKEN_OVER`。预检失败返回 `409 E_TAKEOVER_PRECHECK_FAILED`，流量不变并写入 takeover 证据。
- `POST /control/v1/switch` 顺序固定为：**Precheck → 旧 active SIGUSR2 交接 → 校验旧只读/候选取 lease → 切流 → 有界 drain → 停止旧进程**。Precheck 失败返回 `409 E_PRECHECK_FAILED`，旧 active 完全不动。
- Precheck 检查项（全部通过才能进入 handoff）：
  - 旧 active：`/healthz` ok、`/livez` 200、`/readyz` 200、`write_mode=read_write`、`background_tasks=enabled`、`writer_lease_held=true`、`data_identity` 非空；
  - 候选：`/healthz` ok、`/livez` 200、`/readyz` 200、版本精确等于 `expected_version`、`write_mode=read_only`、`background_tasks=disabled`、`writer_lease_held=false`、`writer_role=standby_read_only`、`data_identity` 与旧槽相等；
  - 安全与路由：候选不经 token 访问 `GET /search` 必须返回 401/403（鉴权不可被绕过），带 probe token 访问 `GET /search` 必须 200（关键路由鉴权后可用）；
  - 数据哨兵：旧槽与候选上均以 probe token + tenant/viewer 检索哨兵 query，旧记忆 `memory_id` 集合在候选中全部可读（可配置 `--require-old-memory` 强制至少命中一条）。缺 probe token / tenant / query 时 fail-closed 为 `probe_not_configured`。
- 候选慢/仅 healthz 200/`livez` 或 `readyz` 非 200/错误版本/放行未鉴权 `/search`/旧记忆不可读均不会切流；HTTP probe 有 2s 超时，不跟随 3xx。

### 10.2 切换、代理与 drain 契约

- 网关 `proxy.Router` 维护单写者流量开关与在途计数；切流点（`Router.SetActive(true, newSlot)`）之后新请求全部走新槽，旧槽只负责完成已进入的请求。（T-1295 起网关在旧槽 quiesce 前对写请求加写门控：`CloseWriteGate` 后到达的写请求有界排队，不读取或缓冲 body、不访问上游、不自动重放；`OpenWriteGate` 后每个挂起请求只向当时 active 槽派发一次，成功切流后是新写者，失败中止且未切流时是旧 active。在途写由旧槽完成后才 quiesce；T-1296 复验常规成功切换路径该类 503 为 0，见 §11。）
- 切流后网关立即进入 `draining` 状态并持久化 rollback point（旧槽 + generation + operation id）。`DrainSlot` 按连接级跟踪在途请求（含慢响应、chunked/SSE 流式），等到计数归零才完成；空闲 keep-alive 连接被主动关闭，不阻塞退出；非幂等写请求不做自动重放，客户端看到的 `503 E_READ_ONLY` 仅在旧 active quiesce 后到候选晋升前的窄窗口可能出现。
- `drain_timeout` 有界（请求可带 `drain_timeout_ms`，缺省 `--drain-timeout` 30s）。超时返回 `504 E_DRAIN_TIMEOUT`（其他 drain 错误 `500 E_DRAIN_FAILED`），此时**不停止旧进程、不 kill 在途请求**，流量切回旧槽，状态 `phase=rolled_back`、`rolled_back=true`、`traffic_changed=false`，并在 `last_switch.error` 记录原因；已在旧槽被 quiesce 的进程保持只读，写能力恢复需外部重启或后续机制（证据写入 warning `old slot was already quiesced; writer recovery may be required`）。
- handoff 失败返回 `503 E_SWITCH_HANDOFF_FAILED`，保留旧 active 为 active，尝试将候选 quiesce 回只读，并记录 `post_checks` 与 warning。drain 成功后才调用 `StopOld`（`SIGTERM` 并等待退出，`--stop-timeout` 缺省 10s）；停止失败不逆转切换，只写 warning 且 `old_stopped=false`，绝不使用 `SIGKILL` 冒充排空。
- 成功响应与持久证据：`switched=true`、`traffic_changed=true`、`from_slot`/`to_slot`、`drain_inflight`、`drain_ms`、`old_stopped`、`warnings`、完整 `evidence`（kind/operation_id/from/to/expected_version/version/data_identity/时间/耗时/checks/post_checks/warnings/error）与 `state`；`state.phase=switched`、`state.active_slot=新槽`、`state.rollback_point=旧槽`、`state.last_switch` 深拷贝持久化。

### 10.3 显式回滚（live rollback）

- 已接管状态下 `POST /control/v1/rollback` 为真实切回：校验目标槽健康、`data_identity` 与当前 active 一致、读写所有权自洽（`read_write+enabled+lease=true` 或 `read_only+disabled+lease=false`）；目标不健康返回 `409 E_ROLLBACK_TARGET_UNHEALTHY` 并保持当前槽不变。
- 通过后切换流量到目标槽并 drain 当前槽，再停止当前槽进程；drain 超时则切回当前槽并记录错误（不 kill 在途）。成功后 `phase=rolled_back`、`active_slot=目标槽`、`rollback_point=null`，证据 `kind=rollback`、`target_slot`、`old_stopped`。未接管时仍为 no-op（B1 兼容）。
- 回滚不恢复数据库/不迁移 schema、不做应用层数据补偿；若旧进程已被 `StopOld` 停止，则目标健康校验失败，需外部先拉起旧槽（一键升级适配器会在回滚时自行启动目标进程）。

### 10.4 `lightmem-upgrade` 可选热替换接线（默认关闭）

- 新增 `--bluegreen-config <path>`（apply/rollback 可用，plan 拒绝）。未提供时完全走第一层单进程停启/回滚路径，原有测试全部保持通过；`--bluegreen-config` 非空才进入热路径。
- 配置要求：`control_url` 仅允许 loopback `http`；`token_file` 必须 0600 且内容 ≥16 字符；`expected_version` 缺省/`auto` 时取构建 `SourceCommit`；`slots.blue/green` 描述 upstream/command/env/dir/pid_file，命令占位符 `{binary}` `{staged_binary}` `{profile}` `{root}` `{slot}` `{writer_role}`；`rollback_slot` 可指定回滚目标。未知 JSON 字段拒绝。
- 热路径 eligibility：仅当升级项全部是内核二进制 `t.BinaryPath` 与 `config`/`rc.conf` 时允许；MCP/其他二进制、`rc.d` 脚本、新 abilities 均拒绝（退回第一层或报错，不伪装零中断）。Preflight 在安装前查询网关 `/control/v1/status`，要求已 `taken_over`，否则在改动磁盘前失败（`ExitApplyFailed`）。
- Apply 安装后：启动非 active 候选进程（`{writer_role}=standby`，写 0600 pidfile），轮询候选健康为 `standby_read_only`/只读/无后台/无 lease/版本匹配，调 `/control/v1/precheck` 刷新 generation，再调 `/control/v1/switch`；成功后不调用第一层 `Service.Stop/Start`，用响应 evidence/state 生成 Verification 并写入 manifest/report `HotSwitch`。
- 热切换失败：调用适配器 `Rollback`（尝试启动/切回 rollback 目标）并仅恢复安装文件，不停止/启动第一层服务、不恢复数据库；状态为 `rolled_back`（`ExitRolledBack`）或 `rollback_failed`。显式 rollback 若 manifest 标记 `HotSwitch.Used`，必须提供 `--bluegreen-config`，先恢复文件再调网关回滚，不用第一层 stop/start。

### 10.5 T-1270 测试与实测证据（macOS，Go 1.25，Python 3.12/pytest）

- Go：`cd kernel && go test ./cmd/lightmem-gateway/... ./cmd/lightmem-upgrade/... -count=1` 全通过；新增 `control/switch_b3_test.go`（precheck 失败不改流量、慢在途 drain 后切流且仅 drain 后停旧、drain 超时回滚不杀旧/在途、handoff 失败保留旧 active、takeover + live rollback + 不健康回滚、错误 generation 不改状态）、`switchover/validator_test.go`（Pre/Post/Takeover/Rollback 正常与版本/写模式/后台/lease/角色/identity/鉴权/readyz/livez/旧记忆缺失/配置缺失分支）、`bluegreen_test.go` / `bluegreen_adapter_test.go` / `cli_bluegreen_test.go`（默认关闭保持第一层、hot 成功跳过 service stop/start、preflight 失败不安装、hot 失败自动回滚、显式 rollback 需配置、eligibility 拒绝 MCP/rc.d/新能力、配置 loopback/权限/未知字段校验、preflight 要求 taken_over）。
- Python：`python -m pytest -q tests/test_lightmem_hot_upgrade.py` 实测 **9 passed in 29.62s**（会话内真实构建 gateway 与两份不同 BuildVersion 的 kernel 二进制，临时端口/临时 SQLite profile，不触碰生产数据/配置）：
  1. 真实 gateway + 两个独立 PID 临时 upstream（真实 flock 写者租约、真实 SIGUSR2/SIGTERM）：并发 4 worker 读/写/12 块 chunked 流式 + 慢请求 + 空闲 keep-alive 跨真实 `/control/v1/switch`。实测 `duration_ms=1222`、`drain_ms=1131`、`drain_inflight=5`、`old_stopped=true`；慢请求与 12 块流式均从旧槽完整返回、首块延迟显著小于总时长（未缓冲）、旧进程在 drain 完成后退出、新请求全部落新槽、旧哨兵可读、新写可见、worker 0 错误（quiesce→晋升窄窗口的 `503 E_READ_ONLY` 重试成功）。
  2. 参数化失败候选（readyz 503、livez 500、版本错误、候选未强制鉴权、healthz 慢 2.4s）：全部 `409 E_PRECHECK_FAILED`，流量保持旧槽、旧 active 仍 `read_write` 且持 lease、两进程均存活、失败证据落盘。
  3. drain 超时：返回 `504 E_DRAIN_TIMEOUT`、`rolled_back=true`、`traffic_changed=false`、`phase=rolled_back`；旧进程存活、未被 kill，hang 请求在释放后仍完整返回；候选未被杀。
  4. 显式回滚：旧进程忽略 SIGTERM 使 stop 超时（`old_stopped=false` + warning），随后 `/rollback` 成功切回旧槽并停掉新槽、旧记忆可读、证据 `kind=rollback`。
  5. 真实内核二进制：old `v1-old`（active）与 new `v2-new`（standby）共享同一临时 SQLite profile/lease，经真实 gateway 维护窗口 takeover 后 switch；实测 `duration_ms=121`、`drain_ms=12`、`old_stopped=true`；候选自动晋升 writer（`standby_promoted`/lease true/read_write），旧哨兵记忆经网关可读，切换后新写经网关落库且可检索，旧进程退出、新进程保持运行，状态 `phase=switched`、`active_slot=green`。
- 说明：测试子进程显式解除宿主 CI/agent shell 继承的被阻塞 SIGTERM/SIGUSR2 掩码后启动，确保信号路径可真实执行；这是测试启动夹具处理，不改变生产进程行为。

### 10.6 边界与未测项

- B3 交付时未在 0.88 FreeBSD 真机运行真实二进制；T-1271 后续已在 0.88 隔离环境使用真实 PostgreSQL Family 克隆库、真实内核二进制与网关完成验收，见 `docs/plans/lightmem-bluegreen-results.md`。实测 handoff 窗口出现写请求 `503 E_READ_ONLY`（46 次），当时严格零停机为 **NO-GO**；未验证复制延迟/连接池隔离/实际 schema 迁移元数据（compat 当前为纯 Go 契约与测试夹具）。T-1295 增加网关写门控修复该窗口，T-1296 在 0.88 隔离真机复验为 **GO（仅限常规 switch/rollback 范围）**，见 §11。
- Solo/SQLite 同机文件库受 SQLite 单写锁约束，不承诺严格零中断；首次接管固定为维护窗口；网关/MCP 自身二进制升级不纳入零中断承诺。
- drain 超时回滚后旧 active 处于只读（writer lease 已释放），网关不自动杀进程也不自动重新授予写权，需外部重启/后续机制恢复写；`/rollback` 不自动重启已被停止的旧进程（upgrade 适配器负责启动目标）。
- 排空保证按 HTTP 连接级在途请求跟踪，不覆盖上游自有异步后台任务（quiesce 时后台任务由内核自身停止/等待）。

---

## 11. B5：handoff 写门控修复与 0.88 真机复验（T-1295 / T-1296 / T-1297，2026-12-25）

### 11.1 T-1295 修复（合入提交 `db0231c`）

- 网关新增写门控：切换/回滚时旧槽在 quiesce 之前先 `CloseWriteGate`，handoff 窗口内到达的**所有写请求**（按方法和路径保守分类，不检查幂等键，包括无幂等键写）在网关有界挂起（`--write-max-queued` 默认 1024，`--write-hold-timeout` 默认 30s）；挂起期间不读取或缓冲 body、不访问上游、不自动重放。`OpenWriteGate` 后每个挂起请求只向当时 active 槽派发一次。队列满返回 `503 E_WRITE_HANDOFF_QUEUE_FULL`，挂起超时返回 `504 E_WRITE_HANDOFF_TIMEOUT`（两者均未发送上游）；客户端取消只移出队列、不派发。`readOnlyPOSTPaths` 镜像内核白名单，读与只读 POST 不受门控影响。
- 在途写：旧槽仍有在途写时不提前 quiesce，等旧写完成后才交接单写者所有权；排空超时则在 quiesce 前中止并返回 `504 E_WRITE_DRAIN_TIMEOUT`（不切流、旧槽保持 `read_write/active/lease`）。若旧写者已经 quiesce 后 post-handoff 校验或路由切换失败，或回滚交接失败返回 `503 E_ROLLBACK_HANDOFF_FAILED`，网关会重新开门并记录 writer recovery 警告，但旧槽可能已只读且不会自动恢复其写所有权；随后写请求可能由上游返回 `503 E_READ_ONLY`，属于需人工恢复的故障路径，不属于常规零 5xx 承诺。
- 证据字段：`last_switch.write_drain_ms`、`write_held_peak`；测试：`kernel/cmd/lightmem-gateway/internal/proxy/write_gate_test.go`、`internal/control/handoff_writes_test.go`、`tests/test_lightmem_hot_upgrade_handoff.py`（本地重复运行全过）、`tests/test_lightmem_hot_upgrade.py`。

### 11.2 T-1296 在 0.88 隔离真机复验结论：GO（限定范围）

- 环境/被测二进制：0.88 `fb98`（FreeBSD 15.1-RELEASE-p1，Go 1.25.14，Python 3.12.13）；旧槽 `v1-old-d117177`（`d117177`，sha256 `8f84ddf1…`，复用 T-1271 构建且 sha 一致）、新槽 `v2-new-db0231c`（`db0231c`，sha256 `0e2767b9…`）、网关 `db0231c`（sha256 `46cc3972…`）；隔离 scratch PG 克隆库 `lm_t1295_20261225082449_ad33`（dump 186,067 bytes，恢复 500 行，结束 `dropped=true`）+ loopback 端口；未触碰生产 `18443/18444`、`lims_dsh` 与生产配置。
- 命令/证据：`python3.12 /tmp/t1295/accept.py` 返回 0、`ACCEPTANCE_OK`，`run_tag=t1296-20261225082455-7e4d78`；证据 `0.88:/var/tmp/lightmem-bluegreen-t1295/evidence.json`（0600），报告 `docs/plans/lightmem-bluegreen-results.md` §10。
- 原始指标：主流量 829 请求（`200`=497 读、`201`=332 写、5xx=0、断连=0、意外状态码=0、重试 0；p50 11.94 / p95 159.12 / p99 554.35ms）；回滚窗口混合流量 367 请求（`200`=221、`201`=146、5xx=0、断连=0；p50 12.02 / p95 134.5 / p99 349.9ms）。
- 过渡：switch#1 1571.2ms、rollback#1 1477.3ms、switch#2 1122.2ms、rollback#2 996.9ms，全部 200、`traffic_changed=true`、`old_stopped=true`、`warnings=[]`；`write_held_peak=6`、`write_drain_ms` 642/56/32/52。
- 慢请求/单写者/数据：跨 switch#1 的 recall 200（34,693 bytes，含 sentinel）；慢写由旧版本完成 201（`blue_not_quiesced_while_slow_write_pending=true`）；四次过渡 134 次写者采样 0 违反；`duplicate_memory_ids=0`、`duplicate_idempotency_keys=0`；幂等重放 `idempotent_noop`；SQL 精确一致（332+146 写、run_tag 485、`final_memories=985`）；回滚后旧程序唯一可写（lease pid 56757）并可读新版本写入。
- 失败边界：错版本 409 `E_PRECHECK_FAILED`（仍 blue 可写）；在途写 + `handoff_timeout_ms=800` → 504 `E_WRITE_DRAIN_TIMEOUT`（未 quiesce、仍 blue 可写）；回滚目标缺失 409 `E_ROLLBACK_TARGET_UNHEALTHY`（仍 green 可写）。
- 生产未改：前后基线逐字段一致，`production_untouched=true`。
- **适用边界**：GO 仅覆盖经网关的 kernel 二进制常规 switch/rollback；首次接管仍是维护窗口；网关/MCP 自身二进制升级、schema 迁移、Solo SQLite 严格零中断、多活/跨机负载均衡、长时 soak 未验证或不在承诺内；回滚要求旧二进制 standby 就绪、不恢复数据库/归档、不做 schema 降级；证据绑定本次 scratch 库与二进制 sha，重建/升级后需重跑。

### 11.3 T-1297 文档与守卫同步

- 本文件、`docs/upgrade.md` §11 与顶部状态、`README.md`、`GETTING_STARTED.md`、`manuals/linux-setup.md`、`integrations/lims-088-rc.d/README.md` 统一为：“可选实现已合入（含 T-1295 写门控修复）+ T-1271 历史 NO-GO（46 次 `503 E_READ_ONLY`）+ T-1296 隔离真机复验 GO（限定范围）+ 0.88 生产未启用”。
- 守卫：`tests/test_lightmem_upgrade_docs.py`、`tests/test_lightmem_bluegreen_acceptance.py` 断言新状态与 T-1296 结果一致，同时保留 T-1271 原始 NO-GO 数字与历史 fixture；`tests/test_lightmem_bluegreen_handoff_acceptance.py` 校验 0.88 新证据（缺证据/权限 skip）。
- 本卡不是真机验收卡：结论只引用 T-1296 证据，不放宽生产门禁；0.88 生产启用仍需另行审批、维护窗口与演练（生产当前 `99f3c6b` 需先用第一层升级到支持 `-writer-role`/SIGUSR2 的构建）。
