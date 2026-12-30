# -*- coding: utf-8 -*-
"""T-1516 验收：`fde_memory rules export/import/test` 规则库导入导出与试跑。

覆盖：
  * export：内置 + 自定义（HIVE_FDE_REDACT_RULES / --library）导出为 `fde.redact.rules/v1`
    （每条含 name/description/regex，regex 可编译），--json 报告 path/count/names/sha256；
  * import：默认只写导入规则库（缺省路径 HIVE_FDE_REDACT_RULES 或 ~/.hive/fde_redact_rules.json，
    --rules-out 可覆盖）；--merge 与内置合并；同名校验去重；坏 regex / 坏结构 exit 2 且不写库；
  * rules test：返回每条规则命中数，命中片段脱敏「前 2 后 2」（<=4 全掩码），输出不含原文敏感串；
    --builtin 子集 / 缺省全部内置 / --rules 自定义文件（新库格式与旧 redact-rules 格式均可）；
  * export → import → test 全链路可通。
"""

from __future__ import annotations

import json
import re
import sys
from pathlib import Path

import pytest

ROOT = Path(__file__).resolve().parents[1]
sys.path.insert(0, str(ROOT / "scripts"))

import fde_memory as fm  # noqa: E402

PHONE = "13900001111"
EMAIL = "fan.li@example.test"
EMP = "EMP-1234"


def _run(capsys, argv) -> tuple:
    capsys.readouterr()
    rc = fm.main(argv)
    out = capsys.readouterr()
    return rc, out


def _write_rules_file(path: Path, rules, schema="fde.redact.rules/v1") -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(
        json.dumps({"schema": schema, "rules": rules}, ensure_ascii=False, indent=2),
        encoding="utf-8",
    )
    return path


def test_rules_library_default_path_and_env(tmp_path, monkeypatch):
    monkeypatch.delenv(fm.RULES_LIBRARY_ENV, raising=False)
    default = fm.default_rules_library_path()
    assert default.name == "fde_redact_rules.json"
    assert default.parent.name == ".hive"

    custom = tmp_path / "custom" / "rules.json"
    monkeypatch.setenv(fm.RULES_LIBRARY_ENV, str(custom))
    assert fm.default_rules_library_path() == custom


def test_export_builtin_only_and_with_custom(tmp_path, monkeypatch, capsys):
    lib = tmp_path / "lib" / "fde_redact_rules.json"
    monkeypatch.setenv(fm.RULES_LIBRARY_ENV, str(lib))
    out = tmp_path / "out" / "rules.export.json"

    # 无自定义规则库：只导出内置 6 条
    rc, captured = _run(capsys, ["rules", "export", "--out", str(out), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["path"] == str(out)
    assert report["schema"] == "fde.redact.rules/v1"
    assert report["count"] == 6
    assert set(report["names"]) == {"phone_cn", "email", "id_card_cn", "bank_card", "private_ip", "url_token"}
    payload = json.loads(out.read_text(encoding="utf-8"))
    assert payload["schema"] == "fde.redact.rules/v1"
    assert len(payload["rules"]) == 6
    for item in payload["rules"]:
        assert set(item) == {"name", "description", "regex"}
        assert item["name"] and item["description"] and item["regex"]
        re.compile(item["regex"])

    # 有自定义规则库：导出内置 + 自定义（同名手机号规则被内置去重跳过）
    _write_rules_file(
        lib,
        [
            {"name": "phone_cn", "description": "重复内置名", "regex": r"1[3-9]\d{9}"},
            {"name": "员工号", "description": "内部员工编号", "regex": r"EMP-\d{4}"},
        ],
    )
    out2 = tmp_path / "out2" / "rules.export.json"
    rc, captured = _run(capsys, ["rules", "export", "--out", str(out2), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["count"] == 7
    assert report["names"][-1] == "员工号"
    assert report["names"].count("phone_cn") == 1
    payload = json.loads(out2.read_text(encoding="utf-8"))
    emp = [r for r in payload["rules"] if r["name"] == "员工号"][0]
    assert emp == {"name": "员工号", "description": "内部员工编号", "regex": r"EMP-\d{4}"}

    # 文本模式
    out3 = tmp_path / "out3" / "rules.export.json"
    rc, captured = _run(capsys, ["rules", "export", "--out", str(out3)])
    assert rc == 0
    assert "已导出规则库" in captured.out and "员工号" in captured.out

    # 自定义规则库损坏 → 导出如实报错
    lib.write_text("{broken", encoding="utf-8")
    rc, captured = _run(capsys, ["rules", "export", "--out", str(tmp_path / "o4.json")])
    assert rc != 0
    assert "拒绝" in captured.err


def test_import_default_writes_only_imported(tmp_path, monkeypatch, capsys):
    src = _write_rules_file(
        tmp_path / "in" / "rules.json",
        [
            {"name": "员工号", "description": "内部员工编号", "regex": r"EMP-\d{4}"},
            {"name": "合同号", "description": "合同编号", "regex": r"CT-\d{8}"},
        ],
    )
    target = tmp_path / "lib" / "fde_redact_rules.json"
    monkeypatch.setenv(fm.RULES_LIBRARY_ENV, str(target))

    rc, captured = _run(capsys, ["rules", "import", str(src), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["path"] == str(target)
    assert report["merge"] is False
    assert report["imported"] == 2 and report["skipped"] == 0 and report["total"] == 2
    assert report["names"] == ["员工号", "合同号"]
    payload = json.loads(target.read_text(encoding="utf-8"))
    assert payload["schema"] == "fde.redact.rules/v1"
    assert [r["name"] for r in payload["rules"]] == ["员工号", "合同号"]

    # 默认只写导入规则：再导入一份只含一条的文件 → 覆盖目标库（不与上次合并）
    src2 = _write_rules_file(
        tmp_path / "in" / "rules2.json",
        [{"name": "工号", "description": "工号", "regex": r"E-\d{3}"}],
    )
    rc, captured = _run(capsys, ["rules", "import", str(src2), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["total"] == 1 and report["names"] == ["工号"]
    assert [r["name"] for r in json.loads(target.read_text(encoding="utf-8"))["rules"]] == ["工号"]

    # --rules-out 显式指定规则库写入路径
    other = tmp_path / "other-lib.json"
    rc, captured = _run(capsys, ["rules", "import", str(src), "--rules-out", str(other), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["path"] == str(other)
    assert [r["name"] for r in json.loads(other.read_text(encoding="utf-8"))["rules"]] == ["员工号", "合同号"]

    # 文本模式
    rc, captured = _run(capsys, ["rules", "import", str(src), "--rules-out", str(other)])
    assert rc == 0
    assert "已导入规则库" in captured.out and "仅导入规则" in captured.out


def test_import_merge_with_builtin_and_dedupe(tmp_path, capsys):
    src = _write_rules_file(
        tmp_path / "in" / "mixed.json",
        [
            {"name": "phone_cn", "description": "与内置同名", "regex": r"1[3-9]\d{9}"},
            {"name": "员工号", "description": "内部员工编号", "regex": r"EMP-\d{4}"},
            {"name": "员工号", "description": "重复项", "regex": r"EMP-\d{5}"},
        ],
    )
    target = tmp_path / "lib-merge.json"
    rc, captured = _run(capsys, ["rules", "import", str(src), "--merge",
                                 "--rules-out", str(target), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["merge"] is True
    assert report["imported"] == 1          # 仅「员工号」新入库
    assert report["skipped"] == 2           # phone_cn 与内置同名 + 文件内重复「员工号」
    assert report["total"] == 7             # 6 内置 + 1 自定义
    assert report["names"][0] == "phone_cn"
    assert report["names"].count("phone_cn") == 1
    assert report["names"][-1] == "员工号"
    payload = json.loads(target.read_text(encoding="utf-8"))
    assert len(payload["rules"]) == 7
    phone = [r for r in payload["rules"] if r["name"] == "phone_cn"][0]
    assert phone == fm.builtin_redact_patterns()[0]  # 内置定义优先
    emp = [r for r in payload["rules"] if r["name"] == "员工号"][0]
    assert emp["regex"] == r"EMP-\d{4}"             # 文件内同名保留首个

    # 再次 --merge 导入另一份：目标库既有自定义规则保留
    src2 = _write_rules_file(
        tmp_path / "in" / "more.json",
        [{"name": "合同号", "description": "合同编号", "regex": r"CT-\d{8}"}],
    )
    rc, captured = _run(capsys, ["rules", "import", str(src2), "--merge",
                                 "--rules-out", str(target), "--json"])
    assert rc == 0
    report2 = json.loads(captured.out)
    assert report2["imported"] == 1 and report2["total"] == 8
    assert report2["names"][-2:] == ["员工号", "合同号"]


@pytest.mark.parametrize(
    "rules",
    [
        [{"name": "坏正则", "regex": "["}],
        [{"name": "", "regex": r"\d+"}],
        [{"name": "缺正则"}],
        [{"name": "空正则", "regex": ""}],
        [{"name": "描述不是串", "description": 123, "regex": r"\d+"}],
        "not-a-list",
    ],
)
def test_import_bad_rules_exit_2_and_no_write(tmp_path, monkeypatch, capsys, rules):
    src = tmp_path / "bad-rules.json"
    src.write_text(
        json.dumps({"schema": "fde.redact.rules/v1", "rules": rules}, ensure_ascii=False),
        encoding="utf-8",
    )
    target = tmp_path / "lib.json"
    monkeypatch.setenv(fm.RULES_LIBRARY_ENV, str(target))
    rc, captured = _run(capsys, ["rules", "import", str(src)])
    assert rc == 2
    assert "拒绝" in captured.err
    assert not target.exists()


def test_import_bad_structure_and_missing_file(tmp_path, capsys):
    target = tmp_path / "lib.json"

    rc, captured = _run(capsys, ["rules", "import", str(tmp_path / "nope.json"),
                                 "--rules-out", str(target)])
    assert rc == 2
    assert "不存在" in captured.err

    bad_json = tmp_path / "bad-json.json"
    bad_json.write_text("{not json", encoding="utf-8")
    rc, captured = _run(capsys, ["rules", "import", str(bad_json), "--rules-out", str(target)])
    assert rc == 2

    for payload in (
        [],
        {"schema": "fde.redact.rules/v0", "rules": []},
        {"schema": "fde.redact.rules/v1"},
        {"schema": "fde.redact.rules/v1", "rules": "nope"},
        {"schema": "fde.redact.rules/v1", "rules": ["not-a-dict"]},
    ):
        p = tmp_path / "bad-struct.json"
        p.write_text(json.dumps(payload, ensure_ascii=False), encoding="utf-8")
        rc, captured = _run(capsys, ["rules", "import", str(p), "--rules-out", str(target)])
        assert rc == 2, payload
        assert "拒绝" in captured.err
    assert not target.exists()


def test_mask_snippet_rules():
    assert fm.mask_snippet("13900001111") == "13*******11"
    assert fm.mask_snippet(EMP) == "EM****34"
    assert fm.mask_snippet("abcd") == "****"
    assert fm.mask_snippet("abcde") == "ab*de"
    assert fm.mask_snippet("ab") == "**"


def test_rules_test_builtin_subset_counts_and_masks(tmp_path, capsys):
    text = f"联系人电话 {PHONE}，邮箱 {EMAIL}，无关文本"
    rc, captured = _run(capsys, ["rules", "test", "--text", text,
                                 "--builtin", "phone_cn,email", "--json"])
    assert rc == 0
    stdout = captured.out
    # 不输出原文敏感串
    assert PHONE not in stdout and EMAIL not in stdout
    assert EMAIL.split("@")[0] not in stdout
    report = json.loads(stdout)
    assert report["text_length"] == len(text)
    assert report["total_hits"] == 2
    rows = {row["name"]: row for row in report["rules"]}
    assert list(rows) == ["phone_cn", "email"]
    assert rows["phone_cn"]["count"] == 1
    assert rows["phone_cn"]["hits"] == [fm.mask_snippet(PHONE)]
    assert rows["phone_cn"]["hits"] == ["13*******11"]
    assert rows["email"]["count"] == 1
    assert rows["email"]["hits"] == ["fa" + "*" * (len(EMAIL) - 4) + "st"]
    for row in report["rules"]:
        assert set(row) == {"name", "description", "count", "hits"}

    # 文本模式同样不泄原文
    rc, captured = _run(capsys, ["rules", "test", "--text", text, "--builtin", "phone_cn,email"])
    assert rc == 0
    out = captured.out
    assert PHONE not in out and EMAIL not in out
    assert "phone_cn  count=1" in out
    assert "13*******11" in out


def test_rules_test_default_all_builtin_and_zero_hits(tmp_path, capsys):
    rc, captured = _run(capsys, ["rules", "test", "--text", f"只有电话 {PHONE}", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert [row["name"] for row in report["rules"]] == [
        "phone_cn", "email", "id_card_cn", "bank_card", "private_ip", "url_token",
    ]
    rows = {row["name"]: row for row in report["rules"]}
    assert rows["phone_cn"]["count"] == 1
    assert all(rows[name]["count"] == 0 for name in ("email", "id_card_cn", "bank_card", "private_ip", "url_token"))
    assert rows["email"]["hits"] == []
    assert report["total_hits"] == 1

    rc, captured = _run(capsys, ["rules", "test", "--text", "完全普通的业务文本", "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["total_hits"] == 0
    assert all(row["count"] == 0 for row in report["rules"])


def test_rules_test_with_rules_file_new_and_legacy_schema(tmp_path, capsys):
    text = f"员工 {EMP} 电话 {PHONE}"
    new_lib = _write_rules_file(
        tmp_path / "rules-new.json",
        [{"name": "员工号", "description": "内部员工编号", "regex": r"EMP-\d{4}"}],
    )
    rc, captured = _run(capsys, ["rules", "test", "--text", text,
                                 "--rules", str(new_lib), "--json"])
    assert rc == 0
    stdout = captured.out
    assert EMP not in stdout and PHONE not in stdout
    report = json.loads(stdout)
    assert [row["name"] for row in report["rules"]] == ["员工号"]
    assert report["rules"][0]["count"] == 1
    assert report["rules"][0]["hits"] == ["EM****34"]

    # --builtin 子集 + --rules 叠加
    rc, captured = _run(capsys, ["rules", "test", "--text", text,
                                 "--builtin", "phone_cn", "--rules", str(new_lib), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert [row["name"] for row in report["rules"]] == ["phone_cn", "员工号"]
    assert report["total_hits"] == 2

    # 旧格式 fde.memory.redact-rules/v1（patterns）也能被试跑读取
    legacy = tmp_path / "legacy-rules.json"
    legacy.write_text(json.dumps({
        "schema": "fde.memory.redact-rules/v1",
        "patterns": [{"name": "员工号", "regex": r"EMP-\d{4}"}],
    }, ensure_ascii=False), encoding="utf-8")
    rc, captured = _run(capsys, ["rules", "test", "--text", text, "--rules", str(legacy), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["rules"][0]["name"] == "员工号" and report["rules"][0]["count"] == 1


def test_rules_test_bad_inputs(tmp_path, capsys):
    # 空文本
    rc, captured = _run(capsys, ["rules", "test", "--text", "", "--builtin", "phone_cn"])
    assert rc != 0
    assert "拒绝" in captured.err

    # 未知内置规则名
    rc, captured = _run(capsys, ["rules", "test", "--text", PHONE, "--builtin", "no_such_rule"])
    assert rc != 0
    assert "no_such_rule" in captured.err

    # 坏自定义规则文件（regex 不可编译 / 缺文件）
    bad = _write_rules_file(tmp_path / "bad.json", [{"name": "坏", "regex": "["}])
    rc, captured = _run(capsys, ["rules", "test", "--text", PHONE, "--rules", str(bad)])
    assert rc != 0
    rc, captured = _run(capsys, ["rules", "test", "--text", PHONE,
                                 "--rules", str(tmp_path / "missing.json")])
    assert rc != 0


def test_export_import_test_roundtrip(tmp_path, monkeypatch, capsys):
    lib = tmp_path / "lib" / "fde_redact_rules.json"
    monkeypatch.setenv(fm.RULES_LIBRARY_ENV, str(lib))
    _write_rules_file(
        lib,
        [{"name": "员工号", "description": "内部员工编号", "regex": r"EMP-\d{4}"}],
    )
    exported = tmp_path / "export" / "rules.json"

    # 导出（内置 6 + 自定义 1）
    rc, captured = _run(capsys, ["rules", "export", "--out", str(exported), "--json"])
    assert rc == 0
    assert json.loads(captured.out)["count"] == 7

    # 导入到新库（--merge：内置 + 导入；内置同名全部去重）
    fresh = tmp_path / "fresh" / "rules-lib.json"
    rc, captured = _run(capsys, ["rules", "import", str(exported), "--merge",
                                 "--rules-out", str(fresh), "--json"])
    assert rc == 0
    report = json.loads(captured.out)
    assert report["imported"] == 1 and report["skipped"] == 6 and report["total"] == 7
    assert report["names"] == fm.rules_export(tmp_path / "check.json")["names"]

    # 试跑：用导入后的规则库文件（自定义规则只有「员工号」会命中）
    text = f"请把 {EMP} 的资料发给 {EMAIL}，电话 {PHONE}"
    rc, captured = _run(capsys, ["rules", "test", "--text", text,
                                 "--rules", str(exported), "--json"])
    assert rc == 0
    stdout = captured.out
    for secret in (EMP, EMAIL, PHONE):
        assert secret not in stdout
    rows = {row["name"]: row for row in json.loads(stdout)["rules"]}
    assert rows["员工号"]["count"] == 1 and rows["员工号"]["hits"] == ["EM****34"]
    assert rows["phone_cn"]["count"] == 1
    assert rows["email"]["count"] == 1

    # 用新库（--merge 写入的库）同样可被 rules test --rules 读取
    rc, captured = _run(capsys, ["rules", "test", "--text", text, "--rules", str(fresh), "--json"])
    assert rc == 0
    rows2 = {row["name"]: row for row in json.loads(captured.out)["rules"]}
    assert rows2["员工号"]["count"] == 1 and rows2["phone_cn"]["count"] == 1


def test_rules_list_behavior_unchanged(capsys):
    rc, captured = _run(capsys, ["rules", "list", "--json"])
    assert rc == 0
    payload = json.loads(captured.out)
    assert payload["schema"] == "fde.memory.rules/v1"
    assert len(payload["rules"]) == 6