"""Daytona sandbox adapters (sync and async) using plain HTTPS requests via httpx.

API contract references (matching the TypeScript adapter):
- Docs: https://www.daytona.io/docs/en/
- Management API default host: https://app.daytona.io/api
- Toolbox proxy base: {toolboxProxyUrl}/{sandboxId}
"""

from __future__ import annotations

from collections.abc import Callable, Mapping
import math
import posixpath
import re
import time
from typing import Any
from urllib.parse import quote

from ..types import (
    AdapterContext,
    AdapterCreateRequest,
    AdapterSandboxInfo,
    AsyncAdapterContext,
    ExecResult,
    ResolvedSize,
    clean_number,
    is_number,
)
from .http import parse_json_response, perform_async_request, perform_request, require_credential

_DEFAULT_API_URL = "https://app.daytona.io/api"
_NEWLINE_RE = re.compile(r"[\r\n]")


def _resolve_api_url(credentials: Mapping[str, str]) -> str:
    raw = (credentials.get("DAYTONA_API_URL") or "").strip() or _DEFAULT_API_URL
    return raw.rstrip("/")


def _make_auth_headers(api_key: str) -> Callable[[Mapping[str, str] | None], dict[str, str]]:
    def _headers(extra: Mapping[str, str] | None = None) -> dict[str, str]:
        headers = {"Authorization": f"Bearer {api_key}"}
        if extra:
            headers.update(extra)
        return headers

    return _headers


def _resolve_daytona_size(vcpu: float, memory_gib: float) -> ResolvedSize:
    return ResolvedSize(vcpu=max(1, math.ceil(vcpu)), memory_gib=max(1, math.ceil(memory_gib)))


def _build_create_body(req: AdapterCreateRequest) -> dict[str, Any]:
    body: dict[str, Any] = {
        "cpu": clean_number(req.vcpu),
        "memory": clean_number(req.memory_gib),
    }
    if req.timeout_minutes is not None:
        body["ttlMinutes"] = max(1, math.ceil(req.timeout_minutes))
    if req.image and req.image.strip():
        image = req.image.strip()
        if _NEWLINE_RE.search(image):
            raise ValueError("Sandbox image must not contain newline characters.")
        body["buildInfo"] = {"dockerfileContent": f"FROM {image}\n"}
    return body


def _build_exec_body(
    command: str,
    cwd: str | None,
    envs: Mapping[str, str] | None,
    timeout_seconds: float | None,
) -> dict[str, Any]:
    body: dict[str, Any] = {"command": command}
    if cwd:
        body["cwd"] = cwd
    if envs is not None:
        body["envs"] = dict(envs)
    if timeout_seconds is not None:
        body["timeout"] = clean_number(timeout_seconds)
    return body


def _to_sandbox_info(dto: Mapping[str, Any], default_status: str) -> AdapterSandboxInfo:
    cpu = dto.get("cpu")
    mem = dto.get("memory")
    return AdapterSandboxInfo(
        provider_id=str(dto["id"]),
        status=str(dto.get("state") or default_status),
        vcpu=clean_number(cpu) if is_number(cpu) else None,
        memory_gib=clean_number(mem) if is_number(mem) else None,
        image=str(dto["snapshot"]) if dto.get("snapshot") else None,
        created_at=str(dto["createdAt"]) if dto.get("createdAt") else None,
    )


def _extract_proxy_url(data: Any) -> str:
    url = data.get("url") if isinstance(data, dict) else None
    if not isinstance(url, str) or not url.strip():
        raise RuntimeError("Daytona did not return a toolbox proxy URL.")
    return url.strip().rstrip("/")


class _DaytonaFiles:
    def __init__(
        self,
        get_toolbox_base: Callable[[], str],
        headers_fn: Callable[[Mapping[str, str] | None], dict[str, str]],
        ctx: AdapterContext,
    ) -> None:
        self._get_toolbox_base = get_toolbox_base
        self._headers_fn = headers_fn
        self._ctx = ctx

    def read(self, remote_path: str) -> str:
        base = self._get_toolbox_base()
        res = perform_request(
            self._ctx.client,
            "GET",
            f"{base}/files/download?path={quote(remote_path, safe='')}",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )
        return res.text

    def write(self, remote_path: str, content: str) -> None:
        base = self._get_toolbox_base()
        file_name = posixpath.basename(remote_path) or "file"
        perform_request(
            self._ctx.client,
            "POST",
            f"{base}/files/upload-v2?path={quote(remote_path, safe='')}",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn(None),
            files={"file": (file_name, content.encode("utf-8"), "application/octet-stream")},
        )


class _DaytonaHandle:
    def __init__(
        self,
        dto: Mapping[str, Any],
        api_url: str,
        api_key: str,
        ctx: AdapterContext,
    ) -> None:
        meta = _to_sandbox_info(dto, "started")
        self.provider_id = meta.provider_id
        self.status = meta.status
        self.vcpu = meta.vcpu
        self.memory_gib = meta.memory_gib
        self.image = meta.image
        self.created_at = meta.created_at
        raw_proxy = dto.get("toolboxProxyUrl")
        self._cached_proxy = (
            raw_proxy.strip().rstrip("/") if isinstance(raw_proxy, str) and raw_proxy.strip() else None
        )
        self._api_url = api_url
        self._headers_fn = _make_auth_headers(api_key)
        self._ctx = ctx
        self.files = _DaytonaFiles(self._get_toolbox_base, self._headers_fn, ctx)

    def _get_toolbox_base(self) -> str:
        if not self._cached_proxy:
            res = perform_request(
                self._ctx.client,
                "GET",
                f"{self._api_url}/sandbox/{quote(self.provider_id, safe='')}/toolbox-proxy-url",
                "Daytona",
                self._ctx.redact,
                headers=self._headers_fn(None),
            )
            data = parse_json_response(res, "Daytona", self._ctx.redact)
            self._cached_proxy = _extract_proxy_url(data)
        return f"{self._cached_proxy}/{quote(self.provider_id, safe='')}"

    def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        started = time.monotonic()
        base = self._get_toolbox_base()
        res = perform_request(
            self._ctx.client,
            "POST",
            f"{base}/process/execute",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn({"Content-Type": "application/json"}),
            json=_build_exec_body(command, cwd, envs, timeout_seconds),
        )
        data = parse_json_response(res, "Daytona", self._ctx.redact)
        exit_code = data.get("exitCode")
        return ExecResult(
            stdout=str(data.get("result") or ""),
            stderr="",
            exit_code=int(exit_code) if is_number(exit_code) else 0,
            duration_ms=int((time.monotonic() - started) * 1000),
        )

    def stop(self) -> None:
        perform_request(
            self._ctx.client,
            "DELETE",
            f"{self._api_url}/sandbox/{quote(self.provider_id, safe='')}",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )

    def __repr__(self) -> str:
        return f"_DaytonaHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class _AsyncDaytonaFiles:
    def __init__(
        self,
        get_toolbox_base: Callable[[], Any],
        headers_fn: Callable[[Mapping[str, str] | None], dict[str, str]],
        ctx: AsyncAdapterContext,
    ) -> None:
        self._get_toolbox_base = get_toolbox_base
        self._headers_fn = headers_fn
        self._ctx = ctx

    async def read(self, remote_path: str) -> str:
        base = await self._get_toolbox_base()
        res = await perform_async_request(
            self._ctx.client,
            "GET",
            f"{base}/files/download?path={quote(remote_path, safe='')}",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )
        return res.text

    async def write(self, remote_path: str, content: str) -> None:
        base = await self._get_toolbox_base()
        file_name = posixpath.basename(remote_path) or "file"
        await perform_async_request(
            self._ctx.client,
            "POST",
            f"{base}/files/upload-v2?path={quote(remote_path, safe='')}",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn(None),
            files={"file": (file_name, content.encode("utf-8"), "application/octet-stream")},
        )


class _AsyncDaytonaHandle:
    def __init__(
        self,
        dto: Mapping[str, Any],
        api_url: str,
        api_key: str,
        ctx: AsyncAdapterContext,
    ) -> None:
        meta = _to_sandbox_info(dto, "started")
        self.provider_id = meta.provider_id
        self.status = meta.status
        self.vcpu = meta.vcpu
        self.memory_gib = meta.memory_gib
        self.image = meta.image
        self.created_at = meta.created_at
        raw_proxy = dto.get("toolboxProxyUrl")
        self._cached_proxy = (
            raw_proxy.strip().rstrip("/") if isinstance(raw_proxy, str) and raw_proxy.strip() else None
        )
        self._api_url = api_url
        self._headers_fn = _make_auth_headers(api_key)
        self._ctx = ctx
        self.files = _AsyncDaytonaFiles(self._get_toolbox_base, self._headers_fn, ctx)

    async def _get_toolbox_base(self) -> str:
        if not self._cached_proxy:
            res = await perform_async_request(
                self._ctx.client,
                "GET",
                f"{self._api_url}/sandbox/{quote(self.provider_id, safe='')}/toolbox-proxy-url",
                "Daytona",
                self._ctx.redact,
                headers=self._headers_fn(None),
            )
            data = parse_json_response(res, "Daytona", self._ctx.redact)
            self._cached_proxy = _extract_proxy_url(data)
        return f"{self._cached_proxy}/{quote(self.provider_id, safe='')}"

    async def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        started = time.monotonic()
        base = await self._get_toolbox_base()
        res = await perform_async_request(
            self._ctx.client,
            "POST",
            f"{base}/process/execute",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn({"Content-Type": "application/json"}),
            json=_build_exec_body(command, cwd, envs, timeout_seconds),
        )
        data = parse_json_response(res, "Daytona", self._ctx.redact)
        exit_code = data.get("exitCode")
        return ExecResult(
            stdout=str(data.get("result") or ""),
            stderr="",
            exit_code=int(exit_code) if is_number(exit_code) else 0,
            duration_ms=int((time.monotonic() - started) * 1000),
        )

    async def stop(self) -> None:
        await perform_async_request(
            self._ctx.client,
            "DELETE",
            f"{self._api_url}/sandbox/{quote(self.provider_id, safe='')}",
            "Daytona",
            self._ctx.redact,
            headers=self._headers_fn(None),
        )

    def __repr__(self) -> str:
        return f"_AsyncDaytonaHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class DaytonaAdapter:
    id = "daytona"
    price_slug = "daytona"

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize:
        return _resolve_daytona_size(vcpu, memory_gib)

    def create(self, req: AdapterCreateRequest, ctx: AdapterContext) -> _DaytonaHandle:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        body = _build_create_body(req)
        headers = _make_auth_headers(api_key)({"Content-Type": "application/json"})
        res = perform_request(
            ctx.client,
            "POST",
            f"{api_url}/sandbox",
            "Daytona",
            ctx.redact,
            headers=headers,
            json=body,
        )
        data = parse_json_response(res, "Daytona", ctx.redact)
        return _DaytonaHandle(data, api_url, api_key, ctx)

    def get(self, provider_id: str, ctx: AdapterContext) -> _DaytonaHandle:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        res = perform_request(
            ctx.client,
            "GET",
            f"{api_url}/sandbox/{quote(provider_id, safe='')}",
            "Daytona",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        data = parse_json_response(res, "Daytona", ctx.redact)
        return _DaytonaHandle(data, api_url, api_key, ctx)

    def list(self, ctx: AdapterContext) -> list[AdapterSandboxInfo]:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        res = perform_request(
            ctx.client,
            "GET",
            f"{api_url}/sandbox",
            "Daytona",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        parsed = parse_json_response(res, "Daytona", ctx.redact)
        items = parsed if isinstance(parsed, list) else parsed.get("items", [])
        return [_to_sandbox_info(item, "unknown") for item in items]

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        perform_request(
            ctx.client,
            "DELETE",
            f"{api_url}/sandbox/{quote(provider_id, safe='')}",
            "Daytona",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )


class AsyncDaytonaAdapter:
    id = "daytona"
    price_slug = "daytona"

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize:
        return _resolve_daytona_size(vcpu, memory_gib)

    async def create(
        self, req: AdapterCreateRequest, ctx: AsyncAdapterContext
    ) -> _AsyncDaytonaHandle:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        body = _build_create_body(req)
        headers = _make_auth_headers(api_key)({"Content-Type": "application/json"})
        res = await perform_async_request(
            ctx.client,
            "POST",
            f"{api_url}/sandbox",
            "Daytona",
            ctx.redact,
            headers=headers,
            json=body,
        )
        data = parse_json_response(res, "Daytona", ctx.redact)
        return _AsyncDaytonaHandle(data, api_url, api_key, ctx)

    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> _AsyncDaytonaHandle:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{api_url}/sandbox/{quote(provider_id, safe='')}",
            "Daytona",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        data = parse_json_response(res, "Daytona", ctx.redact)
        return _AsyncDaytonaHandle(data, api_url, api_key, ctx)

    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterSandboxInfo]:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{api_url}/sandbox",
            "Daytona",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )
        parsed = parse_json_response(res, "Daytona", ctx.redact)
        items = parsed if isinstance(parsed, list) else parsed.get("items", [])
        return [_to_sandbox_info(item, "unknown") for item in items]

    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "DAYTONA_API_KEY", "Daytona")
        api_url = _resolve_api_url(ctx.credentials)
        await perform_async_request(
            ctx.client,
            "DELETE",
            f"{api_url}/sandbox/{quote(provider_id, safe='')}",
            "Daytona",
            ctx.redact,
            headers=_make_auth_headers(api_key)(None),
        )


daytona_adapter = DaytonaAdapter()
async_daytona_adapter = AsyncDaytonaAdapter()
