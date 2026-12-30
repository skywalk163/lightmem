# -*- coding: utf-8 -*-
"""T-1575 验收：`fde_memory bundle <file> [--history-group G] [--rules FILE] [--out zip]` + `bundle verify <zip>`。

覆盖：
  * 打包快照 + manifest.json（每文件 sha256/size），bundle verify 通过 exit 0；
  * 可选历史组（含 .sig.json）与规则库一并入包，all paths 出现在 manifest 与 zip 中；
  * 缺文件 / 篡改内容 / 多出未登记文件 → bundle verify ok=false exit 1（mismatched/missing/extra）；
  * 坏规则库 / 坏快照 / 坏 zip → 拒绝 exit 2；包内不含任何密钥文件。
"""

from __future__ import annotations

import json
import sys
import zipfile
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-30T09:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录"}]
    data["stakeholders"] = [{"name": "周明", "role": "研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储"]
    data["history"] = [{"date": "2026-12-29", "summary": "访谈完成"}]
    return data


def _write_snap(tmp_path: Path) -> Path:
    p = tmp_path / "discovery" / "fde-v02.memory.json"
    fm.save_snapshot(p, _snapshot())
    return p


def _rules_file(tmp_path: Path) -> Path:
    p = tmp_path / "rules.json"
    p.write_text(json.dumps({
        "schema": "fde.redact.rules/v1",
        "rules": [{"name": "emp_no", "description": "员工号", "regex": r"EMP-\\d{4}"}],
    }, ensure_ascii=False), encoding="utf-8")
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def _rewrite_zip(zip_path: Path, transform) -> Path:
    """读出 zip 全部条目 → transform(dict) → 写回新 zip。"""
    with zipfile.ZipFile(zip_path, "r") as zf:
        items = {name: zf.read(name) for name in zf.namelist()}
    items = transform(items)
    out = zip_path.with_name(zip_path.stem + ".tampered.zip")
    with zipfile.ZipFile(out, "w", zipfile.ZIP_DEFLATED) as zf:
        for name, data in items.items():
            zf.writestr(name, data)
    return out


def test_bundle_and_verify_basic(tmp_path, capsys):
    snap = _write_snap(tmp_path)
    out = tmp_path / "pkg" / "fde-v02.bundle.zip"
    rc, captured = _run(capsys, ["bundle", str(snap), "--out", str(out), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.bundle/v1"
    assert report["path"] == str(out) and out.is_file()
    paths = [row["path"] for row in report["files"]]
    assert paths == ["snapshot.json"]
    with zipfile.ZipFile(out) as zf:
        names = set(zf.namelist())
        assert names == {"snapshot.json", "manifest.json"}
        manifest = json.loads(zf.read("manifest.json"))
        assert manifest["schema"] == "fde.memory.bundle/v1"
        assert manifest["files"][0]["path"] == "snapshot.json"
        assert manifest["files"][0]["size"] == snap.stat().st_size
        assert len(manifest["files"][0]["sha256"]) == 64

    rc, captured = _run(capsys, ["bundle", "verify", str(out), "--json"])
    assert rc == 0
    verify = json.loads(captured.out)
    assert verify["schema"] == "fde.memory.bundle.verify/v1"
    assert verify["ok"] is True and verify["manifest_ok"] is True
    assert verify["checked"] == 1 and verify["missing"] == [] and verify["mismatched"] == []


def test_bundle_with_history_and_rules(tmp_path, capsys):
    snap = _write_snap(tmp_path)
    hist = tmp_path / "hist"
    key = tmp_path / "hist.key"
    key.write_bytes(b"demo-hmac-key-0001")
    for i in range(2):
        fm.history_save(snap, history_dir=hist, now=f"2026-12-30T0{i}:00:00+00:00")
    for entry in fm.history_list("fde-v02", history_dir=hist):
        fm.sign_snapshot(entry["path"], key)
    rules = _rules_file(tmp_path)
    out = tmp_path / "bundle" / "full.zip"
    rc, captured = _run(capsys, ["bundle", str(snap), "--history-group", "fde-v02",
                                 "--rules", str(rules), "--history-dir", str(hist),
                                 "--out", str(out), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    paths = {row["path"] for row in report["files"]}
    assert "snapshot.json" in paths and "rules.json" in paths
    assert any(p.startswith("history/") and p.endswith(".json") for p in paths)
    assert any(p.endswith(".sig.json") for p in paths)
    assert not any(p.endswith(".key") for p in paths)

    rc, captured = _run(capsys, ["bundle", "verify", str(out), "--json"])
    assert rc == 0
    verify = json.loads(captured.out)
    assert verify["ok"] is True and verify["checked"] == len(report["files"])


def test_bundle_verify_missing_tampered_extra_exit_1(tmp_path, capsys):
    snap = _write_snap(tmp_path)
    out = tmp_path / "pkg.zip"
    rc, captured = _run(capsys, ["bundle", str(snap), "--out", str(out)])
    assert rc == 0
    assert "已生成离线包" in captured.out

    tampered = _rewrite_zip(out, lambda items: {**items, "snapshot.json": items["snapshot.json"] + b" "})
    rc, captured = _run(capsys, ["bundle", "verify", str(tampered), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["ok"] is False and "snapshot.json" in report["mismatched"]

    missing = _rewrite_zip(out, lambda items: {k: v for k, v in items.items() if k != "snapshot.json"})
    rc, captured = _run(capsys, ["bundle", "verify", str(missing), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["ok"] is False and "snapshot.json" in report["missing"]

    extra = _rewrite_zip(out, lambda items: {**items, "extra.txt": b"hi"})
    rc, captured = _run(capsys, ["bundle", "verify", str(extra), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["ok"] is False and "extra.txt" in report["extra"]
    assert report["reason"]


def test_bundle_bad_inputs_exit_2(tmp_path, capsys):
    snap = _write_snap(tmp_path)
    bad_rules = tmp_path / "bad_rules.json"
    bad_rules.write_text(json.dumps({"schema": "fde.redact.rules/v1",
                                     "rules": [{"name": "x", "regex": "("}]}), encoding="utf-8")
    rc, captured = _run(capsys, ["bundle", str(snap), "--rules", str(bad_rules),
                                 "--out", str(tmp_path / "x.zip")])
    assert rc == 2 and "拒绝" in captured.err

    bad_snap = tmp_path / "bad.memory.json"
    bad_snap.write_text("{oops", encoding="utf-8")
    rc, _ = _run(capsys, ["bundle", str(bad_snap), "--out", str(tmp_path / "y.zip")])
    assert rc == 2

    not_zip = tmp_path / "not.zip"
    not_zip.write_bytes(b"not a zip")
    rc, _ = _run(capsys, ["bundle", "verify", str(not_zip)])
    assert rc == 2
    rc, _ = _run(capsys, ["bundle", "verify", str(tmp_path / "missing.zip")])
    assert rc == 2