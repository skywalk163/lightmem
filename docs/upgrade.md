# lightmem 升级手册（第一层一键安全重启；第二层可选蓝绿，T-1296 隔离复验 GO·仅限复验范围，0.88 生产未启用）

> 适用范围：**FreeBSD rc.d（`192.168.0.88` 为第一层真机验收目标）** 上的 `lightmem-kernel` / `lightmem-mcp` 同机升级。
> 第一层（§1～§10）只做「备份 → 隔离构建 → 原子替换程序/配置 → 受控停止/启动 → 验证 → 失败自动回滚」；
> **不是蓝绿热更新，不是零停机，不做数据库 schema 迁移，默认不覆盖数据库或归档**。
> 第二层（§11）是**可选的蓝绿网关/切流能力**（T-1268～T-1270 已实现，T-1295 修复 handoff 窗口写请求 5xx）。**T-1271 隔离真机验收历史结论为 NO-GO**：持续写流量在 handoff 窗口实测到 46 次 `503 E_READ_ONLY`，未达到“常规切换无 5xx”承诺；**修复后 T-1296 在 0.88 隔离真机复验为 GO（仅限常规 switch/rollback 范围）**：主流量 829 请求与回滚流量 367 请求原始读写 5xx=0、断连=0、单写者 0 违反，两次 switch 与两次 rollback 全部 200。**已知边界**：首次接管仍是维护窗口；网关/MCP 自身二进制升级不保零停机；Solo SQLite 不承诺严格零中断；schema 迁移不自动执行；多活/跨机负载均衡/长时 soak 未测。**默认不部署、不启用、不切生产（0.88 生产仍为 direct kernel `:18443`）；不得宣称 0.88 当前支持生产热更新，也不得宣称 0.88 已启用第二层。**
>
> 状态说明：T-1261～T-1271、真机修复 T-1276～T-1278，以及 T-1295（handoff 写门控修复）/T-1296（0.88 真机复验）/T-1297（文档与状态守卫同步）已合入；第一层 0.88 真机升级/回滚演练由 T-1267 执行并记录（`docs/plans/lightmem-safe-upgrade-results.md`，**第一层有条件 GO**）；第二层 0.88 隔离验收由 T-1271 执行并记录（`docs/plans/lightmem-bluegreen-results.md`，**历史 NO-GO**），修复后复验由 T-1296 执行并追加在同一报告 §10（**GO，限定范围**）。本文是操作手册，不代表 0.88 已启用第二层。

## 1. 一条命令的上线步骤（0.88 / FreeBSD rc.d）

先以**服务用户**（不要 `sudo`，否则会丢 Go module cache）编译升级器；构建产物可放 `/tmp` 或固定运维目录：

```sh
cd /home/skywalk/dswork/lightmem/kernel
go build -o /home/skywalk/bin/lightmem-upgrade ./cmd/lightmem-upgrade
```

然后在批准的维护窗口内，以 root 执行**一条命令**完成升级：

```sh
sudo /home/skywalk/bin/lightmem-upgrade apply --source /home/skywalk/dswork/lightmem
```

`apply` 会自行完成：只读预检与预演 → 备份旧程序/配置与数据（PG 一致 `pg_dump` 或 SQLite `VACUUM INTO` + 隔离恢复演练）→ 用 git 归档隔离构建（不 reset/clean 你的脏工作树）→ 仅原子替换 sha256 真正变化的文件 → 按 rc.d 语义重启受影响服务 → 验证闭环；验证失败会自动恢复旧二进制/配置并重启旧版。

常用变体：

```sh
# 指定明确的提交/版本（只解析为完整 commit 后构建，拒绝含糊 ref）
sudo /home/skywalk/bin/lightmem-upgrade apply \
  --source /home/skywalk/dswork/lightmem --ref <commit>

# 仅预演 apply（等价 plan）：不改动任何东西，只打印将执行的动作
lightmem-upgrade apply --source /home/skywalk/dswork/lightmem --dry-run

# 显式启用白名单能力（默认关闭；详见 §4，启用前必须有 PG 真机验证）
sudo /home/skywalk/bin/lightmem-upgrade apply \
  --source /home/skywalk/dswork/lightmem --enable task-canvas,loadout-budget
```

命令只有三个子命令：`plan`（只读预演）、`apply`（升级）、`rollback <操作ID>`（显式回滚）。
`--help` 给出完整参数与退出码说明；stdout 输出单个结构化 JSON 报告，stderr 输出脱敏进度日志。

## 2. 只读预演 `plan`（不写生产、不重启）

```sh
/home/skywalk/bin/lightmem-upgrade plan --source /home/skywalk/dswork/lightmem
```

- `plan` **不建操作目录、不拿锁、不写任何文件、不重启服务**，也不需要 root。
- 输出：识别到的安装前缀/服务用户/监听地址/profile/后端/PG 或 SQLite 身份/能力、将备份哪些文件与数据、将执行的动作、`--enable` 将变与不变项。
- 默认安全策略：只升级**已安装且已运行**的 kernel；`lightmem-mcp` 仅在「已安装、当前运行且二进制需要更新」时纳入，否则如实跳过（不默认装新服务、不重置 MCP 鉴权）。
- 建议每次 `apply` 前先跑一次 `plan` 并把 JSON 存档；若 `plan` 识别出的 root、端口、数据身份或 profile 与预期不一致，应停止操作并人工核对，**不要猜测后继续**。

## 3. 权限、前置与环境

- `apply` / `rollback` **必须以 root 运行**；`plan` 只读。工具没有面向生产的 `--test-only` 绕权限开关；测试通过内部依赖注入与临时 root 完成。
- `--root` 默认 `/`（受控系统根/安装前缀）；正常情况下不要改。
- `--profile FILE` 可显式指定目标 profile 覆盖（默认使用识别到的现存 profile；工具默认不替换 profile 文件内容，备份中保留 `files/profile.yaml` 以便回滚核对）。
- `--backup-dir DIR` 可指定备份根目录（默认 `<root>/var/backups/lightmem`）；每次操作在其下创建独立的 `<operation_id>/`，不能指向与其他操作共享的可写目录。
- `--source` 必须是 git 工作树；`--ref` 解析为完整提交，并在隔离 `git archive` 中构建，**不会** checkout/reset/clean 用户的脏工作树。离线构建要求本机 Go 1.25 工具链与可用 module cache；工具强制 `GOTOOLCHAIN=local`、不回退下载未知工具链。
- **备份强制内容**：
  - 旧程序/配置的私有副本：`files/kernel.old`、`files/profile.yaml`、`files/rc.d/<服务名>`、`files/rc.conf`、`files/rc.conf.local`（如存在）、`files/agent-tokens.json`（如存在，0600 副本）、`files/mcp.old` 与 MCP rc.d 脚本（如已安装）；
  - **PostgreSQL Family**：对真实 `LIMS_PG_*` 目标执行一致逻辑备份 `data/pg_dump.fc`，并在隔离 scratch DB 里做恢复演练、核对哨兵摘要与样本行；需要本机存在 `psql` / `pg_dump` / `pg_restore`；
  - **Solo SQLite**：用 `VACUUM INTO` 生成含 WAL 已提交事务的一致快照 `data/lims.sqlite`（不是只 `cp` 主库文件），并在临时目录打开快照做 `PRAGMA integrity_check` 与统计核对；`:memory:` 或空路径直接拒绝；
  - **本地归档**：只有 `archive.backend` 为空/`local` 且运行期确实装配了本地 refstore 时才 `tar.gz` 备份 `data/archive.tar.gz`。MinIO 等远端对象存储**不在第一层备份能力内**：备份清单 notes 会标记 `BLOCKED`，不取远端归档，也绝不用本地 tar 冒充对象存储备份；上线前必须另行确认归档已有可用备份；
  - 备份清单 `backup_manifest.json` 记录每项的路径、SHA256、大小、权限/用途、备份原因与隔离恢复演练结果，落盘后由工具自检（路径边界、大小、校验和）后才允许进入安装；
  - 磁盘空间检查（含 20% 余量与 256MiB 固定保留）在任何变更前执行；空间不足直接失败；
  - 备份目录 `<backup-dir>/<operation_id>/`（默认 `<root>/var/backups/lightmem/<operation_id>/`）与操作目录 `<root>/var/upgrade/<operation_id>/` 均为 0700；备份里的 token/口令副本不写入日志、报告或命令行。
- **操作目录**包含 `manifest.json`（旧/新版本、二进制 sha256、配置哈希、服务/端口/profile/数据身份、能力差异、阶段与验证结果）、`report.json` 与脱敏 `log.txt`；同机并发锁防止两个升级/回滚同时执行。

## 4. 默认不启新能力；`--enable` 白名单必须先有 PG 真机验证

- 默认 `--enable` 为空：保持现有 profile/flags 与 rc.conf，**不会自动开启** `task-canvas` / `loadout-budget`，也不改写 MCP 鉴权（安装脚本保留既有 `lightmem_mcp_require_auth`；MCP 为 YES 且无 token 时 fail-closed，不再降级为开放）。
- `--enable` 只接受白名单：`task-canvas`、`loadout-budget`。映射到 rc.conf 键 `lightmem_task_canvas` / `lightmem_loadout_budget`（由 rc.d 脚本按真值显式追加固定参数 `-task-canvas` / `-loadout-budget` 到 kernel 启动命令行；不做任意字符串拼接/eval）。
- 未知能力名、无法识别的 rc.conf 布局、重复赋值、`rc.conf.local` 显式 `NO` 都会拒绝（fail-closed）；rc.conf 只做最小结构改写，保留其它行、注释、权限与属主。
- **`--enable` 的任何能力在上生产前必须先做 PG 真机验证**（Family 档）；Solo/未验证环境不要开启。当前升级器只替换 kernel/MCP 二进制并按 `--enable` 改 rc.conf；新版 rc.d 脚本（能力开关传递、MCP auth 保留）需按 `integrations/lims-088-rc.d/install_lims_rc_d.sh` / `install_lims_mcp_rc_d.sh` 先行或随窗口部署，升级器不会自动改写 rc.d 脚本。
- `--enable` 的新能力必须与 rc.d 脚本配套；若旧 rc.d 不识别这些键，键虽写入但不会传递，不应视为已启用成功——升级后的验证只检查健康/版本/鉴权/哨兵，不代替能力功能验收。

## 5. 重启编排、验证闭环与自动回滚

### 5.1 受控重启（按 rc.d 语义）

- 发生变化的服务才重启；先**逆序停止**（`lightmem_mcp` 先于 `lightmem`），再**正序启动**（`lightmem` 先于 `lightmem_mcp`）。
- 停止调用 `service <name> stop`（rc.d 先 TERM supervisor，避免被 `daemon -R` 重新拉起抢端口），然后轮询确认旧 pid 已退出且监听端口已释放；启动调用 `service <name> start` 后轮询确认新 pid 存活且端口就绪。每一步都有超时；失败原样返回错误，不用 `kill -9`，也不用 `|| true` 掩盖。
- MCP 只在原本运行且二进制需要替换时纳入；未运行则明确跳过并记录，不强行启动。

### 5.2 验证闭环（版本/健康/鉴权/哨兵缺一不可，不能只看 `/healthz` 200）

1. `/livez`：进程存活 200；
2. `/readyz`：后端（PG/SQLite）就绪 200；
3. `/healthz`：`status=ok`，且构建注入的 `version` 必须等于本次构建的 commit；**不能只凭时间戳或「进程活着」判成功**；
4. 安装文件 sha256 与预期（新版本构建产物或回滚时的旧二进制）一致；
5. 数据身份不漂移：manifest 的 PG `host:port/db`（或 SQLite 路径）与 `/healthz.backend` 一致；
6. 鉴权：对受保护接口 `/search` 做三连——无凭据必须 401、错误 token 必须 401、有效 token 必须 200；没有可读取的 agent token 配置时直接判失败（fail-closed）；
7. 只读既有数据 `/metrics/kinds`：不打印真实记忆正文，只确认聚合可读；
8. 临时哨兵：经 `POST /tools/memory/save` 写入唯一临时记忆 → `/search` 读回 → 立刻 `POST /api/v1/gdpr/forget` 硬删除并复查不可见；任何一步失败都会尝试清理，清理失败会给出人工清理的 `memory_id`（日志不打印 token/正文）；
9. MCP 若被纳入重启：检查自身 `/healthz`（`status=ok`、有上游状态时必须 `upstream_status=ok`）与 `/readyz`（真正探通上游内核 `/readyz`）；**不能以 MCP 自身 200 代替上游可用**。

回滚后的验证同样执行上述项；旧二进制若构建时未注入版本（`healthz` 无 `version`），回滚验证以**安装文件 sha256 与备份一致**作为版本证据，并仍要求健康/鉴权/哨兵通过。

### 5.3 失败与自动回滚

- 安装前失败（前置检查、备份、构建、变更集失败）：未改动安装，退出码 **5**，无需回滚。
- 安装/重启/验证任一失败：自动停止新实例 → 校验并恢复旧二进制/配置（`Restore` 幂等、按备份保留权限与属主）→ 重启旧版 → 按回滚模式验证旧版；**默认回滚只恢复程序、配置与启动参数，绝不恢复或覆盖数据库/归档**（报告 `data_restored=false`）。
- 仅回滚成功（升级失败但旧版恢复并验证通过）：退出码 **10**，状态 `rolled_back`，证据保留在操作目录。
- 回滚也失败：退出码 **11**，状态 `rollback_failed`；保持失败证据与 `report.json`，按下面人工处置：
  1. 先看 `<root>/var/upgrade/<操作ID>/report.json` 的 `rollback.error` 与失败检查项，以及 `log.txt`（已脱敏）；
  2. 用 `manifest.json` 核对目标二进制/配置/rc.conf 当前哈希与备份是否一致，确认是否有第三方改写（工具会拒绝在第三方改写时无条件覆盖）；
  3. 需要人工恢复时，从 `<backup-dir>/<操作ID>/files/` 按备份中的 `mode`/属主恢复 `kernel.old`、`profile.yaml`、`rc.conf` 等，再用 `service lightmem start` / `service lightmem_mcp start` 启回；数据库/归档数据不在此自动恢复流程内，若确需恢复数据必须走单独维护窗口与人工批准；
  4. 修复后仍应重跑版本/健康/鉴权/哨兵验证，不能仅看 `service status`。

## 6. 显式回滚 `rollback <操作ID>`

```sh
sudo /home/skywalk/bin/lightmem-upgrade rollback op-20261224t010203z-abc123
```

- 从 `<root>/var/upgrade/<操作ID>/manifest.json` 读取操作，校验操作 ID 格式、manifest 完整性、备份哈希、当前安装文件状态与本次操作的映射；未知操作 ID、仍 `in_progress`（并发/中断）、无已安装变更的操作会被拒绝。
- 重复回滚已回滚的操作是幂等 no-op（退出码 0）；其他升级持锁时拒绝并发回滚。
- 显式回滚同样只恢复程序与配置、重启并验证旧版，**不改写数据库/归档**。
- 若 manifest 显示操作已完成且当前部署已被后续操作改动，工具会拒绝不符合快照的恢复（防并发冲突）。

## 7. 失败处理、幂等与保留策略

- 同样内容重复 `apply`：`NoChanges=true` 时跳过安装/重启/验证，退出码 0，不多重启服务；不会覆盖上一个成功操作的目录与备份。
- 等待重试/重跑 `apply`：每次成功操作都有独立 `<operation_id>`（UTC 时间戳 + 随机后缀），不会叠写旧备份；`in_progress` 遗留由中断状态保守拒绝，不会把未验证中间态标成功。
- 磁盘/权限失败：空间检查或 root/写权限不足在改动前失败（退出码 3 或 5）；不要通过放宽 0700 备份目录权限解决。
- **保留与清理**（第一层现状）：工具**不会自动删除**仍可回滚的操作目录与备份；清理必须人工确认该操作 manifest 为终态（`succeeded` / `rolled_back` / `failed` / `rejected` 中已确认不再需要回滚的项，且不再需要回滚）后，仅删除本工具产生的 `<root>/var/upgrade/<操作ID>/` 与 `<backup-dir>/<操作ID>/`，永远保留最近成功操作与任何 `in_progress` 目录；非本工具命名或 manifest 损坏的目录不要删除。实现内的 `PruneOperations` 只清理终态且保留最近 `keep` 个，但第一层尚未暴露公开 `prune` 子命令，不能把自动清理当作已提供能力。

## 8. 退出码速查

| 退出码 | 含义 |
|---|---|
| 0 | 成功：`plan_ok` / 升级并验证成功 / 无变化 `noop` / 回滚成功 / 已回滚操作的幂等 no-op |
| 2 | 用法或参数错误（未知子命令/flag、非法 `--enable`、非法操作 ID） |
| 3 | 改动前被拒（前置检查失败、并发锁占用、未知或损坏 manifest、非 root 等） |
| 5 | 升级在安装/切换前失败（未改动安装，无需回滚） |
| 10 | 升级失败但自动回滚成功并验证旧版（程序/配置已恢复，数据未动） |
| 11 | 回滚失败，需要人工介入（保留证据与报告） |

## 9. 0.88（FreeBSD）操作清单

1. **先读 `plan`**：以普通用户运行 `plan --source /home/skywalk/dswork/lightmem`，确认目标为 `/usr/local/lightmem`、服务 `lightmem`（`:18443`）、后端 PG `10.0.10.10:5432/lims_dsh`；检查 rc.conf 中的 `lightmem_*` 与 MCP `require_auth` 符合预期。
2. **确认窗口与前置**：本机 Go 1.25.14 可用（离线 module cache），`psql/pg_dump/pg_restore` 可用，磁盘剩余空间足够（`df -h /`），已批准的维护窗口；确认没有另一个 `lightmem-upgrade` 在运行（同机锁）。
3. **上线前另备归档**：若后端归档是 MinIO 等远端对象存储，本工具不备份它，需先另行确认远端备份可用。
4. **执行**：`sudo /home/skywalk/bin/lightmem-upgrade apply --source /home/skywalk/dswork/lightmem`（需要新能力才加 `--enable ...`，且先做 PG 真机验证）。
5. **收尾核验**：记录退出码与操作 ID；查看 `report.json` 的 `verification.checks`（`kernel_livez` / `kernel_readyz` / `kernel_healthz` / `kernel_version` / `kernel_auth_*` / `sentinel_cleanup` / 如纳入则 `mcp_*`）；再按 `integrations/lims-088-rc.d/README.md` 跑重启自证与鉴权矩阵。
6. **回滚**：如升级后业务验收不通过，用 `sudo /home/skywalk/bin/lightmem-upgrade rollback <操作ID>`（仍只回滚程序/配置，不还原库）；回滚失败按 §5.3 人工处置并保留报告。
7. **真机验收状态**：0.88 第一层端到端升级/故障注入回滚演练结果见 `docs/plans/lightmem-safe-upgrade-results.md`（T-1267，有条件 GO）；第二层蓝绿隔离验收结果见 `docs/plans/lightmem-bluegreen-results.md`（T-1271 原始 **NO-GO**，handoff 窗口 46 次 `503 E_READ_ONLY`；T-1295 修复后 T-1296 复验 **GO**，仅限常规 switch/rollback 范围，见该报告 §10）。不要把第一层的 GO 或 T-1296 限定范围复验 GO 当成生产启用，也不要把本文与第二层代码合并状态当成 0.88 已启用蓝绿。

## 10. 第一层未测范围与已知限制

- **蓝绿/热替换不属第一层**：第一层升级是「停旧→换文件→启新」的维护窗口重启，会短暂中断服务；不存在零停机或双实例切流。第二层可选组件与验收见 §11：T-1271 历史 **NO-GO**，T-1296 隔离真机复验 **GO（限定范围）**，0.88 生产仍默认不启用。
- **Linux/systemd 范围**：状态机与 rc.d 接线在 FreeBSD 15.1 上跑 Go/POSIX 测试；`manuals/linux-setup.md` 的 systemd 手工升级仍保留为未接入本工具的模式，Linux 真机未用本工具验收，不宣称支持 systemd 一键升级。
- **无预编译 FreeBSD 发布包**：第一层从源码重建；release 打包/签名不在本层承诺内，不要把不存在的预编译包当现成能力。
- **数据恢复边界**：自动回滚永不恢复数据库/归档；PG/SQLite 备份有隔离恢复演练记录，但生产恢复是独立人工批准流程（维护窗口、停机/一致性确认）。
- **Schema 迁移**：本层不做破坏性 schema 迁移；若新版本需要不可逆数据变更，必须单独维护窗口与备份/演练/批准，不能走默认自动回滚。
- **MCP 验证边界**：只验证 MCP 自身健康/就绪与上游可达，不做完整 MCP JSON-RPC 工具调用或跨租户权限矩阵（由接入验收/后续硬覆盖）。
- **远端归档**：MinIO/非本地归档不在第一层备份能力内（只记录 `BLOCKED` 提示），不能把本地 tar 当作对象存储备份。
- **旧版回滚兼容**：如果升级前运行的是早于 livez/readyz 鉴权豁免的旧内核（如 0.88 验收前 `0cea65fd...`），自动回滚后旧版可能对就绪探测返回 401，导致回滚验证失败、退出码 11，需要人工恢复/验证；从已支持该豁免的版本回滚的演练不覆盖此风险。详见 `docs/plans/lightmem-safe-upgrade-results.md` §4。
- **失败取证**：任何测试/真机演练都应保留操作目录与备份；不要在未确认 manifest 终态前手工删除操作目录。

## 11. 第二层：可选蓝绿热替换（T-1296 隔离真机复验 GO·限定范围；0.88 生产未启用，禁止用于生产）

> **先看结论**：T-1268～T-1270 已实现可选网关、单写者 lease、PG 兼容门槛、蓝绿切流/排空/回滚与 `--bluegreen-config`；T-1295 在网关增加写门控（handoff 窗口内写请求有界排队、排空超时中止，`--write-hold-timeout` 默认 30s、`--write-max-queued` 默认 1024、失败码 `504 E_WRITE_DRAIN_TIMEOUT`）修复 T-1271 暴露的 handoff 窗口写请求 5xx。**T-1271 在 0.88 真机隔离环境（真实 PG Family 克隆库、真实 Go/FreeBSD 二进制与网关）的历史验收结论为 NO-GO**：读路径、慢请求、排空、单写者、权限/数据兼容与回滚通过，但持续混合读写期间在 handoff 窗口观测到 **46 次写请求 `503 E_READ_ONLY`**（914/914 逻辑成功，46 次为原始 5xx 且均靠客户端幂等重试成功），未达到“常规切换无 5xx”承诺。**修复后 T-1296 在 0.88 隔离真机复验（被测提交 `db0231c`；旧槽 `v1-old-d117177`/`d117177`，新槽 `v2-new-db0231c`/`db0231c`，网关 `db0231c`；FreeBSD 15.1 / Go 1.25.14；scratch PG 克隆库 + loopback 端口，未触碰生产 `18443/18444`）结论为 GO（仅限本次复验范围）**：主流量 829 请求（`200`=497、`201`=332、5xx=0、断连=0、意外状态码=0）与回滚流量 367 请求（`200`=221、`201`=146、5xx=0、断连=0）全部成功；两次 `switch` 与两次 `rollback` 全部 200；慢 recall 200（34,693 bytes 含 sentinel）、慢写由旧版本完成 201；单写者 134 次采样 0 违反；幂等重复 0（重放 `idempotent_noop`）；`production_untouched=true`。**边界**：首次接管仍是维护窗口；网关/MCP 自身二进制升级不保零停机；Solo SQLite 不承诺严格零中断；schema 迁移不自动执行；多活/跨机负载均衡/长时 soak 未测；回滚要求旧二进制 standby 就绪、不恢复数据库/归档、不做 schema 降级。**0.88 生产仍未启用：不部署、不接管、不切生产，禁止用于生产入口；不得声称已支持生产热更新或零停机已上线。** 完整历史 NO-GO 证据与 T-1296 复验证据见 `docs/plans/lightmem-bluegreen-results.md`（§6/§8 为 T-1271 原文，§10 为修复后复验）。

### 11.1 组件与边界

- `lightmem-gateway`：可选的本地稳定入口（HTTP 透明反向代理）+ 仅回环的控制面 + state 状态机；默认不启动、不接管端口。未接管时所有前端请求返回 `503 gateway_not_taken_over`，不接触 upstream。
- blue / green 两个 `lightmem-kernel` 实例：仅监听回环内部端口，共用同一 PostgreSQL Family 数据源；同一时刻只允许一个写者（`-writer-role=active` 或 `standby_promoted`），另一槽为 `standby_read_only`。
- 适用：**PostgreSQL Family** 的内核二进制/应用配置例行热替换。**不适用**：Solo SQLite 严格零中断、首次接管零停机、网关/MCP 自身二进制热升级、数据库 schema 迁移、跨大版本不可逆数据变更、多活/多实例集群、跨机负载均衡。
- 旧二进制必须支持 `-writer-role` / `-writer-lease-file` 与 SIGUSR2 只读交接（B2 `d117177` 及之后）；0.88 生产当前 `99f3c6b` **不支持**，不能直接充当蓝槽。要试用第二层，必须先在批准的维护窗口用第一层升级到支持该能力的构建。

### 11.2 构建与隔离启动（运维示例）

> 下列命令仅为**隔离/获批环境**的操作示例。`127.0.0.1:18443` 在 0.88 当前由直接部署的生产内核占用；不要在有生产流量的主机上直接执行 gateway 启动或接管。验收使用 `127.0.0.1` 临时端口，不占用生产 `18443/18444`。

```sh
# 1) 隔离构建（服务用户执行，离线 module cache；在 lightmem 仓库 kernel 模块目录运行）
cd /home/skywalk/dswork/lightmem/kernel
GOMODCACHE=/home/workbuddy/go/pkg/mod GOCACHE=/tmp/lightmem-gocache \
GOTMPDIR=/tmp/lightmem-gotmp GOPROXY=off \
go build -trimpath -ldflags "-X github.com/lightmem/kernel.BuildVersion=<commit>" \
  -o /tmp/lightmem-kernel-new ./cmd/lightmem-kernel
GOMODCACHE=/home/workbuddy/go/pkg/mod GOCACHE=/tmp/lightmem-gocache \
GOTMPDIR=/tmp/lightmem-gotmp GOPROXY=off \
go build -trimpath -o /tmp/lightmem-gateway ./cmd/lightmem-gateway

# 2) 准备：控制 token 文件必须 0600 且长度>=16；state-dir 0700；lease 文件两槽共用同一路径
#    （示例使用占位路径/端口，实际由运维按隔离环境填写；不要把 token/密码写进命令行或日志）
install -d -m 0700 /var/db/lightmem/bluegreen
install -d -m 0700 /var/db/lightmem/writer
# /etc/lightmem/control.token 仅存放控制面 Bearer token（0600，不在本文示例中展示值）

# 3) 启动旧槽（blue，唯一写者）与新槽（green，只读待命）
#    现有 profile/token/listen/后端参数沿用部署配置；两槽必须指向同一 PG 数据源、同一 data_identity。
#    以下命令省略的“现有监听/配置参数”按部署配置追加（如 -listen 127.0.0.1:18501 / -profile 等）。
lightmem-kernel -writer-role active -writer-lease-file /var/db/lightmem/writer/writer.lease \
  <blue 监听与配置参数>

lightmem-kernel -writer-role standby -writer-lease-file /var/db/lightmem/writer/writer.lease \
  <green 监听与配置参数>

# 4) 启动网关（在接管前稳定入口保持 503 gateway_not_taken_over）
#    仅隔离/接管窗口使用 --listen；生产 18443 当前被 direct kernel 占用，不能同时绑定。
lightmem-gateway serve \
  --listen 127.0.0.1:18443 \
  --control-listen 127.0.0.1:18510 \
  --state-dir /var/db/lightmem/bluegreen \
  --token-file /etc/lightmem/control.token \
  --probe-token-file /usr/local/lightmem/agent-tokens.json \
  --blue 127.0.0.1:18501 --green 127.0.0.1:18502 \
  --expected-version <candidate-version> \
  --blue-pid-file /run/lightmem/blue.pid --green-pid-file /run/lightmem/green.pid \
  --sentinel-tenant <tenant> --sentinel-query "<existing-memory-query>" \
  --sentinel-viewer <viewer> --require-old-memory \
  --drain-timeout 30s --handoff-timeout 15s --stop-timeout 10s \
  --write-hold-timeout 15s --write-max-queued 1024
```

说明：

- `--probe-token-file` 用于只读健康/鉴权/哨兵探测，应是现有 agent token 文件的 0600 路径；不读取/不打印其内容。
- `--sentinel-query` 必须能匹配到旧记忆（配合 `--require-old-memory`），用于证明切流后旧数据仍可读；不要把真实记忆正文写入日志或报告。
- 两个 PID 文件用于 SIGUSR2 只读交接与排空后 SIGTERM；不配置 PID 文件会失去自动交接/停旧能力。
- `--state-dir` 上使用 `control.lock`（flock）保证同机控制操作串行；不要把同一 state-dir 给多个网关实例并发写。
- **写门控（T-1295）**：`CloseWriteGate` 后，网关把所有写请求（按方法和路径保守分类，包括无幂等键的写；不检查幂等键）在网关有界挂起：不读取或缓冲 body、不访问上游、不自动重放；读请求和只读 POST 白名单不受影响。每个挂起请求只在 `OpenWriteGate` 后向当时 active 槽派发一次（成功切流后是新写者；失败中止且未切流时是旧 active）。队列达到 `--write-max-queued`（默认 1024）返回 `503 E_WRITE_HANDOFF_QUEUE_FULL`（带 `Retry-After`），等待超过 `--write-hold-timeout`（默认 30s）返回 `504 E_WRITE_HANDOFF_TIMEOUT`；这两种情况请求未发送上游。客户端取消只移出队列，也不派发。客户端仍应为写请求使用幂等键以便自身安全重试，但幂等重试不计入零 5xx 达标。
- **写交接失败边界**：旧槽仍有在途写时不会提前 quiesce；若在途写未在 `handoff_timeout_ms` 内完成，返回 `504 E_WRITE_DRAIN_TIMEOUT`，在 quiesce 前中止、不切流、旧槽保持可写，并重新开门。若旧写者已经 quiesce 后 post-handoff 验证或路由切换失败，或回滚交接失败返回 `503 E_ROLLBACK_HANDOFF_FAILED`，网关会记录警告并重新开门，但旧槽可能已只读且不会自动恢复其写所有权；此时挂起/新写请求可能由上游返回 `503 E_READ_ONLY`，需要人工处置/恢复，不能把这类故障路径当作常规零 5xx 承诺。

### 11.3 通过 `lightmem-upgrade --bluegreen-config` 使用（可选接线，默认关闭）

第一层升级器提供显式蓝绿配置入口，**不传该参数时仍完全走 §1～§9 的第一层停启路径**；`plan` 拒绝 `--bluegreen-config`。T-1296 已在 0.88 隔离真机复验取得限定范围 GO，但 0.88 生产仍未启用第二层；此入口同样不得用于 0.88 生产，仅作已实现契约记录：

```sh
# 仅在网关已显式 takeover、且处于获批隔离/维护环境时使用；当前生产禁用
sudo /home/skywalk/bin/lightmem-upgrade apply \
  --source /home/skywalk/dswork/lightmem --ref <commit> \
  --bluegreen-config /etc/lightmem/bluegreen.json
```

- 配置 JSON（未知字段拒绝）：`control_url` 仅允许回环 `http`；`token_file` 必须 `0600` 且内容 ≥16 字符（不写值）；`expected_version` 缺省/`auto` 时取构建 `SourceCommit`；`slots.blue` / `slots.green` 描述 upstream、启动命令、环境、目录、pid 文件，命令支持占位符 `{binary}` `{staged_binary}` `{profile}` `{root}` `{slot}` `{writer_role}`；`rollback_slot` 指定回滚目标。
- 适用资格（fail-closed）：只有内核二进制、`config`、`rc.conf` 可走热路径；纳入 MCP/其他二进制、`rc.d` 脚本或新能力时拒绝，不能伪装成零中断。
- 执行序列：安装前向网关 `/control/v1/status` 预检，必须已 `taken_over`，否则在改动磁盘前失败；安装后启动非 active 候选（`{writer_role}=standby` + 0600 pidfile），轮询候选成为 `standby_read_only`/只读/无后台/无 lease/版本匹配，再调 `/control/v1/precheck` 刷新 generation 并调用 `/control/v1/switch`；成功后不调用第一层 `Service.Stop/Start`，把切换 evidence/state 写入 `HotSwitch` 报告。
- 失败/回滚：热切换失败由适配器尝试启动/切回回滚目标并仅恢复安装文件，状态 `rolled_back` 或 `rollback_failed`，不恢复数据库；显式回滚若 manifest 标记 `HotSwitch.Used`，必须带 `--bluegreen-config` 先恢复文件再调网关回滚，不走第一层 stop/start。
- 注意：T-1270 的隔离/SQLite 测试 `tests/test_lightmem_hot_upgrade.py` 与 T-1295 新增的 `tests/test_lightmem_hot_upgrade_handoff.py`（写门控/交接窗口）覆盖该接线、失败候选、drain 超时与回滚，但**不包含 0.88 真机强写压测**；第二层是否可以放行只能依据 0.88 真机证据（T-1271 历史 NO-GO 与 T-1296 修复后复验 GO 均见 `docs/plans/lightmem-bluegreen-results.md`），不能用单元/隔离测试通过替代真机复验。

### 11.4 控制面与首次接管（一次性维护窗口）

所有控制请求仅回环可用；POST 必须带：

- `Authorization: Bearer <control-token>`（或 `X-Lightmem-Control-Token`），缺失/错误返回 401；
- `Content-Type: application/json`，请求体是严格 JSON（带 `Origin` 头返回 403）；
- `X-Lightmem-Operation-Id`（操作幂等/去重，重复返回 409）与 `X-Lightmem-Generation`（状态代数，过期返回 409）。

```sh
# 读取状态（只读，需鉴权）
curl -sS -H "Authorization: Bearer <control-token>" \
  http://127.0.0.1:18510/control/v1/status

# 1) 只读预检候选槽（blue/green）；确认版本、health/livez/readyz、只读模式、data_identity
#    POST /control/v1/precheck  {"slot":"green"}

# 2) 切流前只读演练（不改流量、不改 generation）
#    POST /control/v1/switch/dry-run  {"slot":"green"}

# 3) 首次接管：只允许显式确认维护窗口；接管前稳定入口 503 gateway_not_taken_over
#    POST /control/v1/takeover
#    {"slot":"blue","expected_version":"<old-version>","confirm_maintenance_window":true}

# 4) 预检 green 后常规切换（expected_version 必须匹配；可带超时毫秒数覆盖默认值）
#    POST /control/v1/switch
#    {"slot":"green","expected_version":"<new-version>","drain_timeout_ms":9000,
#     "handoff_timeout_ms":9000,"stop_timeout_ms":9000}
```

首次接管不是零停机安装：必须先停掉直接占用稳定入口的旧部署/释放端口，再启动网关和接管；此过程是一次性维护窗口。接管后 stable 入口由网关持有，后续内核切换才进入蓝绿路径。

切换前置条件（`dry-run`/`switch` 都会校验，失败返回 409/503 类错误且不改流量）：目标槽已 precheck、`/livez`、`/readyz` 均 200、版本为候选版本、处于只读待命、后台任务已禁用；两槽 `data_identity` 一致；旧数据/哨兵缺失时拒绝切换。旧槽切前必须是唯一 lease 持有者的 active 写者。

### 11.5 实际验收摘要（T-1271 历史 NO-GO；T-1296 修复后复验 GO·限定范围）

T-1271 最终真机隔离验收（`go_no_go=NO-GO`，`strict_zero_5xx_observed=false`）：

- 切前/接管：未接管入口 `503 gateway_not_taken_over`；控制面无 token 401；`takeover` 200（`zero_downtime_claim=false`，31.4ms）；blue active 写者，green standby 只读；身份一致；权限隔离通过。
- 切换：`switch` 200，`elapsed_ms=1237.8`，`last_switch.duration_ms=864`、`drain_ms=557`、`drain_inflight=2`，blue 退出、green `standby_promoted/read_write/lease=true`；lease PID 匹配 green。
- 慢请求：跨切换的 `POST /tools/memory/recall` 半截 body 请求 `status=200`、`body_bytes=33217`、含 sentinel、总耗时 `1561ms`（说明旧槽在途请求完整完成，未被强杀）。
- 单写者：31 次候选先/旧槽后采样，`both_lease_true=0, both_bg_enabled=0, both_write_mode_rw=0`。
- 持续混合流量（6 worker keep-alive，3356.3ms）：逻辑 `914/914` 成功、`0` 连接错误；原始状态 `200=731`（读）、`201=183`（写）、**`503=46`（全部 `E_READ_ONLY` 写拒绝）**；46 次均按幂等键重试成功，SQL 持久化 183 条与逻辑一致。
- 回滚：旧程序以 standby 拉起后 `rollback` 200（770ms），旧程序晋升写者、green 退出；旧程序可读新程序期间写入并成功写回读；回滚期间 358 次只读流量 `0` 个 5xx。
- 生产：验收前后 `lims_dsh` 500 行、kinds、PID/版本不变（`production_untouched=true`）；scratch 库已 drop。

**T-1296 修复后真机复验（`go_no_go=GO`，`strict_zero_5xx_observed=true`，`run_tag=t1296-20261225082455-7e4d78`，2026-12-25，报告 §10）**：

- 被测版本/环境：T-1295 修复提交 `db0231c`；旧槽 `d117177`（`v1-old-d117177`）、新槽 `db0231c`（`v2-new-db0231c`）、网关 `db0231c`；0.88 `fb98` FreeBSD 15.1-RELEASE-p1 / Go 1.25.14 / Python 3.12.13；scratch PG 克隆库 `lm_t1295_20261225082449_ad33` 结束 `dropped=true`，loopback 隔离端口；验收命令 `python3.12 /tmp/t1295/accept.py` 返回 0、`ACCEPTANCE_OK`；证据 `/var/tmp/lightmem-bluegreen-t1295/evidence.json`（0600）。
- 主负载（6 keep-alive worker 混合读写，跨 switch#1 → rollback#1 → switch#2，7200.7ms）：逻辑 `829/829`，原始 `200`=497（读）、`201`=332（写）、**5xx=0**、0 断连、0 意外状态码、0 重试；整体 p50 11.94 / p95 159.12 / p99 554.35ms（读 p95 16.98 / p99 49.59；写 p50 44.32 / p95 330.55 / p99 1027.54）。
- 回滚窗口负载（持续混合读写覆盖最终显式 rollback#2 → blue，2841.9ms）：逻辑 `367/367`，原始 `200`=221、`201`=146、**5xx=0**、0 断连；p50 12.02 / p95 134.5 / p99 349.9ms；回滚后旧程序唯一可写（lease pid 56757），旧程序可读新版本写入的数据且可写回读。
- 过渡耗时（全部 200、`traffic_changed=true`、`old_stopped=true`、`warnings=[]`）：switch#1 1571.2ms（write_drain 642ms / drain 227ms / write_held_peak 6 / drain_inflight 1）；rollback#1 1477.3ms（56/211/6，standby 就绪 297.4ms）；switch#2 1122.2ms（32/63/6，standby 就绪 421.4ms）；rollback#2 996.9ms（52/53/6，standby 就绪 197.2ms）。首次 takeover 74.6ms（`zero_downtime_claim=false`）；未接管入口仍 `503 gateway_not_taken_over`。
- 慢请求：跨 switch#1 的 recall 半截 body 请求 200、34,693 bytes、含 sentinel（总 2324.1ms，补齐后 52.5ms 完成）；半截 body 写请求保持期间旧槽未被提前 quiesce（`blue_not_quiesced_while_slow_write_pending=true`），最终由旧版本完成 201。
- 单写者与幂等：四次过渡 134 次采样 0 违反（`both_lease_true=0, both_bg_enabled=0, both_write_mode_rw=0`，每次 1 次 `ConnectionRefusedError` 为旧进程退出后的末端探测）；`duplicate_memory_ids=0`、`duplicate_idempotency_keys=0`；幂等重放返回 `200 idempotent_noop` 且 SQL 仅 1 行；SQL 精确一致（主负载 332、回滚 146、run_tag 485、`final_memories=985`）。
- 失败边界（真机隔离范围）：错误 `expected_version` → 409 `E_PRECHECK_FAILED`（仍 blue 可写）；在途写 + `handoff_timeout_ms=800` → 504 `E_WRITE_DRAIN_TIMEOUT`（1030ms，未 quiesce，仍 blue 可写，在途写最终 201）；回滚目标缺失 → 409 `E_ROLLBACK_TARGET_UNHEALTHY`（仍 green 可写）。候选未就绪/慢/lease 冲突等分支由 T-1295 Go 单测与隔离黑盒测试覆盖，本次真机未逐一重放。
- 生产：前后基线逐字段一致，`production_untouched=true`。
- **适用边界**：GO 仅覆盖经网关的 kernel 二进制常规 switch/rollback；首次接管仍是一次性维护窗口；网关/MCP 自身二进制升级、schema 迁移、Solo SQLite 严格零中断、多活/跨机负载均衡、长时 soak（本次负载约 7.2s+2.8s、6 worker、1,196 请求）均未验证或不在承诺内；回滚要求旧二进制已在目标槽以 standby 就绪，不恢复数据库/归档、不做 schema 降级；证据绑定本次 scratch 库与二进制 sha，重建/升级后需重跑。

**未达标根因（T-1271 历史，已由 T-1295 修复）**：切换序列先对旧槽 SIGUSR2 进入只读并释放 lease，再切 router；handoff 窗口内新到写请求仍被路由到已只读的旧槽，返回 `503 E_READ_ONLY`。这是安全的拒绝（不是数据丢失/双写），但确实是真实 5xx，不符合“常规切换零 5xx”。T-1295 已在网关增加写门控修复该窗口（handoff 期间写请求有界排队、切流后放行；在途写由旧槽完成后才 quiesce），T-1296 复验确认该类 503 已为 0。**但 0.88 生产入口仍未启用第二层，不得用本手册流程对生产做蓝绿切换。**

### 11.6 回滚与失败处理

```sh
# 1) 先把旧版本内核以 standby 方式重新拉起在目标槽（如 blue），并确认 /healthz 为只读待命
#    lightmem-kernel -writer-role standby -writer-lease-file <同一 lease 文件> <blue 配置>

# 2) 调用回滚（目标槽为旧槽；不带 slot 时由状态机选择回滚目标）
#    POST /control/v1/rollback  {"slot":"blue"}
#    需要 Authorization、Content-Type、X-Lightmem-Operation-Id、X-Lightmem-Generation
```

回滚成功后流量切回旧槽，旧程序自动从 `standby_read_only` 晋升为写者（`read_write`，后台任务重新启用），green 被排空并停止；状态记录 `phase=rolled_back`、`active_slot=blue`。回滚**只切程序与流量，不恢复数据库/归档，不做 schema 降级**；新旧槽必须指向同一数据源且数据身份一致，否则拒绝/失败。若旧程序未以 standby 启动、健康不通过、身份不一致或回滚中断，保留 `state.json`、证据日志与操作 ID，按受控维护窗口人工处置后重新走 precheck/rollback，不要手工伪造 state 或强杀在途进程。

另注：T-1271 仅验证了回滚期间**只读流量**零 5xx；T-1296 复验已用**持续混合读写**覆盖最终显式 `rollback` 窗口（367 请求：`200`=221、`201`=146、0 个 5xx、0 断连、0 幂等重复、单写者 0 违反），回滚后旧程序唯一可写且数据可读可写。回滚仍然只切程序与流量，不恢复数据库/归档、不做 schema 降级，并要求旧二进制已在目标槽以 standby 就绪。

### 11.7 运维注意与限制

- **当前状态**：第二层可选实现已合入（含 T-1295 写门控修复）；**T-1271 历史 NO-GO（46 次 `503 E_READ_ONLY`）保留，T-1296 隔离真机复验 GO 仅限常规 switch/rollback 范围**。0.88 生产当前 `99f3c6b`（direct kernel 监听 `:18443`、MCP `:18444`）；无 gateway 进程、无 writer lease、无 state-dir 接管；默认不部署、不启用、不切生产。不要调用 `takeover`/`switch` 改变生产。
- **首次接管**：未接管固定 503 `gateway_not_taken_over`；首次接管是一次性维护窗口，非零停机。
- **客户端行为**：T-1271 曾在 handoff 窗口观测到 46 次 `503 E_READ_ONLY`；T-1295 修复后 T-1296 复验的常规成功 switch/rollback 未再出现 5xx。客户端仍应对写请求使用幂等键；在失败边界（如 `504 E_WRITE_DRAIN_TIMEOUT`，此时不切流、旧槽保持可写；队列满/挂起超时返回 `E_WRITE_HANDOFF_QUEUE_FULL`/`E_WRITE_HANDOFF_TIMEOUT`；以及旧写者已 quiesce 后交接/路由失败可能由上游返回 `503 E_READ_ONLY`）下可能收到 5xx，不得把 5xx 当作写成功。若旧写者已在 quiesce 后交接失败，需保留 `state.json` 与日志，按受控维护窗口人工恢复唯一写者，不要同时以 `active` 启动两槽。**客户端幂等重试不是“零 5xx”达标的替代品**，严格承诺仍要求原始 5xx=0。
- **单写者**：两槽必须共用同一 lease 文件，不能各自指向不同路径；lease 文件所在目录 0700；状态由内核写入 JSON（含 `pid`）；不要在运行中手工删除 lease 或同时以 `active` 启动两槽。
- **数据兼容**：仅验证 PG Family 同 schema 的旧/新二进制共用同一数据源；不执行 schema 迁移；旧数据经新程序可读、新写数据经旧程序可读。跨大版本/不可逆迁移不在此能力内。
- **升级范围**：只覆盖内核二进制/应用配置；网关自身与 MCP 二进制升级、MCP 工具协议回归不在第二层热替换范围（MCP 仅按第一层停起升级）。
- **可观测与审计**：操作必须带唯一 `X-Lightmem-Operation-Id`；state 目录 0700、state 与 token 文件 0600；日志/报告不得打印 token、请求正文、记忆正文或数据库口令。验收后应保留 `evidence.json` 与相关日志（0600），不要修改证据来让结论变成 GO。
- **后续门槛**：T-1296 已在 0.88 隔离真机复验取得限定范围 GO（原始读写 5xx=0、连接错误=0、慢请求 200/201 完整、单写者 0 违反、回滚混合流量达标、生产未变）。若要在 0.88 生产启用第二层，仍需主控另行批准、维护窗口与生产切换演练：0.88 生产当前 `99f3c6b` 不支持 `-writer-role`/SIGUSR2，需先用第一层升级到支持该能力的构建，再按 §11.4 执行首次接管（维护窗口）→ precheck → switch，并保留回滚与证据；不得把复验 GO 当作生产已启用或首次接管零停机。
