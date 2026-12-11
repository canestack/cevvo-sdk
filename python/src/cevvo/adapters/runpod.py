"""RunPod GPU adapters (sync and async) using RunPod REST API v2.

API contract references (matching the TypeScript adapter):
- https://docs.runpod.io/api-reference-v2/overview (base URL https://api.runpod.io)
- GET /v2/catalog/gpus?include=AVAILABILITY&product=POD&count=<n>
- POST /v2/pods, GET /v2/pods, GET /v2/pods/{id}, DELETE /v2/pods/{id}
"""

from __future__ import annotations

from collections.abc import Callable, Mapping
from dataclasses import dataclass
import re
from typing import Any, Literal
from urllib.parse import quote, urlencode

from ..types import (
    AdapterContext,
    AdapterGpuInfo,
    AsyncAdapterContext,
    GpuAdapterLaunchRequest,
    GpuAvailabilityRequest,
    GpuAvailabilityResult,
    GpuSshInfo,
    is_number,
    round_usd,
)
from .gpu_match import format_ssh_info, matches_chip_slug
from .http import parse_json_response, perform_async_request, perform_request, require_credential

_API_BASE_URL = "https://api.runpod.io"
_DEFAULT_IMAGE = "runpod/pytorch:1.0.2-cu1281-torch280-ubuntu2404"
_SLUG_CLEAN_RE = re.compile(r"[^a-z0-9-]+")
_RunpodCloud = Literal["SECURE", "COMMUNITY"]


@dataclass(frozen=True)
class _RunpodTarget:
    gpu_id: str
    cloud: _RunpodCloud
    data_center_id: str | None = None


def _make_auth_headers(api_key: str) -> Callable[[Mapping[str, str] | None], dict[str, str]]:
    def _headers(extra: Mapping[str, str] | None = None) -> dict[str, str]:
        headers = {"Authorization": f"Bearer {api_key}"}
        if extra:
            headers.update(extra)
        return headers

    return _headers


def _is_in_stock(availability: Any) -> bool:
    return isinstance(availability, str) and bool(availability.strip()) and availability.strip().upper() != "NONE"


def _extract_ssh(pod: Mapping[str, Any]) -> GpuSshInfo | None:
    status = str(pod.get("status") or "").upper()
    is_stopped = status in ("EXITED", "TERMINATED")
    ssh = pod.get("ssh")
    if not isinstance(ssh, dict):
        return None
    direct = None if is_stopped else ssh.get("direct")
    endpoint = direct if isinstance(direct, dict) else ssh.get("proxy")
    if not isinstance(endpoint, dict):
        return None
    host = endpoint.get("host")
    username = endpoint.get("username")
    if not isinstance(host, str) or not host or not isinstance(username, str) or not username:
        return None
    port = endpoint.get("port")
    command = endpoint.get("command")
    return format_ssh_info(
        username,
        host,
        port if is_number(port) else 22,
        command if isinstance(command, str) else None,
    )


def _pod_to_info(pod: Mapping[str, Any]) -> AdapterGpuInfo:
    gpu = pod.get("gpu") if isinstance(pod.get("gpu"), dict) else None
    raw_count = gpu.get("count") if gpu else None
    count = int(raw_count) if is_number(raw_count) else None
    raw_cost = pod.get("cost")
    usd_per_hour = round_usd(float(raw_cost)) if is_number(raw_cost) else None
    usd_per_gpu_hour = (
        round_usd(usd_per_hour / count)
        if usd_per_hour is not None and count is not None and count > 0
        else None
    )
    return AdapterGpuInfo(
        provider_id=str(pod["id"]),
        status=str(pod.get("status") or "unknown").lower(),
        chip=str(gpu["id"]) if gpu and gpu.get("id") else None,
        count=count,
        pricing="on-demand",
        region=str(pod["dataCenterId"]) if pod.get("dataCenterId") else None,
        image=str(pod["image"]) if pod.get("image") else None,
        usd_per_hour=usd_per_hour,
        usd_per_gpu_hour=usd_per_gpu_hour,
        ssh=_extract_ssh(pod),
        created_at=str(pod["createdAt"]) if pod.get("createdAt") else None,
        has_ssh=True,
    )


def _catalog_url(count: int) -> str:
    params = urlencode({"include": "AVAILABILITY", "product": "POD", "count": str(count)})
    return f"{_API_BASE_URL}/v2/catalog/gpus?{params}"


def _select_catalog_availability(
    req: GpuAvailabilityRequest, catalog: Any
) -> GpuAvailabilityResult:
    gpus = catalog.get("gpus") if isinstance(catalog, dict) and isinstance(catalog.get("gpus"), list) else []
    matches: list[dict[str, Any]] = []
    for gpu in gpus:
        if not isinstance(gpu, dict):
            continue
        mem = gpu.get("memory")
        name = gpu.get("name")
        with_mem = f"{name} {mem}GB" if is_number(mem) and isinstance(name, str) else None
        if matches_chip_slug(req.chip, [gpu.get("id"), name, with_mem]):
            matches.append(gpu)

    if not matches:
        return GpuAvailabilityResult(
            available=False, reason=f'chip "{req.chip}" not found in RunPod catalog'
        )

    requested_region = req.region.strip().lower() if req.region and req.region.strip() else None
    max_seen_count = 0
    saw_region_match = False
    saw_capacity = False
    best: tuple[str, _RunpodCloud, float, str | None] | None = None

    for gpu in matches:
        raw_dcs = gpu.get("dataCenters")
        data_centers = [dc for dc in raw_dcs if isinstance(dc, dict)] if isinstance(raw_dcs, list) else []
        chosen_dc: str | None = None
        if requested_region is not None:
            dc = next(
                (entry for entry in data_centers if str(entry.get("id", "")).lower() == requested_region),
                None,
            )
            if dc is None:
                continue
            saw_region_match = True
            has_stock = (
                _is_in_stock(dc["availability"])
                if "availability" in dc
                else _is_in_stock(gpu.get("availability"))
            )
            chosen_dc = str(dc["id"])
        else:
            open_dc = next((entry for entry in data_centers if _is_in_stock(entry.get("availability"))), None)
            avail_val = gpu.get("availability")
            has_stock = _is_in_stock(avail_val) if avail_val is not None else open_dc is not None
            chosen_dc = str(open_dc["id"]) if open_dc is not None else None

        if not has_stock:
            continue
        saw_capacity = True

        max_count = gpu.get("maxCount") if isinstance(gpu.get("maxCount"), dict) else {}
        price = gpu.get("price") if isinstance(gpu.get("price"), dict) else {}
        tiers: tuple[tuple[_RunpodCloud, bool, Any, Any], ...] = (
            ("COMMUNITY", bool(gpu.get("community")), max_count.get("community"), price.get("community")),
            ("SECURE", bool(gpu.get("secure")), max_count.get("secure"), price.get("secure")),
        )
        for cloud, enabled, tier_max, tier_price in tiers:
            if not enabled:
                continue
            if is_number(tier_max) and tier_max > max_seen_count:
                max_seen_count = int(tier_max)
            if not is_number(tier_max) or tier_max < req.count:
                continue
            if not is_number(tier_price) or tier_price <= 0:
                continue
            if best is None or float(tier_price) < best[2]:
                best = (str(gpu["id"]), cloud, round_usd(float(tier_price)), chosen_dc)

    if best is None:
        if requested_region is not None and not saw_region_match:
            return GpuAvailabilityResult(
                available=False,
                reason=f'region "{req.region}" does not offer "{req.chip}" on RunPod',
            )
        if saw_capacity and 0 < max_seen_count < req.count:
            return GpuAvailabilityResult(
                available=False,
                reason=f"RunPod supports up to {max_seen_count}x {req.chip} per pod (requested {req.count})",
            )
        return GpuAvailabilityResult(
            available=False,
            reason=f"no live capacity for {req.count}x {req.chip} on RunPod",
        )

    gpu_id, cloud, unit_price, dc_id = best
    return GpuAvailabilityResult(
        available=True,
        usd_per_gpu_hour=unit_price,
        usd_per_hour=round_usd(unit_price * req.count),
        region=dc_id,
        target=_RunpodTarget(
            gpu_id=gpu_id,
            cloud=cloud,
            data_center_id=dc_id if (requested_region is not None and dc_id) else None,
        ),
    )


def _build_launch_body(req: GpuAdapterLaunchRequest, target: _RunpodTarget) -> dict[str, Any]:
    name_slug = _SLUG_CLEAN_RE.sub("-", req.chip.strip().lower()).strip("-") or "gpu"
    body: dict[str, Any] = {
        "name": (req.name or "").strip() or f"cevvo-{name_slug}-{req.count}x",
        "image": (req.image or "").strip() or _DEFAULT_IMAGE,
        "cloud": target.cloud,
        "gpu": {"id": target.gpu_id, "count": req.count},
        "ports": ["22/tcp"],
        "startSsh": True,
    }
    if target.data_center_id:
        body["dataCenterIds"] = [target.data_center_id]
    elif req.region and req.region.strip():
        body["dataCenterIds"] = [req.region.strip()]
    if req.ssh_public_key and req.ssh_public_key.strip():
        body["env"] = {"PUBLIC_KEY": req.ssh_public_key.strip()}
    return body


def _next_cursor(page: Any) -> str | None:
    pagination = page.get("pagination") if isinstance(page, dict) else None
    if isinstance(pagination, dict) and pagination.get("hasNextPage"):
        nxt = pagination.get("nextCursor")
        if isinstance(nxt, str) and nxt:
            return nxt
    return None


class _RunpodHandle:
    def __init__(self, pod: Mapping[str, Any], api_key: str, ctx: AdapterContext) -> None:
        info = _pod_to_info(pod)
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
        perform_request(
            self._ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/v2/pods/{quote(self.provider_id, safe='')}",
            "RunPod",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )

    def __repr__(self) -> str:
        return f"_RunpodHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class _AsyncRunpodHandle:
    def __init__(self, pod: Mapping[str, Any], api_key: str, ctx: AsyncAdapterContext) -> None:
        info = _pod_to_info(pod)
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
        await perform_async_request(
            self._ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/v2/pods/{quote(self.provider_id, safe='')}",
            "RunPod",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )

    def __repr__(self) -> str:
        return f"_AsyncRunpodHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class RunPodAdapter:
    id = "runpod"
    cloud_aliases = ("runpod",)

    def check_availability(
        self, req: GpuAvailabilityRequest, ctx: AdapterContext
    ) -> GpuAvailabilityResult:
        if req.pricing == "spot":
            return GpuAvailabilityResult(
                available=False, reason="RunPod REST API v2 supports on-demand pods only"
            )
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        res = perform_request(
            ctx.client,
            "GET",
            _catalog_url(req.count),
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        catalog = parse_json_response(res, "RunPod", ctx.redact)
        return _select_catalog_availability(req, catalog)

    def launch(self, req: GpuAdapterLaunchRequest, ctx: AdapterContext) -> _RunpodHandle:
        if req.pricing == "spot":
            raise RuntimeError("RunPod REST API v2 supports on-demand pods only.")
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        if isinstance(req.target, _RunpodTarget):
            target = req.target
        else:
            avail = self.check_availability(
                GpuAvailabilityRequest(
                    chip=req.chip, count=req.count, pricing=req.pricing, region=req.region
                ),
                ctx,
            )
            if not avail.available or not isinstance(avail.target, _RunpodTarget):
                raise RuntimeError(
                    avail.reason or f"No live capacity for {req.count}x {req.chip} on RunPod."
                )
            target = avail.target

        res = perform_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/v2/pods",
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json=_build_launch_body(req, target),
        )
        pod = parse_json_response(res, "RunPod", ctx.redact)
        if not isinstance(pod, dict) or not pod.get("id"):
            raise RuntimeError("RunPod did not return a pod id.")
        return _RunpodHandle(pod, api_key, ctx)

    def get(self, provider_id: str, ctx: AdapterContext) -> _RunpodHandle:
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        res = perform_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/v2/pods/{quote(provider_id, safe='')}",
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        pod = parse_json_response(res, "RunPod", ctx.redact)
        return _RunpodHandle(pod, api_key, ctx)

    def list(self, ctx: AdapterContext) -> list[AdapterGpuInfo]:
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        headers_fn = _make_auth_headers(api_key)
        results: list[AdapterGpuInfo] = []
        seen_cursors: set[str] = set()
        cursor: str | None = None
        while True:
            url = (
                f"{_API_BASE_URL}/v2/pods?cursor={quote(cursor, safe='')}"
                if cursor
                else f"{_API_BASE_URL}/v2/pods"
            )
            res = perform_request(ctx.client, "GET", url, "RunPod", ctx.redact, headers=headers_fn(None))
            page = parse_json_response(res, "RunPod", ctx.redact)
            pods = page.get("pods") if isinstance(page, dict) and isinstance(page.get("pods"), list) else []
            for pod in pods:
                if isinstance(pod, dict) and pod.get("gpu"):
                    results.append(_pod_to_info(pod))
            nxt = _next_cursor(page)
            if not nxt or nxt in seen_cursors:
                break
            seen_cursors.add(nxt)
            cursor = nxt
        return results

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        perform_request(
            ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/v2/pods/{quote(provider_id, safe='')}",
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )


class AsyncRunPodAdapter:
    id = "runpod"
    cloud_aliases = ("runpod",)

    async def check_availability(
        self, req: GpuAvailabilityRequest, ctx: AsyncAdapterContext
    ) -> GpuAvailabilityResult:
        if req.pricing == "spot":
            return GpuAvailabilityResult(
                available=False, reason="RunPod REST API v2 supports on-demand pods only"
            )
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        res = await perform_async_request(
            ctx.client,
            "GET",
            _catalog_url(req.count),
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        catalog = parse_json_response(res, "RunPod", ctx.redact)
        return _select_catalog_availability(req, catalog)

    async def launch(
        self, req: GpuAdapterLaunchRequest, ctx: AsyncAdapterContext
    ) -> _AsyncRunpodHandle:
        if req.pricing == "spot":
            raise RuntimeError("RunPod REST API v2 supports on-demand pods only.")
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        if isinstance(req.target, _RunpodTarget):
            target = req.target
        else:
            avail = await self.check_availability(
                GpuAvailabilityRequest(
                    chip=req.chip, count=req.count, pricing=req.pricing, region=req.region
                ),
                ctx,
            )
            if not avail.available or not isinstance(avail.target, _RunpodTarget):
                raise RuntimeError(
                    avail.reason or f"No live capacity for {req.count}x {req.chip} on RunPod."
                )
            target = avail.target

        res = await perform_async_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/v2/pods",
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json=_build_launch_body(req, target),
        )
        pod = parse_json_response(res, "RunPod", ctx.redact)
        if not isinstance(pod, dict) or not pod.get("id"):
            raise RuntimeError("RunPod did not return a pod id.")
        return _AsyncRunpodHandle(pod, api_key, ctx)

    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> _AsyncRunpodHandle:
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/v2/pods/{quote(provider_id, safe='')}",
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        pod = parse_json_response(res, "RunPod", ctx.redact)
        return _AsyncRunpodHandle(pod, api_key, ctx)

    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterGpuInfo]:
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        headers_fn = _make_auth_headers(api_key)
        results: list[AdapterGpuInfo] = []
        seen_cursors: set[str] = set()
        cursor: str | None = None
        while True:
            url = (
                f"{_API_BASE_URL}/v2/pods?cursor={quote(cursor, safe='')}"
                if cursor
                else f"{_API_BASE_URL}/v2/pods"
            )
            res = await perform_async_request(
                ctx.client, "GET", url, "RunPod", ctx.redact, headers=headers_fn(None)
            )
            page = parse_json_response(res, "RunPod", ctx.redact)
            pods = page.get("pods") if isinstance(page, dict) and isinstance(page.get("pods"), list) else []
            for pod in pods:
                if isinstance(pod, dict) and pod.get("gpu"):
                    results.append(_pod_to_info(pod))
            nxt = _next_cursor(page)
            if not nxt or nxt in seen_cursors:
                break
            seen_cursors.add(nxt)
            cursor = nxt
        return results

    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "RUNPOD_API_KEY", "RunPod")
        await perform_async_request(
            ctx.client,
            "DELETE",
            f"{_API_BASE_URL}/v2/pods/{quote(provider_id, safe='')}",
            "RunPod",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )


runpod_adapter = RunPodAdapter()
async_runpod_adapter = AsyncRunPodAdapter()
