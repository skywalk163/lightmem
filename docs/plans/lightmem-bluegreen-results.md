# lightmem 蓝绿热替换第二层（T-1268～T-1271）0.88 真机验收结果

- 日期：2026-12-24
- 验收主机：`0.88`（`192.168.0.88`，`fb98`，FreeBSD `15.1-RELEASE-p1` amd64，Go `1.25.14 freebsd/amd64`，Python `3.12.13`）
- 验收范围：`lightmem-safe-upgrade` 第二层 B1～B4（T-1268 网关/控制面、T-1269 单写者与 PG 兼容、T-1270 蓝绿切流/排空/回滚、本卡 T-1271 真机验收与文档）
- 最终结论：**NO-GO（未达到第二层严格“常规切换无 5xx”承诺）**。蓝绿接管、切流、排空、慢请求、单写者、权限隔离、PG 数据兼容与回滚功能链路在隔离真机环境可运行；但持续混合读写期间实测到 **46 次 `503 E_READ_ONLY`**（真实 5xx，写请求在 handoff 窗口被旧槽安全拒绝，客户端按幂等键重试后全部成功）。按计划 §3.3 与 T-1271 卡面要求，如实判 **NO-GO**，**不宣称 0.88 已支持生产热替换，也不宣称第二层已通过生产发布门禁**。
- 生产影响：**未切生产入口、未重启生产服务、未修改 `lims_dsh`**；所有验收流量走隔离 scratch PostgreSQL 库与 loopback 测试端口。验收前后生产 PID/版本/数据一致（`production_untouched=true`）。

## 1. 0.88 生产基线（只读核对）

| 项目 | 验收前（2026-12-24T18:44:42+0800） | 验收后（2026-12-24T18:44:57+0800） |
| --- | --- | --- |
| 主机 / OS | `fb98` / FreeBSD `15.1-RELEASE-p1` amd64 | 一致 |
| 生产内核 | `/usr/local/lightmem/lightmem-kernel`，PID `16254`，监听 `:18443` | PID `16254`，`:18443`，未变 |
| 生产内核 `/healthz.version` | `99f3c6b77b2a861b34e22c28305e49a3642998c3` | 一致 |
| 生产 MCP | PID `13345`，监听 `:18444`，健康 `version=0.2.0` | PID `13345`，`:18444`，一致 |
| 生产健康/就绪 | `/healthz` 200、`/livez` 200、`/readyz` 200 | 一致 |
| profile | `/usr/local/lightmem/profiles/lims-family.profile.yaml`（`family` / `pgvector` / `hash`） | 一致 |
| 数据库 | PG `10.0.10.10:5432/lims_dsh`（app 用户 `lightmem_app`） | 一致，未修改 |
| 鉴权矩阵 | `/search` 无 token 401、错 token 401、有效 token 200（返回 10 条） | 一致 |
| token 文件 | `/usr/local/lightmem/agent-tokens.json`，13 条（不读取/不打印具体值） | 一致 |
| 记忆总量 | `memories` 500 行 | 一致 |
| 记忆类型分布（tenant `dshteam`） | `event=120, fact=223, goal=7, preference=4, procedure=88` | 一致 |
| fact 长度统计 | `min=0, max=1855, avg=422.498` | 一致 |
| VERSION 文件 | kernel `source_commit=e51dda81148625b667aec66cd68c16fff20bca7c`；MCP `source_commit=82d31e02833f3cc6f09d8fb31212ade84b6e6262` | 未变 |

> 生产 `99f3c6b...` 是验收前的第一层升级版本，**不包含** `-writer-role` / `-writer-lease-file` / SIGUSR2 蓝绿交接能力；因此本次隔离验收的旧槽基线使用 B2 提交 `d117177`（支持单写者 lease 与 SIGUSR2），新槽使用 B3 提交 `8676bdd`。生产未来若启用第二层，需先经批准维护窗口升级到具备 writer-role/SIGUSR2 的版本，不能直接把当前 99f3c6b 当蓝槽使用。

## 2. 验收环境、方法与边界

- **真机**：在 `192.168.0.88` 真机上用真实 FreeBSD 15.1 / Go 1.25.14 从源码构建旧/新内核与网关；未使用模拟内核或跨平台替身。
- **真数据后端**：对生产 `lims_dsh` 做只读 `pg_dump -Fc`，恢复到临时 scratch 库 `lm_t1271_20261224184443_7bdb`；两个内核槽共用该 scratch 库，验收结束 `dropdb` 成功（`dropped=true`）。生产库只读，无写入、无 DDL、无 schema 迁移。
- **隔离入口**：网关稳定入口、控制面、blue/green 内核全部绑定 `127.0.0.1` 临时端口；未占用/未切换生产 `18443/18444`，未修改 rc.d/rc.conf，未重启生产服务。
- **未获授权**：本卡不自动切生产入口/重启现有服务；因此本次是“真实 0.88 主机 + 真实 PG 克隆 + 真实二进制 + 真实网关”的受控隔离验收，不是生产入口切换演练。
- **旧/新版本**：旧内核 `d117177`（版本注入 `v1-old-d117177`），新内核 `8676bdd`（版本注入 `v2-new-8676bdd`），网关 `8676bdd`。
- **验收脚本**：`0.88:/tmp/t1271/accept.py`（源副本在本地 `/tmp/t1271-upload/accept.py`，非仓库交付物）；最终命令 `python3.12 /tmp/t1271/accept.py`，返回码 `0`，stdout 输出 `ACCEPTANCE_OK`。完整证据在 `0.88:/var/tmp/lightmem-bluegreen-t1271/evidence.json`（`0600 workbuddy`），本地副本 `/tmp/t1271-evidence.json`；验收前清理的临时 `failure.json` 不参与本报告。
- **证据边界**：验收脚本只读取生产 token/数据库凭据用于只读基线与 scratch 克隆；报告、日志与证据均不记录 token/口令/记忆正文。

## 3. 构建产物与命令

在 0.88 上用 `git archive` 隔离导出 `d117177`（old）与 `8676bdd`（new），使用锁定工具链与离线 module cache 构建（约 157.7s）：

```sh
# 示例（在 0.88 隔离源码目录执行；GOPROXY=off 避免联网拉依赖）
cd /tmp/t1271/src-old/kernel
GOMODCACHE=/home/workbuddy/go/pkg/mod GOCACHE=/tmp/t1271/gocache \
GOTMPDIR=/tmp/t1271/tmp GOPROXY=off \
go build -trimpath -ldflags "-X github.com/lightmem/kernel.BuildVersion=v1-old-d117177" \
  -o /tmp/t1271/bin/lightmem-kernel-old ./cmd/lightmem-kernel

cd /tmp/t1271/src-new/kernel
GOMODCACHE=/home/workbuddy/go/pkg/mod GOCACHE=/tmp/t1271/gocache \
GOTMPDIR=/tmp/t1271/tmp GOPROXY=off \
go build -trimpath -ldflags "-X github.com/lightmem/kernel.BuildVersion=v2-new-8676bdd" \
  -o /tmp/t1271/bin/lightmem-kernel-new ./cmd/lightmem-kernel

GOMODCACHE=/home/workbuddy/go/pkg/mod GOCACHE=/tmp/t1271/gocache \
GOTMPDIR=/tmp/t1271/tmp GOPROXY=off \
go build -trimpath -o /tmp/t1271/bin/lightmem-gateway ./cmd/lightmem-gateway
```

| 二进制 | commit | 注入版本 | sha256 | 大小（bytes） |
| --- | --- | --- | --- | --- |
| `lightmem-kernel-old` | `d1171773277fd508fe5ab1012feb6f7ea6fc1914` | `v1-old-d117177` | `8f84ddf171c76ab9e59edcf1b501a0e65090b3ebdef958a3838a9cee52829124` | 31,951,826 |
| `lightmem-kernel-new` | `8676bdd` | `v2-new-8676bdd` | `99c749b65e6c57c1b2b1a3b48fb3c464fdd69426cb31944dac871faf8c700ff8` | 31,951,826 |
| `lightmem-gateway` | `8676bdd` | — | `9ed5487234f08883300acf66b634e987685c497e2787e8a15559fa7fcdcf893f` | 10,197,161 |

## 4. Scratch PostgreSQL 克隆与恢复演练

| 项目 | 实测 |
| --- | --- |
| 源库 | `lims_dsh`（仅 `pg_dump -Fc` 只读导出） |
| scratch 库 | `lm_t1271_20261224184443_7bdb` |
| dump 大小 / sha256 | 186,067 bytes / `fcc72562899376344834e1e3953eaa929c5f30c8a6fe3e76a63d4ab9d64aaefd` |
| dump / restore 耗时 | 0.59s / 1.29s |
| 恢复行数 / 表权限 | 500 行；`lightmem_app` 对 `memories` 具备 SELECT/INSERT/UPDATE/DELETE（`t`） |
| 初始 kinds（含历史 `lesson`） | `|10, event|120, fact|223, goal|7, lesson|12, preference|4, procedure|88` |
| 验收结束行数 | 685（500 旧数据 + 本次隔离验收新增/哨兵数据），预期 685 精确一致 |
| 清理 | `dropdb` 成功，`dropped=true`；所有临时 scratch 库均已清理 |

## 5. 真机功能路径实测

### 5.1 首次接管与切前状态

- **未接管稳定入口**：`GET /search` 返回 `503 gateway_not_taken_over`；未接管时不接触任何 upstream。
- **控制面无 token**：`GET /control/v1/status` 返回 `401`。
- **首次接管**：`POST /control/v1/takeover`（slot `blue`，expected `v1-old-d117177`，`confirm_maintenance_window=true`）返回 `200`，耗时 `31.4ms`；响应明确 `zero_downtime_claim=false`，首次接管是**一次性维护窗口**，不是零停机安装。
- **切前 health**：blue `v1-old-d117177` 为 `write_mode=read_write / background_tasks=enabled / writer_role=active / writer_lease_held=true`；green `v2-new-8676bdd` 为 `read_only / disabled / standby_read_only / false`。两槽 `data_identity` 均为 `pgvector:67cc78445f426180`，一致。
- **旧数据与权限隔离**：已有记忆（`existing_memory_id_sha8=1a5c3c26`）在 blue 可读；私有哨兵对 owner 可见、同租户其他用户不可见、跨租户不可见均通过；owner 不匹配写入可写槽返回 `403`（`owner_mismatch_status=403`）。
- **慢请求自检**：切前用同一 `POST /tools/memory/recall` 半截 body 请求验证，返回 `200`、`3956` 字节、包含 sentinel、耗时 `349.6ms`，证明验收脚本的慢请求方式有效。

### 5.2 真实切换、排空与慢请求

- **切换**：`POST /control/v1/switch`（green，expected `v2-new-8676bdd`，drain/handoff 9000ms）返回 `200`；`switched=true, traffic_changed=true, old_stopped=true, warnings=[]`。
- **耗时**：网关侧切换总耗时 `1237.8ms`；`last_switch.duration_ms=864`，其中 `drain_ms=557`，`drain_inflight=2`。
- **交接观测**：`handoff_quiesce_seen=true`（blue 进入只读后释放 lease，green 晋升）；blue 进程退出 `true`，green 存活 `true`。
- **切后 green health**：`version=v2-new-8676bdd`，`write_mode=read_write`，`background_tasks=enabled`，`writer_role=standby_promoted`，`writer_lease_held=true`，`data_identity=pgvector:67cc78445f426180`；lease 文件 JSON 中 `pid` 与 green 进程一致（`lease_file_pid_matches_green=true`）。
- **慢请求跨切换**：`POST /tools/memory/recall` 发送一半 body 后保持、跨真实切换，再补齐 body：
  - 切换前该请求处于进行中（`pre_switch_peek=pending`，`still_pending_before_switch=true`，`pre_switch_inflight_blue=5`）；
  - handoff 观测到只读的时间相对切换开始 `82.5ms`，body 补齐时间相对切换开始 `332.6ms`；
  - 补齐后 `63.9ms` 完整返回：`status=200`，`body_bytes=33217`，`body_contains_sentinel=true`，总耗时 `1561.0ms`。
- **空闲 keep-alive 连接**：切换后同一 keep-alive 连接 `GET` 返回 `200`（`idle_keepalive_post_status=200`）。

### 5.3 持续混合读写流量（含 keep-alive 与 503 重试）

6 个 worker 以 keep-alive 连接持续发送 `/search`（小/大查询）与 `/tools/memory/save`（幂等键），覆盖切换全过程，持续 `3356.3ms`：

| 指标 | 实测 |
| --- | --- |
| 逻辑请求总数 / 成功 / 失败 | 914 / 914 / 0 |
| 原始状态码 | `200`=731（全部读）、`201`=183（写成功）、`503`=46（全部 `E_READ_ONLY` 写拒绝） |
| 写尝试总数 | 229（183 成功 + 46 安全拒绝）；46 次均按幂等键重试后成功 |
| 连接错误 / 断流 | 0 |
| 整体延迟 | p50 `9.63ms`，p95 `30.39ms`，p99 `188.2ms`，max `696.92ms`，avg `17.38ms` |
| 读延迟（731 次，全部 200） | p50 `9.47ms`，p95 `15.6ms`，p99 `120.88ms`，max `517.54ms`，avg `13.75ms` |
| 写延迟（183 次逻辑成功） | p50 `16.27ms`，p95 `134.47ms`，p99 `198.23ms`，max `696.92ms`，avg `31.86ms` |

### 5.4 单写者与后台任务证据

- 切换期间对 blue/green 两个 `/healthz` 各采样 31 次；**候选槽（green）先采、旧槽（blue）后采**，避免顺序探测在切换瞬间产生“假双写”假象（若此顺序仍出现双 true，则旧槽在候选已晋升后仍声称写者，属于真实重叠）。
- `both_lease_true=0`、`both_bg_enabled=0`、`both_write_mode_rw=0`。
- 观测到的状态转移：
  1. blue `read_write / active / bg enabled / lease true` + green `read_only / standby_read_only / bg disabled / lease false`；
  2. blue `read_only / active / bg disabled / lease false` + green `read_write / standby_promoted / bg enabled / lease true`。
- 采样错误列表含 1 次 `ConnectionRefusedError`：发生在 old blue 进程按预期退出后、采样线程尚未停止的末端探测，不是双写者违规；三项 `both_*` 仍为 0。实际单写者边界由 lease 文件原子创建/释放与上述转移共同证明。

### 5.5 切后检查

- 哨兵与既有记忆经网关均可读（`sentinel_readable_via_gateway=true`、`existing_memory_readable_via_gateway=true`）。
- 负载写入 `201` 共 183 次；SQL 统计 scratch 库中本次前缀写入恰为 `183` 行（`new_writes_persisted_sql=183`），经网关随机回读成功。
- 鉴权：无 token `/search` 仍为 `401`；green `/livez`、`/readyz` 均 `200`。
- green 写者状态为 `standby_promoted / read_write / bg enabled / lease true`，版本与数据身份符合预期。

### 5.6 回滚到旧程序

- 将旧内核 `v1-old-d117177` 以 `-writer-role standby` 重新拉起在 blue 端口，等待进入 `read_only / standby_read_only / lease false` 后调用 `POST /control/v1/rollback`。
- 回滚响应 `200`：`rolled_back=true, traffic_changed=true, target_slot=blue, old_stopped=true, warnings=[]`；耗时 `770.0ms`；green 进程退出 `true`。
- 旧程序自动晋升：`version=v1-old-d117177`、`writer_role=standby_promoted`、`write_mode=read_write`、`background_tasks=enabled`、`writer_lease_held=true`，`data_identity=pgvector:67cc78445f426180` 一致；state `phase=rolled_back, active_slot=blue`。
- 数据兼容：回滚后旧哨兵可读；旧程序可读到新程序写入的数据；旧程序经网关写入返回 `201` 且可回读。
- 回滚期间只读流量：`358` 次逻辑请求全部 `200`，`0` 个 5xx、`0` 连接错误；p50 `9.66ms`、p95 `11.86ms`、p99 `13.97ms`、max `75.26ms`。

## 6. 未达标项与根因（判定 NO-GO 的依据）

### 6.1 原始 5xx 观测

持续混合读写期间共观测到 **46 次 `503 E_READ_ONLY`**（写尝试 229 次中的 46 次；每次客户端均按幂等键重试成功，最终 183 个逻辑写全部持久化）。响应体来自旧槽的只读门禁：`candidate slot is read-only; database writes and background tasks are disabled`（`code=E_READ_ONLY`）。

这些 503 是**真实的 5xx 响应**，不是客户端异常、不是超时、不是解析错误，也不是排空失败；读数请求全程 0 个 5xx，慢请求完整返回 200，连接错误为 0。按计划 §3.3 与 T-1271 卡面“常规切换期间客户端无 5xx/断流/错误路由；若出现失败如实记录并判定未达标，不能调阈值美化”，本次 `strict_zero_5xx_observed=false`，验收脚本按严格条件输出 `go_no_go=NO-GO`。

### 6.2 根因定位

网关 B3 的切换顺序是：`Quiesce(old)`（旧槽 SIGUSR2 立即进入 read-only 并释放 lease）→ 等待 handoff/晋升验证 → `SetActive(green)` 切 router → `DrainSlot(old)` → 停旧进程。旧槽从收到 SIGUSR2 起就对新写请求返回 503，而 router 尚未切换，因此 **handoff 窗口内到达的写请求会收到 `503 E_READ_ONLY`**。网关当前不暂停/缓冲写请求跨越该窗口，只在切流后做在途排空；读请求和只读 POST 白名单路径不受影响。

该行为是 B2/B3 的既有“安全拒绝、由客户端幂等重试”设计，但**不满足第二层“常规切换零 5xx”承诺**。T-1271 文件域仅允许文档与测试，不允许修改第二层实现；本次不越界改代码，记录为后续实现卡事项：

- 建议后续实现卡考虑：在 handoff 窗口对写请求做有界排队/内部重试（必须保持幂等，不能重放非幂等写）、或由网关协调“先暂停新写入/切流后再 quiesce 旧槽”的顺序（需保证单写者与在途排空），或另行批准将写请求 `503 E_READ_ONLY` 明确写入承诺边界（但这是放宽承诺，必须由计划/主控批准，不能由验收卡自行改阈值）。
- 修复后必须复用/扩展本验收（真实 0.88 + 真实 PG + 真实二进制/网关），要求写流量 0 个 5xx 且慢请求/回滚/单写者等全部通过，才能重新判定 GO。

### 6.3 验收脚本迭代（非实现修改，如实登记）

验收过程中修正了验收脚本自身的以下问题，最终证据以最后一次运行（`2026-12-24T18:44:42+0800`，`ACCEPTANCE_OK`，`go_no_go=NO-GO`）为准：

1. 慢请求的 `MSG_PEEK` 在 `BlockingIOError` 分支未恢复阻塞模式，导致 `http.client` 在非阻塞 fd 上误报断连；已改为 `finally` 恢复阻塞模式并增加 slow-request 自检与完整响应体校验。
2. lease 文件为 JSON（含 `pid` 字段），不能直接按裸 PID 文本比较；已改为解析 JSON 后比较。
3. 单写者双探测按 blue→green 顺序在同一瞬间跨状态转移会误报“双写”；已改为候选槽先采、旧槽后采，仍保持 `both_*` 严格为 0 的断言。
4. 回滚重启 blue 会覆盖同名日志；已为后续启动使用独立日志名以保留证据。

这些修正只影响验收取证正确性，未修改 B2/B3 实现；最终运行的 `503 E_READ_ONLY=46` 与 `NO-GO` 是真实观测，不因脚本修正而消失。

## 7. 未测项、边界与限制

- **生产入口未切**：无生产切流授权，生产 `18443/18444` 未重启、`lims_dsh` 未修改；本次未验证生产端口上的蓝绿切换/回滚。
- **旧版本边界**：本次旧槽基线为 B2 `d117177`，不是生产当前的 `99f3c6b`（后者不支持 writer-role/SIGUSR2，不能直接做蓝槽）；在启用第二层前需先通过第一层维护窗口升级到支持 writer-role/SIGUSR2 的构建。
- **首次接管是维护窗口**：未接管入口固定 503 `gateway_not_taken_over`；首次 `takeover` 是一次性受控切换，不是零停机安装。
- **严格零 5xx 未达标**：handoff 窗口写请求 `503 E_READ_ONLY`（本次 46 次）；读路径 0 个 5xx，慢请求 200、无断连；所有逻辑写最终成功且 SQL 行数精确一致。
- **不覆盖范围**：Solo SQLite 不在严格零中断承诺范围；网关/MCP 自身二进制升级、schema 迁移、跨大版本不可逆数据迁移、多活/多实例集群、跨机负载均衡均未验证或明确不在范围。
- **故障注入边界**：本次真机验收未对“坏候选/未就绪候选/网络抖动/磁盘写满/DB 故障”做专项注入（相关单元/隔离测试由 T-1268～T-1270 覆盖）；真机仅覆盖正常切换、慢请求、持续流量、单写者观测、权限隔离与回滚。
- **回滚边界**：回滚只适用于旧二进制已在目标槽以 standby 启动且 health 通过的情况；回滚不恢复数据库/归档、不做 schema 降级；本次回滚只读流量 358 次 0 个 5xx。
- **测试时长/负载规模**：持续负载约 3.36s、6 worker、914 逻辑请求；未做长时间 soak/高并发压测。
- **证据有效期**：证据绑定 0.88 本次 scratch 库与二进制 sha；重建/升级后需重跑验收，不能只引用旧报告。

## 8. GO / NO-GO

- **第二层（蓝绿热替换）：NO-GO。** 功能链路（首次接管、真实切流、慢请求完成、在途排空、旧实例退出、单写者互斥、权限隔离、PG 旧数据兼容、新写持久化、回退旧程序读写兼容）在隔离真机环境实测可用；但持续混合读写期间出现 **46 次 `503 E_READ_ONLY`**，违反“常规切换期间客户端无 5xx”的硬门槛。根据计划与卡面要求，必须判未达标，不得通过调整阈值或把 503 当成功来美化。
- **第一层（一键安全重启升级）**：维持 `docs/plans/lightmem-safe-upgrade-results.md` 的“有条件 GO”结论，与本卡互不替代。
- **交付状态与后续**：Hive 系列 `lightmem-safe-upgrade` 的 T-1261～T-1271 以及修复卡 T-1276～T-1278 均已完成并合入；完成卡不等于第二层达到严格零停机。handoff 写请求 `503 E_READ_ONLY` 的修复不在 T-1271 文件域，需另立实现卡修复后重新在 0.88 验收；在取得 GO 前不改变这里的 NO-GO 结论。
- **生产发布门禁**：第二层当前**不得启用**于 0.88 生产入口；不得声称 0.88 已支持生产热更新或零停机蓝绿。需主控另行开实现卡修复 handoff 写请求 5xx 后，重新完成真机验收并取得 GO，才可讨论生产切换。

## 9. 可复核证据

- 0.88 最终证据：`/var/tmp/lightmem-bluegreen-t1271/evidence.json`（`0600 workbuddy`，18,163 字节；`go_no_go=NO-GO`，`strict_zero_5xx_observed=false`）；本地副本 `/tmp/t1271-evidence.json`。
- 最终运行标识：`run_tag=bga-20261224184447-098f66`（`generated_at=2026-12-24T18:44:42+0800`）。
- 验收脚本：`0.88:/tmp/t1271/accept.py`；本地源 `/tmp/t1271-upload/accept.py`；最终运行命令 `python3.12 /tmp/t1271/accept.py`，返回码 `0`，输出 `ACCEPTANCE_OK`。
- 构建产物：`0.88:/tmp/t1271/bin/{lightmem-kernel-old,lightmem-kernel-new,lightmem-gateway}`（sha256 见 §3）；隔离源码 `/tmp/t1271/src-{old,new}`。
- 临时 scratch 库：`lm_t1271_20261224184443_7bdb` 已删除（`dropped=true`）；验收期间其他临时 scratch 库也已清理。
- 可重复校验入口：`tests/test_lightmem_bluegreen_acceptance.py`（文档/fixture 守卫任何环境可跑；0.88 真机证据断言在缺真机/证据/权限时明确 `pytest.skip`，不伪 PASS）。
- 本卡测试实测：本地 Mac 无 0.88 环境运行 `python -m pytest -q tests/test_lightmem_bluegreen_acceptance.py` 为 **5 passed, 1 skipped**（仅真机证据用例按约定 skip）；同步到 0.88 `/tmp/t1271/repo-test` 后运行 `python3.12 -m pytest -q -p no:cacheprovider tests/test_lightmem_bluegreen_acceptance.py` 为 **6 passed in 0.42s**（含 0600 证据读取、完整不变量与 fixture 逐项比对）。

---

## 10. 修复后真机复验（T-1295 → T-1296；2026-12-25）

> 本章节为 T-1295 修复 handoff 窗口写请求 5xx 之后，按 T-1296 卡面在 0.88 真机上重新执行的隔离验收记录。**§1～§9 为 T-1271 原始验收事实与历史 NO-GO 结论，原文保留、未改写**；本章节只追加修复后的复验证据。历史 NO-GO 的根因（handoff 窗口 46 次 `503 E_READ_ONLY`）与修复后的复验结果同时成立，互不替代。

- **复验日期**：2026-12-25（`generated_at=2026-12-25T08:24:55+0800`）
- **被测修复**：T-1295，合入提交 `db0231c4fe46702fb8b036030847f805011807b8`（网关写门控 `CloseWriteGate/OpenWriteGate`、handoff 期间写请求有界排队与放行、`--write-hold-timeout`、`--write-max-queued`、排空超时失败码 `504 E_WRITE_DRAIN_TIMEOUT` 等；T-1296 本卡未改实现，仅做真机复验与守卫）
- **复验范围**：0.88 真机 + 真实 FreeBSD 15.1 / Go 1.25.14 构建的真实二进制 + 真实网关 + 生产 `lims_dsh` 只读 `pg_dump -Fc` 克隆到隔离 scratch 库 + loopback 测试端口；未切生产 `18443/18444`、未改 `lims_dsh`、未改生产配置。
- **复验结论**：**GO（仅限本次修复后真机复验范围，适用边界见 §10.7）**。严格原始指标：混合读写流量与回滚流量 **0 个 5xx、0 次断连、0 逻辑失败、0 意外状态码、0 幂等重复、0 单写者违反**；两次真实 `switch` 与两次 `rollback`（含持续混合读写覆盖回滚窗口）全部 200；慢请求跨切换完整 200/201。T-1271 记录的 46 次 `503 E_READ_ONLY` 是修复前的历史事实，保留在 §6 与 §8，不改写为通过。

### 10.1 环境、被测二进制与命令

| 项目 | 实测 |
| --- | --- |
| 主机 | `fb98`（`192.168.0.88`），`FreeBSD 15.1-RELEASE-p1` amd64，Go `1.25.14 freebsd/amd64`，Python `3.12.13` |
| run_tag | `t1296-20261225082455-7e4d78` |
| 旧内核 `lightmem-kernel-old` | commit `d1171773277fd508fe5ab1012feb6f7ea6fc1914`，版本注入 `v1-old-d117177`，sha256 `8f84ddf171c76ab9e59edcf1b501a0e65090b3ebdef958a3838a9cee52829124`，31,951,826 bytes（复用 T-1271 构建，sha256 与 §3 一致） |
| 新内核 `lightmem-kernel-new` | commit `db0231c4fe46702fb8b036030847f805011807b8`，版本注入 `v2-new-db0231c`，sha256 `0e2767b928c0729f0f51fb14c5874b0852d11651521f81d25147c34ab57d86a1`，31,910,384 bytes |
| 网关 `lightmem-gateway` | commit `db0231c4fe46702fb8b036030847f805011807b8`，sha256 `46cc3972189120029899a3a1e8a1fea4788d34c535bf788d0485bbb1ed9db1c0`，10,223,160 bytes |
| 构建 | 0.88 上 `GOMODCACHE=/home/workbuddy/go/pkg/mod GOCACHE=/tmp/t1271/gocache GOTMPDIR=/tmp/t1295/tmp GOPROXY=off go build -trimpath -ldflags "-X github.com/lightmem/kernel.BuildVersion=..."`（新内核约 129s，网关约 7s；离线 module cache，不联网） |
| 网关参数 | `--drain-timeout 10s --handoff-timeout 10s --stop-timeout 8s --write-hold-timeout 15s --write-max-queued 1024` |
| scratch 库 | `lm_t1295_20261225082449_ad33`；dump 186,067 bytes，sha256 `eef9f9c2760c38369782645b463b98a67b6eb32186fb48d41b48723155b8fb0a`；dump 0.42s / restore 1.44s；恢复 500 行，`lightmem_app` 表权限 `t`；结束 `dropdb` 成功 `dropped=true` |
| 验收命令 | `cd /tmp/t1295 && python3.12 /tmp/t1295/accept.py` → 返回码 `0`，stdout `ACCEPTANCE_OK` |
| 证据位置 | `0.88:/var/tmp/lightmem-bluegreen-t1295/evidence.json`（`0600 workbuddy`，42,106 bytes）；本地副本 `/tmp/t1296-evidence.json`；T-1271 证据 `/var/tmp/lightmem-bluegreen-t1271/evidence.json` 未被覆盖/修改 |
| 数据身份 | `pgvector:04c3012b6946c7e8`（蓝/绿/旧/新全程一致） |
| 资源 | 网关 RSS 19,324 KB；旧内核 RSS 31,800 KB；0.88 验收结束时 loadavg `[15.21, 14.55, 13.27]`（真机同时段存在其它任务的负载，不属于本次验收进程） |

### 10.2 功能路径：接管、权限隔离、切换/回滚状态

- **未接管入口**：`GET /search` → `503 gateway_not_taken_over`；控制面无 token `GET /control/v1/status` → `401`。
- **首次接管**：`POST /control/v1/takeover`（slot `blue`，`confirm_maintenance_window=true`）→ `200`，耗时 `74.6ms`；`zero_downtime_claim=false`（首次接管仍是一次维护窗口，见 §10.7）。
- **切前 health**：blue `v1-old-d117177` = `read_write / active / lease true / bg enabled`；green `v2-new-db0231c` = `read_only / standby_read_only / lease false / bg disabled`；两槽 `data_identity` 一致。blue 启动 `670.0ms`、green 启动 `440.2ms`；旧记忆 `existing_memory_id_sha8=1a5c3c26` 在 blue 可读（`search_status=200`）。
- **权限隔离**：owner 可见 `true`；同租户其他用户不可见 `true`；跨租户不可见 `true`；owner 不匹配写入 `403`（可写槽亦拒绝）；私有哨兵不出现在其他主体查询结果中。
- **慢请求自检**：`POST /tools/memory/recall` 半截 body 请求 → `200`、3,996 字节、含 sentinel、`363.3ms`。

| 过渡 | 结果 | 网关总耗时 | `last_switch` 明细（duration / write_drain / write_held_peak / drain / drain_inflight） | 写者采样（次数 / 双方同时持 lease、同时 bg、同时 read_write / 违反） | 切换后状态 |
| --- | --- | --- | --- | --- | --- |
| switch#1 blue→green（主负载中） | `200`，`switched=true, traffic_changed=true, old_stopped=true, warnings=[]` | 1571.2ms | 1203 / 642 / 6 / 227 / 1 | 49 / 0,0,0 / 0 | green `v2-new-db0231c` `read_write / standby_promoted / lease true / bg enabled`；lease 文件 pid 与 green 一致；blue 已退出 |
| rollback#1 green→blue（主负载中） | `200`，`rolled_back=true, traffic_changed=true, old_stopped=true, warnings=[]` | 1477.3ms | 959 / 56 / 6 / 211 / 0 | 44 / 0,0,0 / 0 | 旧程序 `v1-old-d117177` `read_write / standby_promoted / lease true / bg enabled`；lease pid 与旧程序一致；green 已退出；standby 就绪 297.4ms |
| switch#2 blue→green | `200`，`switched=true, traffic_changed=true, old_stopped=true, warnings=[]` | 1122.2ms | 629 / 32 / 6 / 63 / 0 | 26 / 0,0,0 / 0 | green `read_write / standby_promoted / lease true`；lease pid 与 green 一致；blue 已退出；standby 就绪 421.4ms |
| rollback#2（最终显式回滚，持续混合读写覆盖） | `200`，`rolled_back=true, traffic_changed=true, old_stopped=true, warnings=[]` | 996.9ms | 765 / 52 / 6 / 53 / 0 | 15 / 0,0,0 / 0 | blue 旧程序唯一写者：`read_write / standby_promoted / lease true / bg enabled`，`lease_file_pid == old_pid == 56757`；green 已退出；standby 就绪 197.2ms |

- 四次过渡的写者采样共 134 次，`violations=0`、`both_lease_true=0`、`both_bg_enabled=0`、`both_write_mode_rw=0`；每次采样各含 1 次 `ConnectionRefusedError(61)`，均发生在旧进程按预期退出后的末端探测，不构成双写者违规。
- `idle_keepalive_status_after_all_switches=200`（跨全部切换/回滚后的空闲 keep-alive 连接仍可用）。

### 10.3 持续混合读写流量（原始状态码，不做归一化）

主负载：6 个 keep-alive worker 混合读写（小/大查询、带幂等键写入 `save`、慢 recall、慢写 save），跨越 switch#1、rollback#1、switch#2 三次真实过渡，持续 7,200.7ms：

| 指标 | 实测 |
| --- | --- |
| 逻辑请求总数 / 成功 / 失败 | 829 / 829 / 0 |
| 原始状态码 | `200`=497（全部读）、`201`=332（写入）；**5xx 合计 0**；重试 0 |
| 意外状态码 | `{}`（无 4xx/其它/错误路由） |
| 连接错误 / 断流 | 0 |
| 整体延迟 | p50 `11.94ms`，p95 `159.12ms`，p99 `554.35ms`，max `1190.91ms`，avg `45.62ms` |
| 读延迟（497 次） | p50 `10.25ms`，p95 `16.98ms`，p99 `49.59ms`，max `447.65ms`，avg `12.74ms` |
| 写延迟（332 次 201） | p50 `44.32ms`，p95 `330.55ms`，p99 `1027.54ms`，max `1190.91ms`，avg `94.85ms` |

回滚窗口负载：rollback#2（最终显式回滚）期间 6 个 worker 持续混合读写，持续 2,841.9ms：

| 指标 | 实测 |
| --- | --- |
| 逻辑请求总数 / 成功 / 失败 | 367 / 367 / 0 |
| 原始状态码 | `200`=221（读）、`201`=146（写）；**5xx 合计 0**；重试 0 |
| 意外状态码 / 连接错误 | `{}` / 0 |
| 整体延迟 | p50 `12.02ms`，p95 `134.5ms`，p99 `349.9ms`，max `584.4ms`，avg `35.0ms` |
| 读延迟（221 次） | p50 `10.85ms`，p95 `16.72ms`，p99 `208.04ms`，max `352.83ms`，avg `16.15ms` |
| 写延迟（146 次 201） | p50 `31.0ms`，p95 `195.3ms`，p99 `491.18ms`，max `584.4ms`，avg `63.52ms` |

与 T-1271 对比：T-1271 同场景为 `200`=731 / `201`=183 / **`503`=46**（写尝试 229 次中 46 次被旧槽只读门禁拒绝）；本次修复后为 `200`=497 / `201`=332 / **5xx=0**（写尝试 332 次全部 201，无重试），回滚流量 `200`=221 / `201`=146 / 5xx=0。

### 10.4 慢请求跨切换与在途排空（旧在途由旧版本完成、新请求进新版本）

- **慢 recall 跨 switch#1**（半截 body 保持，跨真实切换后补齐）：仍处于进行中；handoff 观测到只读相对切换开始 `796.3ms`，body 补齐 `1046.4ms`，补齐后 `52.5ms` 完整返回：`status=200`、`body_bytes=34693`、`body_contains_sentinel=true`、总耗时 `2324.1ms`。
- **慢写 save 跨 switch#1**（写请求半截 body 保持）：切换等待期间线程仍存活（`thread_alive=true`），blue 仍 `read_write / active / lease true / bg enabled`，green 仍 `read_only / standby_read_only`（`blue_not_quiesced_while_slow_write_pending=true`，旧槽在有在途写时不会被提前 quiesce）→ 补齐 body 后由旧版本完成 `201`（相对切换开始 `726.0ms` 完成，收尾调用 `227.9ms`，body 含 memory_id）；写后 blue 仍 `read_write / active / lease true`，随后 handoff 正常推进。
- **幂等重放**：switch#2 后以相同幂等键重放此前已提交的写 `t1296-20261225082455-7e4d78-w-897b0cb7` → 网关 `200`、`body_status=idempotent_noop`（`noop=true`）；SQL 该幂等键恰好 `1` 行。
- **新写进新版本并持久化**：主负载 332 个成功写、回滚窗口 146 个成功写经 SQL 逐项核对精确落地（见 §10.5）；switch#2 后经网关回读样本写成功，sentinel 与既有记忆均可读。

### 10.5 数据一致性、回读与单写者

- **SQL 核对（scratch 库）**：`rows_with_run_tag=485 == expected_distinct_ids=485`；`main_load_rows=332 == main_load_success_ids=332`；`rollback_load_rows=146 == rollback_load_success_ids=146`；`duplicate_memory_ids=0`；`duplicate_idempotency_keys=0`。
- **终止行数**：`final_memories=985 == expected_final_memories=985`（恢复的 500 行 + sentinel + 主负载 332 + 回滚 146 + 6 条边界/回读附加写：`abortw`、`after-abort`、`after-precheck-fail`、`after-rb-fail`、`oldbin-write`、`sloww-851eb9`），含 sentinel。
- **单写者**：四次过渡 134 次采样 0 违反，每次过渡的 `lease` 归属在切换后由 lease 文件 pid 与对应进程核对一致（switch#1/#2 → green，rollback#1/#2 → 旧程序 56757）；后台任务 `background_tasks` 始终仅活跃槽 `enabled`。
- **回滚后数据可读可写（旧程序）**：最终 rollback#2 后 `sentinel_readable_after_rollback=true`、`existing_memory_readable_after_rollback=true`、`reads_new_binary_written_data=true`（旧程序可读新版本写入的数据）、`old_binary_write_status=201` 且 `old_binary_write_readable=true`、无 token `/search=401`；旧程序状态 `v1-old-d117177 / standby_promoted / read_write / bg enabled / lease true / lease pid 56757`。

### 10.6 失败边界、权限与安全、生产未改

- **失败边界（真机隔离范围内）**：
  - 候选版本不匹配（错误 `expected_version`）→ `409 E_PRECHECK_FAILED`，`switched=false`、`traffic_changed=false`，active/router 仍 blue，blue 仍唯一可写（写 `201`），green 保持 standby。
  - 半截 body 写在途 + 极短 `handoff_timeout_ms=800` 触发 switch → `504 E_WRITE_DRAIN_TIMEOUT`（耗时 `1030.0ms`，`write_drain_ms=800`；`state.phase=failed`，`last_switch.error` 说明在途写未在 800ms 内完成即中止），**未 quiesce**，active/router 仍 blue，blue 仍唯一可写，green 保持 standby；在途写随后完成 `201`（`52.6ms`，body 含 id），中止后新写仍 `201`。
  - 回滚目标不可用（blue 已退出时回滚）→ `409 E_ROLLBACK_TARGET_UNHEALTHY`，`rolled_back=false`，active/router 仍 green，green 继续可写（`201`）。
  - 候选未就绪/版本错/慢/lease 冲突与 handoff 失败后归属的其它分支由 T-1295 Go 单测与隔离黑盒测试覆盖（`kernel/cmd/lightmem-gateway/internal/proxy/write_gate_test.go`、`internal/control/handoff_writes_test.go`、`tests/test_lightmem_hot_upgrade_handoff.py`），本次真机未逐一重放。
- **权限/鉴权**：全程无 token `/search` → `401`；控制面无 token `401`；owner mismatch → `403`；数据身份与 profile 未变。
- **生产未改证据**：验收前后生产基线完全一致——生产内核 `version=99f3c6b77b2a861b34e22c28305e49a3642998c3`，PID `lightmem=[16254]`、`lightmem_mcp=[13345]`，端口 `18443/18444`，`lims_dsh` 500 行、kinds `event=120, fact=223, goal=7, preference=4, procedure=88`，fact 长度统计 `0|1855|422.498`，鉴权矩阵 `401/401/200/10`、token 13 条，profile 与 data_identity `pg:10.0.10.10:5432/lims_dsh`、kernel/MCP VERSION 文件均一致；`production_untouched=true`；scratch 库 `dropped=true`。

### 10.7 复验判定与适用边界

- **判定**：在上述严格门槛下，本次修复后真机复验 `go_no_go=GO`、`strict_zero_5xx_observed=true`（`verdict_inputs`：switch#1/#2、rollback#1/#2 全 `true`；主流量 5xx=0、意外状态=0、断连=0、逻辑失败=0、写成功=332；回滚流量 5xx=0、断连=0、逻辑失败=0、写成功=146；单写者违反=0、幂等重复=0、幂等重放 noop、SQL 精确一致、权限隔离通过、失败边界通过、生产未改）。
- **适用范围**：**仅限本次 T-1295 修复后、在 0.88 隔离 scratch PG 克隆 + loopback 端口上的第二次真机复验**；结论不能外推为生产发布门禁已通过，也不改变 §7/§8 中 T-1271 的历史 NO-GO 记录；生产入口切换仍需另行审批与演练。
- **已知边界/未测项**（与证据 `limitations` 一致）：
  1. **生产入口未切**：未触碰生产 `18443/18444` 与 `lims_dsh`；本次不是生产入口切换演练。
  2. **首次接管仍是维护窗口**：未接管入口固定 503 `gateway_not_taken_over`，`takeover` 为一次性受控切换，不是零停机首次安装。
  3. **零 5xx 承诺范围**：仅覆盖经由网关的 kernel 二进制常规蓝绿 switch / rollback；网关/MCP 自身二进制升级、schema 迁移、跨大版本不可逆数据迁移、Solo SQLite、多活/多实例集群、跨机负载均衡不在承诺范围（未验证或明确不在范围）。
  4. **故障注入边界**：真机仅覆盖候选版本不匹配、写排空超时中止、回滚目标缺失三个边界；候选未就绪/慢/lease 冲突、handoff 失败后的归属依赖 T-1295 Go 与隔离黑盒测试。
  5. **负载规模**：主负载约 7.2s、回滚负载约 2.8s、6 worker、合计 1,196 逻辑请求；非长时 soak / 极限压测。
  6. **回滚边界**：回滚要求旧二进制已在目标槽以 standby 就绪（本次 standby 就绪 197.2–421.4ms）；回滚不恢复数据库/归档、不做 schema 降级；旧程序可读新程序写入数据的前提是数据格式向后兼容（本次为同 schema 小版本变更）。
  7. **证据有效期**：证据绑定 0.88 本次 scratch 库、二进制 sha 与提交 `db0231c`；重建/升级后需重跑验收。

### 10.8 可复核证据与守卫

- 0.88 权威证据：`/var/tmp/lightmem-bluegreen-t1295/evidence.json`（`0600 workbuddy`，42,106 bytes，顶层含 `run_tag=t1296-20261225082455-7e4d78`、`go_no_go=GO`、`strict_zero_5xx_observed=true`、`production_untouched=true`、`verdict_inputs`、`writer_samplers`、`limitations`）；本地副本 `/tmp/t1296-evidence.json`；T-1271 证据 `/var/tmp/lightmem-bluegreen-t1271/evidence.json` 未改动。
- 验收脚本：`0.88:/tmp/t1295/accept.py`（本地源 `/tmp/t1295-upload/accept.py`，非仓库交付物）；运行命令 `cd /tmp/t1295 && python3.12 /tmp/t1295/accept.py`，返回码 `0`，输出 `ACCEPTANCE_OK`；脚本结束自动 drop scratch 库并终止所有测试进程（验收后 0.88 无残留 `/tmp/t1295` 进程，证据目录权限 `0700`）。
- 构建与日志：`0.88:/tmp/t1295/{bin,run/logs,run/gw-state,src-new}`。
- 可重复校验入口：`tests/test_lightmem_bluegreen_handoff_acceptance.py`（文档/fixture 守卫任何环境可跑；0.88 真机证据断言在缺 0.88/证据/权限时明确 `pytest.skip`，不伪 PASS），T-1271 守卫 `tests/test_lightmem_bluegreen_acceptance.py` 保持不变。
- 本卡测试实测：本地 Mac `python -m pytest -q tests/test_lightmem_bluegreen_handoff_acceptance.py` 为 **5 passed, 1 skipped**（新守卫 6 个用例，仅 0.88 真机证据用例按约定 skip），`tests/test_lightmem_bluegreen_acceptance.py` 为 **5 passed, 1 skipped**；`cd kernel && go test ./cmd/lightmem-gateway/... ./cmd/lightmem-upgrade/... -count=1` 全 ok；同步到 0.88 `/tmp/t1295/repo-test` 后运行两个守卫文件为 **12 passed in 0.79s**（其中新守卫 6 passed：0600 证据读取、完整不变量断言、fixture 逐项比对与 T-1271 历史证据未被覆盖核对全部通过）。
