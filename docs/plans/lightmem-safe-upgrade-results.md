# lightmem 一键安全重启升级第一层（T-1261～T-1267）0.88 真机验收结果

- 日期：2026-12-24
- 验收主机：`0.88`（`192.168.0.88`，FreeBSD 15.1-RELEASE-p1 amd64，Go 1.25.14，Python 3.12 / pytest 8.4.2）
- 范围：`lightmem-safe-upgrade` 第一层（T-1261～T-1267）以及真机验收暴露并修复的 followup 卡 T-1276 / T-1277 / T-1278
- 结论：**第一层有条件 GO；第二层 NO-GO**。本报告证明的是「一次统一命令的备份→构建→原子安装→重启→验证」与「显式回滚恢复旧程序/配置且不覆盖数据」，**不是蓝绿/零停机热更新，也不代表第二层通过验收**。第二层后续已交付可选实现并单独做过隔离真机验收，详见 `docs/plans/lightmem-bluegreen-results.md`（仍为 NO-GO）。

## 1. 基线（升级前只读核对）

| 项目 | 0.88 实际值 |
| --- | --- |
| 服务 / 用户 | `lightmem`、`lightmem_mcp` / `workbuddy` |
| 安装前缀 / profile | `/usr/local/lightmem` / `profiles/lims-family.profile.yaml` |
| 监听 / 端口 | 内核 `:18443`，MCP `:18444`（REST base `http://127.0.0.1:18443` 未变） |
| 数据身份 | `pg:10.0.10.10:5432/lims_dsh`（app 用户 `lightmem_app`，superuser `postgres`） |
| 归档后端 | `minio`（`http://10.0.10.40:9000` bucket `lims-archive`）——工具明确标记 **远程归档备份 BLOCKED**，不拿本地 tar 冒充 |
| 旧内核二进制 | sha256 `0cea65fdfd8d02642b1e7b61f90ead720b3a105207a977030ac5ab91a6a49384`，无 `/healthz.version` 字段 |
| 旧 MCP 二进制 | sha256 `3e0f40a72c5108d783fcff62040270ea255d07b86c34cc7e253a1d662f04ae58` |
| 进程 PID | 内核 `36921`，MCP `37002` |
| 基线健康 | `/healthz` 200 且无 `version`；**旧二进制早于 livez/readyz 鉴权豁免，`/livez`、`/readyz` 返回 401** |
| 鉴权 | 无 token `/search` 401；错误 token 401；有效 token 200；token 文件 13 条（不打印凭据） |
| 既有数据 | `/metrics/kinds` 200：`{event:120, fact:223, goal:7, preference:4, procedure:88}`（5 类） |

`plan` 为只读预演：不建操作目录、不写文件、默认不启用任何新能力（未传 `--enable`，`task-canvas` / `loadout-budget` 保持默认 `NO`），目标与上述实际部署一致；输出包含 MinIO 远程归档 `BLOCKED` 告警。

## 2. 真机已测

### 2.1 升级前三次失败（均在 install 前被拒，生产未改动）

| 操作 ID | 退出码 / 阶段 | 真机错误 | 根因与修复 |
| --- | --- | --- | --- |
| `op-20261224t070810z-f17f58` | `5` / `backup` | `ERROR: column "data" does not exist` | PG 备份哨兵摘要 SQL 用了不存在的 `memories.data`；**T-1276** 改用真实列 `fact` 并加 fakePG 守卫，commit `0e55dc6` |
| `op-20261224t072553z-016548` | `5` / `build` | `fatal: detected dubious ownership in repository at '/home/skywalk/dswork/lightmem'` | root 调 `git` 时 source 属 skywalk；**T-1277** 全部 git 调用加 `-c safe.directory=<abs source>`，新增 `TestRealBuilderGitCallsPassSafeDirectory`，commit `d6445f2` |
| `op-20261224t074200z-406a62` | `5` / `build` | root 的 GOMODCACHE `/root/go/pkg/mod` 为空，下载 `proxy.golang.org` 超时（pgx/grpc/protobuf/sqlite/yaml） | **T-1278** 自动选择首个可用离线 module cache（`LIGHTMEM_UPGRADE_GOMODCACHE`→`GOMODCACHE`→`SUDO_USER` home→服务用户 home→当前用户 home，要求存在 `cache/download`），并设操作私有 `GOCACHE`，commit `99f3c6b` |

三次失败报告均为 `status=failed`、`exit_code=5`，阶段只到 `backup`/`build`，**没有 `install`/`restart`/`verify` 阶段，也没有触发回滚**；失败操作目录保留在 `/var/upgrade/<op-id>/`（权限 0700）供复核。对应修复代码均已合入 main 并重新构建升级工具。

### 2.2 成功升级：统一命令 apply（`op-20261224t080701z-0d50f3`）

- 命令：`sudo /tmp/lightmem-upgrade apply --source /home/skywalk/dswork/lightmem --ref 99f3c6b --root /`（工具为 main `99f3c6b` 编译，包含 T-1276/1277/1278 修复）
- 结果：`exit_code=0`，`report.json` 的 `status=succeeded`（CLI 输出 `message="upgrade applied and verified"`，报告文件 `message="ok"`）；7 个阶段 `preflight / plan / backup / build / install / restart / verify` 全部 `ok`。
- 构建来源：commit `99f3c6b77b2a861b34e22c28305e49a3642998c3`；构建日志显示 `using Go module cache /home/workbuddy/go/pkg/mod`。
- 变更文件：仅 2 个二进制，profile / rc.d / rc.conf / tokens 未改；`services_to_restart=["lightmem","lightmem_mcp"]`。

| 二进制 | 升级前 sha256 | 升级后 sha256 | 大小 |
| --- | --- | --- | --- |
| 内核 `lightmem-kernel` | `0cea65fdfd8d02642b1e7b61f90ead720b3a105207a977030ac5ab91a6a49384` | `56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842` | 31,840,339 |
| MCP `lightmem-mcp` | `3e0f40a72c5108d783fcff62040270ea255d07b86c34cc7e253a1d662f04ae58` | `92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46` | 29,026,644 |

备份与恢复演练（`/var/backups/lightmem/op-20261224t080701z-0d50f3/`，目录 0700）：

- `files/` 共 7 项程序/配置快照：`kernel.old`、`profile.yaml`、`rc.d/lightmem`、`rc.conf`、`agent-tokens.json`（0600，内容不落日志）、`mcp.old`、`rc.d/lightmem_mcp`；全部校验并写入 `backup_manifest.json`。
- `data/pg_dump.fc`：`pg_dump -Fc lightmem_app@10.0.10.10:5432/lims_dsh`，186,067 字节，sha256 `e30e7cd7439f...`（完整哈希在报告 manifest 中），权限 0600；密码只通过 0600 `PGPASSFILE`，不进 argv/日志/报告。
- 隔离恢复演练：`restore_drill.performed=true`、`ok=true`，详情 `scratch db lm_upg_scratch_op_20261224t080701z_0d50f3 restored and dropped: tables=1 memories=500 sentinel=match`；只在 scratch 库恢复并删除，线上库仅只读。
- 报告 notes 明确：MinIO 远程归档 `BLOCKED`、PG 密码仅走 0600 `PGPASSFILE`、恢复演练在隔离 scratch 库、**回滚只恢复程序/配置，永不自动恢复数据**。

升级验证 `verification.ok=true`，`mode="new"`，版本 `99f3c6b77b2a861b34e22c28305e49a3642998c3`，数据身份 `pg:10.0.10.10:5432/lims_dsh`；16 项检查全部 `true`：

- 内核：`kernel_livez`、`kernel_readyz`、`kernel_healthz`、`kernel_version`、`installed_binary_sha256`、`data_identity`。
- 鉴权：`kernel_auth_configured`（13 token）、`kernel_auth_required`（无 token 401）、`kernel_auth_invalid_token`（错误 token 401）、`kernel_auth_authorized`（有效 token 200）。
- 数据只读与哨兵：`existing_data_readable`（`/metrics/kinds`，tenant `dshteam`，5 类）、`sentinel_write`（`POST /tools/memory/save`，`memory_id=lmupg-op-20261224t080701z-0d50f3-9c7079ee`，201）、`sentinel_readback`（`GET /search` 读回）、`sentinel_cleanup`（`POST /api/v1/gdpr/forget` 200 且检索不可见）。
- MCP：`mcp_healthz`（`upstream_status=ok`）、`mcp_readyz`（探通上游内核）。

升级后实测（PID：内核 `13277`，MCP `13344`）：

- `/livez` 200、`/readyz` 200、`/healthz` 200，body 版本 `99f3c6b77b2a861b34e22c28305e49a3642998c3`，`status=ok`、`backend=pgvector`、`embedder=hash`、`profile=family`；安装文件 sha256 与报告一致。
- 鉴权矩阵与基线一致：无/错 token 401，有效 token 200；token 数 13；MCP `/healthz` 200（`service=lightmem-mcp`，`upstream_status=ok`）、`/readyz` 200。
- `/metrics/kinds` 与基线一致：`{event:120, fact:223, goal:7, preference:4, procedure:88}`；旧记忆可读，同库身份未漂移。

### 2.3 显式回滚演练（`op-20261224t081331z-e46cdf`）

为验证「升级后可回到已验证版本、且不覆盖数据库」，在同意维护窗口内执行受控演练：

1. 第二次 apply：`sudo /tmp/lightmem-upgrade apply --source /home/skywalk/dswork/lightmem --ref ce6426f --root /`，`exit_code=0`、`status=succeeded`。旧版本 `99f3c6b...` → 新版本 `ce6426f30b346277df06add2cf60be901008b730`（内核 sha `1e6be4eb4a40e5eb9bbc2ecdb493e769d3fa1dde09509a408b400f24c2b48f69`）；仅内核变化，MCP 哈希保持 `92b7f8ad...`，服务只重启 `lightmem`；备份/恢复演练同样成功（`tables=1 memories=500 sentinel=match`）。
2. 显式回滚：`sudo /tmp/lightmem-upgrade rollback op-20261224t081331z-e46cdf --root /`，`exit_code=0`，`status=rolled_back`，`message="rollback succeeded and verified old version"`。
3. 回滚报告：`rollback.triggered=true`、`explicit=true`、`reason="explicit rollback request"`、`restored=true`、`verified=true`、**`data_restored=false`**；14 项回滚检查全部 `true`（livez/readyz/healthz、kernel_version、installed_binary_sha256、data_identity、鉴权 4 项、existing_data_readable、sentinel_write/readback/cleanup）；`verification.mode="rollback"`、`verification.version="99f3c6b77b2a861b34e22c28305e49a3642998c3"`。
4. 回滚后实测：内核二进制 sha `56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842`，MCP sha `92b7f8ad...`；`/livez`、`/readyz`、`/healthz` 均 200，`/healthz.version=99f3c6b77b2a861b34e22c28305e49a3642998c3`，PID 内核 `16253`、MCP `13344`；鉴权 401/401/200 正常；MCP `/healthz`、`/readyz` 均 200。最终生产停留在已验证的 `99f3c6b`，数据库未被回滚/覆盖。

## 3. 单元 / 隔离测试

均在本机 0.88（FreeBSD 15.1）真实执行，不是 Windows 静态替代：

- `cd kernel && go test ./cmd/lightmem-upgrade/... -count=1`：`cmd/lightmem-upgrade` 0.921s ok、`internal/upgrade` 146.161s ok（覆盖 T-1261～T-1265 及 T-1276/1277/1278 的单元/隔离场景：plan、部署识别、PG/SQLite 备份与损坏/缺空间、隔离恢复演练、构建/原子安装、rc.d/MCP 接线、重启编排、鉴权/哨兵/版本失败自动回滚、滚动回滚失败退出码、无变化 noop、重复/并发锁、敏感值脱敏）。
- `python3.12 -m pytest -q -p no:cacheprovider` 升级系列既有 6 个文件（`tests/test_lightmem_upgrade_{plan,backup,rc,recovery,acceptance,docs}.py`）：**81 passed**（90.00s）。
- 本卡新增 `tests/test_lightmem_upgrade_family.py`：对真机证据与结果文档做可重复断言；无 0.88 或权限/凭据时明确 `skip`，不伪造 PASS。在 0.88 实际执行 `python3.12 -m pytest -q -p no:cacheprovider tests/test_lightmem_upgrade_family.py`：**9 passed**（17.29s），覆盖文档/夹具守卫、live 版本/哈希、鉴权矩阵与数据保留、哨兵写读删、成功操作备份/恢复演练、显式回滚与失败前拒证据。验证结果同步记录在 `.hive/summary.md`。

## 4. 未测、失败与限制（如实登记）

- **MinIO 远程归档备份：BLOCKED（未实现）**。`archive backend minio` 时报告明确警告无远端归档备份；本地归档也不冒充远端对象存储。第一层不等同于「所有数据都能从远端恢复」。
- **第二层不属于本报告的验收范围**。第一层统一命令仍是停旧起新式重启，存在短暂重启窗口；一次成功升级不等于蓝绿已实现，也不等于第二层通过严格零停机验收。第二层（T-1268～T-1271）后续已交付可选蓝绿网关、单写者与切流/回滚实现，并在 0.88 隔离环境验收；实测 handoff 窗口出现 46 次写请求 `503 E_READ_ONLY`，严格零停机结论 **NO-GO**，当前不得启用生产。见 `docs/plans/lightmem-bluegreen-results.md`。
- **旧基线二进制无 livez/readyz 鉴权豁免**：升级前 `0cea65fd...` 的 `/livez`、`/readyz` 返回 401。因此若从该旧版首次升级时安装后健康验证失败并触发自动回滚到 `0cea`，回滚后的版本验证会因 401 失败（可能报 `exit 11` 需人工介入）。本次首次升级成功未触发该路径；回滚演练采用了已含 livez/readyz 的 `99f3c6b → ce6426f → rollback` 验证真实恢复。这是旧版本兼容性的残留风险，后续升级前需留存人工介入预案。
- **Linux systemd 未真机验收**：`manuals/linux-setup.md` §14.1 仅为文档接入，未在 systemd 主机执行 apply/rollback 真机验收。
- **不提供预编译包**：升级命令在目标机从 git 源码隔离构建（需要可用 Go module cache/工具链和可访问源码）；本次通过 T-1278 的离线 module cache 选择在 0.88 成功，但离线冷缓存主机仍需提前准备依赖。
- **数据库恢复与 schema 迁移未测**：PG dump 仅做 scratch 隔离恢复演练并删除，不做生产库恢复；回滚**不恢复数据、不改 schema**，数据迁移兼容性不在第一层范围。
- **MCP 仅验证健康/就绪/上游状态**，未对 MCP 全部工具调用与鉴权矩阵做真机回归；本次记录了 MCP auth 默认 `NO`、`rest-base` 未变、binary/rc.d 备份与 ready 200。
- 失败操作目录与历史备份不会自动清理（无公开 prune），这是预期保留证据行为；长期磁盘占用需运维按保留策略处理。
- 本次只在单机 0.88 验证，未做多实例/并发生产升级演练（并发锁仅在单元/隔离测试覆盖）。

## 5. GO / NO-GO

- **第一层：GO（有条件）**。0.88 真机已完成：只读基线、`plan`、统一命令真实构建/安装/重启、升级后版本/哈希/健康/鉴权/数据只读/哨兵清理/MCP、PG dump 隔离恢复演练、显式回滚恢复旧程序与配置且服务可用/数据未被覆盖；全部证据可复核。
- **第二层：NO-GO**。其可选实现与隔离验收结果见 `docs/plans/lightmem-bluegreen-results.md`；本报告的 GO 仅指第一层，禁止据此宣称已上线蓝绿或零停机。
- 放行条件：以上「未测/限制」必须随变更登记；对 MinIO 归档备份能力缺口、旧二进制回滚兼容风险、Linux systemd 未验收和数据库恢复边界，在进入下一层或生产窗口前保持告知与人工预案。

## 6. 可复核证据

- 成功操作目录：`/var/upgrade/op-20261224t080701z-0d50f3/{report.json,manifest.json,log.txt}`（0700）；备份：`/var/backups/lightmem/op-20261224t080701z-0d50f3/{backup_manifest.json,files/*,data/pg_dump.fc}`（0700）。
- 回滚演练目录：`/var/upgrade/op-20261224t081331z-e46cdf/{report.json,manifest.json,log.txt,install_state.json}`；`report.json` 状态 `rolled_back`、`rollback` 与 `verification` 字段，`manifest.json` 保留 `old=99f3c6b`、`new=ce6426f` 与 `rollback` 检查。
- 失败证据目录：`/var/upgrade/op-20261224t070810z-f17f58/`、`op-20261224t072553z-016548/`、`op-20261224t074200z-406a62/`（均 `status=failed`、`exit_code=5`）。
- 0.88 临时记录（运维会话文件，非仓库交付）：`/tmp/baseline-t1267.json`、`/tmp/postapply1-t1267.json`、`/tmp/apply1-t1267.{json,log}`、`/tmp/apply2-t1267.{json,log}`、`/tmp/rollback-t1267.{json,log}`。
- 可重复验证入口：`tests/test_lightmem_upgrade_family.py`（真机证据 + 文档守卫，缺 0.88/权限显式 skip）。

## 7. MinIO 归档解除（T-1327）

> 说明：§4 中第一层验收时的「MinIO 远程归档备份：BLOCKED（未实现）」与 §5 的 NO-GO 原文均为历史记录，保持不变；本节记录后续工具侧解除实现与隔离验证边界。

### 7.1 实现概览（零新依赖，仅 Go 标准库 `crypto/hmac`、`crypto/sha256`、`net/http`）

- `model.go`：`ArchiveTarget` 新增 `region` / `key_prefix` / `credentials_file` 配置字段与 `wired` / `remote` / `offline` 状态字段；`BackupResult` 新增 `remote_archive` 记录（`backend/endpoint/region/bucket/key/size/sha256/manifest_key/checksum_key/verified/verify_detail/uploaded_at`，不含任何凭据）。
- `detect.go`：`storage.archive` 支持 `region` / `key_prefix` / `credentials_file`（相对路径按 chdir 解析后映射 hostPath）；`backend=minio` 且 endpoint(`http/https://host[:port]` 无 query/fragment)/bucket 有效、且未显式离线时置 `wired=true, remote=true`，不再输出 BLOCKED 警告；以下情况仍保持原 BLOCKED 语义（`wired=false`，警告含 `BLOCKED` + `minio`，绝不本地 tar 冒充）：
  - `LIMS_ARCHIVE_OFFLINE` 或 `LIGHTMEM_ARCHIVE_OFFLINE` 为 truthy → `offline=true`；
  - endpoint/bucket 缺失或非法 → 警告 `misconfigured`；
  - 未知 backend（非 minio/local）→ 保持原 `not supported ... BLOCKED` 提示；
  - `backend=minio` + 本地 `path` 非空仍按原歧义拒绝；
  - 无 archive 配置 / local 路径行为完全不变。
- `backup.go`：本地 manifest 落盘后，若 minio 激活则执行 `archiveToMinio`：
  1. 按备份根目录打 `data/backup-bundle.tar.gz`（排除 `backup_manifest.json`、bundle 自身、`.archive-*` 临时文件），计算 sha256/size；
  2. path-style S3 客户端 `<endpoint>[/base]/<bucket>/<key>`，SigV4（`AWS4-HMAC-SHA256`，签名头 `host;x-amz-content-sha256;x-amz-date`，PUT 用真实 payload sha256，HEAD/GET 用空串 sha256 `e3b0c442...`），key 前缀默认 `upgrade-backups`，对象：
     - `<prefix>/<op.ID>/backup-bundle.tar.gz`
     - `<prefix>/<op.ID>/backup-bundle.tar.gz.sha256`（内容 `<sha256>  backup-bundle.tar.gz\n`）
     - `<prefix>/<op.ID>/backup-manifest.json`（最终备份清单 JSON）
  3. 每个对象 PutObject 后立即 `HEAD(Content-Length==size)` + `GET(流式重算 sha256)` 校验一致；
  4. 成功后回填 `entries`（`data/backup-bundle.tar.gz`）、`remote_archive(verified=true)` 与 note（不再出现 BLOCKED），重写本地 manifest 并上传/校验 manifest 对象；`VerifyBackupResult` 新增对 `remote_archive` 完整性（verified、bucket/key/sha256 非空、size>0）的校验；
  5. 任何失败（缺凭据/凭据文件权限过宽/配置非法/连接超时/非 2xx/HEAD/GET 校验不一致）都使 `Backup` 直接返回 error，不静默降级、不写成功 manifest。
- 凭据加载顺序：环境变量 `LIMS_ARCHIVE_ACCESS_KEY` + `LIMS_ARCHIVE_SECRET_KEY`（只给其一 → incomplete 报错）；否则 `storage.archive.credentials_file` 或 `LIMS_ARCHIVE_CREDENTIALS_FILE` 指向的凭据文件（必须普通文件且权限 0600，内容为 `KEY=VALUE` 行，含上述两键）。所有错误信息不包含密钥明文；target/manifest/日志只记录凭据文件路径。
- 可注入的 `RealBackuper` 测试字段（均 nil 安全回退）：`ArchiveHTTPClient`（默认 60s 超时）、`Getenv`（默认 `os.Getenv`）、`ArchiveNow`（默认 `time.Now`）。

### 7.2 配置与开关

```yaml
storage:
  archive:
    backend: minio
    endpoint: http://10.0.10.40:9000
    bucket: lims-archive
    region: us-east-1            # 可选，LIMS_ARCHIVE_REGION 优先
    key_prefix: upgrade-backups  # 可选
    credentials_file: /var/db/lightmem/archive_creds.env  # 可选，0600
```

| 环境变量 | 作用 |
| --- | --- |
| `LIMS_ARCHIVE_ACCESS_KEY` / `LIMS_ARCHIVE_SECRET_KEY` | 凭据（最高优先级，需成对提供） |
| `LIMS_ARCHIVE_CREDENTIALS_FILE` | 备用 0600 凭据文件路径（target 未配 credentials_file 时） |
| `LIMS_ARCHIVE_REGION` | 覆盖 region（默认 target.region → `us-east-1`） |
| `LIMS_ARCHIVE_OFFLINE` | truthy 时显式离线，保持 BLOCKED，不发起任何 HTTP 请求 |

### 7.3 测试证据（本机 macOS，Go 1.25.14，2026-12-26）

- `cd kernel && go test ./cmd/lightmem-upgrade/... -count=1`：`ok github.com/lightmem/kernel/cmd/lightmem-upgrade 1.05s`、`ok .../internal/upgrade 22.9s`。
- `python3 -m pytest -q tests/test_lightmem_upgrade_backup.py`：**17 passed**（3.36s）；原 `test_plan_family_pg_minio_blocked` 改为 `test_plan_family_pg_minio_archive_remote`（target wired+remote、无 BLOCKED、plan 无本地 archive 动作），新增 `test_plan_family_pg_minio_offline_blocked`。
- 新增/改写的 Go 用例（`backup_test.go` / `detect_test.go` / `cli_test.go`）：
  - `TestRealBackupMinioArchiveUploadAndVerify`：httptest 伪 S3 校验 Authorization 形态/签名头/PUT payload sha；断言请求序列严格为 bundle/sha256/manifest 各自 `PUT→HEAD→GET`（9 个请求）、3 次 PUT、对象 key 与 `.sha256` 内容、远端 manifest 与本机 manifest 字节一致、bundle 内含 `files/profile.yaml` + `data/lims.sqlite` 且不含 manifest/自身/临时文件、无 `.archive-*` 残留、note 不再 BLOCKED、结果不泄漏密钥、`VerifyBackup` 通过，且 `VerifyBackupResult` 拒绝 `verified=false` 或缺失 sha256 的 remote 记录。
  - `TestRealBackupMinioCredentialFile`：0644 凭据文件在上任何 HTTP 前被拒（错误含 `too open` 且不泄漏内容、0 请求）；0600 的 `credentials_file` 与 `LIMS_ARCHIVE_CREDENTIALS_FILE` 两条路径均用 `file-access-key` 签名成功。
  - `TestRealBackupMinioFailureModes`（9 个子用例）：缺凭据、仅给 access/secret 其一、凭据文件不存在、PUT 403、PUT 500、HEAD 404、GET 500、GET 内容损坏致 sha256 mismatch，均返回 error + nil 结果，错误不含密钥，manifest 不记录 `remote_archive`，不产生 `archive.tar.gz` 冒充。
  - `TestRealBackupMinioTimeoutFails`：服务端挂起 + ctx 150ms 超时 → 快速失败并透传 `context deadline exceeded`，不泄漏密钥。
  - `TestRealBackupMinioOfflineAndUnknownBackendBlocked`：`LIMS_ARCHIVE_OFFLINE=1`、target 离线标记、未知 backend `s3`（`not implemented`）、非法 endpoint（`misconfigured`）均保持 BLOCKED 且 0 次 HTTP 请求。
  - `TestRealBackupPGWithFakeClient`：显式置离线保留原 BLOCKED/无 tar 反证；`TestDetectFixtureFamilyPG` 改为新语义；新增检测侧 `TestDetectMinioArchiveOfflineKeepsBlocked`、`TestDetectMinioArchiveMisconfiguredKeepsBlocked`、`TestDetectUnknownArchiveBackendStillBlocked`、`TestValidateMinioArchiveConfig`；`TestCLIPlanFamilyPGAndMinioBoundary` 改为 target wired+remote 且 plan 无本地 archive 动作。

### 7.4 限制与未测（如实登记）

- **0.88 真连 MinIO 未跑**：本次不改动 0.88、不触碰生产，真机 MinIO（`10.0.10.40:9000` / `lims-archive`）凭据未知；SigV4 正确性由 httptest 伪 S3 按 AWS SigV4 规范形态校验（Authorization scope/签名头集合/空 payload sha256/路径编码），**未对真实 MinIO 服务端验签**，真机连通验收待后续任务。
- **`plan.go` / `preflight.go` 不在本卡允许修改路径**：其旧文案（plan warnings 仍是小写 `blocked: remote archive backend ... not implemented`）未改，因此 CLI `plan` 报告的 `plan.warnings` 仍可能提示 minio blocked；实际态度以 `target.archive`（`wired/remote/offline`）与 `backup` 结果（`remote_archive`）为准，待后续允许范围内收敛文案。
- `preflight`/`cli` 既有断言（plan warnings 含 minio）仍通过，未伪造或删除守卫。
- 本卡仅覆盖备份侧；远端归档的恢复（下载+校验+解包）不在本卡范围，`rollback` 仍只恢复程序/配置、不恢复数据。
- 不提供对象保留/清理（prune），不承诺桶生命周期；对象覆盖语义依赖 `<op.ID>` 唯一目录。
