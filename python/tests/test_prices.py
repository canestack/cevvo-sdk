from __future__ import annotations

from pathlib import Path

import httpx
import pytest
import respx

from cevvo import Cevvo, CevvoError, format_usd
from helpers import (
    make_sentinel,
    sample_gpus_response,
    sample_models_response,
    sample_prices_response,
)


@respx.mock
def test_price_client_filters_and_caches(tmp_path: Path) -> None:
    api_key = make_sentinel("cevvo")
    prices_route = respx.get("https://api.cevvo.ai/v1/prices").mock(
        return_value=httpx.Response(
            200,
            json=sample_prices_response(),
            headers={
                "X-RateLimit-Limit": "100",
                "X-RateLimit-Remaining": "99",
                "X-RateLimit-Reset": "1700000000",
            },
        )
    )
    respx.get("https://api.cevvo.ai/v1/gpus").mock(
        return_value=httpx.Response(200, json=sample_gpus_response())
    )
    gpu_route = respx.get("https://api.cevvo.ai/v1/gpus/h100-sxm").mock(
        return_value=httpx.Response(
            200, json={"slug": "h100-sxm", "offers": [{"cloud": "RunPod", "on_demand_usd": 1.99}]}
        )
    )
    respx.get("https://api.cevvo.ai/v1/models").mock(
        return_value=httpx.Response(200, json=sample_models_response())
    )
    model_route = respx.get("https://api.cevvo.ai/v1/models/glm-5-3").mock(
        return_value=httpx.Response(200, json={"slug": "glm-5-3", "maker": "Z.ai"})
    )

    with Cevvo(api_key=api_key, env={"HOME": str(tmp_path)}, cache_ttl=600.0) as cv:
        sandboxes = cv.prices.sandboxes(kind="agent-sandbox", max=0.2, limit=1)
        assert len(sandboxes) == 1
        assert sandboxes[0]["slug"] == "daytona"
        assert cv.prices.last_rate_limit is not None
        assert cv.prices.last_rate_limit.remaining == 99

        all_agents = cv.prices.sandboxes(kind="agents")
        assert len(all_agents) == 3
        assert prices_route.call_count == 1

        cv.prices.clear_cache()
        cv.prices.raw()
        assert prices_route.call_count == 2

        gpus = cv.prices.gpus()
        assert [g["slug"] for g in gpus] == ["rtx-4090", "h100-sxm"]

        gpu_detail = cv.prices.gpu("h100-sxm")
        assert gpu_detail["slug"] == "h100-sxm"
        assert gpu_route.calls[0].request.headers["authorization"] == f"Bearer {api_key}"

        models = cv.prices.models(maker="deepseek")
        assert [m["slug"] for m in models] == ["deepseek-v4-1-flash-1017"]

        model_detail = cv.prices.model("glm-5-3")
        assert model_detail["slug"] == "glm-5-3"
        assert model_route.calls[0].request.headers["authorization"] == f"Bearer {api_key}"


@respx.mock
def test_price_client_redacts_api_key_in_error_responses(tmp_path: Path) -> None:
    api_key = make_sentinel("cevvo-secret")
    respx.get("https://api.cevvo.ai/v1/gpus/h100-sxm").mock(
        return_value=httpx.Response(
            401,
            json={"error": {"type": "invalid_api_key", "message": f"Rejected token {api_key}"}},
            headers={"Retry-After": "12"},
        )
    )

    with Cevvo(env={"HOME": str(tmp_path), "CEVVO_API_KEY": api_key}) as cv:
        with pytest.raises(CevvoError) as exc_info:
            cv.prices.gpu("h100-sxm")
        assert exc_info.value.status == 401
        assert exc_info.value.code == "invalid_api_key"
        assert exc_info.value.retry_after == 12
        assert api_key not in str(exc_info.value)
        assert "[REDACTED]" in str(exc_info.value)


@respx.mock
def test_price_client_sorts_cheapest_first_unpriced_last(tmp_path: Path) -> None:
    fixture = sample_prices_response()
    unpriced = dict(fixture["sandboxes"][0], slug="unpriced-cloud", ref_2cpu_4gib_hour_usd=None)
    fixture["sandboxes"].insert(0, unpriced)
    respx.get("https://api.cevvo.ai/v1/prices").mock(
        return_value=httpx.Response(200, json=fixture)
    )

    with Cevvo(env={"HOME": str(tmp_path)}) as cv:
        all_items = cv.prices.sandboxes()
        assert [s["slug"] for s in all_items] == [
            "cloud-browser",
            "daytona",
            "e2b",
            "modal-sandboxes",
            "unpriced-cloud",
        ]
        top_three = cv.prices.sandboxes(limit=3)
        assert [s["slug"] for s in top_three] == ["cloud-browser", "daytona", "e2b"]
        assert cv.prices.raw()["sandboxes"][0]["slug"] == "unpriced-cloud"


@pytest.mark.parametrize(
    ("value", "expected"),
    [
        (None, "-"),
        (float("nan"), "-"),
        (0, "$0"),
        (1234.6, "$1,235"),
        (1.005, "$1.00"),
        (1.99, "$1.99"),
        (2.1, "$2.10"),
        (0.15, "$0.15"),
        (0.1655, "$0.166"),
        (0.1656, "$0.166"),
        (0.0504, "$0.05"),
        (0.0162, "$0.016"),
        (0.0155, "$0.015"),
        (0.00000123, "$0.0000012"),
        (1.23e-7, "$1.2e-7"),
    ],
)
def test_format_usd_matches_ts_rules(value: float | None, expected: str) -> None:
    assert format_usd(value) == expected
