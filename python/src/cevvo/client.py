"""Top-level Cevvo and AsyncCevvo SDK clients."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
import os
from types import TracebackType
from typing import Any, cast

import httpx

from .adapters import (
    async_daytona_adapter,
    async_e2b_adapter,
    async_lambda_adapter,
    async_runpod_adapter,
    async_vast_adapter,
    create_async_modal_adapter,
    create_modal_adapter,
    daytona_adapter,
    e2b_adapter,
    lambda_adapter,
    runpod_adapter,
    vast_adapter,
)
from .config import default_state_path, load_credentials
from .gpu_router import AsyncGpuRouter, GpuRouter
from .prices import (
    DEFAULT_CACHE_TTL_SECONDS,
    DEFAULT_TIMEOUT_SECONDS,
    AsyncPriceClient,
    PriceClient,
)
from .redact import create_redactor
from .router import AsyncSandboxRouter, SandboxRouter
from .types import (
    AsyncGpuAdapter,
    AsyncSandboxAdapter,
    GpuAdapter,
    ModalModuleLoader,
    ProviderKeyInput,
    ProviderStatus,
    RoutingPolicy,
    SandboxAdapter,
)

_UNSET = object()


def _resolve_state_path(
    state_path: object, env: Mapping[str, str | None] | None
) -> str | None:
    if state_path is _UNSET:
        return default_state_path(env)
    if state_path is None:
        return None
    return os.fspath(cast(str | os.PathLike[str], state_path))


def _copy_statuses(statuses: Sequence[ProviderStatus]) -> list[ProviderStatus]:
    return [
        ProviderStatus(
            provider=s.provider,
            label=s.label,
            kind=s.kind,
            phase=s.phase,
            configured=s.configured,
            source=s.source,
            variables=list(s.variables),
            optional_variables=list(s.optional_variables),
        )
        for s in statuses
    ]


class Cevvo:
    """Synchronous client for Cevvo pricing data and multi-provider sandbox and GPU routing."""

    def __init__(
        self,
        api_key: str | None = None,
        *,
        base_url: str | None = None,
        policy: RoutingPolicy = "cheapest",
        prefer: Sequence[str] = (),
        only: Sequence[str] | None = None,
        keys: ProviderKeyInput | None = None,
        env: Mapping[str, str | None] | None = None,
        config_path: str | os.PathLike[str] | None = None,
        state_path: str | os.PathLike[str] | None = cast(Any, _UNSET),
        http_client: httpx.Client | None = None,
        timeout: float | None = DEFAULT_TIMEOUT_SECONDS,
        cache_ttl: float = DEFAULT_CACHE_TTL_SECONDS,
        adapters: Sequence[SandboxAdapter] | None = None,
        gpu_adapters: Sequence[GpuAdapter] | None = None,
        modal_loader: ModalModuleLoader | None = None,
    ) -> None:
        self._owns_client = http_client is None
        self._http_client = (
            http_client
            if http_client is not None
            else httpx.Client(timeout=timeout, trust_env=True)
        )
        loaded = load_credentials(api_key=api_key, keys=keys, env=env, config_path=config_path)
        redact = create_redactor(loaded.secrets)
        cevvo_key = loaded.by_provider.get("cevvo", {}).get("CEVVO_API_KEY")
        self._statuses = loaded.statuses

        self.prices = PriceClient(
            api_key=cevvo_key,
            base_url=base_url,
            http_client=self._http_client,
            timeout=timeout,
            cache_ttl=cache_ttl,
            redact=redact,
        )
        resolved_adapters: Sequence[SandboxAdapter] = (
            adapters
            if adapters is not None
            else (e2b_adapter, daytona_adapter, create_modal_adapter(load_modal=modal_loader))
        )
        resolved_state_path = _resolve_state_path(state_path, env)
        self.sandboxes = SandboxRouter(
            adapters=resolved_adapters,
            prices=self.prices,
            credentials=loaded.by_provider,
            statuses=loaded.statuses,
            policy=policy,
            prefer=prefer,
            only=only,
            state_path=resolved_state_path,
            http_client=self._http_client,
            redact=redact,
        )
        resolved_gpu_adapters: Sequence[GpuAdapter] = (
            gpu_adapters
            if gpu_adapters is not None
            else (runpod_adapter, lambda_adapter, vast_adapter)
        )
        self.gpus = GpuRouter(
            adapters=resolved_gpu_adapters,
            prices=self.prices,
            credentials=loaded.by_provider,
            statuses=loaded.statuses,
            policy=policy,
            prefer=prefer,
            only=only,
            state_path=resolved_state_path,
            http_client=self._http_client,
            redact=redact,
        )

    def providers(self) -> list[ProviderStatus]:
        """Return provider credential status (names and sources only, never values)."""
        return _copy_statuses(self._statuses)

    def close(self) -> None:
        """Close the underlying httpx.Client if owned by this instance."""
        if self._owns_client:
            self._http_client.close()

    def __enter__(self) -> Cevvo:
        return self

    def __exit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        self.close()

    def to_dict(self) -> dict[str, Any]:
        return {
            "prices": self.prices.to_dict(),
            "sandboxes": self.sandboxes.to_dict(),
            "gpus": self.gpus.to_dict(),
            "providers": [s.to_dict() for s in self._statuses],
        }

    def __repr__(self) -> str:
        return (
            f"Cevvo(prices={self.prices!r}, sandboxes={self.sandboxes!r}, gpus={self.gpus!r})"
        )


class AsyncCevvo:
    """Asynchronous client for Cevvo pricing data and multi-provider sandbox and GPU routing."""

    def __init__(
        self,
        api_key: str | None = None,
        *,
        base_url: str | None = None,
        policy: RoutingPolicy = "cheapest",
        prefer: Sequence[str] = (),
        only: Sequence[str] | None = None,
        keys: ProviderKeyInput | None = None,
        env: Mapping[str, str | None] | None = None,
        config_path: str | os.PathLike[str] | None = None,
        state_path: str | os.PathLike[str] | None = cast(Any, _UNSET),
        http_client: httpx.AsyncClient | None = None,
        timeout: float | None = DEFAULT_TIMEOUT_SECONDS,
        cache_ttl: float = DEFAULT_CACHE_TTL_SECONDS,
        adapters: Sequence[AsyncSandboxAdapter] | None = None,
        gpu_adapters: Sequence[AsyncGpuAdapter] | None = None,
        modal_loader: ModalModuleLoader | None = None,
    ) -> None:
        self._owns_client = http_client is None
        self._http_client = (
            http_client
            if http_client is not None
            else httpx.AsyncClient(timeout=timeout, trust_env=True)
        )
        loaded = load_credentials(api_key=api_key, keys=keys, env=env, config_path=config_path)
        redact = create_redactor(loaded.secrets)
        cevvo_key = loaded.by_provider.get("cevvo", {}).get("CEVVO_API_KEY")
        self._statuses = loaded.statuses

        self.prices = AsyncPriceClient(
            api_key=cevvo_key,
            base_url=base_url,
            http_client=self._http_client,
            timeout=timeout,
            cache_ttl=cache_ttl,
            redact=redact,
        )
        resolved_adapters: Sequence[AsyncSandboxAdapter] = (
            adapters
            if adapters is not None
            else (
                async_e2b_adapter,
                async_daytona_adapter,
                create_async_modal_adapter(load_modal=modal_loader),
            )
        )
        resolved_state_path = _resolve_state_path(state_path, env)
        self.sandboxes = AsyncSandboxRouter(
            adapters=resolved_adapters,
            prices=self.prices,
            credentials=loaded.by_provider,
            statuses=loaded.statuses,
            policy=policy,
            prefer=prefer,
            only=only,
            state_path=resolved_state_path,
            http_client=self._http_client,
            redact=redact,
        )
        resolved_gpu_adapters: Sequence[AsyncGpuAdapter] = (
            gpu_adapters
            if gpu_adapters is not None
            else (async_runpod_adapter, async_lambda_adapter, async_vast_adapter)
        )
        self.gpus = AsyncGpuRouter(
            adapters=resolved_gpu_adapters,
            prices=self.prices,
            credentials=loaded.by_provider,
            statuses=loaded.statuses,
            policy=policy,
            prefer=prefer,
            only=only,
            state_path=resolved_state_path,
            http_client=self._http_client,
            redact=redact,
        )

    def providers(self) -> list[ProviderStatus]:
        """Return provider credential status (names and sources only, never values)."""
        return _copy_statuses(self._statuses)

    async def aclose(self) -> None:
        """Close the underlying httpx.AsyncClient if owned by this instance."""
        if self._owns_client:
            await self._http_client.aclose()

    async def __aenter__(self) -> AsyncCevvo:
        return self

    async def __aexit__(
        self,
        exc_type: type[BaseException] | None,
        exc: BaseException | None,
        tb: TracebackType | None,
    ) -> None:
        await self.aclose()

    def to_dict(self) -> dict[str, Any]:
        return {
            "prices": self.prices.to_dict(),
            "sandboxes": self.sandboxes.to_dict(),
            "gpus": self.gpus.to_dict(),
            "providers": [s.to_dict() for s in self._statuses],
        }

    def __repr__(self) -> str:
        return (
            f"AsyncCevvo(prices={self.prices!r}, sandboxes={self.sandboxes!r}, gpus={self.gpus!r})"
        )
