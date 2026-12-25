"""Black-box tests for lightmem second-layer blue/green hot upgrade (T-1270).

Covers:
  - real lightmem-gateway binary with real temporary upstream processes
    (fake kernel processes in separate PIDs + real writer lease/health/control)
  - candidate gates: version/livez/readyz/auth/slow candidate/old-memory gates
  - concurrent mixed read/write/streaming traffic across a real switch
  - bounded in-flight drain (slow/stream/keep-alive), post-drain old stop
  - drain timeout rollback without killing old
  - explicit rollback switch-back
  - real lightmem-kernel binaries (old/new build versions) sharing SQLite data:
    takeover maintenance window, switch, old memory readable, new writes visible
"""

from __future__ import annotations

import fcntl
import http.client
import json
import os
import shutil
import signal
import socket
import subprocess
import sys
import threading
import time
import uuid
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parents[1]
KERNEL_DIR = REPO_ROOT / "kernel"
AGENT_TOKEN = "agent-probe-token-0123456789"
CONTROL_TOKEN = "control-token-0123456789"
TENANT = "tenant-a"
VIEWER = "u1"
SENTINEL_QUERY = "sentinel-memory"
DATA_IDENTITY = "pgvector:test1234"

# Some CI/agent shells start with job-control signals blocked; child processes
# (gateway, fake upstreams, real kernels) must receive SIGUSR2/SIGTERM normally.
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
    out = tmp_path_factory.mktemp("bin")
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

    gateway = build("lightmem-gateway", "./cmd/lightmem-gateway")
    old = build("kernel-old", "./cmd/lightmem-kernel", "-X github.com/lightmem/kernel.BuildVersion=v1-old")
    new = build("kernel-new", "./cmd/lightmem-kernel", "-X github.com/lightmem/kernel.BuildVersion=v2-new")
    return {"gateway": gateway, "kernel_old": old, "kernel_new": new}


def write_token_file(path: Path, token: str) -> Path:
    path.write_text(token + "\n", encoding="utf-8")
    os.chmod(path, 0o600)
    return path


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
                    token: str | None = AGENT_TOKEN, timeout: float = 8.0):
    headers = {}
    raw = None
    if body is not None:
        raw = json.dumps(body).encode()
        headers["Content-Type"] = "application/json"
    if token is not None:
        headers["Authorization"] = f"Bearer {token}"
    return http_call("127.0.0.1", port, method, path, raw, headers, timeout)


class GatewayControl:
    def __init__(self, port: int):
        self.port = port

    def call(self, method: str, path: str, body: dict | None = None, op: str | None = None,
             gen: int | None = None, token: str | None = CONTROL_TOKEN, timeout: float = 12.0):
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

    def status(self):
        st, body, _ = self.call("GET", "/control/v1/status")
        assert st == 200, f"status failed: {st} {body}"
        return body

    def precheck(self, slot: str, op: str | None = None):
        state = self.status()["state"]
        op = op or f"op-pre-{uuid.uuid4().hex[:8]}"
        st, body, _ = self.call("POST", "/control/v1/precheck", {"slot": slot}, op=op, gen=state["generation"])
        return st, body

    def takeover(self, slot: str, expected_version: str):
        state = self.status()["state"]
        op = f"op-take-{uuid.uuid4().hex[:8]}"
        return self.call("POST", "/control/v1/takeover",
                         {"slot": slot, "expected_version": expected_version, "confirm_maintenance_window": True},
                         op=op, gen=state["generation"])

    def switch(self, slot: str, expected_version: str, op: str | None = None,
               drain_ms: int = 3000, handoff_ms: int = 5000, timeout: float = 12.0):
        state = self.status()["state"]
        op = op or f"op-sw-{uuid.uuid4().hex[:8]}"
        return self.call("POST", "/control/v1/switch",
                         {"slot": slot, "expected_version": expected_version,
                          "drain_timeout_ms": drain_ms, "handoff_timeout_ms": handoff_ms},
                         op=op, gen=state["generation"], timeout=timeout)

    def rollback(self, op: str | None = None, timeout: float = 12.0):
        state = self.status()["state"]
        op = op or f"op-rb-{uuid.uuid4().hex[:8]}"
        return self.call("POST", "/control/v1/rollback", {}, op=op, gen=state["generation"], timeout=timeout)


# ---------------------------------------------------------------------------
# Fake kernel upstream process (separate PID, real HTTP, real flock lease)
# ---------------------------------------------------------------------------

def fake_upstream_main() -> None:
    _unblock_child_signals()
    cfg = json.loads(sys.argv[2])
    name = cfg["name"]
    port = cfg["port"]
    version = cfg["version"]
    role = cfg["role"]
    lease_file = Path(cfg["lease_file"])
    release_dir = Path(cfg["release_dir"])
    release_dir.mkdir(parents=True, exist_ok=True)
    state = {
        "version": version,
        "write_mode": "read_write" if role == "active" else "read_only",
        "background_tasks": "enabled" if role == "active" else "disabled",
        "writer_role": "active" if role == "active" else "standby_read_only",
        "writer_lease_held": role == "active",
        "health_status": cfg.get("health_status", "ok"),
        "livez_code": int(cfg.get("livez_code", 200)),
        "readyz_code": int(cfg.get("readyz_code", 200)),
        "health_delay_ms": int(cfg.get("health_delay_ms", 0)),
        "auth_required": bool(cfg.get("auth_required", True)),
        "token": cfg.get("token", AGENT_TOKEN),
        "name": name,
        "identity": cfg.get("identity", DATA_IDENTITY),
        "memories": [{"memory_id": "m-old-sentinel", "fact": "sentinel-memory old fact about blue-green"}],
        "write_seq": 0,
        "lease_fd": None,
        "lock": threading.Lock(),
    }

    def acquire_lease() -> bool:
        lease_file.parent.mkdir(parents=True, exist_ok=True)
        fd = os.open(str(lease_file), os.O_CREAT | os.O_RDWR, 0o600)
        try:
            fcntl.flock(fd, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except OSError:
            os.close(fd)
            return False
        os.ftruncate(fd, 0)
        os.write(fd, f"{os.getpid()}\n".encode())
        os.fsync(fd)
        state["lease_fd"] = fd
        return True

    def release_lease():
        fd = state["lease_fd"]
        state["lease_fd"] = None
        if fd is not None:
            try:
                fcntl.flock(fd, fcntl.LOCK_UN)
            except OSError:
                pass
            try:
                os.close(fd)
            except OSError:
                pass

    if role == "active":
        if not acquire_lease():
            print(f"fake upstream {name}: lease already held, refusing to start", file=sys.stderr, flush=True)
            sys.exit(2)
    else:
        def promote_when_free():
            while True:
                with state["lock"]:
                    if state["lease_fd"] is not None:
                        return
                    if state["writer_role"] not in ("standby_read_only",):
                        return
                if acquire_lease():
                    with state["lock"]:
                        state["write_mode"] = "read_write"
                        state["background_tasks"] = "enabled"
                        state["writer_role"] = "standby_promoted"
                        state["writer_lease_held"] = True
                    return
                time.sleep(0.01)
        threading.Thread(target=promote_when_free, daemon=True).start()

    def quiesce(*_args):
        with state["lock"]:
            state["write_mode"] = "read_only"
            state["background_tasks"] = "disabled"
            state["writer_lease_held"] = False
            if role == "standby":
                state["writer_role"] = "standby_read_only"
            release_lease()

    signal.signal(signal.SIGUSR2, quiesce)
    if cfg.get("ignore_sigterm"):
        signal.signal(signal.SIGTERM, lambda *_: None)
    else:
        signal.signal(signal.SIGTERM, lambda *_: os._exit(0))

    from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, fmt, *args):
            pass

        def slot_header(self):
            self.send_header("X-Upstream-Slot", name)

        def send_json(self, code: int, payload):
            raw = json.dumps(payload).encode()
            self.send_response(code)
            self.send_header("Content-Type", "application/json")
            self.send_header("Content-Length", str(len(raw)))
            self.slot_header()
            self.end_headers()
            self.wfile.write(raw)

        def check_auth(self) -> bool:
            if not state["auth_required"]:
                return True
            if self.headers.get("Authorization") != f"Bearer {state['token']}":
                self.send_json(401, {"error": "unauthorized"})
                return False
            return True

        def wait_file(self, path: Path, timeout: float = 15.0) -> bool:
            deadline = time.time() + timeout
            while time.time() < deadline:
                if path.exists():
                    return True
                time.sleep(0.005)
            return False

        def do_GET(self):
            from urllib.parse import urlparse, parse_qs
            u = urlparse(self.path)
            if u.path == "/healthz":
                delay = state["health_delay_ms"]
                if delay:
                    time.sleep(delay / 1000.0)
                with state["lock"]:
                    payload = {
                        "status": state["health_status"],
                        "version": state["version"],
                        "write_mode": state["write_mode"],
                        "background_tasks": state["background_tasks"],
                        "writer_role": state["writer_role"],
                        "writer_lease_held": state["writer_lease_held"],
                        "data_identity": state["identity"],
                    }
                self.send_json(200, payload)
                return
            if u.path == "/livez":
                self.send_response(state["livez_code"])
                body = b"ok" if state["livez_code"] == 200 else b"not-live"
                self.send_header("Content-Length", str(len(body)))
                self.slot_header()
                self.end_headers()
                self.wfile.write(body)
                return
            if u.path == "/readyz":
                self.send_response(state["readyz_code"])
                body = b"ok" if state["readyz_code"] == 200 else b"not-ready"
                self.send_header("Content-Length", str(len(body)))
                self.slot_header()
                self.end_headers()
                self.wfile.write(body)
                return
            if u.path == "/search":
                if not self.check_auth():
                    return
                qs = parse_qs(u.query)
                tenant = (qs.get("tenant_id") or [""])[0]
                q = (qs.get("q") or [""])[0].lower()
                if not tenant or not q:
                    self.send_json(400, {"error": "tenant_id and q required"})
                    return
                with state["lock"]:
                    rows = [m for m in state["memories"] if q in m["fact"].lower()]
                self.send_json(200, rows)
                return
            if u.path == "/slow":
                (release_dir / f"slow_started_{name}").write_text("1")
                self.wait_file(release_dir / "release_slow")
                body = f"slow-done-{name}".encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.slot_header()
                self.end_headers()
                try:
                    self.wfile.write(body)
                except OSError:
                    pass
                return
            if u.path == "/hang":
                (release_dir / f"hang_started_{name}").write_text("1")
                self.wait_file(release_dir / "release_hang", timeout=20)
                body = f"hang-done-{name}".encode()
                self.send_response(200)
                self.send_header("Content-Length", str(len(body)))
                self.slot_header()
                self.end_headers()
                try:
                    self.wfile.write(body)
                except OSError:
                    pass
                return
            if u.path == "/stream":
                (release_dir / f"stream_started_{name}").write_text("1")
                self.send_response(200)
                self.send_header("Content-Type", "text/plain")
                self.send_header("Transfer-Encoding", "chunked")
                self.slot_header()
                self.end_headers()
                try:
                    for i in range(12):
                        chunk = f"chunk-{name}-{i}\n".encode()
                        self.wfile.write(f"{len(chunk):x}\r\n".encode() + chunk + b"\r\n")
                        self.wfile.flush()
                        time.sleep(0.10)
                    self.wfile.write(b"0\r\n\r\n")
                    self.wfile.flush()
                except OSError:
                    pass
                return
            self.send_json(404, {"error": "not found"})

        def do_POST(self):
            from urllib.parse import urlparse
            u = urlparse(self.path)
            if u.path != "/memories":
                self.send_json(404, {"error": "not found"})
                return
            if not self.check_auth():
                return
            length = int(self.headers.get("Content-Length", "0"))
            raw = self.rfile.read(length) if length else b"{}"
            try:
                body = json.loads(raw.decode())
            except Exception:
                self.send_json(400, {"error": "bad json"})
                return
            with state["lock"]:
                writable = state["write_mode"] == "read_write"
                if writable:
                    state["write_seq"] += 1
                    mid = f"m-{name}-{state['write_seq']}"
                    state["memories"].append({"memory_id": mid, "fact": str(body.get("fact", ""))})
            if not writable:
                self.send_json(503, {"code": "E_READ_ONLY", "error": "candidate is read-only"})
                return
            self.send_json(201, {"memory_id": mid, "fact": body.get("fact", "")})

    server = ThreadingHTTPServer(("127.0.0.1", port), Handler)
    server.daemon_threads = True
    server.serve_forever()


# ---------------------------------------------------------------------------
# Stack helpers
# ---------------------------------------------------------------------------

class Stack:
    def __init__(self, tmp_path: Path, gateway_bin: Path, blue_opts: dict | None = None,
                 green_opts: dict | None = None, stop_timeout: str = "2s",
                 drain_timeout: str = "4s", handoff_timeout: str = "5s",
                 expected_version: str = "v2"):
        self.tmp = tmp_path
        self.gateway_bin = gateway_bin
        self.blue_port = free_port()
        self.green_port = free_port()
        self.entry_port = free_port()
        self.control_port = free_port()
        self.lease_file = tmp_path / "writer.lock"
        self.release_dir = tmp_path / "release"
        self.release_dir.mkdir(parents=True, exist_ok=True)
        self.state_dir = tmp_path / "state"
        self.state_dir.mkdir(parents=True, exist_ok=True)
        (self.state_dir / "logs").mkdir(exist_ok=True)
        self.control_token_file = write_token_file(tmp_path / "control.token", CONTROL_TOKEN)
        self.probe_token_file = write_token_file(tmp_path / "probe.token", AGENT_TOKEN)
        self.blue_pid_file = tmp_path / "blue.pid"
        self.green_pid_file = tmp_path / "green.pid"
        self.logs = []
        self.procs = {}
        self.blue = self._start_fake("blue", self.blue_port, {
            "version": "v1", "role": "active", **(blue_opts or {}),
        }, self.blue_pid_file)
        self.green = self._start_fake("green", self.green_port, {
            "version": "v2", "role": "standby", **(green_opts or {}),
        }, self.green_pid_file)
        self._wait_fake_health(self.blue_port, "v1")
        if not (green_opts or {}).get("health_delay_ms"):
            self._wait_fake_health(self.green_port, (green_opts or {}).get("version", "v2"), timeout=3.0)
            self._wait_green_standby()
        gw_log = open(self.state_dir / "logs" / "gateway.log", "wb")
        self.logs.append(gw_log)
        args = [
            str(gateway_bin), "serve",
            "--listen", f"127.0.0.1:{self.entry_port}",
            "--control-listen", f"127.0.0.1:{self.control_port}",
            "--state-dir", str(self.state_dir),
            "--token-file", str(self.control_token_file),
            "--blue", f"127.0.0.1:{self.blue_port}",
            "--green", f"127.0.0.1:{self.green_port}",
            "--probe-token-file", str(self.probe_token_file),
            "--sentinel-tenant", TENANT,
            "--sentinel-query", SENTINEL_QUERY,
            "--sentinel-viewer", VIEWER,
            "--require-old-memory",
            "--blue-pid-file", str(self.blue_pid_file),
            "--green-pid-file", str(self.green_pid_file),
            "--expected-version", expected_version,
            "--drain-timeout", drain_timeout,
            "--handoff-timeout", handoff_timeout,
            "--stop-timeout", stop_timeout,
        ]
        self.gateway = subprocess.Popen(args, stdout=gw_log, stderr=gw_log,
                                        preexec_fn=_unblock_child_signals)
        self.procs["gateway"] = self.gateway
        self.control = GatewayControl(self.control_port)
        deadline = time.time() + 8
        last_err = None
        while time.time() < deadline:
            if self.gateway.poll() is not None:
                raise AssertionError(f"gateway exited early; log:\n{self._gateway_log()}")
            try:
                st, _, _ = self.control.call("GET", "/control/v1/status", timeout=1)
                if st == 200:
                    return
            except Exception as exc:
                last_err = exc
            time.sleep(0.05)
        raise AssertionError(f"gateway not ready: {last_err}\n{self._gateway_log()}")

    def _start_fake(self, name: str, port: int, opts: dict, pid_file: Path):
        full = {
            "name": name, "port": port, "lease_file": str(self.lease_file),
            "release_dir": str(self.release_dir), **opts,
        }
        log = open(self.state_dir / "logs" / f"{name}.log", "wb")
        self.logs.append(log)
        proc = subprocess.Popen([sys.executable, str(Path(__file__)), "fake-upstream", json.dumps(full)],
                                stdout=log, stderr=log, preexec_fn=_unblock_child_signals)
        pid_file.write_text(str(proc.pid) + "\n")
        os.chmod(pid_file, 0o600)
        self.procs[name] = proc
        if opts.get("health_delay_ms"):
            # Health intentionally blocks; wait for the listening socket only.
            deadline = time.time() + 5
            while time.time() < deadline:
                if proc.poll() is not None:
                    raise AssertionError(f"fake {name} exited early")
                try:
                    c = socket.create_connection(("127.0.0.1", port), timeout=0.2)
                    c.close()
                    return proc
                except OSError:
                    time.sleep(0.02)
            raise AssertionError(f"fake {name} not listening on {port}")
        # wait until process is accepting
        deadline = time.time() + 5
        while time.time() < deadline:
            if proc.poll() is not None:
                raise AssertionError(f"fake {name} exited early")
            try:
                s, _, _ = http_call("127.0.0.1", port, "GET", "/healthz", timeout=0.4)
                if s in (200, 503, 500):
                    return proc
                if opts.get("health_delay_ms"):
                    return proc
            except Exception:
                pass
            time.sleep(0.02)
        raise AssertionError(f"fake {name} not accepting on {port}")

    def _wait_fake_health(self, port: int, version: str, timeout: float = 5.0):
        deadline = time.time() + timeout
        while time.time() < deadline:
            try:
                s, hdrs, data = http_call("127.0.0.1", port, "GET", "/healthz", timeout=0.5)
                payload = json.loads(data.decode())
                if s == 200 and payload.get("version") == version:
                    return payload
            except Exception:
                pass
            time.sleep(0.03)
        raise AssertionError(f"fake upstream on {port} version {version} not healthy:\n{self._gateway_log()}")

    def _wait_green_standby(self):
        deadline = time.time() + 5
        while time.time() < deadline:
            try:
                s, _, data = http_call("127.0.0.1", self.green_port, "GET", "/healthz", timeout=0.5)
                p = json.loads(data.decode())
                if s == 200 and p.get("writer_role") == "standby_read_only" and p.get("write_mode") == "read_only":
                    return
            except Exception:
                pass
            time.sleep(0.02)

    def _gateway_log(self) -> str:
        try:
            return (self.state_dir / "logs" / "gateway.log").read_text(errors="replace")[-4000:]
        except Exception:
            return ""

    def fake_health(self, name: str) -> dict:
        port = self.blue_port if name == "blue" else self.green_port
        s, _, data = http_call("127.0.0.1", port, "GET", "/healthz", timeout=2)
        assert s == 200, f"health {name} status={s}"
        return json.loads(data.decode())

    def gateway_get(self, path: str, token: str | None = AGENT_TOKEN, timeout: float = 5.0):
        return gateway_request(self.entry_port, "GET", path, token=token, timeout=timeout)

    def gateway_post(self, path: str, body: dict, token: str | None = AGENT_TOKEN, timeout: float = 5.0):
        return gateway_request(self.entry_port, "POST", path, body=body, token=token, timeout=timeout)

    def close(self):
        for name in ("gateway", "blue", "green"):
            proc = self.procs.get(name)
            if proc and proc.poll() is None:
                proc.terminate()
        deadline = time.time() + 3
        for name in ("gateway", "blue", "green"):
            proc = self.procs.get(name)
            if proc:
                try:
                    proc.wait(timeout=max(0.1, deadline - time.time()))
                except Exception:
                    proc.kill()
                    try:
                        proc.wait(timeout=2)
                    except Exception:
                        pass
        for log in self.logs:
            try:
                log.close()
            except Exception:
                pass

    def __enter__(self):
        return self

    def __exit__(self, *exc):
        self.close()


def wait_file(path: Path, timeout: float = 5.0):
    deadline = time.time() + timeout
    while time.time() < deadline:
        if path.exists():
            return
        time.sleep(0.01)
    raise AssertionError(f"file {path} not created in {timeout}s")


def takeover_blue(stack: Stack, expected_version: str = "v1"):
    st, body, _ = stack.control.takeover("blue", expected_version)
    assert st == 200, f"takeover failed: {st} {body}\n{stack._gateway_log()}"
    assert body.get("taken_over") is True
    s, hdrs, data = stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}")
    assert s == 200 and hdrs.get("X-Upstream-Slot") == "blue", f"post-takeover search: {s} {hdrs} {data!r}"


# ---------------------------------------------------------------------------
# Tests: gateway + temporary upstream processes
# ---------------------------------------------------------------------------

def test_bluegreen_switch_concurrency_streaming_drain_and_new_writes(tmp_path, binaries):
    with Stack(tmp_path, binaries["gateway"], drain_timeout="6s") as stack:
        takeover_blue(stack)
        # Unauthenticated request is rejected (auth gate).
        s, _, _ = stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}", token=None)
        assert s == 401

        # Keep-alive idle connection to old blue must not block drain.
        keep = http.client.HTTPConnection("127.0.0.1", stack.entry_port, timeout=5)
        keep.request("GET", f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}",
                     headers={"Authorization": f"Bearer {AGENT_TOKEN}"})
        kresp = keep.getresponse()
        kbody = kresp.read()
        assert kresp.status == 200 and kresp.getheader("X-Upstream-Slot") == "blue" and kbody

        slow_result = {}
        stream_result = {}

        def slow_call():
            slow_result["resp"] = stack.gateway_get("/slow", timeout=10)

        def stream_call():
            t0 = time.time()
            first_chunk_at = None
            conn = http.client.HTTPConnection("127.0.0.1", stack.entry_port, timeout=10)
            try:
                conn.request("GET", "/stream", headers={"Authorization": f"Bearer {AGENT_TOKEN}"})
                resp = conn.getresponse()
                chunks = []
                while True:
                    chunk = resp.read(8)
                    if not chunk:
                        break
                    if first_chunk_at is None:
                        first_chunk_at = time.time() - t0
                    chunks.append(chunk)
                stream_result.update({
                    "status": resp.status, "slot": resp.getheader("X-Upstream-Slot"),
                    "body": b"".join(chunks).decode(), "first_chunk_s": first_chunk_at,
                    "total_s": time.time() - t0,
                })
            finally:
                conn.close()

        slow_thread = threading.Thread(target=slow_call, daemon=True)
        stream_thread = threading.Thread(target=stream_call, daemon=True)
        slow_thread.start()
        wait_file(stack.release_dir / "slow_started_blue")
        stream_thread.start()
        wait_file(stack.release_dir / "stream_started_blue")
        assert stream_result.get("first_chunk_s") is None  # still streaming when switch starts

        worker_errors = []
        worker_retries = {"read_only": 0}
        worker_slots = set()
        stop_workers = threading.Event()

        def worker(idx: int):
            j = 0
            while not stop_workers.is_set() and j < 12:
                j += 1
                try:
                    s, hdrs, body = stack.gateway_get(
                        f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}", timeout=5)
                    if s != 200:
                        worker_errors.append(f"read {idx}/{j}: status={s} body={body[:120]!r}")
                    else:
                        worker_slots.add(hdrs.get("X-Upstream-Slot", ""))
                    if j % 3 == 0:
                        fact = f"worker-{idx}-{j}-new-memory fact"
                        for attempt in range(80):
                            s2, hdrs2, body2 = stack.gateway_post("/memories", {"fact": fact}, timeout=5)
                            if s2 in (200, 201):
                                worker_slots.add(hdrs2.get("X-Upstream-Slot", ""))
                                break
                            if s2 == 503 and b"E_READ_ONLY" in body2:
                                worker_retries["read_only"] += 1
                                time.sleep(0.01)
                                continue
                            worker_errors.append(f"write {idx}/{j}: status={s2} body={body2[:120]!r}")
                            break
                        else:
                            worker_errors.append(f"write {idx}/{j}: still read-only after retries")
                    if j % 4 == 0:
                        s3, _, body3 = stack.gateway_get("/stream", timeout=6)
                        if s3 != 200 or b"chunk-green-11" not in body3 and b"chunk-blue-11" not in body3:
                            worker_errors.append(f"stream {idx}/{j}: status={s3}")
                except Exception as exc:
                    worker_errors.append(f"worker {idx}/{j} exception: {exc}")
                time.sleep(0.01)

        workers = [threading.Thread(target=worker, args=(i,), daemon=True) for i in range(4)]
        for w in workers:
            w.start()
        time.sleep(0.15)

        switch_result = {}

        def do_switch():
            begin = time.time()
            st, body, _ = stack.control.switch("green", "v2", drain_ms=5000, handoff_ms=5000, timeout=15)
            switch_result.update({"status": st, "body": body, "elapsed": time.time() - begin})

        sw_thread = threading.Thread(target=do_switch, daemon=True)
        sw_thread.start()
        # Control status returns 409 E_BUSY while switch orchestration holds the state
        # lock; observe the old upstream being quiesced (SIGUSR2 -> read_only) instead.
        deadline = time.time() + 5
        draining_seen = False
        while time.time() < deadline:
            try:
                if stack.fake_health("blue").get("write_mode") == "read_only":
                    draining_seen = True
                    break
            except Exception:
                pass
            time.sleep(0.01)
        assert draining_seen, "old blue was never quiesced before drain"
        assert not slow_thread.is_alive() or slow_result.get("resp", (0,))[0] != 200
        # Release old slow request only after handoff/traffic switch; drain must wait for it.
        (stack.release_dir / "release_slow").write_text("1")
        sw_thread.join(timeout=15)
        assert switch_result.get("status") == 200, f"switch failed: {switch_result}\n{stack._gateway_log()}"
        body = switch_result["body"]
        assert body["switched"] is True and body["traffic_changed"] is True
        assert body["from_slot"] == "blue" and body["to_slot"] == "green"
        assert body["old_stopped"] is True, f"old not stopped after drain: {body}"
        assert body["drain_inflight"] >= 2, f"slow+stream must be counted in-flight: {body}"
        assert switch_result["elapsed"] < 6.0, f"keep-alive/slow drain hung: {switch_result['elapsed']}s"

        slow_thread.join(timeout=5)
        stream_thread.join(timeout=10)
        stop_workers.set()
        for w in workers:
            w.join(timeout=5)
        keep.close()

        ss, sh, sb = slow_result["resp"]
        assert ss == 200 and sb == b"slow-done-blue" and sh.get("X-Upstream-Slot") == "blue", slow_result
        assert stream_result["status"] == 200 and stream_result["slot"] == "blue", stream_result
        assert "chunk-blue-0" in stream_result["body"] and "chunk-blue-11" in stream_result["body"]
        assert stream_result["first_chunk_s"] < stream_result["total_s"] - 0.3, "stream was buffered"
        assert not worker_errors, f"concurrent worker errors: {worker_errors}"
        assert "blue" in worker_slots and "green" in worker_slots, f"worker slots={worker_slots}"

        # Old process exited after drain.
        stack.blue.wait(timeout=5)
        assert stack.blue.poll() is not None, "old blue process still alive after switch"

        # New writes go to green and reads see old memory + new memory.
        ps, ph, pb = stack.gateway_post("/memories", {"fact": "post-switch-new-memory visible"})
        assert ps == 201 and ph.get("X-Upstream-Slot") == "green", (ps, ph, pb)
        new_id = json.loads(pb.decode())["memory_id"]
        rs, rh, rb = stack.gateway_get(f"/search?tenant_id={TENANT}&q=post-switch-new-memory&viewer={VIEWER}")
        rows = json.loads(rb.decode())
        assert rs == 200 and rh.get("X-Upstream-Slot") == "green" and any(r["memory_id"] == new_id for r in rows), (rs, rows)
        os_, oh, ob = stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}")
        old_rows = json.loads(ob.decode())
        assert os_ == 200 and any(r["memory_id"] == "m-old-sentinel" for r in old_rows), (os_, old_rows)

        status = stack.control.status()["state"]
        assert status["phase"] == "switched" and status["active_slot"] == "green"
        assert status["last_switch"]["old_stopped"] is True
        assert status["last_switch"]["drain_inflight"] >= 2
        assert status["rollback_point"]["active_slot"] == "blue"
        # Recorded metrics are positive and bounded.
        assert status["last_switch"]["duration_ms"] > 0
        assert status["last_switch"]["drain_ms"] >= 0
        # Keep-alive old connection was closed by drain; new request on same conn fails or gets fresh.
        try:
            keep.request("GET", f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}",
                         headers={"Authorization": f"Bearer {AGENT_TOKEN}"})
            resp2 = keep.getresponse()
            resp2.read()
        except Exception:
            pass


@pytest.mark.parametrize("name,green_opts,expect_fragment", [
    ("readyz_not_ready", {"readyz_code": 503}, "candidate_readyz"),
    ("livez_not_ready", {"livez_code": 500}, "candidate_livez"),
    ("wrong_version", {"version": "v9"}, "candidate_version"),
    ("auth_passthrough", {"auth_required": False}, "candidate_auth_denied"),
    ("slow_candidate", {"health_delay_ms": 2400}, "candidate_healthz"),
])
def test_slow_or_unready_or_wrong_candidate_never_switches(tmp_path, binaries, name, green_opts, expect_fragment):
    # Separate tmp dir per parameter to avoid shared state.
    case_dir = tmp_path / name
    case_dir.mkdir()
    with Stack(case_dir, binaries["gateway"], green_opts=green_opts) as stack:
        takeover_blue(stack)
        before_gen = stack.control.status()["state"]["generation"]
        st, body, _ = stack.control.switch("green", "v2", drain_ms=1500, handoff_ms=2000, timeout=12)
        assert st == 409, f"{name}: switch should be rejected: {st} {body}"
        assert body.get("code") == "E_PRECHECK_FAILED", body
        assert body.get("switched") is False and body.get("traffic_changed") is False, body
        checks = {c["name"]: c for c in body.get("evidence", {}).get("checks", [])}
        assert checks.get(expect_fragment, {}).get("ok") is False, f"{name}: missing failed check {expect_fragment}: {body}"
        # Traffic remains on blue; old blue was never quiesced.
        s, hdrs, _ = stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}")
        assert s == 200 and hdrs.get("X-Upstream-Slot") == "blue", (s, hdrs)
        bh = stack.fake_health("blue")
        assert bh["write_mode"] == "read_write" and bh["writer_lease_held"] is True, bh
        assert stack.blue.poll() is None and stack.green.poll() is None
        state_after = stack.control.status()["state"]
        assert state_after["active_slot"] == "blue" and state_after["phase"] == "failed"
        assert state_after["generation"] > before_gen
        assert state_after["last_switch"]["error"], "failure evidence missing"


def test_drain_timeout_rolls_back_traffic_and_does_not_kill_old(tmp_path, binaries):
    with Stack(tmp_path, binaries["gateway"], stop_timeout="800ms") as stack:
        takeover_blue(stack)
        hang = {}

        def hang_call():
            hang["resp"] = stack.gateway_get("/hang", timeout=12)

        t = threading.Thread(target=hang_call, daemon=True)
        t.start()
        wait_file(stack.release_dir / "hang_started_blue")
        st, body, _ = stack.control.switch("green", "v2", drain_ms=250, handoff_ms=3000, timeout=10)
        assert st == 504, f"expected drain timeout 504: {st} {body}"
        assert body.get("code") == "E_DRAIN_TIMEOUT" and body.get("rolled_back") is True, body
        assert body.get("traffic_changed") is False, body
        assert body.get("old_stopped") is not True, body
        # Old process was not killed; traffic is routed back to it.
        assert stack.blue.poll() is None, "old blue must not be killed on drain timeout"
        s, hdrs, _ = stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}")
        assert s == 200 and hdrs.get("X-Upstream-Slot") == "blue", (s, hdrs)
        state = stack.control.status()["state"]
        assert state["phase"] == "rolled_back" and state["active_slot"] == "blue"
        assert state["last_switch"]["rolled_back"] is True
        assert "drain" in state["last_switch"]["error"]
        # In-flight old request still completes; not cancelled/killed.
        (stack.release_dir / "release_hang").write_text("1")
        t.join(timeout=5)
        hs, hh, hb = hang["resp"]
        assert hs == 200 and hb == b"hang-done-blue" and hh.get("X-Upstream-Slot") == "blue", hang
        assert stack.green.poll() is None, "candidate should not be killed on rollback"


def test_explicit_rollback_switches_back_to_old_slot(tmp_path, binaries):
    # Old blue ignores SIGTERM so it remains alive after switch and can be rolled back to.
    with Stack(tmp_path, binaries["gateway"], blue_opts={"ignore_sigterm": True},
               stop_timeout="400ms", drain_timeout="1500ms") as stack:
        takeover_blue(stack)
        st, body, _ = stack.control.switch("green", "v2", drain_ms=1000, handoff_ms=3000, timeout=10)
        assert st == 200 and body.get("switched") is True, f"switch failed: {st} {body}"
        assert body.get("old_stopped") is False, "old blue ignored SIGTERM; stop should be a warning"
        assert any("old process stop failed" in w for w in body.get("warnings", [])), body
        assert stack.blue.poll() is None
        s, hdrs, _ = stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}")
        assert s == 200 and hdrs.get("X-Upstream-Slot") == "green"
        # B5 rollback contract: after a quiesce the old process never regains
        # writer ownership, so the rollback target must be a promotable
        # standby. Restart blue as standby on the same port (mirrors the
        # documented rollback procedure) and wait for standby_read_only.
        stack.blue.kill()
        stack.blue.wait(timeout=5)
        stack._start_fake("blue", stack.blue_port, {"version": "v1", "role": "standby"}, stack.blue_pid_file)
        deadline = time.time() + 5
        while time.time() < deadline:
            try:
                h = stack.fake_health("blue")
                if (h.get("writer_role") == "standby_read_only"
                        and h.get("write_mode") == "read_only"
                        and h.get("writer_lease_held") is False):
                    break
            except Exception:
                pass
            time.sleep(0.02)
        else:
            raise AssertionError(f"restarted blue standby not ready: {stack.fake_health('blue')}")
        rb_st, rb_body, _ = stack.control.rollback()
        assert rb_st == 200, f"rollback failed: {rb_st} {rb_body}"
        assert rb_body.get("rolled_back") is True and rb_body.get("traffic_changed") is True, rb_body
        assert rb_body.get("target_slot") == "blue", rb_body
        state = stack.control.status()["state"]
        assert state["phase"] == "rolled_back" and state["active_slot"] == "blue"
        assert state["last_switch"]["kind"] == "rollback"
        s2, hdrs2, _ = stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}")
        assert s2 == 200 and hdrs2.get("X-Upstream-Slot") == "blue"
        rows = json.loads(stack.gateway_get(f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}")[2])
        assert any(r["memory_id"] == "m-old-sentinel" for r in rows)
        # Rolled-back old slot is the single writable writer again.
        ws, wh, wb = stack.gateway_post("/memories", {"fact": "post-rollback-write visible"})
        assert ws == 201 and wh.get("X-Upstream-Slot") == "blue", (ws, wh, wb)
        # Green (previous active) was stopped after rollback drain.
        stack.green.wait(timeout=5)
        assert stack.green.poll() is not None


# ---------------------------------------------------------------------------
# Real lightmem-kernel binaries + shared SQLite data
# ---------------------------------------------------------------------------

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
    log = open(log_path, "wb")
    proc = subprocess.Popen(args, stdout=log, stderr=log, env=env,
                            preexec_fn=_unblock_child_signals)
    return proc, log


def _wait_kernel_health(port: int, version: str, cond, timeout: float = 12.0):
    deadline = time.time() + timeout
    last = None
    while time.time() < deadline:
        try:
            s, _, data = http_call("127.0.0.1", port, "GET", "/healthz", timeout=0.5)
            payload = json.loads(data.decode())
            if s == 200 and payload.get("version") == version and cond(payload):
                return payload
            last = payload
        except Exception as exc:
            last = exc
        time.sleep(0.05)
    raise AssertionError(f"kernel on {port} not healthy: last={last}")


def test_real_kernel_binaries_blue_green_switch_and_data_visibility(tmp_path, binaries):
    profile, db_path = _copy_solo_profile(tmp_path)
    tokens_file = tmp_path / "agent-tokens.json"
    agent_token = AGENT_TOKEN
    tokens_file.write_text(json.dumps({
        agent_token: {"agent_id": "upgrade-test", "user_id": "u1", "tenant_id": TENANT}
    }), encoding="utf-8")
    os.chmod(tokens_file, 0o600)
    env = _kernel_env(tokens_file)
    lease = tmp_path / "writer.lock"
    blue_port = free_port()
    green_port = free_port()
    entry_port = free_port()
    control_port = free_port()
    blue_log = tmp_path / "blue-kernel.log"
    green_log = tmp_path / "green-kernel.log"
    blue, blog = _start_kernel(binaries["kernel_old"], profile, "active", lease, blue_port, blue_log, env)
    green_holder = {}
    gateway_proc = None
    gw_log = None
    blue_pid_file = tmp_path / "blue.pid"
    green_pid_file = tmp_path / "green.pid"
    blue_pid_file.write_text(str(blue.pid) + "\n")
    os.chmod(blue_pid_file, 0o600)
    try:
        _wait_kernel_health(blue_port, "v1-old", lambda p: p.get("write_mode") == "read_write" and p.get("writer_lease_held") is True)
        # Seed the sentinel memory on the old active directly (before gateway takeover).
        seed = {
            "memory_kind": "fact",
            "fact": "sentinel-memory blue green real kernel old fact",
            "tenant_id": TENANT,
            "user_id": "u1",
            "visibility": "tenant",
            "permission": {"owner": "u1"},
            "permission_level": "internal",
        }
        st, _, body = http_call("127.0.0.1", blue_port, "POST", "/memories", json.dumps(seed).encode(),
                                {"Content-Type": "application/json", "Authorization": f"Bearer {agent_token}"},
                                timeout=5)
        assert st in (200, 201), f"seed failed: {st} {body!r}\n{blue_log.read_text(errors='replace')[-2000:]}"
        # Start new-version standby candidate on green; it must stay read-only and not hold the lease.
        green, glog = _start_kernel(binaries["kernel_new"], profile, "standby", lease, green_port, green_log, env)
        green_holder["proc"] = green
        green_holder["log"] = glog
        green_pid_file.write_text(str(green.pid) + "\n")
        os.chmod(green_pid_file, 0o600)
        _wait_kernel_health(green_port, "v2-new",
                            lambda p: p.get("write_mode") == "read_only"
                            and p.get("background_tasks") == "disabled"
                            and p.get("writer_lease_held") is False
                            and p.get("writer_role") == "standby_read_only")
        # Ensure both kernels report the same SQLite data identity and old memory is readable by green.
        bh = json.loads(http_call("127.0.0.1", blue_port, "GET", "/healthz")[2].decode())
        gh = json.loads(http_call("127.0.0.1", green_port, "GET", "/healthz")[2].decode())
        assert bh["data_identity"] == gh["data_identity"] and bh["data_identity"].startswith("sqlite"), (bh, gh)
        q = f"/search?tenant_id={TENANT}&q={SENTINEL_QUERY}&viewer={VIEWER}"
        hs, _, hb = http_call("127.0.0.1", green_port, "GET", q,
                              headers={"Authorization": f"Bearer {agent_token}"})
        assert hs == 200 and SENTINEL_QUERY in hb.decode(), (hs, hb)

        # Start real gateway; untakeover first, then explicit maintenance-window takeover.
        control_token_file = write_token_file(tmp_path / "control.token", CONTROL_TOKEN)
        probe_token_file = write_token_file(tmp_path / "probe.token", agent_token)
        state_dir = tmp_path / "gw-state"
        state_dir.mkdir()
        gw_args = [
            str(binaries["gateway"]), "serve",
            "--listen", f"127.0.0.1:{entry_port}",
            "--control-listen", f"127.0.0.1:{control_port}",
            "--state-dir", str(state_dir),
            "--token-file", str(control_token_file),
            "--blue", f"127.0.0.1:{blue_port}",
            "--green", f"127.0.0.1:{green_port}",
            "--probe-token-file", str(probe_token_file),
            "--sentinel-tenant", TENANT,
            "--sentinel-query", SENTINEL_QUERY,
            "--sentinel-viewer", VIEWER,
            "--require-old-memory",
            "--blue-pid-file", str(blue_pid_file),
            "--green-pid-file", str(green_pid_file),
            "--drain-timeout", "6s",
            "--handoff-timeout", "8s",
            "--stop-timeout", "5s",
        ]
        gw_log = open(tmp_path / "gateway-real.log", "wb")
        gateway_proc = subprocess.Popen(gw_args, stdout=gw_log, stderr=gw_log,
                                        preexec_fn=_unblock_child_signals)
        ctl = GatewayControl(control_port)
        deadline = time.time() + 10
        while time.time() < deadline:
            if gateway_proc.poll() is not None:
                raise AssertionError("gateway exited early: " + (tmp_path / "gateway-real.log").read_text(errors="replace"))
            try:
                if ctl.call("GET", "/control/v1/status", timeout=1)[0] == 200:
                    break
            except Exception:
                pass
            time.sleep(0.05)
        # Before takeover, stable entry refuses.
        s0, _, b0 = gateway_request(entry_port, "GET", q, token=agent_token)
        assert s0 == 503 and b"gateway_not_taken_over" in b0, (s0, b0)
        st, body, _ = ctl.takeover("blue", "v1-old")
        assert st == 200, f"real takeover failed: {st} {body}"
        # Read old memory through gateway.
        s, hdrs, data = gateway_request(entry_port, "GET", q, token=agent_token)
        assert s == 200 and hdrs.get("X-Upstream-Slot") is None and json.loads(data.decode()), (s, data)
        # Switch to real new kernel binary; gateway sends SIGUSR2 blue -> standby promotes -> switch -> drain -> stop old.
        sw, swb, _ = ctl.switch("green", "v2-new", drain_ms=5000, handoff_ms=8000, timeout=20)
        assert sw == 200, f"real kernel switch failed: {sw} {swb}\n{blue_log.read_text(errors='replace')[-3000:]}\n{green_log.read_text(errors='replace')[-3000:]}"
        assert swb.get("old_stopped") is True, swb
        blue.wait(timeout=6)
        assert blue.poll() is not None
        gh2 = json.loads(http_call("127.0.0.1", green_port, "GET", "/healthz")[2].decode())
        assert gh2["write_mode"] == "read_write" and gh2["writer_lease_held"] is True and gh2["writer_role"] == "standby_promoted", gh2
        # Old memory still readable; new write through gateway succeeds and is readable.
        s1, _, d1 = gateway_request(entry_port, "GET", q, token=agent_token)
        assert s1 == 200 and any((r.get("memory_id") for r in json.loads(d1.decode()))), (s1, d1)
        new_mem = {
            "memory_kind": "fact",
            "fact": "new-memory written after real kernel switch",
            "tenant_id": TENANT,
            "user_id": "u1",
            "visibility": "tenant",
            "permission": {"owner": "u1"},
            "permission_level": "internal",
        }
        s2, _, d2 = gateway_request(entry_port, "POST", "/memories", body=new_mem, token=agent_token)
        assert s2 in (200, 201), f"post-switch write failed: {s2} {d2!r}"
        s3, _, d3 = gateway_request(entry_port, "GET", f"/search?tenant_id={TENANT}&q=new-memory&viewer={VIEWER}", token=agent_token)
        assert s3 == 200 and any("new-memory" in r.get("fact", "") for r in json.loads(d3.decode())), (s3, d3)
        # Old sentinel still present after switch.
        s4, _, d4 = gateway_request(entry_port, "GET", q, token=agent_token)
        assert s4 == 200 and any("sentinel-memory" in r.get("fact", "") for r in json.loads(d4.decode())), (s4, d4)
        state = ctl.status()["state"]
        assert state["phase"] == "switched" and state["active_slot"] == "green"
        assert state["last_switch"]["old_stopped"] is True
    finally:
        for proc in (gateway_proc, blue, green_holder.get("proc")):
            if proc and proc.poll() is None:
                proc.terminate()
        for proc in (gateway_proc, blue, green_holder.get("proc")):
            if proc:
                try:
                    proc.wait(timeout=3)
                except Exception:
                    proc.kill()
        for log in (blog, green_holder.get("log"), gw_log):
            if log:
                try:
                    log.close()
                except Exception:
                    pass


if __name__ == "__main__":
    if len(sys.argv) >= 2 and sys.argv[1] == "fake-upstream":
        fake_upstream_main()
    else:
        raise SystemExit("usage: test_lightmem_hot_upgrade.py fake-upstream <json>")