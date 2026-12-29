# -*- coding: utf-8 -*-
"""T-1409 验收：业务记忆快照隐私脱敏校验 + 演练样例。

口径与 hiveteam `scripts/public_projection.py` 对齐（禁止形状 / 内网地址 / 内部机器名 / 疑似密钥）：
  * `check --strict` 命中泄漏 → ERROR（非零退出，逐条列字段路径）；非 strict 仍只 WARN（T-1407 口径不变）；
  * `redact` 出脱敏副本（命中替换 `[已脱敏]`），默认不改原文件；
  * `examples/fde-memory/internal-light.memory.json` 必须过 `check --strict`；
  * T-1407 / T-1408 的既有判据不回归。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402

EXAMPLE = ROOT / "examples" / "fde-memory" / "internal-light.memory.json"


def _snapshot(series="fde-v02", **overrides) -> dict:
    data = fm.empty_snapshot(series, now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录，客户内部立项依据"}]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "发现阶段访谈完成"}]
    data.update(overrides)
    return data


def _write(tmp_path: Path, data: dict, name="fde-v02.memory.json") -> Path:
    p = tmp_path / "discovery" / name
    fm.save_snapshot(p, data)
    return p


LEAK_CASES = [
    # (改哪个字段, 泄漏文本, 期望类别, 期望字段路径)
    ("glossary_meaning", "在 /home/alice/dswork 下", "内部路径", "glossary[0].meaning"),
    ("glossary_term", "C:\\Users\\alice\\work", "内部路径", "glossary[0].term"),
    ("quirk", "服务在 192.168.1.5 上", "内网 IP", "data_quirks[0]"),
    ("quirk", "旧库 10.1.2.3 还在跑", "内网 IP", "data_quirks[0]"),
    ("quirk", "备库 172.16.9.8 只读", "内网 IP", "data_quirks[0]"),
    ("redline", "api_key=abc123", "凭据/密钥", "compliance_redlines[0]"),
    ("redline", "token: sk-abcdef123456", "凭据/密钥", "compliance_redlines[0]"),
    ("redline", "由 doubao-win 执行交接", "内部机器名", "compliance_redlines[0]"),
    ("history", "/root/backup 里留了底", "内部路径", "history[0].summary"),
]


def _apply_case(case):
    field, text, kind, path = case
    data = _snapshot()
    if field == "glossary_meaning":
        data["glossary"] = [{"term": "路径", "meaning": text}]
    elif field == "glossary_term":
        data["glossary"] = [{"term": text, "meaning": "含义"}]
    elif field == "quirk":
        data["data_quirks"] = [text]
    elif field == "redline":
        data["compliance_redlines"] = [text]
    elif field == "history":
        data["history"] = [{"date": "2026-12-28", "summary": text}]
    else:  # pragma: no cover
        raise AssertionError(field)
    return data, kind, path


@pytest.mark.parametrize("case", LEAK_CASES, ids=[c[2] + ":" + c[3] for c in LEAK_CASES])
def test_leak_shapes_fail_strict(tmp_path, capsys, case):
    data, kind, path = _apply_case(case)
    p = _write(tmp_path, data)
    capsys.readouterr()

    # --strict：ERROR + 非零 + 列字段路径
    rc = fm.main(["check", str(p), "--strict", "--json"])
    assert rc == 1
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is False
    joined = "\n".join(rep["errors"])
    assert path in joined
    assert kind in joined

    # 非 strict：仍只 WARN、退出 0（T-1407 口径不变）
    rc = fm.main(["check", str(p), "--json"])
    assert rc == 0
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is True
    assert any(path in w and kind in w for w in rep["warnings"])


def test_clean_snapshot_passes_strict(tmp_path, capsys):
    p = _write(tmp_path, _snapshot())
    capsys.readouterr()
    rc = fm.main(["check", str(p), "--strict", "--json"])
    assert rc == 0
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is True and rep["errors"] == [] and rep["warnings"] == []
    assert fm.find_leaks(fm.load_snapshot(p)) == []


def test_default_internal_names_align_hiveteam():
    assert fm.DEFAULT_INTERNAL_NAMES == (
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


def test_internal_names_env_override(monkeypatch, tmp_path, capsys):
    data = _snapshot(compliance_redlines=["由 doubao-win 执行交接"])
    p = _write(tmp_path, data)

    monkeypatch.delenv(fm.INTERNAL_NAMES_ENV, raising=False)
    assert any(l["kind"] == "内部机器名" for l in fm.find_leaks(data))

    monkeypatch.setenv(fm.INTERNAL_NAMES_ENV, "acme-node,build-box")
    assert fm.find_leaks(data) == []  # 覆盖后 doubao-win 不再算泄漏

    data2 = _snapshot(compliance_redlines=["由 acme-node 执行交接"])
    assert [l["kind"] for l in fm.find_leaks(data2)] == ["内部机器名"]

    p2 = _write(tmp_path, data2, name="fde-v2.memory.json")
    capsys.readouterr()
    assert fm.main(["check", str(p2), "--strict"]) == 1


def test_machine_name_needs_length_and_boundaries(monkeypatch):
    monkeypatch.setenv(fm.INTERNAL_NAMES_ENV, "ab,fb98-dsh")
    assert fm.find_leaks(_snapshot(compliance_redlines=["ab 是短名"])) == []
    # 边界：复合词里的子串不算（与 hiveteam 的 (?<![\w.-]) 口径一致）
    assert fm.find_leaks(_snapshot(compliance_redlines=["fb98-dshx 不是机器"])) == []
    assert [l["kind"] for l in fm.find_leaks(_snapshot(compliance_redlines=["fb98-dsh 是机器"]))] == [
        "内部机器名"
    ]


def test_hex64_key_field_is_secret(tmp_path, capsys):
    data = _snapshot()
    data["history"] = [
        {"date": "2026-12-28", "summary": "部署交接"},
        {"date": "2026-12-28", "summary": "令牌登记", "token": "a" * 64},
    ]
    p = _write(tmp_path, data)
    leaks = fm.find_leaks(data)
    assert any(l["path"] == "history[1].token" and l["kind"] == "凭据/密钥" for l in leaks)

    capsys.readouterr()
    assert fm.main(["check", str(p), "--strict", "--json"]) == 1
    rep = json.loads(capsys.readouterr().out)
    assert any("history[1].token" in e for e in rep["errors"])


def test_bare_hex64_not_treated_as_secret(tmp_path, capsys):
    """普通 64 位 hex（校验和）不在 key/secret 字段里 → 不算泄漏（对齐 hiveteam）。"""
    digest = "d41d8cd98f00b204e9800998ecf8427e" * 2
    data = _snapshot(data_quirks=[f"校验和 {digest}"])
    assert fm.find_leaks(data) == []
    p = _write(tmp_path, data)
    capsys.readouterr()
    assert fm.main(["check", str(p), "--strict"]) == 0


def test_text_leaks_and_redact_text():
    text = "路径 /home/a/x，库 192.168.0.9，机器 doubao-win"
    kinds = [k for k, _ in fm.text_leaks(text)]
    assert kinds == ["内部路径", "内网 IP", "内部机器名"]
    cleaned = fm.redact_text(text)
    assert fm.REDACTED in cleaned
    assert fm.text_leaks(cleaned) == []


def test_redact_writes_copy_and_keeps_original(tmp_path, capsys):
    data = _snapshot(
        glossary=[
            {"term": "部署路径", "meaning": "在 /home/alice/dswork 下"},
            {"term": "MOU", "meaning": "备忘录"},
        ],
        data_quirks=["服务在 192.168.1.5 上"],
        compliance_redlines=["由 doubao-win 执行交接"],
    )
    p = _write(tmp_path, data)
    before = p.read_text(encoding="utf-8")
    capsys.readouterr()

    rc = fm.main(["redact", str(p)])
    assert rc == 0
    out = p.with_name("fde-v02.redacted.json")
    assert out.is_file()
    assert p.read_text(encoding="utf-8") == before  # 原文件一字未改（无 --force 也不改）

    red = json.loads(out.read_text(encoding="utf-8"))
    assert fm.find_leaks(red) == []
    assert fm.REDACTED in red["glossary"][0]["meaning"]
    assert fm.REDACTED in red["data_quirks"][0]
    assert red["glossary"][1]["meaning"] == "备忘录"  # 干净内容原样保留
    # 结构仍合法，且不因脱敏变成空数组 → strict 通过
    assert fm.check_snapshot(red)["ok"] is True
    assert "命中 3 处" in capsys.readouterr().out


def test_redact_out_and_force(tmp_path, capsys):
    data = _snapshot(data_quirks=["服务在 192.168.1.5 上"])
    p = _write(tmp_path, data)
    capsys.readouterr()

    out = tmp_path / "share" / "fde-v02.memory.json"
    assert fm.main(["redact", str(p), "--out", str(out)]) == 0
    assert out.is_file()
    capsys.readouterr()

    # 副本已存在 → 拒绝非零，且不改已有副本
    snapshot_bytes = out.read_text(encoding="utf-8")
    assert fm.main(["redact", str(p), "--out", str(out)]) != 0
    assert out.read_text(encoding="utf-8") == snapshot_bytes
    capsys.readouterr()

    assert fm.main(["redact", str(p), "--out", str(out), "--force"]) == 0


def test_redact_refuses_in_place_and_missing_file(tmp_path, capsys):
    data = _snapshot(data_quirks=["服务在 192.168.1.5 上"])
    p = _write(tmp_path, data)
    before = p.read_text(encoding="utf-8")
    capsys.readouterr()

    assert fm.main(["redact", str(p), "--out", str(p)]) != 0
    assert p.read_text(encoding="utf-8") == before
    assert "拒绝" in capsys.readouterr().err

    assert fm.main(["redact", str(tmp_path / "nope.memory.json")]) != 0
    capsys.readouterr()


def test_example_sample_passes_strict(capsys):
    assert EXAMPLE.is_file(), EXAMPLE
    capsys.readouterr()
    rc = fm.main(["check", str(EXAMPLE), "--strict", "--json"])
    assert rc == 0
    rep = json.loads(capsys.readouterr().out)
    assert rep["ok"] is True and rep["errors"] == [] and rep["warnings"] == []

    data = json.loads(EXAMPLE.read_text(encoding="utf-8"))
    assert data["schema"] == "fde.memory/v1"
    assert data["series"] == "internal-light"
    assert fm.find_leaks(data) == []
    for key in ("glossary", "stakeholders", "compliance_redlines", "data_quirks", "history"):
        assert data[key], f"{key} 样例里不该是空数组"
    # 样例不得夹带内部机器名 / 路径字面
    dumped = json.dumps(data, ensure_ascii=False)
    for bad in ("/home/", "/Users/", "/root/", "192.168.", "doubao-win", "skywalk"):
        assert bad not in dumped

    readme = EXAMPLE.with_name("README.md")
    assert readme.is_file()
    readme_text = readme.read_text(encoding="utf-8")
    assert "hiveteam" in readme_text and "check --strict" in readme_text


def test_example_round_trips_through_export(capsys):
    capsys.readouterr()
    assert fm.main(["export", str(EXAMPLE), "--md"]) == 0
    out = capsys.readouterr().out
    assert "# 业务记忆：internal-light" in out
    assert "| MOU |" in out


def test_strict_still_catches_empty_arrays(tmp_path, capsys):
    """T-1407 的空数组口径不变：strict 下空数组仍失败。"""
    p = _write(tmp_path, fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00"))
    capsys.readouterr()
    assert fm.main(["check", str(p), "--strict"]) == 1
    capsys.readouterr()
    assert fm.main(["check", str(p)]) == 0