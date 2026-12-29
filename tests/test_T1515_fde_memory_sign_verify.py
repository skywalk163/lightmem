# -*- coding: utf-8 -*-
"""T-1515 验收：`fde_memory sign / verify`（fde.memory.sig/v1，HMAC-SHA256）。

覆盖：
  * sign 产出 `<file>.sig.json`：schema/file/sha256/algorithm/mac/at 字段齐全，
    sha256 = 快照字节 sha256，mac = HMAC-SHA256(key_bytes, sha256_ascii_bytes)；
  * 签→验 ok（不给 key：mac_checked=false、mac_ok=null；给 key：mac_checked=true、mac_ok=true）；
  * 改快照 → sha_ok=false、ok=false、exit 1；换 key → sha_ok=true、mac_ok=false、exit 1；
  * --sig-out / --sig 自定义签名路径；缺签名/坏签名/schema 不对 → 报错非零；
  * key 文件不存在 / 为空 / 路径穿越 / 是目录 → 拒绝；
  * 不改变既有 publish/check 行为（不强制签名）。
"""

from __future__ import annotations

import hashlib
import hmac
import json
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402


def _snapshot() -> dict:
    data = fm.empty_snapshot("fde-v02", now="2026-12-28T21:00:00+08:00")
    data["glossary"] = [{"term": "MOU", "meaning": "备忘录，客户内部立项依据"}]
    data["stakeholders"] = [{"name": "周明", "role": "内部研发负责人"}]
    data["compliance_redlines"] = ["客户敏感信息不得进入演示环境"]
    data["data_quirks"] = ["金额按分存储，展示需除以 100"]
    data["history"] = [{"date": "2026-12-28", "summary": "发现阶段访谈完成"}]
    return data


def _write_snapshot(tmp_path: Path, data=None) -> Path:
    p = tmp_path / "discovery" / "fde-v02.memory.json"
    fm.save_snapshot(p, data or _snapshot())
    return p


def _write_key(tmp_path: Path, content: bytes = b"demo-hmac-key-0001", name="signing.key") -> Path:
    p = tmp_path / name
    p.write_bytes(content)
    return p


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def _expected_mac(key: bytes, file: Path) -> str:
    sha_ascii = hashlib.sha256(file.read_bytes()).hexdigest().encode("ascii")
    return hmac.new(key, sha_ascii, hashlib.sha256).hexdigest()


def test_sign_produces_sig_file_and_verify_ok(tmp_path, capsys):
    snap = _write_snapshot(tmp_path)
    key = _write_key(tmp_path)
    key_bytes = key.read_bytes()

    rc, captured = _run(capsys, ["sign", str(snap), "--key-file", str(key), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    sig_path = Path(str(snap) + ".sig.json")
    assert report["sig_path"] == str(sig_path)
    assert sig_path.is_file()

    payload = json.loads(sig_path.read_text(encoding="utf-8"))
    assert set(payload) == {"schema", "file", "sha256", "algorithm", "mac", "at"}
    assert payload["schema"] == "fde.memory.sig/v1"
    assert payload["file"] == "fde-v02.memory.json"
    assert payload["algorithm"] == "HMAC-SHA256"
    assert payload["sha256"] == hashlib.sha256(snap.read_bytes()).hexdigest()
    assert payload["mac"] == _expected_mac(key_bytes, snap)
    assert len(payload["mac"]) == 64
    assert isinstance(payload["at"], str) and "T" in payload["at"]

    # 不给 key：只比 sha256，mac 不检查
    rc, captured = _run(capsys, ["verify", str(snap), "--json"])
    assert rc == 0
    assert json.loads(captured.out) == {
        "ok": True, "sha_ok": True, "mac_checked": False, "mac_ok": None,
    }
    rc, captured = _run(capsys, ["verify", str(snap)])
    assert rc == 0
    assert "[OK]" in captured.out and "签名校验通过" in captured.out

    # 给 key：重算 mac 并比对
    rc, captured = _run(capsys, ["verify", str(snap), "--key-file", str(key), "--json"])
    assert rc == 0
    assert json.loads(captured.out) == {
        "ok": True, "sha_ok": True, "mac_checked": True, "mac_ok": True,
    }
    rc, captured = _run(capsys, ["verify", str(snap), "--key-file", str(key)])
    assert rc == 0
    assert "[OK]" in captured.out and "mac_ok=True" in captured.out


def test_modified_snapshot_fails_sha(tmp_path, capsys):
    snap = _write_snapshot(tmp_path)
    key = _write_key(tmp_path)
    rc, _ = _run(capsys, ["sign", str(snap), "--key-file", str(key)])
    assert rc == 0

    # 改快照内容（加一个字节）→ sha256 对不上
    snap.write_bytes(snap.read_bytes() + b"\n")
    rc, captured = _run(capsys, ["verify", str(snap), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report == {"ok": False, "sha_ok": False, "mac_checked": False, "mac_ok": None}

    # 带 key 也失败（sha 与 mac 均对不上）
    rc, captured = _run(capsys, ["verify", str(snap), "--key-file", str(key), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report["ok"] is False
    assert report["sha_ok"] is False
    assert report["mac_checked"] is True and report["mac_ok"] is False

    rc, captured = _run(capsys, ["verify", str(snap), "--key-file", str(key)])
    assert rc == 1
    assert "[FAIL]" in captured.out


def test_wrong_key_fails_mac_only(tmp_path, capsys):
    snap = _write_snapshot(tmp_path)
    key = _write_key(tmp_path, b"demo-hmac-key-0001", name="key-a.bin")
    other = _write_key(tmp_path, b"demo-hmac-key-9999", name="key-b.bin")
    rc, _ = _run(capsys, ["sign", str(snap), "--key-file", str(key)])
    assert rc == 0

    # 原 key 验签通过
    rc, captured = _run(capsys, ["verify", str(snap), "--key-file", str(key), "--json"])
    assert rc == 0 and json.loads(captured.out)["mac_ok"] is True

    # 换 key → sha 仍一致，但 mac 对不上，ok=false exit 1
    rc, captured = _run(capsys, ["verify", str(snap), "--key-file", str(other), "--json"])
    assert rc == 1
    report = json.loads(captured.out)
    assert report == {"ok": False, "sha_ok": True, "mac_checked": True, "mac_ok": False}


def test_custom_sig_path(tmp_path, capsys):
    snap = _write_snapshot(tmp_path)
    key = _write_key(tmp_path)
    custom = tmp_path / "sigs" / "fde-v02.custom.sig.json"

    rc, captured = _run(capsys, ["sign", str(snap), "--key-file", str(key),
                                 "--sig-out", str(custom), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["sig_path"] == str(custom)
    assert custom.is_file()
    assert not Path(str(snap) + ".sig.json").exists()

    # 缺省位置无签名 → verify 报错非零
    rc, captured = _run(capsys, ["verify", str(snap)])
    assert rc != 0
    assert "签名文件不存在" in captured.err

    # 用 --sig 指向自定义签名 → 通过
    rc, captured = _run(capsys, ["verify", str(snap), "--sig", str(custom), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["ok"] is True


def test_key_file_guards(tmp_path, capsys):
    snap = _write_snapshot(tmp_path)

    # 不存在
    rc, captured = _run(capsys, ["sign", str(snap), "--key-file", str(tmp_path / "nope.key")])
    assert rc != 0
    assert "不存在" in captured.err
    assert not Path(str(snap) + ".sig.json").exists()

    # 空文件 / 只有空白
    empty_key = _write_key(tmp_path, b"", name="empty.key")
    rc, captured = _run(capsys, ["sign", str(snap), "--key-file", str(empty_key)])
    assert rc != 0
    assert "为空" in captured.err
    blank_key = _write_key(tmp_path, b"   \n\t", name="blank.key")
    rc, captured = _run(capsys, ["sign", str(snap), "--key-file", str(blank_key)])
    assert rc != 0
    assert "为空" in captured.err

    # 路径穿越：含 .. 的密钥路径拒绝
    outside = tmp_path / "secret.key"
    outside.write_bytes(b"outside-key")
    nested = tmp_path / "sub"
    nested.mkdir()
    traversal = str(nested / ".." / "secret.key")
    rc, captured = _run(capsys, ["sign", str(snap), "--key-file", traversal])
    assert rc != 0
    assert "路径穿越" in captured.err

    # key 路径是目录
    rc, captured = _run(capsys, ["sign", str(snap), "--key-file", str(tmp_path)])
    assert rc != 0
    assert "不是文件" in captured.err
    assert not Path(str(snap) + ".sig.json").exists()

    # verify 同样拒绝坏 key（不存在 / 为空 / 穿越）
    good_key = _write_key(tmp_path)
    rc, _ = _run(capsys, ["sign", str(snap), "--key-file", str(good_key)])
    assert rc == 0
    for bad_key in (str(tmp_path / "nope.key"), str(empty_key), traversal):
        rc, captured = _run(capsys, ["verify", str(snap), "--key-file", bad_key])
        assert rc != 0, bad_key
        assert "拒绝" in captured.err


def test_bad_sig_or_bad_snapshot_rejected(tmp_path, capsys):
    snap = _write_snapshot(tmp_path)
    key = _write_key(tmp_path)

    # 非法快照不签名（schema 不对）
    bad = _snapshot()
    bad["schema"] = "fde.memory/v0"
    bad_path = tmp_path / "discovery" / "bad.memory.json"
    bad_path.write_text(json.dumps(bad, ensure_ascii=False), encoding="utf-8")
    rc, captured = _run(capsys, ["sign", str(bad_path), "--key-file", str(key)])
    assert rc != 0
    assert not Path(str(bad_path) + ".sig.json").exists()

    # 快照不存在
    rc, captured = _run(capsys, ["sign", str(tmp_path / "missing.memory.json"),
                                 "--key-file", str(key)])
    assert rc != 0
    rc, captured = _run(capsys, ["verify", str(tmp_path / "missing.memory.json")])
    assert rc != 0

    # 签名文件坏 JSON / schema 不对 / algorithm 不对
    sig_path = Path(str(snap) + ".sig.json")
    sig_path.write_text("{not json", encoding="utf-8")
    rc, captured = _run(capsys, ["verify", str(snap)])
    assert rc != 0
    assert "不是合法 JSON" in captured.err

    sig_path.write_text(json.dumps({"schema": "fde.memory.sig/v0"}), encoding="utf-8")
    rc, captured = _run(capsys, ["verify", str(snap)])
    assert rc != 0
    assert "schema" in captured.err

    payload = {
        "schema": "fde.memory.sig/v1", "file": snap.name,
        "sha256": hashlib.sha256(snap.read_bytes()).hexdigest(),
        "algorithm": "SHA1", "mac": "00" * 32, "at": "2026-12-30T00:00:00+00:00",
    }
    sig_path.write_text(json.dumps(payload), encoding="utf-8")
    rc, captured = _run(capsys, ["verify", str(snap)])
    assert rc != 0
    assert "algorithm" in captured.err


def test_existing_check_and_publish_unchanged(tmp_path, capsys):
    snap = _write_snapshot(tmp_path)
    # 没有签名文件，check --strict 照样通过（不强制签名）
    rc, captured = _run(capsys, ["check", str(snap), "--strict", "--json"])
    assert rc == 0
    assert json.loads(captured.out)["ok"] is True

    # publish 行为不变：无需签名即可发布
    view = tmp_path / "view"
    view.mkdir()
    rc, captured = _run(capsys, ["publish", str(snap), "--to", str(view), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["action"] == "written"
    assert (view / "fde-v02.memory.json").read_bytes() == snap.read_bytes().replace(b"\r\n", b"\n")


def test_python_api_sign_verify_roundtrip(tmp_path):
    snap = _write_snapshot(tmp_path)
    key = _write_key(tmp_path, b"api-key-bytes")
    report = fm.sign_snapshot(snap, key, now="2026-12-30T08:00:00+08:00")
    assert report["at"] == "2026-12-30T08:00:00+08:00"
    assert report["mac"] == _expected_mac(b"api-key-bytes", snap)
    assert fm.verify_snapshot(snap) == {
        "ok": True, "sha_ok": True, "mac_checked": False, "mac_ok": None,
    }
    assert fm.verify_snapshot(snap, key_file=key) == {
        "ok": True, "sha_ok": True, "mac_checked": True, "mac_ok": True,
    }
    with pytest.raises(fm.FdeMemoryError):
        fm.verify_snapshot(snap, key_file=tmp_path / "missing.key")