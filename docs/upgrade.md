# lightmem 一键安全重启升级手册（第一层）

> 适用范围：**FreeBSD rc.d（`192.168.0.88` 为第一层真机验收目标）** 上的 `lightmem-kernel` / `lightmem-mcp` 同机升级。
> 第一层只做「备份 → 隔离构建 → 原子替换程序/配置 → 受控停止/启动 → 验证 → 失败自动回滚」；
> **不是蓝绿热更新，不是零停机，不做数据库 schema 迁移，默认不覆盖数据库或归档**。
> 第二层蓝绿网关/切流尚未实现，不在本文承诺范围。
>
> 状态说明：T-1261～T-1265 已完成后端实现与 Go/POSIX 测试；**0.88 真机升级/回滚演练由 T-1267 单独执行并记录**。
> 本文是操作手册，不代表 0.88 已经完成上线验收。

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
7. **真机验收状态**：0.88 的端到端升级/故障注入回滚演练结果只在 T-1267 的 `docs/plans/lightmem-safe-upgrade-results.md` 记录；在 T-1267 完成前，不要把本文与 T-1261～T-1266 的合并状态当成 0.88 已上线。

## 10. 未测范围与已知限制

- **蓝绿/热替换未实现**：第一层升级是「停旧→换文件→启新」的维护窗口重启，会短暂中断服务；不存在零停机或双实例切流。第二层网关/排空/单写者约束属于后续任务。
- **Linux/systemd 范围**：状态机与 rc.d 接线在 FreeBSD 15.1 上跑 Go/POSIX 测试；`manuals/linux-setup.md` 的 systemd 手工升级仍保留为未接入本工具的模式，Linux 真机未用本工具验收，不宣称支持 systemd 一键升级。
- **无预编译 FreeBSD 发布包**：第一层从源码重建；release 打包/签名不在本层承诺内，不要把不存在的预编译包当现成能力。
- **数据恢复边界**：自动回滚永不恢复数据库/归档；PG/SQLite 备份有隔离恢复演练记录，但生产恢复是独立人工批准流程（维护窗口、停机/一致性确认）。
- **Schema 迁移**：本层不做破坏性 schema 迁移；若新版本需要不可逆数据变更，必须单独维护窗口与备份/演练/批准，不能走默认自动回滚。
- **MCP 验证边界**：只验证 MCP 自身健康/就绪与上游可达，不做完整 MCP JSON-RPC 工具调用或跨租户权限矩阵（由接入验收/后续硬覆盖）。
- **远端归档**：MinIO/非本地归档不在第一层备份能力内（只记录 `BLOCKED` 提示），不能把本地 tar 当作对象存储备份。
- **失败取证**：任何测试/真机演练都应保留操作目录与备份；不要在未确认 manifest 终态前手工删除操作目录。