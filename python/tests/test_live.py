from __future__ import annotations

import os

import pytest

from cevvo import Cevvo


@pytest.mark.skipif(not os.environ.get("CEVVO_API_KEY"), reason="CEVVO_API_KEY not set")
def test_live_cevvo_detail_routes() -> None:
    with Cevvo() as cv:
        assert isinstance(cv.prices.gpu("h100-sxm"), dict)
        assert isinstance(cv.prices.model("glm-5-3"), dict)


@pytest.mark.parametrize(
    ("provider", "required"),
    [
        ("e2b", ("E2B_API_KEY",)),
        ("daytona", ("DAYTONA_API_KEY",)),
        ("modal", ("MODAL_TOKEN_ID", "MODAL_TOKEN_SECRET")),
    ],
)
def test_live_sandbox_round_trip(provider: str, required: tuple[str, ...]) -> None:
    if not all(os.environ.get(var) for var in required):
        pytest.skip(f"Missing {', '.join(required)}")
    with Cevvo() as cv:
        with cv.sandboxes.create(provider=provider, vcpu=1, memory_gib=1, timeout_minutes=5) as sb:
            sb.files.write("/tmp/cevvo-smoke.txt", "ok")
            assert sb.files.read("/tmp/cevvo-smoke.txt") == "ok"
            res = sb.exec("echo cevvo-ok")
            assert res.exit_code == 0
            assert "cevvo-ok" in res.stdout


@pytest.mark.parametrize(
    ("provider", "env_var"),
    [
        ("runpod", "RUNPOD_API_KEY"),
        ("lambda", "LAMBDA_API_KEY"),
        ("vast", "VAST_API_KEY"),
    ],
)
def test_live_gpu_list(provider: str, env_var: str) -> None:
    if not os.environ.get(env_var):
        pytest.skip(f"Missing {env_var}")
    with Cevvo(only=[provider]) as cv:
        assert isinstance(cv.gpus.list(), list)
