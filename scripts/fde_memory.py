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
"""

from __future__ import annotations

import argparse
import datetime as dt
import json
import os
import re
import sys
from pathlib import Path

SCHEMA = "fde.memory/v1"
SERIES_RE = re.compile(r"^[a-z0-9][a-z0-9-]{0,31}$")
DATE_RE = re.compile(r"^\d{4}-\d{2}-\d{2}$")
SUFFIX = ".memory.json"

# 隐私/内部信息线索（check 出 WARN；--strict 计入失败）
_PATH_HINT_RE = re.compile(r"(?:/Users/|/home/|/var/|/opt/|[A-Za-z]:\\)")
_PRIVATE_IP_RE = re.compile(r"\b(?:10\.\d{1,3}\.\d{1,3}\.\d{1,3}|192\.168\.\d{1,3}\.\d{1,3}|172\.(?:1[6-9]|2\d|3[01])\.\d{1,3}\.\d{1,3})\b")
_SECRET_HINT_RE = re.compile(r"(?i)(?:api[_-]?key|secret|password|passwd|token\s*[:=]|bearer\s+[A-Za-z0-9._-]{8,}|\bsk-[A-Za-z0-9]{8,})")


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
# 校验
# --------------------------------------------------------------------------- #
def _scan_privacy(text: str, where: str, warnings: list) -> None:
    if not isinstance(text, str):
        return
    if _PATH_HINT_RE.search(text):
        warnings.append(f"{where} 疑似含内部路径")
    if _PRIVATE_IP_RE.search(text):
        warnings.append(f"{where} 疑似含内网 IP")
    if _SECRET_HINT_RE.search(text):
        warnings.append(f"{where} 疑似含凭据/密钥")


def check_snapshot(data, path=None, strict: bool = False) -> dict:
    """schema / series / 类型 / 空项校验。返回 {"ok", "strict", "errors", "warnings"}。"""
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
            _scan_privacy(term, where + ".term", warnings)
            _scan_privacy(meaning, where + ".meaning", warnings)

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
            _scan_privacy(name, where + ".name", warnings)
            _scan_privacy(role, where + ".role", warnings)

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
            _scan_privacy(item, where, warnings)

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
            _scan_privacy(day, where + ".date", warnings)
            _scan_privacy(summary, where + ".summary", warnings)

    ok = not errors and (not strict or not warnings)
    return {"ok": ok, "strict": bool(strict), "errors": errors, "warnings": warnings}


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
    p_chk.add_argument("--json", action="store_true", dest="as_json")

    args = parser.parse_args(argv)

    try:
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
            path = Path(args.file)
            try:
                data = load_snapshot(path)
            except FdeMemoryError as exc:
                report = {"ok": False, "strict": bool(args.strict), "path": str(path),
                          "errors": [str(exc)], "warnings": []}
                _print_report(report, args.as_json)
                return 1
            report = check_snapshot(data, path=path, strict=args.strict)
            report["path"] = str(path)
            _print_report(report, args.as_json)
            return 0 if report["ok"] else 1
        return 2
    except FdeMemoryError as exc:
        print(f"拒绝：{exc}", file=sys.stderr)
        return 2


if __name__ == "__main__":
    sys.exit(main())