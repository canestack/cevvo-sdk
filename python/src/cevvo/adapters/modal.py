"""Modal sandbox adapters (sync and async) using the optional official `modal` extra.

Modal exposes sandboxes over gRPC rather than a public REST API.
Units: Modal's `Sandbox.create(cpu=...)` reserves physical CPU cores (1 physical core = 2 vCPU,
matching Modal reference docs and Cevvo's `modal-sandboxes` record).
Filesystem access uses Modal's `sandbox.filesystem.read_text(remote_path)` and
`sandbox.filesystem.write_text(data, remote_path)` API.
"""

from __future__ import annotations

import asyncio
from collections.abc import Mapping
import importlib
import inspect
import time
from typing import Any

from ..redact import Redactor, sanitize_message
from ..types import (
    AdapterContext,
    AdapterCreateRequest,
    AdapterSandboxInfo,
    AsyncAdapterContext,
    ExecResult,
    ModalModuleLoader,
    ResolvedSize,
    clean_number,
    js_round,
)
from .http import require_credential

_DEFAULT_APP_NAME = "cevvo-sandboxes"
_DEFAULT_IMAGE = "python:3.12-slim"


def _default_modal_loader() -> Any:
    return importlib.import_module("modal")


def _resolve_modal_size(vcpu: float, memory_gib: float) -> ResolvedSize:
    billed_vcpu = max(0.25, vcpu)
    memory_mib = max(128, js_round(memory_gib * 1024))
    return ResolvedSize(vcpu=clean_number(billed_vcpu), memory_gib=clean_number(memory_mib / 1024))


def _decode_stream_output(value: Any) -> str:
    if isinstance(value, bytes):
        return value.decode("utf-8")
    return str(value)


def _close_client_sync(client: Any) -> None:
    close_fn = getattr(client, "close", None)
    if callable(close_fn):
        close_fn()


async def _call_aio(fn: Any, *args: Any, **kwargs: Any) -> Any:
    aio = getattr(fn, "aio", None)
    result = aio(*args, **kwargs) if callable(aio) else fn(*args, **kwargs)
    if inspect.isawaitable(result):
        return await result
    return result


async def _close_client_async(client: Any) -> None:
    close_fn = getattr(client, "close", None)
    if callable(close_fn):
        await _call_aio(close_fn)


def _import_modal(loader: ModalModuleLoader, redact: Redactor) -> Any:
    try:
        return loader()
    except ModuleNotFoundError as err:
        if err.name == "modal":
            raise RuntimeError(
                'Install the optional "modal" package to run sandboxes on Modal (pip install "cevvo[modal]").'
            ) from None
        raise RuntimeError(f'Could not load the "modal" package: {sanitize_message(err, redact)}') from None
    except Exception as err:
        raise RuntimeError(f'Could not load the "modal" package: {sanitize_message(err, redact)}') from None


def _open_client_sync(ctx: AdapterContext, loader: ModalModuleLoader) -> tuple[Any, Any]:
    token_id = require_credential(ctx.credentials, "MODAL_TOKEN_ID", "Modal")
    token_secret = require_credential(ctx.credentials, "MODAL_TOKEN_SECRET", "Modal")
    mod = _import_modal(loader, ctx.redact)
    try:
        client = mod.Client.from_credentials(token_id, token_secret)
    except Exception as err:
        raise RuntimeError(
            f"Modal client initialization failed: {sanitize_message(err, ctx.redact)}"
        ) from None
    return mod, client


async def _open_client_async(ctx: AsyncAdapterContext, loader: ModalModuleLoader) -> tuple[Any, Any]:
    token_id = require_credential(ctx.credentials, "MODAL_TOKEN_ID", "Modal")
    token_secret = require_credential(ctx.credentials, "MODAL_TOKEN_SECRET", "Modal")
    try:
        mod = loader()
        if inspect.isawaitable(mod):
            mod = await mod
    except ModuleNotFoundError as err:
        if err.name == "modal":
            raise RuntimeError(
                'Install the optional "modal" package to run sandboxes on Modal (pip install "cevvo[modal]").'
            ) from None
        raise RuntimeError(
            f'Could not load the "modal" package: {sanitize_message(err, ctx.redact)}'
        ) from None
    except Exception as err:
        raise RuntimeError(
            f'Could not load the "modal" package: {sanitize_message(err, ctx.redact)}'
        ) from None
    try:
        client = await _call_aio(mod.Client.from_credentials, token_id, token_secret)
    except Exception as err:
        raise RuntimeError(
            f"Modal client initialization failed: {sanitize_message(err, ctx.redact)}"
        ) from None
    return mod, client


def _build_create_kwargs(app: Any, image: Any, client: Any, req: AdapterCreateRequest) -> dict[str, Any]:
    kwargs: dict[str, Any] = {
        "app": app,
        "image": image,
        "cpu": clean_number(req.vcpu / 2),
        "memory": js_round(req.memory_gib * 1024),
        "client": client,
    }
    if req.timeout_minutes is not None:
        kwargs["timeout"] = max(1, js_round(req.timeout_minutes * 60))
    return kwargs


def _build_exec_kwargs(
    cwd: str | None,
    envs: Mapping[str, str] | None,
    timeout_seconds: float | None,
) -> dict[str, Any]:
    kwargs: dict[str, Any] = {}
    if cwd:
        kwargs["workdir"] = cwd
    if envs is not None:
        kwargs["env"] = dict(envs)
    if timeout_seconds is not None:
        kwargs["timeout"] = max(1, js_round(timeout_seconds))
    return kwargs


class _ModalFiles:
    def __init__(self, sandbox: Any, redact: Redactor) -> None:
        self._sandbox = sandbox
        self._redact = redact

    def read(self, remote_path: str) -> str:
        try:
            return str(self._sandbox.filesystem.read_text(remote_path))
        except Exception as err:
            raise RuntimeError(f"Modal file read failed: {sanitize_message(err, self._redact)}") from None

    def write(self, remote_path: str, content: str) -> None:
        try:
            self._sandbox.filesystem.write_text(content, remote_path)
        except Exception as err:
            raise RuntimeError(f"Modal file write failed: {sanitize_message(err, self._redact)}") from None


class _ModalHandle:
    def __init__(
        self,
        client: Any,
        sandbox: Any,
        *,
        vcpu: int | float | None,
        memory_gib: int | float | None,
        image: str | None,
        redact: Redactor,
    ) -> None:
        self._client = client
        self._sandbox = sandbox
        self._redact = redact
        self.provider_id = str(sandbox.object_id)
        self.status = "running"
        self.vcpu = vcpu
        self.memory_gib = memory_gib
        self.image = image
        self.created_at: str | None = None
        self.files = _ModalFiles(sandbox, redact)

    def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        started = time.monotonic()
        try:
            proc = self._sandbox.exec(
                "/bin/sh",
                "-lc",
                command,
                **_build_exec_kwargs(cwd, envs, timeout_seconds),
            )
            stdout = _decode_stream_output(proc.stdout.read())
            stderr = _decode_stream_output(proc.stderr.read())
            exit_code = int(proc.wait())
        except Exception as err:
            raise RuntimeError(f"Modal exec failed: {sanitize_message(err, self._redact)}") from None
        return ExecResult(
            stdout=stdout,
            stderr=stderr,
            exit_code=exit_code,
            duration_ms=int((time.monotonic() - started) * 1000),
        )

    def stop(self) -> None:
        try:
            self._sandbox.terminate()
        except Exception as err:
            raise RuntimeError(f"Modal stop failed: {sanitize_message(err, self._redact)}") from None
        finally:
            _close_client_sync(self._client)

    def __repr__(self) -> str:
        return f"_ModalHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class _AsyncModalFiles:
    def __init__(self, sandbox: Any, redact: Redactor) -> None:
        self._sandbox = sandbox
        self._redact = redact

    async def read(self, remote_path: str) -> str:
        try:
            return str(await _call_aio(self._sandbox.filesystem.read_text, remote_path))
        except Exception as err:
            raise RuntimeError(f"Modal file read failed: {sanitize_message(err, self._redact)}") from None

    async def write(self, remote_path: str, content: str) -> None:
        try:
            await _call_aio(self._sandbox.filesystem.write_text, content, remote_path)
        except Exception as err:
            raise RuntimeError(f"Modal file write failed: {sanitize_message(err, self._redact)}") from None


class _AsyncModalHandle:
    def __init__(
        self,
        client: Any,
        sandbox: Any,
        *,
        vcpu: int | float | None,
        memory_gib: int | float | None,
        image: str | None,
        redact: Redactor,
    ) -> None:
        self._client = client
        self._sandbox = sandbox
        self._redact = redact
        self.provider_id = str(sandbox.object_id)
        self.status = "running"
        self.vcpu = vcpu
        self.memory_gib = memory_gib
        self.image = image
        self.created_at: str | None = None
        self.files = _AsyncModalFiles(sandbox, redact)

    async def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        started = time.monotonic()
        try:
            proc = await _call_aio(
                self._sandbox.exec,
                "/bin/sh",
                "-lc",
                command,
                **_build_exec_kwargs(cwd, envs, timeout_seconds),
            )
            raw_out, raw_err, raw_code = await asyncio.gather(
                _call_aio(proc.stdout.read),
                _call_aio(proc.stderr.read),
                _call_aio(proc.wait),
            )
        except Exception as err:
            raise RuntimeError(f"Modal exec failed: {sanitize_message(err, self._redact)}") from None
        return ExecResult(
            stdout=_decode_stream_output(raw_out),
            stderr=_decode_stream_output(raw_err),
            exit_code=int(raw_code),
            duration_ms=int((time.monotonic() - started) * 1000),
        )

    async def stop(self) -> None:
        try:
            await _call_aio(self._sandbox.terminate)
        except Exception as err:
            raise RuntimeError(f"Modal stop failed: {sanitize_message(err, self._redact)}") from None
        finally:
            await _close_client_async(self._client)

    def __repr__(self) -> str:
        return f"_AsyncModalHandle(provider_id={self.provider_id!r}, status={self.status!r})"


class ModalAdapter:
    id = "modal"
    price_slug = "modal-sandboxes"

    def __init__(
        self,
        *,
        app_name: str = _DEFAULT_APP_NAME,
        default_image: str = _DEFAULT_IMAGE,
        load_modal: ModalModuleLoader | None = None,
    ) -> None:
        self._app_name = app_name
        self._default_image = default_image
        self._loader = load_modal or _default_modal_loader

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize:
        return _resolve_modal_size(vcpu, memory_gib)

    def create(self, req: AdapterCreateRequest, ctx: AdapterContext) -> _ModalHandle:
        mod, client = _open_client_sync(ctx, self._loader)
        try:
            app = mod.App.lookup(self._app_name, create_if_missing=True, client=client)
            image_tag = (req.image or "").strip() or self._default_image
            image = mod.Image.from_registry(image_tag)
            sandbox = mod.Sandbox.create(**_build_create_kwargs(app, image, client, req))
            return _ModalHandle(
                client,
                sandbox,
                vcpu=clean_number(req.vcpu),
                memory_gib=clean_number(req.memory_gib),
                image=image_tag,
                redact=ctx.redact,
            )
        except Exception as err:
            _close_client_sync(client)
            raise RuntimeError(f"Modal create failed: {sanitize_message(err, ctx.redact)}") from None

    def get(self, provider_id: str, ctx: AdapterContext) -> _ModalHandle:
        mod, client = _open_client_sync(ctx, self._loader)
        try:
            sandbox = mod.Sandbox.from_id(provider_id, client=client)
            return _ModalHandle(
                client, sandbox, vcpu=None, memory_gib=None, image=None, redact=ctx.redact
            )
        except Exception as err:
            _close_client_sync(client)
            raise RuntimeError(f"Modal get failed: {sanitize_message(err, ctx.redact)}") from None

    def list(self, ctx: AdapterContext) -> list[AdapterSandboxInfo]:
        mod, client = _open_client_sync(ctx, self._loader)
        try:
            return [
                AdapterSandboxInfo(provider_id=str(sb.object_id), status="running")
                for sb in mod.Sandbox.list(client=client)
            ]
        except Exception as err:
            raise RuntimeError(f"Modal list failed: {sanitize_message(err, ctx.redact)}") from None
        finally:
            _close_client_sync(client)

    def stop(self, provider_id: str, ctx: AdapterContext) -> None:
        mod, client = _open_client_sync(ctx, self._loader)
        try:
            sandbox = mod.Sandbox.from_id(provider_id, client=client)
            sandbox.terminate()
        except Exception as err:
            raise RuntimeError(f"Modal stop failed: {sanitize_message(err, ctx.redact)}") from None
        finally:
            _close_client_sync(client)


class AsyncModalAdapter:
    id = "modal"
    price_slug = "modal-sandboxes"

    def __init__(
        self,
        *,
        app_name: str = _DEFAULT_APP_NAME,
        default_image: str = _DEFAULT_IMAGE,
        load_modal: ModalModuleLoader | None = None,
    ) -> None:
        self._app_name = app_name
        self._default_image = default_image
        self._loader = load_modal or _default_modal_loader

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize:
        return _resolve_modal_size(vcpu, memory_gib)

    async def create(
        self, req: AdapterCreateRequest, ctx: AsyncAdapterContext
    ) -> _AsyncModalHandle:
        mod, client = await _open_client_async(ctx, self._loader)
        try:
            app = await _call_aio(
                mod.App.lookup, self._app_name, create_if_missing=True, client=client
            )
            image_tag = (req.image or "").strip() or self._default_image
            image = mod.Image.from_registry(image_tag)
            sandbox = await _call_aio(
                mod.Sandbox.create, **_build_create_kwargs(app, image, client, req)
            )
            return _AsyncModalHandle(
                client,
                sandbox,
                vcpu=clean_number(req.vcpu),
                memory_gib=clean_number(req.memory_gib),
                image=image_tag,
                redact=ctx.redact,
            )
        except Exception as err:
            await _close_client_async(client)
            raise RuntimeError(f"Modal create failed: {sanitize_message(err, ctx.redact)}") from None

    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> _AsyncModalHandle:
        mod, client = await _open_client_async(ctx, self._loader)
        try:
            sandbox = await _call_aio(mod.Sandbox.from_id, provider_id, client=client)
            return _AsyncModalHandle(
                client, sandbox, vcpu=None, memory_gib=None, image=None, redact=ctx.redact
            )
        except Exception as err:
            await _close_client_async(client)
            raise RuntimeError(f"Modal get failed: {sanitize_message(err, ctx.redact)}") from None

    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterSandboxInfo]:
        mod, client = await _open_client_async(ctx, self._loader)
        try:
            list_fn = mod.Sandbox.list
            aio = getattr(list_fn, "aio", None)
            stream = aio(client=client) if callable(aio) else list_fn(client=client)
            if inspect.isawaitable(stream):
                stream = await stream
            results: list[AdapterSandboxInfo] = []
            if hasattr(stream, "__aiter__"):
                async for sb in stream:
                    results.append(AdapterSandboxInfo(provider_id=str(sb.object_id), status="running"))
            else:
                for sb in stream:
                    results.append(AdapterSandboxInfo(provider_id=str(sb.object_id), status="running"))
            return results
        except Exception as err:
            raise RuntimeError(f"Modal list failed: {sanitize_message(err, ctx.redact)}") from None
        finally:
            await _close_client_async(client)

    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None:
        mod, client = await _open_client_async(ctx, self._loader)
        try:
            sandbox = await _call_aio(mod.Sandbox.from_id, provider_id, client=client)
            await _call_aio(sandbox.terminate)
        except Exception as err:
            raise RuntimeError(f"Modal stop failed: {sanitize_message(err, ctx.redact)}") from None
        finally:
            await _close_client_async(client)


def create_modal_adapter(
    *,
    app_name: str = _DEFAULT_APP_NAME,
    default_image: str = _DEFAULT_IMAGE,
    load_modal: ModalModuleLoader | None = None,
) -> ModalAdapter:
    """Create a synchronous Modal sandbox adapter."""
    return ModalAdapter(app_name=app_name, default_image=default_image, load_modal=load_modal)


def create_async_modal_adapter(
    *,
    app_name: str = _DEFAULT_APP_NAME,
    default_image: str = _DEFAULT_IMAGE,
    load_modal: ModalModuleLoader | None = None,
) -> AsyncModalAdapter:
    """Create an asynchronous Modal sandbox adapter."""
    return AsyncModalAdapter(app_name=app_name, default_image=default_image, load_modal=load_modal)
