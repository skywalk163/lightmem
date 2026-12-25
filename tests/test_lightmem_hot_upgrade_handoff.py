"""Black-box handoff write-path regression for T-1295 (lightmem blue/green).

Isolated: builds the real lightmem-gateway + real lightmem-kernel binaries
(old/new build versions) from this tree, runs them on temporary ports with a
temporary SQLite profile, and never touches production.

Covers:
  - sustained mixed keep-alive read/write/read-only-POST traffic across a real
    switch and a real rollback: zero client-visible 5xx / disconnect / misroute
  - holds at the gateway during the handoff window (write_held_peak evidence),
    writes never reach the quiesced old slot and are executed exactly once
  - single-writer sampling: old and new writers are never writable+leased at
    the same time; ownership moves blue -> green -> blue
  - SQL verification: final row count == successful writes, distinct
    idempotency keys, no duplicate facts, idempotent replay across the switch
  - slow write body in flight: switch waits for it, the write completes on the
    old writer, then the handoff proceeds
  - bounded hold: queue full (503 E_WRITE_HANDOFF_QUEUE_FULL), hold timeout
    (504 E_WRITE_HANDOFF_TIMEOUT) and client cancel while held -> explicit,
    never a fake 2xx, never dispatched upstream, never counted in SQL
  - write-drain timeout abort: 504 E_WRITE_DRAIN_TIMEOUT before quiesce; old
    writer stays active and writable, held write succeeds on it, later switch
    works
  - precheck failure / unavailable rollback target: traffic unchanged, writes
    keep flowing; auth, tenant isolation and wrong-generation refusal intact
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
AGENT_TOKEN = "agent-probe-token-0123456789"
CONTROL_TOKEN = "control-token-0123456789"
TENANT = "tenant-a"
VIEWER = "u1"
SENTINEL_QUERY = "sentinel-memory"
WRITE_PREFIX = "t1295-w-"

_CHILD_UNBLOCK = {
    signal.SIGTERM, signal.SIGUSR2, signal.SIGUSR1,
    signal.SIGINT, signal.SIGHUP, signal.SIGQUIT,
}


def _unblock_child_signals():
    signal.pthread_sigmask(signal.SIG_UNBLOCK, _CHILD_UNBLOCK)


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
    ):
        if cand and os.path.exists(cand):
            return cand
    return None


@pytest.fixture(scope="session")
def binaries(tmp_path_factory):
    go = find_go()
    if not go:
        pytest.skip("go toolchain not found in PATH; real-binary tests skipped")
    out = tmp_path_factory.mktemp("bins")
    env = dict(os.environ)
    env["PATH"] = os.path.dirname(go) + os.pathsep + env.get("PATH", "")

    def build(name: str, pkg: str, ldflags: str = "") -> Path:
        target = out / name
        cmd = [go, "build"]
        if ldflags:
            cmd += ["-ldflags", ldflags]
        cmd += ["-o", str(target), pkg]
        res = subprocess.run(cmd, cwd=KERNEL_DIR, env=env, capture_output=True, text=True, timeout=240)
        if res.returncode != 0:
            raise AssertionError(f"go build {pkg} failed:\n{res.stdout}\n{res.stderr}")
        return target

    return {
        "gateway": build("lightmem-gateway", "./cmd/lightmem-gateway"),
        "kernel_old": build("kernel-old", "./cmd/lightmem-kernel", "-X github.com/lightmem/kernel.BuildVersion=v1-old"),
        "kernel_new": build("kernel-new", "./cmd/lightmem-kernel", "-X github.com/lightmem/kernel.BuildVersion=v2-new"),
    }


def http_call(host: str, port: int, method: str, path: str, body: bytes | None = None,
              headers: dict | None = None, timeout: float = 5.0):
    conn = http.client.HTTPConnection(host, port, timeout=timeout)
    try:
        conn.request(method, path, body=body, headers=headers or {})
        resp = conn.getresponse()
        data = resp.read()
        return resp.status, dict(resp.getheaders()), data
    finally:
        conn.close()


def gateway_request(port: int, method: str, path: str, body: dict | None = None,
                    token: str | None = AGENT_TOKEN, timeout: float = 12.0):
    """Returns (status, headers, body_bytes)."""
    headers = {}
    raw = None
    if body is not None:
        raw = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    return http_call("127.0.0.1", port, method, path, raw, headers, timeout)


def gateway_json(port: int, method: str, path: str, body: dict | None = None,
                 token: str | None = AGENT_TOKEN, timeout: float = 12.0):
    """Returns (status, parsed_json_or_empty_dict)."""
    st, _, data = gateway_request(port, method, path, body, token, timeout)
    try:
        payload = json.loads(data.decode()) if data else {}
    except Exception:
        payload = {"_raw": data.decode(errors="replace")}
    return st, payload


class GatewayControl:
    def __init__(self, port: int):
        self.port = port

    def call(self, method: str, path: str, body: dict | None = None, op: str | None = None,
             gen: int | None = None, token: str | None = CONTROL_TOKEN, timeout: float = 15.0):
        headers = {}
        raw = None
        if body is not None:
            raw = json.dumps(body).encode()
            headers["Content-Type"] = "application/json"
        if token is not None:
            headers["Authorization"] = f"Bearer {token}"
        if op is not None:
            headers["X-Lightmem-Operation-Id"] = op
        if gen is not None:
            headers["X-Lightmem-Generation"] = str(gen)
        status, hdrs, data = http_call("127.0.0.1", self.port, method, path, raw, headers, timeout)
        try:
            payload = json.loads(data.decode()) if data else {}
        except Exception:
            payload = {"_raw": data.decode(errors="replace")}
        return status, payload, hdrs

    def status(self, retries: int = 200):
        # Load() takes the state flock non-blocking and answers 409 E_BUSY while
        # another control operation briefly holds it; retry instead of failing.
        for _ in range(retries):
            st, body, _ = self.call("GET", "/control/v1/status", timeout=5)
            if st == 200:
                return body
            if st == 409 and body.get("code") == "E_BUSY":
                time.sleep(0.01)
                continue
            raise AssertionError(f"status failed: {st} {body}")
        raise AssertionError("status stayed busy (E_BUSY)")

    def takeover(self, slot: str, expected_version: str):
        state = self.status()["state"]
        op = f"op-take-{uuid.uuid4().hex[:8]}"
        return self.call("POST", "/control/v1/takeover",
                         {"slot": slot, "expected_version": expected_version, "confirm_maintenance_window": True},
                         op=op, gen=state["generation"])

    def switch(self, slot: str, expected_version: str, op: str | None = None,
               drain_ms: int = 3000, handoff_ms: int = 5000, timeout: float = 20.0):
        state = self.status()["state"]
        op = op or f"op-sw-{uuid.uuid4().hex[:8]}"
        return self.call("POST", "/control/v1/switch",
                         {"slot": slot, "expected_version": expected_version,
                          "drain_timeout_ms": drain_ms, "handoff_timeout_ms": handoff_ms},
                         op=op, gen=state["generation"], timeout=timeout)

    def rollback(self, op: str | None = None, timeout: float = 20.0):
        state = self.status()["state"]
        op = op or f"op-rb-{uuid.uuid4().hex[:8]}"
        return self.call("POST", "/control/v1/rollback", {}, op=op, gen=state["generation"], timeout=timeout)


def write_token_file(path: Path, token: str) -> Path:
    path.write_text(token + "\n", encoding="utf-8")
    os.chmod(path, 0o600)
    return path


def _copy_solo_profile(tmp_path: Path) -> tuple[Path, Path]:
    raw = (REPO_ROOT / "profiles" / "lims-solo.profile.yaml").read_text(encoding="utf-8")
    db_path = tmp_path / "data" / "lims.sqlite"
    archive = tmp_path / "data" / "archive"
    (tmp_path / "data").mkdir(parents=True, exist_ok=True)
    archive.mkdir(parents=True, exist_ok=True)
    text = raw.replace("./data/lims.sqlite", str(db_path))
    text = text.replace("./data/archive/", str(archive) + os.sep)
    profile = tmp_path / "solo.profile.yaml"
    profile.write_text(text, encoding="utf-8")
    os.chmod(profile, 0o600)
    return profile, db_path


def _kernel_env(tokens_file: Path) -> dict:
    env = dict(os.environ)
    for k in list(env):
        if k.startswith("LIMS_") or k.startswith("LIGHTMEM_"):
            env.pop(k)
    env["LIMS_AGENT_TOKENS"] = str(tokens_file)
    env["LIMS_CONSOLIDATE_INTERVAL"] = "1h"
    env["LIMS_ACCESS_FLUSH_INTERVAL"] = "1h"
    env["LIMS_LIFECYCLE_INTERVAL"] = "1h"
    env["LIMS_MAINTENANCE_INTERVAL"] = "1h"
    return env


def _start_kernel(binary: Path, profile: Path, role: str, lease_file: Path,
                  port: int, log_path: Path, env: dict):
    args = [
        str(binary), "-profile", str(profile), "-listen", f"127.0.0.1:{port}",
        "-embedder", "hash", "-shutdown-timeout", "2s",
        "-writer-role", role, "-writer-lease-file", str(lease_file),
    ]
    log = open(log_path, "ab")
    proc = subprocess.Popen(args, stdout=log, stderr=log, env=env,
                            preexec_fn=_unblock_child_signals)
    return proc, log


def _kernel_health(port: int) -> dict:
    s, _, data = http_call("127.0.0.1", port, "GET", "/healthz", timeout=1.0)
    assert s == 200, f"kernel healthz on {port}: {s}"
    return json.loads(data.decode())


def _wait_kernel_health(port: int, version: str, cond, timeout: float = 15.0) -> dict:
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            payload = _kernel_health(port)
            if payload.get("version") == version and cond(payload):
                return payload
            last = payload
        except Exception as exc:  # pragma: no cover - diagnostic only
            last = exc
        time.sleep(0.03)
    raise AssertionError(f"kernel on {port} not healthy: last={last}")


def _memory_body(fact: str, idem_key: str | None = None) -> dict:
    body = {
        "memory_kind": "fact",
        "fact": fact,
        "tenant_id": TENANT,
        "user_id": "u1",
        "visibility": "tenant",
        "permission": {"owner": "u1"},
        "permission_level": "internal",
    }
    if idem_key:
        body["idempotency_key"] = idem_key
    return body


def sql_memories(db_path: Path) -> list[dict]:
    con = sqlite3.connect(str(db_path), timeout=5)
    try:
        rows = con.execute("SELECT memory_id, data FROM memories").fetchall()
    finally:
        con.close()
    out = []
    for mid, data in rows:
        try:
            m = json.loads(data)
        except Exception:
            m = {"_memory_id": mid}
        out.append(m)
    return out


def sql_write_stats(db_path: Path, prefix: str) -> dict:
    mems = [m for m in sql_memories(db_path) if str(m.get("fact", "")).startswith(prefix)]
    facts = Counter(str(m.get("fact", "")) for m in mems)
    keys = Counter(str(m.get("idempotency_key", "")) for m in mems)
    return {
        "rows": len(mems),
        "distinct_keys": len(keys),
        "dup_facts": sorted(f for f, c in facts.items() if c > 1),
        "dup_keys": sorted(k for k, c in keys.items() if c > 1),
        "facts": set(facts),
    }


class RealStack:
    """Real old/new kernel binaries + real gateway on temporary ports/data."""

    def __init__(self, tmp_path: Path, binaries: dict, *, write_hold_timeout: str = "15s",
                 write_max_queued: int = 256, handoff_timeout: str = "6s",
                 drain_timeout: str = "4s", stop_timeout: str = "4s"):
        self.tmp_path = tmp_path
        self.binaries = binaries
        self.profile, self.db_path = _copy_solo_profile(tmp_path)
        self.tokens_file = tmp_path / "agent-tokens.json"
        self.tokens_file.write_text(json.dumps({
            AGENT_TOKEN: {"agent_id": "t1295-handoff", "user_id": "u1", "tenant_id": TENANT}
        }), encoding="utf-8")
        os.chmod(self.tokens_file, 0o600)
        self.env = _kernel_env(self.tokens_file)
        self.lease = tmp_path / "writer.lock"
        self.blue_port = free_port()
        self.green_port = free_port()
        self.entry_port = free_port()
        self.control_port = free_port()
        self.blue_pid_file = tmp_path / "blue.pid"
        self.green_pid_file = tmp_path / "green.pid"
        self.logs = []
        self.blue = None
        self.green = None
        self.blue_log = None
        self.green_log = None
        self.gateway_proc = None
        self.gw_log = None
        self.ctl = None
        self._start_blue_active()
        self._start_green_standby()
        self._seed_sentinel()
        self._start_gateway(write_hold_timeout, write_max_queued, handoff_timeout, drain_timeout, stop_timeout)
        self._takeover_blue()

    # -- kernel lifecycle ---------------------------------------------------
    def _write_pid(self, path: Path, pid: int):
        path.write_text(str(pid) + "\n")
        os.chmod(path, 0o600)

    def _start_blue_active(self):
        self.blue_log = self.tmp_path / "blue-kernel.log"
        self.blue, log = _start_kernel(self.binaries["kernel_old"], self.profile, "active", self.lease,
                                       self.blue_port, self.blue_log, self.env)
        self.logs.append(log)
        self._write_pid(self.blue_pid_file, self.blue.pid)
        _wait_kernel_health(self.blue_port, "v1-old",
                            lambda p: p.get("write_mode") == "read_write" and p.get("writer_lease_held") is True)

    def _start_green_standby(self):
        self.green_log = self.tmp_path / "green-kernel.log"
        self.green, log = _start_kernel(self.binaries["kernel_new"], self.profile, "standby", self.lease,
                                        self.green_port, self.green_log, self.env)
        self.logs.append(log)
        self._write_pid(self.green_pid_file, self.green.pid)
        _wait_kernel_health(self.green_port, "v2-new",
                            lambda p: p.get("write_mode") == "read_only"
                            and p.get("background_tasks") == "disabled"
                            and p.get("writer_lease_held") is False
                            and p.get("writer_role") == "standby_read_only")

    def restart_blue_standby(self):
        """Restart the old blue binary as a promotable standby on the same port."""
        if self.blue is not None and self.blue.poll() is None:
            self.blue.terminate()
            try:
                self.blue.wait(timeout=5)
            except subprocess.TimeoutExpired:
                self.blue.kill()
                self.blue.wait(timeout=5)
        self.blue, log = _start_kernel(self.binaries["kernel_old"], self.profile, "standby", self.lease,
                                       self.blue_port, self.blue_log, self.env)
        self.logs.append(log)
        self._write_pid(self.blue_pid_file, self.blue.pid)
        _wait_kernel_health(self.blue_port, "v1-old",
                            lambda p: p.get("write_mode") == "read_only"
                            and p.get("background_tasks") == "disabled"
                            and p.get("writer_lease_held") is False
                            and p.get("writer_role") == "standby_read_only")

    def _seed_sentinel(self):
        st, _, body = http_call(
            "127.0.0.1", self.blue_port, "POST", "/memories",
            json.dumps(_memory_body(f"{SENTINEL_QUERY} t1295 handoff regression sentinel")).encode(),
            {"Content-Type": "application/json", "Authorization": f"Bearer {AGENT_TOKEN}"},
            timeout=5,
        )
        assert st in (200, 201), f"seed failed: {st} {body!r}"

    def _start_gateway(self, write_hold_timeout, write_max_queued, handoff_timeout, drain_timeout, stop_timeout):
        control_token_file = write_token_file(self.tmp_path / "control.token", CONTROL_TOKEN)
        probe_token_file = write_token_file(self.tmp_path / "probe.token", AGENT_TOKEN)
        state_dir = self.tmp_path / "gw-state"
        state_dir.mkdir(exist_ok=True)
        args = [
            str(self.binaries["gateway"]), "serve",
            "--listen", f"127.0.0.1:{self.entry_port}",
            "--control-listen", f"127.0.0.1:{self.control_port}",
            "--state-dir", str(state_dir),
            "--token-file", str(control_token_file),
            "--blue", f"127.0.0.1:{self.blue_port}",
            "--green", f"127.0.0.1:{self.green_port}",
            "--probe-token-file", str(probe_token_file),
            "--sentinel-tenant", TENANT,
            "--sentinel-query", SENTINEL_QUERY,
            "--sentinel-viewer", VIEWER,
            "--require-old-memory",
            "--blue-pid-file", str(self.blue_pid_file),
            "--green-pid-file", str(self.green_pid_file),
            "--drain-timeout", drain_timeout,
            "--handoff-timeout", handoff_timeout,
            "--stop-timeout", stop_timeout,
            "--write-hold-timeout", write_hold_timeout,
            "--write-max-queued", str(write_max_queued),
        ]
        gw_log_path = self.tmp_path / "gateway.log"
        self.gw_log = open(gw_log_path, "wb")
        self.logs.append(self.gw_log)
        self._gw_log_path = gw_log_path
        self.gateway_proc = subprocess.Popen(args, stdout=self.gw_log, stderr=self.gw_log,
                                             preexec_fn=_unblock_child_signals)
        self.ctl = GatewayControl(self.control_port)
        deadline = time.time() + 10
        while time.time() < deadline:
            if self.gateway_proc.poll() is not None:
                raise AssertionError("gateway exited early: " + gw_log_path.read_text(errors="replace"))
            try:
                if self.ctl.call("GET", "/control/v1/status", timeout=1)[0] == 200:
                    return
            except Exception:
                pass
            time.sleep(0.05)
        raise AssertionError("gateway control endpoint did not become ready")

    def _takeover_blue(self):
        st, body, _ = self.ctl.takeover("blue", "v1-old")
        assert st == 200, f"takeover failed: {st} {body}"

    def gateway_log_tail(self, n: int = 3000) -> str:
        try:
            return self._gw_log_path.read_text(errors="replace")[-n:]
        except Exception:
            return ""

    def kernel_log_tail(self, name: str, n: int = 2000) -> str:
        p = self.tmp_path / f"{name}-kernel.log"
        try:
            return p.read_text(errors="replace")[-n:]
        except Exception:
            return ""

    def close(self):
        for proc in (self.gateway_proc, self.blue, self.green):
            if proc is not None and proc.poll() is None:
                try:
                    proc.terminate()
                except Exception:
                    pass
        for proc in (self.gateway_proc, self.blue, self.green):
            if proc is not None:
                try:
                    proc.wait(timeout=3)
                except Exception:
                    try:
                        proc.kill()
                    except Exception:
                        pass
        for log in self.logs:
            try:
                log.close()
            except Exception:
                pass


# ---------------------------------------------------------------------------
# Traffic helpers
# ---------------------------------------------------------------------------

class TrafficWorker(threading.Thread):
    """One persistent HTTP/1.1 keep-alive connection issuing mixed ops."""

    def __init__(self, port: int, wid: int, write_heavy: bool = False):
        super().__init__(daemon=True)
        self.port = port
        self.wid = wid
        self.write_heavy = write_heavy
        self.stop_evt = threading.Event()
        self.conn: http.client.HTTPConnection | None = None
        self.results: list[tuple[str, int]] = []
        self.errors: list[str] = []
        self.written_facts: list[str] = []
        self.seq = 0
        self.lock = threading.Lock()

    def _connect(self):
        self.conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=12)

    def _request(self, method: str, path: str, body: bytes | None, headers: dict) -> tuple[int, bytes]:
        if self.conn is None:
            self._connect()
        try:
            self.conn.request(method, path, body=body, headers=headers)
            resp = self.conn.getresponse()
            data = resp.read()
            return resp.status, data
        except Exception:
            # Drop the broken connection; the caller records the error.
            try:
                self.conn.close()
            except Exception:
                pass
            self.conn = None
            raise

    def _next_write(self) -> tuple[str, str]:
        with self.lock:
            self.seq += 1
            n = self.seq
        fact = f"{WRITE_PREFIX}{self.wid}-{n} fact payload unique"
        key = f"idem-t1295-w-{self.wid}-{n}"
        return fact, key

    def run(self):
        auth = {"Authorization": f"Bearer {AGENT_TOKEN}"}
        modes = ["write"] if self.write_heavy else ["search", "recall", "write", "search", "write", "recall"]
        i = 0
        while not self.stop_evt.is_set():
            kind = modes[i % len(modes)]
            i += 1
            try:
                if kind == "write":
                    fact, key = self._next_write()
                    raw = json.dumps(_memory_body(fact, key)).encode()
                    st, _ = self._request("POST", "/memories", raw,
                                          {"Content-Type": "application/json", **auth})
                    if st == 201:
                        with self.lock:
                            self.written_facts.append(fact)
                    self.results.append((kind, st))
                elif kind == "search":
                    q = SENTINEL_QUERY if i % 2 == 0 else WRITE_PREFIX
                    path = f"/search?tenant_id={TENANT}&q={q}&viewer={VIEWER}"
                    st, _ = self._request("GET", path, None, auth)
                    self.results.append((kind, st))
                else:
                    raw = json.dumps({"tenant_id": TENANT, "user_id": "u1", "text": SENTINEL_QUERY, "top_k": 3}).encode()
                    st, _ = self._request("POST", "/tools/memory/recall", raw,
                                          {"Content-Type": "application/json", **auth})
                    self.results.append((kind, st))
            except Exception as exc:
                self.errors.append(f"worker{self.wid} {kind}: {type(exc).__name__}: {exc}")
                self.results.append((kind, -1))
                # If the gateway raced a disconnect, reconnect for later ops.
            time.sleep(0.002 if self.write_heavy else 0.006)
        if self.conn is not None:
            try:
                self.conn.close()
            except Exception:
                pass

    def status_counts(self) -> Counter:
        with self.lock:
            return Counter(self.results)

    def write_count(self) -> int:
        with self.lock:
            return len(self.written_facts)


class SingleWriterSampler(threading.Thread):
    """Samples both kernel health endpoints and records write ownership."""

    def __init__(self, blue_port: int, green_port: int, interval: float = 0.01):
        super().__init__(daemon=True)
        self.blue_port = blue_port
        self.green_port = green_port
        self.interval = interval
        self.stop_evt = threading.Event()
        self.samples: list[tuple[bool, bool]] = []  # (blue_writer, green_writer)
        self.violations: list[str] = []
        self.lock = threading.Lock()

    @staticmethod
    def _writer(port: int):
        try:
            h = _kernel_health(port)
            return h.get("write_mode") == "read_write" and h.get("writer_lease_held") is True, h
        except Exception:
            return None, None

    def run(self):
        while not self.stop_evt.is_set():
            bw, bh = self._writer(self.blue_port)
            gw, gh = self._writer(self.green_port)
            if bw is not None and gw is not None:
                with self.lock:
                    self.samples.append((bw, gw))
                    if bw and gw:
                        self.violations.append(
                            f"blue={bh.get('writer_role')}/{bh.get('write_mode')}/{bh.get('writer_lease_held')} "
                            f"green={gh.get('writer_role')}/{gh.get('write_mode')}/{gh.get('writer_lease_held')}")
            time.sleep(self.interval)

    def snapshot(self) -> tuple[list[tuple[bool, bool]], list[str]]:
        with self.lock:
            return list(self.samples), list(self.violations)


def open_partial_write(port: int, body: bytes, split: int | None = None):
    """Send POST /memories headers + part of the body, leaving it in flight."""
    sock = socket.create_connection(("127.0.0.1", port), timeout=15)
    head = (
        f"POST /memories HTTP/1.1\r\n"
        f"Host: 127.0.0.1:{port}\r\n"
        f"Authorization: Bearer {AGENT_TOKEN}\r\n"
        f"Content-Type: application/json\r\n"
        f"Content-Length: {len(body)}\r\n"
        f"Connection: close\r\n\r\n"
    ).encode()
    half = split if split is not None else max(1, len(body) // 2)
    sock.sendall(head + body[:half])
    return sock, body[half:]


def finish_partial_write(sock: socket.socket, rest: bytes) -> tuple[int, bytes]:
    sock.sendall(rest)
    sock.settimeout(12)
    data = b""
    while True:
        try:
            chunk = sock.recv(65536)
        except socket.timeout:
            break
        if not chunk:
            break
        data += chunk
    sock.close()
    head, _, body = data.partition(b"\r\n\r\n")
    first = head.split(b"\r\n", 1)[0].decode(errors="replace")
    parts = first.split(" ")
    status = int(parts[1]) if len(parts) > 1 and parts[1].isdigit() else -1
    return status, body


def test_strict_mixed_keepalive_traffic_zero_5xx_across_switch_and_rollback(tmp_path, binaries):
    stack = RealStack(tmp_path, binaries)
    try:
        workers = [TrafficWorker(stack.entry_port, i, write_heavy=(i == 0)) for i in range(5)]
        sampler = SingleWriterSampler(stack.blue_port, stack.green_port)
        sampler.start()
        for w in workers:
            w.start()
        time.sleep(0.8)

        sw_box: dict = {}
        sw_thread = threading.Thread(
            target=run_in_thread, args=(sw_box, "v",
                lambda: stack.ctl.switch("green", "v2-new", drain_ms=4000, handoff_ms=6000, timeout=25)))
        sw_thread.start()
        sw_thread.join(30)
        assert "v" in sw_box, f"switch call did not return: {sw_box.get('exc')}; gateway log:\n{stack.gateway_log_tail()}"
        sw_st, sw_body, _ = sw_box["v"]
        assert sw_st == 200, f"switch failed: {sw_st} {sw_body}\n{stack.gateway_log_tail()}"
        assert sw_body.get("switched") is True and sw_body.get("traffic_changed") is True, sw_body
        assert sw_body.get("old_stopped") is True, sw_body
        sw_ev = sw_body.get("evidence") or {}
        assert sw_ev.get("write_held_peak", 0) >= 1, f"no writes were held at the gateway during switch: {sw_ev}"
        assert "write_drain_ms" in sw_ev, sw_ev
        time.sleep(0.8)

        # Restart the old binary as a promotable standby, then roll back under load.
        stack.restart_blue_standby()
        rb_box: dict = {}
        rb_thread = threading.Thread(
            target=run_in_thread, args=(rb_box, "v", lambda: stack.ctl.rollback(timeout=25)))
        rb_thread.start()
        rb_thread.join(30)
        assert "v" in rb_box, f"rollback call did not return: {rb_box.get('exc')}; gateway log:\n{stack.gateway_log_tail()}"
        rb_st, rb_body, _ = rb_box["v"]
        assert rb_st == 200, f"rollback failed: {rb_st} {rb_body}\n{stack.gateway_log_tail()}"
        assert rb_body.get("rolled_back") is True and rb_body.get("traffic_changed") is True, rb_body
        assert rb_body.get("target_slot") == "blue" and rb_body.get("old_stopped") is True, rb_body
        rb_ev = rb_body.get("evidence") or {}
        assert rb_ev.get("write_held_peak", 0) >= 1, f"no writes were held at the gateway during rollback: {rb_ev}"
        time.sleep(0.8)

        for w in workers:
            w.stop_evt.set()
        for w in workers:
            w.join(20)
        sampler.stop_evt.set()
        sampler.join(5)

        # 1) Zero client-visible 5xx / disconnect / misroute.
        errors = [e for w in workers for e in w.errors]
        assert not errors, f"client-visible transport errors: {errors[:10]}"
        counts = Counter()
        for w in workers:
            counts.update(w.status_counts())
        bad = {k: v for k, v in counts.items() if k[1] < 0 or
               (k[0] == "write" and k[1] != 201) or (k[0] != "write" and k[1] != 200)}
        assert not bad, f"unexpected statuses (5xx/disconnect/misroute): {bad}\n{stack.gateway_log_tail()}"
        total_writes = sum(w.write_count() for w in workers)
        total_reads = sum(v for k, v in counts.items() if k[0] != "write")
        assert total_writes >= 80, f"too few writes for a meaningful test: {total_writes}"
        assert total_reads >= 120, f"too few reads: {total_reads}"

        # 2) SQL: every write landed exactly once with a distinct idempotency key.
        stats = sql_write_stats(stack.db_path, WRITE_PREFIX)
        assert stats["rows"] == total_writes, (
            f"SQL rows={stats['rows']} != successful writes={total_writes}; "
            f"dups={stats['dup_facts'][:5]} {stack.gateway_log_tail()}")
        assert stats["distinct_keys"] == total_writes, f"duplicate idempotency keys: {stats['dup_keys'][:5]}"
        assert not stats["dup_facts"], f"duplicate facts (replay/double write): {stats['dup_facts'][:5]}"

        # 3) Data written before switch and after rollback is readable (posted-rollback read).
        all_facts = [f for w in workers for f in w.written_facts]
        sample_fact = all_facts[-1].split(" ")[0]
        rs, _, rb_data = gateway_request(
            stack.entry_port, "GET", f"/search?tenant_id={TENANT}&q={sample_fact}&viewer={VIEWER}")
        assert rs == 200 and sample_fact in rb_data.decode(), (rs, rb_data)

        # 4) Idempotent replay across the switch: same key returns 200 noop, no new row.
        w0 = workers[0]
        replay_fact = w0.written_facts[0]
        replay_num = replay_fact.split("-")[-1].split(" ")[0]
        replay_key = f"idem-t1295-w-0-{replay_num}"
        rp_st, rp_body = gateway_json(
            stack.entry_port, "POST", "/memories", _memory_body(replay_fact, replay_key))
        assert rp_st == 200 and rp_body.get("status") == "idempotent_noop", (rp_st, rp_body)
        stats_after = sql_write_stats(stack.db_path, WRITE_PREFIX)
        assert stats_after["rows"] == stats["rows"], "idempotent replay added a row"

        # 5) Single-writer sampling: never two writers, ownership blue -> green -> blue.
        samples, violations = sampler.snapshot()
        assert not violations, f"double-writer observed: {violations[:5]}"
        assert any(b and not g for b, g in samples), "never observed blue as writer"
        assert any(g and not b for b, g in samples), "never observed green as writer"
        assert samples[-1] == (True, False), f"final writer ownership is not blue: {samples[-1]}"
        assert len(samples) >= 20, f"too few sampler observations: {len(samples)}"

        # 6) Durable state reflects the rollback with write coordination evidence.
        state = stack.ctl.status()["state"]
        assert state["phase"] == "rolled_back" and state["active_slot"] == "blue", state
        assert state["last_switch"]["kind"] == "rollback"
        assert state["last_switch"].get("write_held_peak", 0) >= 1
        blue_health = _kernel_health(stack.blue_port)
        assert blue_health["writer_role"] == "standby_promoted" and blue_health["write_mode"] == "read_write"
        assert blue_health["writer_lease_held"] is True
        stack.green.wait(timeout=8)
        assert stack.green.poll() is not None, "previous active green should be stopped after rollback drain"
    finally:
        stack.close()


def test_slow_write_body_across_switch_waits_for_inflight_write(tmp_path, binaries):
    stack = RealStack(tmp_path, binaries)
    try:
        fact = f"{WRITE_PREFIX}slow-body-inflight"
        body = json.dumps(_memory_body(fact, "idem-t1295-slow-body")).encode()
        sock, rest = open_partial_write(stack.entry_port, body)
        time.sleep(0.3)  # let the gateway dispatch the half-sent write to blue

        sw_box: dict = {}
        sw_thread = threading.Thread(
            target=run_in_thread, args=(sw_box, "v",
                lambda: stack.ctl.switch("green", "v2-new", drain_ms=4000, handoff_ms=5000, timeout=25)))
        sw_thread.start()
        wait_switch_phase(stack.ctl, "switching", 5.0, sw_box)
        time.sleep(0.4)
        # The switch must still be waiting: old writer must NOT be quiesced
        # while a write is in flight.
        assert sw_thread.is_alive(), f"switch did not wait for the in-flight write: {sw_box.get('v')}"
        bh = _kernel_health(stack.blue_port)
        assert bh["write_mode"] == "read_write" and bh["writer_lease_held"] is True, bh

        st, resp_body = finish_partial_write(sock, rest)
        assert st == 201, f"slow write body status={st} body={resp_body!r}"
        sw_thread.join(20)
        assert "v" in sw_box, "switch did not return after the slow write finished"
        sw_st, sw_body, _ = sw_box["v"]
        assert sw_st == 200 and sw_body.get("switched") is True, f"{sw_st} {sw_body}\n{stack.gateway_log_tail()}"
        assert sw_body.get("old_stopped") is True, sw_body

        # Later write goes to the new writer and both rows exist exactly once.
        post_fact = f"{WRITE_PREFIX}after-slow-switch"
        ws, wb = gateway_json(stack.entry_port, "POST", "/memories",
                              _memory_body(post_fact, "idem-t1295-after-slow"))
        assert ws == 201, (ws, wb)
        stats = sql_write_stats(stack.db_path, WRITE_PREFIX)
        assert stats["rows"] == 2, stats
        assert facts_only(stats) == {fact, post_fact}
        g1 = _kernel_health(stack.green_port)
        assert g1["write_mode"] == "read_write" and g1["writer_lease_held"] is True and g1["writer_role"] == "standby_promoted", g1
        b1 = _kernel_health(stack.blue_port) if stack.blue.poll() is None else None
        assert b1 is None, "old blue process should have been stopped after drain"
    finally:
        stack.close()


def run_in_thread(box: dict, key: str, fn):
    """Run fn in the current thread and store its result or exception in box[key]."""
    try:
        box[key] = fn()
    except Exception as exc:  # noqa: BLE001
        box["exc"] = f"{type(exc).__name__}: {exc}"


def wait_switch_phase(ctl: GatewayControl, phase: str = "switching", timeout: float = 5.0,
                      thread_box: dict | None = None):
    """Wait until the control plane reports the given switch/rollback phase.

    The write gate is closed right after the state enters "switching", so
    once this returns the handoff window is guaranteed to be open.
    """
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        if thread_box and thread_box.get("exc"):
            raise AssertionError(f"control call failed: {thread_box['exc']}")
        try:
            st = ctl.status()["state"]
            last = st.get("phase")
            if last == phase:
                return
        except Exception as exc:  # pragma: no cover - diagnostic only
            last = exc
        time.sleep(0.01)
    extra = f"; thread exc={thread_box.get('exc')}" if thread_box else ""
    raise AssertionError(f"control plane never reached phase {phase!r}: last={last!r}{extra}")


def facts_only(stats: dict) -> set:
    # sql_write_stats returns facts as full fact strings.
    return set(stats["facts"])


def test_queue_full_hold_timeout_and_cancel_fail_explicitly(tmp_path, binaries):
    stack = RealStack(tmp_path, binaries, write_hold_timeout="500ms", write_max_queued=2)
    try:
        blocker_fact = f"{WRITE_PREFIX}blocker-inflight"
        blocker_body = json.dumps(_memory_body(blocker_fact, "idem-t1295-blocker")).encode()
        sock, rest = open_partial_write(stack.entry_port, blocker_body)
        time.sleep(0.3)

        sw_box: dict = {}
        sw_thread = threading.Thread(
            target=run_in_thread, args=(sw_box, "v",
                lambda: stack.ctl.switch("green", "v2-new", drain_ms=4000, handoff_ms=4000, timeout=30)))
        sw_thread.start()
        wait_switch_phase(stack.ctl, "switching", 5.0, sw_box)
        time.sleep(0.05)  # gate is now closed and waiting on the blocker write

        overflow_fact = f"{WRITE_PREFIX}overflow"
        held_state: dict = {}

        def held_write(name: str):
            t0 = time.time()
            st, body = gateway_json(stack.entry_port, "POST", "/memories",
                                    _memory_body(f"{WRITE_PREFIX}{name}", f"idem-t1295-{name}"), timeout=15)
            held_state[name] = (st, body, time.time() - t0)

        held_threads = []
        for name in ("held-a", "held-b"):
            t = threading.Thread(target=held_write, args=(name,))
            t.start()
            held_threads.append(t)
        time.sleep(0.12)
        # Both queued writes must still be waiting (not answered with 5xx yet).
        assert not held_state, f"held writes returned early: {held_state}"

        t0 = time.time()
        of_st, of_body = gateway_json(stack.entry_port, "POST", "/memories",
                                      _memory_body(overflow_fact, "idem-t1295-overflow"), timeout=10)
        of_elapsed = time.time() - t0
        assert of_st == 503 and of_body.get("code") == "E_WRITE_HANDOFF_QUEUE_FULL", (of_st, of_body)
        assert of_elapsed < 2.0, f"queue-full response was not bounded: {of_elapsed:.2f}s"

        # Client cancels a held write (full request sent, then the socket is closed).
        cancel_sock = socket.create_connection(("127.0.0.1", stack.entry_port), timeout=10)
        cancel_body = json.dumps(_memory_body(f"{WRITE_PREFIX}canceled", "idem-t1295-canceled")).encode()
        cancel_sock.sendall((
            f"POST /memories HTTP/1.1\r\nHost: 127.0.0.1:{stack.entry_port}\r\n"
            f"Authorization: Bearer {AGENT_TOKEN}\r\nContent-Type: application/json\r\n"
            f"Content-Length: {len(cancel_body)}\r\nConnection: close\r\n\r\n"
        ).encode() + cancel_body)
        time.sleep(0.12)
        cancel_sock.close()

        # The two queued writes hit the bounded hold timeout (504, explicit).
        for t in held_threads:
            t.join(10)
        for name in ("held-a", "held-b"):
            assert name in held_state, f"{name} did not return"
            st, body, elapsed = held_state[name]
            assert st == 504 and body.get("code") == "E_WRITE_HANDOFF_TIMEOUT", (name, st, body)
            assert 0.3 <= elapsed < 3.0, f"{name} hold timeout not bounded: {elapsed:.2f}s"

        # Finish the blocker: the switch now completes normally.
        bst, bbody = finish_partial_write(sock, rest)
        assert bst == 201, (bst, bbody)
        sw_thread.join(25)
        assert "v" in sw_box, "switch did not return"
        sw_st, sw_body, _ = sw_box["v"]
        assert sw_st == 200 and sw_body.get("switched") is True, f"{sw_st} {sw_body}\n{stack.gateway_log_tail()}"
        assert sw_body.get("traffic_changed") is True

        # After the switch the gateway accepts writes normally again.
        ok_fact = f"{WRITE_PREFIX}after-bounds"
        ws, wb = gateway_json(stack.entry_port, "POST", "/memories",
                              _memory_body(ok_fact, "idem-t1295-after-bounds"))
        assert ws == 201, (ws, wb)
        time.sleep(0.2)

        stats = sql_write_stats(stack.db_path, WRITE_PREFIX)
        assert stats["rows"] == 2, f"failed/held/canceled writes must not be persisted: {stats}"
        assert facts_only(stats) == {blocker_fact, ok_fact}, stats["facts"]
        for absent in (overflow_fact, f"{WRITE_PREFIX}held-a", f"{WRITE_PREFIX}held-b", f"{WRITE_PREFIX}canceled"):
            assert absent not in stats["facts"], f"{absent} must not have been dispatched upstream"
    finally:
        stack.close()


def test_write_drain_timeout_aborts_before_quiesce_and_keeps_old_writable(tmp_path, binaries):
    stack = RealStack(tmp_path, binaries)
    try:
        blocker_fact = f"{WRITE_PREFIX}stuck-blocker"
        blocker_body = json.dumps(_memory_body(blocker_fact, "idem-t1295-stuck")).encode()
        sock, rest = open_partial_write(stack.entry_port, blocker_body)
        time.sleep(0.3)

        sw_box: dict = {}
        sw_thread = threading.Thread(
            target=run_in_thread, args=(sw_box, "v",
                lambda: stack.ctl.switch("green", "v2-new", drain_ms=3000, handoff_ms=700, timeout=20)))
        sw_thread.start()
        wait_switch_phase(stack.ctl, "switching", 5.0, sw_box)
        time.sleep(0.05)  # gate closed, waiting on the stuck write

        held_box: dict = {}
        held_thread = threading.Thread(
            target=lambda: held_box.__setitem__(
                "v", gateway_json(stack.entry_port, "POST", "/memories",
                                  _memory_body(f"{WRITE_PREFIX}held-across-abort", "idem-t1295-held-abort"))))
        held_thread.start()
        time.sleep(0.1)

        sw_thread.join(15)
        assert "v" in sw_box, "switch with stuck write did not return"
        sw_st, sw_body, _ = sw_box["v"]
        assert sw_st == 504 and sw_body.get("code") == "E_WRITE_DRAIN_TIMEOUT", (sw_st, sw_body)
        assert sw_body.get("traffic_changed") is False, sw_body
        # Old writer was never quiesced: still active, writable, single writer.
        bh = _kernel_health(stack.blue_port)
        gh = _kernel_health(stack.green_port)
        assert bh["write_mode"] == "read_write" and bh["writer_lease_held"] is True and bh["writer_role"] == "active", bh
        assert gh["write_mode"] == "read_only" and gh["writer_lease_held"] is False and gh["writer_role"] == "standby_read_only", gh
        state = stack.ctl.status()["state"]
        assert state["phase"] == "failed" and state["active_slot"] == "blue", state
        assert "write_drain_ms" in state["last_switch"], state["last_switch"]

        # The write held during the aborted handoff is released to the old writer.
        held_thread.join(10)
        assert "v" in held_box, "held write did not return after aborted switch"
        hst, hbody = held_box["v"]
        assert hst == 201, (hst, hbody)

        bst, bbody = finish_partial_write(sock, rest)
        assert bst == 201, (bst, bbody)

        # The old writer is still healthy: a later switch succeeds.
        sw2_st, sw2_body, _ = stack.ctl.switch("green", "v2-new", drain_ms=3000, handoff_ms=5000, timeout=20)
        assert sw2_st == 200 and sw2_body.get("switched") is True, f"{sw2_st} {sw2_body}\n{stack.gateway_log_tail()}"
        g1 = _kernel_health(stack.green_port)
        assert g1["write_mode"] == "read_write" and g1["writer_lease_held"] is True, g1
        assert stack.blue.poll() is not None, "old blue should be stopped after the successful switch"

        stats = sql_write_stats(stack.db_path, WRITE_PREFIX)
        assert stats["rows"] == 2 and facts_only(stats) == {
            blocker_fact, f"{WRITE_PREFIX}held-across-abort"}, stats
    finally:
        stack.close()


def test_precheck_failure_rollback_target_auth_and_generation_unchanged(tmp_path, binaries):
    stack = RealStack(tmp_path, binaries)
    try:
        # Wrong candidate version: precheck refuses before any write gate/quiesce.
        st, body, _ = stack.ctl.switch("green", "v3-wrong", drain_ms=1000, handoff_ms=1000, timeout=10)
        assert st == 409, (st, body)
        bh = _kernel_health(stack.blue_port)
        assert bh["write_mode"] == "read_write" and bh["writer_lease_held"] is True, bh
        state = stack.ctl.status()["state"]
        assert state["active_slot"] == "blue" and state["phase"] == "failed", state

        # Writes keep working after the refused precheck.
        ws, wb = gateway_json(stack.entry_port, "POST", "/memories",
                              _memory_body(f"{WRITE_PREFIX}after-precheck-fail", "idem-t1295-precheck"))
        assert ws == 201, (ws, wb)

        # Wrong generation on the control plane is refused without touching state.
        gen = state["generation"]
        wg_st, wg_body, _ = stack.ctl.call(
            "POST", "/control/v1/switch",
            {"slot": "green", "expected_version": "v2-new", "drain_timeout_ms": 1000, "handoff_timeout_ms": 1000},
            op="op-sw-wronggen", gen=gen + 7)
        assert wg_st == 409, (wg_st, wg_body)
        assert "generation" in json.dumps(wg_body).lower() or "E_GENERATION" in str(wg_body), wg_body

        # Control plane without token is refused; agent data plane without token is 401.
        noauth_st, _, _ = stack.ctl.call("GET", "/control/v1/status", token=None)
        assert noauth_st == 401, noauth_st
        na_st, _, na_body = gateway_request(
            stack.entry_port, "GET", f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}", token=None)
        assert na_st == 401, (na_st, na_body)

        # Tenant scoping on the data plane is unchanged: a tenant's write is
        # visible to its own tenant and not to another tenant.
        ts_fact = f"{WRITE_PREFIX}tenant-scope"
        ts_st, ts_body = gateway_json(stack.entry_port, "POST", "/memories",
                                      _memory_body(ts_fact, "idem-t1295-tenant-scope"))
        assert ts_st == 201, (ts_st, ts_body)
        own_st, _, own_data = gateway_request(
            stack.entry_port, "GET", f"/search?tenant_id={TENANT}&q={ts_fact}&viewer={VIEWER}")
        assert own_st == 200 and ts_fact in own_data.decode(), (own_st, own_data)
        other_st, _, other_data = gateway_request(
            stack.entry_port, "GET", f"/search?tenant_id=tenant-other&q={ts_fact}&viewer={VIEWER}")
        assert other_st == 200 and json.loads(other_data.decode()) == [], (other_st, other_data)

        # Switch to green, then stop blue and refuse rollback to the dead target.
        sw_st, sw_body, _ = stack.ctl.switch("green", "v2-new", drain_ms=3000, handoff_ms=5000, timeout=20)
        assert sw_st == 200 and sw_body.get("switched") is True, (sw_st, sw_body)
        assert stack.blue.poll() is not None
        rb_st, rb_body, _ = stack.ctl.rollback(timeout=10)
        assert rb_st == 409, (rb_st, rb_body)
        gh = _kernel_health(stack.green_port)
        assert gh["write_mode"] == "read_write" and gh["writer_lease_held"] is True, gh
        state2 = stack.ctl.status()["state"]
        assert state2["active_slot"] == "green", state2
        ws2, wb2 = gateway_json(stack.entry_port, "POST", "/memories",
                                _memory_body(f"{WRITE_PREFIX}after-bad-rollback", "idem-t1295-bad-rb"))
        assert ws2 == 201, (ws2, wb2)

        stats = sql_write_stats(stack.db_path, WRITE_PREFIX)
        assert stats["rows"] == 3 and not stats["dup_facts"], stats
    finally:
        stack.close()