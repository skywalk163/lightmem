# lightmem 蓝绿升级多实例 / 多活边界验证（T-1326）

## 结论

1. **同机共享状态存储（同一 `--state-dir`）的双 gateway 实例，控制面并发是互斥的**：
   两个 gateway 对同一 `state.Store` 并发 `takeover` / `switch` 时，flock 串行化
   状态变更 + generation 校验保证金**恰好 1 个成功**，失败方得到明确 409
   （`E_BUSY` / `E_GENERATION_MISMATCH` / `E_ALREADY_TAKEN_OVER`），不会产生第二个
   可写内核，也不会把请求路由到只读槽位。
2. **数据面不是双活**：同一 `--state-dir` 下只有「执行了接管/切换的那个 gateway 进程」
   的 Router 处于 active 并承流；另一个 gateway 的入口返回
   503 `gateway_not_taken_over`（fail closed）。Router 的 active 状态是进程内状态，
   多个 gateway 入口同时接生产流量**不支持**。
3. **没有共享 fencer 就没有互斥**：不同 `--state-dir` 的双 gateway 并发 takeover
   会双双成功（无 exactly-one 保证）；各自持有独立 lease 文件的两个 active 内核
   可以同时 `read_write + writer_lease_held=true`（双写者）。
4. **第二层承诺范围**：多活（multi-active）/ 多实例集群 / 跨机负载均衡**不在第二层
   承诺范围内**，明确**不支持**；第二层只承诺单机单 gateway（或同机共享 state-dir
   的控制面互斥）下的蓝绿 switch / rollback。
5. 本次验证**未发现需要修改网关/升级器代码的漏洞**；结论以回归测试固化，无生产代码改动。

## 代码事实与边界

| 机制 | 位置 | 语义 |
| --- | --- | --- |
| 状态存储互斥 | gateway `internal/state`（`state.Store`，`<state-dir>/state.lock` 非阻塞 flock） | 同机同 state-dir 的并发 mutation 只有一个能拿锁；拿不到返回 409 `E_BUSY`（"gateway state lock is busy"） |
| 乐观并发 | gateway control 的 `X-Lightmem-Generation` + `Store.Mutate(&gen, …)` | 先 `Load()` 再校验 generation 再 `Mutate`；并发操作中失败方在 `Load`/`Mutate` 阶段被拒（`E_BUSY` / `E_GENERATION_MISMATCH`） |
| 接管 lease 校验 | `internal/switchover/validator.go: ValidateTakeover` | 被接管槽位必须 `write_mode=read_write`、`background_tasks=enabled`、`writer_lease_held=true`；否则 409 `E_TAKEOVER_PRECHECK_FAILED` |
| 单写者内核 lease | lightmem-kernel `-writer-lease-file`（同机 flock） | 同机共享 lease 文件的同一数据目录只允许一个 writer；writer 切换前旧内核先置只读并释放 lease，新内核才能拿 lease |
| 升级器互斥 | `lightmem-upgrade` `internal/upgrade` `AcquireLock(stateRoot)` | `<state-root>/upgrade.lock` 非阻塞 flock；同 state-root 的第二个 upgrade 进程立即 `ErrLocked`（错误中带持有者 PID/operation id） |

**不支持 / 不承诺的部分**：

- **多活（multi-active）**：同一套槽位由多个 gateway 入口同时承流、或两套网关各自
  接管不同内核同时可写——不支持，第二层验收不承诺零中断或单写者。
- **跨机负载均衡 / 跨机共享数据目录**：kernel 的 writer lease 是**同机 flock 文件**，
  不是跨机分布式锁；跨机部署（NFS/共享存储上的 flock 不能作为可靠 fencing）没有
  共享 fencer，可能出现双写者 → **不安全，明确不支持**。
- **同机不同 `--state-dir` 的双 gateway**：两个状态存储互相不可见，并发操作不存在
  互斥保证（可同时 takeover），不是受支持拓扑；同机多实例只在**共享同一 state-dir**
  的控制面互斥语义下被验证。
- **同机共享 state-dir 的双 gateway 同时接流量**：Router active 是进程内状态，
  非执行切换的实例入口会 503 或指向已停槽位 → 生产流量只应打到一个 gateway 入口。

## 回归测试

### Python 黑盒多实例测试

```bash
python3 -m pytest -q tests/test_lightmem_bluegreen_multi_instance.py
```

`tests/test_lightmem_bluegreen_multi_instance.py`（真实 gateway + old/new kernel
二进制、临时 SQLite、loopback 端口、临时目录，不接触生产；Go 工具链缺失时显式
`pytest.skip`，不伪造 PASS）：

1. `test_concurrent_takeover_shared_state_single_winner_single_writer`
   - lease 校验负向守卫：对只读、无 lease 的 standby（green，`v2-new`）发起 takeover
     → 409 `E_TAKEOVER_PRECHECK_FAILED`，两个入口均 503 `gateway_not_taken_over`；
   - 同 state-dir 双 gateway 并发 takeover（同一 generation）：恰好 1 个 200
     （`taken_over=true, traffic_changed=true`），另 1 个 409 明确错误
     （`E_BUSY` / `E_GENERATION_MISMATCH` / `E_ALREADY_TAKEN_OVER`）；
   - 单写者：blue 为唯一 `read_write+lease`，lease 文件 pid 为 blue；green 只读无 lease；
     单写者采样器（先探候选、再探当前）全程 0 违例、0 双 lease、0 双后台；
   - SQL 写入观察：胜者入口 search 200、写 201 并落库（`rows=1`）；败者入口
     503、写被拒、不落库。
2. `test_concurrent_switch_then_winner_rollback_loser_retry_succeeds`
   - 同 state-dir 双 gateway 并发 switch（blue→green，同一 generation）：恰好 1 个 200
     （`switched=true`），另 1 个 409 明确错误（`E_BUSY` / `E_GENERATION_MISMATCH` /
     `E_ALREADY_TAKEN_OVER` / `E_SLOT_ALREADY_ACTIVE`）；green 成为唯一 writer
     （`standby_promoted`），blue 被停，lease pid 为 green；
   - 胜者网关入口写 201、落库；随后重启 blue standby，胜者 rollback → 200，
     blue 成为唯一 writer、green 被停；胜者入口再写 201 落库；
   - 重启 green standby 后**失败方重试 switch 成功**（200，`switched=true`），
     失败方入口恢复承流并写入落库；SQL 终态 4 行、4 个不同幂等键、无重复；
   - 全程单写者采样 0 违例，且确实观察到过 blue writer 与 green writer。
3. `test_no_shared_fencer_allows_dual_writers_and_dual_takeover_unsupported`
   - （a）各自独立 lease 文件的两个 active 内核可**同时** `read_write + lease=true`
     并各自接受写入（双写者）→ 跨机无共享 fencer 不安全；
   - （b）不同 state-dir 的两个 gateway 对同一内核对并发 takeover **双双 200**
     （无 exactly-one 保证）→ 仅共享 state-dir 才互斥；
   - 断言边界文档明确写出「不支持 / 不承诺 / 多活 / 跨机 / fencer」。
4. `test_anti_proof_removing_takeover_lease_validation_turns_guard_red`（反证）
   - 原始二进制：takeover 非 writer 的 standby 槽位 → 409 `E_TAKEOVER_PRECHECK_FAILED`；
   - 变异 gateway（`ValidateTakeover` 中 `candidate_writable` /
     `candidate_background_enabled` / `candidate_holds_writer_lease` 强制 OK）：
     同一守卫请求不再被拒（200 / `taken_over=true`）→ 守卫变红，反证有效。
5. `test_multi_active_boundary_document`：边界文档关键结论存在性检查。

### Go 双进程锁测试（upgrade）

```bash
cd kernel && go test -count=1 ./cmd/lightmem-gateway/... ./cmd/lightmem-upgrade/...
```

`kernel/cmd/lightmem-upgrade/internal/upgrade/multi_process_lock_test.go` 新增：

- `TestLockMultiProcessExactlyOneWinsAndRetryAfterRelease`：用真实**两个 OS 进程**
  争同一 state root 的 `upgrade.lock`：进程 1 持有；进程 2 立即失败退出码 3，
  输出 `LOCK_ERROR:` 并点名持有者 operation id；进程 1 释放退出后，重试进程
  成功获取并释放。原有 goroutine 并发与 release 复用测试保留。

## 未来支持多活 / 跨机负载均衡的前置条件

（以下均为**未实现**的前置条件，列此仅用于划清边界；当前不承诺、不建议在生产尝试）

1. **共享 fencer**：跨实例/跨机可见的原子 lease 或 fencing token（如数据库
   advisory lock / etcd / Consul 租约），且写路径每次写入校验 token（防旧 owner 写）。
2. **内核侧写入租约升级**：所有写请求携带 token 并由内核校验单调递增的 fencing
   token，而非同机 flock 文件。
3. **共享控制面状态存储**：`state.Store` 从本机文件锁升级为跨主机一致的存储
   （带 CAS/generation），并在同一存储上完成 takeover/switch 的线性化。
4. **数据面多入口协同**：所有 gateway 入口共享/订阅 active slot 与 generation，
   入口必须在 generation 变化时原子切换并在不确定时 fail closed（503），
   不能在切换窗口出现双入口指向不同 writer 或写入回退。
5. **优雅排空 / 连接迁移**：多入口下的写门控、drain、handoff 需要跨入口协调
   （当前 write gate 是进程内的）。
6. **负载均衡与健康检查契约**：LB 层如何摘除只读/过期入口、如何避免切换窗口
   把写打到旧入口，需要端到端验收（含 0.88 真机跨机场景与故障注入）。
7. **验证**：跨机双写者反证、网络分区/时钟漂移下的 fencing 正确性、故障注入
   长跑（本机 5 分钟 soak 与 0.88 60 分钟 soak 只覆盖单实例蓝绿）。

## 本次验证环境

- 本机 macOS（Darwin x86_64），Go 1.25.14，Python 3.12；
- 测试均隔离在 pytest/tmp 临时目录 + loopback 随机端口 + 临时 SQLite，不触碰生产
  数据/端口/凭据；
- 第二层生产语义由 0.88 的 60 分钟带载长跑（T-1325）另行验收。