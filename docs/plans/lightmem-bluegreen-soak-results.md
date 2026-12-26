# lightmem 蓝绿升级带载长跑验收（T-1324）

## 结论

**GO**。隔离蓝绿工具 `scripts/lightmem_bluegreen_soak.py` 已落地，并在本机完成
≥5 分钟带载真实二进制长跑（300 秒、12 个混合读写 worker、每 15 秒交替
switch/rollback）：0 个 5xx、0 个断连、0 个误路由、0 次单写者违例，
switch 10 次、rollback 10 次全部成功，SQLite 终态行数与成功 fresh 写一致、
幂等重复为 0，资源无持续泄漏趋势。

> 第二层验收的正式长跑（0.88 / FreeBSD 60 分钟）见后续 0.88 证据 fixture；
> 本文档记录本机 ≥5 分钟实跑与工具/判据定义。

## 工具：`scripts/lightmem_bluegreen_soak.py`

- 复用 `tests/test_lightmem_hot_upgrade_handoff.py` 的隔离构建方式：从当前源码树
  真实 `go build` 出 `lightmem-gateway`、旧内核（`-X github.com/lightmem/kernel.BuildVersion=v1-old`）、
  新内核（`v2-new`）；临时 SQLite solo profile + loopback 随机端口 + 临时工作目录，
  **不接触生产数据/端口/凭据**。
- 持续混合负载：keep-alive worker 循环发 search / recall / fresh 幂等键写
  （期望 201）/ 同键同体重放（期望 200 `idempotent_noop`）。
- 周期切换：每 `--switch-every` 秒交替执行 switch（blue→green）与 rollback
  （green→blue）；切换前自动把目标槽位（重新）拉起为可晋升 standby。
- 单写者采样：每 20ms 探测健康，**先探候选槽位、再探当前槽位**（避免串行探测
  造成的假双写），记录任一时刻双槽位同时 `read_write + lease held` 的次数。
- 资源采样：gateway 进程 RSS（KB）/ 线程数 / fd 数（Linux `/proc`、macOS `ps -M`
  + `lsof`、FreeBSD `ps -H` + `lsof`/`procstat` 回退），记录 start / peak / end。
- 结束校验：SQLite 终态行数 vs 成功 fresh 写数、幂等键去重与重复 fact、
  sentinel 可读、隔离基线前后对比（可选 `--prod-probe-cmd` 只读探针前后输出须一致）。

常用参数：

```bash
python3 scripts/lightmem_bluegreen_soak.py \
  --soak-seconds 300 --workers 12 --switch-every 15 --op-delay-ms 50 \
  --out /path/to/evidence.json [--json] [--bin-dir DIR] [--keep-work-dir] \
  [--prod-probe-cmd 'read-only probe'] [--compact-transitions]
```

- 退出码：`verdict=GO` → 0；`NO-GO`（判据失败）→ 1；harness 异常 → 2。
- `--soak-seconds` 支持 ≥3600（0.88 正式长跑用）；`--bin-dir` 可复用预构建二进制
  （反证测试用它注入变异 gateway）；`--compact-transitions` 精简 transitions 证据。

## 判据（`evaluate_evidence`）

| 判据 | 通过条件 |
| --- | --- |
| raw 5xx | `raw_5xx == 0` |
| 断连 | `disconnects == 0` |
| 误路由 | `misroutes == 0`（按操作类型期望状态码核对，含幂等重放必须是 200 `idempotent_noop`） |
| 单写者违例 | `single_writer_violations == 0`，且 `both_lease_true == 0`、`both_write_mode_rw == 0` |
| 切换/回滚次数 | `switch_count >= 1` 且 `rollback_count >= 1` |
| 行数一致 | `final_rows == expected_rows == fresh_write_success` |
| 幂等重复 | `idempotency_dups == 0`（重复键/重复 fact 均为 0） |
| 资源无泄漏趋势 | `fd_end - fd_start <= max(8, 50% start)`，`threads_end - threads_start <= max(8, 50% start)`；RSS 仅记录作参考（Go 运行时堆增长属正常） |
| 隔离 | `isolation_baseline.production_touched == false`；若提供 `--prod-probe-cmd` 还要求前后输出一致 |
| 终态可读 | `sentinel_readable_after == true` |

## 本机 5 分钟实跑

- 机器：`laiweilideMacBook-Air.local`，`Darwin 21.6.0 x86_64`（macOS 10.16），Python 3.12.9，
  `go version go1.25.14 darwin/amd64`；开始前 `uptime` load averages `17.34 16.41 11.46`。
- 代码 commit：`20ccc6d27e353e63535a39ee723067743d8c4974`（worktree T-1324；内核源码未改动，
  二进制由该源码构建）。
- 命令：

```bash
python3 scripts/lightmem_bluegreen_soak.py \
  --bin-dir /tmp/t1324-bins \
  --soak-seconds 300 --workers 12 --switch-every 15 --op-delay-ms 50 \
  --out /tmp/t1324-soak-300.json
```

### 原始 JSON 摘要（关键字段，来自 `/tmp/t1324-soak-300.json`）

```json
{
  "task": "T-1324",
  "host": "laiweilideMacBook-Air.local",
  "platform": "macOS-10.16-x86_64-i386-64bit",
  "python": "3.12.9",
  "repo_commit": "20ccc6d27e353e63535a39ee723067743d8c4974",
  "soak_seconds_requested": 300.0,
  "switch_every_s": 15.0,
  "workers": 12,
  "op_delay_ms": 50.0,
  "duration_s": 300.048,
  "total_requests": 4972,
  "raw_5xx": 0,
  "disconnects": 0,
  "misroutes": 0,
  "single_writer_violations": 0,
  "switch_count": 10,
  "rollback_count": 10,
  "rss_start": 10924,
  "rss_peak": 13940,
  "rss_end": 13940,
  "fd_start": 35,
  "fd_peak": 47,
  "fd_end": 11,
  "threads_start": 9,
  "threads_peak": 10,
  "threads_end": 10,
  "final_rows": 1241,
  "expected_rows": 1241,
  "idempotency_dups": 0,
  "sql_stats": {"rows": 1241, "distinct_facts": 1241, "distinct_keys": 1241,
                "dup_facts_count": 0, "dup_keys_count": 0, "duplicate_rows": 0,
                "idempotency_dups": 0},
  "fresh_write_success": 1241,
  "idempotent_replay_noop": 621,
  "idempotent_replay_bad": 0,
  "raw_status_counts": {"200": 3731, "201": 1241},
  "op_counts": {"fresh_write": 1241, "idem_write": 621, "recall": 1245, "search": 1865},
  "transition_errors": [],
  "single_writer_sampling": {"samples": 239, "violations": 0, "both_lease_true": 0,
                             "both_bg_enabled": 0, "both_write_mode_rw": 0,
                             "read_errors": 528, "saw_blue_writer": true,
                             "saw_green_writer": true},
  "sentinel_readable_after": true,
  "isolation_baseline": {"production_touched": false, "ports": "loopback ephemeral",
                         "production_like_paths_before": {".../data/lims.sqlite": {"exists": false},
                                                          "/usr/local/lightmem": {"exists": false}},
                         "production_like_paths_after": {".../data/lims.sqlite": {"exists": false},
                                                         "/usr/local/lightmem": {"exists": false}}},
  "limitations": ["isolated temporary SQLite (solo) profile + loopback ephemeral ports; production data/ports/credentials not touched", "..."],
  "verdict": "GO",
  "verdict_failures": [],
  "elapsed_total_s": 303.767
}
```

说明：

- `raw_status_counts` 只有 200 和 201：201 为 fresh 写；200 为 search/recall 与幂等重放
  （幂等重放 621 次全部返回 `idempotent_noop`）。
- 单写者采样有效样本 239 次，`saw_blue_writer=true` 且 `saw_green_writer=true`，
  双写/双 lease/双后台启用次数均为 0；`read_errors=528` 是切换后旧槽位被停期间探测失败
  被跳过的轮次（非违例）。
- `fd_end=11` 小于 `fd_start=35`：start 在 12 个 keep-alive 连接建立后采样，end 在
  worker 停止、连接关闭后采样；`fd_peak=47` 未超过 start + 阈值，无泄漏趋势。
- 机器在开始前处于较高 load（17.34/16.41/11.46），运行中未做 CPU/内存绑核隔离，
  但 5 分钟内 switch/rollback 20 次全部成功、零失败。

## 测试与反证

```bash
python3 -m pytest -q tests/test_lightmem_bluegreen_soak.py
```

`tests/test_lightmem_bluegreen_soak.py` 覆盖：

1. `test_evaluate_evidence_green_then_red_on_each_criterion`：逐项破坏判据
   （raw 5xx / 断连 / 误路由 / 单写者违例 / switch 次数 / rollback 次数 / 行数 /
   幂等重复 / fd 泄漏 / 线程泄漏 / 无请求 / sentinel 不可读 / 生产被触碰 / 资源采样缺失）
   必须 NO-GO。
2. `test_quick_soak_real_binaries_is_green_and_evidence_complete`：20 秒真实二进制快速
   soak（6 worker、7 秒切换）→ GO，校验证据字段齐全、切换/回滚各 ≥1、写挂起证据
   `write_held_peak>=1`、零 5xx/断连/误路由/违例、行数一致、幂等重复 0、无泄漏趋势、
   隔离成立。
3. `test_anti_proof_broken_write_gate_queue_turns_red`（反证 1）：把 gateway 写门控条件
   改成恒假（写请求在 handoff 期间不再排队，直接打到已 quiesce 的只读槽位）→
   反证 soak 必须 NO-GO 且 `raw_5xx > 0`。
4. `test_anti_proof_removed_rollback_write_gate_turns_red`（反证 2）：只删除 rollback
   路径上的 `CloseWriteGate()`（switch 路径保持正常）→ 回滚窗口写请求打到只读槽位
   → 必须 NO-GO 且 `raw_5xx > 0`。

Go 工具链缺失时真实二进制测试显式 `pytest.skip`（不会伪造 PASS）；本地结果：4 passed
（约 95 秒，含反证构建与两段反证 soak）。

## 局限

- 仅隔离临时 SQLite（solo profile）+ loopback 端口，生产数据/端口/凭据未触碰；
  单机单 gateway 实例，多实例/多活/跨机负载均衡不在本工具覆盖内。
- 旧槽位是同一源码树按 `v1-old` 构建的「旧版本」替身，不是历史发布二进制；
  真实旧版本二进制切换另见 0.88/发布演练记录。
- 负载为混合读/写/幂等重放 + 每 worker 固定间隔，非极限并发压测；机器未绑核。
- 资源采样仅 gateway 进程（RSS KB / 线程 / fd），内核进程不在采样内。
- fd/线程泄漏判据是「end - start <= max(8, 50% start)」，RSS 仅记录作参考；持续增长
  的小幅 RSS/线程趋势需结合更长时段或 pprof 判定。
- 故障注入（坏候选、DB 故障、网络抖动、磁盘满）不在本工具范围。
- 证据绑定本机/commit/本次运行；重建二进制或升级后需重跑。

## 生产隔离说明

工具只写临时工作目录（`tempfile.mkdtemp`，跑完默认删除），端口均为 loopback 临时端口，
TOKEN 为临时生成；隔离基线对生产类路径（仓内 `data/lims.sqlite`、`/usr/local/lightmem`）
前后只读 stat 对比一致，`production_touched=false`。0.88 正式长跑会额外使用
`--prod-probe-cmd` 做前后只读探针（版本/PID/端口/行数）比对。


## 0.88 真机 60 分钟长跑（T-1325）

### 结论

**NO-GO**。0.88（`fb98`，FreeBSD 15.1）隔离克隆上按卡完成 ≥60 分钟真机长跑
（实测 `duration_s=3600.037`，12 workers，每 30s 周期切换，总请求 32185，0 个 raw 5xx /
0 断连 / 0 误路由 / 0 单写者违例，`final_rows=expected_rows=fresh_write_success=8041`，
幂等重复 0，fd/threads 无持续泄漏趋势），但存在两项按卡必须判 NO-GO 的失败：

1. **48/120 次周期切换失败**：全部为 `switch -> green` 的 precheck `old_readyz` 失败
   （37 次 `code=503`，11 次 `code=0`/探针不可达），成功 `switch=36`、`rollback=36`，
   低于 60 分钟 / 每 30 秒计划（约 120 次周期、switch/rollback 各约 60 次）。
   失败集中在 `at_s >= 1410s` 之后且随负载升高变密，`old_healthz/livez` 与
   `candidate_readyz` 均正常，仅 active 旧槽位（blue）`/readyz` 失败。
   基于源码的初步根因（待另开卡复现/修复）：`kernel/health_probe.go` 的 `/readyz`
   读探针预算 2s，`sqliteBackend` 单连接 + 全局 `b.mu` 需与业务串行，在 12 worker
   持续写 + 主机 1min load 10~13 下间歇超出预算 → 503 / 探针超时；rollback
   （green→blue）侧未出现同类失败。
2. **`production_baseline.unchanged=false`（脚本据此判 NO-GO）**：只读探针的
   `ports=` 过滤（`workbuddy` 且 `^lightmem`）在 after 采样时把 soak 自身临时 gateway
   的 loopback 端口 `lightmem-g 127.0.0.1:35119;lightmem-g 127.0.0.1:55588;`
   一并计入；**生产实际未被触碰**（版本 `99f3c6b...`、pidfile `16253/13344`、实际进程
   `13345/16254`、生产端口 `18443/18444`、`rows_total=511` 及按 kind 分布在 before/after
   完全一致；soak 结束后重新执行探针，ports 行已恢复与 before 一致）。
   另：evidence 中 `kernel_sha256/mcp_sha256` 两行为空是受限 PATH 下 `sha256sum`
   不可用所致（soak 后复查补齐哈希），不影响版本/PID/端口/行数比对。

按任务卡要求，不改阈值、不用短跑冒充、不跳过失败项；证据与根因如实记录，修复后重跑。

### 运行环境与命令

- 机器：`FreeBSD fb98 15.1-RELEASE-p1 FreeBSD 15.1-RELEASE-p1 releng/15.1-n283582-0f691888dc56 GENERIC amd64`，
  12 CPU；Python 3.12.13；`go version go1.25.14 freebsd/amd64`。
- 主机 load：启动时 1min/5min/15min = `8.66, 9.52, 9.34`；运行中观测峰值 `10.89, 13.66, 12.59`（12:25）；
  结束时 `9.26, 10.83, 11.54`（宿主机上同时存在其他用户旧 eval 进程，属共享高负载环境）。
- 隔离克隆：`/tmp/lims-soak-t1325-20261226`（`git clone --no-hardlinks /home/skywalk/dswork/lightmem`，
  取 `task/T-1324`，HEAD=`d120e5c5cecd9d6753779cebc436992cacd4b80d`，含 main 与 T-1324 soak 脚本）。
- 时间：UTC `2026-12-26T03:34:17Z` 启动构建 → `11:38:12` 本地 stack ready 开始流量 →
  `2026-12-26T04:38:22Z`（本地 12:38:22）落盘证据；`duration_s=3600.037`，`elapsed_total_s=3842.54`。
- 命令（0.88 上 nohup 后台执行，日志 `soak.log`）：

```bash
cd /tmp/lims-soak-t1325-20261226 && env PATH=/usr/local/bin:/usr/bin:/bin \
  GOMODCACHE=/home/workbuddy/go/pkg/mod GOPROXY=off \
  GOCACHE=/tmp/lims-soak-t1325-20261226/.gocache HOME=/home/workbuddy \
  /usr/local/bin/python3.12 scripts/lightmem_bluegreen_soak.py \
  --soak-seconds 3600 --workers 12 --switch-every 30 --compact-transitions \
  --prod-probe-cmd "sh /tmp/lims-soak-t1325-20261226/prod_probe.sh" \
  --out /tmp/lims-soak-t1325-20261226/evidence.json --json \
  --work-dir /tmp/lims-soak-t1325-20261226/work --keep-work-dir
```

- 退出码：nohup 后台启动未直接捕获 shell 退出码；evidence `verdict=NO-GO` 按工具约定应为 1（未直接观测）。
- 产物 sha256（`work/bin/`，`--keep-work-dir` 保留后计算）：
  - `lightmem-gateway`：`18e2927a036c75eaa2154d7563622d8b5ff1e441aafc58114d178dcf039967bd`
  - `kernel-old`：`eefadec023e8e3898da91ca07a3405f216227542abb3e00ebae50d33ba0d74c3`
  - `kernel-new`：`f7ccc3339c0df4e1303cbce2c7b7d6dd41ad8cef252c4370e004308fae90e166`

### 关键指标（来自 evidence.json）

| 指标 | 值 |
| --- | --- |
| duration_s / total_requests | 3600.037 / 32185 |
| raw_5xx / disconnects / misroutes | 0 / 0 / 0 |
| single_writer_violations | 0（samples=1012，both_lease_true=0，both_bg_enabled=0，both_write_mode_rw=0，saw_blue_writer=true，saw_green_writer=true） |
| switch_count / rollback_count / error | 36 / 36 / 48（总 120 次尝试；48 次均 `switch -> green` precheck `old_readyz` 失败：37×503、11×code=0） |
| 请求状态码 | 200: 24144，201: 8041（仅 200/201） |
| op_counts | fresh_write=8041，idem_write=4026，recall=8052，search=12066 |
| final_rows / expected_rows / fresh_write_success | 8041 / 8041 / 8041 |
| idempotency_dups / idempotent_replay_bad / noop | 0 / 0 / 4026 |
| RSS（KB）起/峰/终 | 16872 / 20352 / 20352（仅参考） |
| fd 起/峰/终 | 33 / 46 / 21（end-start=-12，判据阈值 16，通过） |
| threads 起/峰/终 | 11 / 17 / 17（end-start=6，判据阈值 8，通过） |
| sentinel_readable_after | true |
| isolation_baseline.production_touched | false（`data/lims.sqlite` 不存在，`/usr/local/lightmem` stat 前后一致） |
| production_baseline.unchanged | **false**（仅 ports 行多出 soak 自身 loopback gateway；详见上文根因） |
| evidence.verdict / verdict_failures | NO-GO / `["production baseline changed during soak (production_baseline.unchanged != true)"]` |

### 判据与工程发现

1. **切换可靠性**：高负载下 `blue`（active，v1-old）`/readyz` 间歇 503/不可达导致 switch
   precheck 拒绝；rollback 全员成功（36/36），过程中无 5xx / 断连 / 误路由 / 双写，说明
   故障被 precheck 拦住未影响流量，但切换成功率（36/84≈42.9%）不满足 ≥60 分钟长跑验收，
   需排查 `/readyz` 2s 预算与 SQLite 单锁争用（或提高预算/异步缓存/隔离探测连接）后重跑。
2. **soak 脚本判据缺口**：`scripts/lightmem_bluegreen_soak.py::evaluate_evidence` 未把
   `transition_errors` 与计划切换次数纳入失败判据；本次只因 production_baseline 失败才
   输出 NO-GO，若修正探针口径会漏报“48 次切换失败、仅 36/36 次切换”。建议另开卡把
   `transition_errors==[]`、`switch_count/rollback_count >= 计划值` 纳入判据。
3. **只读探针口径**：`prod_probe.sh` 的 `ports/procs` 过滤应只匹配 `/usr/local/lightmem/`
   二进制/非 loopback 端口（或排除 127.0.0.1 临时端口），并显式提供 `sha256sum` 绝对路径；
   本次证据按原样保留，未篡改。

### 证据 fixture（供 `tests/test_lightmem_bluegreen_soak_results.py` 校验）

原始 `evidence.json` 为 623967 字节，保留在 0.88 运行目录
`/tmp/lims-soak-t1325-20261226/evidence.json`（sha256 `0ee1a952ea79b508a5eb590beccfc916c3be17be9597902d89dc2b6fc82d212d`）。
下方 fixture 是其**忠实投影**：除 `transitions/transition_errors` 聚合为 `transitions_summary`
外其余字段原值保留；不含任何凭据/密码/token。

<!-- T-1325-EVIDENCE:START -->
```json
{
  "command": "scripts/lightmem_bluegreen_soak.py --soak-seconds 3600 --workers 12 --switch-every 30 --compact-transitions --prod-probe-cmd sh /tmp/lims-soak-t1325-20261226/prod_probe.sh --out /tmp/lims-soak-t1325-20261226/evidence.json --json --work-dir /tmp/lims-soak-t1325-20261226/work --keep-work-dir",
  "disconnects": 0,
  "duration_s": 3600.037,
  "elapsed_total_s": 3842.54,
  "expected_rows": 8041,
  "fd_end": 21,
  "fd_peak": 46,
  "fd_start": 33,
  "final_rows": 8041,
  "fresh_write_success": 8041,
  "generated_at": "2026-12-26T12:38:22+0800",
  "go_version": "go version go1.25.14 freebsd/amd64",
  "host": "fb98",
  "idempotency_dups": 0,
  "idempotent_replay_bad": 0,
  "idempotent_replay_noop": 4026,
  "isolation_baseline": {
    "ports": "loopback ephemeral",
    "production_like_paths_after": {
      "/tmp/lims-soak-t1325-20261226/data/lims.sqlite": {
        "exists": false
      },
      "/usr/local/lightmem": {
        "exists": true,
        "mtime_ns": 1798100340003011000,
        "size": 10
      }
    },
    "production_like_paths_before": {
      "/tmp/lims-soak-t1325-20261226/data/lims.sqlite": {
        "exists": false
      },
      "/usr/local/lightmem": {
        "exists": true,
        "mtime_ns": 1798100340003011000,
        "size": 10
      }
    },
    "production_touched": false,
    "work_dir": "/tmp/lims-soak-t1325-20261226/work"
  },
  "limitations": [
    "isolated temporary SQLite (solo) profile + loopback ephemeral ports; production data/ports/credentials not touched",
    "single host, single gateway instance; multi-active / multi-instance / cross-host load balancing not covered",
    "real binaries built from this tree's current HEAD; old slot is the same source built with version v1-old (build-version stand-in, not a historical release)",
    "load shape: mixed search/recall/fresh write/idempotent replay with per-op delay; not an extreme-concurrency stress test",
    "transitions are scheduled by wall-clock period; the last partial period may not include a transition",
    "resource sampling is the gateway process only (RSS in KB, threads, open fds); kernel processes not sampled here",
    "fd/thread leak criterion: end - start <= max(8, 50% of start); RSS is informational (Go runtime heap growth is expected)",
    "fault injection (bad candidate, DB failure, network jitter, disk full) is out of scope for this soak",
    "evidence is bound to this host/commit/run; rerun after rebuild or upgrade"
  ],
  "misroutes": 0,
  "op_counts": {
    "fresh_write": 8041,
    "idem_write": 4026,
    "recall": 8052,
    "search": 12066
  },
  "op_delay_ms": 50.0,
  "platform": "FreeBSD-15.1-RELEASE-p1-amd64-64bit-ELF",
  "production_baseline": {
    "after": {
      "rc": 0,
      "stdout": "kernel_sha256=\nmcp_sha256=\npidfile_kernel_pid=16253\npidfile_mcp_pid=13344\nprocs=workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel;\nports=lightmem-g 127.0.0.1:35119;lightmem-g 127.0.0.1:55588;lightmem-k *:18443;lightmem-m *:18444;\nhealthz=status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z\nmcp_healthz=service=lightmem-mcp status=ok upstream_status=ok version=0.2.0\nrows_total=511\nrows_by_kind==10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
      "stdout_sha256": "16d56fac45e3413719fb49f87aa4cb54d872c8f6a0424f62d1d44069c65a20e8"
    },
    "before": {
      "rc": 0,
      "stdout": "kernel_sha256=\nmcp_sha256=\npidfile_kernel_pid=16253\npidfile_mcp_pid=13344\nprocs=workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel;\nports=lightmem-k *:18443;lightmem-m *:18444;\nhealthz=status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z\nmcp_healthz=service=lightmem-mcp status=ok upstream_status=ok version=0.2.0\nrows_total=511\nrows_by_kind==10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
      "stdout_sha256": "9335e8fb30c6e16bea9d5302da0f0c307bf9ad6aa03293f13ccd51ecff32da91"
    },
    "probe_cmd": "sh /tmp/lims-soak-t1325-20261226/prod_probe.sh",
    "unchanged": false
  },
  "python": "3.12.13",
  "raw_5xx": 0,
  "raw_status_counts": {
    "200": 24144,
    "201": 8041
  },
  "repo_commit": "d120e5c5cecd9d6753779cebc436992cacd4b80d",
  "rollback_count": 36,
  "rss_end": 20352,
  "rss_peak": 20352,
  "rss_start": 16872,
  "sentinel_readable_after": true,
  "single_writer_sampling": {
    "both_bg_enabled": 0,
    "both_lease_true": 0,
    "both_write_mode_rw": 0,
    "read_errors": 4565,
    "samples": 1012,
    "saw_blue_writer": true,
    "saw_green_writer": true,
    "valid_samples": 1012,
    "violation_examples": [],
    "violations": 0
  },
  "single_writer_violations": 0,
  "soak_seconds_requested": 3600.0,
  "sql_stats": {
    "distinct_facts": 8041,
    "distinct_keys": 8041,
    "dup_facts_count": 0,
    "dup_keys_count": 0,
    "duplicate_rows": 0,
    "idempotency_dups": 0,
    "rows": 8041
  },
  "switch_count": 36,
  "switch_every_s": 30.0,
  "task": "T-1324",
  "threads_end": 17,
  "threads_peak": 17,
  "threads_start": 11,
  "total_requests": 32185,
  "transitions_summary": {
    "error": 48,
    "error_at_s": [
      1410.0,
      1620.0,
      1650.0,
      1680.0,
      1770.0,
      1860.0,
      1890.001,
      1920.0,
      1950.0,
      1980.0,
      2010.0,
      2100.0,
      2130.0,
      2160.0,
      2250.0,
      2280.0,
      2490.0,
      2520.019,
      2550.0,
      2580.0,
      2610.0,
      2700.0,
      2730.0,
      2760.0,
      2790.0,
      2820.0,
      2850.0,
      2880.0,
      2910.0,
      3000.0,
      3030.0,
      3060.0,
      3090.0,
      3120.0,
      3150.0,
      3180.0,
      3270.0,
      3300.0,
      3330.0,
      3360.0,
      3390.0,
      3420.0,
      3450.0,
      3480.0,
      3510.0,
      3540.0,
      3570.0,
      3600.0
    ],
    "error_message_template": "RuntimeError: switch to green failed: HTTP 409 {'code': 'E_PRECHECK_FAILED', 'error': 'switch precheck failed: old_readyz: code=503' ...} / code=0 (unreachable)",
    "errors_by_reason": {
      "old_readyz_503": 37,
      "old_readyz_unreachable": 11
    },
    "ok": {
      "rollback": 36,
      "switch": 36
    },
    "ok_duration_s_min_max": [
      0.904,
      9.752
    ],
    "success_at_s": [
      30.0,
      60.0,
      90.0,
      120.0,
      150.0,
      180.0,
      210.002,
      240.001,
      270.0,
      300.0,
      330.0,
      360.0,
      390.0,
      420.001,
      450.0,
      480.0,
      510.0,
      540.0,
      570.0,
      600.0,
      630.0,
      660.0,
      690.0,
      720.0,
      750.0,
      780.0,
      810.0,
      840.0,
      870.0,
      900.0,
      930.0,
      960.0,
      990.0,
      1020.0,
      1050.0,
      1080.001,
      1110.0,
      1140.014,
      1170.0,
      1200.0,
      1230.0,
      1260.0,
      1290.0,
      1320.0,
      1350.0,
      1380.0,
      1440.0,
      1470.0,
      1500.0,
      1530.0,
      1560.0,
      1590.0,
      1710.0,
      1740.0,
      1800.0,
      1830.0,
      2040.0,
      2070.0,
      2190.0,
      2220.001,
      2310.0,
      2340.0,
      2370.0,
      2400.0,
      2430.157,
      2460.0,
      2640.0,
      2670.0,
      2940.0,
      2970.006,
      3210.0,
      3240.0
    ],
    "total_attempts": 120
  },
  "verdict": "NO-GO",
  "verdict_failures": [
    "production baseline changed during soak (production_baseline.unchanged != true)"
  ],
  "work_dir": "/tmp/lims-soak-t1325-20261226/work",
  "workers": 12
}
```
<!-- T-1325-EVIDENCE:END -->

<!-- T-1325-META:START -->
```json
{
  "acceptance_verdict": "NO-GO",
  "acceptance_verdict_reasons": [
    "48/120 次周期切换失败（全部为 switch -> green 的 precheck old_readyz 失败：37 次 code=503、11 次 code=0/不可达），成功 switch=36、rollback=36，低于 60 分钟/30 秒计划的各约 60 次",
    "production_baseline.unchanged=false（脚本据此判 NO-GO）；根因是只读探针 ports/procs 过滤过宽，把 soak 自身临时 gateway 的 loopback 端口 35119/55588 计入 after 采样，非生产实际变更（版本/PID/端口/行数/行分布前后一致，soak 结束再采样已恢复与 before 一致）"
  ],
  "artifact_sha256": {
    "kernel-new": "f7ccc3339c0df4e1303cbce2c7b7d6dd41ad8cef252c4370e004308fae90e166",
    "kernel-old": "eefadec023e8e3898da91ca07a3405f216227542abb3e00ebae50d33ba0d74c3",
    "lightmem-gateway": "18e2927a036c75eaa2154d7563622d8b5ff1e441aafc58114d178dcf039967bd"
  },
  "end_loadavg": "load averages: 9.26, 10.83, 11.54",
  "exit_code": null,
  "exit_code_note": "nohup 后台启动未捕获 shell 退出码；evidence verdict=NO-GO 按工具约定应返回 1，未直接观测",
  "finished_at_utc": "2026-12-26T04:38:22Z",
  "fixture_projection": [
    "保留 evidence 除 transitions/transition_errors 外的全部字段原值",
    "transitions/transition_errors 聚合为 transitions_summary：总尝试 120、成功 switch/rollback 计数、失败计数与原因分类、成功/失败 at_s 列表、成功耗时区间",
    "原始 623967 字节 evidence.json 保留在 0.88 运行目录，sha256 已记录"
  ],
  "go_version": "go version go1.25.14 freebsd/amd64",
  "harness_gap": "scripts/lightmem_bluegreen_soak.py::evaluate_evidence 未把 transition_errors 与计划切换次数纳入判据；若仅修正探针口径会误判 GO（即使 48 次切换失败、次数仅 36/36）",
  "host": "fb98",
  "ncpu": 12,
  "observed_peak_loadavg": "10.89, 13.66, 12.59 (12:25 local)",
  "platform": "FreeBSD-15.1-RELEASE-p1-amd64-64bit-ELF",
  "prod_probe_after_sha256": "16d56fac45e3413719fb49f87aa4cb54d872c8f6a0424f62d1d44069c65a20e8",
  "prod_probe_before_sha256": "9335e8fb30c6e16bea9d5302da0f0c307bf9ad6aa03293f13ccd51ecff32da91",
  "prod_probe_notes": "evidence 中 kernel_sha256/mcp_sha256 两行为空：soak 启动 env 的受限 PATH 下 probe 内 sha256sum 不可用；不影响版本/PID/端口/行数基线比对，soak 后复查时补齐了哈希",
  "prod_probe_recheck_after_soak": "soak 进程退出后重新执行同一只读探针：ports 行恢复为 lightmem-k *:18443;lightmem-m *:18444;，版本 99f3c6b77b2a861b34e22c28305e49a3642998c3、pidfile 16253/13344、实际进程 13345/16254、rows_total=511 与 before 一致",
  "python_version": "Python 3.12.13",
  "raw_evidence_bytes": 623967,
  "raw_evidence_file": "/tmp/lims-soak-t1325-20261226/evidence.json",
  "raw_evidence_sha256": "0ee1a952ea79b508a5eb590beccfc916c3be17be9597902d89dc2b6fc82d212d",
  "resources_reported": {
    "fds": [
      33,
      46,
      21
    ],
    "rss_kb": [
      16872,
      20352,
      20352
    ],
    "threads": [
      11,
      17,
      17
    ]
  },
  "run_id": "T-1325",
  "script_verdict": "NO-GO",
  "soak_command": "cd /tmp/lims-soak-t1325-20261226 && env PATH=/usr/local/bin:/usr/bin:/bin GOMODCACHE=/home/workbuddy/go/pkg/mod GOPROXY=off GOCACHE=/tmp/lims-soak-t1325-20261226/.gocache HOME=/home/workbuddy /usr/local/bin/python3.12 scripts/lightmem_bluegreen_soak.py --soak-seconds 3600 --workers 12 --switch-every 30 --compact-transitions --prod-probe-cmd \"sh /tmp/lims-soak-t1325-20261226/prod_probe.sh\" --out /tmp/lims-soak-t1325-20261226/evidence.json --json --work-dir /tmp/lims-soak-t1325-20261226/work --keep-work-dir",
  "soak_log_sha256": "51a859813a9eb6b1fb54b415378297b75b2d6db0d607be25780eb096c35a2dc2",
  "start_loadavg": "load averages: 8.66, 9.52, 9.34",
  "started_at_utc": "2026-12-26T03:34:17Z",
  "uname": "FreeBSD fb98 15.1-RELEASE-p1 FreeBSD 15.1-RELEASE-p1 releng/15.1-n283582-0f691888dc56 GENERIC amd64",
  "verdict": "NO-GO"
}
```
<!-- T-1325-META:END -->

## 0.88 真机 60 分钟复验（T-1345）

### 结论

**GO**。T-1343 修复 `/readyz` 高负载可用性、T-1344 修正 soak 判据与只读探针后，0.88（`fb98`，FreeBSD 15.1）隔离克隆上基于 main `883ecd0` 按卡重跑 ≥60 分钟真机长跑（实测 `duration_s=3600.5`，12 workers，每 30s 周期切换，总请求 31658）：**120/120 次周期切换全部成功**（switch 60/60、rollback 60/60、`transition_errors=[]`），0 个 raw 5xx / 0 断连 / 0 误路由 / 0 单写者违例，`final_rows=expected_rows=fresh_write_success=7913`，幂等重复 0，fd/threads 无持续泄漏趋势，`production_baseline.unchanged=true`（生产只读探针哈希非空、端口仅生产 18443/18444、前后逐字段一致），脚本与按卡验收均判 **GO**。

- 对比 T-1325：同样的 12 workers / 30s 切换 / 60 分钟负载下，旧实现 48/120 次 `switch -> green` precheck `old_readyz` 失败（37×503、11×不可达），本次 0 次失败；失败根因（`/readyz` 探针与业务抢 SQLite 单连接 + 全局锁）已由 T-1343 的只读探针连接修复。
- 判据缺口已闭合：T-1344 把 `transition_errors` 与计划切换次数纳入 `evaluate_evidence`，并新增随仓只读探针 `scripts/lightmem_prod_probe.sh`（`/usr/local/lightmem/` 前缀、排除 loopback 端口、sha256 多重回退），本次基线比对不再出现 T-1325 的 loopback 临时端口误报。

### 上游修复对照

- **T-1343（`fb113c2`，已合入 main）**：`/readyz` 高负载不可用修复。`kernel/backend_sqlite.go` 增加探针专用只读连接 `probeDB`（`sqliteReadOnlyDSN`：`file:` URI + `mode=ro` + `query_only(1)` + `busy_timeout`），`/readyz` 读探针 `probeReadiness` 不再与业务抢 SQLite 单连接与全局 `b.mu`；`kernel/health_probe.go` 的 sqlite 分支改走该只读连接；新增 `kernel/health_probe_load_test.go` 高负载回归（20k 行、12 worker、5s 压测：旧实现探针阻塞 8.83s、仅 1 次采样、4/84 个非 200；修复后 0.88 实测 462 次采样全过、max 4.0ms）。
- **T-1344（`883ecd0`，已合入 main）**：soak 判据与工具缺口修复。`evaluate_evidence` 纳入 `transition_errors`（非空即 NO-GO）与计划切换次数达成（`planned_transitions=floor(soak_seconds_requested/switch_every_s)`，switch=ceil(n/2)、rollback=floor(n/2)，未达计划值即 NO-GO），并输出 `verdict_failures`；新增只读探针 `scripts/lightmem_prod_probe.sh`（进程仅认 `/usr/local/lightmem/` 前缀、端口排除 loopback、sha256 依次回退 绝对路径 sha256sum → PATH sha256sum → shasum → python hashlib），`compare_prod_probe` 按规范形比对 before/after，端口/procs 过滤与探针同口径；evidence 增量字段保持向后兼容。

### 运行环境与命令

- 机器：`FreeBSD fb98 15.1-RELEASE-p1 FreeBSD 15.1-RELEASE-p1 releng/15.1-n283582-0f691888dc56 GENERIC amd64`，12 CPU；`Python 3.12.13`；`go version go1.25.14 freebsd/amd64`。
- 主机 load（共享高负载环境）：启动时 `11:10PM  up 33 days, 11:24, 4 users, load averages: 8.56, 8.74, 8.97`；运行中观测峰值 `load averages: 15.81, 12.78, 11.85 (2026-12-26T16:00:36Z)`（每分钟采样 61 次）；结束时 `12:14AM  up 33 days, 12:28, 4 users, load averages: 11.05, 12.06, 12.12`。
- 隔离克隆：`/tmp/lims-soak-t1345-20261226/repo`（`git clone /home/skywalk/dswork/lightmem` 后 checkout `883ecd026ebe9c9da5e4fb1f20a6e7e660ae3c82`，即 T-1344 合入后的 main）；独立临时 SQLite 与 loopback 临时端口，不触碰生产。
- 时间：UTC `2026-12-26T15:10:53Z` 启动（本地 23:10:53）→ 构建后开始流量 → `2026-12-26T16:12:44Z` 落盘证据；`duration_s=3600.5`，`elapsed_total_s=3703.697`。
- 短跑烟测（150s/12 workers/每 15s 切换，`--out smoke-evidence.json`）：verdict=GO、switch/rollback=5/5（计划 5/5）、transition_errors=[]、raw_5xx=0、final_rows=expected_rows=1570、total_requests=6283、production_baseline.unchanged=True、raw_stdout_equal=True。
- 命令（0.88 上 nohup 后台执行，日志 `soak.log`）：

```bash
cd /tmp/lims-soak-t1345-20261226/repo && env PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin GOMODCACHE=/home/workbuddy/go/pkg/mod GOPROXY=off GOCACHE=/tmp/lims-t1344-verify/.gocache HOME=/home/workbuddy TMPDIR=/tmp/lims-soak-t1345-20261226/.tmp /usr/local/bin/python3.12 scripts/lightmem_bluegreen_soak.py --soak-seconds 3600 --workers 12 --switch-every 30 --compact-transitions --prod-probe-cmd "sh /tmp/lims-soak-t1345-20261226/repo/scripts/lightmem_prod_probe.sh" --out /tmp/lims-soak-t1345-20261226/evidence.json --json --work-dir /tmp/lims-soak-t1345-20261226/work --keep-work-dir
```

- 退出码：`0`（nohup 后台包装脚本捕获：evidence 落盘后 echo $? > rc.txt，rc=0（与 evidence.verdict=GO 一致））。
- 产物 sha256（`work/bin/`，`--keep-work-dir` 保留后计算）：
  - `lightmem-gateway`：`038e6df38152fa940b409f5f4d22a98c9ade81386c0c6bddfc5695b991f6a6ac`
  - `kernel-old`：`4ce8cbc05e3d1594daaf1140c9e8320e595489835396e816d95ba907524333da`
  - `kernel-new`：`d18337443e8ff92d400c376ea9a4b11d18e441ba1c0b41c18812a920bfeb5782`

### 关键指标（来自 evidence.json）

| 指标 | 值 |
| --- | --- |
| duration_s / total_requests | 3600.5 / 31658 |
| raw_5xx / disconnects / misroutes | 0 / 0 / 0 |
| single_writer_violations | 0（samples=21519，valid_samples=21519，both_lease_true=0，both_write_mode_rw=0，saw_blue_writer=true，saw_green_writer=true） |
| 周期切换尝试 / 成功 / 失败 | 120 / switch 60 + rollback 60 / 0 |
| 计划切换（60 分钟 / 30s） | planned_transitions=120，planned_switch=60，planned_rollback=60 |
| transition_errors | `[]` |
| 请求状态码 | 200: 23745，201: 7913（仅 200/201） |
| op_counts | fresh_write=7913，idem_write=3957，recall=7916，search=11872 |
| final_rows / expected_rows / fresh_write_success | 7913 / 7913 / 7913 |
| idempotency_dups / idempotent_replay_bad / noop | 0 / 0 / 3957 |
| SQL 一致性 | rows=7913，dup_facts_count=0，dup_keys_count=0，duplicate_rows=0 |
| RSS（KB）起/峰/终 | 16356 / 20992 / 20996（仅参考） |
| fd 起/峰/终 | 32 / 46 / 9（end-start=-23，判据阈值 16） |
| threads 起/峰/终 | 14 / 17 / 17（end-start=3，判据阈值 8） |
| sentinel_readable_after | true |
| isolation_baseline.production_touched | false（`data/lims.sqlite` 不存在；`/usr/local/lightmem` stat 前后一致；ports=`loopback ephemeral`） |
| production_baseline.unchanged / changed_fields / raw_stdout_equal | True / `[]` / True |
| 生产只读探针（before==after） | kernel_sha256=`56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842`；mcp_sha256=`92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46`；ports=`lightmem-k *:18443;lightmem-m *:18444;`；pidfile 16253/13344；rows_total=511；healthz version=99f3c6b77b2a861b34e22c28305e49a3642998c3 |
| evidence.verdict / verdict_failures | GO / `[]` |

### 判据前后对照（T-1325 → T-1345）

| 判据 | T-1325（旧实现/旧判据） | T-1345（T-1343 + T-1344 后） |
| --- | --- | --- |
| 60 分钟持续时间 | 3600.037s（过） | 3600.5s（过） |
| 周期切换成功/计划 | 36+36 / 120 尝试，error 48（未达计划 60/60） | 60+60 / 120 尝试，error 0；planned 60/60 |
| transition_errors 判据 | 旧 `evaluate_evidence` 未纳入（漏报缺口） | 非空即 NO-GO，本次 `[]` |
| 计划达成判据 | 旧判据未纳入 | switch_count==planned_switch_count 且 rollback_count==planned_rollback_count，本次 60/60、60/60 |
| 流量质量 | 0 5xx / 0 断连 / 0 误路由 / 0 单写者违例 | 0 / 0 / 0 / 0 |
| 生产基线只读探针 | unchanged=false（旧探针把 soak 自身 loopback 临时端口计入；sha256 为空） | unchanged=True（新探针：前缀过滤 + 排除 loopback + sha256 回退；哈希非空、前后逐字段一致） |
| 脚本 verdict | NO-GO（仅因 baseline 误报） | GO（verdict_failures=`[]`） |

### 未测边界

- 隔离临时 SQLite solo profile + loopback 临时端口；未触碰生产数据、生产端口与生产凭据。
- 单主机、单 gateway 实例；未覆盖多活/多实例/跨主机负载均衡。
- old slot 为同源码以 `v1-old` 构建的占位版本，非历史线上发布物。
- 负载形态为混合 search/recall/fresh write/idempotent replay（每操作 50ms 延迟），非极限并发压测；未含故障注入（坏候选、DB 故障、网络抖动、磁盘满）。
- 切换由墙钟周期调度；最后一个不完整周期可能不含切换（本次实测 120 次尝试 = 计划 120）。
- 资源采样仅 gateway 进程（RSS KB、threads、open fds）；证据绑定本次主机/commit/运行，重建或升级后需重跑。

### 证据 fixture（供 `tests/test_lightmem_bluegreen_soak_results.py` 校验）

原始 `evidence.json` 为 81248 字节，保留在 0.88 运行目录
`/tmp/lims-soak-t1345-20261226/evidence.json`（sha256 `3fd6adc11af8790bd53c43f026a243054bd493eb54fffb59ef24c3402d31fcfc`）。
下方 fixture 是其**忠实投影**：除 `transitions` 聚合为 `transitions_summary`
外其余字段原值保留；不含任何凭据/密码/token。

<!-- T-1345-EVIDENCE:START -->
```json
{
  "command": "scripts/lightmem_bluegreen_soak.py --soak-seconds 3600 --workers 12 --switch-every 30 --compact-transitions --prod-probe-cmd sh /tmp/lims-soak-t1345-20261226/repo/scripts/lightmem_prod_probe.sh --out /tmp/lims-soak-t1345-20261226/evidence.json --json --work-dir /tmp/lims-soak-t1345-20261226/work --keep-work-dir",
  "disconnects": 0,
  "duration_s": 3600.5,
  "elapsed_total_s": 3703.697,
  "expected_rows": 7913,
  "fd_end": 9,
  "fd_peak": 46,
  "fd_start": 32,
  "final_rows": 7913,
  "fresh_write_success": 7913,
  "generated_at": "2026-12-27T00:12:44+0800",
  "go_version": "go version go1.25.14 freebsd/amd64",
  "host": "fb98",
  "idempotency_dups": 0,
  "idempotent_replay_bad": 0,
  "idempotent_replay_noop": 3957,
  "isolation_baseline": {
    "ports": "loopback ephemeral",
    "production_like_paths_after": {
      "/tmp/lims-soak-t1345-20261226/repo/data/lims.sqlite": {
        "exists": false
      },
      "/usr/local/lightmem": {
        "exists": true,
        "mtime_ns": 1798100340003011000,
        "size": 10
      }
    },
    "production_like_paths_before": {
      "/tmp/lims-soak-t1345-20261226/repo/data/lims.sqlite": {
        "exists": false
      },
      "/usr/local/lightmem": {
        "exists": true,
        "mtime_ns": 1798100340003011000,
        "size": 10
      }
    },
    "production_touched": false,
    "work_dir": "/tmp/lims-soak-t1345-20261226/work"
  },
  "limitations": [
    "isolated temporary SQLite (solo) profile + loopback ephemeral ports; production data/ports/credentials not touched",
    "single host, single gateway instance; multi-active / multi-instance / cross-host load balancing not covered",
    "real binaries built from this tree's current HEAD; old slot is the same source built with version v1-old (build-version stand-in, not a historical release)",
    "load shape: mixed search/recall/fresh write/idempotent replay with per-op delay; not an extreme-concurrency stress test",
    "transitions are scheduled by wall-clock period; the last partial period may not include a transition",
    "resource sampling is the gateway process only (RSS in KB, threads, open fds); kernel processes not sampled here",
    "fd/thread leak criterion: end - start <= max(8, 50% of start); RSS is informational (Go runtime heap growth is expected)",
    "fault injection (bad candidate, DB failure, network jitter, disk full) is out of scope for this soak",
    "evidence is bound to this host/commit/run; rerun after rebuild or upgrade"
  ],
  "misroutes": 0,
  "op_counts": {
    "fresh_write": 7913,
    "idem_write": 3957,
    "recall": 7916,
    "search": 11872
  },
  "op_delay_ms": 50.0,
  "planned_rollback_count": 60,
  "planned_switch_count": 60,
  "planned_transitions": 120,
  "platform": "FreeBSD-15.1-RELEASE-p1-amd64-64bit-ELF",
  "production_baseline": {
    "after": {
      "rc": 0,
      "stdout": "kernel_sha256=56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842\nmcp_sha256=92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46\npidfile_kernel_pid=16253\npidfile_mcp_pid=13344\nprocs=workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel;\nports=lightmem-k *:18443;lightmem-m *:18444;\nhealthz=status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z\nmcp_healthz=service=lightmem-mcp status=ok upstream_status=ok version=0.2.0\nrows_total=511\nrows_by_kind==10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
      "stdout_sha256": "a4e60ed0ad8fec3a11d47b8b03775a2cd6690cfff2b349dfc27b059a187c0707"
    },
    "before": {
      "rc": 0,
      "stdout": "kernel_sha256=56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842\nmcp_sha256=92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46\npidfile_kernel_pid=16253\npidfile_mcp_pid=13344\nprocs=workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel;\nports=lightmem-k *:18443;lightmem-m *:18444;\nhealthz=status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z\nmcp_healthz=service=lightmem-mcp status=ok upstream_status=ok version=0.2.0\nrows_total=511\nrows_by_kind==10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
      "stdout_sha256": "a4e60ed0ad8fec3a11d47b8b03775a2cd6690cfff2b349dfc27b059a187c0707"
    },
    "changed_fields": [],
    "normalized_after": {
      "healthz": "status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z",
      "kernel_sha256": "56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842",
      "mcp_healthz": "service=lightmem-mcp status=ok upstream_status=ok version=0.2.0",
      "mcp_sha256": "92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46",
      "pidfile_kernel_pid": "16253",
      "pidfile_mcp_pid": "13344",
      "ports": "lightmem-k *:18443;lightmem-m *:18444",
      "procs": "workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel",
      "rows_by_kind": "=10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
      "rows_total": "511"
    },
    "normalized_before": {
      "healthz": "status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z",
      "kernel_sha256": "56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842",
      "mcp_healthz": "service=lightmem-mcp status=ok upstream_status=ok version=0.2.0",
      "mcp_sha256": "92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46",
      "pidfile_kernel_pid": "16253",
      "pidfile_mcp_pid": "13344",
      "ports": "lightmem-k *:18443;lightmem-m *:18444",
      "procs": "workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel",
      "rows_by_kind": "=10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
      "rows_total": "511"
    },
    "probe_cmd": "sh /tmp/lims-soak-t1345-20261226/repo/scripts/lightmem_prod_probe.sh",
    "raw_stdout_equal": true,
    "unchanged": true
  },
  "python": "3.12.13",
  "raw_5xx": 0,
  "raw_status_counts": {
    "200": 23745,
    "201": 7913
  },
  "repo_commit": "883ecd026ebe9c9da5e4fb1f20a6e7e660ae3c82",
  "rollback_count": 60,
  "rss_end": 20996,
  "rss_peak": 20992,
  "rss_start": 16356,
  "sentinel_readable_after": true,
  "single_writer_sampling": {
    "both_bg_enabled": 0,
    "both_lease_true": 0,
    "both_write_mode_rw": 0,
    "read_errors": 142407,
    "samples": 21519,
    "saw_blue_writer": true,
    "saw_green_writer": true,
    "valid_samples": 21519,
    "violation_examples": [],
    "violations": 0
  },
  "single_writer_violations": 0,
  "soak_seconds_requested": 3600.0,
  "sql_stats": {
    "distinct_facts": 7913,
    "distinct_keys": 7913,
    "dup_facts_count": 0,
    "dup_keys_count": 0,
    "duplicate_rows": 0,
    "idempotency_dups": 0,
    "rows": 7913
  },
  "switch_count": 60,
  "switch_every_s": 30.0,
  "task": "T-1324",
  "threads_end": 17,
  "threads_peak": 17,
  "threads_start": 14,
  "total_requests": 31658,
  "transition_errors": [],
  "transitions_summary": {
    "error": 0,
    "error_at_s": [],
    "errors_by_reason": {},
    "ok": {
      "rollback": 60,
      "switch": 60
    },
    "success_at_s": [
      30.0,
      60.0,
      90.0,
      120.0,
      150.0,
      180.0,
      210.0,
      240.0,
      270.0,
      300.0,
      330.0,
      360.0,
      390.0,
      420.0,
      450.0,
      480.0,
      510.0,
      540.0,
      570.0,
      600.001,
      630.0,
      660.0,
      690.0,
      720.0,
      750.001,
      780.0,
      810.0,
      840.0,
      870.0,
      900.0,
      930.0,
      960.0,
      990.0,
      1020.0,
      1050.0,
      1080.0,
      1110.0,
      1140.0,
      1170.0,
      1200.0,
      1230.0,
      1260.0,
      1290.0,
      1320.0,
      1350.0,
      1380.0,
      1410.0,
      1440.0,
      1470.0,
      1500.0,
      1530.0,
      1560.0,
      1590.0,
      1620.0,
      1650.0,
      1680.0,
      1710.0,
      1740.0,
      1770.0,
      1800.001,
      1830.0,
      1860.0,
      1890.0,
      1920.0,
      1950.0,
      1980.0,
      2010.001,
      2040.0,
      2070.0,
      2100.0,
      2130.0,
      2160.0,
      2190.0,
      2220.0,
      2250.0,
      2280.0,
      2310.0,
      2340.0,
      2370.0,
      2400.0,
      2430.0,
      2460.0,
      2490.0,
      2520.001,
      2550.001,
      2580.0,
      2610.0,
      2640.0,
      2670.0,
      2700.0,
      2730.0,
      2760.0,
      2790.0,
      2820.001,
      2850.0,
      2880.002,
      2910.0,
      2940.0,
      2970.0,
      3000.0,
      3030.0,
      3060.0,
      3090.0,
      3120.0,
      3150.0,
      3180.0,
      3210.0,
      3240.0,
      3270.0,
      3300.001,
      3330.0,
      3360.0,
      3390.0,
      3420.0,
      3450.0,
      3480.0,
      3510.0,
      3540.0,
      3570.0,
      3600.0
    ],
    "total_attempts": 120
  },
  "verdict": "GO",
  "verdict_failures": [],
  "work_dir": "/tmp/lims-soak-t1345-20261226/work",
  "workers": 12
}
```
<!-- T-1345-EVIDENCE:END -->

<!-- T-1345-META:START -->
```json
{
  "acceptance_verdict": "GO",
  "acceptance_verdict_reasons": [],
  "artifact_sha256": {
    "kernel-new": "d18337443e8ff92d400c376ea9a4b11d18e441ba1c0b41c18812a920bfeb5782",
    "kernel-old": "4ce8cbc05e3d1594daaf1140c9e8320e595489835396e816d95ba907524333da",
    "lightmem-gateway": "038e6df38152fa940b409f5f4d22a98c9ade81386c0c6bddfc5695b991f6a6ac"
  },
  "end_loadavg": "12:14AM  up 33 days, 12:28, 4 users, load averages: 11.05, 12.06, 12.12",
  "exit_code": 0,
  "exit_code_note": "nohup 后台包装脚本捕获：evidence 落盘后 echo $? > rc.txt，rc=0（与 evidence.verdict=GO 一致）",
  "finished_at_utc": "2026-12-26T16:12:44Z",
  "fixture_projection": [
    "保留 evidence 除 transitions（聚合为 transitions_summary）外的全部字段原值（含 transition_errors）",
    "transitions/transition_errors 聚合为 transitions_summary：总尝试 120、成功 switch/rollback 计数、失败计数与原因分类、成功/失败 at_s 列表",
    "原始 81248 字节 evidence.json 保留在 0.88 运行目录，sha256 已记录"
  ],
  "go_version": "go version go1.25.14 freebsd/amd64",
  "host": "fb98",
  "load_samples_count": 61,
  "ncpu": 12,
  "observed_peak_loadavg": "load averages: 15.81, 12.78, 11.85 (2026-12-26T16:00:36Z)",
  "platform": "FreeBSD-15.1-RELEASE-p1-amd64-64bit-ELF",
  "prod_probe_after_sha256": "a4e60ed0ad8fec3a11d47b8b03775a2cd6690cfff2b349dfc27b059a187c0707",
  "prod_probe_before_sha256": "a4e60ed0ad8fec3a11d47b8b03775a2cd6690cfff2b349dfc27b059a187c0707",
  "prod_probe_recheck_after_soak": "kernel_sha256=56574ae824c1dddbc1ef88e4cf00c56e4eb8e6719501a80359e39d894220f842\nmcp_sha256=92b7f8ad596ab4f282c5aa194fd00a90fa5cf3161ca947b0700fdefda22f8a46\npidfile_kernel_pid=16253\npidfile_mcp_pid=13344\nprocs=workbuddy:13345:/usr/local/lightmem/lightmem-mcp;workbuddy:16254:/usr/local/lightmem/lightmem-kernel;\nports=lightmem-k *:18443;lightmem-m *:18444;\nhealthz=status=ok version=99f3c6b77b2a861b34e22c28305e49a3642998c3 backend=pgvector profile=family started_at=2026-12-24T08:19:01Z\nmcp_healthz=service=lightmem-mcp status=ok upstream_status=ok version=0.2.0\nrows_total=511\nrows_by_kind==10,event=132,fact=253,goal=9,lesson=12,preference=4,procedure=91,",
  "python_version": "Python 3.12.13",
  "raw_evidence_bytes": 81248,
  "raw_evidence_file": "/tmp/lims-soak-t1345-20261226/evidence.json",
  "raw_evidence_sha256": "3fd6adc11af8790bd53c43f026a243054bd493eb54fffb59ef24c3402d31fcfc",
  "resources_reported": {
    "fds": [
      32,
      46,
      9
    ],
    "rss_kb": [
      16356,
      20992,
      20996
    ],
    "threads": [
      14,
      17,
      17
    ]
  },
  "run_id": "T-1345",
  "script_verdict": "GO",
  "smoke_summary": {
    "baseline_unchanged": true,
    "final_rows": 1570,
    "planned_rollback_count": 5,
    "planned_switch_count": 5,
    "raw_5xx": 0,
    "raw_stdout_equal": true,
    "rollback_count": 5,
    "switch_count": 5,
    "total_requests": 6283,
    "transition_errors": [],
    "verdict": "GO"
  },
  "soak_command": "cd /tmp/lims-soak-t1345-20261226/repo && env PATH=/usr/local/go/bin:/usr/local/bin:/usr/bin:/bin GOMODCACHE=/home/workbuddy/go/pkg/mod GOPROXY=off GOCACHE=/tmp/lims-t1344-verify/.gocache HOME=/home/workbuddy TMPDIR=/tmp/lims-soak-t1345-20261226/.tmp /usr/local/bin/python3.12 scripts/lightmem_bluegreen_soak.py --soak-seconds 3600 --workers 12 --switch-every 30 --compact-transitions --prod-probe-cmd \"sh /tmp/lims-soak-t1345-20261226/repo/scripts/lightmem_prod_probe.sh\" --out /tmp/lims-soak-t1345-20261226/evidence.json --json --work-dir /tmp/lims-soak-t1345-20261226/work --keep-work-dir",
  "soak_log_sha256": "beb0fc11fb4961ec1d176482a83c74332e4fbbdebf17c10f150d87cf6ad1bac1",
  "start_loadavg": "11:10PM  up 33 days, 11:24, 4 users, load averages: 8.56, 8.74, 8.97",
  "started_at_utc": "2026-12-26T15:10:53Z",
  "uname": "FreeBSD fb98 15.1-RELEASE-p1 FreeBSD 15.1-RELEASE-p1 releng/15.1-n283582-0f691888dc56 GENERIC amd64",
  "verdict": "GO"
}
```
<!-- T-1345-META:END -->
