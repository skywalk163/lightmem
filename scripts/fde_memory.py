#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""FDE 业务记忆快照 `fde.memory/v1`（T-1407）。

Discovery 阶段由 FDE 访谈并同步沉淀：业务术语、干系人、合规红线、数据 quirks 与阶段历史。
纯标准库、不连 LightMem 服务、不写网络；文件位置契约：协调仓 `discovery/<组>.memory.json`。

文件格式（跨仓唯一口径，不许改）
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

CLI
    python scripts/fde_memory.py init --series fde-v02 --out ./discovery [--force]
    python scripts/fde_memory.py add-term <file> --term 术语 --meaning 含义
    python scripts/fde_memory.py add-stakeholder <file> --name 姓名 --role 角色
    python scripts/fde_memory.py add-redline <file> --text 红线
    python scripts/fde_memory.py add-quirk <file> --text 现象
    python scripts/fde_memory.py add-history <file> --summary 摘要 [--date YYYY-MM-DD]
    python scripts/fde_memory.py export <file> [--md | --json]
    python scripts/fde_memory.py check <file> [--strict] [--json]
    python scripts/fde_memory.py from-discovery <discovery.md> [--out 文件] [--force] [--dry-run]
    python scripts/fde_memory.py from-discovery <组> --merge [--into 文件] [--hive-dir 目录] [--dry-run] [--json]
    python scripts/fde_memory.py redact <file> [--out 副本] [--force]
    python scripts/fde_memory.py diff <a.json> <b.json> [--json]
    python scripts/fde_memory.py query <关键词> [--file FILE] [--json]
    python scripts/fde_memory.py redact <file> [--rules 规则.json] [--out 副本] [--json] [--force]
    python scripts/fde_memory.py check <file> [--strict] [--rules 规则.json] [--summary] [--json]

`from-discovery`（T-1408）：从 `discovery/<组>.md` 抽草稿，**只抽不编**——文档没有的字段留空。
`redact` / `check --strict`（T-1409）：业务记忆快照会进 hiveteam 业务视图，不许夹带内部路径 /
内网地址 / 内部机器名 / 密钥；`redact` 出脱敏副本（不改原文件），`check --strict` 命中即 ERROR。
`diff`（T-1435）：只读比较两份快照，输出各列表 added / removed / changed。
`query`（T-1437）：按关键词跨五个列表大小写不敏感检索（只读）。
`redact --rules` / `check --summary`（T-1438）：叠加可配置脱敏规则并输出不回显原文的脱敏摘要。
`rules list` / `redact --builtin`（T-1471）：内置规则库（显式启用，不改变默认脱敏行为）。
`publish <file> --to <dir>`（T-1469）：校验后原子发布到业务视图目录 `<dir>/<series>.memory.json`。
`history save/list/restore`（T-1468）：快照版本历史落盘与一键恢复（默认 dry-run，--apply 才写）。
`history prune/diff`（T-1513）：按保留数清理旧历史版本（默认 dry-run，--apply 才删）+ 比较两版历史快照。
`merge <base> <theirs> --out FILE`（T-1514）：合并两份快照（列表按条目去重合并，标量冲突按 --prefer）。
`sign` / `verify`（T-1515）：快照内容完整性签名与验签（fde.memory.sig/v1，HMAC-SHA256）。
`rules export/import/test`（T-1516）：脱敏规则库导出（fde.redact.rules/v1）、导入校验去重与试跑（片段脱敏）。
`query`（T-1517）：多关键词 AND/OR（`--any`）、`--field` 字段过滤、`--json` 输出 hits（含 score），单关键词输出保持兼容。
`report`（T-1572）：快照可读报告（md/html，HTML 单文件内联 CSS 无外链并全转义，fde.memory.report/v1）。
`diff --format md|html [--out FILE]`（T-1573）：差异报告 md/html（复用既有 diff 语义，HTML 内联无外链全转义）。
`history verify <组>`（T-1574）：遍历历史快照及 .sig.json 批量验签（fde.memory.history.verify/v1）。
`bundle` / `bundle verify`（T-1575）：记忆离线交接包（快照+历史/规则+manifest）与完整性校验。
`query --min-score N --limit N`（T-1576）：按命中分数阈值与条数收敛（JSON 增 total 与 limit）。
`rules lint FILE`（T-1577）：脱敏规则库体检（fde.redact.rules.lint/v1，有 error exit 1，不改规则文件）。
`scan <file>`（T-1578）：敏感扫描，返回命中规则/字段/脱敏片段（不输出原文），有命中 exit 1。
"""

from __future__ import annotations

import argparse
import copy
import datetime as dt
import hashlib
import hmac
import json
import zipfile
import os
import re
import sys
from pathlib import Path

SCHEMA = "fde.memory/v1"
DIFF_SCHEMA = "fde.memory.diff/v1"
QUERY_SCHEMA = "fde.memory.query/v1"
RULES_SCHEMA = "fde.memory.redact-rules/v1"
SUMMARY_SCHEMA = "fde.memory.redact-summary/v1"
BUILTIN_RULES_SCHEMA = "fde.memory.rules/v1"
SIG_SCHEMA = "fde.memory.sig/v1"
SIG_ALGORITHM = "HMAC-SHA256"
REDACT_RULES_SCHEMA = "fde.redact.rules/v1"
RULES_LIBRARY_ENV = "HIVE_FDE_REDACT_RULES"
REPORT_SCHEMA = "fde.memory.report/v1"
HISTORY_VERIFY_SCHEMA = "fde.memory.history.verify/v1"
BUNDLE_SCHEMA = "fde.memory.bundle/v1"
BUNDLE_VERIFY_SCHEMA = "fde.memory.bundle.verify/v1"
RULES_LINT_SCHEMA = "fde.redact.rules.lint/v1"
SCAN_SCHEMA = "fde.memory.scan/v1"
SCAN_DEFAULT_BUILTIN = "phone_cn,email"
DIFF_FIELDS = ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history")
SERIES_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,31}$")
DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
SUFFIX = ".memory.json"

# 隐私 / 内部信息泄漏规则（T-1409；口径对齐 hiveteam `scripts/public_projection.py`）：
#   * `check` 非 strict：只出 WARN（T-1407 既有行为不变）；
#   * `check --strict`：命中即 ERROR（列出字段路径，非零退出）；
#   * `redact`：把命中替换成 `[已脱敏]` 写成副本，默认不碰原文件。
# 内部机器名清单（对齐 hiveteam `DEFAULT_INTERNAL_NAMES`），可用 env 覆盖。
INTERNAL_NAMES_ENV = "FDE_MEMORY_INTERNAL_NAMES"
DEFAULT_INTERNAL_NAMES = (
    "skywalk",
    "doubao-win",
    "doubao-win10",
    "scnet-win",
    "workbuddy",
    "fb98-dsh",
    "fb88-dsh",
    "mac-trae",
    "trae-win",
)
REDACTED = "[已脱敏]"

# (正则, 泄漏类别)；类别用词与 T-1407 的 WARN 文案保持一致
_LEAK_PATTERNS = (
    (re.compile(r"(?<![\w.-])/(?:home|Users|root)/"), "内部路径"),
    (re.compile(r"\b[A-Za-z]:\\"), "内部路径"),
    (re.compile(r"\b192\.168\.\d{1,3}\.\d{1,3}\b"), "内网 IP"),
    (re.compile(r"\b10\.\d{1,3}\.\d{1,3}\.\d{1,3}\b"), "内网 IP"),
    (re.compile(r"\b172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3}\b"), "内网 IP"),
    (re.compile(r"\bnsec1[0-9a-z]{20,}\b", re.I), "凭据/密钥"),
    (re.compile(r"(?i)\b(?:api[_-]?key|secret|password|passwd|token|bearer)\b\s*[:=]\s*\S+"), "凭据/密钥"),
    (re.compile(r"\bsk-[A-Za-z0-9]{8,}"), "凭据/密钥"),
    (re.compile(r"\bgh[pousr]_[A-Za-z0-9]{16,}\b"), "凭据/密钥"),
)

# 64 位 hex 只在「键名像密钥」时才算泄漏（对齐 hiveteam 的 assert_public）
_SECRET_KEY_RE = re.compile(r"(?:secret|private|passwd|password|token|nsec|_key$|keyfile)", re.I)
_HEX64_RE = re.compile(r"^[0-9a-fA-F]{64}$")


class FdeMemoryError(ValueError):
    """输入/文件/结构不合法；CLI 据此拒绝（非零退出），不静默改值。"""


def _now_iso(now=None) -> str:
    if now is None:
        return dt.datetime.now().astimezone().isoformat(timespec="seconds")
    if isinstance(now, dt.datetime):
        if now.tzinfo is None:
            now = now.astimezone()
        return now.isoformat(timespec="seconds")
    if isinstance(now, str):
        return now
    raise FdeMemoryError("now 必须是 datetime 或 ISO 时间字符串")


def valid_series(series) -> bool:
    return isinstance(series, str) and bool(SERIES_RE.fullmatch(series))


def empty_snapshot(series, now=None) -> dict:
    """创建空快照（数组字段均可为空）。"""
    if not valid_series(series):
        raise FdeMemoryError(f"组名不合法：{series!r}（应匹配 {SERIES_RE.pattern}）")
    return {
        "schema": SCHEMA,
        "series": series,
        "updated_at": _now_iso(now),
        "glossary": [],
        "stakeholders": [],
        "compliance_redlines": [],
        "data_quirks": [],
        "history": [],
    }


def _check_snapshot_shape(data) -> None:
    if not isinstance(data, dict):
        raise FdeMemoryError("快照顶层必须是 JSON 对象")
    if data.get("schema") != SCHEMA:
        raise FdeMemoryError(f"schema 必须是 {SCHEMA!r}，收到 {data.get('schema')!r}")
    if not valid_series(data.get("series")):
        raise FdeMemoryError(f"series 不合法：{data.get('series')!r}")
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        if key not in data:
            raise FdeMemoryError(f"缺少字段：{key}")
        if not isinstance(data[key], list):
            raise FdeMemoryError(f"{key} 必须是数组")


def load_snapshot(path) -> dict:
    """读取快照；坏 JSON / 结构不对抛 FdeMemoryError。"""
    p = Path(path)
    if not p.is_file():
        raise FdeMemoryError(f"快照文件不存在：{p}")
    try:
        data = json.loads(p.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise FdeMemoryError(f"快照不是合法 JSON：{p}（{exc}）") from exc
    _check_snapshot_shape(data)
    return data


def save_snapshot(path, data: dict) -> Path:
    """原子写入快照（同目录 .tmp 再 replace；自动 mkdir -p）。"""
    _check_snapshot_shape(data)
    p = Path(path)
    p.parent.mkdir(parents=True, exist_ok=True)
    tmp = p.with_name(p.name + f".tmp.{os.getpid()}")
    tmp.write_text(json.dumps(data, ensure_ascii=False, indent=2) + "\n", encoding="utf-8")
    os.replace(tmp, p)
    return p


def snapshot_path_for(out_dir, series) -> Path:
    if not valid_series(series):
        raise FdeMemoryError(f"组名不合法：{series!r}（应匹配 {SERIES_RE.pattern}）")
    return Path(out_dir) / f"{series}{SUFFIX}"


def expected_series_from_filename(path) -> str | None:
    name = Path(path).name
    if not name.endswith(SUFFIX):
        return None
    return name[: -len(SUFFIX)]


# --------------------------------------------------------------------------- #
# 追加操作（重复 → 报错，口径明确）
# --------------------------------------------------------------------------- #
def _bump(data: dict, now=None) -> None:
    new = _now_iso(now)
    if now is None:
        # 同一秒内连续追加也要让 updated_at 单调前进，便于追溯
        try:
            old_dt = dt.datetime.fromisoformat(str(data.get("updated_at", "")).replace("Z", "+00:00"))
            new_dt = dt.datetime.fromisoformat(new)
            if new_dt <= old_dt:
                new = (old_dt + dt.timedelta(seconds=1)).isoformat(timespec="seconds")
        except ValueError:
            pass
    data["updated_at"] = new


def add_term(data: dict, term, meaning, now=None) -> dict:
    term = (term or "").strip() if isinstance(term, str) else ""
    meaning = (meaning or "").strip() if isinstance(meaning, str) else ""
    if not term or not meaning:
        raise FdeMemoryError("--term 和 --meaning 都不能为空")
    for item in data.get("glossary", []):
        if isinstance(item, dict) and str(item.get("term", "")).strip().lower() == term.lower():
            raise FdeMemoryError(f"术语已存在：{term}（不重复追加）")
    data.setdefault("glossary", []).append({"term": term, "meaning": meaning})
    _bump(data, now)
    return data


def add_stakeholder(data: dict, name, role, now=None) -> dict:
    name = (name or "").strip() if isinstance(name, str) else ""
    role = (role or "").strip() if isinstance(role, str) else ""
    if not name or not role:
        raise FdeMemoryError("--name 和 --role 都不能为空")
    for item in data.get("stakeholders", []):
        if isinstance(item, dict) and str(item.get("name", "")).strip() == name:
            raise FdeMemoryError(f"干系人已存在：{name}（不重复追加）")
    data.setdefault("stakeholders", []).append({"name": name, "role": role})
    _bump(data, now)
    return data


def _add_str_item(data: dict, field: str, text, now=None, label="条目") -> dict:
    text = (text or "").strip() if isinstance(text, str) else ""
    if not text:
        raise FdeMemoryError(f"--text 不能为空（{label}）")
    if text in data.get(field, []):
        raise FdeMemoryError(f"{label}已存在：{text}（不重复追加）")
    data.setdefault(field, []).append(text)
    _bump(data, now)
    return data


def add_redline(data: dict, text, now=None) -> dict:
    return _add_str_item(data, "compliance_redlines", text, now, label="合规红线")


def add_quirk(data: dict, text, now=None) -> dict:
    return _add_str_item(data, "data_quirks", text, now, label="数据 quirk")


def add_history(data: dict, summary, date=None, now=None) -> dict:
    summary = (summary or "").strip() if isinstance(summary, str) else ""
    if not summary:
        raise FdeMemoryError("--summary 不能为空")
    if date is None:
        date = dt.date.today().isoformat()
    if not isinstance(date, str) or not DATE_RE.fullmatch(date):
        raise FdeMemoryError("--date 必须是 YYYY-MM-DD")
    try:
        dt.datetime.strptime(date, "%Y-%m-%d")
    except ValueError as exc:
        raise FdeMemoryError(f"--date 不是合法日期：{date}") from exc
    for item in data.get("history", []):
        if isinstance(item, dict) and item.get("date") == date and str(item.get("summary", "")).strip() == summary:
            raise FdeMemoryError(f"同日期同摘要的历史已存在：{date} {summary}（不重复追加）")
    data.setdefault("history", []).append({"date": date, "summary": summary})
    _bump(data, now)
    return data


# --------------------------------------------------------------------------- #
# 隐私脱敏（T-1409）
# --------------------------------------------------------------------------- #
def internal_names() -> tuple:
    """内部机器名清单：`FDE_MEMORY_INTERNAL_NAMES`（逗号分隔）可覆盖默认值。"""
    raw = os.environ.get(INTERNAL_NAMES_ENV, "").strip()
    if not raw:
        return DEFAULT_INTERNAL_NAMES
    names = tuple(x.strip() for x in raw.split(",") if x.strip())
    return names or DEFAULT_INTERNAL_NAMES


def _internal_name_re(name: str):
    """机器名边界匹配：前后不接词字符 / 点 / 连字符（与 hiveteam 一致）。"""
    return re.compile(r"(?<![\w.-])%s(?![\w.-])" % re.escape(name))


def text_leaks(text) -> list:
    """扫一段文本，返回 [(类别, 命中片段)]（不含机器名）。"""
    if not isinstance(text, str):
        return []
    found = []
    for pattern, kind in _LEAK_PATTERNS:
        for m in pattern.finditer(text):
            found.append((kind, m.group(0)[:80]))
    for name in internal_names():
        if len(name) < 4:
            continue  # 太短的机器名容易误伤业务词，与 hiveteam 同口径
        for m in _internal_name_re(name).finditer(text):
            found.append(("内部机器名", m.group(0)))
    return found


def find_leaks(data, path: str = "") -> list:
    """递归找泄漏：返回 [{"path", "kind", "sample"}]，path 是字段路径。"""
    leaks: list = []
    if isinstance(data, dict):
        for key, value in data.items():
            here = f"{path}.{key}" if path else str(key)
            if isinstance(value, str) and _SECRET_KEY_RE.search(str(key)) and _HEX64_RE.match(value.strip()):
                leaks.append({"path": here, "kind": "凭据/密钥", "sample": value.strip()[:16] + "…"})
                continue
            leaks.extend(find_leaks(value, here))
        return leaks
    if isinstance(data, (list, tuple)):
        for index, item in enumerate(data):
            leaks.extend(find_leaks(item, f"{path}[{index}]" if path else f"[{index}]"))
        return leaks
    if isinstance(data, str):
        seen = set()
        for kind, sample in text_leaks(data):
            key = (kind, sample)
            if key in seen:
                continue
            seen.add(key)
            leaks.append({"path": path or "$", "kind": kind, "sample": sample})
    return leaks


def redact_text(text, extra_rules=None) -> str:
    """把泄漏形状替换成 `[已脱敏]`（机器名与自定义规则也一并打码）。"""
    if not isinstance(text, str):
        return text
    out = text
    for pattern, _kind in _LEAK_PATTERNS:
        out = pattern.sub(REDACTED, out)
    for name in internal_names():
        if len(name) < 4:
            continue
        out = _internal_name_re(name).sub(REDACTED, out)
    for _rule_name, rule_re in extra_rules or ():
        out = rule_re.sub(REDACTED, out)
    return out


def redact_snapshot(data, extra_rules=None):
    """返回脱敏后的深拷贝（不改入参）；结构与类型保持不变。"""
    if isinstance(data, dict):
        out = {}
        for key, value in data.items():
            if isinstance(value, str) and _SECRET_KEY_RE.search(str(key)) and _HEX64_RE.match(value.strip()):
                out[key] = REDACTED
            else:
                out[key] = redact_snapshot(value, extra_rules)
        return out
    if isinstance(data, list):
        return [redact_snapshot(item, extra_rules) for item in data]
    if isinstance(data, str):
        return redact_text(data, extra_rules)
    return data


# --------------------------------------------------------------------------- #
# 可配置脱敏规则 + 脱敏摘要（T-1438：摘要不回显任何原文/敏感值）
# --------------------------------------------------------------------------- #
def load_redact_rules(path) -> list:
    """加载 `fde.memory.redact-rules/v1` 规则文件，返回 [(规则名, 编译后正则)]。"""
    p = Path(path)
    if not p.is_file():
        raise FdeMemoryError(f"规则文件不存在：{p}")
    try:
        data = json.loads(p.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise FdeMemoryError(f"规则文件不是合法 JSON：{p}（{exc}）") from exc
    if not isinstance(data, dict):
        raise FdeMemoryError("规则文件顶层必须是 JSON 对象")
    if data.get("schema") != RULES_SCHEMA:
        raise FdeMemoryError(f"规则文件 schema 必须是 {RULES_SCHEMA!r}，收到 {data.get('schema')!r}")
    patterns = data.get("patterns")
    if not isinstance(patterns, list):
        raise FdeMemoryError("规则文件 patterns 必须是数组")
    compiled: list = []
    for index, item in enumerate(patterns):
        where = f"patterns[{index}]"
        if not isinstance(item, dict):
            raise FdeMemoryError(f"{where} 必须是对象（含 name/regex）")
        name = item.get("name")
        regex = item.get("regex")
        if not isinstance(name, str) or not name.strip():
            raise FdeMemoryError(f"{where}.name 不能为空")
        if not isinstance(regex, str) or not regex:
            raise FdeMemoryError(f"{where}.regex 不能为空")
        try:
            compiled_re = re.compile(regex)
        except re.error as exc:
            raise FdeMemoryError(f"{where}.regex 无法编译（{name.strip()}）：{exc}") from exc
        compiled.append((name.strip(), compiled_re))
    return compiled


# --------------------------------------------------------------------------- #
# 内置脱敏规则库（T-1471：显式启用，不改变默认脱敏行为）
# --------------------------------------------------------------------------- #
_BUILTIN_REDACT_RULES = (
    {
        "name": "phone_cn",
        "description": "中国大陆手机号（11 位）",
        "regex": r"(?<!\d)1[3-9]\d{9}(?!\d)",
    },
    {
        "name": "email",
        "description": "电子邮箱地址",
        "regex": r"[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}",
    },
    {
        "name": "id_card_cn",
        "description": "中国大陆 18 位身份证号",
        "regex": r"(?<![0-9A-Za-z])[1-9]\d{5}(?:18|19|20)\d{2}(?:0[1-9]|1[0-2])(?:0[1-9]|[12]\d|3[01])\d{3}[\dXx](?![0-9A-Za-z])",
    },
    {
        "name": "bank_card",
        "description": "16–19 位银行卡号（允许按 4 位分组空格/连字符）",
        "regex": r"(?<!\d)(?:\d{4}[ -]?){3}\d{4}(?:[ -]?\d{1,3})?(?!\d)",
    },
    {
        "name": "private_ip",
        "description": "内网 IP（10./172.16-31./192.168.）",
        "regex": r"(?<![\d.])(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})(?![\d.])",
    },
    {
        "name": "url_token",
        "description": "URL 查询串中 token= / key= / access_token= 后的值",
        "regex": r"(?i)(?:(?<=[?&]token=)[^&#\s\"']+|(?<=[?&]key=)[^&#\s\"']+|(?<=[?&]access_token=)[^&#\s\"']+)",
    },
)


def builtin_redact_patterns() -> list:
    """返回内置脱敏规则列表：每条含 name / description / regex（可编译）。"""
    return [dict(item) for item in _BUILTIN_REDACT_RULES]


def load_builtin_rules(names) -> list:
    """把 `--builtin` 参数（逗号分隔字符串或列表）解析为 [(规则名, 编译后正则)]。

    未知规则名/空名抛 FdeMemoryError；取值 None 返回空列表。
    """
    if names is None:
        return []
    raw_items = [names] if isinstance(names, str) else list(names)
    wanted: list[str] = []
    for raw in raw_items:
        for part in str(raw).split(","):
            name = part.strip()
            if not name:
                continue
            if name not in wanted:
                wanted.append(name)
    if not wanted:
        raise FdeMemoryError("--builtin 需要至少一个内置规则名")
    known = {item["name"]: item for item in _BUILTIN_REDACT_RULES}
    unknown = [name for name in wanted if name not in known]
    if unknown:
        raise FdeMemoryError(
            f"未知内置规则：{', '.join(unknown)}（可选：{', '.join(item['name'] for item in _BUILTIN_REDACT_RULES)}）"
        )
    return [(name, re.compile(known[name]["regex"])) for name in wanted]


# --------------------------------------------------------------------------- #
# 脱敏规则库导入导出与试跑（T-1516）
#
#   * 规则库文件 schema：`fde.redact.rules/v1` → `{"schema","rules":[{"name","description","regex"}]}`；
#   * 自定义规则库缺省路径：`HIVE_FDE_REDACT_RULES` 或 `~/.hive/fde_redact_rules.json`
#     （`rules import` 缺省写这里 / `--rules-out` 覆盖；`rules export` 从这里读自定义规则并叠加内置）；
#   * `rules test` 命中片段一律脱敏为「前 2 后 2」（长度 <=4 全掩码），输出绝不回显原文敏感串。
# --------------------------------------------------------------------------- #
def default_rules_library_path() -> Path:
    """自定义脱敏规则库路径：`HIVE_FDE_REDACT_RULES` 或 `~/.hive/fde_redact_rules.json`。"""
    raw = os.environ.get(RULES_LIBRARY_ENV, "").strip()
    if raw:
        return Path(raw).expanduser()
    return Path.home() / ".hive" / "fde_redact_rules.json"


def _normalize_rule_items(items) -> tuple:
    """校验规则数组并去重（同名保留首个）。返回 `(规则列表, 重复跳过数)`。"""
    if not isinstance(items, list):
        raise FdeMemoryError("规则库 rules 必须是数组")
    out: list = []
    seen: set = set()
    duplicates = 0
    for index, item in enumerate(items):
        where = f"rules[{index}]"
        if not isinstance(item, dict):
            raise FdeMemoryError(f"{where} 必须是对象（含 name/description/regex）")
        name = item.get("name")
        regex = item.get("regex")
        description = item.get("description", "")
        if not isinstance(name, str) or not name.strip():
            raise FdeMemoryError(f"{where}.name 不能为空")
        if not isinstance(regex, str) or not regex:
            raise FdeMemoryError(f"{where}.regex 不能为空")
        if description is not None and not isinstance(description, str):
            raise FdeMemoryError(f"{where}.description 必须是字符串")
        try:
            re.compile(regex)
        except re.error as exc:
            raise FdeMemoryError(f"{where}.regex 无法编译（{name.strip()}）：{exc}") from exc
        clean_name = name.strip()
        if clean_name in seen:
            duplicates += 1
            continue
        seen.add(clean_name)
        out.append({
            "name": clean_name,
            "description": (description or "").strip(),
            "regex": regex,
        })
    return out, duplicates


def _read_rules_library(path) -> tuple:
    """读取规则库文件（`fde.redact.rules/v1`；兼容旧 `fde.memory.redact-rules/v1` 的 patterns）。

    返回 `(规则列表, 文件内重复跳过数)`；缺文件/坏 JSON/坏 schema/坏 regex 抛 FdeMemoryError。
    """
    p = Path(path)
    if not p.is_file():
        raise FdeMemoryError(f"规则库文件不存在：{p}")
    try:
        data = json.loads(p.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise FdeMemoryError(f"规则库文件不是合法 JSON：{p}（{exc}）") from exc
    if not isinstance(data, dict):
        raise FdeMemoryError("规则库文件顶层必须是 JSON 对象")
    schema = data.get("schema")
    if schema == REDACT_RULES_SCHEMA:
        raw_items = data.get("rules")
    elif schema == RULES_SCHEMA:
        raw_items = data.get("patterns")
    else:
        raise FdeMemoryError(
            f"规则库文件 schema 必须是 {REDACT_RULES_SCHEMA!r}（或旧 {RULES_SCHEMA!r}），收到 {schema!r}"
        )
    return _normalize_rule_items(raw_items)


def load_rules_library(path) -> list:
    """读取并校验规则库文件，返回 `[{"name","description","regex"}]`（同名已去重）。"""
    rules, _dups = _read_rules_library(path)
    return rules


def _write_json_atomic(target: Path, payload: dict) -> bytes:
    if target.exists() and target.is_dir():
        raise FdeMemoryError(f"目标路径是目录：{target}")
    target.parent.mkdir(parents=True, exist_ok=True)
    content = (json.dumps(payload, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
    tmp = target.with_name(target.name + f".tmp.{os.getpid()}")
    try:
        tmp.write_bytes(content)
        os.replace(tmp, target)
    finally:
        if tmp.exists():
            try:
                tmp.unlink()
            except OSError:
                pass
    return content


def rules_export(out_file, library_path=None) -> dict:
    """导出内置 + 自定义规则为 `fde.redact.rules/v1` JSON（内置在前，自定义同名去重）。"""
    rules = builtin_redact_patterns()
    names = {item["name"] for item in rules}
    lib = Path(library_path) if library_path else default_rules_library_path()
    if lib.exists():
        for item in load_rules_library(lib):
            if item["name"] in names:
                continue
            rules.append(item)
            names.add(item["name"])
    payload = {"schema": REDACT_RULES_SCHEMA, "rules": rules}
    target = Path(out_file)
    content = _write_json_atomic(target, payload)
    return {
        "path": str(target),
        "schema": REDACT_RULES_SCHEMA,
        "count": len(rules),
        "names": [item["name"] for item in rules],
        "sha256": _sha256_bytes(content),
    }


def rules_import(file, merge: bool = False, rules_out=None) -> dict:
    """导入规则库文件并写入自定义规则库路径（缺省 `~/.hive/fde_redact_rules.json`）。

    缺省只写导入规则（覆盖目标库）；`--merge` 先放内置规则、再保留目标库既有规则，最后追加
    导入的新规则（同名去重：已存在则跳过并计入 skipped）。
    """
    imported, inner_dups = _read_rules_library(file)
    target = Path(rules_out) if rules_out else default_rules_library_path()
    combined: list = []
    names: set = set()
    skipped = inner_dups
    if merge:
        for item in builtin_redact_patterns():
            combined.append(item)
            names.add(item["name"])
        if target.exists():
            existing, _existing_dups = _read_rules_library(target)
            for item in existing:
                if item["name"] in names:
                    continue
                combined.append(item)
                names.add(item["name"])
    added = 0
    for item in imported:
        if item["name"] in names:
            skipped += 1
            continue
        combined.append(item)
        names.add(item["name"])
        added += 1
    payload = {"schema": REDACT_RULES_SCHEMA, "rules": combined}
    content = _write_json_atomic(target, payload)
    return {
        "path": str(target),
        "schema": REDACT_RULES_SCHEMA,
        "merge": bool(merge),
        "imported": added,
        "skipped": skipped,
        "total": len(combined),
        "names": [item["name"] for item in combined],
        "sha256": _sha256_bytes(content),
    }


def rules_lint(file) -> dict:
    """体检脱敏规则库：规则名/正则编译/替换串/重复等校验。

    返回 `fde.redact.rules.lint/v1` `{schema, ok, errors, warnings}`；只读，不改规则文件。
    文件不存在抛 FdeMemoryError（exit 2）；内容层面的问题都记入 errors 且 ok=False（exit 1）。
    """
    p = Path(file)
    if not p.is_file():
        raise FdeMemoryError(f"规则库文件不存在：{p}")
    errors: list = []
    warnings: list = []
    try:
        raw_text = p.read_text(encoding="utf-8")
    except OSError as exc:
        raise FdeMemoryError(f"读取规则库文件失败：{p}（{exc}）") from exc
    try:
        data = json.loads(raw_text)
    except ValueError as exc:
        return {"schema": RULES_LINT_SCHEMA, "ok": False,
                "errors": [f"规则库文件不是合法 JSON：{exc}"], "warnings": []}
    if not isinstance(data, dict):
        return {"schema": RULES_LINT_SCHEMA, "ok": False,
                "errors": ["规则库顶层必须是 JSON 对象"], "warnings": []}
    schema = data.get("schema")
    if schema == REDACT_RULES_SCHEMA:
        items = data.get("rules")
        items_key = "rules"
    elif schema == RULES_SCHEMA:
        items = data.get("patterns")
        items_key = "patterns"
        warnings.append(f"使用旧 schema {RULES_SCHEMA!r}，建议迁移到 {REDACT_RULES_SCHEMA!r}")
    else:
        errors.append(
            f"schema 必须是 {REDACT_RULES_SCHEMA!r}（或旧 {RULES_SCHEMA!r}），收到 {schema!r}"
        )
        items = data.get("rules") if "rules" in data else data.get("patterns")
        items_key = "rules" if "rules" in data else "patterns"
    if not isinstance(items, list):
        errors.append(f"{items_key} 必须是数组")
        items = []
    seen: dict = {}
    for index, item in enumerate(items):
        where = f"{items_key}[{index}]"
        if not isinstance(item, dict):
            errors.append(f"{where} 必须是对象（含 name/description/regex）")
            continue
        name = item.get("name")
        clean_name = None
        if not isinstance(name, str) or not name.strip():
            errors.append(f"{where}.name 不能为空")
        else:
            clean_name = name.strip()
            if clean_name != name:
                warnings.append(f"{where}.name 首尾含空白：{name!r}")
            if any(ch.isspace() for ch in clean_name):
                warnings.append(f"{where}.name 含空白字符：{clean_name!r}")
            if clean_name in seen:
                errors.append(
                    f"重复规则名：{clean_name!r}（{where} 与 {items_key}[{seen[clean_name]}]）"
                )
            else:
                seen[clean_name] = index
        description = item.get("description", "")
        if description is not None and not isinstance(description, str):
            errors.append(f"{where}.description 必须是字符串")
        elif isinstance(description, str) and not description.strip():
            warnings.append(f"{where}.description 为空")
        regex = item.get("regex")
        compiled = None
        if not isinstance(regex, str) or not regex:
            errors.append(f"{where}.regex 不能为空")
        else:
            try:
                compiled = re.compile(regex)
            except re.error as exc:
                errors.append(f"{where}.regex 无法编译（{clean_name or where}）：{exc}")
            else:
                if compiled.search(""):
                    warnings.append(f"{where}.regex 可匹配空串（{clean_name or where}）")
        for key in ("replacement", "replace"):
            if key in item:
                repl = item.get(key)
                if not isinstance(repl, str):
                    errors.append(f"{where}.{key}（替换串）必须是字符串")
                elif compiled is not None:
                    try:
                        compiled.sub(repl, "sample")
                    except re.error as exc:
                        errors.append(f"{where}.{key}（替换串）无效（{clean_name or where}）：{exc}")
        unknown = sorted(set(item) - {"name", "description", "regex", "replacement", "replace"})
        if unknown:
            warnings.append(f"{where} 含未知字段：{', '.join(unknown)}")
    return {"schema": RULES_LINT_SCHEMA, "ok": not errors, "errors": errors, "warnings": warnings}


def mask_snippet(text: str) -> str:
    """命中片段脱敏显示：前 2 后 2，中间打星；长度 <=4 全掩码。"""
    s = str(text)
    if len(s) <= 4:
        return "*" * len(s)
    return s[:2] + "*" * (len(s) - 4) + s[-2:]


def _scan_strings(value, path: str = ""):
    """递归产出 (字段路径, 字符串值) 对（只产出字符串叶子）。"""
    if isinstance(value, dict):
        for key, child in value.items():
            here = f"{path}.{key}" if path else str(key)
            yield from _scan_strings(child, here)
        return
    if isinstance(value, (list, tuple)):
        for index, child in enumerate(value):
            here = f"{path}[{index}]" if path else f"[{index}]"
            yield from _scan_strings(child, here)
        return
    if isinstance(value, str):
        yield path or "$", value


def scan_snapshot(file, rules_file=None, builtin=None) -> dict:
    """扫描快照敏感信息：返回命中规则/字段/脱敏片段（绝不输出原文）。

    规则集：`--builtin` 指定内置子集；`--rules` 叠加自定义规则库；
    两者都未给时缺省启用 `phone_cn,email`。有命中 ok=False（CLI exit 1）。
    """
    src = Path(file)
    data = load_snapshot(src)
    compiled: list = []
    if builtin is not None:
        compiled.extend(load_builtin_rules(builtin))
    elif rules_file is None:
        compiled.extend(load_builtin_rules(SCAN_DEFAULT_BUILTIN))
    if rules_file is not None:
        for item in load_rules_library(rules_file):
            compiled.append((item["name"], re.compile(item["regex"])))
    hits: list = []
    for field, text in _scan_strings(data):
        for rule_name, pattern in compiled:
            for match in pattern.finditer(text):
                hits.append({
                    "rule": rule_name,
                    "field": field,
                    "snippet": mask_snippet(match.group(0)),
                })
    return {
        "schema": SCAN_SCHEMA,
        "file": str(src),
        "ok": not hits,
        "count": len(hits),
        "hits": hits,
    }


def rules_self_test(text, builtin=None, rules_file=None) -> dict:
    """试跑脱敏规则：返回每条规则命中数与脱敏片段（不回显原文敏感串）。

    规则集：给了 `--builtin` 用该子集，否则 --rules 缺省时用全部内置规则；
    给了 `--rules` 再叠加该文件规则（`fde.redact.rules/v1` 或旧 `fde.memory.redact-rules/v1`）。
    """
    if not isinstance(text, str) or text == "":
        raise FdeMemoryError("--text 不能为空")
    items: list = []
    if builtin is not None:
        builtin_map = {item["name"]: item for item in _BUILTIN_REDACT_RULES}
        for name, _compiled in load_builtin_rules(builtin):
            items.append(builtin_map[name])
    elif rules_file is None:
        items.extend(builtin_redact_patterns())
    if rules_file is not None:
        seen = {item["name"] for item in items}
        for item in load_rules_library(rules_file):
            if item["name"] in seen:
                continue
            items.append(item)
            seen.add(item["name"])

    rows: list = []
    total = 0
    for item in items:
        pattern = re.compile(item["regex"])
        hits = [mask_snippet(m.group(0)) for m in pattern.finditer(text)]
        total += len(hits)
        rows.append({
            "name": item["name"],
            "description": item.get("description", ""),
            "count": len(hits),
            "hits": hits,
        })
    return {"text_length": len(text), "total_hits": total, "rules": rows}


def _find_rule_leaks(data, rules, path: str = "") -> list:
    """递归找自定义/内置规则命中：返回 [{"path", "kind", "sample"}]。"""
    leaks: list = []
    if isinstance(data, dict):
        for key, value in data.items():
            here = f"{path}.{key}" if path else str(key)
            leaks.extend(_find_rule_leaks(value, rules, here))
        return leaks
    if isinstance(data, (list, tuple)):
        for index, item in enumerate(data):
            leaks.extend(_find_rule_leaks(item, rules, f"{path}[{index}]" if path else f"[{index}]"))
        return leaks
    if isinstance(data, str):
        for rule_name, rule_re in rules or ():
            for match in rule_re.finditer(data):
                leaks.append({
                    "path": path or "$",
                    "kind": f"内置规则 {rule_name}",
                    "sample": match.group(0)[:80],
                })
    return leaks


def _add_match_count(counts: dict, name: str, text: str, pattern) -> None:
    n = sum(1 for _ in pattern.finditer(text))
    if n:
        counts[name] = counts.get(name, 0) + n


def redact_summary(data: dict, extra_rules=None) -> dict:
    """统计快照中各规则命中次数；只返回规则名/计数，绝不回显原文。"""
    _check_snapshot_shape(data)
    counts: dict = {}

    def _walk(value, key=None):
        if isinstance(value, dict):
            for k, v in value.items():
                _walk(v, str(k))
            return
        if isinstance(value, list):
            for item in value:
                _walk(item)
            return
        if not isinstance(value, str):
            return
        if key is not None and _SECRET_KEY_RE.search(key) and _HEX64_RE.match(value.strip()):
            counts["凭据/密钥"] = counts.get("凭据/密钥", 0) + 1
            return
        for pattern, kind in _LEAK_PATTERNS:
            _add_match_count(counts, kind, value, pattern)
        for name in internal_names():
            if len(name) < 4:
                continue
            _add_match_count(counts, "内部机器名", value, _internal_name_re(name))
        for rule_name, rule_re in extra_rules or ():
            _add_match_count(counts, rule_name, value, rule_re)

    _walk(data)
    rules_hit = {name: counts[name] for name in sorted(counts) if counts[name] > 0}
    return {
        "schema": SUMMARY_SCHEMA,
        "redacted_count": sum(rules_hit.values()),
        "rules_hit": rules_hit,
    }


def _scrub_report(report: dict, data: dict, extra_rules=None) -> dict:
    """把校验报告中的泄漏样本替换掉，保证 --summary 输出不回显原文/敏感值。"""
    leaks = list(find_leaks(data))
    if extra_rules:
        leaks.extend(_find_rule_leaks(data, extra_rules))
    samples = sorted(
        {leak["sample"] for leak in leaks if leak.get("sample")},
        key=len,
        reverse=True,
    )

    def _scrub(text: str) -> str:
        out = text
        for sample in samples:
            if sample and sample in out:
                out = out.replace(sample, "[已隐去]")
        return out

    scrubbed = dict(report)
    scrubbed["errors"] = [_scrub(str(e)) for e in report.get("errors", [])]
    scrubbed["warnings"] = [_scrub(str(w)) for w in report.get("warnings", [])]
    return scrubbed


def default_redact_path(path) -> Path:
    """`<组>.memory.json` → 同目录 `<组>.redacted.json`。"""
    p = Path(path)
    name = p.name
    if name.endswith(SUFFIX):
        name = name[: -len(SUFFIX)] + ".redacted.json"
    else:
        name = name + ".redacted.json"
    return p.with_name(name)


def check_snapshot(data, path=None, strict: bool = False) -> dict:
    """schema / series / 类型 / 空项 / 泄漏校验。返回 {"ok", "strict", "errors", "warnings"}。"""
    errors: list[str] = []
    warnings: list[str] = []

    if not isinstance(data, dict):
        return {"ok": False, "strict": strict, "errors": ["快照顶层必须是 JSON 对象"], "warnings": []}

    if data.get("schema") != SCHEMA:
        errors.append(f"schema 必须是 {SCHEMA!r}，收到 {data.get('schema')!r}")

    series = data.get("series")
    if not valid_series(series):
        errors.append(f"series 不合法：{series!r}（应匹配 {SERIES_RE.pattern}）")
    elif path is not None:
        expected = expected_series_from_filename(path)
        if expected is None:
            errors.append(f"文件名应为 <组>{SUFFIX}，实际 {Path(path).name}")
        elif expected != series:
            errors.append(f"series 与文件名不一致：series={series!r}，文件名={Path(path).name!r}")

    updated_at = data.get("updated_at")
    if not isinstance(updated_at, str) or not updated_at.strip():
        errors.append("updated_at 缺失或不是非空字符串")
    else:
        try:
            dt.datetime.fromisoformat(updated_at.replace("Z", "+00:00"))
        except ValueError:
            errors.append(f"updated_at 不是合法 ISO 时间：{updated_at!r}")

    def _need_list(key):
        val = data.get(key)
        if not isinstance(val, list):
            errors.append(f"{key} 缺失或不是数组")
            return None
        return val

    # glossary
    glossary = _need_list("glossary")
    if glossary is not None:
        if not glossary:
            warnings.append("glossary 为空（建议补充业务术语）")
        seen_terms = set()
        for i, item in enumerate(glossary):
            where = f"glossary[{i}]"
            if not isinstance(item, dict):
                errors.append(f"{where} 必须是对象（含 term/meaning）")
                continue
            term = item.get("term")
            meaning = item.get("meaning")
            if not isinstance(term, str) or not term.strip():
                errors.append(f"{where}.term 为空或不是字符串")
            if not isinstance(meaning, str) or not meaning.strip():
                errors.append(f"{where}.meaning 为空或不是字符串")
            if isinstance(term, str) and term.strip():
                key = term.strip().lower()
                if key in seen_terms:
                    warnings.append(f"{where}.term 重复：{term}")
                seen_terms.add(key)

    # stakeholders
    stakeholders = _need_list("stakeholders")
    if stakeholders is not None:
        if not stakeholders:
            warnings.append("stakeholders 为空（建议补充关键干系人）")
        seen_names = set()
        for i, item in enumerate(stakeholders):
            where = f"stakeholders[{i}]"
            if not isinstance(item, dict):
                errors.append(f"{where} 必须是对象（含 name/role）")
                continue
            name = item.get("name")
            role = item.get("role")
            if not isinstance(name, str) or not name.strip():
                errors.append(f"{where}.name 为空或不是字符串")
            if not isinstance(role, str) or not role.strip():
                errors.append(f"{where}.role 为空或不是字符串")
            if isinstance(name, str) and name.strip():
                if name.strip() in seen_names:
                    warnings.append(f"{where}.name 重复：{name}")
                seen_names.add(name.strip())

    # string lists
    for key, label in (("compliance_redlines", "合规红线"), ("data_quirks", "数据 quirk")):
        arr = _need_list(key)
        if arr is None:
            continue
        if not arr:
            warnings.append(f"{key} 为空（建议补充{label}）")
        seen = set()
        for i, item in enumerate(arr):
            where = f"{key}[{i}]"
            if not isinstance(item, str) or not item.strip():
                errors.append(f"{where} 为空或不是字符串")
                continue
            if item.strip() in seen:
                warnings.append(f"{where} 重复：{item}")
            seen.add(item.strip())

    # history
    history = _need_list("history")
    if history is not None:
        if not history:
            warnings.append("history 为空（建议记录阶段摘要）")
        for i, item in enumerate(history):
            where = f"history[{i}]"
            if not isinstance(item, dict):
                errors.append(f"{where} 必须是对象（含 date/summary）")
                continue
            day = item.get("date")
            summary = item.get("summary")
            if not isinstance(day, str) or not DATE_RE.fullmatch(day):
                errors.append(f"{where}.date 必须是 YYYY-MM-DD")
            else:
                try:
                    dt.datetime.strptime(day, "%Y-%m-%d")
                except ValueError:
                    errors.append(f"{where}.date 不是合法日期：{day}")
            if not isinstance(summary, str) or not summary.strip():
                errors.append(f"{where}.summary 为空或不是字符串")

    # 隐私泄漏（T-1409）：非 strict 仍只是 WARN（T-1407 行为不变）；
    # strict 时升级为 ERROR 并逐条列字段路径。
    for leak in find_leaks(data):
        msg = f"{leak['path']} {'含' if strict else '疑似含'}{leak['kind']}"
        if strict:
            errors.append(f"{msg}：{leak['sample']}")
        else:
            warnings.append(msg)

    ok = not errors and (not strict or not warnings)
    return {"ok": ok, "strict": bool(strict), "errors": errors, "warnings": warnings}


# --------------------------------------------------------------------------- #
# 从 Discovery 文档抽草稿（T-1408：只抽不编）
#
# 解析对象（`discovery/<组>.md`，T-1395 模板 v0.2）：
#   * 机读行 `> 关联任务组：<组>`、`> 业务负责人签字：<姓名>（<角色>）`、`> 当前状态：...`；
#   * 8 字段表格 `| 字段 | 内容 |`（兼容 `- 字段：内容` 写法）；
#   * 可选节 `## 业务术语表`（`| 术语 | 含义 | 业务方说法 |`）、
#     `## 组织与干系人`（`| 姓名 | 角色 | 关注点 |`）、`## 合规红线`、`## 数据 quirks`（无序列表）。
#
# 抽取口径（都是「照抄」，缺了就留空，不写占位假值）：
#   * `glossary.meaning` 取「含义」列；该列为空时退到「业务方说法」列（原文照抄，不改写）；
#   * `stakeholders` 只有姓名 / 角色两字段（契约如此），「关注点」列不外扩；
#   * 含 `<`（模板占位）或以「（示例）」结尾的项视为模板残留，跳过不抽；
#   * 自由文本（8 字段正文）不参与术语/红线/quirks 抽取——不从散文里硬造条目。
# --------------------------------------------------------------------------- #
DISCOVERY_FIELDS = (
    "客户原始诉求",
    "真实问题假设",
    "伪需求 / 排除项",
    "最小验证实验",
    "成功标准",
    "业务负责人签字",
    "当前状态",
    "关联任务组",
)

SECTION_GLOSSARY = "业务术语表"
SECTION_STAKEHOLDERS = "组织与干系人"
SECTION_REDLINES = "合规红线"
SECTION_QUIRKS = "数据 quirks"

_MACHINE_LINE_RE = re.compile(r"^>\s*(?P<key>[^：:]{1,24}?)\s*[：:]\s*(?P<val>\S.*?)\s*$")
_FIELD_LINE_RE = re.compile(r"^[-*+]\s*(?P<key>[^：:]{1,24}?)\s*[：:]\s*(?P<val>.*)$")
_HEADING_RE = re.compile(r"^(?P<hashes>#{1,6})\s+(?P<text>.*?)\s*$")
_LIST_ITEM_RE = re.compile(r"^[-*+]\s+(?P<text>\S.*?)\s*$")
_SIGNER_RE = re.compile(r"^(?P<name>[^（()]+?)\s*[（(]\s*(?P<role>[^）)]*?)\s*[）)]\s*$")
_TABLE_SEP_RE = re.compile(r"^:?-{2,}:?$")

_PLACEHOLDER_VALUES = {"", "-", "—", "（无）", "(无)", "无", "待补充", "TBD", "todo"}


def _is_placeholder(value) -> bool:
    """空值或模板占位（含 `<`、等于「无 / 待补充」等）——视为文档没写。"""
    text = str(value or "").strip()
    if text.lower() in {v.lower() for v in _PLACEHOLDER_VALUES}:
        return True
    if "<" in text or "＜" in text:
        return True
    return False


def _is_example_line(value) -> bool:
    """模板示例行（`…（示例）` / `…（示例行）`）——不当真数据抽。"""
    text = str(value or "").strip()
    return bool(re.search(r"[（(]\s*示例[^）)]*[）)]\s*$", text))


def _table_cells(line: str) -> list:
    """把 `| a | b | c |` 拆成单元格；不成表格行返回空列表。"""
    text = line.strip()
    if not text.startswith("|"):
        return []
    parts = text.split("|")
    if parts and not parts[0].strip():
        parts = parts[1:]
    if parts and not parts[-1].strip():
        parts = parts[:-1]
    return [p.strip() for p in parts]


def _is_sep_row(cells) -> bool:
    return bool(cells) and all(_TABLE_SEP_RE.fullmatch(c.replace(" ", "")) for c in cells if c) and any(cells)


def _split_sections(lines) -> tuple:
    """返回 (顶层行, {可选节名: 该节内容行})。节内再出现的同级标题即结束该节。"""
    top = []
    sections: dict[str, list] = {}
    current = None
    current_level = 0
    for line in lines:
        m = _HEADING_RE.match(line)
        if m:
            level = len(m.group("hashes"))
            title = m.group("text").strip()
            bare = re.sub(r"^[\d.\s、]+", "", title).strip()
            if level <= current_level and current is not None:
                current = None
            if bare in (SECTION_GLOSSARY, SECTION_STAKEHOLDERS, SECTION_REDLINES, SECTION_QUIRKS):
                current = bare
                current_level = level
                sections.setdefault(current, [])
                continue
            if current is None:
                top.append(line)
            elif level <= current_level:
                current = None
                top.append(line)
            else:
                sections[current].append(line)
            continue
        if current is None:
            top.append(line)
        else:
            sections[current].append(line)
    return top, sections


def _parse_discovery_tables(top_lines, fields: dict) -> None:
    """8 字段：表格行取第二列；`- 字段：内容` 也认。占位值不写入。"""
    for line in top_lines:
        cells = _table_cells(line)
        if len(cells) >= 2 and not _is_sep_row(cells):
            key = cells[0]
            if key in DISCOVERY_FIELDS or "排除项" in key:
                if not _is_placeholder(cells[1]):
                    fields.setdefault(key, cells[1])
                continue
        m = _FIELD_LINE_RE.match(line)
        if m:
            key = m.group("key").strip()
            if key in DISCOVERY_FIELDS or "排除项" in key:
                if not _is_placeholder(m.group("val")):
                    fields.setdefault(key, m.group("val").strip())


def _parse_glossary(lines) -> list:
    out = []
    for line in lines:
        cells = _table_cells(line)
        if not cells or _is_sep_row(cells):
            continue
        if cells[0] in ("术语", "概念") or (len(cells) > 1 and cells[1] in ("含义", "业务含义")):
            continue  # 表头
        term = cells[0] if cells else ""
        meaning = cells[1] if len(cells) > 1 else ""
        if not meaning:
            meaning = cells[2] if len(cells) > 2 else ""
        if _is_placeholder(term) or _is_placeholder(meaning) or _is_example_line(term) or _is_example_line(meaning):
            continue
        out.append({"term": term, "meaning": meaning})
    return _dedupe_dicts(out, "term")


def _parse_stakeholders(lines) -> list:
    out = []
    for line in lines:
        cells = _table_cells(line)
        if not cells or _is_sep_row(cells):
            continue
        if cells[0] in ("姓名", "名字", "干系人"):
            continue  # 表头
        name = cells[0] if cells else ""
        role = cells[1] if len(cells) > 1 else ""
        if _is_placeholder(name) or _is_placeholder(role):
            continue  # 只有姓名没角色也不编：契约要求两项都非空
        if _is_example_line(name) or _is_example_line(role):
            continue
        out.append({"name": name, "role": role})
    return _dedupe_dicts(out, "name")


def _parse_list_section(lines) -> list:
    out = []
    for line in lines:
        m = _LIST_ITEM_RE.match(line)
        if not m:
            continue
        text = m.group("text")
        if _is_placeholder(text) or _is_example_line(text):
            continue
        out.append(text)
    return _dedupe(out)


def _dedupe(items) -> list:
    seen = set()
    out = []
    for item in items:
        if item in seen:
            continue
        seen.add(item)
        out.append(item)
    return out


def _dedupe_dicts(items, key: str) -> list:
    seen = set()
    out = []
    for item in items:
        k = str(item.get(key, "")).strip().lower()
        if not k or k in seen:
            continue
        seen.add(k)
        out.append(item)
    return out


def parse_discovery_doc(text) -> dict:
    """解析 Discovery 文档（md 文本）。返回抽到的原文，不做任何补写。"""
    if not isinstance(text, str):
        raise FdeMemoryError("Discovery 文档内容必须是字符串")
    lines = text.replace("\r\n", "\n").replace("\r", "\n").split("\n")
    top_lines, sections = _split_sections(lines)

    machine = {}
    for line in top_lines:
        m = _MACHINE_LINE_RE.match(line)
        if m and not _is_placeholder(m.group("val")):
            machine.setdefault(m.group("key").strip(), m.group("val").strip())

    fields: dict = {}
    _parse_discovery_tables(top_lines, fields)

    series = machine.get("关联任务组") or fields.get("关联任务组")
    signer_raw = machine.get("业务负责人签字") or fields.get("业务负责人签字")
    status = machine.get("当前状态") or fields.get("当前状态")

    signer_name = signer_role = None
    if signer_raw:
        m = _SIGNER_RE.match(signer_raw)
        if m:
            signer_name = m.group("name").strip()
            signer_role = m.group("role").strip() or None
        else:
            signer_name = signer_raw.strip()

    return {
        "series": (series or "").strip() or None,
        "status": (status or "").strip() or None,
        "signer_name": signer_name or None,
        "signer_role": signer_role,
        "fields": fields,
        "has_glossary_section": SECTION_GLOSSARY in sections,
        "has_stakeholders_section": SECTION_STAKEHOLDERS in sections,
        "has_redlines_section": SECTION_REDLINES in sections,
        "has_quirks_section": SECTION_QUIRKS in sections,
        "glossary": _parse_glossary(sections.get(SECTION_GLOSSARY, [])),
        "stakeholders": _parse_stakeholders(sections.get(SECTION_STAKEHOLDERS, [])),
        "compliance_redlines": _parse_list_section(sections.get(SECTION_REDLINES, [])),
        "data_quirks": _parse_list_section(sections.get(SECTION_QUIRKS, [])),
    }


def draft_from_discovery(doc_text, doc_path=None, now=None, today=None) -> dict:
    """生成 `fde.memory/v1` 草稿：文档没有的数组留空，不写占位假值。"""
    parsed = parse_discovery_doc(doc_text)

    series = parsed["series"]
    if not series and doc_path is not None:
        series = Path(doc_path).stem  # 关联任务组缺失 → 退到文件名
    if not valid_series(series):
        raise FdeMemoryError(
            f"组名不合法：{series!r}（关联任务组缺失且文件名不是 slug {SERIES_RE.pattern}）"
        )

    data = empty_snapshot(series, now=now)

    stakeholders = []
    if parsed["signer_name"] and parsed["signer_role"]:
        stakeholders.append({"name": parsed["signer_name"], "role": parsed["signer_role"]})
    stakeholders.extend(parsed["stakeholders"])
    data["stakeholders"] = _dedupe_dicts(stakeholders, "name")

    data["glossary"] = parsed["glossary"]
    data["compliance_redlines"] = parsed["compliance_redlines"]
    data["data_quirks"] = parsed["data_quirks"]

    if today is None:
        if isinstance(now, dt.datetime):
            today = now.date().isoformat()
        elif isinstance(now, str):
            try:
                today = dt.datetime.fromisoformat(now.replace("Z", "+00:00")).date().isoformat()
            except ValueError:
                today = now[:10]
        else:
            today = dt.date.today().isoformat()
    data["history"] = [{"date": today, "summary": "从 discovery 文档生成草稿"}]
    return data


# --------------------------------------------------------------------------- #
# 增量合并（T-1436：保留手工条目，只追加不覆盖）
# --------------------------------------------------------------------------- #
def _merge_key(field: str, item):
    """merge 去重自然键：glossary 按 term（忽略大小写）、stakeholders 按 name+role、
    红线/quirks 按文本、history 按 date+summary。"""
    if field == "glossary":
        if isinstance(item, dict):
            return str(item.get("term", "")).strip().lower()
        return str(item).strip().lower()
    if field == "stakeholders":
        if isinstance(item, dict):
            return (str(item.get("name", "")).strip(), str(item.get("role", "")).strip())
        return str(item).strip()
    if field == "history":
        if isinstance(item, dict):
            return (str(item.get("date", "")).strip(), str(item.get("summary", "")).strip())
        return str(item).strip()
    return str(item).strip()


MERGE_STRATEGIES = ("keep-existing", "prefer-draft", "report-only")


def _merge_key_display(field: str, item) -> str:
    """报告里可比较的字符串键（glossary 取 term、stakeholders 用 name/role 等）。"""
    if field == "glossary" and isinstance(item, dict):
        return str(item.get("term", "")).strip()
    if field == "stakeholders" and isinstance(item, dict):
        return f"{str(item.get('name', '')).strip()}/{str(item.get('role', '')).strip()}"
    if field == "history" and isinstance(item, dict):
        return f"{str(item.get('date', '')).strip()}/{str(item.get('summary', '')).strip()}"
    return str(item).strip()


def _merge_content_same(field: str, existing_item, draft_item) -> bool:
    """同一自然键下内容是否相同（glossary 比 meaning，其余比整体/文本）。"""
    if field == "glossary" and isinstance(existing_item, dict) and isinstance(draft_item, dict):
        return str(existing_item.get("meaning", "")).strip() == str(draft_item.get("meaning", "")).strip()
    if field == "stakeholders" and isinstance(existing_item, dict) and isinstance(draft_item, dict):
        return str(existing_item.get("role", "")).strip() == str(draft_item.get("role", "")).strip()
    if field == "history" and isinstance(existing_item, dict) and isinstance(draft_item, dict):
        return str(existing_item.get("summary", "")).strip() == str(draft_item.get("summary", "")).strip()
    return str(existing_item).strip() == str(draft_item).strip()


def merge_snapshot_with_strategy(existing: dict, draft: dict, strategy: str = "keep-existing",
                                 now=None) -> tuple:
    """按策略把 draft 合并进 existing，返回 `(merged, summary)`；不修改入参。

    strategy:
      * keep-existing：已有条目保留，只追加新条目（旧 --merge 行为）；
      * prefer-draft：同键内容不同 → 草稿替换（计入 overwritten），同键同内容跳过，新键追加；
      * report-only：不产出待写合并结果，只统计 conflicts（同键内容不同）与 added。
    summary 含 `added / skipped / overwritten / conflicts / strategy`。
    """
    if strategy not in MERGE_STRATEGIES:
        raise FdeMemoryError(
            f"未知合并策略：{strategy!r}（可选：{'|'.join(MERGE_STRATEGIES)}）"
        )
    _check_snapshot_shape(existing)
    _check_snapshot_shape(draft)
    if existing.get("series") != draft.get("series"):
        raise FdeMemoryError(
            f"series 不一致：已有快照={existing.get('series')!r}，草稿={draft.get('series')!r}"
        )
    merged = copy.deepcopy(existing)
    added = {field: 0 for field in DIFF_FIELDS}
    skipped = 0
    overwritten = 0
    conflicts: list = []
    for field in DIFF_FIELDS:
        existing_items = merged.get(field, [])
        index_by_key: dict = {}
        for index, item in enumerate(existing_items):
            index_by_key.setdefault(_merge_key(field, item), index)
        for item in draft.get(field, []):
            key = _merge_key(field, item)
            if key in index_by_key:
                old_item = merged[field][index_by_key[key]]
                same = _merge_content_same(field, old_item, item)
                if strategy == "keep-existing":
                    skipped += 1
                    if not same:
                        conflicts.append({"field": field, "key": _merge_key_display(field, item)})
                elif strategy == "prefer-draft":
                    if same:
                        skipped += 1
                    else:
                        merged[field][index_by_key[key]] = copy.deepcopy(item)
                        overwritten += 1
                        conflicts.append({"field": field, "key": _merge_key_display(field, item)})
                else:  # report-only
                    if same:
                        skipped += 1
                    else:
                        conflicts.append({"field": field, "key": _merge_key_display(field, item)})
                continue
            index_by_key[key] = len(existing_items)
            existing_items.append(copy.deepcopy(item))
            added[field] += 1
    if strategy != "report-only":
        _bump(merged, now)
    summary = {
        "strategy": strategy,
        "added": added,
        "skipped": skipped,
        "overwritten": overwritten,
        "conflicts": conflicts,
    }
    return merged, summary


def merge_snapshot(existing: dict, draft: dict, now=None) -> tuple:
    """把 draft 增量合并进 existing：已有条目一律保留且不覆盖，只追加不重复的新条目。

    返回 `(merged, added, skipped)`；不修改入参（T-1436 兼容入口）。
    """
    merged, summary = merge_snapshot_with_strategy(existing, draft, "keep-existing", now=now)
    return merged, summary["added"], summary["skipped"]


# --------------------------------------------------------------------------- #
# 两份快照合并（T-1514）
#
# 口径（与 `from-discovery --merge` 的区别：这里合并的是两份都合法的快照文件）：
#   * 列表字段（glossary/stakeholders/compliance_redlines/data_quirks/history）按自然键
#     （`_diff_key`：term / name / 文本 / date+summary）去重合并：保留 base 顺序，再追加
#     theirs 中 base 没有的新条目；同键条目保留 base 版本（theirs 只在两端完全相同时计入 kept_theirs）；
#   * 标量字段（schema 以外的顶层非列表字段，如 series / updated_at）两端不同即记为冲突，
#     按 `--prefer base|theirs`（缺省 base）取值，并写入 `conflicts`；
#   * 输出 `--out` 已存在：内容相同 → `action:"unchanged"` 不写；内容不同且无 `--force` → 报错；
#     `--dry-run` 只出报告不写盘。
# --------------------------------------------------------------------------- #
MERGE_SNAPSHOT_PREFER = ("base", "theirs")


def merge_snapshots(base: dict, theirs: dict, prefer: str = "base") -> tuple:
    """合并两份 `fde.memory/v1` 快照（纯函数，不改入参）。

    返回 `(merged, stats)`；stats = `{added, kept_base, kept_theirs, conflicts}`，
    其中 added / kept_base / kept_theirs 为按字段计数的 dict，conflicts 为
    `[{"field","base","theirs","chosen"}]`。
    """
    if prefer not in MERGE_SNAPSHOT_PREFER:
        raise FdeMemoryError(f"未知 --prefer 取值：{prefer!r}（可选：base|theirs）")
    _check_snapshot_shape(base)
    _check_snapshot_shape(theirs)
    list_fields = set(DIFF_FIELDS)
    merged: dict = {"schema": SCHEMA}
    conflicts: list = []

    scalar_keys = [k for k in base.keys() if k not in list_fields and k != "schema"]
    for k in theirs.keys():
        if k in list_fields or k == "schema" or k in scalar_keys:
            continue
        scalar_keys.append(k)
    for key in scalar_keys:
        in_base, in_theirs = key in base, key in theirs
        if in_base and in_theirs:
            base_val, theirs_val = base[key], theirs[key]
            if base_val == theirs_val:
                merged[key] = copy.deepcopy(base_val)
            else:
                chosen = base_val if prefer == "base" else theirs_val
                merged[key] = copy.deepcopy(chosen)
                conflicts.append({
                    "field": key,
                    "base": copy.deepcopy(base_val),
                    "theirs": copy.deepcopy(theirs_val),
                    "chosen": copy.deepcopy(chosen),
                })
        elif in_base:
            merged[key] = copy.deepcopy(base[key])
        else:
            merged[key] = copy.deepcopy(theirs[key])

    added: dict = {}
    kept_base: dict = {}
    kept_theirs: dict = {}
    for field in DIFF_FIELDS:
        base_items = list(base.get(field, []))
        base_by_key: dict = {}
        for item in base_items:
            base_by_key.setdefault(_diff_key(field, item), item)
        result = list(base_items)
        seen_new: set = set()
        added_n = 0
        kept_theirs_n = 0
        for item in theirs.get(field, []):
            key = _diff_key(field, item)
            if key in base_by_key:
                if base_by_key[key] == item:
                    kept_theirs_n += 1  # 两端完全相同的条目：去重后仍算 theirs 被保留
                continue  # 同键不同内容：保留 base 版本
            if key in seen_new:
                continue
            seen_new.add(key)
            result.append(item)
            added_n += 1
            kept_theirs_n += 1
        merged[field] = result
        added[field] = added_n
        kept_base[field] = len(base_items)
        kept_theirs[field] = kept_theirs_n
    return merged, {
        "added": added,
        "kept_base": kept_base,
        "kept_theirs": kept_theirs,
        "conflicts": conflicts,
    }


def merge_snapshot_files(base_file, theirs_file, out_file, prefer: str = "base",
                         force: bool = False, dry_run: bool = False) -> dict:
    """合并两份快照文件并写出 `--out`，返回报告 dict。"""
    base_data = load_snapshot(base_file)
    theirs_data = load_snapshot(theirs_file)
    merged, stats = merge_snapshots(base_data, theirs_data, prefer=prefer)
    content = (json.dumps(merged, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
    digest = _sha256_bytes(content)
    out_path = Path(out_file)
    report = {
        "path": str(out_path),
        "written": False,
        "action": "written",
        "added": stats["added"],
        "kept_base": stats["kept_base"],
        "kept_theirs": stats["kept_theirs"],
        "conflicts": stats["conflicts"],
        "sha256": digest,
    }
    if out_path.exists():
        if out_path.is_dir():
            raise FdeMemoryError(f"输出路径是目录：{out_path}")
        try:
            old = out_path.read_bytes()
        except OSError as exc:
            raise FdeMemoryError(f"读取输出文件失败：{out_path}（{exc}）") from exc
        if old == content:
            report["action"] = "unchanged"
            return report
        if not force:
            raise FdeMemoryError(f"输出文件已存在且内容不同：{out_path}（要覆盖请加 --force）")
    if dry_run:
        report["action"] = "dry_run"
        return report
    out_path.parent.mkdir(parents=True, exist_ok=True)
    tmp = out_path.with_name(out_path.name + f".tmp.{os.getpid()}")
    try:
        tmp.write_bytes(content)
        os.replace(tmp, out_path)
    finally:
        if tmp.exists():
            try:
                tmp.unlink()
            except OSError:
                pass
    report["written"] = True
    return report


# --------------------------------------------------------------------------- #
# 快照差异（T-1435：只读）
# --------------------------------------------------------------------------- #
def _diff_key(field: str, item):
    """自然键：glossary 按 term（忽略大小写）、stakeholders 按 name、
    红线/quirks 按文本、history 按 date+summary。"""
    if field == "glossary":
        if isinstance(item, dict):
            return str(item.get("term", "")).strip().lower()
        return str(item).strip().lower()
    if field == "stakeholders":
        if isinstance(item, dict):
            return str(item.get("name", "")).strip()
        return str(item).strip()
    if field == "history":
        if isinstance(item, dict):
            return (str(item.get("date", "")).strip(), str(item.get("summary", "")).strip())
        return str(item).strip()
    return str(item).strip() if field in ("compliance_redlines", "data_quirks") else str(item)


def _diff_field(field: str, old_items: list, new_items: list) -> dict:
    added: list = []
    removed: list = []
    changed: list = []

    old_map: dict = {}
    for item in old_items:
        old_map.setdefault(_diff_key(field, item), item)
    new_map: dict = {}
    for item in new_items:
        new_map.setdefault(_diff_key(field, item), item)

    for key, item in new_map.items():
        if key not in old_map:
            added.append(item)
    for key, item in old_map.items():
        if key not in new_map:
            removed.append(item)

    if field in ("glossary", "stakeholders"):
        value_field = "meaning" if field == "glossary" else "role"
        key_field = "term" if field == "glossary" else "name"
        for key, old_item in old_map.items():
            if key not in new_map:
                continue
            new_item = new_map[key]
            old_val = old_item.get(value_field) if isinstance(old_item, dict) else None
            new_val = new_item.get(value_field) if isinstance(new_item, dict) else None
            if old_val != new_val:
                shown_key = old_item.get(key_field, key) if isinstance(old_item, dict) else key
                changed.append({"key": str(shown_key), "old": old_val, "new": new_val})

    return {"added": added, "removed": removed, "changed": changed}


def diff_snapshots(a: dict, b: dict) -> dict:
    """纯函数：比较两份快照，返回 `fde.memory.diff/v1` 结构（不改入参）。"""
    _check_snapshot_shape(a)
    _check_snapshot_shape(b)
    out = {"schema": DIFF_SCHEMA, "a": a.get("series"), "b": b.get("series")}
    for field in DIFF_FIELDS:
        out[field] = _diff_field(field, a.get(field, []), b.get(field, []))
    return out


_DIFF_LABELS = {
    "glossary": "业务术语",
    "stakeholders": "干系人",
    "compliance_redlines": "合规红线",
    "data_quirks": "数据 quirks",
    "history": "阶段历史",
}


def _diff_render_item(field: str, item) -> str:
    if isinstance(item, dict):
        if field == "glossary":
            return f"{item.get('term', '')}：{item.get('meaning', '')}"
        if field == "stakeholders":
            return f"{item.get('name', '')}（{item.get('role', '')}）"
        if field == "history":
            return f"{item.get('date', '')}：{item.get('summary', '')}"
        return json.dumps(item, ensure_ascii=False)
    return str(item)


def format_diff_markdown(diff: dict) -> str:
    """把 diff 结果渲染成 Markdown；完全无差异时只输出「无变化」。"""
    has_any = any(
        diff.get(field, {}).get(kind)
        for field in DIFF_FIELDS
        for kind in ("added", "removed", "changed")
    )
    if not has_any:
        return "无变化"

    lines = [f"# 业务记忆差异：{diff.get('a', '')} → {diff.get('b', '')}", ""]
    for field in DIFF_FIELDS:
        section = diff.get(field, {"added": [], "removed": [], "changed": []})
        lines.append(f"## {field}（{_DIFF_LABELS[field]}）")
        lines.append("")
        if not any(section.get(kind) for kind in ("added", "removed", "changed")):
            lines.append("（无变化）")
            lines.append("")
            continue
        if section.get("added"):
            lines.append("### 新增")
            lines.extend(f"- {_diff_render_item(field, item)}" for item in section["added"])
            lines.append("")
        if section.get("removed"):
            lines.append("### 删除")
            lines.extend(f"- {_diff_render_item(field, item)}" for item in section["removed"])
            lines.append("")
        if section.get("changed"):
            lines.append("### 修改")
            for item in section["changed"]:
                lines.append(f"- {item.get('key', '')}：{item.get('old', '')} → {item.get('new', '')}")
            lines.append("")
    return "\n".join(lines).rstrip()


def render_diff_html(diff: dict) -> str:
    """把 diff 结果渲染为单文件 HTML 报告（内联 CSS、无外链、全部转义）。"""
    import html as _html

    e = lambda v: _html.escape(str(v), quote=True)  # noqa: E731
    has_any = any(
        diff.get(field, {}).get(kind)
        for field in DIFF_FIELDS
        for kind in ("added", "removed", "changed")
    )
    css = (
        "body{font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;"
        "margin:24px;color:#222;line-height:1.6}"
        "h1{font-size:22px}h2{font-size:17px;margin-top:20px}h3{font-size:14px;margin:12px 0 4px}"
        "ul{margin:4px 0 8px 20px}.muted{color:#888}"
        ".added{color:#1a7f37}.removed{color:#cf222e}.changed{color:#9a6700}"
    )
    parts = [
        "<!DOCTYPE html>\n<html lang=\"zh-CN\">\n<head>\n<meta charset=\"utf-8\">\n",
        f"<title>业务记忆差异报告：{e(diff.get('a', ''))} → {e(diff.get('b', ''))}</title>\n",
        f"<style>{css}</style>\n</head>\n<body>\n",
        f"<h1>业务记忆差异：{e(diff.get('a', ''))} → {e(diff.get('b', ''))}</h1>\n",
    ]
    if not has_any:
        parts.append("<p class=\"muted\">无变化</p>\n</body>\n</html>\n")
        return "".join(parts)
    for field in DIFF_FIELDS:
        section = diff.get(field, {"added": [], "removed": [], "changed": []})
        parts.append(f"<section><h2>{e(field)}（{e(_DIFF_LABELS[field])}）</h2>\n")
        if not any(section.get(kind) for kind in ("added", "removed", "changed")):
            parts.append("<p class=\"muted\">（无变化）</p></section>\n")
            continue
        if section.get("added"):
            parts.append("<h3 class=\"added\">新增</h3><ul>")
            parts.extend(f"<li>{e(_diff_render_item(field, item))}</li>" for item in section["added"])
            parts.append("</ul>\n")
        if section.get("removed"):
            parts.append("<h3 class=\"removed\">删除</h3><ul>")
            parts.extend(f"<li>{e(_diff_render_item(field, item))}</li>" for item in section["removed"])
            parts.append("</ul>\n")
        if section.get("changed"):
            parts.append("<h3 class=\"changed\">修改</h3><ul>")
            for item in section["changed"]:
                parts.append(
                    f"<li>{e(item.get('key', ''))}：{e(item.get('old', ''))} → {e(item.get('new', ''))}</li>"
                )
            parts.append("</ul>\n")
        parts.append("</section>\n")
    parts.append("</body>\n</html>\n")
    return "".join(parts)


def _write_text_output(out, content: str) -> Path:
    """原子写文本输出文件（UTF-8）。"""
    out_path = Path(out)
    if out_path.exists() and out_path.is_dir():
        raise FdeMemoryError(f"输出路径是目录：{out_path}")
    out_path.parent.mkdir(parents=True, exist_ok=True)
    tmp = out_path.with_name(out_path.name + f".tmp.{os.getpid()}")
    try:
        tmp.write_bytes(content.encode("utf-8"))
        os.replace(tmp, out_path)
    finally:
        if tmp.exists():
            try:
                tmp.unlink()
            except OSError:
                pass
    return out_path


# --------------------------------------------------------------------------- #
# 关键词检索（T-1437：只读）
# --------------------------------------------------------------------------- #
def query_snapshot(snapshot: dict, keyword) -> list:
    """按关键词跨五个列表做大小写不敏感子串匹配。

    返回 [{"field", "index", "text"}]；关键词为空/非字符串抛 FdeMemoryError。
    """
    _check_snapshot_shape(snapshot)
    if not isinstance(keyword, str) or not keyword.strip():
        raise FdeMemoryError("关键词不能为空")
    needle = keyword.strip().lower()
    matches: list = []
    for field in DIFF_FIELDS:
        items = snapshot.get(field, [])
        for index, item in enumerate(items):
            if field == "glossary" and isinstance(item, dict):
                term = str(item.get("term", ""))
                meaning = str(item.get("meaning", ""))
                haystack = f"{term} {meaning}"
                text = f"{term}：{meaning}"
            elif field == "stakeholders" and isinstance(item, dict):
                name = str(item.get("name", ""))
                role = str(item.get("role", ""))
                haystack = f"{name} {role}"
                text = f"{name}（{role}）"
            elif field == "history" and isinstance(item, dict):
                day = str(item.get("date", ""))
                summary = str(item.get("summary", ""))
                haystack = f"{day} {summary}"
                text = f"{day}：{summary}"
            else:
                text = str(item)
                haystack = text
            if needle in haystack.lower():
                matches.append({"field": field, "index": index, "text": text})
    return matches


# 多关键词 / 字段过滤检索（T-1517）：--field 取值 → 快照字段名
QUERY_FIELD_ALIASES = {
    "term": "glossary",
    "stakeholder": "stakeholders",
    "redline": "compliance_redlines",
    "quirk": "data_quirks",
    "history": "history",
}


def _query_item_view(field: str, item) -> tuple:
    """返回 `(key, text, haystack)`：自然键 / 展示文本 / 大小写不敏感检索文本。"""
    if field == "glossary" and isinstance(item, dict):
        term = str(item.get("term", ""))
        meaning = str(item.get("meaning", ""))
        return term, f"{term}：{meaning}", f"{term} {meaning}"
    if field == "stakeholders" and isinstance(item, dict):
        name = str(item.get("name", ""))
        role = str(item.get("role", ""))
        return name, f"{name}（{role}）", f"{name} {role}"
    if field == "history" and isinstance(item, dict):
        day = str(item.get("date", ""))
        summary = str(item.get("summary", ""))
        return day, f"{day}：{summary}", f"{day} {summary}"
    text = str(item)
    return text, text, text


def query_snapshot_adv(snapshot: dict, keywords, field: str | None = None,
                       any_mode: bool = False) -> list:
    """多关键词检索（只读）：缺省 AND（全部关键词命中），`any_mode=True` 为 OR（任一命中）。

    `field` ∈ term|stakeholder|redline|quirk|history（也接受 schema 字段名）时限定单字段。
    返回按 `(-score, 字段顺序, 原序)` 稳定排序的命中：
    `[{"field","key","text","score"}]`，score = 各关键词在检索文本中出现次数之和（忽略大小写）。
    """
    _check_snapshot_shape(snapshot)
    if isinstance(keywords, str):
        keywords = [keywords]
    if not isinstance(keywords, (list, tuple)) or not keywords:
        raise FdeMemoryError("关键词不能为空")
    needles: list = []
    for kw in keywords:
        if not isinstance(kw, str) or not kw.strip():
            raise FdeMemoryError("关键词不能为空")
        needles.append(kw.strip().lower())
    if field is not None:
        if field in QUERY_FIELD_ALIASES:
            fields = [QUERY_FIELD_ALIASES[field]]
        elif field in DIFF_FIELDS:
            fields = [field]
        else:
            raise FdeMemoryError(
                f"未知字段：{field!r}（可选：{'|'.join(QUERY_FIELD_ALIASES)}）"
            )
    else:
        fields = list(DIFF_FIELDS)

    ordered: list = []
    for name in fields:
        field_order = DIFF_FIELDS.index(name)
        for index, item in enumerate(snapshot.get(name, [])):
            key, text, haystack = _query_item_view(name, item)
            low = haystack.lower()
            counts = [low.count(needle) for needle in needles]
            if any_mode:
                matched = any(c > 0 for c in counts)
            else:
                matched = all(c > 0 for c in counts)
            if not matched:
                continue
            score = sum(counts)
            ordered.append(((-score, field_order, index),
                            {"field": name, "key": key, "text": text, "score": score}))
    ordered.sort(key=lambda pair: pair[0])
    return [hit for _order, hit in ordered]


def _parse_query_int(raw, name: str):
    """解析 query 的 --min-score / --limit：必须是非负整数，否则 FdeMemoryError。"""
    try:
        value = int(str(raw).strip())
    except (TypeError, ValueError):
        raise FdeMemoryError(f"{name} 必须是整数，收到 {raw!r}")
    if value < 0:
        raise FdeMemoryError(f"{name} 不能为负，收到 {raw!r}")
    return value


def _legacy_match_score(snapshot: dict, match: dict, needle: str) -> int:
    """旧单关键词 match 的命中分数：该条目检索文本中 needle 出现次数。"""
    field = match.get("field")
    index = match.get("index")
    try:
        item = snapshot.get(field, [])[index]
    except (KeyError, IndexError, TypeError):
        return 1
    _key, _text, haystack = _query_item_view(field, item)
    return max(1, haystack.lower().count(needle.strip().lower()))


def _default_snapshot_path() -> Path:
    """query 未给 --file 时：在 ./discovery 下自动找唯一一份 <组>.memory.json。"""
    d = Path("discovery")
    if d.is_dir():
        files = sorted(p for p in d.glob(f"*{SUFFIX}") if p.is_file())
        if len(files) == 1:
            return files[0]
        if len(files) > 1:
            names = ", ".join(p.name for p in files)
            raise FdeMemoryError(f"未指定 --file 且 ./discovery 下有多份快照（{names}），请用 --file 指定")
    raise FdeMemoryError("未指定 --file 且 ./discovery 下没有 <组>.memory.json 快照")


# --------------------------------------------------------------------------- #
# 发布到业务视图目录（T-1469）
# --------------------------------------------------------------------------- #
def publish_snapshot(file, to_dir, dry_run: bool = False, force: bool = False) -> dict:
    """把合法快照原子发布到 `<to_dir>/<series>.memory.json`。

    内容比较口径：**原样字节按 UTF-8 / LF 规范化**（把 CRLF 统一成 LF 后比较与写出）。
    返回 `{path, action, bytes, sha256}`；action ∈ written / unchanged / dry_run。
    """
    src = Path(file)
    data = load_snapshot(src)
    if not valid_series(data.get("series")):
        raise FdeMemoryError(f"series 不合法：{data.get('series')!r}")
    report = check_snapshot(data, path=None, strict=False)
    if not report["ok"]:
        raise FdeMemoryError("快照校验失败：" + "；".join(report["errors"]))
    dest_dir = Path(to_dir)
    if not dest_dir.exists():
        raise FdeMemoryError(f"发布目录不存在：{dest_dir}")
    if not dest_dir.is_dir():
        raise FdeMemoryError(f"发布目标不是目录：{dest_dir}")
    series = data["series"]
    target = dest_dir / f"{series}{SUFFIX}"
    content = src.read_bytes().replace(b"\r\n", b"\n")
    digest = hashlib.sha256(content).hexdigest()
    out = {
        "path": str(target),
        "action": "written",
        "bytes": len(content),
        "sha256": digest,
    }
    if target.exists():
        if target.is_dir():
            raise FdeMemoryError(f"发布目标已存在且是目录：{target}")
        if target.read_bytes() == content:
            out["action"] = "unchanged"
            return out
        if not force:
            raise FdeMemoryError(f"目标已存在且内容不同：{target}（要覆盖请加 --force）")
    if dry_run:
        out["action"] = "dry_run"
        return out
    tmp = target.with_name(target.name + f".tmp.{os.getpid()}")
    try:
        tmp.write_bytes(content)
        os.replace(tmp, target)
    finally:
        if tmp.exists():
            try:
                tmp.unlink()
            except OSError:
                pass
    return out
# --------------------------------------------------------------------------- #
# 快照签名与验签（T-1515：fde.memory.sig/v1，HMAC-SHA256）
#
#   * `sign <file> --key-file <path>` 产出 `<file>.sig.json`（或 --sig-out）：
#     {"schema","file","sha256","algorithm","mac","at"}；sha256 为快照原样字节的 sha256，
#     mac = HMAC-SHA256(key_bytes, sha256_ascii_bytes) 的小写 hex；
#   * `verify <file> [--sig FILE] [--key-file <path>]`：先比对快照 sha256 与签名一致；
#     给了 --key-file 时按快照实际 sha256 重算 mac 并比对；不给 key 则 mac 不检查（mac_ok=null）；
#   * 密钥文件不存在 / 是目录 / 为空 / 路径含 `..`（路径穿越）一律拒绝；
#   * 不改变 publish / check 既有行为：不强制签名，也不校验签名。
# --------------------------------------------------------------------------- #
def _load_sign_key(key_file) -> bytes:
    """读取 HMAC 密钥字节；不存在 / 空 / 路径穿越 / 非文件一律拒绝（FdeMemoryError）。"""
    if key_file is None or str(key_file).strip() == "":
        raise FdeMemoryError("--key-file 不能为空")
    raw = str(key_file)
    p = Path(raw).expanduser()
    if any(part == ".." for part in Path(raw).parts):
        raise FdeMemoryError(f"拒绝路径穿越的密钥路径：{raw}")
    if not p.exists():
        raise FdeMemoryError(f"密钥文件不存在：{p}")
    if not p.is_file():
        raise FdeMemoryError(f"密钥路径不是文件：{p}")
    try:
        key = p.read_bytes()
    except OSError as exc:
        raise FdeMemoryError(f"读取密钥文件失败：{p}（{exc}）") from exc
    if not key.strip():
        raise FdeMemoryError(f"密钥文件为空：{p}")
    return key


def _sig_mac(key: bytes, sha256_hex: str) -> str:
    """mac = HMAC-SHA256(key_bytes, sha256 的 ascii 字节) → 小写 hex。"""
    return hmac.new(key, sha256_hex.encode("ascii"), hashlib.sha256).hexdigest()


def default_sig_path(file) -> Path:
    """`<file>` → `<file>.sig.json`（与快照同目录）。"""
    return Path(str(file) + ".sig.json")


def sign_snapshot(file, key_file, sig_out=None, now=None) -> dict:
    """对合法快照签名并写出 `<file>.sig.json`（或 `sig_out`），返回签名报告。"""
    src = Path(file)
    load_snapshot(src)  # 必须是合法 fde.memory/v1 才签名
    key = _load_sign_key(key_file)
    raw = src.read_bytes()
    digest = _sha256_bytes(raw)
    payload = {
        "schema": SIG_SCHEMA,
        "file": src.name,
        "sha256": digest,
        "algorithm": SIG_ALGORITHM,
        "mac": _sig_mac(key, digest),
        "at": _now_iso(now),
    }
    target = Path(sig_out) if sig_out else default_sig_path(src)
    if target.exists() and target.is_dir():
        raise FdeMemoryError(f"签名输出路径是目录：{target}")
    target.parent.mkdir(parents=True, exist_ok=True)
    content = json.dumps(payload, ensure_ascii=False, indent=2) + "\n"
    tmp = target.with_name(target.name + f".tmp.{os.getpid()}")
    try:
        tmp.write_text(content, encoding="utf-8")
        os.replace(tmp, target)
    finally:
        if tmp.exists():
            try:
                tmp.unlink()
            except OSError:
                pass
    report = dict(payload)
    report["sig_path"] = str(target)
    return report


def verify_snapshot(file, sig=None, key_file=None) -> dict:
    """校验快照签名；返回 `{"ok","sha_ok","mac_checked","mac_ok"}`（不改任何文件）。

    签名文件缺失 / 坏 JSON / schema 或 algorithm 不对、以及给了 `key_file` 但密钥非法 → FdeMemoryError。
    """
    src = Path(file)
    if not src.is_file():
        raise FdeMemoryError(f"快照文件不存在：{src}")
    sig_path = Path(sig) if sig else default_sig_path(src)
    if not sig_path.is_file():
        raise FdeMemoryError(f"签名文件不存在：{sig_path}")
    try:
        payload = json.loads(sig_path.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise FdeMemoryError(f"签名文件不是合法 JSON：{sig_path}（{exc}）") from exc
    if not isinstance(payload, dict):
        raise FdeMemoryError("签名文件顶层必须是 JSON 对象")
    if payload.get("schema") != SIG_SCHEMA:
        raise FdeMemoryError(f"签名文件 schema 必须是 {SIG_SCHEMA!r}，收到 {payload.get('schema')!r}")
    if payload.get("algorithm") != SIG_ALGORITHM:
        raise FdeMemoryError(
            f"签名文件 algorithm 必须是 {SIG_ALGORITHM!r}，收到 {payload.get('algorithm')!r}"
        )
    try:
        raw = src.read_bytes()
    except OSError as exc:
        raise FdeMemoryError(f"读取快照失败：{src}（{exc}）") from exc
    digest = _sha256_bytes(raw)
    sha_ok = hmac.compare_digest(str(payload.get("sha256", "")), digest)
    if key_file is not None:
        key = _load_sign_key(key_file)
        mac_checked = True
        mac_ok = hmac.compare_digest(str(payload.get("mac", "")), _sig_mac(key, digest))
    else:
        mac_checked = False
        mac_ok = None
    ok = bool(sha_ok and (mac_ok if mac_checked else True))
    return {"ok": ok, "sha_ok": bool(sha_ok), "mac_checked": mac_checked, "mac_ok": mac_ok}


# 快照版本历史（T-1468：history save / list / restore）
# --------------------------------------------------------------------------- #
HISTORY_DIR_ENV = "HIVE_FDE_MEMORY_HISTORY"
_HISTORY_NAME_RE = re.compile(r"^(?P<base>\d{8}T\d{6}Z)(?:-(?P<seq>\d+))?\.json$")


def default_history_dir() -> Path:
    """历史目录：`HIVE_FDE_MEMORY_HISTORY` 或 `~/.hive/fde_memory_history`。"""
    raw = os.environ.get(HISTORY_DIR_ENV, "").strip()
    if raw:
        return Path(raw).expanduser()
    return Path.home() / ".hive" / "fde_memory_history"


def _history_series_dir(history_dir, series) -> Path:
    if not valid_series(series):
        raise FdeMemoryError(f"组名不合法：{series!r}（应匹配 {SERIES_RE.pattern}）")
    base = Path(history_dir).expanduser() if history_dir else default_history_dir()
    return base / series


def _sha256_bytes(raw: bytes) -> str:
    return hashlib.sha256(raw).hexdigest()


def _history_at(base_stamp: str) -> str:
    """`20261229T080000Z` → `2026-12-29T08:00:00Z`（文件名片段解析失败则原样返回）。"""
    try:
        parsed = dt.datetime.strptime(base_stamp, "%Y%m%dT%H%M%SZ").replace(tzinfo=dt.timezone.utc)
        return parsed.strftime("%Y-%m-%dT%H:%M:%SZ")
    except ValueError:
        return base_stamp


def _history_entries(series_dir: Path) -> list:
    if not series_dir.is_dir():
        return []
    rows = []
    for p in series_dir.iterdir():
        if not p.is_file():
            continue
        m = _HISTORY_NAME_RE.match(p.name)
        if not m:
            continue
        base = m.group("base")
        seq = int(m.group("seq") or 0)
        raw = p.read_bytes()
        rows.append(
            (
                (base, seq),
                {
                    "snap": p.stem,
                    "at": _history_at(base),
                    "bytes": len(raw),
                    "sha256": _sha256_bytes(raw),
                    "path": str(p),
                },
            )
        )
    rows.sort(key=lambda row: row[0])
    return [row[1] for row in rows]


def history_save(file, history_dir=None, now=None) -> dict:
    """校验快照后按原样字节复制到 `<history-dir>/<series>/<UTC 时间戳>.json`。

    同一秒重名自动追加 `-1` / `-2` … 后缀（O_EXCL 创建，不覆盖既有历史）。
    """
    src = Path(file)
    data = load_snapshot(src)
    report = check_snapshot(data, path=None, strict=False)
    if not report["ok"]:
        raise FdeMemoryError("快照校验失败：" + "；".join(report["errors"]))
    raw = src.read_bytes()
    if now is None:
        ts = dt.datetime.now(dt.timezone.utc)
    elif isinstance(now, dt.datetime):
        ts = now if now.tzinfo else now.replace(tzinfo=dt.timezone.utc)
        ts = ts.astimezone(dt.timezone.utc)
    elif isinstance(now, str):
        parsed = dt.datetime.fromisoformat(now.replace("Z", "+00:00"))
        ts = (parsed if parsed.tzinfo else parsed.replace(tzinfo=dt.timezone.utc)).astimezone(dt.timezone.utc)
    else:
        raise FdeMemoryError("now 必须是 datetime 或 ISO 时间字符串")
    base_stamp = ts.strftime("%Y%m%dT%H%M%SZ")
    series = data["series"]
    series_dir = _history_series_dir(history_dir, series)
    series_dir.mkdir(parents=True, exist_ok=True)
    seq = 0
    while True:
        name = f"{base_stamp}.json" if seq == 0 else f"{base_stamp}-{seq}.json"
        target = series_dir / name
        try:
            with open(target, "xb") as fh:
                fh.write(raw)
            break
        except FileExistsError:
            seq += 1
    return {
        "series": series,
        "path": str(target),
        "bytes": len(raw),
        "sha256": _sha256_bytes(raw),
        "at": _history_at(base_stamp),
    }


def history_list(series, history_dir=None) -> list:
    """列出某系列历史版本（按时间升序）；无历史/目录不存在返回空列表。"""
    series_dir = _history_series_dir(history_dir, series)
    return _history_entries(series_dir)


def _resolve_history_snap(series_dir: Path, snap) -> dict:
    entries = _history_entries(series_dir)
    if not entries:
        raise FdeMemoryError(f"没有历史版本：{series_dir}")
    if snap == "latest":
        return entries[-1]
    if not isinstance(snap, str) or not snap.strip():
        raise FdeMemoryError("snap 不能为空")
    needle = snap.strip()
    exact = [e for e in entries if e["snap"] == needle or Path(e["path"]).name == needle]
    if exact:
        return exact[0]
    matches = [e for e in entries if needle in e["snap"] or needle in Path(e["path"]).name]
    if not matches:
        raise FdeMemoryError(f"找不到历史版本：{needle}（系列目录 {series_dir}）")
    if len(matches) > 1:
        names = ", ".join(e["snap"] for e in matches)
        raise FdeMemoryError(f"历史版本片段不唯一：{needle}（匹配 {names}）")
    return matches[0]


def history_restore(series, snap, out, apply: bool = False, force: bool = False,
                    history_dir=None) -> dict:
    """从历史版本恢复快照；默认 dry-run，`apply=True` 才写 `--out`。

    `--out` 已存在且内容相同 → `unchanged` exit 0；内容不同需 `force=True` 才覆盖。
    """
    series_dir = _history_series_dir(history_dir, series)
    entry = _resolve_history_snap(series_dir, snap)
    raw = Path(entry["path"]).read_bytes()
    out_path = Path(out)
    exists = out_path.exists()
    same = exists and out_path.read_bytes() == raw
    different = exists and not same
    digest = _sha256_bytes(raw)
    report = {
        "series": series,
        "snap": entry["snap"],
        "source": entry["path"],
        "out": str(out_path),
        "bytes": len(raw),
        "sha256": digest,
        "apply": bool(apply),
        "force": bool(force),
        "exists": exists,
        "same": same,
        "needs_force": different and not force,
    }
    if same:
        report["action"] = "unchanged"
        return report
    if not apply:
        report["action"] = "dry_run"
        return report
    if different and not force:
        raise FdeMemoryError(f"目标已存在且内容不同：{out_path}（要覆盖请加 --force）")
    out_path.parent.mkdir(parents=True, exist_ok=True)
    tmp = out_path.with_name(out_path.name + f".tmp.{os.getpid()}")
    tmp.write_bytes(raw)
    os.replace(tmp, out_path)
    report["action"] = "restored"
    return report


def _history_dir_guards(history_dir, series) -> Path:
    """历史目录形态校验：已存在但不是目录 / 系列目录不是目录 → 如实报错（不静默当空历史）。"""
    try:
        base = Path(history_dir).expanduser() if history_dir else default_history_dir()
    except (OSError, RuntimeError) as exc:
        raise FdeMemoryError(f"历史目录不可用：{history_dir!r}（{exc}）") from exc
    if base.exists() and not base.is_dir():
        raise FdeMemoryError(f"历史目录不是目录：{base}")
    series_dir = _history_series_dir(history_dir, series)
    if series_dir.exists() and not series_dir.is_dir():
        raise FdeMemoryError(f"历史系列目录不是目录：{series_dir}")
    return series_dir


def _history_unknown_entries(series_dir: Path) -> list:
    """系列目录下不符合 `<UTC 时间戳>.json` 命名或不是文件的条目（坏历史目录证据）。"""
    if not series_dir.is_dir():
        return []
    unknown: list = []
    try:
        children = sorted(series_dir.iterdir())
    except OSError as exc:
        raise FdeMemoryError(f"读取历史目录失败：{series_dir}（{exc}）") from exc
    for p in children:
        if p.name.startswith("."):
            continue
        if not p.is_file() or not _HISTORY_NAME_RE.match(p.name):
            unknown.append(p.name)
    return unknown


def history_prune(series, keep, history_dir=None, apply: bool = False) -> dict:
    """按时间戳保留最新 `keep` 个历史版本，其余删除；默认 dry-run，`apply=True` 才真删。

    返回 `{series, dir, keep, total, apply, dry_run, kept, deleted, kept_count,
    deleted_count, freed_bytes}`；`kept`/`deleted` 为快照名（时间戳）列表，
    dry-run 时 `deleted` 列出「将删除」的版本而 `deleted_count` 恒为 0。
    `keep <= 0` 或坏历史目录（路径不是目录、含无法识别条目）抛 FdeMemoryError。
    """
    if isinstance(keep, bool) or not isinstance(keep, int) or keep <= 0:
        raise FdeMemoryError(f"--keep 必须是正整数（N>=1），收到 {keep!r}")
    series_dir = _history_dir_guards(history_dir, series)
    unknown = _history_unknown_entries(series_dir)
    if unknown:
        raise FdeMemoryError(
            f"坏历史目录：{series_dir} 含无法识别的条目：{', '.join(unknown[:5])}"
            + ("…" if len(unknown) > 5 else "")
        )
    try:
        entries = _history_entries(series_dir)
    except OSError as exc:
        raise FdeMemoryError(f"读取历史目录失败：{series_dir}（{exc}）") from exc
    total = len(entries)
    cut = max(total - keep, 0)
    kept = entries[cut:]
    deleted = entries[:cut]
    report = {
        "series": series,
        "dir": str(series_dir),
        "keep": keep,
        "total": total,
        "apply": bool(apply),
        "dry_run": not apply,
        "kept": [e["snap"] for e in kept],
        "deleted": [e["snap"] for e in deleted],
        "kept_count": len(kept),
        "deleted_count": 0,
        "freed_bytes": 0,
    }
    if not apply:
        return report
    removed = 0
    freed = 0
    for entry in deleted:
        target = Path(entry["path"])
        try:
            size = target.stat().st_size
            target.unlink()
        except FileNotFoundError:
            continue
        except OSError as exc:
            raise FdeMemoryError(
                f"删除历史版本失败：{target}（{exc}）；本次已删除 {removed} 个"
            ) from exc
        removed += 1
        freed += size
    report["deleted_count"] = removed
    report["freed_bytes"] = freed
    return report


def _load_history_snapshot(entry: dict) -> dict:
    """读取一条历史版本的快照内容；坏 JSON / 结构不对抛 FdeMemoryError。"""
    p = Path(entry["path"])
    try:
        data = json.loads(p.read_text(encoding="utf-8"))
    except (OSError, ValueError) as exc:
        raise FdeMemoryError(f"历史版本不是合法 JSON：{p}（{exc}）") from exc
    _check_snapshot_shape(data)
    return data


def history_diff(series, snap_a, snap_b, history_dir=None) -> dict:
    """比较同一系列的两个历史版本，复用 `diff_snapshots` 语义输出 added/removed/changed。"""
    series_dir = _history_dir_guards(history_dir, series)
    entry_a = _resolve_history_snap(series_dir, snap_a)
    entry_b = _resolve_history_snap(series_dir, snap_b)
    data_a = _load_history_snapshot(entry_a)
    data_b = _load_history_snapshot(entry_b)
    report = diff_snapshots(data_a, data_b)
    report["a"] = entry_a["snap"]
    report["b"] = entry_b["snap"]
    report["series"] = series
    return report


def history_verify(series, key_file=None, history_dir=None) -> dict:
    """遍历某系列历史快照及其 `<snap>.json.sig.json` 批量验签。

    返回 `fde.memory.history.verify/v1`：`{schema, series, ok, checked, items}`，
    items 每项 `{ts, ok, sha_ok, mac_checked, mac_ok, reason}`。
    给了 key 时缺签名 / 验签失败该项 ok=False；无历史组返回空态（ok=True, checked=0, items=[]）。
    """
    series_dir = _history_dir_guards(history_dir, series)
    entries = _history_entries(series_dir)
    key = _load_sign_key(key_file) if key_file is not None else None
    items: list = []
    for entry in entries:
        ts = entry["snap"]
        snap_path = Path(entry["path"])
        sig_path = Path(str(snap_path) + ".sig.json")
        try:
            digest = _sha256_bytes(snap_path.read_bytes())
        except OSError as exc:
            items.append({"ts": ts, "ok": False, "sha_ok": False, "mac_checked": False,
                          "mac_ok": None, "reason": f"读取历史快照失败：{exc}"})
            continue
        if not sig_path.is_file():
            if key is not None:
                items.append({"ts": ts, "ok": False, "sha_ok": False, "mac_checked": False,
                              "mac_ok": None, "reason": "缺少签名"})
            else:
                items.append({"ts": ts, "ok": True, "sha_ok": False, "mac_checked": False,
                              "mac_ok": None, "reason": "未签名（未给 --key-file，跳过）"})
            continue
        try:
            payload = json.loads(sig_path.read_text(encoding="utf-8"))
            if not isinstance(payload, dict):
                raise ValueError("签名文件顶层必须是 JSON 对象")
            if payload.get("schema") != SIG_SCHEMA:
                raise ValueError(f"签名 schema 必须是 {SIG_SCHEMA!r}")
            if payload.get("algorithm") != SIG_ALGORITHM:
                raise ValueError(f"签名 algorithm 必须是 {SIG_ALGORITHM!r}")
        except (OSError, ValueError) as exc:
            items.append({"ts": ts, "ok": False, "sha_ok": False, "mac_checked": False,
                          "mac_ok": None, "reason": f"签名文件无效：{exc}"})
            continue
        sha_ok = hmac.compare_digest(str(payload.get("sha256", "")), digest)
        mac_checked = key is not None
        mac_ok = None
        if mac_checked:
            mac_ok = hmac.compare_digest(str(payload.get("mac", "")), _sig_mac(key, digest))
        ok = bool(sha_ok and (mac_ok if mac_checked else True))
        reason = ""
        if not ok:
            reason = "sha256 不一致" if not sha_ok else "mac 不一致"
        items.append({"ts": ts, "ok": ok, "sha_ok": bool(sha_ok),
                      "mac_checked": mac_checked, "mac_ok": mac_ok, "reason": reason})
    return {
        "schema": HISTORY_VERIFY_SCHEMA,
        "series": series,
        "ok": all(item["ok"] for item in items),
        "checked": len(items),
        "items": items,
    }


# --------------------------------------------------------------------------- #
# 记忆离线包（T-1575：bundle / bundle verify）
# --------------------------------------------------------------------------- #
def default_bundle_path(file) -> Path:
    """`<file>` → `<file>.bundle.zip`（与快照同目录）。"""
    return Path(str(file) + ".bundle.zip")


def bundle_snapshot(file, history_group=None, rules=None, out=None, history_dir=None) -> dict:
    """把快照 + 可选历史/规则 + manifest.json 打成 zip（不写任何密钥）。"""
    src = Path(file)
    data = load_snapshot(src)
    files: dict = {"snapshot.json": src.read_bytes()}
    snap_sig = default_sig_path(src)
    if snap_sig.is_file():
        files["snapshot.json.sig.json"] = snap_sig.read_bytes()
    if history_group is not None:
        series_dir = _history_dir_guards(history_dir, history_group)
        for entry in _history_entries(series_dir):
            snap_path = Path(entry["path"])
            files[f"history/{entry['snap']}.json"] = snap_path.read_bytes()
            sig_path = Path(str(snap_path) + ".sig.json")
            if sig_path.is_file():
                files[f"history/{entry['snap']}.json.sig.json"] = sig_path.read_bytes()
    if rules is not None:
        load_rules_library(rules)  # 坏规则库拒绝打包
        files["rules.json"] = Path(rules).read_bytes()
    file_rows = [
        {"path": name, "sha256": _sha256_bytes(content), "size": len(content)}
        for name, content in sorted(files.items())
    ]
    manifest = {
        "schema": BUNDLE_SCHEMA,
        "series": data.get("series", ""),
        "created_at": _now_iso(),
        "history_group": history_group,
        "files": file_rows,
    }
    manifest_bytes = (json.dumps(manifest, ensure_ascii=False, indent=2) + "\n").encode("utf-8")
    target = Path(out) if out is not None else default_bundle_path(src)
    if target.exists() and target.is_dir():
        raise FdeMemoryError(f"离线包输出路径是目录：{target}")
    target.parent.mkdir(parents=True, exist_ok=True)
    tmp = target.with_name(target.name + f".tmp.{os.getpid()}")
    try:
        with zipfile.ZipFile(tmp, "w", zipfile.ZIP_DEFLATED) as zf:
            for name in sorted(files):
                zf.writestr(name, files[name])
            zf.writestr("manifest.json", manifest_bytes)
        os.replace(tmp, target)
    finally:
        if tmp.exists():
            try:
                tmp.unlink()
            except OSError:
                pass
    raw = target.read_bytes()
    return {
        "schema": BUNDLE_SCHEMA,
        "path": str(target),
        "series": manifest["series"],
        "history_group": history_group,
        "rules": str(rules) if rules is not None else None,
        "bytes": len(raw),
        "sha256": _sha256_bytes(raw),
        "files": file_rows,
    }


def bundle_verify(zip_file) -> dict:
    """校验离线包 manifest：缺文件 / 内容大小或 sha256 不符 / 多出未登记文件 → ok=False。"""
    target = Path(zip_file)
    if not target.is_file():
        raise FdeMemoryError(f"离线包不存在：{target}")
    report = {
        "schema": BUNDLE_VERIFY_SCHEMA,
        "zip": str(target),
        "ok": False,
        "manifest_ok": False,
        "checked": 0,
        "missing": [],
        "mismatched": [],
        "extra": [],
        "reason": "",
    }
    try:
        with zipfile.ZipFile(target, "r") as zf:
            names = [n for n in zf.namelist() if not n.endswith("/")]
            if "manifest.json" not in names:
                report["reason"] = "缺少 manifest.json"
                return report
            try:
                manifest = json.loads(zf.read("manifest.json").decode("utf-8"))
            except (ValueError, UnicodeDecodeError) as exc:
                report["reason"] = f"manifest.json 不是合法 JSON：{exc}"
                return report
            if not isinstance(manifest, dict) or manifest.get("schema") != BUNDLE_SCHEMA:
                report["reason"] = f"manifest schema 必须是 {BUNDLE_SCHEMA!r}"
                return report
            entries = manifest.get("files")
            if not isinstance(entries, list):
                report["reason"] = "manifest files 必须是数组"
                return report
            report["manifest_ok"] = True
            listed = []
            for index, item in enumerate(entries):
                if not isinstance(item, dict) or not isinstance(item.get("path"), str):
                    report["reason"] = f"manifest files[{index}] 结构不合法"
                    report["manifest_ok"] = False
                    return report
                listed.append(item)
            listed_names = {item["path"] for item in listed}
            report["checked"] = len(listed)
            for item in listed:
                name = item["path"]
                if name not in names:
                    report["missing"].append(name)
                    continue
                raw = zf.read(name)
                if len(raw) != item.get("size") or _sha256_bytes(raw) != item.get("sha256"):
                    report["mismatched"].append(name)
            report["extra"] = sorted(set(names) - listed_names - {"manifest.json"})
    except zipfile.BadZipFile as exc:
        raise FdeMemoryError(f"离线包不是合法 zip：{target}（{exc}）") from exc
    report["ok"] = bool(
        report["manifest_ok"]
        and not report["missing"]
        and not report["mismatched"]
        and not report["extra"]
    )
    if not report["ok"] and not report["reason"]:
        parts = []
        if report["missing"]:
            parts.append("缺文件：" + ", ".join(report["missing"]))
        if report["mismatched"]:
            parts.append("校验不符：" + ", ".join(report["mismatched"]))
        if report["extra"]:
            parts.append("未登记文件：" + ", ".join(report["extra"]))
        report["reason"] = "；".join(parts)
    return report


# --------------------------------------------------------------------------- #
# 导出
# --------------------------------------------------------------------------- #
def export_json(data: dict) -> str:
    return json.dumps(data, ensure_ascii=False, indent=2)


def export_markdown(data: dict) -> str:
    series = data.get("series", "")
    lines = [f"# 业务记忆：{series}", "", f"- schema: `{data.get('schema', '')}`",
             f"- 更新时间：{data.get('updated_at', '')}", ""]

    def _none(arr):
        return len(arr) == 0

    lines.append("## 业务术语")
    if _none(data.get("glossary", [])):
        lines.append("")
        lines.append("（暂无）")
    else:
        lines.append("")
        lines.append("| 术语 | 业务含义 |")
        lines.append("|---|---|")
        for item in data.get("glossary", []):
            if isinstance(item, dict):
                lines.append(f"| {item.get('term', '')} | {item.get('meaning', '')} |")
    lines.append("")

    lines.append("## 干系人")
    if _none(data.get("stakeholders", [])):
        lines.append("")
        lines.append("（暂无）")
    else:
        lines.append("")
        lines.append("| 姓名 | 角色 |")
        lines.append("|---|---|")
        for item in data.get("stakeholders", []):
            if isinstance(item, dict):
                lines.append(f"| {item.get('name', '')} | {item.get('role', '')} |")
    lines.append("")

    lines.append("## 合规红线")
    lines.append("")
    redlines = data.get("compliance_redlines", [])
    if not redlines:
        lines.append("（暂无）")
    else:
        lines.extend(f"- {x}" for x in redlines)
    lines.append("")

    lines.append("## 数据 quirks")
    lines.append("")
    quirks = data.get("data_quirks", [])
    if not quirks:
        lines.append("（暂无）")
    else:
        lines.extend(f"- {x}" for x in quirks)
    lines.append("")

    lines.append("## 阶段历史")
    lines.append("")
    history = data.get("history", [])
    if not history:
        lines.append("（暂无）")
    else:
        for item in history:
            if isinstance(item, dict):
                lines.append(f"- {item.get('date', '')}：{item.get('summary', '')}")
    lines.append("")
    return "\n".join(lines)


def export_text(data: dict) -> str:
    lines = [f"业务记忆快照 · 组 {data.get('series', '')}（{data.get('schema', '')}）",
             f"更新时间：{data.get('updated_at', '')}", ""]
    lines.append("业务术语：")
    gloss = data.get("glossary", [])
    lines.extend([f"  - {g.get('term')}：{g.get('meaning')}" for g in gloss if isinstance(g, dict)] or ["  （暂无）"])
    lines.append("干系人：")
    st = data.get("stakeholders", [])
    lines.extend([f"  - {s.get('name')}（{s.get('role')}）" for s in st if isinstance(s, dict)] or ["  （暂无）"])
    lines.append("合规红线：")
    lines.extend([f"  - {x}" for x in data.get("compliance_redlines", [])] or ["  （暂无）"])
    lines.append("数据 quirks：")
    lines.extend([f"  - {x}" for x in data.get("data_quirks", [])] or ["  （暂无）"])
    lines.append("阶段历史：")
    hist = data.get("history", [])
    lines.extend([f"  - {h.get('date')}：{h.get('summary')}" for h in hist if isinstance(h, dict)] or ["  （暂无）"])
    return "\n".join(lines)


# --------------------------------------------------------------------------- #
# 快照报告（T-1572：md / html，fde.memory.report/v1）
# --------------------------------------------------------------------------- #
def _md_cell(value) -> str:
    """Markdown 表格单元格转义：竖线转义、换行压成空格。"""
    text = str(value).replace("\r\n", " ").replace("\n", " ").replace("\r", " ")
    return text.replace("|", "\\|")


def render_report_markdown(data: dict) -> str:
    """把业务记忆快照渲染为 Markdown 报告（术语/干系人/红线/quirks/历史摘要）。"""
    _check_snapshot_shape(data)
    series = data.get("series", "")
    lines = [f"# 业务记忆快照报告：{series}", "",
             f"- schema: `{data.get('schema', '')}`",
             f"- 报告 schema: `{REPORT_SCHEMA}`",
             f"- 更新时间：{data.get('updated_at', '')}", ""]

    glossary = data.get("glossary", [])
    lines.append(f"## 业务术语（{len(glossary)}）")
    lines.append("")
    if not glossary:
        lines.append("（暂无）")
    else:
        lines.append("| 术语 | 业务含义 |")
        lines.append("|---|---|")
        for item in glossary:
            if isinstance(item, dict):
                lines.append(f"| {_md_cell(item.get('term', ''))} | {_md_cell(item.get('meaning', ''))} |")
    lines.append("")

    stakeholders = data.get("stakeholders", [])
    lines.append(f"## 干系人（{len(stakeholders)}）")
    lines.append("")
    if not stakeholders:
        lines.append("（暂无）")
    else:
        lines.append("| 姓名 | 角色 |")
        lines.append("|---|---|")
        for item in stakeholders:
            if isinstance(item, dict):
                lines.append(f"| {_md_cell(item.get('name', ''))} | {_md_cell(item.get('role', ''))} |")
    lines.append("")

    redlines = data.get("compliance_redlines", [])
    lines.append(f"## 合规红线（{len(redlines)}）")
    lines.append("")
    if not redlines:
        lines.append("（暂无）")
    else:
        lines.extend(f"- {x}" for x in redlines)
    lines.append("")

    quirks = data.get("data_quirks", [])
    lines.append(f"## 数据 quirks（{len(quirks)}）")
    lines.append("")
    if not quirks:
        lines.append("（暂无）")
    else:
        lines.extend(f"- {x}" for x in quirks)
    lines.append("")

    history = data.get("history", [])
    lines.append(f"## 历史摘要（{len(history)}）")
    lines.append("")
    if not history:
        lines.append("（暂无）")
    else:
        for item in history:
            if isinstance(item, dict):
                lines.append(f"- {item.get('date', '')}：{item.get('summary', '')}")
    lines.append("")
    return "\n".join(lines)


def render_report_html(data: dict) -> str:
    """把业务记忆快照渲染为单文件 HTML 报告（内联 CSS、无外链、全部转义）。"""
    import html as _html

    _check_snapshot_shape(data)
    e = lambda v: _html.escape(str(v), quote=True)  # noqa: E731
    series = data.get("series", "")

    def _list_section(title: str, items: list) -> str:
        if not items:
            return f"<section><h2>{e(title)}（0）</h2><p class=\"muted\">（暂无）</p></section>"
        lis = "".join(f"<li>{e(x)}</li>" for x in items)
        return f"<section><h2>{e(title)}（{len(items)}）</h2><ul>{lis}</ul></section>"

    gloss = data.get("glossary", [])
    if gloss:
        rows = "".join(
            f"<tr><td>{e(item.get('term', ''))}</td><td>{e(item.get('meaning', ''))}</td></tr>"
            for item in gloss if isinstance(item, dict)
        )
        gloss_html = (f"<section><h2>业务术语（{len(gloss)}）</h2>"
                      f"<table><thead><tr><th>术语</th><th>业务含义</th></tr></thead>"
                      f"<tbody>{rows}</tbody></table></section>")
    else:
        gloss_html = "<section><h2>业务术语（0）</h2><p class=\"muted\">（暂无）</p></section>"

    st = data.get("stakeholders", [])
    if st:
        rows = "".join(
            f"<tr><td>{e(item.get('name', ''))}</td><td>{e(item.get('role', ''))}</td></tr>"
            for item in st if isinstance(item, dict)
        )
        st_html = (f"<section><h2>干系人（{len(st)}）</h2>"
                   f"<table><thead><tr><th>姓名</th><th>角色</th></tr></thead>"
                   f"<tbody>{rows}</tbody></table></section>")
    else:
        st_html = "<section><h2>干系人（0）</h2><p class=\"muted\">（暂无）</p></section>"

    history = data.get("history", [])
    if history:
        lis = "".join(
            f"<li>{e(item.get('date', ''))}：{e(item.get('summary', ''))}</li>"
            for item in history if isinstance(item, dict)
        )
        hist_html = f"<section><h2>历史摘要（{len(history)}）</h2><ul>{lis}</ul></section>"
    else:
        hist_html = "<section><h2>历史摘要（0）</h2><p class=\"muted\">（暂无）</p></section>"

    css = (
        "body{font-family:-apple-system,BlinkMacSystemFont,'Segoe UI',sans-serif;"
        "margin:24px;color:#222;line-height:1.6}"
        "h1{font-size:22px}h2{font-size:17px;margin-top:20px}"
        "table{border-collapse:collapse;width:100%}"
        "th,td{border:1px solid #ddd;padding:6px 8px;text-align:left;vertical-align:top}"
        "th{background:#f5f5f5}.muted{color:#888}ul{margin:6px 0 6px 20px}"
    )
    return (
        "<!DOCTYPE html>\n"
        "<html lang=\"zh-CN\">\n<head>\n<meta charset=\"utf-8\">\n"
        f"<title>业务记忆快照报告：{e(series)}</title>\n"
        f"<style>{css}</style>\n</head>\n<body>\n"
        f"<h1>业务记忆快照报告：{e(series)}</h1>\n"
        "<p class=\"meta\">"
        f"schema: {e(data.get('schema', ''))} · 报告 schema: {e(REPORT_SCHEMA)} · "
        f"更新时间：{e(data.get('updated_at', ''))}</p>\n"
        f"{gloss_html}\n{st_html}\n"
        + _list_section("合规红线", data.get("compliance_redlines", [])) + "\n"
        + _list_section("数据 quirks", data.get("data_quirks", [])) + "\n"
        + hist_html + "\n</body>\n</html>\n"
    )


def build_report(file, fmt: str = "md", redact_builtin=None, out=None) -> dict:
    """读取快照 → 可选脱敏 → 渲染 md/html；--out 原子写文件。返回 fde.memory.report/v1 报告。"""
    if fmt not in ("md", "html"):
        raise FdeMemoryError(f"--format 只支持 md|html，收到 {fmt!r}")
    src = Path(file)
    data = load_snapshot(src)
    builtin_names: list = []
    if redact_builtin is not None:
        rules = load_builtin_rules(redact_builtin)
        builtin_names = [name for name, _re in rules]
        data = redact_snapshot(data, rules)
    content = render_report_html(data) if fmt == "html" else render_report_markdown(data)
    content_bytes = content.encode("utf-8")
    out_path = None
    if out is not None:
        out_path = Path(out)
        if out_path.exists() and out_path.is_dir():
            raise FdeMemoryError(f"报告输出路径是目录：{out_path}")
        out_path.parent.mkdir(parents=True, exist_ok=True)
        tmp = out_path.with_name(out_path.name + f".tmp.{os.getpid()}")
        try:
            tmp.write_bytes(content_bytes)
            os.replace(tmp, out_path)
        finally:
            if tmp.exists():
                try:
                    tmp.unlink()
                except OSError:
                    pass
    return {
        "schema": REPORT_SCHEMA,
        "series": data.get("series", ""),
        "format": fmt,
        "redact_builtin": builtin_names,
        "out": str(out_path) if out_path is not None else None,
        "bytes": len(content_bytes),
        "sha256": _sha256_bytes(content_bytes),
        "content": content,
    }


# --------------------------------------------------------------------------- #
# CLI
# --------------------------------------------------------------------------- #
def _print_report(report: dict, as_json: bool) -> None:
    if as_json:
        print(json.dumps(report, ensure_ascii=False, indent=2))
        return
    tag = "OK" if report["ok"] else "FAIL"
    lines = [f"[{tag}] {report['path']}（strict={'on' if report['strict'] else 'off'}）"]
    lines.extend(f"  ERROR: {e}" for e in report["errors"])
    lines.extend(f"  WARN: {w}" for w in report["warnings"])
    if report["ok"] and not report["warnings"]:
        lines.append("  校验通过（无结构错误 / 空项 / 隐私线索）")
    print("\n".join(lines))


def main(argv: list[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="FDE 业务记忆快照 fde.memory/v1 CLI")
    sub = parser.add_subparsers(dest="cmd", required=True)

    p_init = sub.add_parser("init", help="创建空快照（已存在不覆盖，除非 --force）")
    p_init.add_argument("--series", required=True)
    p_init.add_argument("--out", default="./discovery", help="discovery 目录（默认 ./discovery）")
    p_init.add_argument("--force", action="store_true")

    p_term = sub.add_parser("add-term", help="追加业务术语")
    p_term.add_argument("file")
    p_term.add_argument("--term", required=True)
    p_term.add_argument("--meaning", required=True)

    p_st = sub.add_parser("add-stakeholder", help="追加干系人")
    p_st.add_argument("file")
    p_st.add_argument("--name", required=True)
    p_st.add_argument("--role", required=True)

    p_red = sub.add_parser("add-redline", help="追加合规红线")
    p_red.add_argument("file")
    p_red.add_argument("--text", required=True)

    p_quirk = sub.add_parser("add-quirk", help="追加数据 quirk")
    p_quirk.add_argument("file")
    p_quirk.add_argument("--text", required=True)

    p_hist = sub.add_parser("add-history", help="追加阶段历史")
    p_hist.add_argument("file")
    p_hist.add_argument("--summary", required=True)
    p_hist.add_argument("--date", default=None)

    p_exp = sub.add_parser("export", help="导出可读文本 / Markdown / JSON")
    p_exp.add_argument("file")
    p_exp.add_argument("--md", action="store_true")
    p_exp.add_argument("--json", action="store_true", dest="as_json")

    p_chk = sub.add_parser("check", help="校验快照（--strict 时空项/隐私 WARN 也算失败）")
    p_chk.add_argument("file")
    p_chk.add_argument("--strict", action="store_true")
    p_chk.add_argument("--rules", default=None, help="自定义脱敏规则文件（fde.memory.redact-rules/v1）")
    p_chk.add_argument("--builtin", action="append", default=None,
                       help="启用内置脱敏规则（逗号分隔，如 phone_cn,email）")
    p_chk.add_argument("--summary", action="store_true", help="附带脱敏摘要（不回显原文/敏感值）")
    p_chk.add_argument("--json", action="store_true", dest="as_json")

    p_from = sub.add_parser("from-discovery", help="从 discovery/<组>.md 抽草稿（只抽不编）")
    p_from.add_argument("discovery")
    p_from.add_argument("--out", default=None, help="输出文件（默认为 <文档目录>/<组>.memory.json）")
    p_from.add_argument("--force", action="store_true", help="目标已存在时覆盖")
    p_from.add_argument("--dry-run", action="store_true", dest="dry_run", help="只打印草稿，不写文件")
    p_from.add_argument("--merge", action="store_true", help="增量合并到已有快照（保留手工条目）")
    p_from.add_argument("--strategy", default=None,
                        help="merge 策略：keep-existing|prefer-draft|report-only（缺省 keep-existing）")
    p_from.add_argument("--into", default=None, help="merge 模式目标文件（缺省 discovery/<组>.memory.json）")
    p_from.add_argument("--hive-dir", default=None, dest="hive_dir", help="协调仓目录（按组名解析 discovery/<组>.md）")
    p_from.add_argument("--json", action="store_true", dest="as_json", help="merge 模式输出 JSON 报告")

    p_report = sub.add_parser("report", help="生成快照可读报告（md/html，fde.memory.report/v1）")
    p_report.add_argument("file")
    p_report.add_argument("--format", choices=("md", "html"), default="md",
                          help="输出格式：md（缺省）或 html（单文件内联 CSS 无外链）")
    p_report.add_argument("--out", default=None, help="报告输出文件（缺省打印到 stdout）")
    p_report.add_argument("--redact-builtin", default=None, dest="redact_builtin",
                          help="渲染前启用内置脱敏规则（逗号分隔，如 phone_cn,email）")
    p_report.add_argument("--json", action="store_true", dest="as_json")

    p_diff = sub.add_parser("diff", help="比较两份业务记忆快照（只读，md/html 报告）")
    p_diff.add_argument("a")
    p_diff.add_argument("b")
    p_diff.add_argument("--format", choices=("md", "html"), default="md",
                        help="报告格式：md（缺省）或 html（单文件内联 CSS 无外链）")
    p_diff.add_argument("--out", default=None, help="报告输出文件（缺省打印到 stdout）")
    p_diff.add_argument("--json", action="store_true", dest="as_json")

    p_merge_files = sub.add_parser(
        "merge", help="合并两份业务记忆快照为一份（列表去重合并，标量冲突按 --prefer）")
    p_merge_files.add_argument("base", help="基准快照（顺序与冲突默认取值来源）")
    p_merge_files.add_argument("theirs", help="并入的快照（新条目追加在后）")
    p_merge_files.add_argument("--out", required=True, help="合并输出文件")
    p_merge_files.add_argument("--prefer", choices=list(MERGE_SNAPSHOT_PREFER), default="base",
                               help="标量字段冲突取值（缺省 base）")
    p_merge_files.add_argument("--force", action="store_true", help="输出已存在且内容不同时覆盖")
    p_merge_files.add_argument("--dry-run", action="store_true", dest="dry_run", help="只出报告不写文件")
    p_merge_files.add_argument("--json", action="store_true", dest="as_json")

    p_sign = sub.add_parser("sign", help="对业务记忆快照签名（fde.memory.sig/v1，HMAC-SHA256）")
    p_sign.add_argument("file")
    p_sign.add_argument("--key-file", required=True, dest="key_file", help="HMAC 密钥文件（非空）")
    p_sign.add_argument("--sig-out", default=None, dest="sig_out",
                        help="签名输出文件（缺省 <file>.sig.json）")
    p_sign.add_argument("--json", action="store_true", dest="as_json")

    p_verify = sub.add_parser("verify", help="校验快照签名（sha256；给了 --key-file 再重算 mac）")
    p_verify.add_argument("file")
    p_verify.add_argument("--sig", default=None, help="签名文件（缺省 <file>.sig.json）")
    p_verify.add_argument("--key-file", default=None, dest="key_file",
                          help="给了则用该密钥重算 mac（不给则只比对 sha256）")
    p_verify.add_argument("--json", action="store_true", dest="as_json")

    p_query = sub.add_parser("query", help="按关键词检索业务记忆（只读，空态 exit 0）")
    p_query.add_argument("keyword", nargs="+", help="关键词（多个缺省 AND 全命中；单个保持既有输出）")
    p_query.add_argument("--file", default=None, dest="file", help="快照文件（缺省取 ./discovery 下唯一 <组>.memory.json）")
    p_query.add_argument("--field", default=None, choices=list(QUERY_FIELD_ALIASES),
                         help="只检索指定字段：term|stakeholder|redline|quirk|history")
    p_query.add_argument("--any", action="store_true", dest="any_mode",
                         help="多关键词任一命中（OR；缺省全部命中 AND）")
    p_query.add_argument("--min-score", default=None, dest="min_score",
                         help="只保留 score>=N 的命中（缺省 1；负值/非法 exit 2）")
    p_query.add_argument("--limit", default=None,
                         help="最多返回 N 条（缺省不限；负值/非法 exit 2）")
    p_query.add_argument("--json", action="store_true", dest="as_json")

    p_red = sub.add_parser("redact", help="输出脱敏副本（命中替换 [已脱敏]，默认不改原文件）")
    p_red.add_argument("file")
    p_red.add_argument("--out", default=None, help="副本路径（默认 <组>.redacted.json）")
    p_red.add_argument("--rules", default=None, help="自定义脱敏规则文件（fde.memory.redact-rules/v1）")
    p_red.add_argument("--builtin", action="append", default=None,
                       help="启用内置脱敏规则（逗号分隔，如 phone_cn,email）")
    p_red.add_argument("--json", action="store_true", dest="as_json", help="只输出脱敏命中统计 JSON")
    p_red.add_argument("--force", action="store_true", help="副本已存在时覆盖")

    p_rules = sub.add_parser("rules", help="内置脱敏规则库：list / export / import / test")
    rules_sub = p_rules.add_subparsers(dest="rules_cmd", required=True)
    p_rules_list = rules_sub.add_parser("list", help="列出内置脱敏规则")
    p_rules_list.add_argument("--json", action="store_true", dest="as_json")

    p_rules_export = rules_sub.add_parser("export", help="导出内置 + 自定义规则库（fde.redact.rules/v1）")
    p_rules_export.add_argument("--out", required=True, help="导出文件路径")
    p_rules_export.add_argument("--library", default=None,
                                help="自定义规则库文件（缺省 HIVE_FDE_REDACT_RULES 或 ~/.hive/fde_redact_rules.json）")
    p_rules_export.add_argument("--json", action="store_true", dest="as_json")

    p_rules_import = rules_sub.add_parser("import", help="导入规则库文件（校验 name/regex 并去重）")
    p_rules_import.add_argument("file")
    p_rules_import.add_argument("--merge", action="store_true", help="与内置规则合并后写入（缺省只写导入规则）")
    p_rules_import.add_argument("--rules-out", default=None, dest="rules_out",
                                help="规则库写入路径（缺省 HIVE_FDE_REDACT_RULES 或 ~/.hive/fde_redact_rules.json）")
    p_rules_import.add_argument("--json", action="store_true", dest="as_json")

    p_rules_lint = rules_sub.add_parser("lint", help="规则库体检：规则名/正则编译/替换串/重复")
    p_rules_lint.add_argument("file")
    p_rules_lint.add_argument("--json", action="store_true", dest="as_json")

    p_rules_test = rules_sub.add_parser("test", help="试跑脱敏规则并输出每条命中数（片段脱敏前 2 后 2）")
    p_rules_test.add_argument("--text", required=True, help="待试跑文本")
    p_rules_test.add_argument("--builtin", action="append", default=None,
                              help="启用内置规则（逗号分隔，如 phone_cn,email；缺省全部内置）")
    p_rules_test.add_argument("--rules", default=None, help="自定义规则库文件（fde.redact.rules/v1 或旧 redact-rules/v1）")
    p_rules_test.add_argument("--json", action="store_true", dest="as_json")
    p_pub = sub.add_parser("publish", help="把快照原子发布到业务视图目录 <dir>/<series>.memory.json")
    p_pub.add_argument("file")
    p_pub.add_argument("--to", required=True, dest="to_dir", help="业务视图目录（必须已存在且是目录）")
    p_pub.add_argument("--dry-run", action="store_true", dest="dry_run", help="只报告不写目标")
    p_pub.add_argument("--force", action="store_true", help="目标已存在且内容不同时覆盖")
    p_pub.add_argument("--json", action="store_true", dest="as_json")
    p_history = sub.add_parser("history", help="快照版本历史：save / list / restore / prune / diff")
    history_sub = p_history.add_subparsers(dest="history_cmd", required=True)

    p_hsave = history_sub.add_parser("save", help="校验后把快照存入历史目录")
    p_hsave.add_argument("file")
    p_hsave.add_argument("--history-dir", default=None, dest="history_dir",
                         help="历史目录（缺省 HIVE_FDE_MEMORY_HISTORY 或 ~/.hive/fde_memory_history）")
    p_hsave.add_argument("--json", action="store_true", dest="as_json")

    p_hlist = history_sub.add_parser("list", help="列出某系列历史版本（按时间升序）")
    p_hlist.add_argument("series")
    p_hlist.add_argument("--history-dir", default=None, dest="history_dir")
    p_hlist.add_argument("--json", action="store_true", dest="as_json")

    p_hrestore = history_sub.add_parser("restore", help="从历史版本恢复（默认 dry-run，--apply 才写）")
    p_hrestore.add_argument("series")
    p_hrestore.add_argument("snap")
    p_hrestore.add_argument("--out", required=True)
    p_hrestore.add_argument("--apply", action="store_true")
    p_hrestore.add_argument("--force", action="store_true")
    p_hrestore.add_argument("--history-dir", default=None, dest="history_dir")
    p_hrestore.add_argument("--json", action="store_true", dest="as_json")

    p_hprune = history_sub.add_parser("prune", help="按保留数清理旧历史版本（默认 dry-run，--apply 才删）")
    p_hprune.add_argument("series")
    p_hprune.add_argument("--keep", required=True, type=int, help="保留最新 N 个版本（N>=1）")
    p_hprune.add_argument("--apply", action="store_true", help="实际删除旧版本")
    p_hprune.add_argument("--dry-run", action="store_true", dest="dry_run", help="只报告不删除（缺省行为）")
    p_hprune.add_argument("--history-dir", default=None, dest="history_dir")
    p_hprune.add_argument("--json", action="store_true", dest="as_json")

    p_hdiff = history_sub.add_parser("diff", help="比较同一系列的两个历史版本（只读）")
    p_hdiff.add_argument("series")
    p_hdiff.add_argument("ts1", help="旧版本时间戳（或唯一片段 / latest）")
    p_hdiff.add_argument("ts2", help="新版本时间戳（或唯一片段 / latest）")
    p_hdiff.add_argument("--history-dir", default=None, dest="history_dir")
    p_hdiff.add_argument("--json", action="store_true", dest="as_json")

    p_hverify = history_sub.add_parser("verify", help="遍历历史快照及签名批量验签（只读）")
    p_hverify.add_argument("series")
    p_hverify.add_argument("--key-file", default=None, dest="key_file",
                           help="给了则要求每个历史快照有签名并重算 mac（缺签名/失败 exit 1）")
    p_hverify.add_argument("--history-dir", default=None, dest="history_dir")
    p_hverify.add_argument("--json", action="store_true", dest="as_json")

    p_bundle = sub.add_parser("bundle", help="记忆离线包：打包快照+历史/规则+manifest，或 verify <zip> 校验")
    p_bundle.add_argument("targets", nargs="+", help="<file> 打包；或 verify <zip> 校验")
    p_bundle.add_argument("--history-group", default=None, dest="history_group",
                          help="附带该组的历史快照与签名")
    p_bundle.add_argument("--rules", default=None, help="附带脱敏规则库文件（需合法）")
    p_bundle.add_argument("--out", default=None, help="输出 zip（缺省 <file>.bundle.zip）")
    p_bundle.add_argument("--history-dir", default=None, dest="history_dir",
                          help="历史目录（缺省 HIVE_FDE_MEMORY_HISTORY 或 ~/.hive/fde_memory_history）")
    p_bundle.add_argument("--json", action="store_true", dest="as_json")

    p_scan = sub.add_parser("scan", help="敏感扫描：命中规则/字段/脱敏片段（不输出原文），有命中 exit 1")
    p_scan.add_argument("file")
    p_scan.add_argument("--rules", default=None, help="自定义规则库文件（fde.redact.rules/v1 或旧 redact-rules/v1）")
    p_scan.add_argument("--builtin", action="append", default=None,
                        help="内置规则子集（逗号分隔，如 phone_cn,email；缺省 phone_cn,email）")
    p_scan.add_argument("--json", action="store_true", dest="as_json")

    args = parser.parse_args(argv)

    try:
        if getattr(args, "strategy", None) is not None:
            if args.strategy not in MERGE_STRATEGIES:
                raise FdeMemoryError(
                    f"未知合并策略：{args.strategy!r}（可选：{'|'.join(MERGE_STRATEGIES)}）"
                )
            if args.cmd == "from-discovery" and not args.merge:
                raise FdeMemoryError("--strategy 只能与 --merge 一起使用")
        if args.cmd == "init":
            path = snapshot_path_for(args.out, args.series)
            if path.exists() and not args.force:
                raise FdeMemoryError(f"快照已存在：{path}（要覆盖请加 --force）")
            data = empty_snapshot(args.series)
            save_snapshot(path, data)
            print(f"已创建：{path}")
            return 0

        if args.cmd == "add-term":
            data = load_snapshot(args.file)
            add_term(data, args.term, args.meaning)
            save_snapshot(args.file, data)
            print(f"已追加术语：{args.term.strip()}")
            return 0
        if args.cmd == "add-stakeholder":
            data = load_snapshot(args.file)
            add_stakeholder(data, args.name, args.role)
            save_snapshot(args.file, data)
            print(f"已追加干系人：{args.name.strip()}")
            return 0
        if args.cmd == "add-redline":
            data = load_snapshot(args.file)
            add_redline(data, args.text)
            save_snapshot(args.file, data)
            print(f"已追加合规红线：{args.text.strip()}")
            return 0
        if args.cmd == "add-quirk":
            data = load_snapshot(args.file)
            add_quirk(data, args.text)
            save_snapshot(args.file, data)
            print(f"已追加数据 quirk：{args.text.strip()}")
            return 0
        if args.cmd == "add-history":
            data = load_snapshot(args.file)
            add_history(data, args.summary, args.date)
            save_snapshot(args.file, data)
            print(f"已追加阶段历史：{args.summary.strip()}")
            return 0
        if args.cmd == "export":
            if args.md and args.as_json:
                raise FdeMemoryError("--md 与 --json 只能选一个")
            data = load_snapshot(args.file)
            if args.as_json:
                print(export_json(data))
            elif args.md:
                print(export_markdown(data))
            else:
                print(export_text(data))
            return 0
        if args.cmd == "check":
            custom_rules = load_redact_rules(args.rules) if args.rules else []
            builtin_rules = load_builtin_rules(args.builtin)
            extra_rules = custom_rules + builtin_rules
            path = Path(args.file)
            try:
                data = load_snapshot(path)
            except FdeMemoryError as exc:
                report = {"ok": False, "strict": bool(args.strict), "path": str(path),
                          "errors": [str(exc)], "warnings": []}
                if args.summary:
                    summary = {"schema": SUMMARY_SCHEMA, "redacted_count": 0, "rules_hit": {}}
                    if args.as_json:
                        print(json.dumps({**report, "summary": summary}, ensure_ascii=False, indent=2))
                    else:
                        _print_report(report, False)
                        print("脱敏摘要：" + json.dumps(summary, ensure_ascii=False))
                    return 1
                _print_report(report, args.as_json)
                return 1
            report = check_snapshot(data, path=path, strict=args.strict)
            report["path"] = str(path)
            if builtin_rules:
                for leak in _find_rule_leaks(data, builtin_rules):
                    msg = f"{leak['path']} {'含' if args.strict else '疑似含'}{leak['kind']}"
                    if args.strict:
                        report["errors"].append(f"{msg}：{leak['sample']}")
                    else:
                        report["warnings"].append(msg)
                report["ok"] = not report["errors"] and (not args.strict or not report["warnings"])
            if args.summary:
                summary = redact_summary(data, extra_rules)
                report = _scrub_report(report, data, extra_rules)
                if args.as_json:
                    print(json.dumps({**report, "summary": summary}, ensure_ascii=False, indent=2))
                else:
                    _print_report(report, False)
                    print("脱敏摘要：" + json.dumps(summary, ensure_ascii=False))
                return 0 if report["ok"] else 1
            _print_report(report, args.as_json)
            return 0 if report["ok"] else 1
        if args.cmd == "from-discovery":
            if args.merge:
                raw = args.discovery
                raw_path = Path(raw)
                if raw_path.is_file():
                    src = raw_path
                elif raw.endswith(".md") or "/" in raw or "\\" in raw:
                    src = raw_path
                else:
                    base_dir = Path(args.hive_dir) if args.hive_dir else Path(".")
                    candidates = [
                        base_dir / "discovery" / f"{raw}.md",
                        base_dir / f"{raw}.md",
                    ]
                    src = next((c for c in candidates if c.is_file()), candidates[0])
                if not src.is_file():
                    raise FdeMemoryError(f"Discovery 文档不存在：{src}")
                if args.into and args.out:
                    raise FdeMemoryError("--into 与 --out 只能选一个")
                doc_text = src.read_text(encoding="utf-8")
                parsed = parse_discovery_doc(doc_text)
                if not parsed["fields"]:
                    raise FdeMemoryError(f"Discovery 文档缺少字段：{src}")
                now = _now_iso()
                draft = draft_from_discovery(doc_text, doc_path=src, now=now)
                if args.into:
                    out = Path(args.into)
                elif args.out:
                    out = Path(args.out)
                else:
                    out = src.with_name(f"{draft['series']}{SUFFIX}")
                if out.exists():
                    base = load_snapshot(out)
                else:
                    base = empty_snapshot(draft["series"], now=now)
                explicit_strategy = args.strategy is not None
                strategy = args.strategy or "keep-existing"
                merged, summary = merge_snapshot_with_strategy(base, draft, strategy, now=now)
                added = summary["added"]
                skipped = summary["skipped"]
                overwritten = summary["overwritten"]
                conflicts = summary["conflicts"]
                report = {
                    "path": str(out),
                    "added": added,
                    "skipped": skipped,
                    "dry_run": bool(args.dry_run),
                }
                if explicit_strategy:
                    # 旧 --merge（未显式传 --strategy）保持原有 4 字段，兼容 T-1436 断言；
                    # 显式传策略时附带策略与冲突/覆盖信息。
                    report.update({
                        "strategy": strategy,
                        "overwritten": overwritten,
                        "conflicts": conflicts,
                    })
                no_write = bool(args.dry_run) or strategy == "report-only"
                if no_write:
                    if args.as_json:
                        print(json.dumps(report, ensure_ascii=False, indent=2))
                    elif explicit_strategy or strategy == "report-only":
                        total = sum(added.values())
                        tag = "report-only" if strategy == "report-only" else "dry-run"
                        print(
                            f"[{tag}] {out}（策略 {strategy}：新增 {total} 条，"
                            f"覆盖 {overwritten} 条，跳过 {skipped} 条，冲突 {len(conflicts)} 条）"
                        )
                        for field in DIFF_FIELDS:
                            print(f"  - {field}: +{added[field]}")
                        if conflicts:
                            print("冲突：")
                            for item in conflicts:
                                print(f"  - {item['field']}: {item['key']}")
                    else:
                        print(export_json(merged))
                        print(f"# dry-run：未写入 {out}", file=sys.stderr)
                    return 0
                save_snapshot(out, merged)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                elif explicit_strategy:
                    total = sum(added.values())
                    print(
                        f"已合并：{out}（策略 {strategy}：新增 {total} 条，"
                        f"覆盖 {overwritten} 条，跳过 {skipped} 条，冲突 {len(conflicts)} 条）"
                    )
                    for field in DIFF_FIELDS:
                        print(f"  - {field}: +{added[field]}")
                    if conflicts:
                        print("冲突：")
                        for item in conflicts:
                            print(f"  - {item['field']}: {item['key']}")
                else:
                    total = sum(added.values())
                    print(f"已合并：{out}（新增 {total} 条，跳过重复 {skipped} 条）")
                    for field in DIFF_FIELDS:
                        print(f"  - {field}: +{added[field]}")
                return 0

            src = Path(args.discovery)
            if not src.is_file():
                raise FdeMemoryError(f"Discovery 文档不存在：{src}")
            doc_text = src.read_text(encoding="utf-8")
            draft = draft_from_discovery(doc_text, doc_path=src)
            out = Path(args.out) if args.out else src.with_name(f"{draft['series']}{SUFFIX}")
            if args.dry_run:
                print(export_json(draft))
                print(f"# dry-run：未写入 {out}", file=sys.stderr)
                return 0
            if out.exists() and not args.force:
                raise FdeMemoryError(f"快照已存在：{out}（要覆盖请加 --force）")
            save_snapshot(out, draft)
            print(f"已生成草稿：{out}")
            return 0
        if args.cmd == "scan":
            report = scan_snapshot(args.file, rules_file=args.rules, builtin=args.builtin)
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            elif report["ok"]:
                print(f"[OK] 未发现敏感信息：{report['file']}（schema={report['schema']}）")
            else:
                print(f"[HIT] 发现 {report['count']} 处敏感信息：{report['file']}（schema={report['schema']}）")
                for hit in report["hits"]:
                    print(f"  - {hit['field']} [{hit['rule']}] {hit['snippet']}")
            return 0 if report["ok"] else 1
        if args.cmd == "report":
            report = build_report(args.file, fmt=args.format,
                                  redact_builtin=args.redact_builtin, out=args.out)
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            elif args.out:
                print(
                    f"已生成报告：{report['out']}（format={report['format']}，"
                    f"{report['bytes']} 字节，schema={report['schema']}）"
                )
            else:
                print(report["content"], end="" if report["content"].endswith("\n") else "\n")
            return 0
        if args.cmd == "diff":
            pa, pb = Path(args.a), Path(args.b)
            report = diff_snapshots(load_snapshot(pa), load_snapshot(pb))
            report["a"] = str(pa)
            report["b"] = str(pb)
            rendered = render_diff_html(report) if args.format == "html" else format_diff_markdown(report)
            if args.out and not args.as_json:
                out_path = _write_text_output(args.out, rendered)
                print(f"已生成差异报告：{out_path}（format={args.format}，{len(rendered.encode('utf-8'))} 字节）")
            if args.as_json:
                if args.out:
                    _write_text_output(args.out, rendered)
                print(json.dumps(report, ensure_ascii=False, indent=2))
            elif not args.out:
                print(rendered)
            return 0
        if args.cmd == "merge":
            report = merge_snapshot_files(
                args.base,
                args.theirs,
                args.out,
                prefer=args.prefer,
                force=bool(args.force),
                dry_run=bool(args.dry_run),
            )
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            elif report["action"] == "unchanged":
                print(f"未变更（内容一致）：{report['path']}")
            elif report["action"] == "dry_run":
                print(
                    f"[dry-run] 将合并写入：{report['path']}（追加 {sum(report['added'].values())} 条，"
                    f"冲突 {len(report['conflicts'])} 个，sha256={report['sha256']}）"
                )
            else:
                print(
                    f"已合并：{report['path']}（追加 {sum(report['added'].values())} 条，"
                    f"冲突 {len(report['conflicts'])} 个，sha256={report['sha256']}）"
                )
            return 0
        if args.cmd == "sign":
            report = sign_snapshot(args.file, args.key_file, sig_out=args.sig_out)
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            else:
                print(
                    f"已签名：{report['sig_path']}（file={report['file']}，sha256={report['sha256']}，"
                    f"mac={report['mac']}，at={report['at']}）"
                )
            return 0
        if args.cmd == "verify":
            report = verify_snapshot(args.file, sig=args.sig, key_file=args.key_file)
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            elif report["ok"]:
                extra = (
                    f"，mac_ok={report['mac_ok']}" if report["mac_checked"]
                    else "（未给 --key-file，未重算 mac）"
                )
                print(f"[OK] 签名校验通过：{args.file}{extra}")
            else:
                print(
                    f"[FAIL] 签名校验失败：{args.file}（sha_ok={report['sha_ok']}，"
                    f"mac_checked={report['mac_checked']}，mac_ok={report['mac_ok']}）"
                )
            return 0 if report["ok"] else 1
        if args.cmd == "query":
            path = Path(args.file) if args.file else _default_snapshot_path()
            data = load_snapshot(path)
            keywords = list(args.keyword)
            explicit_bounds = args.min_score is not None or args.limit is not None
            min_score = (_parse_query_int(args.min_score, "--min-score")
                         if args.min_score is not None else 1)
            limit = (_parse_query_int(args.limit, "--limit")
                     if args.limit is not None else None)
            advanced = len(keywords) > 1 or bool(args.any_mode) or args.field is not None
            if not advanced:
                # 既有单关键词输出保持兼容（T-1437 断言：query 为字符串 + matches + count）
                matches = query_snapshot(data, keywords[0])
                total = len(matches)
                if explicit_bounds:
                    scored = [
                        (match, _legacy_match_score(data, match, keywords[0]), order)
                        for order, match in enumerate(matches)
                    ]
                    scored = [(m, sc) for m, sc, _o in sorted(
                        scored, key=lambda row: (-row[1], row[2])) if sc >= min_score]
                    total = len(scored)
                    if limit is not None:
                        scored = scored[:limit]
                    matches = [m for m, _sc in scored]
                report = {
                    "schema": QUERY_SCHEMA,
                    "query": keywords[0].strip(),
                    "matches": matches,
                    "count": len(matches),
                }
                if explicit_bounds:
                    report["total"] = total
                    report["limit"] = limit
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                elif not matches:
                    print("无匹配")
                else:
                    for item in matches:
                        print(f"[{item['field']}#{item['index']}] {item['text']}")
                return 0
            hits = query_snapshot_adv(data, keywords, field=args.field,
                                      any_mode=bool(args.any_mode))
            hits = [hit for hit in hits if hit["score"] >= min_score]
            total = len(hits)
            if limit is not None:
                hits = hits[:limit]
            report = {
                "schema": QUERY_SCHEMA,
                "query": [kw.strip() for kw in keywords],
                "hits": hits,
            }
            if explicit_bounds:
                report["total"] = total
                report["limit"] = limit
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            elif not hits:
                print("无匹配")
            else:
                for item in hits:
                    print(f"[{item['field']}] {item['text']}（score={item['score']}）")
            return 0
        if args.cmd == "redact":
            custom_rules = load_redact_rules(args.rules) if args.rules else []
            builtin_rules = load_builtin_rules(args.builtin)
            extra_rules = custom_rules + builtin_rules
            src = Path(args.file)
            data = load_snapshot(src)
            out = Path(args.out) if args.out else default_redact_path(src)
            if out.resolve() == src.resolve():
                raise FdeMemoryError("redact 不覆盖原文件；请用 --out 指定副本路径")
            if out.exists() and not args.force:
                raise FdeMemoryError(f"脱敏副本已存在：{out}（要覆盖请加 --force）")
            leaks = find_leaks(data)
            summary = redact_summary(data, extra_rules) if (extra_rules or args.as_json) else None
            save_snapshot(out, redact_snapshot(data, extra_rules))
            if args.as_json:
                print(json.dumps(summary, ensure_ascii=False, indent=2))
                return 0
            if extra_rules:
                print(f"已输出脱敏副本：{out}（命中 {summary['redacted_count']} 处）")
            else:
                print(f"已输出脱敏副本：{out}（命中 {len(leaks)} 处）")
            for leak in leaks:
                print(f"  - {leak['path']}：{leak['kind']}")
            if extra_rules:
                for rule_name, count in summary["rules_hit"].items():
                    print(f"  - 规则 {rule_name}：{count}")
            return 0
        if args.cmd == "rules":
            if args.rules_cmd == "list":
                rules = builtin_redact_patterns()
                if args.as_json:
                    print(json.dumps({"schema": BUILTIN_RULES_SCHEMA, "rules": rules},
                                     ensure_ascii=False, indent=2))
                else:
                    for item in rules:
                        print(f"{item['name']}  —  {item['description']}")
                        print(f"  regex: {item['regex']}")
                return 0
            if args.rules_cmd == "export":
                report = rules_export(args.out, library_path=args.library)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                else:
                    print(
                        f"已导出规则库：{report['path']}（{report['count']} 条，"
                        f"schema={report['schema']}，sha256={report['sha256']}）"
                    )
                    print("  规则：" + ", ".join(report["names"]))
                return 0
            if args.rules_cmd == "import":
                report = rules_import(args.file, merge=bool(args.merge), rules_out=args.rules_out)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                else:
                    mode = "与内置合并" if report["merge"] else "仅导入规则"
                    print(
                        f"已导入规则库：{report['path']}（{mode}；新增 {report['imported']} 条，"
                        f"去重跳过 {report['skipped']} 条，共 {report['total']} 条）"
                    )
                    print("  规则：" + ", ".join(report["names"]))
                return 0
            if args.rules_cmd == "lint":
                report = rules_lint(args.file)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                else:
                    tag = "OK" if report["ok"] else "FAIL"
                    print(f"[{tag}] 规则库体检：{args.file}（errors {len(report['errors'])}，warnings {len(report['warnings'])}）")
                    for msg in report["errors"]:
                        print(f"  ERROR: {msg}")
                    for msg in report["warnings"]:
                        print(f"  WARN: {msg}")
                return 0 if report["ok"] else 1
            if args.rules_cmd == "test":
                report = rules_self_test(args.text, builtin=args.builtin, rules_file=args.rules)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                else:
                    print(f"规则试跑：文本长度 {report['text_length']}，共命中 {report['total_hits']} 处")
                    for row in report["rules"]:
                        extra = ("  命中片段：" + ", ".join(row["hits"])) if row["hits"] else ""
                        print(f"  {row['name']}  count={row['count']}{extra}")
                return 0
            return 2
        if args.cmd == "publish":
            try:
                report = publish_snapshot(
                    args.file,
                    args.to_dir,
                    dry_run=bool(args.dry_run),
                    force=bool(args.force),
                )
            except FdeMemoryError as exc:
                print(f"拒绝：{exc}", file=sys.stderr)
                return 1
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            elif report["action"] == "unchanged":
                print(f"未变更（内容一致）：{report['path']}")
            elif report["action"] == "dry_run":
                print(f"[dry-run] 将发布：{report['path']}（{report['bytes']} 字节）")
            else:
                print(f"已发布：{report['path']}（{report['bytes']} 字节，sha256={report['sha256']}）")
            return 0
        if args.cmd == "bundle":
            targets = list(args.targets)
            if targets and targets[0] == "verify":
                if len(targets) != 2:
                    raise FdeMemoryError("用法：bundle verify <zip> [--json]")
                report = bundle_verify(targets[1])
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                elif report["ok"]:
                    print(
                        f"[OK] 离线包校验通过：{report['zip']}（已校验 {report['checked']} 个文件，"
                        f"schema={report['schema']}）"
                    )
                else:
                    print(f"[FAIL] 离线包校验失败：{report['zip']}（{report['reason']}）")
                return 0 if report["ok"] else 1
            if len(targets) != 1:
                raise FdeMemoryError("用法：bundle <file> [--history-group G] [--rules FILE] [--out zip] [--json]")
            report = bundle_snapshot(
                targets[0],
                history_group=args.history_group,
                rules=args.rules,
                out=args.out,
                history_dir=args.history_dir,
            )
            if args.as_json:
                print(json.dumps(report, ensure_ascii=False, indent=2))
            else:
                print(
                    f"已生成离线包：{report['path']}（{report['bytes']} 字节，"
                    f"{len(report['files'])} 个文件，sha256={report['sha256']}）"
                )
            return 0
        if args.cmd == "history":
            if args.history_cmd == "save":
                report = history_save(args.file, history_dir=args.history_dir)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                else:
                    print(
                        f"已保存历史版本：{report['path']}"
                        f"（{report['bytes']} 字节，sha256={report['sha256']}，at={report['at']}）"
                    )
                return 0
            if args.history_cmd == "list":
                entries = history_list(args.series, history_dir=args.history_dir)
                if args.as_json:
                    print(json.dumps(entries, ensure_ascii=False, indent=2))
                elif not entries:
                    print("无历史版本")
                else:
                    for item in entries:
                        print(
                            f"{item['snap']}  {item['at']}  {item['bytes']}B"
                            f"  sha256={item['sha256']}  {item['path']}"
                        )
                return 0
            if args.history_cmd == "restore":
                report = history_restore(
                    args.series,
                    args.snap,
                    args.out,
                    apply=args.apply,
                    force=args.force,
                    history_dir=args.history_dir,
                )
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                elif report["action"] == "unchanged":
                    print(f"未变更：{report['out']}（内容一致）")
                elif report["action"] == "dry_run":
                    extra = "；目标已存在且内容不同，需 --force" if report["needs_force"] else (
                        "；目标已存在（内容不同，将覆盖）" if report["exists"] and not report["same"] else ""
                    )
                    print(f"[dry-run] 将恢复 {report['series']}@{report['snap']} → {report['out']}{extra}")
                else:
                    print(f"已恢复：{report['out']}（来自 {report['snap']}）")
                return 0
            if args.history_cmd == "prune":
                if args.apply and args.dry_run:
                    raise FdeMemoryError("--apply 与 --dry-run 只能选一个")
                report = history_prune(
                    args.series, args.keep, history_dir=args.history_dir, apply=bool(args.apply)
                )
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                elif report["apply"]:
                    print(
                        f"已清理历史版本：{report['series']}（保留最新 {report['kept_count']} 个，"
                        f"实际删除 {report['deleted_count']} 个，释放 {report['freed_bytes']} 字节）"
                    )
                    if report["kept"]:
                        print("  保留：" + ", ".join(report["kept"]))
                    if report["deleted"]:
                        print("  已删除：" + ", ".join(report["deleted"]))
                else:
                    print(
                        f"[dry-run] 将清理历史版本：{report['series']}（共 {report['total']} 个，"
                        f"保留最新 {report['kept_count']} 个，将删除 {len(report['deleted'])} 个；"
                        f"加 --apply 才实际删除）"
                    )
                    if report["kept"]:
                        print("  保留：" + ", ".join(report["kept"]))
                    if report["deleted"]:
                        print("  待删：" + ", ".join(report["deleted"]))
                return 0
            if args.history_cmd == "verify":
                report = history_verify(args.series, key_file=args.key_file,
                                        history_dir=args.history_dir)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                else:
                    tag = "OK" if report["ok"] else "FAIL"
                    failed = sum(1 for item in report["items"] if not item["ok"])
                    print(f"[{tag}] 历史验签：{report['series']}（共 {report['checked']} 个，失败 {failed} 个）")
                    for item in report["items"]:
                        status = "OK" if item["ok"] else "FAIL"
                        extra = f"：{item['reason']}" if item.get("reason") else ""
                        print(f"  - {item['ts']} {status}{extra}")
                return 0 if report["ok"] else 1
            if args.history_cmd == "diff":
                report = history_diff(args.series, args.ts1, args.ts2, history_dir=args.history_dir)
                if args.as_json:
                    print(json.dumps(report, ensure_ascii=False, indent=2))
                else:
                    print(format_diff_markdown(report))
                return 0
            return 2
        return 2
    except FdeMemoryError as exc:
        print(f"拒绝：{exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())