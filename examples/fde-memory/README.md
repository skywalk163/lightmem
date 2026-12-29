# `examples/fde-memory`：业务记忆快照演练样例（T-1409）

离线演示用，不进协调仓、不写 LightMem 服务。

## 文件

| 文件 | 说明 |
|---|---|
| `internal-light.memory.json` | 一份已脱敏的 `fde.memory/v1` 样例（组 `internal-light`，与 `discovery/internal-light.md` 的业务口径一致） |
| `internal-light.v03.memory.json` | v0.3 业务示意快照（组 `internal-light`，与上一份形成增删改 diff；虚构内容、无敏感信息） |
| `internal-light.v04.memory.json` | v0.4 业务示意快照（组 `internal-light`，新增版本历史/发布/内置规则说明；虚构内容、无敏感信息） |
| `redact-rules.sample.json` | 合法的 `fde.memory.redact-rules/v1` 规则样例（手机号 / 员工号 / 合同号，假数据演示用） |
| `redact-rules.builtin-sample.json` | 与内置规则同名的 `fde.memory.redact-rules/v1` 自定义规则样例（假数据演示用） |

样例四类内容各有若干条（术语 3、干系人 3、合规红线 3、数据 quirks 3、阶段历史 2），
因此 `check --strict` 不会因空数组报 WARN；全部字面已脱敏，**不含**内部路径、内网地址、内部机器名、密钥。

## 用途

- **hiveteam 业务视图术语表**：业务视图（T-1403 读取侧）以 `discovery/<组>.memory.json` 为翻译数据源。
  本样例与真实快照同契约（`fde.memory/v1`），可在没有真实协调仓的环境里演示「业务术语 / 干系人 /
  合规红线 / 数据 quirks」如何渲染，不必触碰真实 `discovery/` 目录。
- **上线前自检模板**：新组建档时把本文件复制到临时目录，改内容后跑校验，确认不会夹带内部信息。

## 怎么用

```sh
# 演示：结构 / 空项 / 泄漏一次校验（示例应通过）
python scripts/fde_memory.py check examples/fde-memory/internal-light.memory.json --strict

# 演示：导出业务方可读的 Markdown
python scripts/fde_memory.py export examples/fde-memory/internal-light.memory.json --md

# 演示：把含内部信息的快照洗成脱敏副本（原文件不动）
python scripts/fde_memory.py redact /tmp/discovery/fde-v02.memory.json --out /tmp/discovery/fde-v02.redacted.json
```

## v0.3 用法演示（diff / query / merge / 规则）

> 全部离线、纯本地文件；下面的路径与内容都是虚构示意，不写真实客户数据。

### diff：两份快照的增删改一目了然

```sh
python scripts/fde_memory.py diff \
  examples/fde-memory/internal-light.memory.json \
  examples/fde-memory/internal-light.v03.memory.json --json
```

### query：按关键词检索术语 / 干系人 / 红线 / quirks / 历史

```sh
python scripts/fde_memory.py query MOU --file examples/fde-memory/internal-light.memory.json --json
python scripts/fde_memory.py query 不存在关键词 --file examples/fde-memory/internal-light.memory.json  # 无匹配也 exit 0
```

### from-discovery --merge：增量合并（保留手工条目）

```sh
# 先用 Discovery 文档生成一份快照（或已有手工维护的快照）
python scripts/fde_memory.py from-discovery /tmp/demo/discovery/internal-light.md --out /tmp/demo/discovery/internal-light.memory.json

# 再增量合并：只追加 Discovery 抽到的新条目，手工条目原样保留
python scripts/fde_memory.py from-discovery internal-light --merge --hive-dir /tmp/demo --dry-run
python scripts/fde_memory.py from-discovery internal-light --merge --hive-dir /tmp/demo --json
```

### redact --rules + check --summary：可配置脱敏与不回显原文的摘要

```sh
python scripts/fde_memory.py redact /tmp/demo/discovery/fde-v02.memory.json \
  --rules examples/fde-memory/redact-rules.sample.json \
  --out /tmp/demo/discovery/fde-v02.redacted.json --json

python scripts/fde_memory.py check /tmp/demo/discovery/fde-v02.memory.json \
  --strict --rules examples/fde-memory/redact-rules.sample.json --summary --json
```

## v0.4 用法演示（history / publish / merge 策略 / 规则库）

> 全部离线、纯本地文件（历史目录用临时目录），下面的路径与内容都是虚构示意，不写真实客户数据。

### history save / list / restore：快照版本历史

```sh
# 保存历史版本（缺省目录 HIVE_FDE_MEMORY_HISTORY 或 ~/.hive/fde_memory_history；演示用 /tmp）
python scripts/fde_memory.py history save examples/fde-memory/internal-light.v04.memory.json \
  --history-dir /tmp/fde-history --json

# 按时间升序列出历史版本
python scripts/fde_memory.py history list internal-light --history-dir /tmp/fde-history --json

# 默认 dry-run 只预览；--apply 才写出；目标已存在且内容不同需 --force
python scripts/fde_memory.py history restore internal-light latest \
  --out /tmp/demo/internal-light.memory.json --history-dir /tmp/fde-history
python scripts/fde_memory.py history restore internal-light latest \
  --out /tmp/demo/internal-light.memory.json --apply --history-dir /tmp/fde-history
```

### publish：原子发布到业务视图目录

```sh
python scripts/fde_memory.py publish examples/fde-memory/internal-light.v04.memory.json \
  --to /tmp/demo-view --dry-run --json
python scripts/fde_memory.py publish examples/fde-memory/internal-light.v04.memory.json \
  --to /tmp/demo-view --json
# 目标内容不同时需 --force 才覆盖
python scripts/fde_memory.py publish examples/fde-memory/internal-light.v04.memory.json \
  --to /tmp/demo-view --force --json
```

### from-discovery --merge --strategy：三种合并策略

```sh
python scripts/fde_memory.py from-discovery internal-light --merge --strategy keep-existing \
  --hive-dir /tmp/demo --json
python scripts/fde_memory.py from-discovery internal-light --merge --strategy prefer-draft \
  --hive-dir /tmp/demo --json
python scripts/fde_memory.py from-discovery internal-light --merge --strategy report-only \
  --hive-dir /tmp/demo --json
```

### rules list + redact --builtin：内置脱敏规则库

```sh
python scripts/fde_memory.py rules list --json

# 显式启用内置规则（可与 --rules 自定义规则叠加；不传 --builtin 默认行为不变）
python scripts/fde_memory.py redact /tmp/demo/internal-light.memory.json \
  --builtin phone_cn,email --out /tmp/demo/internal-light.redacted.json --json
python scripts/fde_memory.py redact /tmp/demo/internal-light.memory.json \
  --builtin phone_cn --rules examples/fde-memory/redact-rules.builtin-sample.json \
  --out /tmp/demo/internal-light.redacted.json --json

# check --builtin 同样支持叠加（strict 命中记 ERROR；--summary 不回显原文）
python scripts/fde_memory.py check /tmp/demo/internal-light.memory.json \
  --builtin email --strict --summary --json
```

### diff：v03 → v04 样例对比

```sh
python scripts/fde_memory.py diff \
  examples/fde-memory/internal-light.v03.memory.json \
  examples/fde-memory/internal-light.v04.memory.json --json
```

## 注意

- 样例组名 `internal-light` 与文件名一致（`check` 会校验），改文件名时同步改 `series`。
- 样例里姓名为虚构演示用；真实快照请按实际干系人填写，仍不得写入内部路径 / 机器名 / 密钥。
- `redact` 只打码已知形状（绝对路径 / 内网 IP / 内部机器名 / 疑似密钥），**不替代人工复核**：
  洗过的副本仍应用 `check --strict` 过一遍再外发。