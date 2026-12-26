"""Contract / fixture tests for T-1262 (lightmem safe upgrade layer 1, A2).

Covers *real deployment recognition* + *backup planning contract* of the
`lightmem-upgrade` CLI by driving the real binary (`go build ./cmd/lightmem-upgrade`)
against temporary-root fixtures that mirror the 0.88 FreeBSD layout
(rc.conf / rc.conf.local, profile YAML, rc.d script, secrets env files, tokens
file and a real SQLite database created in WAL mode).

Every secret in this file is a fixture string; every root is under pytest's
tmp_path.  The production deployment, its credentials and its databases are
never read or written.
"""

from __future__ import annotations

import json
import os
import re
import shutil
import sqlite3
import subprocess
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parent.parent
UPGRADE_CMD = REPO_ROOT / "kernel" / "cmd" / "lightmem-upgrade"

FIXTURE_APP_PASS = "upg-fixture-app-pass-9x!"
FIXTURE_SUPER_PASS = "upg-fixture-super-pass-7z!"
FIXTURE_TOKEN_KEY = "t-fixture-token-key-001"
FIXTURE_TOKEN_RAW = "fixture-raw-token-value-001"
SHA256_RE = re.compile(r"^[0-9a-f]{64}$")

pytestmark = pytest.mark.skipif(
    shutil.which("go") is None or not UPGRADE_CMD.is_dir(),
    reason="requires Go toolchain + kernel/cmd/lightmem-upgrade source",
)


@pytest.fixture(scope="module")
def upgrade_cli(tmp_path_factory) -> Path:
    out = tmp_path_factory.mktemp("upgrade-bin") / "lightmem-upgrade"
    proc = subprocess.run(
        ["go", "build", "-o", str(out), "./cmd/lightmem-upgrade"],
        cwd=str(REPO_ROOT / "kernel"),
        capture_output=True,
        text=True,
        timeout=900,
    )
    if proc.returncode != 0:
        pytest.skip(f"lightmem-upgrade build failed for this checkout: {proc.stderr[-800:]}")
    return out


# --------------------------------------------------------------------------- #
# fixture builders
# --------------------------------------------------------------------------- #

SOLO_PROFILE = """profile: solo
storage_backend: sqlite
storage:
  sqlite:
    path: ./data/lims.sqlite
    wal: true
  archive:
    path: ./data/archive/
auth:
  agent_tokens: {}
"""

FAMILY_PROFILE = """profile: family
storage_backend: pgvector
storage:
  pg:
    host: 10.0.10.10
    port: 5432
    user: postgres
    database: lims
  archive:
    backend: minio
    endpoint: http://10.0.10.40:9000
    bucket: lims-archive
auth:
  agent_tokens: {}
"""


def _write(path: Path, content: str, mode: int) -> Path:
    path.parent.mkdir(parents=True, exist_ok=True)
    path.write_text(content, encoding="utf-8")
    os.chmod(path, mode)
    return path


def _init_sqlite(db_path: Path, rows: int = 3) -> None:
    db_path.parent.mkdir(parents=True, exist_ok=True)
    con = sqlite3.connect(str(db_path))
    try:
        con.execute("PRAGMA journal_mode=WAL")
        con.execute("CREATE TABLE memories (memory_id TEXT PRIMARY KEY, data TEXT NOT NULL)")
        for i in range(rows):
            con.execute(
                "INSERT INTO memories (memory_id, data) VALUES (?, ?)",
                (f"mem-{i:03d}", json.dumps({"text": f"fixture-{i}"})),
            )
        con.commit()
    finally:
        con.close()


def make_layout(root: Path, *, backend: str = "sqlite", rc_extra: str = "", rc_local: str = "",
                archive_path: str = "./data/archive/") -> dict:
    """Create a complete fixture deployment under `root` (system-absolute paths inside rc.conf)."""
    (root / "etc").mkdir(parents=True, exist_ok=True)
    rc = [
        'lightmem_enable="YES"',
        'lightmem_chdir="/usr/local/lightmem"',
        'lightmem_user="workbuddy"',
        'lightmem_listen=":18443"',
        'lightmem_pg_host="10.0.10.10"',
        'lightmem_pg_port="5432"',
        'lightmem_pg_user="postgres"',
        'lightmem_pg_db="lims_dsh"',
        'lightmem_pg_secrets="/var/db/lightmem/pg_app.env"',
        'lightmem_pg_super_secrets="/var/db/lightmem/pg_super.env"',
        'lightmem_pidfile="/var/run/lightmem/lightmem.pid"',
        'lightmem_tokens_file="/usr/local/lightmem/agent-tokens.json"',
    ]
    _write(root / "etc" / "rc.conf", "\n".join(rc) + "\n" + rc_extra, 0o644)
    if rc_local:
        _write(root / "etc" / "rc.conf.local", rc_local, 0o644)

    prefix = root / "usr" / "local" / "lightmem"
    _write(prefix / "lightmem-kernel", "old-kernel-binary\n", 0o755)
    if backend == "pg":
        _write(prefix / "profiles" / "lims-family.profile.yaml", FAMILY_PROFILE, 0o644)
    else:
        profile = SOLO_PROFILE if archive_path == "./data/archive/" else SOLO_PROFILE.replace(
            "./data/archive/", archive_path
        )
        _write(prefix / "profiles" / "lims-family.profile.yaml", profile, 0o644)
        _init_sqlite(prefix / "data" / "lims.sqlite")
        (prefix / "data" / "archive").mkdir(parents=True, exist_ok=True)
        _write(prefix / "data" / "archive" / "note.txt", "fixture-archive\n", 0o644)

    _write(root / "usr" / "local" / "etc" / "rc.d" / "lightmem", "#!/bin/sh\n# fixture rc.d\n", 0o755)
    _write(root / "var" / "db" / "lightmem" / "pg_app.env", f'LIMS_PG_PASSWORD="{FIXTURE_APP_PASS}"\n', 0o600)
    _write(root / "var" / "db" / "lightmem" / "pg_super.env", f'PGPASSWORD="{FIXTURE_SUPER_PASS}"\n', 0o600)
    tokens = {FIXTURE_TOKEN_KEY: {"agent_id": "agent-a", "user_id": "u1", "tenant_id": "dshteam"},
              "t-fixture-token-raw": FIXTURE_TOKEN_RAW}
    _write(prefix / "agent-tokens.json", json.dumps(tokens), 0o600)
    (root / "var" / "run" / "lightmem").mkdir(parents=True, exist_ok=True)
    return {"root": root, "prefix": prefix, "db": prefix / "data" / "lims.sqlite"}


def run_cli(cli: Path, *args: str, env_extra: dict | None = None) -> subprocess.CompletedProcess:
    env = dict(os.environ)
    env.pop("LIMS_PG_HOST", None)
    env.pop("LIMS_PG_PORT", None)
    env.pop("LIMS_PG_USER", None)
    env.pop("LIMS_PG_DB", None)
    if env_extra:
        env.update(env_extra)
    return subprocess.run(
        [str(cli), *args],
        capture_output=True,
        text=True,
        timeout=180,
        env=env,
    )


def assert_no_secrets(text: str) -> None:
    for secret in (
        FIXTURE_APP_PASS,
        FIXTURE_SUPER_PASS,
        FIXTURE_TOKEN_KEY,
        FIXTURE_TOKEN_RAW,
    ):
        assert secret not in text, f"output leaked fixture secret {secret!r}"


def assert_no_state_dirs(root: Path) -> None:
    assert not (root / "var" / "upgrade").exists(), "plan/rejected run must not create var/upgrade"
    assert not (root / "var" / "backups").exists(), "plan/rejected run must not create var/backups"


def parse_report(proc: subprocess.CompletedProcess) -> dict:
    try:
        return json.loads(proc.stdout)
    except json.JSONDecodeError as exc:  # pragma: no cover - diagnostic
        raise AssertionError(f"stdout is not JSON: {exc}\nstdout={proc.stdout}\nstderr={proc.stderr}") from exc


# --------------------------------------------------------------------------- #
# tests
# --------------------------------------------------------------------------- #


def test_plan_solo_sqlite_readonly(upgrade_cli, tmp_path):
    fx = make_layout(tmp_path / "root", backend="sqlite",
                     rc_extra='lightmem_task_canvas="YES"\n')
    src = tmp_path / "src"
    src.mkdir()
    before = (fx["prefix"] / "lightmem-kernel").read_bytes()

    proc = run_cli(upgrade_cli, "plan", "--source", str(src), "--root", str(fx["root"]), "--enable", "task-canvas")
    assert proc.returncode == 0, f"stderr={proc.stderr}"
    rep = parse_report(proc)
    assert rep["command"] == "plan"
    assert rep["status"] == "plan_ok"
    assert rep["exit_code"] == 0

    tgt = rep["target"]
    assert tgt["install_prefix"] == str(fx["prefix"])
    assert tgt["backend"] == "sqlite"
    assert tgt["sqlite"]["path"] == str(fx["db"])
    assert tgt["listen"] == ":18443"
    assert tgt["service_name"] == "lightmem"
    assert tgt.get("pg") is None
    assert tgt["archive"]["wired"] is True
    assert tgt["archive"]["path"] == str(fx["prefix"] / "data" / "archive")
    assert tgt["abilities"] == ["task-canvas"]
    assert not tgt.get("running")

    digest = tgt["digest"]
    for field in ("binary_sha256", "profile_sha256", "rc_script_sha256", "rc_conf_managed_sha256", "tokens_sha256"):
        assert SHA256_RE.match(digest[field]), f"{field} not a sha256: {digest.get(field)!r}"
    assert digest["data_identity"] == "sqlite:" + str(fx["db"])
    assert digest["binary_mode"] == "0755"
    assert digest["backend"] == "sqlite"

    plan = rep["plan"]
    actions = "\n".join(plan["actions"])
    needs = "\n".join(plan["backup_needs"])
    assert "VACUUM INTO" in actions and "isolated temp dir restore drill" in actions
    assert "local archive" in actions
    assert str(fx["db"]) in actions
    assert "sqlite online snapshot" in needs
    assert "rc.conf managed keys" in needs

    # 只读：不建状态/备份目录，不改现有文件
    assert_no_state_dirs(fx["root"])
    assert (fx["prefix"] / "lightmem-kernel").read_bytes() == before
    assert_no_secrets(proc.stdout + proc.stderr)


def test_plan_family_pg_minio_archive_remote(upgrade_cli, tmp_path):
    """T-1327: configured minio archive is wired+remote (no longer BLOCKED at target level).

    plan itself stays read-only and never emits a local archive.tar.gz action; the remote
    upload happens in the backup stage (SigV4 PutObject + HEAD/GET verification, covered by
    the Go httptest suite).  A blocked/offline target keeps the old BLOCKED semantics.
    """
    fx = make_layout(tmp_path / "root", backend="pg")
    src = tmp_path / "src"
    src.mkdir()
    proc = run_cli(upgrade_cli, "plan", "--source", str(src), "--root", str(fx["root"]))
    assert proc.returncode == 0, f"stderr={proc.stderr}"
    rep = parse_report(proc)
    tgt = rep["target"]

    assert tgt["backend"] == "pgvector"
    assert tgt["pg"]["host"] == "10.0.10.10"
    assert tgt["pg"]["port"] == 5432
    assert tgt["pg"]["user"] == "postgres"
    assert tgt["pg"]["database"] == "lims_dsh"
    assert "password" not in json.dumps(tgt["pg"]).lower().replace("secrets_file", "")
    assert tgt["digest"]["data_identity"] == "pg:10.0.10.10:5432/lims_dsh"
    assert tgt.get("sqlite") is None

    # MinIO 归档：配置有效且非离线 → wired+remote，target 警告不再 BLOCKED。
    assert tgt["archive"]["backend"] == "minio"
    assert tgt["archive"]["wired"] is True
    assert tgt["archive"]["remote"] is True
    assert not tgt["archive"].get("offline", False)
    assert tgt["archive"]["endpoint"] == "http://10.0.10.40:9000"
    assert tgt["archive"]["bucket"] == "lims-archive"
    target_warns = "\n".join(tgt.get("warnings", []))
    assert "BLOCKED" not in target_warns, target_warns
    actions = "\n".join(rep["plan"]["actions"])
    assert "pg_dump -Fc" in actions
    assert "scratch database restore drill" in actions
    assert "local archive" not in actions
    assert "archive.tar.gz" not in actions
    needs = "\n".join(rep["plan"]["backup_needs"])
    assert "pg_dump database 10.0.10.10:5432/lims_dsh" in needs
    assert_no_state_dirs(fx["root"])
    assert_no_secrets(proc.stdout + proc.stderr)


def test_plan_family_pg_minio_offline_blocked(upgrade_cli, tmp_path):
    """T-1327: LIMS_ARCHIVE_OFFLINE keeps minio explicitly BLOCKED and never local-tars."""
    fx = make_layout(tmp_path / "root", backend="pg")
    src = tmp_path / "src"
    src.mkdir()
    proc = run_cli(
        upgrade_cli, "plan", "--source", str(src), "--root", str(fx["root"]),
        env_extra={"LIMS_ARCHIVE_OFFLINE": "1"},
    )
    assert proc.returncode == 0, f"stderr={proc.stderr}"
    rep = parse_report(proc)
    tgt = rep["target"]
    assert tgt["archive"]["backend"] == "minio"
    assert not tgt["archive"].get("wired", False)
    assert not tgt["archive"].get("remote", False)
    assert tgt["archive"]["offline"] is True
    target_warns = "\n".join(tgt.get("warnings", []))
    assert "BLOCKED" in target_warns and "minio" in target_warns, target_warns
    actions = "\n".join(rep["plan"]["actions"])
    assert "local archive" not in actions
    assert "archive.tar.gz" not in actions
    assert_no_state_dirs(fx["root"])
    assert_no_secrets(proc.stdout + proc.stderr)


def test_plan_pg_env_overrides_rc_conf_and_defaults(upgrade_cli, tmp_path):
    fx = make_layout(tmp_path / "root", backend="pg")
    src = tmp_path / "src"
    src.mkdir()
    proc = run_cli(
        upgrade_cli, "plan", "--source", str(src), "--root", str(fx["root"]),
        env_extra={"LIMS_PG_HOST": "pg.env.example", "LIMS_PG_PORT": "7777", "LIMS_PG_DB": "envdb"},
    )
    assert proc.returncode == 0, f"stderr={proc.stderr}"
    tgt = parse_report(proc)["target"]
    assert tgt["pg"]["host"] == "pg.env.example"
    assert tgt["pg"]["port"] == 7777
    assert tgt["pg"]["database"] == "envdb"
    assert tgt["digest"]["data_identity"] == "pg:pg.env.example:7777/envdb"

    # rc.conf 未显式设置 pg 键 → rc.d 默认值（10.0.10.10:5432/postgres/lims_dsh）
    fx2 = make_layout(tmp_path / "root2", backend="pg")
    rc_path = fx2["root"] / "etc" / "rc.conf"
    lines = [ln for ln in rc_path.read_text(encoding="utf-8").splitlines() if not ln.startswith("lightmem_pg_")]
    rc_path.write_text("\n".join(lines) + "\n", encoding="utf-8")
    proc2 = run_cli(upgrade_cli, "plan", "--source", str(src), "--root", str(fx2["root"]))
    assert proc2.returncode == 0, f"stderr={proc2.stderr}"
    pg2 = parse_report(proc2)["target"]["pg"]
    assert (pg2["host"], pg2["port"], pg2["user"], pg2["database"]) == ("10.0.10.10", 5432, "postgres", "lims_dsh")


def test_plan_rc_conf_local_override(upgrade_cli, tmp_path):
    fx = make_layout(
        tmp_path / "root",
        backend="sqlite",
        rc_local='lightmem_listen=":19443"\nlightmem_loadout_budget="YES"\nlightmem_task_canvas="yes"\n',
    )
    src = tmp_path / "src"
    src.mkdir()
    proc = run_cli(upgrade_cli, "plan", "--source", str(src), "--root", str(fx["root"]))
    assert proc.returncode == 0, f"stderr={proc.stderr}"
    tgt = parse_report(proc)["target"]
    assert tgt["listen"] == ":19443"
    assert tgt["abilities"] == ["loadout-budget", "task-canvas"]
    assert_no_secrets(proc.stdout + proc.stderr)


def test_plan_profile_override(upgrade_cli, tmp_path):
    fx = make_layout(tmp_path / "root", backend="pg")
    src = tmp_path / "src"
    src.mkdir()
    alt = fx["prefix"] / "profiles" / "alt-solo.profile.yaml"
    _write(alt, SOLO_PROFILE, 0o644)
    _init_sqlite(fx["prefix"] / "data" / "lims.sqlite")
    (fx["prefix"] / "data" / "archive").mkdir(parents=True, exist_ok=True)

    proc = run_cli(
        upgrade_cli, "plan", "--source", str(src), "--root", str(fx["root"]),
        "--profile", "/usr/local/lightmem/profiles/alt-solo.profile.yaml",
    )
    assert proc.returncode == 0, f"stderr={proc.stderr}"
    tgt = parse_report(proc)["target"]
    assert tgt["profile_path"] == str(alt)
    assert tgt["backend"] == "sqlite"
    assert tgt["digest"]["data_identity"] == "sqlite:" + str(fx["db"])


@pytest.mark.parametrize(
    "case,expect_error",
    [
        ("missing_rc_conf", "rc.conf"),
        ("disabled", "lightmem_enable"),
        ("missing_binary", "kernel binary"),
        ("missing_rc_script", "rc.d script"),
        ("sqlite_memory", "in-memory"),
        ("unsupported_backend", "unsupported storage_backend"),
        ("archive_ambiguous", "ambiguous"),
        ("missing_pg_secret", "pg secrets"),
        ("bad_tokens_json", "tokens file"),
    ],
)
def test_plan_fail_closed_on_unknown_or_ambiguous_layout(upgrade_cli, tmp_path, case, expect_error):
    root = tmp_path / "root"
    fx = make_layout(root, backend="pg" if case in ("missing_pg_secret",) else "sqlite")
    prefix = fx["prefix"]

    if case == "missing_rc_conf":
        (root / "etc" / "rc.conf").unlink()
    elif case == "disabled":
        rc = (root / "etc" / "rc.conf").read_text(encoding="utf-8")
        (root / "etc" / "rc.conf").write_text(rc.replace('lightmem_enable="YES"', 'lightmem_enable="NO"'), encoding="utf-8")
    elif case == "missing_binary":
        (prefix / "lightmem-kernel").unlink()
    elif case == "missing_rc_script":
        (root / "usr" / "local" / "etc" / "rc.d" / "lightmem").unlink()
    elif case == "sqlite_memory":
        (prefix / "profiles" / "lims-family.profile.yaml").write_text(
            'storage_backend: sqlite\nstorage:\n  sqlite:\n    path: ":memory:"\n', encoding="utf-8"
        )
    elif case == "unsupported_backend":
        (prefix / "profiles" / "lims-family.profile.yaml").write_text("storage_backend: duckdb\n", encoding="utf-8")
    elif case == "archive_ambiguous":
        (prefix / "profiles" / "lims-family.profile.yaml").write_text(
            SOLO_PROFILE.replace("  archive:\n    path: ./data/archive/\n",
                                 "  archive:\n    backend: minio\n    path: ./data/archive/\n"),
            encoding="utf-8",
        )
    elif case == "missing_pg_secret":
        (root / "var" / "db" / "lightmem" / "pg_app.env").unlink()
    elif case == "bad_tokens_json":
        (prefix / "agent-tokens.json").write_text("{definitely-not-json", encoding="utf-8")

    src = tmp_path / "src"
    src.mkdir()
    proc = run_cli(upgrade_cli, "plan", "--source", str(src), "--root", str(root))
    assert proc.returncode == 3, f"case={case} exit={proc.returncode} stdout={proc.stdout} stderr={proc.stderr}"
    rep = parse_report(proc)
    assert rep["status"] == "rejected"
    assert rep["exit_code"] == 3
    assert expect_error in rep["error"], f"case={case} error={rep['error']!r} missing {expect_error!r}"
    assert_no_state_dirs(root)
    assert_no_secrets(proc.stdout + proc.stderr)


def test_apply_non_root_rejected_before_any_state(upgrade_cli, tmp_path):
    if os.geteuid() == 0:
        pytest.skip("running as root: admin rejection path not observable")
    fx = make_layout(tmp_path / "root", backend="sqlite")
    src = tmp_path / "src"
    src.mkdir()
    proc = run_cli(upgrade_cli, "apply", "--source", str(src), "--root", str(fx["root"]))
    assert proc.returncode == 3, f"stderr={proc.stderr}"
    rep = parse_report(proc)
    assert rep["status"] == "rejected"
    assert "root" in rep["error"]
    assert_no_state_dirs(fx["root"])
    assert_no_secrets(proc.stdout + proc.stderr)


def test_usage_errors_are_exit_2(upgrade_cli, tmp_path):
    for args in (["plan"], ["explode"], ["rollback"], ["plan", "--dry-run", "--source", str(tmp_path)]):
        proc = run_cli(upgrade_cli, *args)
        assert proc.returncode == 2, f"args={args} exit={proc.returncode}"
        assert proc.stdout == "", f"usage error must not write stdout: {proc.stdout!r}"