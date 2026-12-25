# lightmem 在 192.168.0.88 上的 rc.d 自启服务

把 lightmem 从「`/tmp` + `nohup` 开发式部署」升级为**开机自启的系统服务**。

R21 T3 起，本目录提供**两个**服务：

| 服务 | 端口 | 角色 |
|---|---|---|
| `lightmem` | **18443** | 业务 REST（内核） |
| `lightmem_mcp` | **18444** | **原生 MCP**（streamable-http），供各 Agent 客户端接入 |

> `lightmem_mcp` 是 `lightmem` 的**下游消费者**：它把 MCP `tools/call` 转成对
> `127.0.0.1:18443` 的 REST 调用（`REQUIRE: lightmem`）。

## 文件

| 文件 | 说明 |
|---|---|
| `lightmem` | 内核 rc.d 服务脚本（→ `/usr/local/etc/rc.d/lightmem`） |
| `install_lims_rc_d.sh` | 内核安装/升级脚本（幂等，需 root） |
| `lightmem_mcp` | 原生 MCP rc.d 服务脚本（→ `/usr/local/etc/rc.d/lightmem_mcp`） |
| `install_lims_mcp_rc_d.sh` | MCP 安装/升级脚本（幂等，需 root） |

## 安装

```sh
# 1) 先以服务用户编译（**不要用 sudo**：sudo 会重置环境丢掉 Go module cache，本机无外网必然超时）
su -m workbuddy -c 'cd /path/to/lightmem/kernel && go build -o lightmem-kernel ./cmd/lightmem-kernel'
su -m workbuddy -c 'cd /path/to/lightmem/kernel && go build -o lightmem-mcp    ./cmd/lightmem-mcp'

# 2) 安装内核（sudo）
sudo sh install_lims_rc_d.sh --src /path/to/lightmem

# 3) 安装原生 MCP（sudo）；--tokens-file 显式给出才启用鉴权
sudo sh install_lims_mcp_rc_d.sh --src /path/to/lightmem --tokens-file /tmp/agent-tokens.json
```

安装后布局：

```
/usr/local/lightmem/                 安装目录（稳定，非 /tmp）
  ├── lightmem-kernel
  ├── lightmem-mcp
  ├── agent-tokens.json              agent token 表（0600，物主=服务用户）
  ├── profiles/{lims-family,lims-solo}.profile.yaml
  ├── migrations/001_pgvector.up.sql
  ├── VERSION                        来源 commit + 安装时间（内核）
  └── VERSION.mcp                    来源 commit + MCP 端口/上游（MCP）
/usr/local/etc/rc.d/lightmem         rc.d 服务脚本（内核）
/usr/local/etc/rc.d/lightmem_mcp     rc.d 服务脚本（MCP）
/var/log/lightmem.log                内核日志
/var/log/lightmem-mcp.log            MCP 日志
```

`/etc/rc.conf` 会被 `sysrc` 写入（`lightmem_enable="YES"` 等），**开机自动启动**。

## 鉴权与 token（R21 T3）

- **token 表**：`/usr/local/lightmem/agent-tokens.json`（JSON 对象，`0600`）。
  每个 agent 一份 token，形如
  `{"t-dsh-<hex>": {"agent_id":"deepseek-harness","user_id":"dsh-agent","tenant_id":"dshteam"}}`。
- **注入方式**：rc.d 启动时读取该文件并注入 `LIMS_AGENT_TOKENS`。
  **文件不存在 → 不注入 → 透传态（无鉴权）**，便于开发。
- **服务端行为**（`kernel/auth.go`）：
  - 业务端点（`/search`、`/tools/*`、`/audit` …）要求 `Authorization: Bearer <token>`；
  - **运维端点 `/healthz`、`/health`、`/metrics` 豁免鉴权** —— 否则 supervisor 的
    `fetch /healthz` 会 401，**服务将永远无法启动**（T3 实测踩到过，勿删该豁免）；
  - 身份以 token 为准，**忽略请求体里的 `user_id`/`tenant_id`**（防冒充）；
  - MCP 进程经回环调用内核时，用 `X-Lightmem-{User,Tenant,Agent}` 头承载身份，
    **仅信任 `127.0.0.1`/`::1`**。
- **权限**：token 表含凭据，务必保持 `0600`；**不要**提交进 git。
- **`--tokens-file` 用独立副本**：不要把该参数指向 `$PREFIX/agent-tokens.json` 本身，
  否则 `install` 会报 `are the same file`。用 `/tmp/tokens-src.json` 之类的副本作为源。

### ⚠️ 两条部署纪律（T3 实测踩过）

1. **任何要上机生效的部署脚本，必须先提交再上机。**
   T3 曾出现：rc.d 的 token 注入改动**未提交**就上机，随后为刷新版本记录执行
   `git checkout -f origin/main` → **工作树修改被丢弃** → 重装用了无注入的旧脚本 →
   **18443 鉴权静默失效**（服务正常、健康检查通过、token 表在盘上，但不再被读取）。
2. **部署后必须复验「鉴权矩阵」，不能只看健康检查与 `service status`。**
   最低限度四项：

   ```sh
   curl -s -o /dev/null -w '%{http_code}\n' http://127.0.0.1:18443/healthz    # 期望 200（豁免）
   curl -s -o /dev/null -w '%{http_code}\n' \
        'http://127.0.0.1:18443/search?q=x&tenant_id=t'                        # 期望 401
   curl -s -o /dev/null -w '%{http_code}\n' -H "Authorization: Bearer $TOK" \
        'http://127.0.0.1:18443/search?q=x&tenant_id=dshteam'                  # 期望 200
   curl -s -o /dev/null -w '%{http_code}\n' -X POST http://127.0.0.1:18444/mcp \
        -H 'Content-Type: application/json' -d '{"jsonrpc":"2.0","id":1,"method":"tools/list"}'  # 期望 401
   ```

## 日常操作

```sh
sudo service lightmem     start | stop | restart | status
sudo service lightmem_mcp start | stop | restart | status
sysrc -n lightmem_enable       # 看是否开机自启
tail -f /var/log/lightmem.log
```

## 默认参数（可在 `/etc/rc.conf` 覆盖）

| 变量 | 默认 | 说明 |
|---|---|---|
| `lightmem_chdir` | `/usr/local/lightmem` | 安装目录 |
| `lightmem_user` | `workbuddy` | 运行身份 |
| `lightmem_listen` | `:18443` | 监听端口（**避开同机既有 `:8443` 旧实例**） |
| `lightmem_profile` | `<chdir>/profiles/lims-family.profile.yaml` | 档位（默认持久化 pgvector 档） |
| `lightmem_pg_host/port/user/db` | `10.0.10.10` / `5432` / `lightmem_app` / `lims_dsh` | PG 连接（经 `LIMS_PG_*` 注入内核） |
| `lightmem_pg_wait` | `60` | 启动前等待 PG 就绪的秒数 |
| `lightmem_start_wait` | `20` | 启动后等待健康检查通过的秒数 |
| `lightmem_restart_delay` | `5` | **R29-A**：崩溃后重启延迟秒数（`daemon -R`，1–31536000） |
| `lightmem_restart_count` | `24` | **R29-A**：最多重启次数（`daemon -C`，上限 128）；用尽后 `daemon` 自行退出 → 服务真下线，**防无限刷屏** |

MCP 服务对应 `lightmem_mcp_restart_delay` / `lightmem_mcp_restart_count`（默认同 5/24）。

## 守护与自愈（R29-A，永续运行 L1）

`service lightmem start` 实际拉起的是：

```sh
/usr/sbin/daemon -f -H -R 5 -C 24 -u workbuddy -P /var/run/lightmem/lightmem.pid \
    -o /var/log/lightmem.log env HOME=… lightmem-kernel -profile … -listen :18443 -embedder hash
```

| 参数 | 语义（0.88 `man daemon` 实测） |
|---|---|
| `-R 5` | 子进程终止后延迟 5s 重启——把崩溃风暴压成「每 5s 最多一次」的有界节奏 |
| `-C 24` | 最多重启 24 次；用尽后 `daemon` 自身退出 → **服务真下线**（等人看日志），而非满速刷屏 |
| `-H` | 收到 SIGHUP 时重开 `-o` 日志文件——配合 `deploy/newsyslog.d/lightmem.conf`（T0 P0-A）做日志轮转，避免长期运行撑满盘（L-257） |
| `-P` | pidfile 记录 **supervisor** pid（停止目标；勿用 `-p` 的子进程 pid） |

三层守护模型：**init**（rc.d 开机自启 + 等 PG）→ **supervisor**（`daemon -R/-C` 自愈 + 防抖）
→ **watchdog**（`deploy/` 三件套，T0 P0-A 交付：每 2 分钟探 `/readyz`，失败带 120s 冷却地
`service lightmem restart`——`-C` 用尽后的最后兜底 + 告警）。

### 重启自证清单（R21；升级 rc.d / 换二进制后必跑）

按顺序执行，每步的期望都写在括号里：

```sh
# ① stop 后不再被拉起（验证新 stop 顺序 + -R/-C 组合：stop = TERM 监督者，不会被重启）
sudo service lightmem stop; sleep 20; sudo service lightmem status   # 期望：NOT running，20s 后仍 NOT running

# ② kill -9 后自动恢复（supervisor -R 5 拉起）
sudo service lightmem status                                        # 先记下 kernel pid
kill -9 $(pgrep -f lightmem-kernel); sleep 15; sudo service lightmem status
                                                                     # 期望：RUNNING + 新 pid；healthz 200

# ③ 端口唯一（无孤儿/重复实例）
sockstat -4l | grep 18443                                          # 期望：恰好 1 行

# ④ 鉴权矩阵四项（见上一节）                                          # 期望：200 / 401 / 200 / 401

# ⑤ 条数不丢（恢复后数据仍在）
curl -s -H "Authorization: Bearer $TOK" 'http://127.0.0.1:18443/search?q=x&tenant_id=dshteam'  # 与 kill 前一致
```

> R29-A 在 0.88 的逐项实测记录见 `_R29_A线交付报告.md`。

## 两个必须知道的坑（已在脚本内注释）

1. **不能把 `/usr/sbin/daemon` 当作 rc.subr 的 `command`。**
   本版 FreeBSD 的 `daemon(8)` 是**前台监管**：它会一直等到子进程退出才返回
   （实测 `daemon -P p -o log /bin/sleep 30` 阻塞 30s）。而 rc.subr 对 `command` 是前台等待，
   于是 `service lightmem start` 会**永久挂住**。
   → 脚本改用自定义 `start_cmd`，显式 `&` 后台化，并等健康检查通过才返回。

2. **自定义 `start_cmd` 不会套用 `${name}_user` 的 `su` 包装。**
   rc.subr 只在 `command` 那条路径上做降权，`*_cmd` 分支不做。
   → 必须显式给 `daemon -u <user>`，否则服务会以 **root** 身份运行。

3. **stop 必须「先 TERM 监督者、再兜底 pkill」（R29-A 修正）。**
   在 `daemon -R/-C` 监督语义下，先 `pkill` 子进程会被监督者**立刻拉起**新子进程，
   与随后的 TERM 竞态，可能留下新实例占用端口（下次 `start` 报 `EADDRINUSE`）。
   daemon(8) 手册：SIGTERM 发给**监督者**（`-P` 记录的就是它）时会转发给子进程，
   子进程退出、移除 pidfile、监督者随后终止——一步到位。
   ⚠️ 同理：**不要**把 `-p`（子进程 pidfile）当停止目标，手册明确警告
   「signal the child → daemon restarts it」。

另外 `daemon -f` 用于先把 stdin/stdout/stderr 指向 `/dev/null` 再按 `-o` 写日志，
避免子进程继承调用方 fd（否则非交互 SSH 会话会因管道被持有而迟迟不返回）。

## 与旧实例的隔离

停止逻辑只用「本服务的二进制路径 + profile 路径」精确匹配，**不会**误杀同机上
`:8443` 的历史实例。安装脚本清理端口时也只针对自己的 `lightmem_listen`。

---

## 已知缺陷与规避（R29-F 真机验收登记）

> 来源：`_R29_F线验收报告.md` §5、`_R29_遗留问题存档.md` §2。**修之前先按规避步骤部署**，
> 否则会出现「服务起不来」却被误判为产品故障的情况。

| 编号 | 级别 | 缺陷 | 现象 | 规避 |
|---|---|---|---|---|
| **L-258** | P0 | `lightmem_start()` 不 `cd ${lightmem_chdir}`；solo profile 的 `sqlite.path` 是相对路径 | `service lightmem start` 20s 健康检查超时；日志刷 `sqlite wal pragma: unable to open database file: out of memory (14)`；根目录冒出 `/data` | profile 改绝对 sqlite 路径（见 `deploy/README.md`「已知部署坑 1」） |
| **L-259** | P0 | `lightmem_pg_wait=0` 时 `while` 不执行、函数仍 `return 1` | `PostgreSQL <host>:<port> 在 0s 内不可达`（端口其实是通的）；无 PG 的机器上 solo 档也起不来 | `pg_wait` 设 ≥1 且端口可达（无 PG 时可放占位监听） |
| **L-260** | P1 | `lightmem_stop()` 只杀 pidfile 记录的 supervisor | 存在孤儿 supervisor 时，`stop` 后 20s 内服务「复活」（新 kernel pid） | `sudo pkill -9 -f 'daemon: env'` + `pkill -9 -x lightmem-kernel` + 删 pidfile |

**两个反直觉点（踩过的坑，别用错匹配式）**：

1. `daemon(8)` 的进程 cmdline 是 `daemon: env[<pid>] (daemon)`——**不含** `-f -H -R`，
   所以 `pkill -f 'daemon -f -H -R'` 打不中；用 `pkill -f 'daemon: env'`。
2. `pgrep -f lightmem-kernel` 会**匹配到调用它的 shell 自身**（假阳性），判「服务是否在跑」请用
   `pgrep -x lightmem-kernel`（精确进程名），或以 pidfile + `kill -0` 为准。

**R29 已修好的部分（别再重复踩）**：stop 顺序（先 TERM supervisor 再兜底 pkill）、
`daemon -R 5 -C 24 -H`（有界重启 + 日志重开）、重启自证四步（见上文）。

---

## 一键安全升级（lightmem-upgrade，第一层）

停服务 → 手工 `cp` → 只看 `/healthz` 200 的升级方式**不是安全升级**：它不校验构建版本、不验证鉴权与数据、也谈不上失败自动回滚。以 root 在 0.88 维护窗口内使用统一工具（完整手册见 [docs/upgrade.md](../../docs/upgrade.md)）：

```sh
lightmem-upgrade plan --source /home/skywalk/dswork/lightmem     # 只读预演，不写文件/不重启
sudo lightmem-upgrade apply --source /home/skywalk/dswork/lightmem  # 一条命令：备份→构建→替换→重启→验证
sudo lightmem-upgrade rollback <操作ID>                            # 只回滚程序/配置
```

与本 rc.d 部署直接相关的约定：

- **默认不启新能力、不改鉴权**：`apply` 不带 `--enable` 时不动 rc.conf、`lightmem_task_canvas` / `lightmem_loadout_budget` 默认仍是 `NO`；MCP 的 `lightmem_mcp_require_auth` 保持原值，`install_lims_mcp_rc_d.sh` 只有显式 `--require-auth` 才写键，不会把既有 `YES` 覆盖成 `NO`。若 `lightmem_mcp_require_auth=YES` 而 token 文件缺失，MCP 传 `LIMS_REQUIRE_AUTH=1` 并 **fail-closed**，不再透传。
- **能力开关走白名单与 rc.conf 最小改写**：`--enable task-canvas,loadout-budget` 只写受支持的键，`rc.conf.local` 显式 `NO` 时拒绝；rc.d 脚本按真值显式追加固定参数 `-task-canvas` / `-loadout-budget` 给 kernel（不做任意字符串拼接/eval）。启用任何能力前必须先做 **PG 真机验证**；Solo/未验证环境不要开。
- **rc.d 脚本体不由升级器自动改写**：`apply` 只替换 kernel/MCP 二进制并按 `--enable` 写 rc.conf；它备份 `files/rc.d/<服务>` 但不替你部署新版脚本。要获得能力键传递与 MCP auth 保留，请按本目录 `install_lims_rc_d.sh` / `install_lims_mcp_rc_d.sh` 部署新版 rc.d，并在同一维护窗口内配合升级器执行（避免旧脚本忽略能力键造成「假启用」）。
- **重启与验证**：工具按 rc.d 语义先逆序停 MCP 后 kernel（等旧 pid 退出与端口释放），再正序启 kernel 后 MCP；用 `service <name> stop/start`，不 `kill -9`、不 `|| true`。验证包含 `/livez`、`/readyz`、`/healthz` 的 `status=ok` 与注入版本、鉴权三连、既有数据只读、临时哨兵写读删、MCP `/healthz`（含 `upstream_status`）与探上游的 `/readyz`；不能只看 `/healthz` 200。
- **自动回滚边界**：升级失败时自动恢复旧二进制/配置/启动参数并重启验证（退出码 10），但**绝不自动还原数据库或归档**（`data_restored=false`）；回滚失败退出码 11，保留 `report.json` / `log.txt` 并人工处置。第一层没有公开 `prune` 子命令，不会自动清理旧操作目录/备份，需人工确认终态后再按操作 ID 清理。
- **不是蓝绿热更新**：第一层会在维护窗口短暂停服。第二层可选蓝绿网关/切流已合入：T-1271 隔离真机验收历史结论为 **NO-GO**（handoff 窗口 46 次 `503 E_READ_ONLY`）；T-1295 修复写门控后，T-1296 在 0.88 隔离真机复验为 **GO（仅限常规 switch/rollback 范围）**，但首次接管仍是维护窗口、网关/MCP 自身升级等不在承诺内，0.88 生产默认不部署且不用于生产；见 [升级手册](../../docs/upgrade.md) §11。0.88 第一层真机升级/回滚为**有条件 GO**（T-1267，`docs/plans/lightmem-safe-upgrade-results.md`）；不要把这当成第二层已获生产启用，也不要忽略报告中的残留风险。
