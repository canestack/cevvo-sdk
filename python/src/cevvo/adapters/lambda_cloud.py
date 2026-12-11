"""Lambda Cloud GPU adapters (sync and async) using plain HTTPS requests via httpx.

API contract references (matching the TypeScript adapter):
- OpenAPI 3.1.0 spec (v1.10.0): https://cloud.lambda.com/api/v1/openapi.json
- API reference: https://docs.lambda.ai/api/cloud
- Secret instance fields jupyter_token and jupyter_url are intentionally ignored.
"""

from __future__ import annotations

from collections.abc import Callable, Mapping
from dataclasses import dataclass
import hashlib
import re
from typing import Any
from urllib.parse import quote

from ..types import (
    AdapterContext,
    AdapterGpuInfo,
    AsyncAdapterContext,
    GpuAdapterLaunchRequest,
    GpuAvailabilityRequest,
    GpuAvailabilityResult,
    is_number,
    round_usd,
)
from .gpu_match import format_ssh_info, matches_chip_slug, normalize_ssh_public_key
from .http import parse_json_response, perform_async_request, perform_request, require_credential

_API_BASE_URL = "https://cloud.lambda.com/api/v1"
_IMAGE_ID_RE = re.compile(r"^[0-9a-f-]{32,36}$", re.IGNORECASE)


@dataclass(frozen=True)
class _LambdaTarget:
    instance_type_name: str
    region_name: str
    usd_per_hour: float


def _make_auth_headers(api_key: str) -> Callable[[Mapping[str, str] | None], dict[str, str]]:
    def _headers(extra: Mapping[str, str] | None = None) -> dict[str, str]:
        headers = {"Authorization": f"Bearer {api_key}"}
        if extra:
            headers.update(extra)
        return headers

    return _headers


def _instance_to_info(instance: Mapping[str, Any]) -> AdapterGpuInfo:
    inst_type = instance.get("instance_type") if isinstance(instance.get("instance_type"), dict) else {}
    specs = inst_type.get("specs") if isinstance(inst_type.get("specs"), dict) else {}
    raw_gpus = specs.get("gpus")
    count = int(raw_gpus) if is_number(raw_gpus) else None
    raw_cents = inst_type.get("price_cents_per_hour")
    usd_per_hour = round_usd(float(raw_cents) / 100) if is_number(raw_cents) else None
    usd_per_gpu_hour = (
        round_usd(usd_per_hour / count)
        if usd_per_hour is not None and count is not None and count > 0
        else None
    )
    chip_raw = inst_type.get("gpu_description") or inst_type.get("name")
    region = instance.get("region") if isinstance(instance.get("region"), dict) else {}
    image = instance.get("image") if isinstance(instance.get("image"), dict) else {}
    image_label = image.get("family") or image.get("id")
    ip = instance.get("ip")
    return AdapterGpuInfo(
        provider_id=str(instance["id"]),
        status=str(instance.get("status") or "unknown"),
        chip=str(chip_raw) if chip_raw else None,
        count=count,
        pricing="on-demand",
        region=str(region["name"]) if region.get("name") else None,
        image=str(image_label) if image_label else None,
        usd_per_hour=usd_per_hour,
        usd_per_gpu_hour=usd_per_gpu_hour,
        ssh=format_ssh_info("ubuntu", ip, 22) if isinstance(ip, str) and ip else None,
        has_ssh=True,
    )


def _select_availability(req: GpuAvailabilityRequest, payload: Any) -> GpuAvailabilityResult:
    raw_data = payload.get("data") if isinstance(payload, dict) else None
    entries = list(raw_data.values()) if isinstance(raw_data, dict) else []

    chip_matches: list[dict[str, Any]] = []
    for entry in entries:
        if not isinstance(entry, dict):
            continue
        inst_type = entry.get("instance_type")
        if not isinstance(inst_type, dict):
            continue
        if matches_chip_slug(
            req.chip,
            [inst_type.get("gpu_description"), inst_type.get("description"), inst_type.get("name")],
        ):
            chip_matches.append(entry)

    if not chip_matches:
        return GpuAvailabilityResult(
            available=False, reason=f'chip "{req.chip}" not found in Lambda instance types'
        )

    count_matches = [
        entry
        for entry in chip_matches
        if isinstance(entry["instance_type"].get("specs"), dict)
        and entry["instance_type"]["specs"].get("gpus") == req.count
    ]
    if not count_matches:
        counts = sorted(
            {
                int(entry["instance_type"]["specs"]["gpus"])
                for entry in chip_matches
                if isinstance(entry["instance_type"].get("specs"), dict)
                and is_number(entry["instance_type"]["specs"].get("gpus"))
            }
        )
        formatted = ", ".join(f"{c}x" for c in counts)
        return GpuAvailabilityResult(
            available=False,
            reason=f"Lambda sells {req.chip} as {formatted} only (requested {req.count}x)",
        )

    requested_region = req.region.strip().lower() if req.region and req.region.strip() else None
    best: _LambdaTarget | None = None
    for entry in count_matches:
        raw_regions = entry.get("regions_with_capacity_available")
        regions = [r for r in raw_regions if isinstance(r, dict)] if isinstance(raw_regions, list) else []
        region = (
            next((r for r in regions if str(r.get("name", "")).lower() == requested_region), None)
            if requested_region is not None
            else (regions[0] if regions else None)
        )
        if region is None:
            continue
        inst_type = entry["instance_type"]
        usd_per_hour = round_usd(float(inst_type["price_cents_per_hour"]) / 100)
        if best is None or usd_per_hour < best.usd_per_hour:
            best = _LambdaTarget(
                instance_type_name=str(inst_type["name"]),
                region_name=str(region["name"]),
                usd_per_hour=usd_per_hour,
            )

    if best is None:
        suffix = f' in region "{req.region}"' if requested_region is not None else ""
        return GpuAvailabilityResult(
            available=False,
            reason=f"no live capacity for {req.count}x {req.chip} on Lambda{suffix}",
        )

    return GpuAvailabilityResult(
        available=True,
        usd_per_hour=best.usd_per_hour,
        usd_per_gpu_hour=round_usd(best.usd_per_hour / req.count),
        region=best.region_name,
        target=best,
    )


def _match_existing_ssh_key(
    existing: list[Any], ssh_public_key: str | None
) -> tuple[str | None, tuple[str, str] | None]:
    records = [item for item in existing if isinstance(item, dict)]
    if ssh_public_key and ssh_public_key.strip():
        trimmed = ssh_public_key.strip()
        target_body = normalize_ssh_public_key(trimmed)
        for item in records:
            pub = item.get("public_key")
            name = item.get("name")
            if isinstance(pub, str) and isinstance(name, str) and normalize_ssh_public_key(pub) == target_body:
                return name, None
        fingerprint = hashlib.sha256(target_body.encode("utf-8")).hexdigest()[:12]
        return None, (f"cevvo-{fingerprint}", trimmed)
    if records and isinstance(records[0].get("name"), str) and records[0]["name"]:
        return records[0]["name"], None
    raise RuntimeError(
        "Lambda requires an SSH public key; pass ssh_public_key (--ssh-key PATH) or add a key to your Lambda account."
    )


def _build_launch_body(
    req: GpuAdapterLaunchRequest, target: _LambdaTarget, ssh_key_name: str
) -> dict[str, Any]:
    body: dict[str, Any] = {
        "region_name": target.region_name,
        "instance_type_name": target.instance_type_name,
        "ssh_key_names": [ssh_key_name],
    }
    if req.name and req.name.strip():
        body["name"] = req.name.strip()[:64]
    if req.image and req.image.strip():
        img = req.image.strip()
        body["image"] = {"id": img} if _IMAGE_ID_RE.match(img) else {"family": img}
    return body


def _extract_launched_id(payload: Any) -> str:
    data = payload.get("data") if isinstance(payload, dict) else None
    ids = data.get("instance_ids") if isinstance(data, dict) else None
    if isinstance(ids, list) and ids and isinstance(ids[0], str) and ids[0]:
        return ids[0]
    raise RuntimeError("Lambda did not return an instance id.")


class _LambdaHandle:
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
        perform_request(
            self._ctx.client,
            "POST",
            f"{_API_BASE_URL}/instance-operations/terminate",
            "Lambda",
            self._ctx.redact,
            headers=self._headers_fn({"Content-Type": "application/json"}),
            json={"instance_ids": [self.provider_id]},
        )

    def __repr__(self) -> str:
        return f"_LambdaHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class _AsyncLambdaHandle:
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
        await perform_async_request(
            self._ctx.client,
            "POST",
            f"{_API_BASE_URL}/instance-operations/terminate",
            "Lambda",
            self._ctx.redact,
            headers=self._headers_fn({"Content-Type": "application/json"}),
            json={"instance_ids": [self.provider_id]},
        )

    def __repr__(self) -> str:
        return f"_AsyncLambdaHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class LambdaAdapter:
    id = "lambda"
    cloud_aliases = ("lambda", "lambda labs", "lambda cloud")

    def check_availability(
        self, req: GpuAvailabilityRequest, ctx: AdapterContext
    ) -> GpuAvailabilityResult:
        if req.pricing == "spot":
            return GpuAvailabilityResult(
                available=False, reason="Lambda Cloud supports on-demand instances only"
            )
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        res = perform_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/instance-types",
            "Lambda",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        return _select_availability(req, parse_json_response(res, "Lambda", ctx.redact))

    def _resolve_ssh_key_name(
        self, ssh_public_key: str | None, api_key: str, ctx: AdapterContext
    ) -> str:
        headers_fn = _make_auth_headers(api_key)
        list_res = perform_request(
            ctx.client, "GET", f"{_API_BASE_URL}/ssh-keys", "Lambda", ctx.redact, headers=headers_fn(None)
        )
        listed = parse_json_response(list_res, "Lambda", ctx.redact)
        existing = listed.get("data") if isinstance(listed, dict) and isinstance(listed.get("data"), list) else []
        matched, to_create = _match_existing_ssh_key(existing, ssh_public_key)
        if matched is not None:
            return matched
        assert to_create is not None
        key_name, public_key = to_create
        add_res = perform_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/ssh-keys",
            "Lambda",
            ctx.redact,
            headers=headers_fn({"Content-Type": "application/json"}),
            json={"name": key_name, "public_key": public_key},
        )
        added = parse_json_response(add_res, "Lambda", ctx.redact)
        data = added.get("data") if isinstance(added, dict) else None
        return str(data["name"]) if isinstance(data, dict) and data.get("name") else key_name

    def launch(self, req: GpuAdapterLaunchRequest, ctx: AdapterContext) -> _LambdaHandle:
        if req.pricing == "spot":
            raise RuntimeError("Lambda Cloud supports on-demand instances only.")
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        if isinstance(req.target, _LambdaTarget):
            target = req.target
        else:
            avail = self.check_availability(
                GpuAvailabilityRequest(
                    chip=req.chip, count=req.count, pricing=req.pricing, region=req.region
                ),
                ctx,
            )
            if not avail.available or not isinstance(avail.target, _LambdaTarget):
                raise RuntimeError(
                    avail.reason or f"No live capacity for {req.count}x {req.chip} on Lambda."
                )
            target = avail.target

        headers_fn = _make_auth_headers(api_key)
        ssh_key_name = self._resolve_ssh_key_name(req.ssh_public_key, api_key, ctx)
        res = perform_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/instance-operations/launch",
            "Lambda",
            ctx.redact,
            headers=headers_fn({"Content-Type": "application/json"}),
            json=_build_launch_body(req, target, ssh_key_name),
        )
        instance_id = _extract_launched_id(parse_json_response(res, "Lambda", ctx.redact))
        return self.get(instance_id, ctx)

    def get(self, provider_id: str, ctx: AdapterContext) -> _LambdaHandle:
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        res = perform_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/instances/{quote(provider_id, safe='')}",
            "Lambda",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        detail = parse_json_response(res, "Lambda", ctx.redact)
        return _LambdaHandle(detail["data"], api_key, ctx)

    def list(self, ctx: AdapterContext) -> list[AdapterGpuInfo]:
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        headers_fn = _make_auth_headers(api_key)
        results: list[AdapterGpuInfo] = []
        seen_tokens: set[str] = set()
        page_token: str | None = None
        while True:
            url = (
                f"{_API_BASE_URL}/instances?page_token={quote(page_token, safe='')}"
                if page_token
                else f"{_API_BASE_URL}/instances"
            )
            res = perform_request(ctx.client, "GET", url, "Lambda", ctx.redact, headers=headers_fn(None))
            page = parse_json_response(res, "Lambda", ctx.redact)
            items = page.get("data") if isinstance(page, dict) and isinstance(page.get("data"), list) else []
            for instance in items:
                if isinstance(instance, dict):
                    results.append(_instance_to_info(instance))
            nxt = page.get("page_token") if isinstance(page, dict) else None
            if not isinstance(nxt, str) or not nxt or nxt in seen_tokens:
                break
            seen_tokens.add(nxt)
            page_token = nxt
        return results

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        perform_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/instance-operations/terminate",
            "Lambda",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json={"instance_ids": [provider_id]},
        )


class AsyncLambdaAdapter:
    id = "lambda"
    cloud_aliases = ("lambda", "lambda labs", "lambda cloud")

    async def check_availability(
        self, req: GpuAvailabilityRequest, ctx: AsyncAdapterContext
    ) -> GpuAvailabilityResult:
        if req.pricing == "spot":
            return GpuAvailabilityResult(
                available=False, reason="Lambda Cloud supports on-demand instances only"
            )
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/instance-types",
            "Lambda",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        return _select_availability(req, parse_json_response(res, "Lambda", ctx.redact))

    async def _resolve_ssh_key_name(
        self, ssh_public_key: str | None, api_key: str, ctx: AsyncAdapterContext
    ) -> str:
        headers_fn = _make_auth_headers(api_key)
        list_res = await perform_async_request(
            ctx.client, "GET", f"{_API_BASE_URL}/ssh-keys", "Lambda", ctx.redact, headers=headers_fn(None)
        )
        listed = parse_json_response(list_res, "Lambda", ctx.redact)
        existing = listed.get("data") if isinstance(listed, dict) and isinstance(listed.get("data"), list) else []
        matched, to_create = _match_existing_ssh_key(existing, ssh_public_key)
        if matched is not None:
            return matched
        assert to_create is not None
        key_name, public_key = to_create
        add_res = await perform_async_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/ssh-keys",
            "Lambda",
            ctx.redact,
            headers=headers_fn({"Content-Type": "application/json"}),
            json={"name": key_name, "public_key": public_key},
        )
        added = parse_json_response(add_res, "Lambda", ctx.redact)
        data = added.get("data") if isinstance(added, dict) else None
        return str(data["name"]) if isinstance(data, dict) and data.get("name") else key_name

    async def launch(
        self, req: GpuAdapterLaunchRequest, ctx: AsyncAdapterContext
    ) -> _AsyncLambdaHandle:
        if req.pricing == "spot":
            raise RuntimeError("Lambda Cloud supports on-demand instances only.")
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        if isinstance(req.target, _LambdaTarget):
            target = req.target
        else:
            avail = await self.check_availability(
                GpuAvailabilityRequest(
                    chip=req.chip, count=req.count, pricing=req.pricing, region=req.region
                ),
                ctx,
            )
            if not avail.available or not isinstance(avail.target, _LambdaTarget):
                raise RuntimeError(
                    avail.reason or f"No live capacity for {req.count}x {req.chip} on Lambda."
                )
            target = avail.target

        headers_fn = _make_auth_headers(api_key)
        ssh_key_name = await self._resolve_ssh_key_name(req.ssh_public_key, api_key, ctx)
        res = await perform_async_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/instance-operations/launch",
            "Lambda",
            ctx.redact,
            headers=headers_fn({"Content-Type": "application/json"}),
            json=_build_launch_body(req, target, ssh_key_name),
        )
        instance_id = _extract_launched_id(parse_json_response(res, "Lambda", ctx.redact))
        return await self.get(instance_id, ctx)

    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> _AsyncLambdaHandle:
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{_API_BASE_URL}/instances/{quote(provider_id, safe='')}",
            "Lambda",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        detail = parse_json_response(res, "Lambda", ctx.redact)
        return _AsyncLambdaHandle(detail["data"], api_key, ctx)

    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterGpuInfo]:
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        headers_fn = _make_auth_headers(api_key)
        results: list[AdapterGpuInfo] = []
        seen_tokens: set[str] = set()
        page_token: str | None = None
        while True:
            url = (
                f"{_API_BASE_URL}/instances?page_token={quote(page_token, safe='')}"
                if page_token
                else f"{_API_BASE_URL}/instances"
            )
            res = await perform_async_request(
                ctx.client, "GET", url, "Lambda", ctx.redact, headers=headers_fn(None)
            )
            page = parse_json_response(res, "Lambda", ctx.redact)
            items = page.get("data") if isinstance(page, dict) and isinstance(page.get("data"), list) else []
            for instance in items:
                if isinstance(instance, dict):
                    results.append(_instance_to_info(instance))
            nxt = page.get("page_token") if isinstance(page, dict) else None
            if not isinstance(nxt, str) or not nxt or nxt in seen_tokens:
                break
            seen_tokens.add(nxt)
            page_token = nxt
        return results

    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "LAMBDA_API_KEY", "Lambda")
        await perform_async_request(
            ctx.client,
            "POST",
            f"{_API_BASE_URL}/instance-operations/terminate",
            "Lambda",
            ctx.redact,
            headers=_make_auth_headers(api_key)({"Content-Type": "application/json"}),
            json={"instance_ids": [provider_id]},
        )


lambda_adapter = LambdaAdapter()
async_lambda_adapter = AsyncLambdaAdapter()
