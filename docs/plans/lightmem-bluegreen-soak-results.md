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