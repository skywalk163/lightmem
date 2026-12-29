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

## 7. v0.4 新增能力（T-1468 ~ T-1471）

v0.4 在不改 `fde.memory/v1` 快照契约、**默认脱敏与既有命令行为不变**的前提下，补充快照版本历史、业务视图发布、合并策略与内置脱敏规则库；全部命令**离线**运行（纯标准库、不联网、不连 LightMem 服务、不向外部发送数据）。

### 7.1 `history save / list / restore`：快照版本历史

- 用途：把合法快照按 UTC 时间戳留存历史版本，改错时可一键恢复到指定版本或最新版本。
- 示例：

```sh
python scripts/fde_memory.py history save discovery/fde-v02.memory.json --history-dir /tmp/fde-history --json
python scripts/fde_memory.py history list fde-v02 --history-dir /tmp/fde-history --json
python scripts/fde_memory.py history restore fde-v02 latest --out /tmp/fde-v02.memory.json
python scripts/fde_memory.py history restore fde-v02 latest --out /tmp/fde-v02.memory.json --apply --force
```

- 历史目录：`--history-dir DIR`，缺省取环境变量 `HIVE_FDE_MEMORY_HISTORY` 或 `~/.hive/fde_memory_history`；目录结构 `<history-dir>/<series>/<UTC 时间戳>.json`（如 `20261229T080000Z.json`），同秒重名自动追加 `-1`、`-2` 后缀，不覆盖既有历史。
- `history save`：先校验快照（坏 JSON / 结构非法 / 校验失败拒绝并退出非零），按原样字节复制；`--json` 输出：

```json
{"series": "fde-v02", "path": "…/fde-v02/20261229T080000Z.json", "bytes": 1271, "sha256": "…", "at": "2026-12-29T08:00:00Z"}
```

- `history list`：按时间升序返回数组，每项 `{"snap","at","bytes","sha256","path"}`；无历史或目录不存在时输出空列表并 exit 0。
- `history restore <系列> <snap|latest> --out FILE [--apply] [--force]`：默认 dry-run 只打印将恢复到哪、是否覆盖，**不改目标**；`--apply` 才用临时文件 + `os.replace` 原子写出；`--out` 已存在且内容相同视为 `unchanged` exit 0，内容不同需 `--force` 才覆盖；`snap` 支持 `latest`、完整时间戳或唯一文件名片段，找不到/歧义报错非零。

### 7.2 `publish <file> --to <dir>`：原子发布到业务视图目录

- 用途：一条命令把快照发布到业务视图读取的 `<dir>/<series>.memory.json`，避免漏拷或写坏。
- 示例：

```sh
python scripts/fde_memory.py publish discovery/fde-v02.memory.json --to /tmp/hiveteam-view --json
python scripts/fde_memory.py publish discovery/fde-v02.memory.json --to /tmp/hiveteam-view --dry-run
python scripts/fde_memory.py publish discovery/fde-v02.memory.json --to /tmp/hiveteam-view --force
```

- 校验：`<file>` 为合法 `fde.memory/v1` 快照（含合法 `series` slug）；`--to` 目录必须已存在且是目录。
- 内容口径：源字节按 UTF-8 / LF 规范化（CRLF→LF）后比较与写出；目标相同内容 → `action:"unchanged"` 不写；内容不同且无 `--force` → 报错 exit 1 且目标不变；`--force` 才原子覆盖（临时文件 + `os.replace`）。
- `--dry-run` 只报告 `action:"dry_run"`，不写目标；`--json` 输出 `{"path","action":"written|unchanged|dry_run","bytes","sha256"}`；退出码：成功/unchanged/dry_run=0，冲突/非法=1。

### 7.3 `from-discovery --merge --strategy`：三种合并策略

- 用途：Discovery 文档重抽时按需选择「保留已有」「草稿覆盖冲突键」「只出报告不写文件」。
- 示例：

```sh
python scripts/fde_memory.py from-discovery fde-v02 --merge --strategy keep-existing --hive-dir <协调仓> --json
python scripts/fde_memory.py from-discovery fde-v02 --merge --strategy prefer-draft --hive-dir <协调仓> --json
python scripts/fde_memory.py from-discovery fde-v02 --merge --strategy report-only --hive-dir <协调仓> --json
```

- `--strategy {keep-existing,prefer-draft,report-only}`，缺省 `keep-existing`（与旧 `--merge` 行为一致）；不传 `--merge` 时传 `--strategy` 报错非零；坏策略名报错非零。
  - `keep-existing`：已有条目保留、只追加新键（旧行为）；
  - `prefer-draft`：同键但内容不同 → 用草稿条目原位替换（计入 `overwritten`），同键同内容跳过，新键追加，不删除 existing 独有条目；`--dry-run` 不写盘；
  - `report-only`：无论是否带 `--dry-run`/`--force` 都不写任何文件，只报告冲突与新增。
- `--json`：未显式传 `--strategy` 时保持旧字段 `{path, added, skipped, dry_run}`（向后兼容）；显式传 `--strategy` 时增加 `strategy`、`overwritten`、`conflicts`（数组，元素 `{"field","key"}`）。文本模式打印各计数与冲突摘要。

### 7.4 `rules list`：内置脱敏规则库

- 内置规则函数 `builtin_redact_patterns()` 提供 6 条规则：`phone_cn`（中国大陆手机号）、`email`、`id_card_cn`（18 位身份证号）、`bank_card`（16–19 位银行卡号）、`private_ip`（内网 IP）、`url_token`（URL 查询串中 `token=`/`key=` 后的值）；每条含 `name`、`description`、`regex`（可编译）。
- 示例与输出 schema（`--json`）：

```sh
python scripts/fde_memory.py rules list --json
```

```json
{
  "schema": "fde.memory.rules/v1",
  "rules": [
    {"name": "phone_cn", "description": "中国大陆手机号（11 位）", "regex": "…"},
    {"name": "email", "description": "电子邮箱地址", "regex": "…"},
    {"name": "id_card_cn", "description": "中国大陆 18 位身份证号", "regex": "…"},
    {"name": "bank_card", "description": "16–19 位银行卡号", "regex": "…"},
    {"name": "private_ip", "description": "内网 IP", "regex": "…"},
    {"name": "url_token", "description": "URL 查询串 token=/key= 后的值", "regex": "…"}
  ]
}
```

### 7.5 `redact --builtin`：显式启用内置规则

- 用途：按名称显式启用内置脱敏规则，可与 `--rules` 自定义规则叠加；**不传 `--builtin` 时默认脱敏行为与 v0.3 完全一致**（默认规则集不变）。
- 示例：

```sh
python scripts/fde_memory.py redact discovery/fde-v02.memory.json \
  --builtin phone_cn,email --out /tmp/fde-v02.redacted.json --json
python scripts/fde_memory.py redact discovery/fde-v02.memory.json \
  --builtin phone_cn --rules examples/fde-memory/redact-rules.builtin-sample.json \
  --out /tmp/fde-v02.redacted.json --json
```

- 规则名以逗号分隔（可叠加 `--rules`）；未知规则名报错非零且不写副本；命中统一替换为 `[已脱敏]`；`--json` 输出 `fde.memory.redact-summary/v1`（`rules_hit` 按规则名计数，不含原文/敏感值）。
- `check <file> --builtin ...` 同样支持叠加：非 strict 命中记 WARN、strict 记 ERROR；配合 `--summary` 时摘要回显计数、报告样本被隐去。

### 7.6 v0.4 样例与边界

- 样例：`examples/fde-memory/internal-light.v04.memory.json`（合法 `fde.memory/v1`，可与 v03 样例 diff）与 `examples/fde-memory/redact-rules.builtin-sample.json`（内置规则同名自定义规则样例；全部为虚构/假数据）。
- **默认行为不变**：`history` / `publish` / `rules` 为新增子命令；`from-discovery` 不传 `--strategy`、`redact` 不传 `--builtin` 时输出与旧版一致。
- **离线、不外发**：所有命令只读写本地文件；历史目录默认在 `~/.hive/fde_memory_history`，不写入仓库默认路径，不联网、不写 LightMem 服务、不向外部发送数据。
- **不写真实敏感数据**：测试和样例一律使用虚构假号/假邮箱；内置规则只打码已知形状，不替代人工复核。