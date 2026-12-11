"""Vast.ai GPU adapters (sync and async) using plain HTTPS requests via httpx.

API contract references (matching the TypeScript adapter):
- Base URL: https://console.vast.ai
- POST /api/v0/bundles, PUT /api/v0/asks/{id}
- GET /api/v0/ssh, POST /api/v0/ssh
- GET /api/v0/instances/{id}, GET /api/v1/instances, DELETE /api/v0/instances/{id}
"""

from __future__ import annotations

from collections.abc import Callable, Mapping
from dataclasses import dataclass
from datetime import datetime, timezone
import json
import math
from typing import Any
from urllib.parse import quote

import httpx

from ..redact import Redactor
from ..types import (
    AdapterContext,
    AdapterGpuInfo,
    AsyncAdapterContext,
    GpuAdapterLaunchRequest,
    GpuAvailabilityRequest,
    GpuAvailabilityResult,
    GpuPricingMode,
    GpuSshInfo,
    is_number,
    js_round,
    round_usd,
)
from .gpu_match import format_ssh_info, matches_chip_slug, normalize_ssh_public_key, vast_gpu_query
from .http import parse_json_response, perform_async_request, perform_request, require_credential

_API_BASE_URL = "https://console.vast.ai"
_DEFAULT_IMAGE = "vastai/base-image:@vastai-automatic-tag"
_DEFAULT_DISK_GB = 32


@dataclass(frozen=True)
class _VastTarget:
    offer_id: int
    bid_price: float | None = None
    geolocation: str | None = None


def _make_auth_headers(api_key: str) -> Callable[[Mapping[str, str] | None], dict[str, str]]:
    def _headers(extra: Mapping[str, str] | None = None) -> dict[str, str]:
        headers = {"Authorization": f"Bearer {api_key}"}
        if extra:
            headers.update(extra)
        return headers

    return _headers


def _extract_ssh(instance: Mapping[str, Any]) -> GpuSshInfo | None:
    ssh_host = instance.get("ssh_host")
    ssh_port = instance.get("ssh_port")
    if isinstance(ssh_host, str) and ssh_host and is_number(ssh_port) and ssh_port > 0:
        return format_ssh_info("root", ssh_host, ssh_port)
    ports = instance.get("ports")
    public_ip = instance.get("public_ipaddr")
    if isinstance(ports, dict) and isinstance(public_ip, str) and public_ip:
        tcp22 = ports.get("22/tcp")
        if isinstance(tcp22, list) and tcp22 and isinstance(tcp22[0], dict):
            raw_port = tcp22[0].get("HostPort")
            if raw_port is not None and not isinstance(raw_port, bool):
                try:
                    mapped = float(raw_port)
                except (TypeError, ValueError):
                    mapped = math.nan
                if math.isfinite(mapped) and mapped > 0:
                    return format_ssh_info("root", public_ip, mapped)
    return None


def _instance_to_info(instance: Mapping[str, Any]) -> AdapterGpuInfo:
    status = str(
        instance.get("actual_status")
        or instance.get("cur_state")
        or instance.get("intended_status")
        or "unknown"
    )
    raw_count = instance.get("num_gpus")
    count = int(raw_count) if is_number(raw_count) else None
    raw_dph = instance.get("dph_total")
    usd_per_hour = round_usd(float(raw_dph)) if is_number(raw_dph) else None
    usd_per_gpu_hour = (
        round_usd(usd_per_hour / count)
        if usd_per_hour is not None and count is not None and count > 0
        else None
    )
    raw_is_bid = instance.get("is_bid")
    pricing: GpuPricingMode | None = (
        ("spot" if raw_is_bid else "on-demand") if isinstance(raw_is_bid, bool) else None
    )
    raw_start = instance.get("start_date")
    created_at: str | None = None
    if is_number(raw_start) and raw_start > 0:
        dt = datetime.fromtimestamp(float(raw_start), tz=timezone.utc)
        created_at = dt.isoformat(timespec="milliseconds").replace("+00:00", "Z")
    return AdapterGpuInfo(
        provider_id=str(instance["id"]),
        status=status,
        chip=str(instance["gpu_name"]) if instance.get("gpu_name") else None,
        count=count,
        pricing=pricing,
        region=str(instance["geolocation"]) if instance.get("geolocation") else None,
        image=str(instance["image_uuid"]) if instance.get("image_uuid") else None,
        usd_per_hour=usd_per_hour,
        usd_per_gpu_hour=usd_per_gpu_hour,
        ssh=_extract_ssh(instance),
        created_at=created_at,
        has_ssh=True,
    )


def _check_destroy_response(res: httpx.Response, redact: Redactor) -> None:
    text = res.text
    if not text:
        return
    try:
        parsed = json.loads(text)
    except ValueError:
        return
    if isinstance(parsed, dict) and parsed.get("success") is False:
        msg = parsed.get("msg") or "unknown error"
        raise RuntimeError(f"Vast.ai failed to destroy instance: {redact(str(msg))}")


def _build_bundle_body(req: GpuAvailabilityRequest) -> dict[str, Any]:
    query = vast_gpu_query(req.chip)
    is_spot = req.pricing == "spot"
    body: dict[str, Any] = {
        "limit": 25,
        "type": "bid" if is_spot else "ondemand",
        "verified": {"eq": True},
        "rentable": {"eq": True},
        "rented": {"eq": False},
        "num_gpus": {"eq": req.count},
        "gpu_name": {"in": query.names},
        "order": [["min_bid" if is_spot else "dph_total", "asc"]],
    }
    if query.min_ram_mb is not None or query.max_ram_mb is not None:
        gpu_ram: dict[str, int] = {}
        if query.min_ram_mb is not None:
            gpu_ram["gte"] = query.min_ram_mb
        if query.max_ram_mb is not None:
            gpu_ram["lte"] = query.max_ram_mb
        body["gpu_ram"] = gpu_ram
    return body


def _offer_label_with_ram(offer: Mapping[str, Any]) -> str:
    gpu_name = str(offer.get("gpu_name") or "")
    gpu_ram = offer.get("gpu_ram")
    if not is_number(gpu_ram):
        return gpu_name
    return f"{gpu_name} {js_round(float(gpu_ram) / 1024)}GB"


def _select_availability(req: GpuAvailabilityRequest, payload: Any) -> GpuAvailabilityResult:
    is_spot = req.pricing == "spot"
    offers = payload.get("offers") if isinstance(payload, dict) and isinstance(payload.get("offers"), list) else []
    requested_region = req.region.strip().lower() if req.region and req.region.strip() else None
    matching: list[tuple[float, dict[str, Any]]] = []

    for offer in offers:
        if not isinstance(offer, dict):
            continue
        if offer.get("rentable") is False:
            continue
        if offer.get("num_gpus") != req.count:
            continue
        if not matches_chip_slug(req.chip, [offer.get("gpu_name"), _offer_label_with_ram(offer)]):
            continue
        geo = str(offer.get("geolocation") or "")
        if requested_region is not None and requested_region not in geo.lower():
            continue
        raw_price = offer.get("min_bid") if is_spot else offer.get("dph_total")
        if not is_number(raw_price) or raw_price <= 0:
            continue
        matching.append((round_usd(float(raw_price)), offer))

    matching.sort(key=lambda pair: pair[0])
    if not matching:
        suffix = f' matching region "{req.region}"' if requested_region is not None else ""
        return GpuAvailabilityResult(
            available=False,
            reason=f"no live {req.pricing} capacity for {req.count}x {req.chip} on Vast.ai{suffix}",
        )

    total_usd, cheapest = matching[0]
    geo_val = str(cheapest["geolocation"]) if cheapest.get("geolocation") else None
    return GpuAvailabilityResult(
        available=True,
        usd_per_hour=total_usd,
        usd_per_gpu_hour=round_usd(total_usd / req.count),
        region=geo_val,
        target=_VastTarget(
            offer_id=int(cheapest["id"]),
            bid_price=total_usd if is_spot else None,
            geolocation=geo_val,
        ),
    )


def _has_ssh_key(existing: Any, target_body: str) -> bool:
    if not isinstance(existing, list):
        return False
    return any(
        isinstance(item, dict)
        and isinstance(item.get("key"), str)
        and normalize_ssh_public_key(item["key"]) == target_body
        for item in existing
    )


def _build_ask_body(req: GpuAdapterLaunchRequest, target: _VastTarget) -> dict[str, Any]:
    body: dict[str, Any] = {
        "image": (req.image or "").strip() or _DEFAULT_IMAGE,
        "runtype": "ssh",
        "disk": _DEFAULT_DISK_GB,
        "target_state": "running",
    }
    if req.name and req.name.strip():
        body["label"] = req.name.strip()
    if req.pricing == "spot" and target.bid_price is not None:
        body["price"] = target.bid_price
    return body


def _extract_contract_id(created: Any, redact: Redactor) -> str:
    if (
        not isinstance(created, dict)
        or created.get("success") is False
        or created.get("new_contract") is None
    ):
        msg = created.get("msg") if isinstance(created, dict) else None
        raise RuntimeError(f"Vast.ai did not create an instance: {redact(str(msg or 'missing new_contract'))}")
    return str(created["new_contract"])


def _extract_instance(detail: Any, provider_id: str) -> Mapping[str, Any]:
    instance = detail.get("instances") if isinstance(detail, dict) else None
    if not isinstance(instance, dict) or instance.get("id") is None:
        raise RuntimeError(f'Vast.ai returned no instance details for id "{provider_id}".')
    return instance


class _VastHandle:
    def __init__(self, instance: Mapping[str, Any], api_key: str, ctx: AdapterContext) -> None:
        info = _instance_to_info(instance)
        self.provider_id = info.provider_id
        self.status = info.status
        self.chip = info.chip
        self.count = info.count
        self.pricing = info.pricing
        self.region = info.region
        self.image = info.image
        self.usd_per_hour = info.usd_per_hour
        self.ssh = info.ssh
        self.created_at = info.created_at
        self._headers_fn = _make_auth_headers(api_key)
        self._ctx = ctx

    def stop(self) -> None:
        res = perform_request(
            self._ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/api/v0/instances/{quote(self.provider_id, safe='')}",
            "Vast.ai",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )
        _check_destroy_response(res, self._ctx.redact)

    def __repr__(self) -> str:
        return f"_VastHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class _AsyncVastHandle:
    def __init__(self, instance: Mapping[str, Any], api_key: str, ctx: AsyncAdapterContext) -> None:
        info = _instance_to_info(instance)
        self.provider_id = info.provider_id
        self.status = info.status
        self.chip = info.chip
        self.count = info.count
        self.pricing = info.pricing
        self.region = info.region
        self.image = info.image
        self.usd_per_hour = info.usd_per_hour
        self.ssh = info.ssh
        self.created_at = info.created_at
        self._headers_fn = _make_auth_headers(api_key)
        self._ctx = ctx

    async def stop(self) -> None:
        res = await perform_async_request(
            self._ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/api/v0/instances/{quote(self.provider_id, safe='')}",
            "Vast.ai",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )
        _check_destroy_response(res, self._ctx.redact)

    def __repr__(self) -> str:
        return f"_AsyncVastHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class VastAdapter:
    id = "vast"
    cloud_aliases = ("vast", "vast.ai", "vastai")

    def check_availability(
        self, req: GpuAvailabilityRequest, ctx: AdapterContext
    ) -> GpuAvailabilityResult:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        res = perform_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/api/v0/bundles",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json=_build_bundle_body(req),
        )
        return _select_availability(req, parse_json_response(res, "Vast.ai", ctx.redact))

    def _ensure_ssh_key(self, ssh_public_key: str, api_key: str, ctx: AdapterContext) -> None:
        trimmed = ssh_public_key.strip()
        headers_fn = _make_auth_headers(api_key)
        list_res = perform_request(
            ctx.client, "GET", f"{_API_BASE_URL}/api/v0/ssh", "Vast.ai", ctx.redact, headers=headers_fn(None)
        )
        existing = parse_json_response(list_res, "Vast.ai", ctx.redact)
        if _has_ssh_key(existing, normalize_ssh_public_key(trimmed)):
            return
        perform_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/api/v0/ssh",
            "Vast.ai",
            ctx.redact,
            headers=headers_fn({"Content-Type": "application/json"}),
            json={"ssh_key": trimmed},
        )

    def launch(self, req: GpuAdapterLaunchRequest, ctx: AdapterContext) -> _VastHandle:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        if isinstance(req.target, _VastTarget):
            target = req.target
        else:
            avail = self.check_availability(
                GpuAvailabilityRequest(
                    chip=req.chip, count=req.count, pricing=req.pricing, region=req.region
                ),
                ctx,
            )
            if not avail.available or not isinstance(avail.target, _VastTarget):
                raise RuntimeError(
                    avail.reason or f"No live capacity for {req.count}x {req.chip} on Vast.ai."
                )
            target = avail.target

        if req.ssh_public_key and req.ssh_public_key.strip():
            self._ensure_ssh_key(req.ssh_public_key, api_key, ctx)

        res = perform_request(
            ctx.client,
            "PUT",
            f"{_API_BASE_URL}/api/v0/asks/{quote(str(target.offer_id), safe='')}",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json=_build_ask_body(req, target),
        )
        contract_id = _extract_contract_id(parse_json_response(res, "Vast.ai", ctx.redact), ctx.redact)
        return self.get(contract_id, ctx)

    def get(self, provider_id: str, ctx: AdapterContext) -> _VastHandle:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        res = perform_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/api/v0/instances/{quote(provider_id, safe='')}",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        instance = _extract_instance(parse_json_response(res, "Vast.ai", ctx.redact), provider_id)
        return _VastHandle(instance, api_key, ctx)

    def list(self, ctx: AdapterContext) -> list[AdapterGpuInfo]:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        headers_fn = _make_auth_headers(api_key)
        results: list[AdapterGpuInfo] = []
        seen_tokens: set[str] = set()
        after_token: str | None = None
        while True:
            url = (
                f"{_API_BASE_URL}/api/v1/instances?after_token={quote(after_token, safe='')}"
                if after_token
                else f"{_API_BASE_URL}/api/v1/instances"
            )
            res = perform_request(ctx.client, "GET", url, "Vast.ai", ctx.redact, headers=headers_fn(None))
            page = parse_json_response(res, "Vast.ai", ctx.redact)
            items = page.get("instances") if isinstance(page, dict) and isinstance(page.get("instances"), list) else []
            for instance in items:
                if isinstance(instance, dict):
                    results.append(_instance_to_info(instance))
            nxt = page.get("next_token") if isinstance(page, dict) else None
            if not isinstance(nxt, str) or not nxt or nxt in seen_tokens:
                break
            seen_tokens.add(nxt)
            after_token = nxt
        return results

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        res = perform_request(
            ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/api/v0/instances/{quote(provider_id, safe='')}",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        _check_destroy_response(res, ctx.redact)


class AsyncVastAdapter:
    id = "vast"
    cloud_aliases = ("vast", "vast.ai", "vastai")

    async def check_availability(
        self, req: GpuAvailabilityRequest, ctx: AsyncAdapterContext
    ) -> GpuAvailabilityResult:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        res = await perform_async_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/api/v0/bundles",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json=_build_bundle_body(req),
        )
        return _select_availability(req, parse_json_response(res, "Vast.ai", ctx.redact))

    async def _ensure_ssh_key(
        self, ssh_public_key: str, api_key: str, ctx: AsyncAdapterContext
    ) -> None:
        trimmed = ssh_public_key.strip()
        headers_fn = _make_auth_headers(api_key)
        list_res = await perform_async_request(
            ctx.client, "GET", f"{_API_BASE_URL}/api/v0/ssh", "Vast.ai", ctx.redact, headers=headers_fn(None)
        )
        existing = parse_json_response(list_res, "Vast.ai", ctx.redact)
        if _has_ssh_key(existing, normalize_ssh_public_key(trimmed)):
            return
        await perform_async_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/api/v0/ssh",
            "Vast.ai",
            ctx.redact,
            headers=headers_fn({"Content-Type": "application/json"}),
            json={"ssh_key": trimmed},
        )

    async def launch(
        self, req: GpuAdapterLaunchRequest, ctx: AsyncAdapterContext
    ) -> _AsyncVastHandle:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        if isinstance(req.target, _VastTarget):
            target = req.target
        else:
            avail = await self.check_availability(
                GpuAvailabilityRequest(
                    chip=req.chip, count=req.count, pricing=req.pricing, region=req.region
                ),
                ctx,
            )
            if not avail.available or not isinstance(avail.target, _VastTarget):
                raise RuntimeError(
                    avail.reason or f"No live capacity for {req.count}x {req.chip} on Vast.ai."
                )
            target = avail.target

        if req.ssh_public_key and req.ssh_public_key.strip():
            await self._ensure_ssh_key(req.ssh_public_key, api_key, ctx)

        res = await perform_async_request(
            ctx.client,
            "PUT",
            f"{_API_BASE_URL}/api/v0/asks/{quote(str(target.offer_id), safe='')}",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json=_build_ask_body(req, target),
        )
        contract_id = _extract_contract_id(parse_json_response(res, "Vast.ai", ctx.redact), ctx.redact)
        return await self.get(contract_id, ctx)

    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> _AsyncVastHandle:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/api/v0/instances/{quote(provider_id, safe='')}",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        instance = _extract_instance(parse_json_response(res, "Vast.ai", ctx.redact), provider_id)
        return _AsyncVastHandle(instance, api_key, ctx)

    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterGpuInfo]:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        headers_fn = _make_auth_headers(api_key)
        results: list[AdapterGpuInfo] = []
        seen_tokens: set[str] = set()
        after_token: str | None = None
        while True:
            url = (
                f"{_API_BASE_URL}/api/v1/instances?after_token={quote(after_token, safe='')}"
                if after_token
                else f"{_API_BASE_URL}/api/v1/instances"
            )
            res = await perform_async_request(
                ctx.client, "GET", url, "Vast.ai", ctx.redact, headers=headers_fn(None)
            )
            page = parse_json_response(res, "Vast.ai", ctx.redact)
            items = page.get("instances") if isinstance(page, dict) and isinstance(page.get("instances"), list) else []
            for instance in items:
                if isinstance(instance, dict):
                    results.append(_instance_to_info(instance))
            nxt = page.get("next_token") if isinstance(page, dict) else None
            if not isinstance(nxt, str) or not nxt or nxt in seen_tokens:
                break
            seen_tokens.add(nxt)
            after_token = nxt
        return results

    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "VAST_API_KEY", "Vast.ai")
        res = await perform_async_request(
            ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/api/v0/instances/{quote(provider_id, safe='')}",
            "Vast.ai",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        _check_destroy_response(res, ctx.redact)


vast_adapter = VastAdapter()
async_vast_adapter = AsyncVastAdapter()
