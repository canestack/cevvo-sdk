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
    AdapterCreateRequest,
    AdapterSandboxInfo,
    Cevvo,
    ExecResult,
    FixedSizeTier,
    ResolvedSize,
    select_fixed_size,
)
from helpers import make_sentinel, sample_prices_response


class _StubFiles:
    def __init__(self, adapter_id: str) -> None:
        self._id = adapter_id

    def read(self, remote_path: str) -> str:
        return f"content-{self._id}"

    def write(self, remote_path: str, content: str) -> None:
        return None


class _StubHandle:
    def __init__(
        self,
        adapter_id: str,
        provider_id: str,
        *,
        vcpu: int | float | None = None,
        memory_gib: int | float | None = None,
        image: str | None = None,
        prefix: str = "",
        on_stop: Callable[[str], None] | None = None,
    ) -> None:
        self._id = adapter_id
        self._prefix = prefix
        self._on_stop = on_stop
        self.provider_id = provider_id
        self.status = "running"
        self.vcpu = vcpu
        self.memory_gib = memory_gib
        self.image = image
        self.created_at: str | None = None
        self.files = _StubFiles(adapter_id)

    def exec(self, command: str, **kwargs: Any) -> ExecResult:
        return ExecResult(stdout=f"{self._prefix}{self._id}:{command}", stderr="", exit_code=0, duration_ms=1)

    def stop(self) -> None:
        if self._on_stop:
            self._on_stop(self.provider_id)


class _StubAdapter:
    def __init__(
        self,
        adapter_id: str,
        price_slug: str,
        *,
        tiers: list[FixedSizeTier] | None = None,
        fail_with: Callable[[AdapterContext], str] | None = None,
        on_stop: Callable[[str], None] | None = None,
    ) -> None:
        self.id = adapter_id
        self.price_slug = price_slug
        self._tiers = tiers
        self._fail_with = fail_with
        self._on_stop = on_stop

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize:
        if self._tiers is not None:
            tier = select_fixed_size(self._tiers, vcpu, memory_gib)
            if tier is None:
                raise RuntimeError("no size tier fits request")
            return ResolvedSize(vcpu=tier.vcpu, memory_gib=tier.memory_gib, usd_per_hour=tier.usd_per_hour)
        return ResolvedSize(vcpu=vcpu, memory_gib=memory_gib)

    def create(self, req: AdapterCreateRequest, ctx: AdapterContext) -> _StubHandle:
        if self._fail_with is not None:
            raise RuntimeError(ctx.redact(self._fail_with(ctx)))
        return _StubHandle(
            self.id,
            f"{self.id}-42",
            vcpu=req.vcpu,
            memory_gib=req.memory_gib,
            image=req.image,
            on_stop=self._on_stop,
        )

    def get(self, provider_id: str, ctx: AdapterContext) -> _StubHandle:
        return _StubHandle(self.id, provider_id, prefix="get:", on_stop=self._on_stop)

    def list(self, ctx: AdapterContext) -> list[AdapterSandboxInfo]:
        return [AdapterSandboxInfo(provider_id=f"{self.id}-42", status="running", vcpu=2, memory_gib=4)]

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        if self._on_stop:
            self._on_stop(provider_id)


@respx.mock
def test_router_picks_cheapest_records_state_and_stops_on_context_exit(tmp_path: Path) -> None:
    e2b_key = make_sentinel("e2b")
    daytona_key = make_sentinel("daytona")
    stopped: list[str] = []
    respx.get("https://api.cevvo.ai/v1/prices").mock(
        return_value=httpx.Response(200, json=sample_prices_response())
    )

    with Cevvo(
        policy="cheapest",
        env={"HOME": str(tmp_path), "E2B_API_KEY": e2b_key, "DAYTONA_API_KEY": daytona_key},
        adapters=[
            _StubAdapter("e2b", "e2b", on_stop=stopped.append),
            _StubAdapter("daytona", "daytona", on_stop=stopped.append),
            _StubAdapter("modal", "modal-sandboxes"),
        ],
    ) as cv:
        state_path = tmp_path / ".cevvo" / "state.json"
        with cv.sandboxes.create(vcpu=2, memory_gib=4) as sb:
            assert sb.id == "daytona:daytona-42"
            assert sb.provider == "daytona"
            assert sb.usd_per_hour == 0.15
            assert sb.route is not None
            assert sb.route.chosen == "daytona"
            assert next(c for c in sb.route.candidates if c.provider == "modal").status == "skipped"

            raw_state = state_path.read_text(encoding="utf-8")
            assert "daytona:daytona-42" in raw_state
            assert e2b_key not in raw_state
            assert daytona_key not in raw_state
            assert len(cv.sandboxes.list()) == 2
            assert cv.sandboxes.get(sb.id).exec("id").stdout == "get:daytona:id"

        assert stopped == ["daytona-42"]
        assert json.loads(state_path.read_text(encoding="utf-8"))["sandboxes"] == []


@respx.mock
def test_router_prefer_only_and_redacted_fallback(tmp_path: Path) -> None:
    e2b_key = make_sentinel("e2b-fail")
    daytona_key = make_sentinel("daytona-ok")
    respx.get("https://api.cevvo.ai/v1/prices").mock(
        return_value=httpx.Response(200, json=sample_prices_response())
    )

    with Cevvo(
        policy="prefer",
        prefer=["e2b", "daytona"],
        only=["e2b", "daytona"],
        env={"HOME": str(tmp_path), "E2B_API_KEY": e2b_key, "DAYTONA_API_KEY": daytona_key},
        adapters=[
            _StubAdapter("e2b", "e2b", fail_with=lambda _: f"quota hit using {e2b_key}"),
            _StubAdapter("daytona", "daytona"),
            _StubAdapter("modal", "modal-sandboxes"),
        ],
    ) as cv:
        sb = cv.sandboxes.create(vcpu=2, memory_gib=4)
        assert sb.provider == "daytona"
        assert sb.route is not None
        e2b_entry = next(c for c in sb.route.candidates if c.provider == "e2b")
        assert e2b_entry.status == "failed"
        assert e2b_entry.reason is not None
        assert e2b_key not in e2b_entry.reason
        assert "[REDACTED]" in e2b_entry.reason
        modal_entry = next(c for c in sb.route.candidates if c.provider == "modal")
        assert modal_entry.status == "skipped"
        assert "only" in (modal_entry.reason or "")


@respx.mock
def test_router_filters_needs_and_rejects_unpublished(tmp_path: Path) -> None:
    prices = sample_prices_response()
    prices["sandboxes"][0]["cpu_usd_per_vcpu_hour"] = 0.01
    prices["sandboxes"][0]["ram_usd_per_gib_hour"] = 0.01
    respx.get("https://api.cevvo.ai/v1/prices").mock(return_value=httpx.Response(200, json=prices))

    with Cevvo(
        env={
            "HOME": str(tmp_path),
            "E2B_API_KEY": make_sentinel("e2b"),
            "DAYTONA_API_KEY": make_sentinel("daytona"),
        },
        adapters=[_StubAdapter("e2b", "e2b"), _StubAdapter("daytona", "daytona")],
    ) as cv:
        gpu_sb = cv.sandboxes.create(vcpu=2, memory_gib=4, needs=["gpu", "persistence"])
        assert gpu_sb.provider == "daytona"
        assert gpu_sb.route is not None
        skipped_e2b = next(c for c in gpu_sb.route.candidates if c.provider == "e2b")
        assert skipped_e2b.status == "skipped"
        assert "gpu" in (skipped_e2b.reason or "")

        with pytest.raises(RuntimeError, match=r"ports \(not in /v1/prices\)"):
            cv.sandboxes.create(vcpu=2, memory_gib=4, needs=["ports"])


@respx.mock
def test_router_selects_smallest_fixed_size_tier(tmp_path: Path) -> None:
    respx.get("https://api.cevvo.ai/v1/prices").mock(
        return_value=httpx.Response(200, json=sample_prices_response())
    )
    fixed = _StubAdapter(
        "fixed-cloud",
        "fixed-cloud",
        tiers=[
            FixedSizeTier(vcpu=1, memory_gib=2, usd_per_hour=0.08),
            FixedSizeTier(vcpu=4, memory_gib=8, usd_per_hour=0.32),
            FixedSizeTier(vcpu=8, memory_gib=16, usd_per_hour=0.64),
        ],
    )
    with Cevvo(env={"HOME": str(tmp_path)}, adapters=[fixed]) as cv:
        sb = cv.sandboxes.create(vcpu=2, memory_gib=4)
        assert sb.usd_per_hour == 0.32
        assert sb.route is not None
        assert sb.route.candidates[0].billed_vcpu == 4
        assert sb.route.candidates[0].billed_memory_gib == 8
