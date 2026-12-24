# -*- coding: utf-8 -*-
"""T-1292 lightmem JEPA 插件真机 e2e：真实 kernel 进程 → 真实 0.88 jepa-server。

默认 **skip**：仅当 `LIGHTMEM_JEPA_E2E=1` 时运行；未开启时不访问网络、不失败。

环境变量：
  LIGHTMEM_JEPA_E2E=1        必填开关，否则整个模块 skip
  LIGHTMEM_JEPA_ENDPOINT     真实 jepa-server 地址，默认 http://127.0.0.1:8080
  LIGHTMEM_JEPA_E2E_IMAGE    真实图片路径，默认
                             /home/workbuddy/jepa.cpp/tests/fixtures/media/coco_000000000139.jpg

流程（真机，不注入假服务）：
  1. 直接探测上游 /health，再以 `LIGHTMEM_PLUGIN_JEPA=1` 拉起真实 lightmem-kernel；
  2. /plugins/jepa/health：字段与上游一致（真实 model / embed_dim=384 / backend），非桩数据；
  3. /plugins/jepa/embed（path）：返回 384 维数组，且与直接请求上游得到的向量一致；
  4. /plugins/jepa/similarity（同图）：== 1.0（允许四舍五入误差）；
  5. 失败路径：同二进制默认关（不传开关）时 /plugins/jepa/* 404 不可用。

手工运行（0.88）：
  LIGHTMEM_JEPA_E2E=1 LIGHTMEM_JEPA_ENDPOINT=http://127.0.0.1:8080 \
    python3 -m pytest -q tests/test_lightmem_jepa_real_e2e.py
"""

from __future__ import annotations

import base64
import json
import math
import os
import shutil
import subprocess
import sys
import urllib.request
from pathlib import Path

import pytest

REPO_ROOT = Path(__file__).resolve().parent.parent
KERNEL_DIR = REPO_ROOT / "kernel"
_TESTS_DIR = Path(__file__).resolve().parent
if str(_TESTS_DIR) not in sys.path:
    sys.path.insert(0, str(_TESTS_DIR))

# 复用 T-1273 假服务测试里的进程/请求辅助（只复用工具函数，不发假服务）
from test_lightmem_jepa_plugin import (  # noqa: E402
    KernelProc,
    _find_go,
    _request,
    _write_profile,
    running_kernel,
)

E2E_ENABLED = os.environ.get("LIGHTMEM_JEPA_E2E") == "1"
ENDPOINT = os.environ.get("LIGHTMEM_JEPA_ENDPOINT", "http://127.0.0.1:8080").rstrip("/")
DEFAULT_IMAGE = "/home/workbuddy/jepa.cpp/tests/fixtures/media/coco_000000000139.jpg"
IMAGE_PATH = Path(os.environ.get("LIGHTMEM_JEPA_E2E_IMAGE", DEFAULT_IMAGE))

pytestmark = pytest.mark.skipif(
    not E2E_ENABLED,
    reason="真实 jepa-server e2e 默认 skip；设置 LIGHTMEM_JEPA_E2E=1 才运行（需要 0.88 真机服务）",
)


@pytest.fixture(scope="session")
def real_kernel_bin(tmp_path_factory: pytest.TempPathFactory) -> str:
    out = tmp_path_factory.mktemp("real_bin") / "lightmem-kernel"
    go = _find_go()
    env = os.environ.copy()
    env["PATH"] = str(Path(go).parent) + os.pathsep + env.get("PATH", "")
    proc = subprocess.run(
        [go, "build", "-o", str(out), "./cmd/lightmem-kernel"],
        cwd=str(KERNEL_DIR),
        env=env,
        capture_output=True,
        text=True,
        timeout=300,
    )
    assert proc.returncode == 0, f"go build failed:\n{proc.stdout}\n{proc.stderr}"
    return str(out)


def _direct_health(timeout: float = 5.0) -> tuple[int, dict]:
    with urllib.request.urlopen(ENDPOINT + "/health", timeout=timeout) as resp:
        return resp.status, json.loads(resp.read().decode("utf-8"))


def _direct_embed(b64: str, timeout: float = 30.0) -> list[float]:
    payload = json.dumps({"input": {"b64": b64}}).encode("utf-8")
    req = urllib.request.Request(
        ENDPOINT + "/v1/embeddings",
        data=payload,
        method="POST",
        headers={"Content-Type": "application/json"},
    )
    with urllib.request.urlopen(req, timeout=timeout) as resp:
        body = json.loads(resp.read().decode("utf-8"))
    return [float(x) for x in body["data"][0]["embedding"]]


def _cosine(a: list[float], b: list[float]) -> float:
    dot = sum(x * y for x, y in zip(a, b))
    na = math.sqrt(sum(x * x for x in a))
    nb = math.sqrt(sum(y * y for y in b))
    if na == 0.0 or nb == 0.0:
        return 0.0
    return dot / (na * nb)


def _require_real_env() -> dict:
    """真实环境前置：图片存在 + 上游 /health 可达；任一不满足则 skip。"""
    if not IMAGE_PATH.is_file():
        pytest.skip(f"真实测试图片不存在：{IMAGE_PATH}（可用 LIGHTMEM_JEPA_E2E_IMAGE 指定）")
    try:
        code, upstream = _direct_health()
    except Exception as exc:  # noqa: BLE001
        pytest.skip(f"jepa-server 不可达 {ENDPOINT}：{exc}")
    if code != 200 or not isinstance(upstream, dict) or upstream.get("status") != "ok":
        pytest.skip(f"jepa-server /health 非 200/ok：code={code} body={upstream}")
    return upstream


# ---------------------------------------------------------------------------
# 1) 真机链路：kernel → 真实 jepa-server（health / embed / similarity 同图）
# ---------------------------------------------------------------------------

def test_real_jepa_kernel_roundtrip(real_kernel_bin: str, tmp_path: Path):
    upstream = _require_real_env()
    assert int(upstream["embed_dim"]) == 384, f"上游 embed_dim 应为 384：{upstream}"
    model = str(upstream["model"])
    assert model, f"上游 model 不应为空：{upstream}"
    assert not model.lower().startswith(("fake", "stub", "mock")), f"上游 model 疑似桩：{model}"

    # 直接请求上游一次，作为「非桩数据」对照
    raw = IMAGE_PATH.read_bytes()
    assert len(raw) > 0, f"测试图片为空：{IMAGE_PATH}"
    b64 = base64.b64encode(raw).decode("ascii")
    direct_vec = _direct_embed(b64)
    assert len(direct_vec) == 384 and any(abs(x) > 0.0 for x in direct_vec), "上游真实向量异常"

    profile = _write_profile(tmp_path, "real_e2e.yaml")
    env = {"LIGHTMEM_PLUGIN_JEPA": "1", "LIGHTMEM_JEPA_ENDPOINT": ENDPOINT}
    with running_kernel(real_kernel_bin, profile, tmp_path, env_extra=env) as kp:
        # 1) health：与上游真实字段逐位一致
        code, health = _request(kp.base + "/plugins/jepa/health", timeout=15.0)
        assert code == 200, f"/plugins/jepa/health 失败: code={code} body={health}"
        assert isinstance(health, dict), health
        assert health.get("status") == "ok", health
        assert health.get("model") == model, f"kernel health model 与上游不一致：{health} vs {upstream}"
        assert int(health.get("embed_dim", 0)) == 384, health
        assert health.get("embed_dim") == upstream["embed_dim"], health
        assert health.get("backend") == upstream.get("backend"), health
        print(f"[real e2e] health  model={health['model']} embed_dim={health['embed_dim']} backend={health.get('backend')}")

        # 2) embed：384 维数组，且与直接请求上游的向量一致（排除桩数据）
        code, emb = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(IMAGE_PATH)}, timeout=60.0)
        assert code == 200, f"/plugins/jepa/embed 失败: code={code} body={emb}"
        assert isinstance(emb, dict), emb
        vec = emb.get("embedding")
        assert emb.get("dimension") == 384 and emb.get("encoding") == "array", emb
        assert isinstance(vec, list) and len(vec) == 384, f"embedding 长度应为 384，实际 {type(vec)}/{len(vec) if isinstance(vec, list) else '?'}"
        assert all(isinstance(x, (int, float)) and math.isfinite(float(x)) for x in vec), "embedding 含非有限/非数值"
        assert any(abs(float(x)) > 0.0 for x in vec), "embedding 全零"
        max_diff = max(abs(float(a) - float(b)) for a, b in zip(vec, direct_vec))
        cos_direct = _cosine([float(x) for x in vec], direct_vec)
        assert max_diff < 1e-3, f"kernel 返回向量与直连上游不一致：max_diff={max_diff}"
        assert cos_direct > 0.999999, f"kernel 返回向量与直连上游余弦应≈1：{cos_direct}"
        print(f"[real e2e] embed   dim={emb['dimension']} first8={[round(float(x), 6) for x in vec[:8]]} max_diff={max_diff:.2e}")

        # 3) similarity 同图 == 1.0（允许四舍五入误差）
        code, sim = _request(
            kp.base + "/plugins/jepa/similarity",
            "POST",
            {"path_a": str(IMAGE_PATH), "path_b": str(IMAGE_PATH)},
            timeout=60.0,
        )
        assert code == 200, f"/plugins/jepa/similarity 失败: code={code} body={sim}"
        assert isinstance(sim, dict), sim
        val = float(sim["similarity"])
        assert abs(val - 1.0) < 1e-5, f"同图相似度应 == 1.0，实际 {val}"
        assert sim.get("metric") == "cosine", sim
        print(f"[real e2e] similarity same={val} metric={sim.get('metric')} range={sim.get('range')}")
        print(f"[real e2e] 真实输出：model={model} 维度={len(vec)} 同图相似度={val}")


# ---------------------------------------------------------------------------
# 2) 失败路径：默认关（不传开关）时真机进程下 /plugins/jepa/* 仍 404
# ---------------------------------------------------------------------------

def test_real_kernel_default_disabled_404(real_kernel_bin: str, tmp_path: Path):
    profile = _write_profile(tmp_path, "real_disabled.yaml")
    # 不传 -plugin-jepa，也不设 LIGHTMEM_PLUGIN_JEPA → 默认关
    with running_kernel(real_kernel_bin, profile, tmp_path) as kp:
        code, body = _request(kp.base + "/plugins/jepa/health", timeout=10.0)
        assert code == 404, f"默认关时 /plugins/jepa/health 应 404，实际 {code} {body}"
        code, body = _request(kp.base + "/plugins/jepa/embed", "POST", {"path": str(tmp_path / "x.png")}, timeout=10.0)
        assert code == 404, f"默认关时 /plugins/jepa/embed 应 404，实际 {code} {body}"
        code, body = _request(kp.base + "/health", timeout=10.0)
        assert code == 200 and isinstance(body, dict) and body.get("status") == "ok", "既有 /health 不受影响"
        print("[real e2e] default-disabled /plugins/jepa/* -> 404；/health -> 200")