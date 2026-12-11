"""Multi-provider sandbox routers (sync and async)."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from datetime import datetime, timezone
import math
import sys
from types import TracebackType
from typing import Any, Generic, TypeVar

import httpx

from .config import read_state, record_sandbox_state, remove_sandbox_state
from .prices import AsyncPriceClient, PriceClient, estimate_hourly_usd, find_unmet_needs
from .redact import Redactor, sanitize_message
from .types import (
    AdapterContext,
    AdapterCreateRequest,
    AdapterHandle,
    AdapterSandboxInfo,
    AsyncAdapterContext,
    AsyncAdapterHandle,
    AsyncSandboxAdapter,
    AsyncSandboxFiles,
    ExecResult,
    ProviderKeyValues,
    ProviderStatus,
    RouteCandidate,
    RouteDecision,
    RouteRequest,
    RoutingPolicy,
    SandboxAdapter,
    SandboxFiles,
    SandboxInfo,
    clean_number,
    is_number,
)

_DEFAULT_VCPU = 2
_DEFAULT_MEMORY_GIB = 4
_AdapterT = TypeVar("_AdapterT")


def _utc_now_iso() -> str:
    return datetime.now(tz=timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def parse_sandbox_id(sandbox_id: str) -> tuple[str, str]:
    """Split a '<provider>:<provider_id>' identifier into (provider, provider_id)."""
    trimmed = sandbox_id.strip()
    sep = trimmed.find(":")
    if sep <= 0 or sep == len(trimmed) - 1:
        raise ValueError(f'Invalid sandbox id "{sandbox_id}". Expected format "<provider>:<id>".')
    return trimmed[:sep].lower(), trimmed[sep + 1 :]


def _assert_positive(value: float, label: str) -> None:
    if not is_number(value) or value <= 0:
        raise ValueError(f"{label} must be a positive number.")


class _FilesProxy:
    def __init__(self, target: SandboxFiles) -> None:
        self._target = target

    def read(self, remote_path: str) -> str:
        return self._target.read(remote_path)

    def write(self, remote_path: str, content: str) -> None:
        self._target.write(remote_path, content)


class _AsyncFilesProxy:
    def __init__(self, target: AsyncSandboxFiles) -> None:
        self._target = target

    async def read(self, remote_path: str) -> str:
        return await self._target.read(remote_path)

    async def write(self, remote_path: str, content: str) -> None:
        await self._target.write(remote_path, content)


class Sandbox:
    """Running synchronous sandbox handle; supports use as a context manager that stops on exit."""

    def __init__(
        self,
        *,
        provider: str,
        handle: AdapterHandle,
        usd_per_hour: float | None,
        route: RouteDecision | None,
        state_path: str | None,
    ) -> None:
        self.id = f"{provider}:{handle.provider_id}"
        self.provider = provider
        self.provider_id = handle.provider_id
        self.usd_per_hour = usd_per_hour
        self.route = route
        self.files: SandboxFiles = _FilesProxy(handle.files)
        self._handle = handle
        self._state_path = state_path

    def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        return self._handle.exec(command, cwd=cwd, envs=envs, timeout_seconds=timeout_seconds)

    def stop(self) -> None:
        self._handle.stop()
        if self._state_path:
            remove_sandbox_state(self._state_path, self.id)

    def __enter__(self) -> Sandbox:
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        self.stop()

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "provider": self.provider,
            "providerId": self.provider_id,
            "usdPerHour": self.usd_per_hour,
            "route": self.route.to_dict() if self.route is not None else None,
        }

    def __repr__(self) -> str:
        return f"Sandbox(id={self.id!r}, provider={self.provider!r}, usd_per_hour={self.usd_per_hour!r})"


class AsyncSandbox:
    """Running asynchronous sandbox handle; stops automatically on async context manager exit."""

    def __init__(
        self,
        *,
        provider: str,
        handle: AsyncAdapterHandle,
        usd_per_hour: float | None,
        route: RouteDecision | None,
        state_path: str | None,
    ) -> None:
        self.id = f"{provider}:{handle.provider_id}"
        self.provider = provider
        self.provider_id = handle.provider_id
        self.usd_per_hour = usd_per_hour
        self.route = route
        self.files: AsyncSandboxFiles = _AsyncFilesProxy(handle.files)
        self._handle = handle
        self._state_path = state_path

    async def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult:
        return await self._handle.exec(command, cwd=cwd, envs=envs, timeout_seconds=timeout_seconds)

    async def stop(self) -> None:
        await self._handle.stop()
        if self._state_path:
            remove_sandbox_state(self._state_path, self.id)

    async def __aenter__(self) -> AsyncSandbox:
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        await self.stop()

    def to_dict(self) -> dict[str, Any]:
        return {
            "id": self.id,
            "provider": self.provider,
            "providerId": self.provider_id,
            "usdPerHour": self.usd_per_hour,
            "route": self.route.to_dict() if self.route is not None else None,
        }

    def __repr__(self) -> str:
        return (
            f"AsyncSandbox(id={self.id!r}, provider={self.provider!r}, "
            f"usd_per_hour={self.usd_per_hour!r})"
        )


@dataclass
class _EligibleEntry(Generic[_AdapterT]):
    adapter: _AdapterT
    candidate: RouteCandidate
    index: int


class _BaseSandboxRouter(Generic[_AdapterT]):
    def __init__(
        self,
        *,
        adapters: Sequence[_AdapterT],
        credentials: Mapping[str, ProviderKeyValues],
        statuses: Sequence[ProviderStatus],
        policy: RoutingPolicy,
        prefer: Sequence[str],
        only: Sequence[str] | None,
        state_path: str | None,
        redact: Redactor,
    ) -> None:
        self._adapters: list[_AdapterT] = list(adapters)
        self._adapter_map: dict[str, _AdapterT] = {getattr(a, "id"): a for a in self._adapters}
        vault = {k: dict(v) for k, v in credentials.items()}
        self._cred_lookup: Callable[[str], ProviderKeyValues] = lambda p: dict(vault.get(p, {}))
        self._status_map: dict[str, ProviderStatus] = {s.provider: s for s in statuses}
        self.policy: RoutingPolicy = policy
        self.prefer: tuple[str, ...] = tuple(p.strip().lower() for p in prefer if p.strip())
        self.only: tuple[str, ...] | None = (
            tuple(p.strip().lower() for p in only if p.strip()) if only is not None else None
        )
        self._state_path = state_path
        self._redact = redact

    def _is_configured(self, provider: str) -> bool:
        status = self._status_map.get(provider)
        return status.configured if status is not None else True

    def _require_configured_adapter(self, provider: str) -> _AdapterT:
        adapter = self._adapter_map.get(provider)
        if adapter is None:
            supported = ", ".join(getattr(a, "id") for a in self._adapters)
            raise RuntimeError(
                f'Unknown sandbox provider "{provider}". Supported providers: {supported}.'
            )
        if not self._is_configured(provider):
            raise RuntimeError(
                f'Provider "{provider}" has no credentials configured. Run "cevvo keys set {provider}".'
            )
        return adapter

    def _validate_create(
        self,
        vcpu: float,
        memory_gib: float,
        timeout_minutes: float | None,
        needs: Sequence[str] | None,
        provider: str | None,
    ) -> tuple[int | float, int | float, list[str], str | None]:
        _assert_positive(vcpu, "vcpu")
        _assert_positive(memory_gib, "memory_gib")
        if timeout_minutes is not None:
            _assert_positive(timeout_minutes, "timeout_minutes")
        clean_needs = [n.strip() for n in (needs or ()) if n.strip()]
        req_provider = provider.strip().lower() if provider and provider.strip() else None
        if req_provider and req_provider not in self._adapter_map:
            supported = ", ".join(getattr(a, "id") for a in self._adapters)
            raise RuntimeError(
                f'Unknown sandbox provider "{provider}". Supported providers: {supported}.'
            )
        return clean_number(vcpu), clean_number(memory_gib), clean_needs, req_provider

    def _plan_candidates(
        self,
        price_by_slug: Mapping[str, Mapping[str, Any]],
        vcpu: int | float,
        memory_gib: int | float,
        needs: list[str],
        requested_provider: str | None,
    ) -> tuple[list[RouteCandidate], list[_EligibleEntry[_AdapterT]]]:
        candidates: list[RouteCandidate] = []
        eligible: list[_EligibleEntry[_AdapterT]] = []

        for index, adapter in enumerate(self._adapters):
            adapter_id: str = getattr(adapter, "id")
            price_slug: str = getattr(adapter, "price_slug")
            price_record = price_by_slug.get(price_slug)

            try:
                resolved = getattr(adapter, "resolve_size")(vcpu, memory_gib)
            except Exception as err:
                candidates.append(
                    RouteCandidate(
                        provider=adapter_id,
                        price_slug=price_slug,
                        usd_per_hour=None,
                        billed_vcpu=vcpu,
                        billed_memory_gib=memory_gib,
                        status="skipped",
                        reason=sanitize_message(err, self._redact),
                    )
                )
                continue

            usd_per_hour = (
                resolved.usd_per_hour
                if resolved.usd_per_hour is not None
                else (
                    estimate_hourly_usd(price_record, resolved.vcpu, resolved.memory_gib)
                    if price_record is not None
                    else None
                )
            )
            candidate = RouteCandidate(
                provider=adapter_id,
                price_slug=price_slug,
                usd_per_hour=usd_per_hour,
                billed_vcpu=clean_number(resolved.vcpu),
                billed_memory_gib=clean_number(resolved.memory_gib),
                status="candidate",
            )
            candidates.append(candidate)

            if requested_provider and adapter_id != requested_provider:
                candidate.status = "skipped"
                candidate.reason = f'excluded by provider "{requested_provider}"'
                continue
            if not requested_provider and self.only is not None and adapter_id not in self.only:
                candidate.status = "skipped"
                candidate.reason = "excluded by only filter"
                continue
            if not self._is_configured(adapter_id):
                candidate.status = "skipped"
                candidate.reason = "no credentials configured"
                continue
            if needs:
                unmet = find_unmet_needs(price_record, needs)
                if unmet:
                    candidate.status = "skipped"
                    candidate.reason = f"missing needs: {', '.join(unmet)}"
                    continue

            eligible.append(_EligibleEntry(adapter=adapter, candidate=candidate, index=index))

        if not eligible:
            configured_count = sum(1 for a in self._adapters if self._is_configured(getattr(a, "id")))
            if configured_count == 0 and not requested_provider:
                raise RuntimeError(
                    'No configured sandbox providers. Set environment variables or run "cevvo keys set <provider>".'
                )
            summary = "; ".join(f"{c.provider} ({c.reason or c.status})" for c in candidates)
            raise RuntimeError(f"No suitable sandbox provider available: {summary}.")

        def _prefer_rank(provider_id: str) -> int:
            try:
                return self.prefer.index(provider_id)
            except ValueError:
                return sys.maxsize

        def _price_rank(usd: float | None) -> float:
            return math.inf if usd is None else usd

        if self.policy == "prefer":
            eligible.sort(
                key=lambda e: (
                    _prefer_rank(getattr(e.adapter, "id")),
                    _price_rank(e.candidate.usd_per_hour),
                    e.index,
                )
            )
        else:
            eligible.sort(
                key=lambda e: (
                    _price_rank(e.candidate.usd_per_hour),
                    _prefer_rank(getattr(e.adapter, "id")),
                    e.index,
                )
            )
        return candidates, eligible

    def _finalize_selection(
        self,
        *,
        adapter_id: str,
        price_record: Mapping[str, Any] | None,
        candidate: RouteCandidate,
        candidates: list[RouteCandidate],
        handle: AdapterHandle | AsyncAdapterHandle,
        vcpu: int | float,
        memory_gib: int | float,
        needs: list[str],
        requested_provider: str | None,
        requested_image: str | None,
    ) -> tuple[float | None, RouteDecision]:
        final_vcpu = clean_number(handle.vcpu) if handle.vcpu is not None else candidate.billed_vcpu
        final_memory = (
            clean_number(handle.memory_gib)
            if handle.memory_gib is not None
            else candidate.billed_memory_gib
        )
        size_changed = final_vcpu != candidate.billed_vcpu or final_memory != candidate.billed_memory_gib
        final_usd = (
            estimate_hourly_usd(price_record, final_vcpu, final_memory)
            if size_changed and price_record is not None
            else candidate.usd_per_hour
        )
        candidate.billed_vcpu = final_vcpu
        candidate.billed_memory_gib = final_memory
        candidate.usd_per_hour = final_usd
        candidate.status = "selected"

        route = RouteDecision(
            policy=self.policy,
            requested=RouteRequest(
                vcpu=vcpu,
                memory_gib=memory_gib,
                needs=needs,
                provider=requested_provider,
            ),
            chosen=adapter_id,
            usd_per_hour=final_usd,
            candidates=candidates,
        )
        if self._state_path:
            full_id = f"{adapter_id}:{handle.provider_id}"
            record_sandbox_state(
                self._state_path,
                {
                    "id": full_id,
                    "provider": adapter_id,
                    "providerId": handle.provider_id,
                    "vcpu": final_vcpu,
                    "memoryGiB": final_memory,
                    "image": handle.image if handle.image is not None else requested_image,
                    "usdPerHour": final_usd,
                    "createdAt": handle.created_at or _utc_now_iso(),
                },
            )
        return final_usd, route

    def _stored_by_id(self) -> dict[str, dict[str, Any]]:
        if not self._state_path:
            return {}
        return {entry["id"]: entry for entry in read_state(self._state_path)["sandboxes"]}

    def _active_adapters(self) -> list[_AdapterT]:
        active: list[_AdapterT] = []
        for adapter in self._adapters:
            adapter_id: str = getattr(adapter, "id")
            if self.only is not None and adapter_id not in self.only:
                continue
            if self._is_configured(adapter_id):
                active.append(adapter)
        return active

    @staticmethod
    def _merge_list_items(
        adapter_id: str,
        items: Sequence[AdapterSandboxInfo],
        stored_by_id: Mapping[str, Mapping[str, Any]],
    ) -> list[SandboxInfo]:
        merged: list[SandboxInfo] = []
        for item in items:
            full_id = f"{adapter_id}:{item.provider_id}"
            stored = stored_by_id.get(full_id)
            has_usd = stored is not None and "usdPerHour" in stored
            merged.append(
                SandboxInfo(
                    id=full_id,
                    provider=adapter_id,
                    provider_id=item.provider_id,
                    status=item.status,
                    vcpu=item.vcpu if item.vcpu is not None else (stored.get("vcpu") if stored else None),
                    memory_gib=(
                        item.memory_gib
                        if item.memory_gib is not None
                        else (stored.get("memoryGiB") if stored else None)
                    ),
                    image=item.image if item.image is not None else (stored.get("image") if stored else None),
                    usd_per_hour=stored.get("usdPerHour") if stored else None,
                    created_at=(
                        item.created_at
                        if item.created_at is not None
                        else (stored.get("createdAt") if stored else None)
                    ),
                    _has_usd_per_hour=has_usd,
                )
            )
        return merged

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "policy": self.policy,
            "prefer": list(self.prefer),
            "providers": [getattr(a, "id") for a in self._adapters],
        }
        if self.only is not None:
            data["only"] = list(self.only)
        return data

    def __repr__(self) -> str:
        providers = [getattr(a, "id") for a in self._adapters]
        return f"{type(self).__name__}(policy={self.policy!r}, providers={providers!r})"


class SandboxRouter(_BaseSandboxRouter[SandboxAdapter]):
    """Synchronous router selecting the best matching sandbox provider with fallback."""

    def __init__(
        self,
        *,
        adapters: Sequence[SandboxAdapter],
        prices: PriceClient,
        credentials: Mapping[str, ProviderKeyValues],
        statuses: Sequence[ProviderStatus],
        policy: RoutingPolicy,
        prefer: Sequence[str],
        only: Sequence[str] | None,
        state_path: str | None,
        http_client: httpx.Client,
        redact: Redactor,
    ) -> None:
        super().__init__(
            adapters=adapters,
            credentials=credentials,
            statuses=statuses,
            policy=policy,
            prefer=prefer,
            only=only,
            state_path=state_path,
            redact=redact,
        )
        self._prices = prices
        self._http_client = http_client

    def _adapter_context(self, provider: str) -> AdapterContext:
        return AdapterContext(self._cred_lookup(provider), self._http_client, self._redact)

    def create(
        self,
        *,
        vcpu: float = _DEFAULT_VCPU,
        memory_gib: float = _DEFAULT_MEMORY_GIB,
        timeout_minutes: float | None = None,
        image: str | None = None,
        needs: Sequence[str] | None = None,
        provider: str | None = None,
    ) -> Sandbox:
        """Choose the best matching configured provider and create a sandbox."""
        clean_vcpu, clean_mem, clean_needs, req_provider = self._validate_create(
            vcpu, memory_gib, timeout_minutes, needs, provider
        )
        catalog = self._prices.raw()
        price_by_slug = {record["slug"]: record for record in catalog["sandboxes"]}
        candidates, eligible = self._plan_candidates(
            price_by_slug, clean_vcpu, clean_mem, clean_needs, req_provider
        )

        failures: list[str] = []
        for entry in eligible:
            adapter = entry.adapter
            candidate = entry.candidate
            try:
                handle = adapter.create(
                    AdapterCreateRequest(
                        vcpu=candidate.billed_vcpu,
                        memory_gib=candidate.billed_memory_gib,
                        timeout_minutes=timeout_minutes,
                        image=image,
                    ),
                    self._adapter_context(adapter.id),
                )
                final_usd, route = self._finalize_selection(
                    adapter_id=adapter.id,
                    price_record=price_by_slug.get(adapter.price_slug),
                    candidate=candidate,
                    candidates=candidates,
                    handle=handle,
                    vcpu=clean_vcpu,
                    memory_gib=clean_mem,
                    needs=clean_needs,
                    requested_provider=req_provider,
                    requested_image=image,
                )
                return Sandbox(
                    provider=adapter.id,
                    handle=handle,
                    usd_per_hour=final_usd,
                    route=route,
                    state_path=self._state_path,
                )
            except Exception as err:
                reason = sanitize_message(err, self._redact)
                candidate.status = "failed"
                candidate.reason = reason
                failures.append(f"{adapter.id}: {reason}")

        raise RuntimeError(
            self._redact(f"All sandbox providers failed ({'; '.join(failures)}).")
        )

    def get(self, sandbox_id: str) -> Sandbox:
        """Reattach to an existing sandbox using its '<provider>:<provider_id>' id."""
        provider, provider_id = parse_sandbox_id(sandbox_id)
        adapter = self._require_configured_adapter(provider)
        handle = adapter.get(provider_id, self._adapter_context(provider))
        stored = self._stored_by_id().get(f"{provider}:{provider_id}")
        return Sandbox(
            provider=provider,
            handle=handle,
            usd_per_hour=stored.get("usdPerHour") if stored else None,
            route=None,
            state_path=self._state_path,
        )

    def list(self) -> list[SandboxInfo]:
        """List sandboxes across all configured providers."""
        active = self._active_adapters()
        if not active:
            return []
        stored_by_id = self._stored_by_id()
        results: list[SandboxInfo] = []
        for adapter in active:
            items = adapter.list(self._adapter_context(adapter.id))
            results.extend(self._merge_list_items(adapter.id, items, stored_by_id))
        return results

    def stop(self, sandbox_id: str) -> None:
        """Stop (terminate/delete) a sandbox by its '<provider>:<provider_id>' id."""
        provider, provider_id = parse_sandbox_id(sandbox_id)
        adapter = self._require_configured_adapter(provider)
        adapter.stop(provider_id, self._adapter_context(provider))
        if self._state_path:
            remove_sandbox_state(self._state_path, f"{provider}:{provider_id}")


class AsyncSandboxRouter(_BaseSandboxRouter[AsyncSandboxAdapter]):
    """Asynchronous router selecting the best matching sandbox provider with fallback."""

    def __init__(
        self,
        *,
        adapters: Sequence[AsyncSandboxAdapter],
        prices: AsyncPriceClient,
        credentials: Mapping[str, ProviderKeyValues],
        statuses: Sequence[ProviderStatus],
        policy: RoutingPolicy,
        prefer: Sequence[str],
        only: Sequence[str] | None,
        state_path: str | None,
        http_client: httpx.AsyncClient,
        redact: Redactor,
    ) -> None:
        super().__init__(
            adapters=adapters,
            credentials=credentials,
            statuses=statuses,
            policy=policy,
            prefer=prefer,
            only=only,
            state_path=state_path,
            redact=redact,
        )
        self._prices = prices
        self._http_client = http_client

    def _adapter_context(self, provider: str) -> AsyncAdapterContext:
        return AsyncAdapterContext(self._cred_lookup(provider), self._http_client, self._redact)

    async def create(
        self,
        *,
        vcpu: float = _DEFAULT_VCPU,
        memory_gib: float = _DEFAULT_MEMORY_GIB,
        timeout_minutes: float | None = None,
        image: str | None = None,
        needs: Sequence[str] | None = None,
        provider: str | None = None,
    ) -> AsyncSandbox:
        """Choose the best matching configured provider and create a sandbox asynchronously."""
        clean_vcpu, clean_mem, clean_needs, req_provider = self._validate_create(
            vcpu, memory_gib, timeout_minutes, needs, provider
        )
        catalog = await self._prices.raw()
        price_by_slug = {record["slug"]: record for record in catalog["sandboxes"]}
        candidates, eligible = self._plan_candidates(
            price_by_slug, clean_vcpu, clean_mem, clean_needs, req_provider
        )

        failures: list[str] = []
        for entry in eligible:
            adapter = entry.adapter
            candidate = entry.candidate
            try:
                handle = await adapter.create(
                    AdapterCreateRequest(
                        vcpu=candidate.billed_vcpu,
                        memory_gib=candidate.billed_memory_gib,
                        timeout_minutes=timeout_minutes,
                        image=image,
                    ),
                    self._adapter_context(adapter.id),
                )
                final_usd, route = self._finalize_selection(
                    adapter_id=adapter.id,
                    price_record=price_by_slug.get(adapter.price_slug),
                    candidate=candidate,
                    candidates=candidates,
                    handle=handle,
                    vcpu=clean_vcpu,
                    memory_gib=clean_mem,
                    needs=clean_needs,
                    requested_provider=req_provider,
                    requested_image=image,
                )
                return AsyncSandbox(
                    provider=adapter.id,
                    handle=handle,
                    usd_per_hour=final_usd,
                    route=route,
                    state_path=self._state_path,
                )
            except Exception as err:
                reason = sanitize_message(err, self._redact)
                candidate.status = "failed"
                candidate.reason = reason
                failures.append(f"{adapter.id}: {reason}")

        raise RuntimeError(
            self._redact(f"All sandbox providers failed ({'; '.join(failures)}).")
        )

    async def get(self, sandbox_id: str) -> AsyncSandbox:
        """Reattach to an existing sandbox using its '<provider>:<provider_id>' id."""
        provider, provider_id = parse_sandbox_id(sandbox_id)
        adapter = self._require_configured_adapter(provider)
        handle = await adapter.get(provider_id, self._adapter_context(provider))
        stored = self._stored_by_id().get(f"{provider}:{provider_id}")
        return AsyncSandbox(
            provider=provider,
            handle=handle,
            usd_per_hour=stored.get("usdPerHour") if stored else None,
            route=None,
            state_path=self._state_path,
        )

    async def list(self) -> list[SandboxInfo]:
        """List sandboxes concurrently across all configured providers."""
        active = self._active_adapters()
        if not active:
            return []
        stored_by_id = self._stored_by_id()
        pages = await asyncio.gather(
            *(adapter.list(self._adapter_context(adapter.id)) for adapter in active)
        )
        results: list[SandboxInfo] = []
        for adapter, items in zip(active, pages):
            results.extend(self._merge_list_items(adapter.id, items, stored_by_id))
        return results

    async def stop(self, sandbox_id: str) -> None:
        """Stop (terminate/delete) a sandbox by its '<provider>:<provider_id>' id."""
        provider, provider_id = parse_sandbox_id(sandbox_id)
        adapter = self._require_configured_adapter(provider)
        await adapter.stop(provider_id, self._adapter_context(provider))
        if self._state_path:
            remove_sandbox_state(self._state_path, f"{provider}:{provider_id}")
