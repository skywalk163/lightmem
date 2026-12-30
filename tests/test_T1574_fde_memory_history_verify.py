# -*- coding: utf-8 -*-
"""T-1574 验收：`fde_memory history verify <组> [--key-file] [--json]`。

覆盖：
  * 全部历史快照已签名 → with key：ok=true、checked=N、每项 sha_ok/mac_checked/mac_ok=true，exit 0；
  * 篡改某版历史快照 → 该项 sha_ok=false、ok=false、reason 非空，exit 1；
  * 缺签名：给 key → 该项 ok=false、reason 含「缺少签名」exit 1；不给 key → 不强制（exit 0）；
  * 换 key → mac_ok=false、ok=false、exit 1；
  * 无历史组如实空态（ok=true、checked=0、items=[]、exit 0）；
  * 输出 schema `fde.memory.history.verify/v1` 与字段齐全。
"""

from __future__ import annotations

import json
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot(series: str = "fde-v02", summary: str = "发现阶段访谈完成") -> dict:
    data = fm.empty_snapshot(series, now="2026-12-30T09:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录"}]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储"]
    data["history"] = [{"date": "2026-12-29", "summary": summary}]
    return data


def _key(tmp_path: Path, content: bytes = b"demo-hmac-key-0001", name="hmac.key") -> Path:
    p = tmp_path / name
    p.write_bytes(content)
    return p


def _make_history(tmp_path: Path, count: int = 2, sign: bool = True, key: Path | None = None):
    hist = tmp_path / "hist"
    snap = tmp_path / "discovery" / "fde-v02.memory.json"
    fm.save_snapshot(snap, _snapshot())
    for i in range(count):
        fm.history_save(snap, history_dir=hist, now=f"2026-12-30T0{i}:00:00+00:00")
    entries = fm.history_list("fde-v02", history_dir=hist)
    if sign and key is not None:
        for entry in entries:
            fm.sign_snapshot(entry["path"], key)
    return hist, entries


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def test_history_verify_all_signed_ok(tmp_path, capsys):
    key = _key(tmp_path)
    hist, entries = _make_history(tmp_path, count=2, sign=True, key=key)
    rc, captured = _run(capsys, ["history", "verify", "fde-v02",
                                 "--history-dir", str(hist), "--key-file", str(key), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["schema"] == "fde.memory.history.verify/v1"
    assert report["series"] == "fde-v02"
    assert report["ok"] is True
    assert report["checked"] == 2
    assert [item["ts"] for item in report["items"]] == [e["snap"] for e in entries]
    for item in report["items"]:
        assert set(item) == {"ts", "ok", "sha_ok", "mac_checked", "mac_ok", "reason"}
        assert item["ok"] is True and item["sha_ok"] is True
        assert item["mac_checked"] is True and item["mac_ok"] is True
        assert item["reason"] == ""

    # 不给 key：mac 不检查，sha 仍校验通过
    rc, captured = _run(capsys, ["history", "verify", "fde-v02",
                                 "--history-dir", str(hist), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["ok"] is True
    assert all(i["mac_checked"] is False and i["mac_ok"] is None for i in report["items"])


def test_history_verify_tampered_and_wrong_key(tmp_path, capsys):
    key = _key(tmp_path)
    hist, entries = _make_history(tmp_path, count=2, sign=True, key=key)
    # 篡改第一版快照内容（签名不变）
    p = Path(entries[0]["path"])
    p.write_bytes(p.read_bytes() + b" ")
    rc, captured = _run(capsys, ["history", "verify", "fde-v02",
                                 "--history-dir", str(hist), "--key-file", str(key), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["ok"] is False
    bad = report["items"][0]
    assert bad["ok"] is False and bad["sha_ok"] is False
    assert bad["reason"]
    assert report["items"][1]["ok"] is True

    # 不给 key 也能发现 sha 不一致
    rc, captured = _run(capsys, ["history", "verify", "fde-v02", "--history-dir", str(hist), "--json"])
    assert rc == 1
    assert json.loads(captured.out)["ok"] is False

    # 换 key（未篡改的副本）
    hist2, entries2 = _make_history(tmp_path / "fresh", count=1, sign=True, key=key)
    other = _key(tmp_path, b"another-hmac-key-0002", name="other.key")
    rc, captured = _run(capsys, ["history", "verify", "fde-v02",
                                 "--history-dir", str(hist2), "--key-file", str(other), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    item = report["items"][0]
    assert item["sha_ok"] is True and item["mac_checked"] is True and item["mac_ok"] is False
    assert item["ok"] is False


def test_history_verify_missing_signature(tmp_path, capsys):
    key = _key(tmp_path)
    hist, _entries = _make_history(tmp_path, count=2, sign=False)
    # 只给第一版签名
    fm.sign_snapshot(fm.history_list("fde-v02", history_dir=hist)[0]["path"], key)
    rc, captured = _run(capsys, ["history", "verify", "fde-v02",
                                 "--history-dir", str(hist), "--key-file", str(key), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["checked"] == 2 and report["ok"] is False
    missing = [i for i in report["items"] if not i["ok"]]
    assert len(missing) == 1 and "缺少签名" in missing[0]["reason"]
    assert missing[0]["mac_checked"] is False and missing[0]["mac_ok"] is None

    # 不给 key 时缺签名不强制失败
    rc, captured = _run(capsys, ["history", "verify", "fde-v02", "--history-dir", str(hist), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["ok"] is True


def test_history_verify_empty_group_and_text_output(tmp_path, capsys):
    hist = tmp_path / "empty-hist"
    rc, captured = _run(capsys, ["history", "verify", "fde-v02",
                                 "--history-dir", str(hist), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report == {"schema": "fde.memory.history.verify/v1", "series": "fde-v02",
                      "ok": True, "checked": 0, "items": []}

    key = _key(tmp_path)
    hist2, _ = _make_history(tmp_path / "with-hist", count=1, sign=True, key=key)
    rc, captured = _run(capsys, ["history", "verify", "fde-v02",
                                 "--history-dir", str(hist2), "--key-file", str(key)])
    assert rc == 0
    assert "[OK]" in captured.out and "共 1 个" in captured.out