"""Multi-instance / multi-active boundary verification for lightmem blue/green (T-1326).

Isolated black-box tests: builds the real lightmem-gateway + real
lightmem-kernel binaries (old/new build versions) from this tree, runs them on
temporary loopback ports with a temporary SQLite profile and a temporary work
directory.  Production is never touched.

What is covered (and what the code actually guarantees):

  1. Two gateway processes on the same host sharing the same state directory
     (shared state storage -> same-host flock in state.Store):
       - concurrent takeover -> exactly ONE succeeds; the loser gets an
         explicit 409 (E_BUSY / E_GENERATION_MISMATCH) and its data-plane
         entry stays 503 gateway_not_taken_over (never a second entry to the
         writable kernel, never a second writer);
       - the gateway that serves traffic writes to SQLite; only the kernel
         holding the writer lease is writable (single-writer sampling);
       - takeover of a non-writer slot (standby, read-only, no writer lease)
         is refused with 409 E_TAKEOVER_PRECHECK_FAILED (lease validation).

  2. Two gateways sharing the same state directory, concurrent switch:
       - exactly ONE succeeds; the loser gets an explicit 409
         (E_BUSY / E_GENERATION_MISMATCH) before it can touch any kernel;
       - single-writer invariant holds throughout (whoever promoted, only one
         kernel is writable+leased at any sampled moment);
       - after the winner rolls back to blue, the loser retries its switch to
         green and succeeds (state + data plane consistent again).

  3. No shared fencer (different state directories / separate lease files):
       - two active kernels with separate lease files can both be writable at
         the same time -> dual-writer is possible without a shared lease
         fencer -> cross-host multi-active is UNSAFE and explicitly NOT
         supported;
       - two gateways with separate state directories pointing at the same
         kernel pair can both takeover (no exactly-one guarantee) -> only a
         shared same-host state store serializes control mutations; this
         topology is unsupported.

  4. Anti-proof: force the takeover lease validation to pass
     (candidate_writable / candidate_background_enabled /
     candidate_holds_writer_lease forced OK) -> the negative guard
     "takeover of a non-writer standby slot must be refused" turns red.

  5. Documentation guard: docs/plans/lightmem-bluegreen-multi-active.md states
     what is supported / unsupported, that multi-active and cross-host load
     balancing are outside the second-layer promise, and what prerequisites a
     future multi-active design would need.

If the Go toolchain is unavailable the real-binary tests skip explicitly
(never a fake PASS).  The --upgrade-package lock behaviour (two processes on
one state root) is covered by Go tests in
kernel/cmd/lightmem-upgrade/internal/upgrade (multi_process_lock_test.go).
"""

from __future__ import annotations

import http.client
import json
import os
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import threading
import time
import uuid
from collections import Counter
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[1]
KERNEL_DIR = REPO_ROOT / "kernel"
DOC_PATH = REPO_ROOT / "docs" / "plans" / "lightmem-bluegreen-multi-active.md"

AGENT_TOKEN = "agent-probe-token-0123456789"
CONTROL_TOKEN = "control-token-0123456789"
TENANT = "tenant-a"
VIEWER = "u1"
SENTINEL_QUERY = "sentinel-memory"
WRITE_PREFIX = "t1326-multi-"
KERNEL_OLD_VERSION = "v1-old"
KERNEL_NEW_VERSION = "v2-new"

_CHILD_UNBLOCK = {
    signal.SIGTERM, signal.SIGUSR2, signal.SIGUSR1,
    signal.SIGINT, signal.SIGHUP, signal.SIGQUIT,
}


def _unblock_child_signals():
    signal.pthread_sigmask(signal.SIG_UNBLOCK, _CHILD_UNBLOCK)


def log(msg: str) -> None:
    print(f"[t1326 {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


def free_port() -> int:
    s = socket.socket(socket.AF_INET, socket.SOCK_STREAM)
    s.bind(("127.0.0.1", 0))
    port = s.getsockname()[1]
    s.close()
    return port


def find_go() -> str | None:
    env_path = os.environ.get("PATH", "")
    for cand in (
        shutil.which("go", path=env_path),
        shutil.which("go", path=os.path.expanduser("~/.local/bin") + ":" + env_path),
        os.path.expanduser("~/.local/bin/go"),
        os.path.expanduser("~/sdk/go1.25/bin/go"),
        "/usr/local/go/bin/go",
    ):
        if cand and os.path.exists(cand):
            return cand
    return None


def build_binary(go: str, cwd: Path, out: Path, pkg: str, ldflags: str = "") -> Path:
    cmd = [go, "build"]
    if ldflags:
        cmd += ["-ldflags", ldflags]
    cmd += ["-o", str(out), pkg]
    env = dict(os.environ)
    env["PATH"] = os.path.dirname(go) + os.pathsep + env.get("PATH", "")
    res = subprocess.run(cmd, cwd=cwd, env=env, capture_output=True, text=True, timeout=600)
    if res.returncode != 0:
        raise AssertionError(f"go build {pkg} failed:\n{res.stdout}\n{res.stderr}")
    return out


@pytest.fixture(scope="session")
def bins(tmp_path_factory):
    go = find_go()
    if not go:
        pytest.skip("go toolchain not found in PATH; real-binary multi-instance tests skipped")
    out = tmp_path_factory.mktemp("t1326-bins")
    return {
        "gateway": build_binary(go, KERNEL_DIR, out / "lightmem-gateway", "./cmd/lightmem-gateway"),
        "kernel_old": build_binary(
            go, KERNEL_DIR, out / "kernel-old", "./cmd/lightmem-kernel",
            "-X github.com/lightmem/kernel.BuildVersion=" + KERNEL_OLD_VERSION),
        "kernel_new": build_binary(
            go, KERNEL_DIR, out / "kernel-new", "./cmd/lightmem-kernel",
            "-X github.com/lightmem/kernel.BuildVersion=" + KERNEL_NEW_VERSION),
    }


# ---------------------------------------------------------------------------
# HTTP helpers
# ---------------------------------------------------------------------------

def http_call(port: int, method: str, path: str, body: bytes | None = None,
              headers: dict | None = None, timeout: float = 10.0):
    conn = http.client.HTTPConnection("127.0.0.1", port, timeout=timeout)
    try:
        conn.request(method, path, body=body, headers=headers or {})
        resp = conn.getresponse()
        data = resp.read()
        return resp.status, dict(resp.getheaders()), data
    finally:
        conn.close()


def control_call(port: int, method: str, path: str, body: dict | None = None,
                 op: str | None = None, gen: int | None = None, timeout: float = 30.0):
    headers = {}
    raw = None
    if body is not None:
        raw = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    headers["Authorization"] = f"Bearer {CONTROL_TOKEN}"
    if op is not None:
        headers["X-Lightmem-Operation-Id"] = op
    if gen is not None:
        headers["X-Lightmem-Generation"] = str(gen)
    st, _, data = http_call(port, method, path, raw, headers, timeout)
    try:
        payload = json.loads(data.decode()) if data else {}
    except Exception:
        payload = {"_raw": data.decode(errors="replace")}
    return st, payload


def gateway_request(port: int, method: str, path: str, body: dict | None = None,
                    token: str | None = AGENT_TOKEN, timeout: float = 12.0):
    headers = {}
    raw = None
    if body is not None:
        raw = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    return http_call(port, method, path, raw, headers, timeout)


def gateway_json(port: int, method: str, path: str, body: dict | None = None,
                 token: str | None = AGENT_TOKEN, timeout: float = 12.0):
    st, _, data = gateway_request(port, method, path, body, token, timeout)
    try:
        payload = json.loads(data.decode()) if data else {}
    except Exception:
        payload = {"_raw": data.decode(errors="replace")}
    return st, payload


def memory_body(fact: str, idem_key: str) -> dict:
    return {
        "memory_kind": "fact",
        "fact": fact,
        "tenant_id": TENANT,
        "user_id": "u1",
        "visibility": "tenant",
        "permission": {"owner": "u1"},
        "permission_level": "internal",
        "idempotency_key": idem_key,
    }


def kernel_health(port: int, timeout: float = 1.0) -> dict:
    st, _, data = http_call(port, "GET", "/healthz", timeout=timeout)
    if st != 200:
        raise RuntimeError(f"kernel healthz on {port}: HTTP {st}")
    return json.loads(data.decode())


def writer_state(port: int):
    """Returns (is_writer_or_None, health_or_None)."""
    try:
        h = kernel_health(port)
        return (h.get("write_mode") == "read_write" and h.get("writer_lease_held") is True), h
    except Exception:
        return None, None


def wait_kernel_health(port: int, version: str, cond, timeout: float = 20.0) -> dict:
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            payload = kernel_health(port)
            if payload.get("version") == version and cond(payload):
                return payload
            last = payload
        except Exception as exc:  # pragma: no cover - diagnostic only
            last = exc
        time.sleep(0.03)
    raise AssertionError(f"kernel on {port} not healthy: last={last}")


def terminate_proc(proc, timeout: float = 5.0) -> None:
    if proc is None or proc.poll() is not None:
        return
    try:
        proc.terminate()
    except Exception:
        pass
    try:
        proc.wait(timeout=timeout)
    except Exception:
        try:
            proc.kill()
            proc.wait(timeout=3)
        except Exception:
            pass


def solo_profile(root: Path) -> tuple[Path, Path]:
    raw = (REPO_ROOT / "profiles" / "lims-solo.profile.yaml").read_text(encoding="utf-8")
    db_path = root / "data" / "lims.sqlite"
    archive = root / "data" / "archive"
    (root / "data").mkdir(parents=True, exist_ok=True)
    archive.mkdir(parents=True, exist_ok=True)
    text = raw.replace("./data/lims.sqlite", str(db_path))
    text = text.replace("./data/archive/", str(archive) + os.sep)
    profile = root / "solo.profile.yaml"
    profile.write_text(text, encoding="utf-8")
    os.chmod(profile, 0o600)
    return profile, db_path


def tokens_file(root: Path) -> Path:
    p = root / "agent-tokens.json"
    p.write_text(json.dumps({
        AGENT_TOKEN: {"agent_id": "t1326-multi", "user_id": "u1", "tenant_id": TENANT}
    }), encoding="utf-8")
    os.chmod(p, 0o600)
    return p


def kernel_env(tf: Path) -> dict:
    env = dict(os.environ)
    for k in list(env):
        if k.startswith("LIMS_") or k.startswith("LIGHTMEM_"):
            env.pop(k)
    env["LIMS_AGENT_TOKENS"] = str(tf)
    env["LIMS_CONSOLIDATE_INTERVAL"] = "1h"
    env["LIMS_ACCESS_FLUSH_INTERVAL"] = "1h"
    env["LIMS_LIFECYCLE_INTERVAL"] = "1h"
    env["LIMS_MAINTENANCE_INTERVAL"] = "1h"
    return env


def sql_rows(db_path: Path, prefix: str = WRITE_PREFIX) -> dict:
    con = sqlite3.connect(str(db_path), timeout=10)
    try:
        rows = con.execute("SELECT data FROM memories").fetchall()
    finally:
        con.close()
    facts = Counter()
    keys = Counter()
    for (data,) in rows:
        try:
            m = json.loads(data)
        except Exception:
            continue
        fact = str(m.get("fact", ""))
        if not fact.startswith(prefix):
            continue
        facts[fact] += 1
        key = str(m.get("idempotency_key", ""))
        if key:
            keys[key] += 1
    return {
        "rows": sum(facts.values()),
        "distinct_facts": len(facts),
        "distinct_keys": len(keys),
        "dup_facts": sorted(f for f, c in facts.items() if c > 1),
        "dup_keys": sorted(k for k, c in keys.items() if c > 1),
    }


def read_lease_pid(lease_path: Path) -> int | None:
    try:
        data = json.loads(lease_path.read_text(encoding="utf-8"))
        return int(data.get("pid")) if data.get("pid") is not None else None
    except Exception:
        return None


# ---------------------------------------------------------------------------
# Cluster: blue active + green standby + one or more gateways
# ---------------------------------------------------------------------------

class GatewayProcess:
    def __init__(self, name: str, entry: int, control: int, proc, log_path: Path):
        self.name = name
        self.entry = entry
        self.control = control
        self.proc = proc
        self.log_path = log_path

    def log_tail(self, n: int = 3000) -> str:
        try:
            return self.log_path.read_text(errors="replace")[-n:]
        except Exception:
            return ""


class Cluster:
    """Owns a temp SQLite profile + two kernel slots + any number of gateways."""

    def __init__(self, root: Path, bins: dict, *, with_green: bool = True,
                 lease_path: Path | None = None, data_root: Path | None = None):
        self.root = root
        self.bins = bins
        data_root = data_root or root
        data_root.mkdir(parents=True, exist_ok=True)
        os.chmod(data_root, 0o700)
        self.profile, self.db_path = solo_profile(data_root)
        self.tokens = tokens_file(data_root)
        self.env = kernel_env(self.tokens)
        self.lease = lease_path or (data_root / "writer.lock")
        self.blue_port = free_port()
        self.green_port = free_port()
        self.pid_files = {"blue": data_root / "blue.pid", "green": data_root / "green.pid"}
        self.kernels: dict[str, subprocess.Popen | None] = {"blue": None, "green": None}
        self.logs = []
        self.gateways: dict[str, GatewayProcess] = {}
        self.ctl_token = data_root / "control.token"
        self.ctl_token.write_text(CONTROL_TOKEN + "\n", encoding="utf-8")
        os.chmod(self.ctl_token, 0o600)
        self.probe_token = data_root / "probe.token"
        self.probe_token.write_text(AGENT_TOKEN + "\n", encoding="utf-8")
        os.chmod(self.probe_token, 0o600)
        self._start_kernel("blue", "active")
        self._wait_role("blue", "active")
        if with_green:
            self._start_kernel("green", "standby")
            self._wait_role("green", "standby")
        self._seed_sentinel()

    # -- kernels -----------------------------------------------------------
    def _start_kernel(self, slot: str, role: str) -> None:
        binary = self.bins["kernel_old"] if slot == "blue" else self.bins["kernel_new"]
        port = self.blue_port if slot == "blue" else self.green_port
        pid_file = self.pid_files[slot]
        logf = open(self.root / f"{slot}-kernel.log", "ab")
        self.logs.append(logf)
        proc = subprocess.Popen(
            [str(binary), "-profile", str(self.profile), "-listen", f"127.0.0.1:{port}",
             "-embedder", "hash", "-shutdown-timeout", "2s",
             "-writer-role", role, "-writer-lease-file", str(self.lease)],
            stdout=logf, stderr=logf, env=self.env,
            preexec_fn=_unblock_child_signals if hasattr(signal, "pthread_sigmask") else None)
        pid_file.write_text(str(proc.pid) + "\n")
        os.chmod(pid_file, 0o600)
        self.kernels[slot] = proc

    def _wait_role(self, slot: str, role: str, timeout: float = 20.0) -> dict:
        port = self.blue_port if slot == "blue" else self.green_port
        version = KERNEL_OLD_VERSION if slot == "blue" else KERNEL_NEW_VERSION
        if role == "active":
            return wait_kernel_health(
                port, version,
                lambda p: p.get("write_mode") == "read_write" and p.get("writer_lease_held") is True,
                timeout=timeout)
        return wait_kernel_health(
            port, version,
            lambda p: p.get("write_mode") == "read_only"
            and p.get("background_tasks") == "disabled"
            and p.get("writer_lease_held") is False
            and p.get("writer_role") == "standby_read_only",
            timeout=timeout)

    def restart_standby(self, slot: str) -> None:
        proc = self.kernels.get(slot)
        terminate_proc(proc)
        self.kernels[slot] = None
        self._start_kernel(slot, "standby")
        self._wait_role(slot, "standby")

    def _seed_sentinel(self) -> None:
        st, _, body = http_call(
            self.blue_port, "POST", "/memories",
            json.dumps(memory_body(f"{SENTINEL_QUERY} t1326 sentinel", "idem-sentinel")).encode(),
            {"Content-Type": "application/json", "Authorization": f"Bearer {AGENT_TOKEN}"},
            timeout=5)
        assert st in (200, 201), f"seed sentinel failed: {st} {body!r}"

    def kernel_writer(self, slot: str) -> bool:
        proc = self.kernels.get(slot)
        if proc is None or proc.poll() is not None:
            return False
        try:
            h = kernel_health(self.blue_port if slot == "blue" else self.green_port)
            return h.get("write_mode") == "read_write" and h.get("writer_lease_held") is True
        except Exception:
            return False

    # -- gateways ----------------------------------------------------------
    def start_gateway(self, name: str, state_dir: Path) -> GatewayProcess:
        state_dir.mkdir(parents=True, exist_ok=True)
        os.chmod(state_dir, 0o700)
        entry = free_port()
        control = free_port()
        log_path = self.root / f"gateway-{name}.log"
        logf = open(log_path, "wb")
        self.logs.append(logf)
        args = [
            str(self.bins["gateway"]), "serve",
            "--listen", f"127.0.0.1:{entry}",
            "--control-listen", f"127.0.0.1:{control}",
            "--state-dir", str(state_dir),
            "--token-file", str(self.ctl_token),
            "--blue", f"127.0.0.1:{self.blue_port}",
            "--green", f"127.0.0.1:{self.green_port}",
            "--probe-token-file", str(self.probe_token),
            "--sentinel-tenant", TENANT,
            "--sentinel-query", SENTINEL_QUERY,
            "--sentinel-viewer", VIEWER,
            "--require-old-memory",
            "--blue-pid-file", str(self.pid_files["blue"]),
            "--green-pid-file", str(self.pid_files["green"]),
            "--drain-timeout", "5000ms",
            "--handoff-timeout", "8000ms",
            "--stop-timeout", "5000ms",
            "--write-hold-timeout", "15s",
            "--write-max-queued", "256",
        ]
        proc = subprocess.Popen(args, stdout=logf, stderr=logf,
                                preexec_fn=_unblock_child_signals if hasattr(signal, "pthread_sigmask") else None)
        gw = GatewayProcess(name, entry, control, proc, log_path)
        self.gateways[name] = gw
        deadline = time.time() + 12
        while time.time() < deadline:
            if proc.poll() is not None:
                raise AssertionError(f"gateway {name} exited early: {log_path.read_text(errors='replace')[-2000:]}")
            try:
                st, _ = control_call(control, "GET", "/control/v1/status", timeout=1)
                if st == 200:
                    return gw
            except Exception:
                pass
            time.sleep(0.05)
        raise AssertionError(f"gateway {name} control endpoint did not become ready")

    def status(self, name: str, retries: int = 400) -> dict:
        gw = self.gateways[name]
        for _ in range(retries):
            st, body = control_call(gw.control, "GET", "/control/v1/status", timeout=5)
            if st == 200:
                return body["state"]
            if st == 409 and body.get("code") == "E_BUSY":
                time.sleep(0.01)
                continue
            raise AssertionError(f"gateway {name} status failed: {st} {body}")
        raise AssertionError(f"gateway {name} status stayed busy")

    def takeover(self, name: str, slot: str, expected_version: str, gen: int,
                 op: str | None = None, timeout: float = 30.0):
        return control_call(
            self.gateways[name].control, "POST", "/control/v1/takeover",
            {"slot": slot, "expected_version": expected_version,
             "confirm_maintenance_window": True},
            op=op or f"op-take-{name}-{uuid.uuid4().hex[:8]}", gen=gen, timeout=timeout)

    def switch(self, name: str, slot: str, expected_version: str, gen: int,
               op: str | None = None, timeout: float = 30.0):
        return control_call(
            self.gateways[name].control, "POST", "/control/v1/switch",
            {"slot": slot, "expected_version": expected_version,
             "drain_timeout_ms": 5000, "handoff_timeout_ms": 8000},
            op=op or f"op-sw-{name}-{uuid.uuid4().hex[:8]}", gen=gen, timeout=timeout)

    def rollback(self, name: str, gen: int, op: str | None = None, timeout: float = 30.0):
        return control_call(
            self.gateways[name].control, "POST", "/control/v1/rollback", {},
            op=op or f"op-rb-{name}-{uuid.uuid4().hex[:8]}", gen=gen, timeout=timeout)

    # -- data plane --------------------------------------------------------
    def entry_search(self, name: str, q: str = SENTINEL_QUERY):
        gw = self.gateways[name]
        return gateway_json(
            gw.entry, "GET",
            f"/search?tenant_id={TENANT}&q={q}&viewer={VIEWER}")

    def entry_write(self, name: str, fact: str, key: str):
        gw = self.gateways[name]
        return gateway_json(gw.entry, "POST", "/memories", memory_body(fact, key))

    def close(self) -> None:
        for gw in self.gateways.values():
            terminate_proc(gw.proc)
        for proc in self.kernels.values():
            terminate_proc(proc)
        for logf in self.logs:
            try:
                logf.close()
            except Exception:
                pass


class SingleWriterSampler(threading.Thread):
    """Probes the candidate slot first, then the current slot, every interval.

    Candidate-first ordering avoids the sequential-probe false positive: a
    candidate cannot become the writer until the current writer has already
    released its lease and turned read-only.
    """

    def __init__(self, cluster: Cluster, active_holder: dict, interval: float = 0.015):
        super().__init__(daemon=True)
        self.cluster = cluster
        self.active_holder = active_holder
        self.interval = interval
        self.stop_evt = threading.Event()
        self.samples: list[tuple[bool, bool]] = []
        self.violations: list[str] = []
        self.both_lease_true = 0
        self.both_bg_enabled = 0
        self.read_errors = 0
        self.saw_blue = False
        self.saw_green = False
        self.lock = threading.Lock()

    def run(self):
        while not self.stop_evt.is_set():
            active = self.active_holder["active"]
            cand_slot = "green" if active == "blue" else "blue"
            cur_slot = active
            cand_port = self.cluster.green_port if cand_slot == "green" else self.cluster.blue_port
            cur_port = self.cluster.blue_port if cur_slot == "blue" else self.cluster.green_port
            cw, ch = writer_state(cand_port)
            ow, oh = writer_state(cur_port)
            with self.lock:
                if cw is None or ow is None:
                    self.read_errors += 1
                else:
                    self.samples.append((cw, ow))
                    if (ch or {}).get("write_mode") == "read_write":
                        if cand_slot == "blue":
                            self.saw_blue = True
                        else:
                            self.saw_green = True
                    if (oh or {}).get("write_mode") == "read_write":
                        if cur_slot == "blue":
                            self.saw_blue = True
                        else:
                            self.saw_green = True
                    if cw and ow:
                        if (ch or {}).get("writer_lease_held") and (oh or {}).get("writer_lease_held"):
                            self.both_lease_true += 1
                        if (ch or {}).get("background_tasks") == "enabled" and (oh or {}).get("background_tasks") == "enabled":
                            self.both_bg_enabled += 1
                        self.violations.append(
                            f"candidate({cand_slot})={(ch or {}).get('writer_role')}/"
                            f"{(ch or {}).get('write_mode')}/{(ch or {}).get('writer_lease_held')} "
                            f"current({cur_slot})={(oh or {}).get('writer_role')}/"
                            f"{(oh or {}).get('write_mode')}/{(oh or {}).get('writer_lease_held')}")
            self.stop_evt.wait(self.interval)

    def snapshot(self) -> dict:
        with self.lock:
            return {
                "samples": len(self.samples),
                "violations": len(self.violations),
                "violation_examples": self.violations[:5],
                "both_lease_true": self.both_lease_true,
                "both_bg_enabled": self.both_bg_enabled,
                "read_errors": self.read_errors,
                "saw_blue_writer": self.saw_blue,
                "saw_green_writer": self.saw_green,
            }


def _race(callables: dict):
    """Fire all zero-arg callables at the same instant; return {name: result or ('exc', msg)}."""
    barrier = threading.Barrier(len(callables))
    results: dict = {}

    def run(name, fn):
        barrier.wait()
        try:
            results[name] = fn()
        except Exception as exc:  # noqa: BLE001
            results[name] = ("exc", f"{type(exc).__name__}: {exc}")

    threads = [threading.Thread(target=run, args=(n, fn)) for n, fn in callables.items()]
    for t in threads:
        t.start()
    for t in threads:
        t.join(40)
    assert len(results) == len(callables), f"race threads did not finish: {results}"
    return results


# ---------------------------------------------------------------------------
# Test 1: concurrent takeover, shared state dir -> exactly one winner
# ---------------------------------------------------------------------------

def test_concurrent_takeover_shared_state_single_winner_single_writer(bins, tmp_path):
    cluster = Cluster(tmp_path, bins)
    holder = {"active": "blue"}
    sampler = None
    try:
        cluster.start_gateway("A", tmp_path / "state")
        cluster.start_gateway("B", tmp_path / "state")  # same state dir (shared storage)
        assert cluster.status("A")["generation"] == 0 and cluster.status("B")["generation"] == 0

        # --- lease validation negative guard: taking over a non-writer standby
        # slot must be refused (green is read_only, no writer lease).
        st, body = cluster.takeover("A", "green", KERNEL_NEW_VERSION, gen=0, op="op-neg-guard")
        assert st == 409 and body.get("code") == "E_TAKEOVER_PRECHECK_FAILED", (st, body)
        assert body.get("taken_over") is False and body.get("traffic_changed") is False, body
        neg_state = cluster.status("A")
        assert neg_state["taken_over"] is False, neg_state
        for name in ("A", "B"):
            es, ebody = cluster.entry_search(name)
            assert es == 503 and ebody.get("code") == "gateway_not_taken_over", (name, es, ebody)

        # --- concurrent takeover race on the writable blue slot.
        race_gen = cluster.status("A")["generation"]
        sampler = SingleWriterSampler(cluster, holder)
        sampler.start()
        results = _race({
            "A": lambda: cluster.takeover("A", "blue", KERNEL_OLD_VERSION, gen=race_gen),
            "B": lambda: cluster.takeover("B", "blue", KERNEL_OLD_VERSION, gen=race_gen),
        })
        for name, res in results.items():
            assert not (isinstance(res, tuple) and res and res[0] == "exc"), (name, res)
        winners = [n for n, (st, body) in results.items() if st == 200]
        losers = [n for n, (st, body) in results.items() if st != 200]
        assert len(winners) == 1, f"expected exactly one takeover winner: {results}"
        assert len(losers) == 1, results
        winner, loser = winners[0], losers[0]
        w_st, w_body = results[winner]
        l_st, l_body = results[loser]
        assert w_st == 200 and w_body.get("taken_over") is True and w_body.get("traffic_changed") is True, w_body
        assert l_st == 409, f"loser must be rejected with an explicit conflict, got {l_st} {l_body}"
        assert l_body.get("code") in ("E_BUSY", "E_GENERATION_MISMATCH", "E_ALREADY_TAKEN_OVER"), l_body
        assert l_body.get("error"), f"loser error must be explicit: {l_body}"
        log(f"takeover race: winner={winner} loser={loser} loser_code={l_body.get('code')}")

        # --- single-writer state after the race.
        st_after = cluster.status(winner)
        assert st_after["taken_over"] is True and st_after["active_slot"] == "blue", st_after
        bh = kernel_health(cluster.blue_port)
        gh = kernel_health(cluster.green_port)
        assert bh["write_mode"] == "read_write" and bh["writer_lease_held"] is True, bh
        assert gh["write_mode"] == "read_only" and gh["writer_lease_held"] is False, gh
        assert read_lease_pid(cluster.lease) == cluster.kernels["blue"].pid, "lease pid must be blue"

        # --- data plane: only the winner's entry routes; loser fails closed.
        ws, wbody = cluster.entry_search(winner)
        assert ws == 200 and SENTINEL_QUERY in str(wbody), (winner, ws, str(wbody)[:200])
        ls, lbody = cluster.entry_search(loser)
        assert ls == 503 and lbody.get("code") == "gateway_not_taken_over", (loser, ls, lbody)

        # SQL write observation: write through winner -> persisted; through loser -> rejected.
        ws2, wb2 = cluster.entry_write(winner, f"{WRITE_PREFIX}{winner}-1 fact", "idem-t1326-w1")
        assert ws2 == 201, (ws2, wb2)
        ls2, lb2 = cluster.entry_write(loser, f"{WRITE_PREFIX}{loser}-1 fact", "idem-t1326-l1")
        assert ls2 == 503, (ls2, lb2)
        rows = sql_rows(cluster.db_path)
        assert rows["rows"] == 1 and rows["distinct_keys"] == 1, rows
        assert not rows["dup_facts"] and not rows["dup_keys"], rows

        # Single-writer sampling never saw two writers.
        time.sleep(0.2)
        sampler.stop_evt.set()
        sampler.join(5)
        snap = sampler.snapshot()
        assert snap["violations"] == 0, snap
        assert snap["both_lease_true"] == 0 and snap["both_bg_enabled"] == 0, snap
        assert snap["samples"] >= 3, snap
    finally:
        if sampler is not None:
            sampler.stop_evt.set()
        cluster.close()


# ---------------------------------------------------------------------------
# Test 2: concurrent switch, then winner rollback, then loser retry succeeds
# ---------------------------------------------------------------------------

def test_concurrent_switch_then_winner_rollback_loser_retry_succeeds(bins, tmp_path):
    cluster = Cluster(tmp_path, bins)
    holder = {"active": "blue"}
    sampler = None
    try:
        cluster.start_gateway("A", tmp_path / "state")
        cluster.start_gateway("B", tmp_path / "state")  # shared state dir

        # Deterministic first takeover by gateway A.
        gen0 = cluster.status("A")["generation"]
        st, body = cluster.takeover("A", "blue", KERNEL_OLD_VERSION, gen=gen0)
        assert st == 200 and body.get("taken_over") is True, (st, body)
        ws, _ = cluster.entry_write("A", f"{WRITE_PREFIX}before-switch", "idem-t1326-before")
        assert ws == 201

        sampler = SingleWriterSampler(cluster, holder)
        sampler.start()

        # --- concurrent switch to the standby candidate (green).
        race_gen = cluster.status("A")["generation"]
        results = _race({
            "A": lambda: cluster.switch("A", "green", KERNEL_NEW_VERSION, gen=race_gen),
            "B": lambda: cluster.switch("B", "green", KERNEL_NEW_VERSION, gen=race_gen),
        })
        for name, res in results.items():
            assert not (isinstance(res, tuple) and res and res[0] == "exc"), (name, res)
        winners = [n for n, (st, body) in results.items() if st == 200]
        losers = [n for n, (st, body) in results.items() if st != 200]
        assert len(winners) == 1 and len(losers) == 1, f"expected exactly one switch winner: {results}"
        winner, loser = winners[0], losers[0]
        w_st, w_body = results[winner]
        l_st, l_body = results[loser]
        assert w_st == 200 and w_body.get("switched") is True and w_body.get("traffic_changed") is True, w_body
        assert l_st == 409, f"loser switch must be rejected explicitly: {l_st} {l_body}"
        assert l_body.get("code") in ("E_BUSY", "E_GENERATION_MISMATCH", "E_ALREADY_TAKEN_OVER", "E_SLOT_ALREADY_ACTIVE"), l_body
        log(f"switch race: winner={winner} loser={loser} loser_code={l_body.get('code')}")

        # State and kernels after the switch: green is the only writer.
        st_after = cluster.status(winner)
        assert st_after["active_slot"] == "green" and st_after["phase"] == "switched", st_after
        gh = kernel_health(cluster.green_port)
        assert gh["write_mode"] == "read_write" and gh["writer_lease_held"] is True, gh
        assert gh["writer_role"] == "standby_promoted", gh
        assert cluster.kernels["blue"].poll() is not None, "blue must be stopped after switch"
        assert read_lease_pid(cluster.lease) == cluster.kernels["green"].pid

        # The gateway that won the switch routes traffic to green and writes persist.
        ws, wb = cluster.entry_write(winner, f"{WRITE_PREFIX}after-switch", "idem-t1326-after-sw")
        assert ws == 201, (ws, wb)
        rows = sql_rows(cluster.db_path)
        assert rows["rows"] == 2 and not rows["dup_facts"], rows

        # --- winner rolls back to blue (restart blue standby first).
        cluster.restart_standby("blue")
        holder["active"] = "green"
        rb_gen = cluster.status(winner)["generation"]
        rb_st, rb_body = cluster.rollback(winner, gen=rb_gen)
        assert rb_st == 200 and rb_body.get("rolled_back") is True and rb_body.get("target_slot") == "blue", (
            rb_st, rb_body)
        st_rb = cluster.status(winner)
        assert st_rb["active_slot"] == "blue" and st_rb["phase"] == "rolled_back", st_rb
        bh = kernel_health(cluster.blue_port)
        assert bh["write_mode"] == "read_write" and bh["writer_lease_held"] is True, bh
        assert cluster.kernels["green"].poll() is not None, "green must be stopped after rollback"
        assert read_lease_pid(cluster.lease) == cluster.kernels["blue"].pid
        ws, wb = cluster.entry_write(winner, f"{WRITE_PREFIX}after-rollback", "idem-t1326-after-rb")
        assert ws == 201, (ws, wb)
        rows = sql_rows(cluster.db_path)
        assert rows["rows"] == 3 and not rows["dup_facts"], rows

        # --- loser retries its switch to green after the winner's rollback: succeeds.
        cluster.restart_standby("green")
        holder["active"] = "blue"
        retry_gen = cluster.status(loser)["generation"]
        rt_st, rt_body = cluster.switch(loser, "green", KERNEL_NEW_VERSION, gen=retry_gen,
                                        op=f"op-sw-retry-{loser}")
        assert rt_st == 200 and rt_body.get("switched") is True and rt_body.get("traffic_changed") is True, (
            rt_st, rt_body)
        st_retry = cluster.status(loser)
        assert st_retry["active_slot"] == "green" and st_retry["phase"] == "switched", st_retry
        gh = kernel_health(cluster.green_port)
        assert gh["write_mode"] == "read_write" and gh["writer_lease_held"] is True, gh
        assert cluster.kernels["blue"].poll() is not None
        assert read_lease_pid(cluster.lease) == cluster.kernels["green"].pid

        # Loser's data plane now routes to green and writes persist exactly once.
        ws, wb = cluster.entry_write(loser, f"{WRITE_PREFIX}after-retry", "idem-t1326-after-retry")
        assert ws == 201, (ws, wb)
        rows = sql_rows(cluster.db_path)
        assert rows["rows"] == 4 and rows["distinct_keys"] == 4, rows
        assert not rows["dup_facts"] and not rows["dup_keys"], rows

        # --- single-writer invariant across both transitions.
        time.sleep(0.2)
        sampler.stop_evt.set()
        sampler.join(5)
        snap = sampler.snapshot()
        assert snap["violations"] == 0, snap
        assert snap["both_lease_true"] == 0 and snap["both_bg_enabled"] == 0, snap
        assert snap["saw_blue_writer"] and snap["saw_green_writer"], snap
        assert snap["samples"] >= 5, snap
    finally:
        if sampler is not None:
            sampler.stop_evt.set()
        cluster.close()


# ---------------------------------------------------------------------------
# Test 3: no shared fencer -> unsafe / unsupported, demonstrated on same host
# ---------------------------------------------------------------------------

def test_no_shared_fencer_allows_dual_writers_and_dual_takeover_unsupported(bins, tmp_path):
    # (a) Two independent kernel data roots / lease files: both can be active
    # writers at the same time -> dual writer.  This is the cross-host
    # situation where a same-host flock lease file is NOT a shared fencer.
    c1 = Cluster(tmp_path / "node1", bins, with_green=False)
    c2 = Cluster(tmp_path / "node2", bins, with_green=False)
    try:
        h1 = kernel_health(c1.blue_port)
        h2 = kernel_health(c2.blue_port)
        assert h1["write_mode"] == "read_write" and h1["writer_lease_held"] is True, h1
        assert h2["write_mode"] == "read_write" and h2["writer_lease_held"] is True, h2
        # Both acquire their own (unshared) lease file and both accept writes.
        assert read_lease_pid(c1.lease) == c1.kernels["blue"].pid
        assert read_lease_pid(c2.lease) == c2.kernels["blue"].pid
        st1, _, _ = http_call(
            c1.blue_port, "POST", "/memories",
            json.dumps(memory_body(f"{WRITE_PREFIX}node1 write", "idem-n1")).encode(),
            {"Content-Type": "application/json", "Authorization": f"Bearer {AGENT_TOKEN}"}, timeout=5)
        st2, _, _ = http_call(
            c2.blue_port, "POST", "/memories",
            json.dumps(memory_body(f"{WRITE_PREFIX}node2 write", "idem-n2")).encode(),
            {"Content-Type": "application/json", "Authorization": f"Bearer {AGENT_TOKEN}"}, timeout=5)
        assert st1 in (200, 201) and st2 in (200, 201), (st1, st2)
        assert sql_rows(c1.db_path)["rows"] == 1 and sql_rows(c2.db_path)["rows"] == 1
        log("no-shared-fencer (a): two separate lease files -> two simultaneous writable kernels (dual writer)")
    finally:
        c1.close()
        c2.close()

    # (b) Two gateways with SEPARATE state directories pointing at the same
    # kernel pair: control-plane mutations are not mutually exclusive -> both
    # takeovers succeed.  Only a shared same-host state store (flock in
    # state.Store) gives the exactly-one-winner guarantee verified in test 1.
    cluster = Cluster(tmp_path / "cluster", bins)
    try:
        cluster.start_gateway("A", tmp_path / "cluster" / "state-A")
        cluster.start_gateway("B", tmp_path / "cluster" / "state-B")
        results = _race({
            "A": lambda: cluster.takeover("A", "blue", KERNEL_OLD_VERSION, gen=0),
            "B": lambda: cluster.takeover("B", "blue", KERNEL_OLD_VERSION, gen=0),
        })
        statuses = {n: res[0] if not (isinstance(res, tuple) and res and res[0] == "exc") else res
                    for n, res in results.items()}
        # No shared state fencer: exactly-one is NOT guaranteed (both succeed).
        assert all(st == 200 for st in statuses.values()), (
            f"without shared state store both takeovers are accepted (unsupported topology): {results}")
        for name in ("A", "B"):
            es, _ = cluster.entry_search(name)
            assert es == 200, (name, es)
        # Single-writer kernel lease still holds on this same-host simulation,
        # but the two control planes are independent -> not a supported setup.
        assert cluster.kernel_writer("blue") is True and cluster.kernel_writer("green") is False
        log("no-shared-fencer (b): separate state dirs -> both takeovers accepted (no exactly-one guarantee)")
    finally:
        cluster.close()

    # The boundary is explicitly documented.
    doc = DOC_PATH.read_text(encoding="utf-8")
    assert "多活" in doc and "跨机" in doc
    assert "fencer" in doc.lower() or "fencing" in doc.lower()
    assert "不支持" in doc and "不承诺" in doc


# ---------------------------------------------------------------------------
# Test 4: anti-proof — removing takeover lease validation turns the guard red
# ---------------------------------------------------------------------------

def _lease_guard_takeover_status(gateway: Path, kernel_old: Path, kernel_new: Path,
                                root: Path) -> tuple[int, dict]:
    """Attempt takeover of the read-only standby (green) slot: must be refused."""
    test_bins = {"gateway": gateway, "kernel_old": kernel_old, "kernel_new": kernel_new}
    cluster = Cluster(root / "run", test_bins)
    try:
        cluster.start_gateway("A", root / "run" / "state")
        return cluster.takeover("A", "green", KERNEL_NEW_VERSION, gen=0, op="op-lease-guard")
    finally:
        cluster.close()


def _build_mutated_gateway(tmp_path: Path, bins: dict) -> Path:
    go = find_go()
    assert go, "go toolchain required for anti-proof build"
    kcopy = tmp_path / "kernel-src"
    shutil.copytree(KERNEL_DIR, kcopy)
    p = kcopy / "cmd" / "lightmem-gateway" / "internal" / "switchover" / "validator.go"
    src = p.read_text(encoding="utf-8")
    old_checks = [
        'Check{Name: "candidate_writable", OK: p.WriteMode == "read_write", Detail: "write_mode=" + p.WriteMode},',
        'Check{Name: "candidate_background_enabled", OK: p.BackgroundTasks == "enabled", Detail: "background_tasks=" + p.BackgroundTasks},',
        'Check{Name: "candidate_holds_writer_lease", OK: p.WriterLeaseHeld, Detail: fmt.Sprintf("writer_lease_held=%v", p.WriterLeaseHeld)},',
    ]
    new_checks = [
        'Check{Name: "candidate_writable", OK: true, Detail: "write_mode=" + p.WriteMode}, // [T-1326 anti-proof] lease validation removed',
        'Check{Name: "candidate_background_enabled", OK: true, Detail: "background_tasks=" + p.BackgroundTasks}, // [T-1326 anti-proof]',
        'Check{Name: "candidate_holds_writer_lease", OK: true, Detail: fmt.Sprintf("writer_lease_held=%v", p.WriterLeaseHeld)}, // [T-1326 anti-proof]',
    ]
    for old in old_checks:
        assert src.count(old) == 1, f"expected one occurrence of: {old}"
        src = src.replace(old, new_checks[old_checks.index(old)])
    p.write_text(src, encoding="utf-8")
    out = tmp_path / "mutated-bins"
    out.mkdir(parents=True, exist_ok=True)
    gw = build_binary(go, kcopy, out / "lightmem-gateway", "./cmd/lightmem-gateway")
    return gw, bins["kernel_old"], bins["kernel_new"]


def test_anti_proof_removing_takeover_lease_validation_turns_guard_red(bins, tmp_path):
    # Original binaries: taking over the non-writer standby is refused.
    st_ok, body_ok = _lease_guard_takeover_status(
        bins["gateway"], bins["kernel_old"], bins["kernel_new"], tmp_path / "orig")
    assert st_ok == 409 and body_ok.get("code") == "E_TAKEOVER_PRECHECK_FAILED", (st_ok, body_ok)
    assert body_ok.get("taken_over") is False

    # Mutated gateway (lease validation forced OK): the guard must go red.
    gw, kold, knew = _build_mutated_gateway(tmp_path, bins)
    st_bad, body_bad = _lease_guard_takeover_status(gw, kold, knew, tmp_path / "mut")
    assert st_bad != 409, (
        f"anti-proof failed: removing lease validation must make the guard red, got {st_bad} {body_bad}")
    assert st_bad == 200 or body_bad.get("taken_over") is True, (st_bad, body_bad)


# ---------------------------------------------------------------------------
# Test 5: documentation guard
# ---------------------------------------------------------------------------

def test_multi_active_boundary_document():
    assert DOC_PATH.exists(), f"missing boundary document: {DOC_PATH}"
    doc = DOC_PATH.read_text(encoding="utf-8")
    required_phrases = [
        "支持",
        "不支持",
        "多活",
        "跨机",
        "fencer",
        "共享",
        "lease",
        "负载均衡",
        "不承诺",
        "前置条件",
    ]
    missing = [p for p in required_phrases if p.lower() not in doc.lower()]
    assert not missing, f"boundary doc missing required statements: {missing}"
    assert len(doc) >= 1200, f"boundary doc too short to carry the conclusions: {len(doc)}"