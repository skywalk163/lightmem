#!/usr/bin/env python3
"""Isolated long-running blue/green soak harness for lightmem (T-1324).

Builds the real lightmem-gateway + real lightmem-kernel binaries (old/new build
versions) from this tree and runs them on temporary loopback ports with a
temporary SQLite profile under a temporary work directory.  It never touches
production data, production ports, or production credentials.

While the soak runs:
  * N keep-alive workers continuously issue mixed traffic: searches, recalls,
    fresh idempotent-key writes and idempotent replays of previously written
    keys (same key + same body -> 200 idempotent_noop).
  * Every --switch-every seconds the harness performs the next transition:
    blue->green switch, then green->blue rollback, alternating until the soak
    duration elapses.  The target slot is (re)started as a promotable standby
    before each transition.
  * A single-writer sampler probes the candidate slot first and the current
    slot second (so a single probe cannot create a false double-writer) and
    records every moment where both slots claim read_write + lease held.
  * A resource sampler records the gateway process RSS / thread count / fd
    count.  The soak evidence records start / peak / end values.
  * After the traffic stops the harness verifies the SQLite row count against
    the number of successful fresh writes, distinct idempotency keys, duplicate
    facts, sentinel readability, and that production-like paths were untouched.

Evidence JSON fields (required by the task card):
  duration_s, workers, total_requests, raw_5xx, disconnects, misroutes,
  single_writer_violations, switch_count, rollback_count, rss_start,
  rss_peak, rss_end, fd_start, fd_peak, fd_end, threads_start, threads_peak,
  threads_end, final_rows, idempotency_dups, limitations

Exit code: 0 when the verdict is GO, 1 when NO-GO (criteria failed) or the
harness itself failed to run.  Use --json to print the evidence JSON on stdout
(progress/diagnostics go to stderr).
"""

from __future__ import annotations

import argparse
import http.client
import json
import os
import platform
import shutil
import signal
import socket
import sqlite3
import subprocess
import sys
import tempfile
import threading
import time
import urllib.parse
import uuid
from collections import Counter
from pathlib import Path

REPO_ROOT = Path(__file__).resolve().parents[1]
KERNEL_DIR = REPO_ROOT / "kernel"
AGENT_TOKEN = "agent-probe-token-0123456789"
CONTROL_TOKEN = "control-token-0123456789"
TENANT = "tenant-a"
VIEWER = "u1"
SENTINEL_QUERY = "sentinel-memory"
WRITE_PREFIX = "t1324-soak-"
KERNEL_OLD_VERSION = "v1-old"
KERNEL_NEW_VERSION = "v2-new"

# Windows 没有 SIGUSR1/SIGUSR2/SIGHUP/SIGQUIT：按平台可用信号构造集合，
# 仅 POSIX 会在 preexec_fn 里用它做 pthread_sigmask 解屏蔽（见 _spawn 调用处）。
_CHILD_UNBLOCK = {
    getattr(signal, name)
    for name in ("SIGTERM", "SIGUSR2", "SIGUSR1", "SIGINT", "SIGHUP", "SIGQUIT")
    if hasattr(signal, name)
}


def log(msg: str) -> None:
    print(f"[soak {time.strftime('%H:%M:%S')}] {msg}", file=sys.stderr, flush=True)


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
        "/usr/local/go/bin/go",
    ):
        if cand and os.path.exists(cand):
            return cand
    return None


def go_version(go: str | None) -> str | None:
    if not go:
        return None
    try:
        res = subprocess.run([go, "version"], capture_output=True, text=True, timeout=15)
        return res.stdout.strip() or None
    except Exception:
        return None


def build_binary(go: str, out_dir: Path, name: str, pkg: str, ldflags: str = "") -> Path:
    target = out_dir / name
    cmd = [go, "build"]
    if ldflags:
        cmd += ["-ldflags", ldflags]
    cmd += ["-o", str(target), pkg]
    env = dict(os.environ)
    env["PATH"] = os.path.dirname(go) + os.pathsep + env.get("PATH", "")
    res = subprocess.run(cmd, cwd=KERNEL_DIR, env=env, capture_output=True, text=True, timeout=600)
    if res.returncode != 0:
        raise RuntimeError(f"go build {pkg} failed:\n{res.stdout}\n{res.stderr}")
    return target


def build_binaries(bin_dir: Path) -> dict:
    go = find_go()
    if not go:
        raise RuntimeError("go toolchain not found in PATH; cannot build isolated binaries")
    bin_dir.mkdir(parents=True, exist_ok=True)
    log(f"building binaries with {go_version(go)} into {bin_dir}")
    gateway = build_binary(go, bin_dir, "lightmem-gateway", "./cmd/lightmem-gateway")
    kernel_old = build_binary(go, bin_dir, "kernel-old", "./cmd/lightmem-kernel",
                              "-X github.com/lightmem/kernel.BuildVersion=" + KERNEL_OLD_VERSION)
    kernel_new = build_binary(go, bin_dir, "kernel-new", "./cmd/lightmem-kernel",
                              "-X github.com/lightmem/kernel.BuildVersion=" + KERNEL_NEW_VERSION)
    return {"gateway": gateway, "kernel_old": kernel_old, "kernel_new": kernel_new}


def binaries_from_dir(bin_dir: Path) -> dict:
    out = {
        "gateway": bin_dir / "lightmem-gateway",
        "kernel_old": bin_dir / "kernel-old",
        "kernel_new": bin_dir / "kernel-new",
    }
    for name, p in out.items():
        if not p.exists() or not os.access(p, os.X_OK):
            raise RuntimeError(f"missing executable binary {name}: {p}")
    return out


# ---------------------------------------------------------------------------
# HTTP helpers
# ---------------------------------------------------------------------------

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
                    token: str | None = AGENT_TOKEN, timeout: float = 20.0):
    headers = {}
    raw = None
    if body is not None:
        raw = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    return http_call("127.0.0.1", port, method, path, raw, headers, timeout)


def gateway_json(port: int, method: str, path: str, body: dict | None = None,
                 token: str | None = AGENT_TOKEN, timeout: float = 20.0):
    st, _, data = gateway_request(port, method, path, body, token, timeout)
    try:
        payload = json.loads(data.decode()) if data else {}
    except Exception:
        payload = {"_raw": data.decode(errors="replace")}
    return st, payload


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


def gateway_control_call(port: int, method: str, path: str, body: dict | None = None,
                         op: str | None = None, gen: int | None = None,
                         token: str | None = CONTROL_TOKEN, timeout: float = 30.0):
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
    status, hdrs, data = http_call("127.0.0.1", port, method, path, raw, headers, timeout)
    try:
        payload = json.loads(data.decode()) if data else {}
    except Exception:
        payload = {"_raw": data.decode(errors="replace")}
    return status, payload, hdrs


class GatewayControl:
    def __init__(self, port: int):
        self.port = port

    def status(self, retries: int = 400):
        # Load() takes the state flock non-blocking and answers 409 E_BUSY while
        # another control operation briefly holds it; retry instead of failing.
        for _ in range(retries):
            st, body, _ = gateway_control_call(self.port, "GET", "/control/v1/status", timeout=5)
            if st == 200:
                return body
            if st == 409 and body.get("code") == "E_BUSY":
                time.sleep(0.01)
                continue
            raise RuntimeError(f"status failed: {st} {body}")
        raise RuntimeError("status stayed busy (E_BUSY)")

    def takeover(self, slot: str, expected_version: str):
        state = self.status()["state"]
        op = f"op-take-{uuid.uuid4().hex[:8]}"
        return gateway_control_call(
            self.port, "POST", "/control/v1/takeover",
            {"slot": slot, "expected_version": expected_version, "confirm_maintenance_window": True},
            op=op, gen=state["generation"])

    def switch(self, slot: str, expected_version: str, drain_ms: int, handoff_ms: int,
               timeout: float = 30.0):
        state = self.status()["state"]
        op = f"op-sw-{uuid.uuid4().hex[:8]}"
        return gateway_control_call(
            self.port, "POST", "/control/v1/switch",
            {"slot": slot, "expected_version": expected_version,
             "drain_timeout_ms": drain_ms, "handoff_timeout_ms": handoff_ms},
            op=op, gen=state["generation"], timeout=timeout)

    def rollback(self, timeout: float = 30.0):
        state = self.status()["state"]
        op = f"op-rb-{uuid.uuid4().hex[:8]}"
        return gateway_control_call(
            self.port, "POST", "/control/v1/rollback", {}, op=op,
            gen=state["generation"], timeout=timeout)


# ---------------------------------------------------------------------------
# Kernel helpers
# ---------------------------------------------------------------------------

def kernel_health(port: int, timeout: float = 1.0) -> dict:
    st, _, data = http_call("127.0.0.1", port, "GET", "/healthz", timeout=timeout)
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


def copy_solo_profile(work_dir: Path) -> tuple[Path, Path]:
    raw = (REPO_ROOT / "profiles" / "lims-solo.profile.yaml").read_text(encoding="utf-8")
    db_path = work_dir / "data" / "lims.sqlite"
    archive = work_dir / "data" / "archive"
    (work_dir / "data").mkdir(parents=True, exist_ok=True)
    archive.mkdir(parents=True, exist_ok=True)
    text = raw.replace("./data/lims.sqlite", str(db_path))
    text = text.replace("./data/archive/", str(archive) + os.sep)
    profile = work_dir / "solo.profile.yaml"
    profile.write_text(text, encoding="utf-8")
    os.chmod(profile, 0o600)
    return profile, db_path


def kernel_env(tokens_file: Path) -> dict:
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
    raise RuntimeError(f"kernel on {port} not healthy: last={last}")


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


# ---------------------------------------------------------------------------
# Process resource sampling (portable across macOS / FreeBSD / Linux)
# ---------------------------------------------------------------------------

def read_rss_kb(pid: int) -> int | None:
    try:
        res = subprocess.run(["ps", "-o", "rss=", "-p", str(pid)],
                             capture_output=True, text=True, timeout=5)
        val = res.stdout.strip().split()
        return int(val[0]) if val and val[0].isdigit() else None
    except Exception:
        return None


def read_threads(pid: int) -> int | None:
    # Linux: /proc/<pid>/status Threads:
    try:
        status = Path(f"/proc/{pid}/status")
        if status.exists():
            for line in status.read_text().splitlines():
                if line.startswith("Threads:"):
                    return int(line.split()[1])
    except Exception:
        pass
    sysname = platform.system()
    try:
        if sysname == "Darwin":
            res = subprocess.run(["ps", "-M", "-p", str(pid)], capture_output=True, text=True, timeout=5)
            lines = [ln for ln in res.stdout.splitlines() if ln.strip()]
            # first line is the header
            return max(0, len(lines) - 1) if lines else None
        # FreeBSD & other POSIX: ps -H lists threads as if processes
        res = subprocess.run(["ps", "-H", "-p", str(pid)], capture_output=True, text=True, timeout=5)
        lines = [ln for ln in res.stdout.splitlines() if ln.strip()]
        return max(0, len(lines) - 1) if lines else None
    except Exception:
        return None


def read_fds(pid: int) -> int | None:
    proc_fd = Path(f"/proc/{pid}/fd")
    try:
        if proc_fd.is_dir():
            return len(os.listdir(proc_fd))
    except Exception:
        pass
    # macOS / FreeBSD: lsof -Fn prints one line per fd starting with 'f'
    lsof = shutil.which("lsof") or "/usr/sbin/lsof"
    try:
        if os.path.exists(lsof):
            res = subprocess.run([lsof, "-nP", "-p", str(pid), "-Fn"],
                                 capture_output=True, text=True, timeout=10)
            if res.returncode == 0 and res.stdout:
                return sum(1 for ln in res.stdout.splitlines() if ln.startswith("f"))
    except Exception:
        pass
    # FreeBSD base fallback: procstat -f
    procstat = shutil.which("procstat")
    try:
        if procstat:
            res = subprocess.run([procstat, "-f", str(pid)],
                                 capture_output=True, text=True, timeout=10)
            if res.returncode == 0:
                lines = [ln for ln in res.stdout.splitlines() if ln.strip()]
                return max(0, len(lines) - 1)
    except Exception:
        pass
    return None


def sample_resources(pid: int, with_fd: bool = True) -> dict:
    return {
        "rss_kb": read_rss_kb(pid),
        "threads": read_threads(pid),
        "fds": read_fds(pid) if with_fd else None,
    }


class ResourceSampler(threading.Thread):
    """Samples the gateway process RSS / threads / fds until stopped."""

    def __init__(self, pid: int, interval: float = 0.5, fd_every: float = 4.0):
        super().__init__(daemon=True)
        self.pid = pid
        self.interval = interval
        self.fd_every = fd_every
        self.stop_evt = threading.Event()
        self.rss: list[int] = []
        self.threads: list[int] = []
        self.fds: list[int] = []
        self.samples = 0
        self.lock = threading.Lock()

    def run(self):
        last_fd = 0.0
        while not self.stop_evt.is_set():
            with_fd = (time.time() - last_fd) >= self.fd_every or not self.fds
            s = sample_resources(self.pid, with_fd=with_fd)
            with self.lock:
                if s["rss_kb"] is not None:
                    self.rss.append(s["rss_kb"])
                if s["threads"] is not None:
                    self.threads.append(s["threads"])
                if with_fd and s["fds"] is not None:
                    self.fds.append(s["fds"])
                    last_fd = time.time()
                self.samples += 1
            self.stop_evt.wait(self.interval)

    def snapshot(self) -> dict:
        with self.lock:
            return {
                "rss": list(self.rss),
                "threads": list(self.threads),
                "fds": list(self.fds),
                "samples": self.samples,
            }


# ---------------------------------------------------------------------------
# Stack under test
# ---------------------------------------------------------------------------

class SoakStack:
    def __init__(self, work_dir: Path, binaries: dict, args):
        self.work_dir = work_dir
        self.binaries = binaries
        self.args = args
        self.profile, self.db_path = copy_solo_profile(work_dir)
        self.tokens_file = work_dir / "agent-tokens.json"
        self.tokens_file.write_text(json.dumps({
            AGENT_TOKEN: {"agent_id": "t1324-soak", "user_id": "u1", "tenant_id": TENANT}
        }), encoding="utf-8")
        os.chmod(self.tokens_file, 0o600)
        self.env = kernel_env(self.tokens_file)
        self.lease = work_dir / "writer.lock"
        self.blue_port = free_port()
        self.green_port = free_port()
        self.entry_port = free_port()
        self.control_port = free_port()
        self.blue_pid_file = work_dir / "blue.pid"
        self.green_pid_file = work_dir / "green.pid"
        self.logs = []
        self.blue = None
        self.green = None
        self.gateway_proc = None
        self.gw_log = None
        self.ctl = None
        self.active = "blue"
        self.active_lock = threading.Lock()
        self.state_events = 0

    # -- kernel lifecycle ---------------------------------------------------
    def _write_pid(self, path: Path, pid: int):
        path.write_text(str(pid) + "\n")
        os.chmod(path, 0o600)

    def _start_kernel(self, slot: str, role: str) -> None:
        binary = self.binaries["kernel_old"] if slot == "blue" else self.binaries["kernel_new"]
        port = self.blue_port if slot == "blue" else self.green_port
        pid_file = self.blue_pid_file if slot == "blue" else self.green_pid_file
        log_path = self.work_dir / f"{slot}-kernel.log"
        logf = open(log_path, "ab")
        self.logs.append(logf)
        proc = subprocess.Popen(
            [str(binary), "-profile", str(self.profile), "-listen", f"127.0.0.1:{port}",
             "-embedder", "hash", "-shutdown-timeout", "2s",
             "-writer-role", role, "-writer-lease-file", str(self.lease)],
            stdout=logf, stderr=logf, env=self.env,
            preexec_fn=_unblock_child_signals if hasattr(signal, "pthread_sigmask") else None)
        self._write_pid(pid_file, proc.pid)
        if slot == "blue":
            self.blue = proc
        else:
            self.green = proc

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

    def start_initial(self) -> None:
        self._start_kernel("blue", "active")
        self._wait_role("blue", "active")
        self._start_kernel("green", "standby")
        self._wait_role("green", "standby")
        self._seed_sentinel()
        self._start_gateway()
        st, body, _ = self.ctl.takeover("blue", KERNEL_OLD_VERSION)
        if st != 200:
            raise RuntimeError(f"initial takeover failed: {st} {body}")
        self.active = "blue"

    def _seed_sentinel(self) -> None:
        st, _, body = http_call(
            "127.0.0.1", self.blue_port, "POST", "/memories",
            json.dumps(_memory_body(f"{SENTINEL_QUERY} t1324 soak sentinel")).encode(),
            {"Content-Type": "application/json", "Authorization": f"Bearer {AGENT_TOKEN}"},
            timeout=5)
        if st not in (200, 201):
            raise RuntimeError(f"seed sentinel failed: {st} {body!r}")

    def _start_gateway(self) -> None:
        control_token_file = self.work_dir / "control.token"
        control_token_file.write_text(CONTROL_TOKEN + "\n", encoding="utf-8")
        os.chmod(control_token_file, 0o600)
        probe_token_file = self.work_dir / "probe.token"
        probe_token_file.write_text(AGENT_TOKEN + "\n", encoding="utf-8")
        os.chmod(probe_token_file, 0o600)
        state_dir = self.work_dir / "gw-state"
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
            "--drain-timeout", f"{self.args.drain_ms}ms",
            "--handoff-timeout", f"{self.args.handoff_ms}ms",
            "--stop-timeout", f"{self.args.stop_ms}ms",
            "--write-hold-timeout", self.args.write_hold_timeout,
            "--write-max-queued", str(self.args.write_max_queued),
        ]
        gw_log_path = self.work_dir / "gateway.log"
        self.gw_log = open(gw_log_path, "wb")
        self.logs.append(self.gw_log)
        self._gw_log_path = gw_log_path
        self.gateway_proc = subprocess.Popen(
            args, stdout=self.gw_log, stderr=self.gw_log,
            preexec_fn=_unblock_child_signals if hasattr(signal, "pthread_sigmask") else None)
        self.ctl = GatewayControl(self.control_port)
        deadline = time.time() + 12
        while time.time() < deadline:
            if self.gateway_proc.poll() is not None:
                raise RuntimeError("gateway exited early: " + gw_log_path.read_text(errors="replace"))
            try:
                if gateway_control_call(self.control_port, "GET", "/control/v1/status", timeout=1)[0] == 200:
                    return
            except Exception:
                pass
            time.sleep(0.05)
        raise RuntimeError("gateway control endpoint did not become ready")

    def gateway_log_tail(self, n: int = 3000) -> str:
        try:
            return self._gw_log_path.read_text(errors="replace")[-n:]
        except Exception:
            return ""

    def ensure_standby(self, slot: str) -> None:
        """Make sure the target slot runs the right binary as a promotable standby."""
        port = self.blue_port if slot == "blue" else self.green_port
        version = KERNEL_OLD_VERSION if slot == "blue" else KERNEL_NEW_VERSION
        proc = self.blue if slot == "blue" else self.green
        if proc is not None and proc.poll() is None:
            try:
                h = kernel_health(port)
                if (h.get("version") == version and h.get("write_mode") == "read_only"
                        and h.get("writer_role") == "standby_read_only"
                        and h.get("writer_lease_held") is False):
                    return
            except Exception:
                pass
            terminate_proc(proc)
            if slot == "blue":
                self.blue = None
            else:
                self.green = None
        self._start_kernel(slot, "standby")
        self._wait_role(slot, "standby")

    def switch_to_green(self) -> dict:
        self.ensure_standby("green")
        st, body, _ = self.ctl.switch("green", KERNEL_NEW_VERSION,
                                      self.args.drain_ms, self.args.handoff_ms,
                                      timeout=self.args.switch_timeout)
        ok = st == 200 and body.get("switched") is True
        if ok:
            with self.active_lock:
                self.active = "green"
            if self.blue is not None:
                try:
                    self.blue.wait(timeout=8)
                except Exception:
                    pass
        else:
            raise RuntimeError(f"switch to green failed: HTTP {st} {body}")
        return {"kind": "switch", "from": "blue", "to": "green", "status": st,
                "switched": body.get("switched"), "traffic_changed": body.get("traffic_changed"),
                "old_stopped": body.get("old_stopped"),
                "evidence": body.get("evidence")}

    def rollback_to_blue(self) -> dict:
        self.ensure_standby("blue")
        st, body, _ = self.ctl.rollback(timeout=self.args.switch_timeout)
        ok = st == 200 and body.get("rolled_back") is True
        if ok:
            with self.active_lock:
                self.active = "blue"
            if self.green is not None:
                try:
                    self.green.wait(timeout=8)
                except Exception:
                    pass
        else:
            raise RuntimeError(f"rollback to blue failed: HTTP {st} {body}")
        return {"kind": "rollback", "from": "green", "to": "blue", "status": st,
                "rolled_back": body.get("rolled_back"),
                "traffic_changed": body.get("traffic_changed"),
                "old_stopped": body.get("old_stopped"), "target_slot": body.get("target_slot"),
                "evidence": body.get("evidence")}

    def close(self) -> None:
        for proc in (self.gateway_proc, self.blue, self.green):
            terminate_proc(proc)
        for logf in self.logs:
            try:
                logf.close()
            except Exception:
                pass


# ---------------------------------------------------------------------------
# Traffic
# ---------------------------------------------------------------------------

class TrafficWorker(threading.Thread):
    """Keep-alive worker issuing mixed reads, fresh writes and idempotent replays."""

    CYCLE = ["search", "fresh_write", "recall", "search", "idem_write",
             "recall", "fresh_write", "search"]

    def __init__(self, port: int, wid: int, op_delay: float):
        super().__init__(daemon=True)
        self.port = port
        self.wid = wid
        self.op_delay = op_delay
        self.stop_evt = threading.Event()
        self.conn: http.client.HTTPConnection | None = None
        self.results: list[tuple[str, int]] = []
        self.errors: list[str] = []
        self.written: list[tuple[str, str]] = []  # (fact, idem_key) with 201
        self.seq = 0
        self.lock = threading.Lock()

    def _request(self, method: str, path: str, body: bytes | None, headers: dict) -> tuple[int, bytes]:
        if self.conn is None:
            self.conn = http.client.HTTPConnection("127.0.0.1", self.port, timeout=25)
        try:
            self.conn.request(method, path, body=body, headers=headers)
            resp = self.conn.getresponse()
            data = resp.read()
            return resp.status, data
        except Exception:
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
        fact = f"{WRITE_PREFIX}{self.wid}-{n} soak fact payload unique"
        key = f"idem-t1324-w-{self.wid}-{n}"
        return fact, key

    def run(self):
        auth = {"Authorization": f"Bearer {AGENT_TOKEN}"}
        i = 0
        while not self.stop_evt.is_set():
            kind = self.CYCLE[i % len(self.CYCLE)]
            i += 1
            if kind == "idem_write" and not self.written:
                kind = "fresh_write"
            try:
                if kind == "fresh_write":
                    fact, key = self._next_write()
                    raw = json.dumps(_memory_body(fact, key)).encode()
                    st, _ = self._request("POST", "/memories", raw,
                                          {"Content-Type": "application/json", **auth})
                    if st == 201:
                        with self.lock:
                            self.written.append((fact, key))
                    self.results.append(("fresh_write", st))
                elif kind == "idem_write":
                    with self.lock:
                        fact, key = self.written[(i * 7) % len(self.written)]
                    raw = json.dumps(_memory_body(fact, key)).encode()
                    st, data = self._request("POST", "/memories", raw,
                                             {"Content-Type": "application/json", **auth})
                    try:
                        payload = json.loads(data.decode()) if data else {}
                    except Exception:
                        payload = {}
                    # Expect an explicit idempotent noop; anything else is misrouted.
                    if st == 200 and payload.get("status") == "idempotent_noop":
                        self.results.append(("idem_write", 200))
                    else:
                        self.results.append(("idem_write", st if st != 200 else 0))
                elif kind == "search":
                    q = SENTINEL_QUERY if i % 2 == 0 else WRITE_PREFIX
                    path = (f"/search?tenant_id={TENANT}&q={urllib.parse.quote(q)}"
                            f"&viewer={VIEWER}")
                    st, _ = self._request("GET", path, None, auth)
                    self.results.append(("search", st))
                else:
                    raw = json.dumps({"tenant_id": TENANT, "user_id": "u1",
                                      "text": SENTINEL_QUERY, "top_k": 3}).encode()
                    st, _ = self._request("POST", "/tools/memory/recall", raw,
                                          {"Content-Type": "application/json", **auth})
                    self.results.append(("recall", st))
            except Exception as exc:
                with self.lock:
                    self.errors.append(f"worker{self.wid} {kind}: {type(exc).__name__}: {exc}")
                self.results.append((kind, -1))
            if self.op_delay > 0:
                self.stop_evt.wait(self.op_delay)
        if self.conn is not None:
            try:
                self.conn.close()
            except Exception:
                pass


# ---------------------------------------------------------------------------
# Single-writer sampler
# ---------------------------------------------------------------------------

class SingleWriterSampler(threading.Thread):
    """Probes the candidate slot first, the current slot second, every interval."""

    def __init__(self, stack: SoakStack, interval: float = 0.02):
        super().__init__(daemon=True)
        self.stack = stack
        self.interval = interval
        self.stop_evt = threading.Event()
        self.samples: list[tuple[bool, bool]] = []  # (candidate_writer, current_writer)
        self.violations: list[str] = []
        self.read_errors = 0
        self.saw_blue_writer = False
        self.saw_green_writer = False
        self.both_lease_true = 0
        self.both_bg_enabled = 0
        self.both_write_rw = 0
        self.lock = threading.Lock()

    def run(self):
        while not self.stop_evt.is_set():
            with self.stack.active_lock:
                active = self.stack.active
            cand_slot = "green" if active == "blue" else "blue"
            cand_port = self.stack.green_port if cand_slot == "green" else self.stack.blue_port
            cur_port = self.stack.blue_port if cand_slot == "green" else self.stack.green_port
            cw, ch = writer_state(cand_port)
            ow, oh = writer_state(cur_port)
            cur_slot = "blue" if cand_slot == "green" else "green"
            with self.lock:
                if cw is None or ow is None:
                    self.read_errors += 1
                else:
                    self.samples.append((cw, ow))
                    if (ch or {}).get("write_mode") == "read_write":
                        if cand_slot == "blue":
                            self.saw_blue_writer = True
                        else:
                            self.saw_green_writer = True
                    if (oh or {}).get("write_mode") == "read_write":
                        if cur_slot == "blue":
                            self.saw_blue_writer = True
                        else:
                            self.saw_green_writer = True
                    if cw and ow:
                        self.both_write_rw += 1
                        if (ch or {}).get("writer_lease_held") and (oh or {}).get("writer_lease_held"):
                            self.both_lease_true += 1
                        if (ch or {}).get("background_tasks") == "enabled" and (oh or {}).get("background_tasks") == "enabled":
                            self.both_bg_enabled += 1
                        self.violations.append(
                            f"candidate({cand_slot})="
                            f"{(ch or {}).get('writer_role')}/{(ch or {}).get('write_mode')}/"
                            f"{(ch or {}).get('writer_lease_held')} "
                            f"current({cur_slot})="
                            f"{(oh or {}).get('writer_role')}/{(oh or {}).get('write_mode')}/"
                            f"{(oh or {}).get('writer_lease_held')}")
            self.stop_evt.wait(self.interval)

    def snapshot(self) -> dict:
        with self.lock:
            return {
                "samples": len(self.samples),
                "valid_samples": len(self.samples),
                "violations": len(self.violations),
                "violation_examples": self.violations[:5],
                "both_lease_true": self.both_lease_true,
                "both_bg_enabled": self.both_bg_enabled,
                "both_write_mode_rw": self.both_write_rw,
                "read_errors": self.read_errors,
                "saw_blue_writer": self.saw_blue_writer,
                "saw_green_writer": self.saw_green_writer,
            }


# ---------------------------------------------------------------------------
# SQLite verification
# ---------------------------------------------------------------------------

def sql_soak_stats(db_path: Path) -> dict:
    con = sqlite3.connect(str(db_path), timeout=10)
    try:
        rows = con.execute("SELECT memory_id, data FROM memories").fetchall()
    finally:
        con.close()
    facts = Counter()
    keys = Counter()
    rows_with_prefix = 0
    for _mid, data in rows:
        try:
            m = json.loads(data)
        except Exception:
            continue
        fact = str(m.get("fact", ""))
        if not fact.startswith(WRITE_PREFIX):
            continue
        rows_with_prefix += 1
        facts[fact] += 1
        key = str(m.get("idempotency_key", ""))
        if key:
            keys[key] += 1
    dup_facts = {f: c for f, c in facts.items() if c > 1}
    dup_keys = {k: c for k, c in keys.items() if c > 1}
    row_dups = rows_with_prefix - len(keys) if keys else 0
    fact_dups = sum(c - 1 for c in facts.values() if c > 1)
    return {
        "rows": rows_with_prefix,
        "distinct_facts": len(facts),
        "distinct_keys": len(keys),
        "dup_facts_count": len(dup_facts),
        "dup_keys_count": len(dup_keys),
        "duplicate_rows": max(0, row_dups),
        "idempotency_dups": max(0, row_dups) + fact_dups,
    }


# ---------------------------------------------------------------------------
# Evidence evaluation
# ---------------------------------------------------------------------------

# T-1344：计划切换次数口径（与 docs/plans/lightmem-bluegreen-soak-results.md 一致）。
# soak 每 switch_every 秒做一次周期切换（第 1 次 switch blue→green、第 2 次 rollback、
# 交替）；计划 tick 数 = floor(soak_seconds_requested / switch_every_s)（T-1324 300s/15s
# = 20 次 10+10、T-1325 3600s/30s = 120 次各约 60，均与该公式吻合）。
def planned_transition_counts(ev: dict) -> dict:
    try:
        soak_s = float(ev.get("soak_seconds_requested"))
        every = float(ev.get("switch_every_s"))
    except (TypeError, ValueError):
        return {"total": None, "switch": None, "rollback": None}
    if soak_s <= 0 or every <= 0:
        return {"total": None, "switch": None, "rollback": None}
    total = int(soak_s // every)
    return {"total": total, "switch": (total + 1) // 2, "rollback": total // 2}


def evaluate_evidence(ev: dict) -> tuple[str, list[str]]:
    failures: list[str] = []
    if ev.get("raw_5xx", 1) != 0:
        failures.append(f"raw_5xx={ev.get('raw_5xx')} (expected 0)")
    if ev.get("disconnects", 1) != 0:
        failures.append(f"disconnects={ev.get('disconnects')} (expected 0)")
    if ev.get("misroutes", 1) != 0:
        failures.append(f"misroutes={ev.get('misroutes')} (expected 0)")
    if ev.get("single_writer_violations", 1) != 0:
        failures.append(f"single_writer_violations={ev.get('single_writer_violations')} (expected 0)")
    if ev.get("switch_count", 0) < 1:
        failures.append(f"switch_count={ev.get('switch_count')} (expected >= 1)")
    if ev.get("rollback_count", 0) < 1:
        failures.append(f"rollback_count={ev.get('rollback_count')} (expected >= 1)")
    # T-1344 anti-proof anchor: transition_errors criterion -- BEGIN
    terrs = ev.get("transition_errors") or []
    if terrs:
        failures.append(
            f"transition_errors={len(terrs)} (expected 0): {str(terrs[0])[:200]}")
    # T-1344 anti-proof anchor: transition_errors criterion -- END
    # T-1344：计划切换次数达成率（不放松：switch/rollback 必须达到计划值）。
    planned = planned_transition_counts(ev)
    if planned["total"] is not None:
        if ev.get("switch_count", 0) < planned["switch"]:
            failures.append(
                f"switch_count={ev.get('switch_count')} < planned_switch_count={planned['switch']} "
                f"(planned_transitions={planned['total']})")
        if ev.get("rollback_count", 0) < planned["rollback"]:
            failures.append(
                f"rollback_count={ev.get('rollback_count')} < planned_rollback_count="
                f"{planned['rollback']} (planned_transitions={planned['total']})")
    if ev.get("final_rows") != ev.get("expected_rows"):
        failures.append(f"final_rows={ev.get('final_rows')} != expected_rows={ev.get('expected_rows')}")
    if ev.get("idempotency_dups", 1) != 0:
        failures.append(f"idempotency_dups={ev.get('idempotency_dups')} (expected 0)")
    if ev.get("total_requests", 0) <= 0:
        failures.append("total_requests=0 (no traffic)")
    # No sustained fd/thread leak trend: end may not exceed start by more than
    # max(8, 50% of start); peak is informational.
    for name in ("fd", "threads"):
        start, end = ev.get(f"{name}_start"), ev.get(f"{name}_end")
        if start is None or end is None:
            failures.append(f"{name} sampling unavailable (start={start} end={end})")
            continue
        limit = max(8, int(start * 0.5))
        if end - start > limit:
            failures.append(f"{name} leak trend: start={start} end={end} delta={end - start} > {limit}")
    if ev.get("isolation_baseline", {}).get("production_touched", True):
        failures.append("production_touched is not false")
    prod = ev.get("production_baseline")
    if prod is not None and prod.get("unchanged") is not True:
        failures.append("production baseline changed during soak (production_baseline.unchanged != true)")
    if ev.get("sentinel_readable_after") is not True:
        failures.append("sentinel not readable after soak")
    return ("GO" if not failures else "NO-GO"), failures


def run_prod_probe(cmd: str | None) -> dict | None:
    """Run a read-only probe command and capture rc/stdout for before/after compare."""
    if not cmd:
        return None
    try:
        res = subprocess.run(cmd, shell=True, capture_output=True, text=True, timeout=60)
        return {"rc": res.returncode, "stdout": res.stdout.strip(),
                "stdout_sha256": __import__("hashlib").sha256(res.stdout.encode()).hexdigest()}
    except Exception as exc:  # noqa: BLE001
        return {"rc": -1, "error": f"{type(exc).__name__}: {exc}"}


# T-1344：只读 prod probe 输出的规范形/比对口径（T-1325 教训）。
#   * ports 行：丢弃 loopback 监听（127.0.0.0/8、::1、localhost）——soak 自身临时
#     gateway 只绑 127.0.0.1:ephemeral，不能再被算成生产变化；
#   * procs 行：只保留可执行路径前缀 PROD_BIN_PREFIX（/usr/local/lightmem/）的生产进程，
#     临时 work-dir / 其它用户的 eval 进程不计（与 scripts/lightmem_prod_probe.sh 同口径）；
#   * 其余行按 key=value 原样比对；多值行按 ';' 排序后比较，保证 before/after 确定性。
PROD_BIN_PREFIX = "/usr/local/lightmem/"


def _is_loopback_addr(addr: str) -> bool:
    a = (addr or "").strip()
    if not a:
        return True
    host = a
    if host.startswith("["):
        end = host.find("]")
        host = host[1:end] if end > 0 else host
    else:
        head, sep, _tail = host.rpartition(":")
        if sep:
            host = head
    h = host.strip().lower()
    return (h in ("localhost", "::1", "0:0:0:0:0:0:0:1", "::ffff:127.0.0.1")
            or h.startswith("127."))


def normalize_prod_probe_stdout(stdout: str) -> dict[str, str]:
    """把只读 prod probe 的 key=value 输出解析成前后可比对的规范形（T-1344）。"""
    raw: dict[str, list[str]] = {}
    for line in (stdout or "").splitlines():
        line = line.strip()
        if not line or "=" not in line:
            continue
        k, v = line.split("=", 1)
        raw.setdefault(k.strip(), []).append(v.strip())
    out: dict[str, str] = {}
    for k, vals in raw.items():
        v = vals[-1] if len(vals) == 1 else ";".join(vals)
        if k == "ports":
            keep = []
            for ent in v.split(";"):
                ent = ent.strip()
                if not ent:
                    continue
                parts = ent.split()
                addr = parts[-1] if parts else ""
                if _is_loopback_addr(addr):
                    continue
                keep.append(ent)
            v = ";".join(sorted(keep))
        elif k == "procs":
            keep = []
            for ent in v.split(";"):
                ent = ent.strip()
                if not ent:
                    continue
                bits = ent.split(":", 2)  # user:pid:exe_path（新旧探针同口径）
                exe = bits[2] if len(bits) == 3 else ""
                if exe.startswith(PROD_BIN_PREFIX):
                    keep.append(ent)
            v = ";".join(sorted(keep))
        else:
            v = v.strip()
        out[k] = v
    return out


def compare_prod_probe(before: dict | None, after: dict | None) -> dict:
    """比较 prod probe before/after（T-1344）：两侧 rc==0 且规范化后逐字段一致才算 unchanged。

    返回 {"unchanged", "changed_fields", "normalized_before", "normalized_after"}；
    changed_fields 列出不一致的 key（rc / 字段名），供 evidence 留痕与 failures 输出。
    """
    res = {"unchanged": False, "changed_fields": [],
           "normalized_before": {}, "normalized_after": {}}
    if not isinstance(before, dict) or not isinstance(after, dict):
        res["changed_fields"] = ["probe_missing"]
        return res
    changed: list[str] = []
    if before.get("rc") != 0 or after.get("rc") != 0:
        changed.append("rc")
    nb = normalize_prod_probe_stdout(before.get("stdout", ""))
    na = normalize_prod_probe_stdout(after.get("stdout", ""))
    res["normalized_before"], res["normalized_after"] = nb, na
    changed += sorted(k for k in set(nb) | set(na) if nb.get(k) != na.get(k))
    res["changed_fields"] = changed
    res["unchanged"] = bool(before.get("rc") == 0 and after.get("rc") == 0 and not changed)
    return res


# ---------------------------------------------------------------------------
# Main soak flow
# ---------------------------------------------------------------------------

def collect_isolation_snapshot() -> dict:
    """Stats production-like paths (if present) to prove they were untouched."""
    paths = [
        REPO_ROOT / "data" / "lims.sqlite",
        Path("/usr/local/lightmem"),
    ]
    snap = {}
    for p in paths:
        try:
            st = p.stat()
            snap[str(p)] = {"exists": True, "size": st.st_size, "mtime_ns": st.st_mtime_ns}
        except FileNotFoundError:
            snap[str(p)] = {"exists": False}
        except Exception as exc:
            snap[str(p)] = {"exists": None, "error": str(exc)}
    return snap


def run_soak(args) -> dict:
    started_at = time.time()
    planned = planned_transition_counts({
        "soak_seconds_requested": args.soak_seconds,
        "switch_every_s": args.switch_every,
    })
    work_dir = Path(args.work_dir) if args.work_dir else Path(tempfile.mkdtemp(prefix="lims-soak-"))
    work_dir.mkdir(parents=True, exist_ok=True)
    os.chmod(work_dir, 0o700)

    if args.bin_dir:
        binaries = binaries_from_dir(Path(args.bin_dir))
        go_ver = None
    else:
        binaries = build_binaries(work_dir / "bin")
        go_ver = go_version(find_go())

    baseline_before = collect_isolation_snapshot()
    prod_before = run_prod_probe(args.prod_probe_cmd)
    stack = SoakStack(work_dir, binaries, args)
    workers: list[TrafficWorker] = []
    sampler = None
    res_sampler = None
    stop_events = threading.Event()
    transitions: list[dict] = []
    transition_errors: list[str] = []
    switch_count = 0
    rollback_count = 0
    duration_s = 0.0
    final_sentinel_ok = False
    sql_stats = {"rows": 0, "distinct_facts": 0, "distinct_keys": 0,
                 "dup_facts_count": 0, "dup_keys_count": 0,
                 "duplicate_rows": 0, "idempotency_dups": 0}
    total_requests = 0
    raw_5xx = 0
    disconnects = 0
    misroutes = 0
    raw_status_counts: Counter = Counter()
    op_counts: Counter = Counter()
    fresh_ok = 0
    idem_ok = 0
    idem_bad = 0
    resources = {"start": {}, "peak": {}, "end": {}}

    try:
        stack.start_initial()
        gw_pid = stack.gateway_proc.pid
        log(f"stack ready: entry={stack.entry_port} blue={stack.blue_port} green={stack.green_port} "
            f"control={stack.control_port} work_dir={work_dir}")

        # Warm up traffic for a moment before taking the "start" sample so the
        # process has established its baseline fds/threads.
        workers = [TrafficWorker(stack.entry_port, i, args.op_delay_ms / 1000.0)
                   for i in range(args.workers)]
        for w in workers:
            w.start()
        time.sleep(0.5)

        resources["start"] = sample_resources(gw_pid, with_fd=True)
        res_sampler = ResourceSampler(gw_pid, interval=0.5, fd_every=4.0)
        res_sampler.start()
        sampler = SingleWriterSampler(stack)
        sampler.start()

        traffic_start = time.time()

        def transition_loop():
            nonlocal switch_count, rollback_count
            next_at = traffic_start + args.switch_every
            while not stop_events.is_set():
                wait = next_at - time.time()
                if wait > 0 and stop_events.wait(wait):
                    break
                if stop_events.is_set():
                    break
                with stack.active_lock:
                    active = stack.active
                t0 = time.time()
                try:
                    if active == "blue":
                        rec = stack.switch_to_green()
                        switch_count += 1
                    else:
                        rec = stack.rollback_to_blue()
                        rollback_count += 1
                    rec["duration_s"] = round(time.time() - t0, 3)
                    rec["at_s"] = round(t0 - traffic_start, 3)
                    if args.compact_transitions:
                        evd = rec.get("evidence") or {}
                        rec["evidence"] = {
                            k: evd.get(k) for k in (
                                "kind", "from_slot", "to_slot", "data_identity", "duration_ms",
                                "write_held_peak", "write_drain_ms", "drain_ms", "drain_inflight",
                                "old_stopped")
                            if k in evd
                        }
                        rec["evidence"]["all_checks_ok"] = all(
                            c.get("ok") is True for c in (evd.get("checks") or [])) if evd.get("checks") else None
                    transitions.append(rec)
                    log(f"transition {rec['kind']} -> {rec['to']} ok in {rec['duration_s']}s "
                        f"(switch_count={switch_count}, rollback_count={rollback_count})")
                except Exception as exc:  # noqa: BLE001
                    msg = f"{type(exc).__name__}: {exc}"
                    transition_errors.append(msg)
                    transitions.append({"kind": "error", "at_s": round(t0 - traffic_start, 3),
                                        "error": msg})
                    log(f"transition FAILED: {msg}")
                # schedule next tick relative to this tick's planned time so the
                # period stays close to --switch-every even with slow transitions
                missed = int((time.time() - next_at) // args.switch_every) + 1
                next_at = next_at + missed * args.switch_every

        t_thread = threading.Thread(target=transition_loop, daemon=True)
        t_thread.start()

        # Run for the requested soak duration.
        # T-1344：给整周期边界 tick（next_at == deadline）留一点收尾宽限，确保
        # floor(soak_seconds/switch_every) 次计划切换都真正触发（消除秒级竞态导致的
        # 计划达成率抖动）；宽限 < switch_every，不会多触发下一个 tick。
        deadline = traffic_start + args.soak_seconds
        boundary_grace = min(0.5, max(0.05, args.switch_every * 0.1))
        stop_at = deadline + boundary_grace
        while time.time() < stop_at:
            time.sleep(min(1.0, max(0.05, stop_at - time.time())))
        duration_s = time.time() - traffic_start
        stop_events.set()

        for w in workers:
            w.stop_evt.set()
        for w in workers:
            w.join(30)
        t_thread.join(30)
        if sampler is not None:
            sampler.stop_evt.set()
            sampler.join(5)

        # Final resource sample after traffic stopped (processes still alive).
        time.sleep(0.3)
        resources["end"] = sample_resources(gw_pid, with_fd=True)
        if res_sampler is not None:
            res_sampler.stop_evt.set()
            res_sampler.join(5)
            rs = res_sampler.snapshot()
            if rs["rss"]:
                resources["peak"]["rss_kb"] = max(rs["rss"] + [resources["start"].get("rss_kb") or 0])
            if rs["threads"]:
                resources["peak"]["threads"] = max(rs["threads"] + [resources["start"].get("threads") or 0])
            if rs["fds"]:
                resources["peak"]["fds"] = max(rs["fds"] + [resources["start"].get("fds") or 0])

        # Aggregate traffic results.
        for w in workers:
            for kind, st in w.results:
                total_requests += 1
                op_counts[kind] += 1
                if st < 0:
                    disconnects += 1
                    raw_status_counts["disconnect"] += 1
                    continue
                raw_status_counts[str(st)] += 1
                if st >= 500:
                    raw_5xx += 1
                if kind in ("search", "recall"):
                    if st != 200:
                        misroutes += 1
                elif kind == "fresh_write":
                    if st == 201:
                        fresh_ok += 1
                    else:
                        misroutes += 1
                elif kind == "idem_write":
                    if st == 200:
                        idem_ok += 1
                    else:
                        if st == 201:
                            idem_bad += 1
                        misroutes += 1

        # SQLite verification.
        sql_stats = sql_soak_stats(stack.db_path)

        # Sentinel readability after soak.
        rs = gateway_request(
            stack.entry_port, "GET",
            f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}", timeout=10)
        final_sentinel_ok = rs[0] == 200 and SENTINEL_QUERY in rs[2].decode(errors="replace")

        baseline_after = collect_isolation_snapshot()
        production_touched = baseline_before != baseline_after
        prod_after = run_prod_probe(args.prod_probe_cmd)
        production_baseline = None
        if prod_before is not None:
            cmp = compare_prod_probe(prod_before, prod_after)
            production_baseline = {
                "probe_cmd": args.prod_probe_cmd,
                "before": prod_before,
                "after": prod_after,
                "normalized_before": cmp["normalized_before"],
                "normalized_after": cmp["normalized_after"],
                "changed_fields": cmp["changed_fields"],
                "raw_stdout_equal": prod_before.get("stdout") == prod_after.get("stdout"),
                "unchanged": bool(cmp["unchanged"]),
            }

        sampler_snap = sampler.snapshot() if sampler is not None else {
            "samples": 0, "valid_samples": 0, "violations": 0, "violation_examples": [],
            "both_lease_true": 0, "both_bg_enabled": 0, "both_write_mode_rw": 0,
            "read_errors": 0, "saw_blue_writer": False, "saw_green_writer": False}

        start_r = resources["start"]
        peak_r = resources["peak"]
        end_r = resources["end"]
        rss_start = start_r.get("rss_kb")
        rss_peak = peak_r.get("rss_kb", rss_start)
        rss_end = end_r.get("rss_kb")
        fd_start = start_r.get("fds")
        fd_peak = peak_r.get("fds", fd_start)
        fd_end = end_r.get("fds")
        threads_start = start_r.get("threads")
        threads_peak = peak_r.get("threads", threads_start)
        threads_end = end_r.get("threads")

        try:
            commit = subprocess.run(["git", "-C", str(REPO_ROOT), "rev-parse", "HEAD"],
                                    capture_output=True, text=True, timeout=10).stdout.strip()
        except Exception:
            commit = None

        limitations = [
            "isolated temporary SQLite (solo) profile + loopback ephemeral ports; production data/ports/credentials not touched",
            "single host, single gateway instance; multi-active / multi-instance / cross-host load balancing not covered",
            "real binaries built from this tree's current HEAD; old slot is the same source built with version v1-old (build-version stand-in, not a historical release)",
            "load shape: mixed search/recall/fresh write/idempotent replay with per-op delay; not an extreme-concurrency stress test",
            "transitions are scheduled by wall-clock period; the last partial period may not include a transition",
            "resource sampling is the gateway process only (RSS in KB, threads, open fds); kernel processes not sampled here",
            "fd/thread leak criterion: end - start <= max(8, 50% of start); RSS is informational (Go runtime heap growth is expected)",
            "fault injection (bad candidate, DB failure, network jitter, disk full) is out of scope for this soak",
            "evidence is bound to this host/commit/run; rerun after rebuild or upgrade",
        ]

        evidence = {
            "task": "T-1324",
            "generated_at": time.strftime("%Y-%m-%dT%H:%M:%S%z"),
            "host": platform.node(),
            "platform": platform.platform(),
            "python": sys.version.split()[0],
            "go_version": go_ver,
            "repo_commit": commit,
            "command": " ".join(sys.argv),
            "work_dir": str(work_dir),
            "soak_seconds_requested": args.soak_seconds,
            "switch_every_s": args.switch_every,
            "planned_transitions": planned["total"],
            "planned_switch_count": planned["switch"],
            "planned_rollback_count": planned["rollback"],
            "workers": args.workers,
            "op_delay_ms": args.op_delay_ms,
            "duration_s": round(duration_s, 3),
            "total_requests": total_requests,
            "raw_5xx": raw_5xx,
            "disconnects": disconnects,
            "misroutes": misroutes,
            "single_writer_violations": sampler_snap["violations"],
            "switch_count": switch_count,
            "rollback_count": rollback_count,
            "rss_start": rss_start, "rss_peak": rss_peak, "rss_end": rss_end,
            "fd_start": fd_start, "fd_peak": fd_peak, "fd_end": fd_end,
            "threads_start": threads_start, "threads_peak": threads_peak, "threads_end": threads_end,
            "final_rows": sql_stats["rows"],
            "expected_rows": fresh_ok,
            "idempotency_dups": sql_stats["idempotency_dups"],
            "sql_stats": sql_stats,
            "fresh_write_success": fresh_ok,
            "idempotent_replay_noop": idem_ok,
            "idempotent_replay_bad": idem_bad,
            "raw_status_counts": dict(sorted(raw_status_counts.items())),
            "op_counts": dict(sorted(op_counts.items())),
            "transitions": transitions,
            "transition_errors": transition_errors,
            "single_writer_sampling": sampler_snap,
            "sentinel_readable_after": final_sentinel_ok,
            "isolation_baseline": {
                "work_dir": str(work_dir),
                "ports": "loopback ephemeral",
                "production_like_paths_before": baseline_before,
                "production_like_paths_after": baseline_after,
                "production_touched": production_touched,
            },
            "production_baseline": production_baseline,
            "limitations": limitations,
        }
        verdict, failures = evaluate_evidence(evidence)
        evidence["verdict"] = verdict
        evidence["verdict_failures"] = failures
        evidence["elapsed_total_s"] = round(time.time() - started_at, 3)
        return evidence
    finally:
        if sampler is not None:
            sampler.stop_evt.set()
        stop_events.set()
        if res_sampler is not None:
            res_sampler.stop_evt.set()
        for w in workers:
            w.stop_evt.set()
        stack.close()
        if not args.keep_work_dir:
            shutil.rmtree(work_dir, ignore_errors=True)
        else:
            log(f"kept work dir: {work_dir}")


def parse_args(argv=None):
    p = argparse.ArgumentParser(description="Isolated lightmem blue/green soak acceptance (T-1324)")
    p.add_argument("--soak-seconds", type=float, default=60.0,
                   help="traffic duration in seconds (default 60, supports >= 3600)")
    p.add_argument("--workers", type=int, default=12, help="keep-alive traffic workers (default 12)")
    p.add_argument("--switch-every", type=float, default=15.0,
                   help="seconds between alternating switch/rollback transitions (default 15)")
    p.add_argument("--op-delay-ms", type=float, default=50.0,
                   help="per-worker delay between operations in ms (default 50)")
    p.add_argument("--json", action="store_true", help="print evidence JSON on stdout")
    p.add_argument("--out", default=None, help="write evidence JSON to this path")
    p.add_argument("--bin-dir", default=None,
                   help="directory with prebuilt lightmem-gateway/kernel-old/kernel-new (skips build)")
    p.add_argument("--work-dir", default=None, help="work directory (default: tempfile.mkdtemp)")
    p.add_argument("--keep-work-dir", action="store_true", help="do not delete the work directory")
    p.add_argument("--drain-ms", type=int, default=5000)
    p.add_argument("--handoff-ms", type=int, default=8000)
    p.add_argument("--stop-ms", type=int, default=5000)
    p.add_argument("--switch-timeout", type=float, default=30.0)
    p.add_argument("--write-hold-timeout", default="15s")
    p.add_argument("--write-max-queued", type=int, default=256)
    p.add_argument("--prod-probe-cmd", default=None,
                   help="optional read-only shell probe run before and after the soak; evidence records "
                        "before/after output and requires them to be identical (production untouched)")
    p.add_argument("--compact-transitions", action="store_true",
                   help="store only key transition evidence fields instead of full control responses")
    return p.parse_args(argv)


def main(argv=None) -> int:
    args = parse_args(argv)
    try:
        evidence = run_soak(args)
    except Exception as exc:  # noqa: BLE001
        log(f"FATAL: {type(exc).__name__}: {exc}")
        return 2
    if args.out:
        Path(args.out).parent.mkdir(parents=True, exist_ok=True)
        Path(args.out).write_text(json.dumps(evidence, ensure_ascii=False, indent=2) + "\n",
                                  encoding="utf-8")
    if args.json:
        print(json.dumps(evidence, ensure_ascii=False, indent=2))
    else:
        summary = {k: evidence.get(k) for k in (
            "duration_s", "workers", "total_requests", "raw_5xx", "disconnects", "misroutes",
            "single_writer_violations", "switch_count", "rollback_count",
            "planned_transitions", "planned_switch_count", "planned_rollback_count",
            "transition_errors", "final_rows", "expected_rows", "idempotency_dups",
            "verdict", "verdict_failures")}
        print(json.dumps(summary, ensure_ascii=False, indent=2))
    return 0 if evidence.get("verdict") == "GO" else 1


if __name__ == "__main__":
    sys.exit(main())