# FDE 业务记忆快照 `fde.memory/v1`（T-1407）

> Discovery 阶段由 FDE 访谈并同步记录「业务术语 / 干系人 / 合规红线 / 数据 quirks / 阶段历史」，
> 产出 **业务记忆快照**作为 Build 卡与业务视图的输入。脚本：`scripts/fde_memory.py`（纯标准库）。

## 1. 文件位置契约

- 固定位置：**协调仓** `discovery/<组>.memory.json`（`<组>` 与卡片 `series` 一致，slug `[a-z0-9][a-z0-9-]{0,31}`）。
- 文件名必须形如 `<组>.memory.json`，`series` 字段必须与文件名中的组名一致（`check` 会校验）。
- 快速创建：`python scripts/fde_memory.py init --series fde-v02 --out ./discovery`（默认 `./discovery`；已存在不覆盖，`--force` 才覆盖）。

## 2. 字段说明（`schema: fde.memory/v1`）

```json
{
  "schema": "fde.memory/v1",
  "series": "<组>",
  "updated_at": "2026-12-28T21:00:00+08:00",
  "glossary": [{"term": "术语", "meaning": "业务含义"}],
  "stakeholders": [{"name": "姓名", "role": "角色"}],
  "compliance_redlines": ["合规红线"],
  "data_quirks": ["数据 quirks"],
  "history": [{"date": "2026-12-28", "summary": "阶段摘要"}]
}
```

| 字段 | 类型 | 说明 |
|---|---|---|
| `schema` | string | 固定 `fde.memory/v1`（跨仓唯一口径，不许改） |
| `series` | string | 业务组 slug，必须与文件名一致 |
| `updated_at` | string | 最近更新时间（ISO 8601，含时区；每次追加自动刷新） |
| `glossary` | array | 业务术语表：`{"term","meaning"}`，两项都非空 |
| `stakeholders` | array | 关键干系人：`{"name","role"}`，两项都非空 |
| `compliance_redlines` | array | 合规红线（字符串数组） |
| `data_quirks` | array | 数据 quirks（口径差异、脏数据、时区/币种等，字符串数组） |
| `history` | array | 阶段历史：`{"date":"YYYY-MM-DD","summary"}` |

数组字段均可为空（空态如实保留，不编造条目）。

## 3. CLI 用法

```sh
python scripts/fde_memory.py init --series fde-v02 --out ./discovery
python scripts/fde_memory.py add-term discovery/fde-v02.memory.json --term "MOU" --meaning "备忘录，客户内部立项依据"
python scripts/fde_memory.py add-stakeholder discovery/fde-v02.memory.json --name "周明" --role "内部研发负责人"
python scripts/fde_memory.py add-redline discovery/fde-v02.memory.json --text "客户敏感信息不得进入演示环境"
python scripts/fde_memory.py add-quirk discovery/fde-v02.memory.json --text "金额单位按分存储，展示需除以 100"
python scripts/fde_memory.py add-history discovery/fde-v02.memory.json --summary "Discovery 访谈完成并签字"
python scripts/fde_memory.py export discovery/fde-v02.memory.json --md
python scripts/fde_memory.py check discovery/fde-v02.memory.json --strict --json
```

- **重复口径**：`add-term`（同 term，忽略大小写）、`add-stakeholder`（同 name）、`add-redline` / `add-quirk`（同 text）、`add-history`（同 date + 同 summary）重复追加 → **报错非零**，不静默改写。
- **导出**：`export <file>` 输出可读文本；`--md` 输出 Markdown；`--json` 输出原始 JSON（`--md` 与 `--json` 互斥）。
- **校验** `check <file> [--strict] [--json]`：
  - 恒失败（exit 1）：坏 JSON、`schema` 不对、`series` 非法或与文件名不一致、字段缺失/类型错、空项（如空 term/meaning/text/summary）、非法日期。
  - 仅 WARN（非 strict 时 exit 0）：空数组（`glossary` / `stakeholders` / `compliance_redlines` / `data_quirks` / `history`）、重复条目、疑似隐私线索（内部路径 / 内网 IP / 凭据字样）。
  - `--strict`：上述 WARN 也计入失败（exit 1）。

## 4. 与 hiveteam 业务视图的关系

- hiveteam 的业务视图（T-1403 读取侧）把本快照作为**翻译数据源**之一：业务术语、干系人、合规红线、
  数据 quirks 直接以业务语言呈现给业务负责人；读取侧只读协调仓 `discovery/<组>.memory.json`，不写。
- 两仓共用同一个契约 `fde.memory/v1` 与同一文件位置；本仓只负责**生成 / 维护 / 校验**快照。
- 与 `discovery/<组>.md`（Discovery 8 字段）和 `plans/<组>-plan.md`（轻量计划）并列，互不替代。

## 5. 边界（不要做）

- **不含凭据 / 内部路径**：不写 API key、token、密码、真实客户敏感信息；不写 `/Users/...`、`C:\...`、内网 IP 等内部路径/地址（`check` 会给出 WARN，`--strict` 直接失败）。
- **不做 LightMem 服务写入**：本脚本不连运行中的 LightMem 服务、不写网络、不改 lightmem Go 内核，只读写本地快照文件。
- **不触碰真实 `discovery/fde-v02.*`**：测试与演练一律用临时目录夹具。
- 只读的消费者（hiveteam 业务视图）不允许通过本文件回写状态；本文件也不承担任务卡状态存储。

## 6. v0.3 新增能力（T-1435 ~ T-1438）

v0.3 在不改 `fde.memory/v1` 快照契约与既有默认行为的前提下，补充评审、增量合并、检索与可配置脱敏能力；全部离线运行（纯标准库、不联网、不连 LightMem 服务）。

### 6.1 `diff <a.json> <b.json>`：快照差异（只读）

- 用途：比较两份 `fde.memory/v1` 快照，对 `glossary`、`stakeholders`、`compliance_redlines`、`data_quirks`、`history` 分别给出 `added` / `removed` / `changed`（changed 给旧值 → 新值）。
- 示例：

```sh
python scripts/fde_memory.py diff discovery/a.memory.json discovery/b.memory.json
python scripts/fde_memory.py diff discovery/a.memory.json discovery/b.memory.json --json
```

- 输出 schema（`--json`）：

```json
{
  "schema": "fde.memory.diff/v1",
  "a": "discovery/a.memory.json",
  "b": "discovery/b.memory.json",
  "glossary": {"added": [], "removed": [], "changed": []},
  "stakeholders": {"added": [], "removed": [], "changed": []},
  "compliance_redlines": {"added": [], "removed": [], "changed": []},
  "data_quirks": {"added": [], "removed": [], "changed": []},
  "history": {"added": [], "removed": [], "changed": []}
}
```

- 缺省 Markdown 每个列表一节；相同快照空差异输出「无变化」并 exit 0；不改输入文件。

### 6.2 `from-discovery <组> --merge`：增量合并（只抽不编）

- 用途：Discovery 文档更新后重跑抽取，只追加新条目，**保留且不覆盖团队手工维护的条目**；按自然键去重（glossary 按 term、stakeholders 按 name+role、红线/quirks 按文本、history 按 date+summary），不重排已有顺序，刷新 `updated_at`。
- 示例：

```sh
python scripts/fde_memory.py from-discovery fde-v02 --merge --hive-dir <协调仓> --json
python scripts/fde_memory.py from-discovery <discovery.md> --merge --into /tmp/discovery/fde-v02.memory.json --dry-run
```

- `--json` 输出 `{path, added: {各列表新增数}, skipped, dry_run}`；`--dry-run` 只打印合并结果不写盘；目标不存在等价于新建草稿；不带 `--merge` 的既有行为不变。
- 只从 Discovery 已写明的字段/节照抄，不从散文或模板占位臆造条目（**不编造**）。

### 6.3 `query <关键词>`：关键词检索（只读）

- 用途：跨 `glossary`（term/meaning）、`stakeholders`（name/role）、`compliance_redlines`、`data_quirks`、`history`（date/summary）做大小写不敏感子串匹配。
- 示例：

```sh
python scripts/fde_memory.py query MOU --file discovery/fde-v02.memory.json
python scripts/fde_memory.py query MOU --file discovery/fde-v02.memory.json --json
```

- 输出 schema（`--json`）：

```json
{
  "schema": "fde.memory.query/v1",
  "query": "MOU",
  "matches": [{"field": "glossary", "index": 0, "text": "MOU：备忘录，客户内部立项依据"}],
  "count": 1
}
```

- 无命中输出空列表 / 文本「无匹配」并 exit 0；空关键词报错非零；`--file` 缺省取 `./discovery` 下唯一一份 `<组>.memory.json`。

### 6.4 `redact --rules`：可配置脱敏规则

- 规则文件 schema（`fde.memory.redact-rules/v1`）：

```json
{
  "schema": "fde.memory.redact-rules/v1",
  "patterns": [
    {"name": "手机号", "regex": "1[3-9]\\d{9}"},
    {"name": "员工号", "regex": "EMP-\\d{4}"}
  ]
}
```

- 示例：

```sh
python scripts/fde_memory.py redact discovery/fde-v02.memory.json \
  --rules examples/fde-memory/redact-rules.sample.json \
  --out /tmp/discovery/fde-v02.redacted.json --json
```

- 在内置规则基础上叠加自定义规则，命中统一替换为 `[已脱敏]`；`--json` 只输出按规则名计数的脱敏摘要（不含原文/敏感值）；默认 `redact` 不改原文件、不加 `--rules` 时行为与 v0.2 一致；坏 schema / name 为空 / regex 不可编译均报错非零。

### 6.5 `check --summary`：校验 + 脱敏摘要（不回显原文）

- 用途：在既有 `check` 校验结果外输出脱敏摘要，**不回显任何原文/敏感值**；可与 `--strict`、`--rules`、`--json` 组合。
- 示例：

```sh
python scripts/fde_memory.py check discovery/fde-v02.memory.json --strict \
  --rules examples/fde-memory/redact-rules.sample.json --summary --json
```

- 摘要 schema：

```json
{
  "schema": "fde.memory.redact-summary/v1",
  "redacted_count": 2,
  "rules_hit": {"手机号": 1, "员工号": 1}
}
```

- `--summary --json` 输出纯 JSON（既有校验结果字段 + `summary`）；摘要与文本输出均隐去敏感样本。默认 `check` 不加 `--summary` 时行为与 v0.2 一致。

### 6.6 v0.3 边界

- **离线**：全部命令只读写本地文件，不联网、不调用外部服务、不写 LightMem 服务。
- **不编造**：`from-discovery --merge` 只追加 Discovery 中已出现的内容；不覆盖手工条目，不从散文臆造。
- **脱敏不回显原文**：`redact --rules --json` 与 `check --summary` 只给规则名和计数；`redact` 只输出脱敏副本、默认不碰原文件。
- 脱敏规则只打码已知形状与配置规则，**不替代人工复核**；样例/测试一律使用虚构/假数据，不写真实客户敏感信息或密钥。