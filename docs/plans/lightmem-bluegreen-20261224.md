# lightmem 蓝绿热替换设计与契约（第二层，2026-12-24）

> 对应系列：`lightmem-safe-upgrade`（Hive 计划：`hive/docs/plans/lightmem-safe-upgrade-20261224.md`）
> 状态：**B1 骨架已实现，未启用、未接管、未切流**。0.88 生产服务与默认直连部署未做任何修改。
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

## 6. 上生产前硬门槛（B2/B3 必须完成，B1 尚未实现）

以下约束不因为本卡完成而视为已满足；B1 只记录契约与检查位：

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

- 未在 0.88 FreeBSD 真机运行；未验证真实 PostgreSQL Family 双实例与真实内核替换（B2/B3/后续验收卡）。
- 未实现流量切换、首次接管、候选只读模式、单写者后台所有权强制、PG 数据兼容门槛实现（B2/B3）。
- 网关/MCP 自身二进制升级不在零中断承诺内。
- 当前仅在 macOS Go 1.25 环境真实跑通上述 Go 测试；FreeBSD 构建与运行由后续卡/真机验收补齐。