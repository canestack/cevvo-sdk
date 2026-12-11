from __future__ import annotations

from collections.abc import Callable
import json
from pathlib import Path
from typing import Any

import httpx
import pytest
import respx

from cevvo import (
    AdapterContext,
    AdapterGpuInfo,
    Cevvo,
    GpuAdapterLaunchRequest,
    GpuAvailabilityRequest,
    GpuAvailabilityResult,
    GpuSshInfo,
    LaunchCancelledError,
    parse_sold_as_counts,
)
from helpers import make_sentinel


class _StubGpuHandle:
    def __init__(
        self,
        adapter_id: str,
        provider_id: str,
        events: list[str],
        *,
        req: GpuAdapterLaunchRequest | None = None,
        billed: float | None = None,
    ) -> None:
        self.provider_id = provider_id
        self.status = "running"
        self.chip = req.chip if req else None
        self.count = req.count if req else None
        self.pricing = req.pricing if req else None
        self.region = (req.region or "us-east-1") if req else None
        self.image = req.image if req else None
        self.usd_per_hour = billed
        self.ssh: GpuSshInfo | None = GpuSshInfo(
            host=f"{adapter_id}.example",
            port=2222,
            user="root",
            command=f"ssh -p 2222 root@{adapter_id}.example",
        )
        self.created_at: str | None = "2026-12-11T00:00:00Z" if req else None
        self._events = events

    def stop(self) -> None:
        self._events.append(f"stop:{self.provider_id}")


class _StubGpuAdapterNoAvail:
    def __init__(
        self,
        adapter_id: str,
        aliases: tuple[str, ...],
        *,
        events: list[str] | None = None,
        launch_error: Callable[[AdapterContext], str] | None = None,
        billed: float | None = None,
    ) -> None:
        self.id = adapter_id
        self.cloud_aliases = aliases
        self._events = events if events is not None else []
        self._launch_error = launch_error
        self._billed = billed

    def launch(self, req: GpuAdapterLaunchRequest, ctx: AdapterContext) -> _StubGpuHandle:
        self._events.append(f"launch:{self.id}")
        if self._launch_error is not None:
            raise RuntimeError(ctx.redact(self._launch_error(ctx)))
        return _StubGpuHandle(self.id, f"{self.id}-gpu-1", self._events, req=req, billed=self._billed)

    def get(self, provider_id: str, ctx: AdapterContext) -> _StubGpuHandle:
        return _StubGpuHandle(self.id, provider_id, self._events)

    def list(self, ctx: AdapterContext) -> list[AdapterGpuInfo]:
        return [
            AdapterGpuInfo(
                provider_id=f"{self.id}-gpu-1",
                status="running",
                chip="h100-sxm",
                count=1,
                ssh=GpuSshInfo(
                    host=f"{self.id}.example",
                    port=2222,
                    user="root",
                    command=f"ssh -p 2222 root@{self.id}.example",
                ),
            )
        ]

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        self._events.append(f"stop:{provider_id}")


class _StubGpuAdapter(_StubGpuAdapterNoAvail):
    def __init__(
        self,
        adapter_id: str,
        aliases: tuple[str, ...],
        *,
        events: list[str] | None = None,
        avail: GpuAvailabilityResult | None = None,
        launch_error: Callable[[AdapterContext], str] | None = None,
    ) -> None:
        super().__init__(adapter_id, aliases, events=events, launch_error=launch_error)
        self._avail = avail

    def check_availability(
        self, req: GpuAvailabilityRequest, ctx: AdapterContext
    ) -> GpuAvailabilityResult:
        self._events.append(f"avail:{self.id}")
        if self._avail is not None:
            return self._avail
        return GpuAvailabilityResult(available=True, region="us-east-1", target={"picked": self.id})


def test_parse_sold_as_counts() -> None:
    assert parse_sold_as_counts(None) is None
    assert parse_sold_as_counts(True) is None
    assert parse_sold_as_counts(8) == [8]
    assert parse_sold_as_counts([8, 1, 4, 2, 4]) == [1, 2, 4, 8]
    assert parse_sold_as_counts("1x, 2x, 4x, 8x") == [1, 2, 4, 8]
    assert parse_sold_as_counts("8x H100 (80 GB)") == [8]
    assert parse_sold_as_counts("1-4") == [1, 2, 3, 4]
    assert parse_sold_as_counts("per GPU") is None


@respx.mock
def test_gpu_router_sold_as_spot_and_state_preservation(tmp_path: Path) -> None:
    state_path = tmp_path / ".cevvo" / "state.json"
    state_path.parent.mkdir(mode=0o700)
    state_path.write_text(
        json.dumps(
            {
                "sandboxes": [
                    {
                        "id": "e2b:sb-keep",
                        "provider": "e2b",
                        "providerId": "sb-keep",
                        "createdAt": "2026-12-11T00:00:00Z",
                    }
                ]
            }
        ),
        encoding="utf-8",
    )
    cevvo_key = make_sentinel("cevvo")
    runpod_key = make_sentinel("runpod")
    lambda_key = make_sentinel("lambda")
    vast_key = make_sentinel("vast")

    respx.get("https://api.cevvo.ai/v1/gpus/h100-sxm").mock(
        return_value=httpx.Response(
            200,
            json={
                "slug": "h100-sxm",
                "offers": [
                    {"cloud": "Lambda", "on_demand_usd": 1.75, "spot_usd": None, "sold_as": [8]},
                    {"cloud": "RunPod", "on_demand_usd": 2.1, "spot_usd": None, "sold_as": "1x, 2x, 4x, 8x"},
                    {"cloud": "Vast.ai", "on_demand_usd": 2.4, "spot_usd": 1.35, "sold_as": "1x, 2x, 4x, 8x"},
                ],
            },
        )
    )

    with Cevvo(
        env={
            "HOME": str(tmp_path),
            "CEVVO_API_KEY": cevvo_key,
            "RUNPOD_API_KEY": runpod_key,
            "LAMBDA_API_KEY": lambda_key,
            "VAST_API_KEY": vast_key,
        },
        gpu_adapters=[
            _StubGpuAdapter("runpod", ("runpod",)),
            _StubGpuAdapter("lambda", ("lambda",)),
            _StubGpuAdapter("vast", ("vast.ai",)),
        ],
    ) as cv:
        one = cv.gpus.launch(chip="h100-sxm", count=1, pricing="on-demand")
        assert one.id == "runpod:runpod-gpu-1"
        assert one.usd_per_hour == 2.1
        assert one.route is not None and one.route.price_source == "cevvo"
        skipped_lambda = next(c for c in one.route.candidates if c.provider == "lambda")
        assert skipped_lambda.status == "skipped"
        assert "8x" in (skipped_lambda.reason or "")

        eight = cv.gpus.launch(chip="h100-sxm", count=8, pricing="on-demand")
        assert eight.provider == "lambda"
        assert eight.usd_per_gpu_hour == 1.75
        assert eight.usd_per_hour == 14

        spot = cv.gpus.launch(chip="h100-sxm", count=1, pricing="spot")
        assert spot.provider == "vast"
        assert spot.usd_per_hour == 1.35

        assert len(cv.gpus.list()) == 3
        reattached = cv.gpus.get("runpod:runpod-gpu-1")
        assert reattached.ssh is not None
        assert reattached.ssh.command == "ssh -p 2222 root@runpod.example"
        assert reattached.usd_per_hour == 2.1

        raw_state = state_path.read_text(encoding="utf-8")
        for secret in (cevvo_key, runpod_key, lambda_key, vast_key):
            assert secret not in raw_state
            assert secret not in repr(cv)
            assert secret not in json.dumps(cv.to_dict())

        one.stop()
        parsed_state = json.loads(state_path.read_text(encoding="utf-8"))
        assert [s["id"] for s in parsed_state["sandboxes"]] == ["e2b:sb-keep"]
        assert all(g["id"] != "runpod:runpod-gpu-1" for g in parsed_state["gpus"])


@respx.mock
def test_gpu_router_fallback_and_secret_redaction(tmp_path: Path) -> None:
    runpod_key = make_sentinel("runpod")
    events: list[str] = []
    respx.get("https://api.cevvo.ai/v1/gpus/h100-sxm").mock(
        return_value=httpx.Response(
            200,
            json={
                "slug": "h100-sxm",
                "offers": [
                    {"cloud": "Vast.ai", "on_demand_usd": 1.5, "sold_as": [1]},
                    {"cloud": "RunPod", "on_demand_usd": 2.0, "sold_as": [1]},
                    {"cloud": "Lambda", "on_demand_usd": 2.5, "sold_as": [1]},
                ],
            },
        )
    )

    with Cevvo(
        env={
            "HOME": str(tmp_path),
            "CEVVO_API_KEY": make_sentinel("cevvo"),
            "RUNPOD_API_KEY": runpod_key,
            "LAMBDA_API_KEY": make_sentinel("lambda"),
            "VAST_API_KEY": make_sentinel("vast"),
        },
        gpu_adapters=[
            _StubGpuAdapter(
                "vast",
                ("vast.ai",),
                events=events,
                avail=GpuAvailabilityResult(available=False, reason="no live capacity on Vast.ai"),
            ),
            _StubGpuAdapter(
                "runpod",
                ("runpod",),
                events=events,
                launch_error=lambda _: f"host error using {runpod_key}",
            ),
            _StubGpuAdapter("lambda", ("lambda",), events=events),
        ],
    ) as cv:
        machine = cv.gpus.launch(chip="h100-sxm", count=1)
        assert machine.provider == "lambda"
        assert events == ["avail:vast", "avail:runpod", "launch:runpod", "avail:lambda", "launch:lambda"]
        assert machine.route is not None
        failed = next(c for c in machine.route.candidates if c.provider == "runpod")
        assert failed.status == "failed"
        assert failed.reason is not None
        assert runpod_key not in failed.reason
        assert "[REDACTED]" in failed.reason


def test_gpu_router_direct_pricing_confirm_and_private_key_rejection(tmp_path: Path) -> None:
    notices: list[str] = []
    events: list[str] = []
    with Cevvo(
        env={
            "HOME": str(tmp_path),
            "RUNPOD_API_KEY": make_sentinel("rp"),
            "VAST_API_KEY": make_sentinel("vast"),
        },
        gpu_adapters=[
            _StubGpuAdapter("runpod", ("runpod",), events=events, avail=GpuAvailabilityResult(available=True, usd_per_hour=2.4)),
            _StubGpuAdapter("vast", ("vast.ai",), events=events, avail=GpuAvailabilityResult(available=True, usd_per_hour=1.8)),
        ],
    ) as cv:
        with cv.gpus.launch(chip="h100-sxm", on_notice=notices.append) as machine:
            assert machine.provider == "vast"
            assert machine.usd_per_hour == 1.8
            assert machine.route is not None and machine.route.price_source == "provider"
        assert "stop:vast-gpu-1" in events
        assert len(notices) == 1 and "CEVVO_API_KEY" in notices[0]

        events.clear()
        with pytest.raises(LaunchCancelledError):
            cv.gpus.launch(chip="h100-sxm", confirm=lambda _: False)
        assert not any(e.startswith("launch:") for e in events)

        with pytest.raises(ValueError, match="public key"):
            cv.gpus.launch(
                chip="h100-sxm",
                ssh_public_key="-----BEGIN OPENSSH PRIVATE KEY-----\nabc\n-----END OPENSSH PRIVATE KEY-----",
            )

    with Cevvo(
        env={"HOME": str(tmp_path), "RUNPOD_API_KEY": make_sentinel("rp")},
        gpu_adapters=[_StubGpuAdapterNoAvail("runpod", ("runpod",))],
    ) as no_price_cv:
        with pytest.raises(RuntimeError, match="CEVVO_API_KEY is not set"):
            no_price_cv.gpus.launch(chip="h100-sxm")
