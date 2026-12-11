"""E2B sandbox adapters (sync and async) using plain HTTPS requests via httpx.

API contract references (matching the TypeScript adapter):
- Control plane OpenAPI: https://github.com/e2b-dev/E2B/blob/main/spec/openapi.yml
- envd files API: https://github.com/e2b-dev/infra/blob/main/packages/envd/spec/envd.yaml
- envd process ConnectRPC service: https://github.com/e2b-dev/infra/blob/main/packages/envd/spec/process/process.proto
"""

from __future__ import annotations

import base64
from collections.abc import Mapping
import json
import math
import struct
import time
from typing import Any
from urllib.parse import quote

from ..redact import Redactor, extend_redactor
from ..types import (
    AdapterContext,
    AdapterCreateRequest,
    AdapterSandboxInfo,
    AsyncAdapterContext,
    ExecResult,
    ResolvedSize,
    clean_number,
    is_number,
    js_round,
)
from .http import parse_json_response, perform_async_request, perform_request, require_credential

_DEFAULT_DOMAIN = "e2b.app"
_DEFAULT_TEMPLATE = "base"
_ENVD_PORT = 49983
_SHARED_PROXY_DOMAINS = frozenset({"e2b.app", "e2b.dev", "e2b.pro"})


def _encode_connect_frame(payload: Any) -> bytes:
    body = json.dumps(payload, separators=(",", ":")).encode("utf-8")
    return struct.pack(">BI", 0, len(body)) + body


def _decode_connect_frames(data: bytes) -> list[tuple[int, dict[str, Any]]]:
    frames: list[tuple[int, dict[str, Any]]] = []
    offset = 0
    total = len(data)
    while offset < total:
        if offset + 5 > total:
            raise RuntimeError("E2B returned a truncated Connect stream header.")
        flags, length = struct.unpack_from(">BI", data, offset)
        offset += 5
        if offset + length > total:
            raise RuntimeError("E2B returned a truncated Connect stream frame.")
        if (flags & 0x01) != 0:
            raise RuntimeError("E2B returned a compressed Connect frame, which is not supported.")
        raw = data[offset : offset + length].decode("utf-8")
        offset += length
        try:
            message = json.loads(raw) if raw else {}
        except ValueError:
            raise RuntimeError("E2B returned invalid JSON in Connect stream frame.") from None
        frames.append((flags, message if isinstance(message, dict) else {}))
    return frames


def _control_plane_url(credentials: Mapping[str, str]) -> tuple[str, str]:
    domain = (credentials.get("E2B_DOMAIN") or "").strip() or _DEFAULT_DOMAIN
    return domain, f"https://api.{domain}"


def _envd_base_url(sandbox_id: str, sandbox_domain: str) -> str:
    if sandbox_domain in _SHARED_PROXY_DOMAINS:
        return f"https://sandbox.{sandbox_domain}"
    return f"https://{_ENVD_PORT}-{sandbox_id}.{sandbox_domain}"


def _resolve_e2b_size(vcpu: float, memory_gib: float) -> ResolvedSize:
    billed_vcpu = max(1, math.ceil(vcpu))
    memory_mb = max(128, math.ceil((memory_gib * 1024) / 128) * 128)
    return ResolvedSize(vcpu=billed_vcpu, memory_gib=clean_number(memory_mb / 1024))


def _build_create_payload(req: AdapterCreateRequest) -> dict[str, Any]:
    template = (req.image or "").strip() or _DEFAULT_TEMPLATE
    payload: dict[str, Any] = {
        "templateID": template,
        "cpuCount": clean_number(req.vcpu),
        "memoryMB": js_round(req.memory_gib * 1024),
    }
    if req.timeout_minutes is not None:
        payload["timeout"] = max(1, js_round(req.timeout_minutes * 60))
    return payload


def _build_exec_request(
    command: str,
    cwd: str | None,
    envs: Mapping[str, str] | None,
    timeout_seconds: float | None,
    base_headers: dict[str, str],
) -> tuple[bytes, dict[str, str]]:
    process: dict[str, Any] = {
        "cmd": "/bin/bash",
        "args": ["-l", "-c", command],
    }
    if cwd:
        process["cwd"] = cwd
    if envs is not None:
        process["envs"] = dict(envs)
    body = _encode_connect_frame({"process": process, "stdin": False})
    headers = {
        **base_headers,
        "Content-Type": "application/connect+json",
        "Connect-Protocol-Version": "1",
        "Connect-Accept-Encoding": "identity",
        "Keepalive-Ping-Interval": "50",
    }
    if timeout_seconds is not None:
        headers["Connect-Timeout-Ms"] = str(js_round(timeout_seconds * 1000))
    return body, headers


def _parse_exec_response(raw_bytes: bytes, started: float, redact: Redactor) -> ExecResult:
    frames = _decode_connect_frames(raw_bytes)
    stdout_chunks: list[bytes] = []
    stderr_chunks: list[bytes] = []
    exit_code = 0

    for flags, message in frames:
        err_obj = message.get("error")
        if (flags & 0x02) != 0 and isinstance(err_obj, dict):
            detail = err_obj.get("message") or err_obj.get("code") or "stream error"
            raise RuntimeError(f"E2B command failed: {redact(str(detail))}")
        event = message.get("event")
        if not isinstance(event, dict):
            continue
        data = event.get("data")
        if isinstance(data, dict):
            stdout_b64 = data.get("stdout")
            if isinstance(stdout_b64, str):
                stdout_chunks.append(base64.b64decode(stdout_b64))
            stderr_b64 = data.get("stderr")
            if isinstance(stderr_b64, str):
                stderr_chunks.append(base64.b64decode(stderr_b64))
        end = event.get("end")
        if isinstance(end, dict):
            if end.get("error"):
                raise RuntimeError(f"E2B command failed: {redact(str(end['error']))}")
            raw_code = end.get("exitCode")
            if raw_code is None:
                raw_code = end.get("exit_code")
            exit_code = int(raw_code) if is_number(raw_code) else 0

    return ExecResult(
        stdout=b"".join(stdout_chunks).decode("utf-8"),
        stderr=b"".join(stderr_chunks).decode("utf-8"),
        exit_code=exit_code,
        duration_ms=int((time.monotonic() - started) * 1000),
    )


def _to_sandbox_info(item: Mapping[str, Any]) -> AdapterSandboxInfo:
    cpu = item.get("cpuCount")
    mem = item.get("memoryMB")
    return AdapterSandboxInfo(
        provider_id=str(item["sandboxID"]),
        status=str(item.get("state") or "running"),
        vcpu=clean_number(cpu) if is_number(cpu) else None,
        memory_gib=clean_number(mem / 1024) if is_number(mem) else None,
        image=str(item["templateID"]) if item.get("templateID") else None,
        created_at=str(item["startedAt"]) if item.get("startedAt") else None,
    )


class _E2BFiles:
    def __init__(self, data_url: str, headers_fn: Any, ctx: AdapterContext, redact: Redactor) -> None:
        self._data_url = data_url
        self._headers_fn = headers_fn
        self._ctx = ctx
        self._redact = redact

    def read(self, remote_path: str) -> str:
        res = perform_request(
            self._ctx.client,
            "GET",
            f"{self._data_url}/files?path={quote(remote_path, safe='')}",
            "E2B",
            self._redact,
            headers=self._headers_fn(),
        )
        return res.text

    def write(self, remote_path: str, content: str) -> None:
        perform_request(
            self._ctx.client,
            "POST",
            f"{self._data_url}/files?path={quote(remote_path, safe='')}",
            "E2B",
            self._redact,
            headers=self._headers_fn({"Content-Type": "application/octet-stream"}),
            content=content.encode("utf-8"),
        )


class _E2BHandle:
    def __init__(
        self,
        info: Mapping[str, Any],
        default_domain: str,
        api_key: str,
        ctx: AdapterContext,
    ) -> None:
        meta = _to_sandbox_info(info)
        self.provider_id = meta.provider_id
        self.status = meta.status
        self.vcpu = meta.vcpu
        self.memory_gib = meta.memory_gib
        self.image = meta.image
        self.created_at = meta.created_at
        raw_domain = info.get("domain")
        sandbox_domain = raw_domain.strip() if isinstance(raw_domain, str) and raw_domain.strip() else default_domain
        self._data_url = _envd_base_url(self.provider_id, sandbox_domain)
        self._api_url = f"https://api.{default_domain}"
        envd_token = info.get("envdAccessToken")
        token_str = envd_token if isinstance(envd_token, str) and envd_token else None
        self._redact = extend_redactor(ctx.redact, [token_str])
        self._ctx = ctx
        self._api_headers = lambda: {"X-API-Key": api_key}

        def _envd_headers(extra: Mapping[str, str] | None = None) -> dict[str, str]:
            headers = {
                "E2b-Sandbox-Id": self.provider_id,
                "E2b-Sandbox-Port": str(_ENVD_PORT),
            }
            if token_str:
                headers["X-Access-Token"] = token_str
            if extra:
                headers.update(extra)
            return headers

        self._envd_headers = _envd_headers
        self.files = _E2BFiles(self._data_url, _envd_headers, ctx, self._redact)

    def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        started = time.monotonic()
        body, headers = _build_exec_request(
            command, cwd, envs, timeout_seconds, self._envd_headers()
        )
        res = perform_request(
            self._ctx.client,
            "POST",
            f"{self._data_url}/process.Process/Start",
            "E2B",
            self._redact,
            headers=headers,
            content=body,
        )
        return _parse_exec_response(res.content, started, self._redact)

    def stop(self) -> None:
        perform_request(
            self._ctx.client,
            "DELETE",
            f"{self._api_url}/sandboxes/{quote(self.provider_id, safe='')}",
            "E2B",
            self._redact,
            headers=self._api_headers(),
        )

    def __repr__(self) -> str:
        return f"_E2BHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class _AsyncE2BFiles:
    def __init__(
        self, data_url: str, headers_fn: Any, ctx: AsyncAdapterContext, redact: Redactor
    ) -> None:
        self._data_url = data_url
        self._headers_fn = headers_fn
        self._ctx = ctx
        self._redact = redact

    async def read(self, remote_path: str) -> str:
        res = await perform_async_request(
            self._ctx.client,
            "GET",
            f"{self._data_url}/files?path={quote(remote_path, safe='')}",
            "E2B",
            self._redact,
            headers=self._headers_fn(),
        )
        return res.text

    async def write(self, remote_path: str, content: str) -> None:
        await perform_async_request(
            self._ctx.client,
            "POST",
            f"{self._data_url}/files?path={quote(remote_path, safe='')}",
            "E2B",
            self._redact,
            headers=self._headers_fn({"Content-Type": "application/octet-stream"}),
            content=content.encode("utf-8"),
        )


class _AsyncE2BHandle:
    def __init__(
        self,
        info: Mapping[str, Any],
        default_domain: str,
        api_key: str,
        ctx: AsyncAdapterContext,
    ) -> None:
        meta = _to_sandbox_info(info)
        self.provider_id = meta.provider_id
        self.status = meta.status
        self.vcpu = meta.vcpu
        self.memory_gib = meta.memory_gib
        self.image = meta.image
        self.created_at = meta.created_at
        raw_domain = info.get("domain")
        sandbox_domain = raw_domain.strip() if isinstance(raw_domain, str) and raw_domain.strip() else default_domain
        self._data_url = _envd_base_url(self.provider_id, sandbox_domain)
        self._api_url = f"https://api.{default_domain}"
        envd_token = info.get("envdAccessToken")
        token_str = envd_token if isinstance(envd_token, str) and envd_token else None
        self._redact = extend_redactor(ctx.redact, [token_str])
        self._ctx = ctx
        self._api_headers = lambda: {"X-API-Key": api_key}

        def _envd_headers(extra: Mapping[str, str] | None = None) -> dict[str, str]:
            headers = {
                "E2b-Sandbox-Id": self.provider_id,
                "E2b-Sandbox-Port": str(_ENVD_PORT),
            }
            if token_str:
                headers["X-Access-Token"] = token_str
            if extra:
                headers.update(extra)
            return headers

        self._envd_headers = _envd_headers
        self.files = _AsyncE2BFiles(self._data_url, _envd_headers, ctx, self._redact)

    async def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        started = time.monotonic()
        body, headers = _build_exec_request(
            command, cwd, envs, timeout_seconds, self._envd_headers()
        )
        res = await perform_async_request(
            self._ctx.client,
            "POST",
            f"{self._data_url}/process.Process/Start",
            "E2B",
            self._redact,
            headers=headers,
            content=body,
        )
        return _parse_exec_response(res.content, started, self._redact)

    async def stop(self) -> None:
        await perform_async_request(
            self._ctx.client,
            "DELETE",
            f"{self._api_url}/sandboxes/{quote(self.provider_id, safe='')}",
            "E2B",
            self._redact,
            headers=self._api_headers(),
        )

    def __repr__(self) -> str:
        return f"_AsyncE2BHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class E2BAdapter:
    id = "e2b"
    price_slug = "e2b"

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize:
        return _resolve_e2b_size(vcpu, memory_gib)

    def create(self, req: AdapterCreateRequest, ctx: AdapterContext) -> _E2BHandle:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        domain, api_url = _control_plane_url(ctx.credentials)
        res = perform_request(
            ctx.client,
            "POST",
            f"{api_url}/v2/sandboxes",
            "E2B",
            ctx.redact,
            headers={"Content-Type": "application/json", "X-API-Key": api_key},
            json=_build_create_payload(req),
        )
        data = parse_json_response(res, "E2B", ctx.redact)
        return _E2BHandle(data, domain, api_key, ctx)

    def get(self, provider_id: str, ctx: AdapterContext) -> _E2BHandle:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        domain, api_url = _control_plane_url(ctx.credentials)
        res = perform_request(
            ctx.client,
            "GET",
            f"{api_url}/sandboxes/{quote(provider_id, safe='')}",
            "E2B",
            ctx.redact,
            headers={"X-API-Key": api_key},
        )
        data = parse_json_response(res, "E2B", ctx.redact)
        return _E2BHandle(data, domain, api_key, ctx)

    def list(self, ctx: AdapterContext) -> list[AdapterSandboxInfo]:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        _, api_url = _control_plane_url(ctx.credentials)
        res = perform_request(
            ctx.client,
            "GET",
            f"{api_url}/v2/sandboxes",
            "E2B",
            ctx.redact,
            headers={"X-API-Key": api_key},
        )
        items = parse_json_response(res, "E2B", ctx.redact)
        return [_to_sandbox_info(item) for item in items]

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        _, api_url = _control_plane_url(ctx.credentials)
        perform_request(
            ctx.client,
            "DELETE",
            f"{api_url}/sandboxes/{quote(provider_id, safe='')}",
            "E2B",
            ctx.redact,
            headers={"X-API-Key": api_key},
        )


class AsyncE2BAdapter:
    id = "e2b"
    price_slug = "e2b"

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize:
        return _resolve_e2b_size(vcpu, memory_gib)

    async def create(
        self, req: AdapterCreateRequest, ctx: AsyncAdapterContext
    ) -> _AsyncE2BHandle:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        domain, api_url = _control_plane_url(ctx.credentials)
        res = await perform_async_request(
            ctx.client,
            "POST",
            f"{api_url}/v2/sandboxes",
            "E2B",
            ctx.redact,
            headers={"Content-Type": "application/json", "X-API-Key": api_key},
            json=_build_create_payload(req),
        )
        data = parse_json_response(res, "E2B", ctx.redact)
        return _AsyncE2BHandle(data, domain, api_key, ctx)

    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> _AsyncE2BHandle:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        domain, api_url = _control_plane_url(ctx.credentials)
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{api_url}/sandboxes/{quote(provider_id, safe='')}",
            "E2B",
            ctx.redact,
            headers={"X-API-Key": api_key},
        )
        data = parse_json_response(res, "E2B", ctx.redact)
        return _AsyncE2BHandle(data, domain, api_key, ctx)

    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterSandboxInfo]:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        _, api_url = _control_plane_url(ctx.credentials)
        res = await perform_async_request(
            ctx.client,
            "GET",
            f"{api_url}/v2/sandboxes",
            "E2B",
            ctx.redact,
            headers={"X-API-Key": api_key},
        )
        items = parse_json_response(res, "E2B", ctx.redact)
        return [_to_sandbox_info(item) for item in items]

    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None:
        api_key = require_credential(ctx.credentials, "E2B_API_KEY", "E2B")
        _, api_url = _control_plane_url(ctx.credentials)
        await perform_async_request(
            ctx.client,
            "DELETE",
            f"{api_url}/sandboxes/{quote(provider_id, safe='')}",
            "E2B",
            ctx.redact,
            headers={"X-API-Key": api_key},
        )


e2b_adapter = E2BAdapter()
async_e2b_adapter = AsyncE2BAdapter()
