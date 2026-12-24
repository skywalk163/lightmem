# -*- coding: utf-8 -*-
"""T-1273 JEPA 视觉插件端到端验收（真实 kernel 进程 + 假 jepa-server，零真实上游依赖）。

覆盖：
  * 默认关闭：/plugins/jepa/* 404，日志无启用行，既有 /health 不变；
  * profile plugins.jepa / 环境变量 LIGHTMEM_PLUGIN_JEPA=1 / 启动参数 -plugin-jepa 三种开启方式；
  * 配置优先级与非法配置 fail-fast；
  * /plugins/jepa/health、/embed（path/base64、数组口径 384 维）、/similarity；
  * 上游非 2xx / 维度不符 / 超时 / 不可达 的错误映射且不崩进程；
  * 既有鉴权中间件链覆盖插件路由（无 token 401，带 Bearer 200）；
  * profile schema 中 plugins.jepa 默认值（enabled=false/12s）。
"""

from __future__ import annotations

import base64
import contextlib
import http.server
import json
import os
import shutil
import socket
import subprocess
import sys
import threading
import time
import urllib.error
import urllib.request
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parent.parent
KERNEL_DIR = REPO_ROOT / "kernel"
SCHEMA_PATH = REPO_ROOT / "profiles" / "lims.profile.schema.json"


def _find_go() -> str:
    go = shutil.which("go")
    if go:
        return go
    for cand in (
        Path.home() / "sdk" / "go1.25" / "bin" / "go",
        Path("/usr/local/go/bin/go"),
        Path("/opt/homebrew/bin/go"),
    ):
        if cand.is_file():
            return str(cand)
    raise RuntimeError("go toolchain not found")


@pytest.fixture(scope="session")
def kernel_bin(tmp_path_factory: pytest.TempPathFactory) -> str:
    out = tmp_path_factory.mktemp("bin") / "lightmem-kernel"
    env = os.environ.copy()
    go_dir = str(Path(_find_go()).parent)
    env["PATH"] = go_dir + os.pathsep + env.get("PATH", "")
    proc = subprocess.run(
        [_find_go(), "build", "-o", str(out), "./cmd/lightmem-kernel"],
        cwd=str(KERNEL_DIR),
        env=env,
        capture_output=True,
        text=True,
        timeout=300,
    )
    assert proc.returncode == 0, f"go build failed:\n{proc.stdout}\n{proc.stderr}"
    return str(out)


def _free_port() -> int:
    with socket.socket() as s:
        s.bind(("127.0.0.1", 0))
        return int(s.getsockname()[1])


def _vec_seq() -> list[float]:
    v = [0.0] * 384
    for i in range(8):
        v[i] = float(i + 1)
    return v


def _vec_main(idx: int) -> list[float]:
    v = [0.0] * 384
    v[idx] = 1.0
    return v


class FakeJEPA:
    """假 jepa-server：/health + /v1/embeddings；mode 控制错误注入。"""

    def __init__(self, mode: str = "ok") -> None:
        self.mode = mode
        self.requests: list[tuple[str, str, str | None]] = []
        fake = self

        class Handler(http.server.BaseHTTPRequestHandler):
            def log_message(self, *args):  # noqa: D401
                return

            def _send(self, status: int, payload: dict | str) -> None:
                body = payload.encode("utf-8") if isinstance(payload, str) else json.dumps(payload).encode("utf-8")
                self.send_response(status)
                self.send_header("Content-Type", "application/json")
                self.send_header("Content-Length", str(len(body)))
                self.end_headers()
                self.wfile.write(body)

            def do_GET(self):  # noqa: N802
                fake.requests.append(("GET", self.path, None))
                if self.path != "/health":
                    self._send(404, "not found")
                    return
                if fake.mode == "error500":
                    self._send(500, "upstream failed")
                    return
                if fake.mode == "slow":
                    time.sleep(0.4)
                self._send(200, {
                    "status": "ok",
                    "model": "lejepa-vits16-pretrain-in1k-f16",
                    "embed_dim": 384,
                    "backend": "CPU",
                })

            def do_POST(self):  # noqa: N802
                length = int(self.headers.get("Content-Length", "0"))
                raw = self.rfile.read(length).decode("utf-8") if length else ""
                fake.requests.append(("POST", self.path, raw))
                if self.path != "/v1/embeddings":
                    self._send(404, "not found")
                    return
                if fake.mode == "error500":
                    self._send(500, "upstream failed")
                    return
                if fake.mode == "slow":
                    time.sleep(0.4)
                if fake.mode == "badjson":
                    self._send(200, "not-json")
                    return
                try:
                    req = json.loads(raw)
                    b64 = req["input"]["b64"]
                except Exception:
                    self._send(400, "bad request")
                    return
                if fake.mode == "dim2":
                    vec = [1.0, 2.0]
                else:
                    try:
                        data = base64.b64decode(b64)
                    except Exception:
                        data = b""
                    if data == b"imgB":
                        vec = _vec_main(1)
                    elif data == b"imgA":
                        vec = _vec_main(0)
                    else:
                        vec = _vec_seq()
                self._send(200, {
                    "object": "list",
                    "data": [{"object": "embedding", "index": 0, "dim": len(vec), "embedding": vec}],
                    "model": "lejepa-vits16-pretrain-in1k-f16",
                    "usage": {},
                })

        self._httpd = http.server.ThreadingHTTPServer(("127.0.0.1", 0), Handler)
        self.port = self._httpd.server_address[1]
        self.url = f"http://127.0.0.1:{self.port}"
        self._thread = threading.Thread(target=self._httpd.serve_forever, daemon=True)
        self._thread.start()

    def close(self) -> None:
        self._httpd.shutdown()
        self._httpd.server_close()

    def __enter__(self) -> "FakeJEPA":
        return self

    def __exit__(self, *exc) -> None:
        self.close()


def _write_profile(tmp_path: Path, name: str = "profile.yaml", jepa: dict | None = None) -> Path:
    sqlite_path = tmp_path / f"{name}.sqlite"
    lines = [
        "profile: solo",
        "storage_backend: sqlite",
        "storage:",
        "  sqlite:",
        f"    path: {sqlite_path}",
        "    wal_mode: true",
        "cache: none",
        "mq: none",
        "network:",
        "  bind: 127.0.0.1",
        "  api_port: 7443",
        "security:",
        "  jail: false",
        "  zfs_encryption: false",
        "  mac: false",
        "  acl: false",
        "features:",
        "  poison_guard: true",
        "  audit: true",
        "  delete_rights: true",
        "scaling: {}",
    ]
    if jepa:
        lines += [
            "plugins:",
            "  jepa:",
            f"    enabled: {'true' if jepa.get('enabled') else 'false'}",
        ]
        if "endpoint" in jepa:
            lines.append(f"    endpoint: {jepa['endpoint']}")
        if "timeout_ms" in jepa:
            lines.append(f"    timeout_ms: {jepa['timeout_ms']}")
    p = tmp_path / name
    p.write_text("\n".join(lines) + "\n", encoding="utf-8")
    return p


class KernelProc:
    def __init__(self, bin_path: str, profile: Path, cwd: Path, extra_args: list[str], env_extra: dict[str, str]):
        self.port = _free_port()
        self.base = f"http://127.0.0.1:{self.port}"
        env = os.environ.copy()
        # 清除可能从外层泄漏的 JEPA 开关，保证每个用例自己控制
        for k in ("LIGHTMEM_PLUGIN_JEPA", "LIGHTMEM_JEPA_ENDPOINT", "LIGHTMEM_JEPA_TIMEOUT_MS",
                  "LIMS_AGENT_TOKENS", "LIMS_REQUIRE_AUTH"):
            env.pop(k, None)
        env.update(env_extra)
        self.log_path = cwd / f"kernel_{self.port}.log"
        self._log_file = open(self.log_path, "w", encoding="utf-8")
        cmd = [bin_path, "-profile", str(profile), "-listen", f"127.0.0.1:{self.port}", *extra_args]
        self.proc = subprocess.Popen(cmd, cwd=str(cwd), stdout=self._log_file, stderr=subprocess.STDOUT, env=env)

    def wait_ready(self, timeout: float = 15.0) -> None:
        deadline = time.time() + timeout
        last_err: Exception | None = None
        while time.time() < deadline:
            if self.proc.poll() is not None:
                raise AssertionError(f"kernel exited early rc={self.proc.returncode}:\n{self.log_text()}")
            try:
                code, _ = _request(self.base + "/healthz", timeout=1.0)
                if code == 200:
                    return
            except Exception as exc:  # noqa: BLE001
                last_err = exc
            time.sleep(0.1)
        raise AssertionError(f"kernel not ready within {timeout}s: {last_err}\n{self.log_text()}")

    def log_text(self) -> str:
        try:
            return self.log_path.read_text(encoding="utf-8", errors="replace")
        except OSError:
            return ""

    def stop(self) -> str:
        if self.proc.poll() is None:
            self.proc.terminate()
            try:
                self.proc.wait(timeout=10)
            except subprocess.TimeoutExpired:
                self.proc.kill()
                self.proc.wait(timeout=5)
        with contextlib.suppress(Exception):
            self._log_file.close()
        return self.log_text()


def _request(url: str, method: str = "GET", body: dict | str | None = None, headers: dict | None = None,
             timeout: float = 10.0) -> tuple[int, dict | str]:
    data = None
    hdrs = dict(headers or {})
    if body is not None:
        data = body.encode("utf-8") if isinstance(body, str) else json.dumps(body).encode("utf-8")
        hdrs.setdefault("Content-Type", "application/json")
    req = urllib.request.Request(url, data=data, method=method, headers=hdrs)
    try:
        with urllib.request.urlopen(req, timeout=timeout) as resp:
            raw = resp.read().decode("utf-8")
            try:
                return resp.status, json.loads(raw)
            except json.JSONDecodeError:
                return resp.status, raw
    except urllib.error.HTTPError as exc:
        raw = exc.read().decode("utf-8", errors="replace")
        try:
            return exc.code, json.loads(raw)
        except json.JSONDecodeError:
            return exc.code, raw


@contextlib.contextmanager
def running_kernel(bin_path: str, profile: Path, cwd: Path, extra_args: list[str] | None = None,
                   env_extra: dict[str, str] | None = None):
    kp = KernelProc(bin_path, profile, cwd, extra_args or [], env_extra or {})
    try:
        kp.wait_ready()
        yield kp
    finally:
        kp.stop()


def _png_files(tmp_path: Path) -> tuple[Path, Path]:
    a = tmp_path / "a.png"
    b = tmp_path / "b.png"
    a.write_bytes(b"imgA")
    b.write_bytes(b"imgB")
    return a, b


# ---------------------------------------------------------------------------
# 1) schema 默认值
# ---------------------------------------------------------------------------

def test_schema_jepa_plugin_defaults():
    schema = json.loads(SCHEMA_PATH.read_text(encoding="utf-8"))
    assert schema["properties"]["plugins"]["additionalProperties"] is False
    jepa = schema["properties"]["plugins"]["properties"]["jepa"]
    assert jepa["additionalProperties"] is False
    props = jepa["properties"]
    assert props["enabled"]["default"] is False
    assert props["endpoint"]["default"] == "http://127.0.0.1:8080"
    assert props["timeout_ms"]["default"] == 12000
    assert props["timeout_ms"]["minimum"] == 1
    assert props["timeout_ms"]["maximum"] == 300000


# ---------------------------------------------------------------------------
# 2) 默认关闭：路由 404、零启用日志、既有 /health 正常
# ---------------------------------------------------------------------------

def test_disabled_default_has_no_jepa_routes(kernel_bin: str, tmp_path: Path):
    profile = _write_profile(tmp_path, "disabled.yaml")
    with running_kernel(kernel_bin, profile, tmp_path) as kp:
        code, body = _request(kp.base + "/plugins/jepa/health")
        assert code == 404
        assert "jepa_disabled" not in str(body)  # 未注册路由：mux 默认 404，不是插件 handler
        code, _ = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": "/tmp/x.png"})
        assert code == 404
        # 既有端点不受影响
        code, body = _request(kp.base + "/health")
        assert code == 200 and isinstance(body, dict) and body.get("status") == "ok"
        log = kp.log_text()
        assert "T-1273 JEPA plugin enabled" not in log


# ---------------------------------------------------------------------------
# 3) -plugin-jepa 全流程（health/embed/similarity + 校验）
# ---------------------------------------------------------------------------

def test_enabled_via_flag_full_flow(kernel_bin: str, tmp_path: Path):
    img_a, img_b = _png_files(tmp_path)
    with FakeJEPA() as fake:
        profile = _write_profile(tmp_path, "flag.yaml")
        args = ["-plugin-jepa", "-jepa-endpoint", fake.url, "-jepa-timeout-ms", "2000"]
        with running_kernel(kernel_bin, profile, tmp_path, args) as kp:
            # health
            code, body = _request(kp.base + "/plugins/jepa/health")
            assert code == 200, body
            assert body["status"] == "ok"
            assert body["model"] == "lejepa-vits16-pretrain-in1k-f16"
            assert body["embed_dim"] == 384
            assert body["backend"] == "CPU"

            # embed by path → 384 维 JSON 数组口径
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(img_a)})
            assert code == 200, body
            assert body["dimension"] == 384
            assert body["encoding"] == "array"
            assert isinstance(body["embedding"], list) and len(body["embedding"]) == 384
            assert body["embedding"][0] == 1.0 and body["embedding"][1] == 0.0
            # 上游收到的 b64 与文件字节一致
            post_reqs = [r for r in fake.requests if r[0] == "POST" and r[1] == "/v1/embeddings"]
            sent = json.loads(post_reqs[-1][2])
            assert sent == {"input": {"b64": base64.b64encode(b"imgA").decode("ascii")}}

            # embed by base64（带空白）
            b64_b = base64.b64encode(b"imgB").decode("ascii")
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"base64": f" {b64_b}\n"})
            assert code == 200, body
            assert body["embedding"][0] == 0.0 and body["embedding"][1] == 1.0

            # similarity: A vs B 正交 = 0；A vs A = 1
            code, body = _request(kp.base + "/plugins/jepa/similarity", "POST", {"path_a": str(img_a), "path_b": str(img_b)})
            assert code == 200, body
            assert body["similarity"] == 0.0
            assert body["range"] == "0..1" and body["metric"] == "cosine"
            code, body = _request(kp.base + "/plugins/jepa/similarity", "POST", {"path_a": str(img_a), "path_b": str(img_a)})
            assert code == 200 and body["similarity"] == 1.0

            # 校验类错误
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(img_a), "base64": b64_b})
            assert code == 422 and body["code"] == "jepa_validation_failed"
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {})
            assert code == 422 and body["code"] == "jepa_validation_failed"
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(tmp_path / "missing.png")})
            assert code == 422 and "不存在" in body["error"]
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"base64": "!!!"})
            assert code == 422 and "base64" in body["error"]
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", "{not-json")
            assert code == 400 and body["code"] == "jepa_bad_request"
            code, body = _request(kp.base + "/plugins/jepa/similarity", "POST", {"path_a": str(img_a)})
            assert code == 422 and "path_b" in body["error"]
            code, _ = _request(kp.base + "/plugins/jepa/embed", "GET")
            assert code == 405
            assert "T-1273 JEPA plugin enabled endpoint=" in kp.log_text()


# ---------------------------------------------------------------------------
# 4) 三种开启/覆盖方式：profile、环境变量、环境变量关闭 profile
# ---------------------------------------------------------------------------

def test_enabled_via_profile_yaml(kernel_bin: str, tmp_path: Path):
    with FakeJEPA() as fake:
        profile = _write_profile(tmp_path, "profile_on.yaml", jepa={
            "enabled": True, "endpoint": fake.url, "timeout_ms": 3000,
        })
        with running_kernel(kernel_bin, profile, tmp_path) as kp:
            code, body = _request(kp.base + "/plugins/jepa/health")
            assert code == 200 and body["status"] == "ok"
            assert f"endpoint={fake.url} timeout=3s" in kp.log_text()


def test_enabled_via_env(kernel_bin: str, tmp_path: Path):
    with FakeJEPA() as fake:
        profile = _write_profile(tmp_path, "env_on.yaml")
        env = {
            "LIGHTMEM_PLUGIN_JEPA": "1",
            "LIGHTMEM_JEPA_ENDPOINT": fake.url,
            "LIGHTMEM_JEPA_TIMEOUT_MS": "1500",
        }
        with running_kernel(kernel_bin, profile, tmp_path, env_extra=env) as kp:
            code, body = _request(kp.base + "/plugins/jepa/health")
            assert code == 200 and body["status"] == "ok"
            assert f"endpoint={fake.url} timeout=1.5s" in kp.log_text()


def test_env_zero_disables_profile_enabled(kernel_bin: str, tmp_path: Path):
    with FakeJEPA() as fake:
        profile = _write_profile(tmp_path, "env_off.yaml", jepa={
            "enabled": True, "endpoint": fake.url,
        })
        with running_kernel(kernel_bin, profile, tmp_path, env_extra={"LIGHTMEM_PLUGIN_JEPA": "0"}) as kp:
            code, _ = _request(kp.base + "/plugins/jepa/health")
            assert code == 404
            assert "T-1273 JEPA plugin enabled" not in kp.log_text()


# ---------------------------------------------------------------------------
# 5) 非法配置 fail-fast
# ---------------------------------------------------------------------------

def test_invalid_config_fail_fast(kernel_bin: str, tmp_path: Path):
    profile = _write_profile(tmp_path, "bad.yaml")
    for args, needle in (
        (["-plugin-jepa", "-jepa-endpoint", "ftp://127.0.0.1:8080"], "http/https"),
        (["-plugin-jepa", "-jepa-endpoint", "http:///health"], "主机名"),
        (["-plugin-jepa", "-jepa-timeout-ms", "-1"], "timeout_ms"),
    ):
        kp = KernelProc(kernel_bin, profile, tmp_path, args, {})
        try:
            rc = kp.proc.wait(timeout=15)
        finally:
            log = kp.stop()
        assert rc != 0, f"expected fail-fast for {args}, log:\n{log}"
        assert "jepa plugin config" in log and needle in log, log


# ---------------------------------------------------------------------------
# 6) 上游错误映射：非 2xx / 维度不符 / 超时 / 不可达
# ---------------------------------------------------------------------------

def test_upstream_error_mapping(kernel_bin: str, tmp_path: Path):
    img_a, _ = _png_files(tmp_path)
    profile = _write_profile(tmp_path, "errors.yaml")

    with FakeJEPA("error500") as fake:
        args = ["-plugin-jepa", "-jepa-endpoint", fake.url, "-jepa-timeout-ms", "1000"]
        with running_kernel(kernel_bin, profile, tmp_path, args) as kp:
            code, body = _request(kp.base + "/plugins/jepa/health")
            assert code == 502 and body["code"] == "jepa_upstream_error" and "HTTP 500" in body["error"]
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(img_a)})
            assert code == 502 and body["code"] == "jepa_upstream_error"

    with FakeJEPA("dim2") as fake:
        args = ["-plugin-jepa", "-jepa-endpoint", fake.url, "-jepa-timeout-ms", "1000"]
        with running_kernel(kernel_bin, profile, tmp_path, args) as kp:
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(img_a)})
            assert code == 502 and body["code"] == "jepa_dimension_mismatch"
            assert "384" in body["error"] and "2" in body["error"]

    with FakeJEPA("badjson") as fake:
        args = ["-plugin-jepa", "-jepa-endpoint", fake.url, "-jepa-timeout-ms", "1000"]
        with running_kernel(kernel_bin, profile, tmp_path, args) as kp:
            code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(img_a)})
            assert code == 502 and body["code"] == "jepa_bad_response"

    with FakeJEPA("slow") as fake:
        args = ["-plugin-jepa", "-jepa-endpoint", fake.url, "-jepa-timeout-ms", "50"]
        with running_kernel(kernel_bin, profile, tmp_path, args) as kp:
            code, body = _request(kp.base + "/plugins/jepa/health")
            assert code == 504 and body["code"] == "jepa_timeout"
            # 插件没崩：错误后仍可继续访问既有 /health
            code, _ = _request(kp.base + "/health")
            assert code == 200

    dead_port = _free_port()
    args = ["-plugin-jepa", "-jepa-endpoint", f"http://127.0.0.1:{dead_port}", "-jepa-timeout-ms", "500"]
    with running_kernel(kernel_bin, profile, tmp_path, args) as kp:
        code, body = _request(kp.base + "/plugins/jepa/health")
        assert code == 503 and body["code"] == "jepa_unreachable"


# ---------------------------------------------------------------------------
# 7) 鉴权中间件链覆盖插件路由
# ---------------------------------------------------------------------------

def test_auth_middleware_covers_plugin_routes(kernel_bin: str, tmp_path: Path):
    with FakeJEPA() as fake:
        profile = _write_profile(tmp_path, "auth.yaml")
        tokens = json.dumps({"tok-jepa": {"agent_id": "a1", "user_id": "u1", "tenant_id": "t1"}})
        args = ["-plugin-jepa", "-jepa-endpoint", fake.url]
        env = {"LIMS_AGENT_TOKENS": tokens, "LIMS_REQUIRE_AUTH": "1"}
        with running_kernel(kernel_bin, profile, tmp_path, args, env) as kp:
            code, body = _request(kp.base + "/plugins/jepa/health")
            assert code == 401 and body["error"] == "unauthorized"
            code, body = _request(kp.base + "/plugins/jepa/health", headers={"Authorization": "Bearer wrong"})
            assert code == 401
            code, body = _request(kp.base + "/plugins/jepa/health", headers={"Authorization": "Bearer tok-jepa"})
            assert code == 200 and body["status"] == "ok"
            code, body = _request(
                kp.base + "/plugins/jepa/embed", "POST", {"base64": base64.b64encode(b"imgA").decode("ascii")},
                headers={"Authorization": "Bearer tok-jepa"},
            )
            assert code == 200 and body["dimension"] == 384