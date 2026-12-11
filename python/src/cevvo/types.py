"""Typed structures and adapter protocols for the Cevvo SDK."""

from __future__ import annotations

from collections.abc import Awaitable, Callable, Mapping, Sequence
from dataclasses import dataclass, field
from typing import Any, Literal, Protocol, TypedDict, TypeGuard
import math

import httpx

from .redact import Redactor

ProviderName = Literal["e2b", "daytona", "modal", "runpod", "lambda", "vast", "cevvo"]
SandboxProviderName = Literal["e2b", "daytona", "modal"]
GpuProviderName = Literal["runpod", "lambda", "vast"]
GpuPricingMode = Literal["on-demand", "spot"]
ProviderKind = Literal["sandbox", "gpu", "prices"]
CredentialSource = Literal["env", "config", "env+config", "option", "none"]
RoutingPolicy = Literal["cheapest", "prefer"]
CandidateStatus = Literal["selected", "candidate", "skipped", "failed"]
PriceSource = Literal["cevvo", "provider", "none"]

ProviderKeyValues = dict[str, str]
ProviderKeyInput = Mapping[str, str | Mapping[str, str]]
ModalModuleLoader = Callable[[], Any]


def is_number(value: Any) -> TypeGuard[int | float]:
    """Return True for finite int/float values, excluding booleans."""
    return isinstance(value, (int, float)) and not isinstance(value, bool) and math.isfinite(value)


def is_int(value: Any) -> TypeGuard[int]:
    """Return True for integer values, excluding booleans."""
    return isinstance(value, int) and not isinstance(value, bool)


def js_round(value: float) -> int:
    """Match JavaScript Math.round half-towards-positive-infinity behavior."""
    return math.floor(value + 0.5)


def round_usd(value: float) -> float:
    """Round a USD figure to six decimal places matching the TypeScript SDK."""
    return js_round(value * 1_000_000) / 1_000_000


def clean_number(value: int | float) -> int | float:
    """Represent exact whole floats as int for clean table and JSON formatting."""
    if isinstance(value, float) and math.isfinite(value) and value.is_integer():
        return int(value)
    return value


@dataclass(frozen=True)
class ProviderSpec:
    id: ProviderName
    label: str
    kind: ProviderKind
    phase: Literal[1, 2]
    required_env: tuple[str, ...]
    optional_env: tuple[str, ...]
    secret_env: tuple[str, ...]


@dataclass(frozen=True)
class ProviderStatus:
    provider: ProviderName
    label: str
    kind: ProviderKind
    phase: Literal[1, 2]
    configured: bool
    source: CredentialSource
    variables: list[str]
    optional_variables: list[str]

    def to_dict(self) -> dict[str, Any]:
        return {
            "provider": self.provider,
            "label": self.label,
            "kind": self.kind,
            "phase": self.phase,
            "configured": self.configured,
            "source": self.source,
            "variables": list(self.variables),
            "optionalVariables": list(self.optional_variables),
        }


class _PlanRequired(TypedDict):
    name: str


class Plan(_PlanRequired, total=False):
    usd_per_month: float | None
    includes: str | None


class _SourceRequired(TypedDict):
    url: str


class Source(_SourceRequired, total=False):
    fact: str
    title: str


class _SandboxSummaryOptional(TypedDict, total=False):
    logo: str | None
    pricing_url: str | None
    open_source: str | None
    self_host: bool | None
    gpu: str | None
    ref_2cpu_4gib_hour_usd: float | None
    cpu_usd_per_vcpu_hour: float | None
    ram_usd_per_gib_hour: float | None
    session_usd_per_hour: float | None
    per_call_usd: float | None
    storage_usd_per_gib_month: float | None
    billing_increment: str | None
    free_tier: str | None
    free_credit_usd: float | None
    isolation: str | None
    cold_start: str | None
    max_session: str | None
    persistence: str | None
    ref_working: str | None


class SandboxSummary(_SandboxSummaryOptional):
    slug: str
    name: str
    category: str
    url: str
    tagline: str
    status: str
    pricing_model: str
    plans: list[Plan]
    sdks: list[str]
    sources: list[Source]


class PricesResponse(TypedDict):
    checked: str
    priced_on: str
    count: int
    sandboxes: list[SandboxSummary]


class GpuSummary(TypedDict):
    slug: str
    name: str
    maker: str
    memory: str
    unit: str
    clouds: int
    on_demand_low_usd: float | None
    on_demand_low_cloud: str | None
    on_demand_high_usd: float | None
    on_demand_high_cloud: str | None
    spot_low_usd: float | None
    spot_low_cloud: str | None
    url: str


class GpusResponse(TypedDict):
    checked: str
    unit: str
    count: int
    chips: list[GpuSummary]


class GpuOffer(TypedDict, total=False):
    cloud: str
    cloud_slug: str
    slug: str
    provider: str
    on_demand_usd: float | None
    spot_usd: float | None
    sold_as: int | str | Sequence[int | str] | None
    in_stock: bool | None
    available: bool | None


class GpuDetailResponse(TypedDict, total=False):
    slug: str
    name: str
    offers: list[GpuOffer]


class ModelSummary(TypedDict):
    slug: str
    id: str
    name: str
    maker: str
    context: int | None
    open_weights: int | bool | None
    hosts: int
    input_low_usd: float | None
    output_at_low_usd: float | None
    low_host: str | None
    input_high_usd: float | None
    high_host: str | None
    url: str


class ModelsResponse(TypedDict):
    fetched: str
    unit: str
    count: int
    models: list[ModelSummary]


class ModelDetailResponse(TypedDict, total=False):
    slug: str
    id: str
    name: str
    maker: str


@dataclass(frozen=True)
class RateLimitInfo:
    """Rate-limit window information from X-RateLimit-* response headers."""

    limit: int
    remaining: int
    reset: int


@dataclass(frozen=True)
class ExecResult:
    stdout: str
    stderr: str
    exit_code: int
    duration_ms: int

    def to_dict(self) -> dict[str, Any]:
        return {
            "stdout": self.stdout,
            "stderr": self.stderr,
            "exitCode": self.exit_code,
            "durationMs": self.duration_ms,
        }


class SandboxFiles(Protocol):
    def read(self, remote_path: str) -> str: ...
    def write(self, remote_path: str, content: str) -> None: ...


class AsyncSandboxFiles(Protocol):
    async def read(self, remote_path: str) -> str: ...
    async def write(self, remote_path: str, content: str) -> None: ...


@dataclass
class RouteCandidate:
    provider: str
    price_slug: str
    usd_per_hour: float | None
    billed_vcpu: int | float
    billed_memory_gib: int | float
    status: CandidateStatus
    reason: str | None = None

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "provider": self.provider,
            "priceSlug": self.price_slug,
            "usdPerHour": self.usd_per_hour,
            "billedVcpu": clean_number(self.billed_vcpu),
            "billedMemoryGiB": clean_number(self.billed_memory_gib),
            "status": self.status,
        }
        if self.reason is not None:
            data["reason"] = self.reason
        return data


@dataclass(frozen=True)
class RouteRequest:
    vcpu: int | float
    memory_gib: int | float
    needs: list[str]
    provider: str | None = None

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "vcpu": clean_number(self.vcpu),
            "memoryGiB": clean_number(self.memory_gib),
            "needs": list(self.needs),
        }
        if self.provider is not None:
            data["provider"] = self.provider
        return data


@dataclass(frozen=True)
class RouteDecision:
    policy: RoutingPolicy
    requested: RouteRequest
    chosen: str
    usd_per_hour: float | None
    candidates: list[RouteCandidate]

    def to_dict(self) -> dict[str, Any]:
        return {
            "policy": self.policy,
            "requested": self.requested.to_dict(),
            "chosen": self.chosen,
            "usdPerHour": self.usd_per_hour,
            "candidates": [c.to_dict() for c in self.candidates],
        }


@dataclass(frozen=True)
class SandboxInfo:
    id: str
    provider: str
    provider_id: str
    status: str
    vcpu: int | float | None = None
    memory_gib: int | float | None = None
    image: str | None = None
    usd_per_hour: float | None = None
    created_at: str | None = None
    _has_usd_per_hour: bool = field(default=False, repr=False, compare=False)

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "id": self.id,
            "provider": self.provider,
            "providerId": self.provider_id,
            "status": self.status,
        }
        if self.vcpu is not None:
            data["vcpu"] = clean_number(self.vcpu)
        if self.memory_gib is not None:
            data["memoryGiB"] = clean_number(self.memory_gib)
        if self.image is not None:
            data["image"] = self.image
        if self.usd_per_hour is not None or self._has_usd_per_hour:
            data["usdPerHour"] = self.usd_per_hour
        if self.created_at is not None:
            data["createdAt"] = self.created_at
        return data


@dataclass(frozen=True)
class AdapterSandboxInfo:
    provider_id: str
    status: str
    vcpu: int | float | None = None
    memory_gib: int | float | None = None
    image: str | None = None
    created_at: str | None = None


@dataclass(frozen=True)
class ResolvedSize:
    vcpu: int | float
    memory_gib: int | float
    usd_per_hour: float | None = None


@dataclass(frozen=True)
class FixedSizeTier:
    vcpu: int | float
    memory_gib: int | float
    usd_per_hour: float | None = None


@dataclass(frozen=True)
class AdapterCreateRequest:
    vcpu: int | float
    memory_gib: int | float
    timeout_minutes: float | None = None
    image: str | None = None


class AdapterContext:
    """Sync runtime context handed to sandbox and GPU adapters without exposing secrets in repr."""

    __slots__ = ("_get_credentials", "client", "redact")

    def __init__(
        self,
        credentials: ProviderKeyValues,
        client: httpx.Client,
        redact: Redactor,
    ) -> None:
        copied = dict(credentials)
        self._get_credentials = lambda: dict(copied)
        self.client = client
        self.redact = redact

    @property
    def credentials(self) -> ProviderKeyValues:
        return self._get_credentials()

    def __repr__(self) -> str:
        return f"AdapterContext(keys={sorted(self._get_credentials().keys())!r})"


class AsyncAdapterContext:
    """Async runtime context handed to sandbox and GPU adapters without exposing secrets in repr."""

    __slots__ = ("_get_credentials", "client", "redact")

    def __init__(
        self,
        credentials: ProviderKeyValues,
        client: httpx.AsyncClient,
        redact: Redactor,
    ) -> None:
        copied = dict(credentials)
        self._get_credentials = lambda: dict(copied)
        self.client = client
        self.redact = redact

    @property
    def credentials(self) -> ProviderKeyValues:
        return self._get_credentials()

    def __repr__(self) -> str:
        return f"AsyncAdapterContext(keys={sorted(self._get_credentials().keys())!r})"


class AdapterHandle(Protocol):
    @property
    def provider_id(self) -> str: ...
    @property
    def status(self) -> str: ...
    @property
    def vcpu(self) -> int | float | None: ...
    @property
    def memory_gib(self) -> int | float | None: ...
    @property
    def image(self) -> str | None: ...
    @property
    def created_at(self) -> str | None: ...
    @property
    def files(self) -> SandboxFiles: ...

    def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult: ...

    def stop(self) -> None: ...


class AsyncAdapterHandle(Protocol):
    @property
    def provider_id(self) -> str: ...
    @property
    def status(self) -> str: ...
    @property
    def vcpu(self) -> int | float | None: ...
    @property
    def memory_gib(self) -> int | float | None: ...
    @property
    def image(self) -> str | None: ...
    @property
    def created_at(self) -> str | None: ...
    @property
    def files(self) -> AsyncSandboxFiles: ...

    async def exec(
        self,
        command: str,
        *,
        cwd: str | None = None,
        envs: Mapping[str, str] | None = None,
        timeout_seconds: float | None = None,
    ) -> ExecResult: ...

    async def stop(self) -> None: ...


class SandboxAdapter(Protocol):
    @property
    def id(self) -> str: ...
    @property
    def price_slug(self) -> str: ...

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize: ...
    def create(self, req: AdapterCreateRequest, ctx: AdapterContext) -> AdapterHandle: ...
    def get(self, provider_id: str, ctx: AdapterContext) -> AdapterHandle: ...
    def list(self, ctx: AdapterContext) -> list[AdapterSandboxInfo]: ...
    def stop(self, provider_id: str, ctx: AdapterContext) -> None: ...


class AsyncSandboxAdapter(Protocol):
    @property
    def id(self) -> str: ...
    @property
    def price_slug(self) -> str: ...

    def resolve_size(self, vcpu: float, memory_gib: float) -> ResolvedSize: ...
    async def create(
        self, req: AdapterCreateRequest, ctx: AsyncAdapterContext
    ) -> AsyncAdapterHandle: ...
    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> AsyncAdapterHandle: ...
    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterSandboxInfo]: ...
    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None: ...


@dataclass(frozen=True)
class GpuSshInfo:
    host: str
    port: int
    user: str
    command: str

    def to_dict(self) -> dict[str, Any]:
        return {
            "host": self.host,
            "port": self.port,
            "user": self.user,
            "command": self.command,
        }


@dataclass
class GpuRouteCandidate:
    provider: str
    chip: str
    count: int
    pricing: GpuPricingMode
    usd_per_gpu_hour: float | None
    usd_per_hour: float | None
    price_source: PriceSource
    status: CandidateStatus
    sold_as: list[int] | None = None
    region: str | None = None
    reason: str | None = None

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "provider": self.provider,
            "chip": self.chip,
            "count": self.count,
            "pricing": self.pricing,
            "usdPerGpuHour": self.usd_per_gpu_hour,
            "usdPerHour": self.usd_per_hour,
            "priceSource": self.price_source,
            "status": self.status,
        }
        if self.sold_as is not None:
            data["soldAs"] = list(self.sold_as)
        if self.region is not None:
            data["region"] = self.region
        if self.reason is not None:
            data["reason"] = self.reason
        return data


@dataclass(frozen=True)
class GpuRouteRequest:
    chip: str
    count: int
    pricing: GpuPricingMode
    provider: str | None = None
    region: str | None = None

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "chip": self.chip,
            "count": self.count,
            "pricing": self.pricing,
        }
        if self.provider is not None:
            data["provider"] = self.provider
        if self.region is not None:
            data["region"] = self.region
        return data


@dataclass(frozen=True)
class GpuRouteDecision:
    policy: RoutingPolicy
    price_source: Literal["cevvo", "provider"]
    requested: GpuRouteRequest
    chosen: str
    usd_per_hour: float | None
    usd_per_gpu_hour: float | None
    candidates: list[GpuRouteCandidate]
    notice: str | None = None

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "policy": self.policy,
            "priceSource": self.price_source,
            "requested": self.requested.to_dict(),
            "chosen": self.chosen,
            "usdPerHour": self.usd_per_hour,
            "usdPerGpuHour": self.usd_per_gpu_hour,
            "candidates": [c.to_dict() for c in self.candidates],
        }
        if self.notice is not None:
            data["notice"] = self.notice
        return data


@dataclass(frozen=True)
class GpuLaunchPlan:
    provider: str
    chip: str
    count: int
    pricing: GpuPricingMode
    usd_per_hour: float | None
    usd_per_gpu_hour: float | None
    price_source: PriceSource
    attempt: int
    region: str | None = None

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "provider": self.provider,
            "chip": self.chip,
            "count": self.count,
            "pricing": self.pricing,
            "usdPerHour": self.usd_per_hour,
            "usdPerGpuHour": self.usd_per_gpu_hour,
            "priceSource": self.price_source,
            "attempt": self.attempt,
        }
        if self.region is not None:
            data["region"] = self.region
        return data


@dataclass(frozen=True)
class GpuInfo:
    id: str
    provider: str
    provider_id: str
    status: str
    chip: str | None = None
    count: int | None = None
    pricing: GpuPricingMode | None = None
    region: str | None = None
    image: str | None = None
    usd_per_hour: float | None = None
    usd_per_gpu_hour: float | None = None
    ssh: GpuSshInfo | None = None
    created_at: str | None = None
    _has_usd_per_hour: bool = field(default=False, repr=False, compare=False)
    _has_usd_per_gpu_hour: bool = field(default=False, repr=False, compare=False)
    _has_ssh: bool = field(default=False, repr=False, compare=False)

    def to_dict(self) -> dict[str, Any]:
        data: dict[str, Any] = {
            "id": self.id,
            "provider": self.provider,
            "providerId": self.provider_id,
            "status": self.status,
        }
        if self.chip is not None:
            data["chip"] = self.chip
        if self.count is not None:
            data["count"] = self.count
        if self.pricing is not None:
            data["pricing"] = self.pricing
        if self.region is not None:
            data["region"] = self.region
        if self.image is not None:
            data["image"] = self.image
        if self.usd_per_hour is not None or self._has_usd_per_hour:
            data["usdPerHour"] = self.usd_per_hour
        if self.usd_per_gpu_hour is not None or self._has_usd_per_gpu_hour:
            data["usdPerGpuHour"] = self.usd_per_gpu_hour
        if self.ssh is not None:
            data["ssh"] = self.ssh.to_dict()
        elif self._has_ssh:
            data["ssh"] = None
        if self.created_at is not None:
            data["createdAt"] = self.created_at
        return data


@dataclass(frozen=True)
class AdapterGpuInfo:
    provider_id: str
    status: str
    chip: str | None = None
    count: int | None = None
    pricing: GpuPricingMode | None = None
    region: str | None = None
    image: str | None = None
    usd_per_hour: float | None = None
    usd_per_gpu_hour: float | None = None
    ssh: GpuSshInfo | None = None
    created_at: str | None = None
    has_ssh: bool = False


@dataclass(frozen=True)
class GpuAvailabilityRequest:
    chip: str
    count: int
    pricing: GpuPricingMode
    region: str | None = None
    offer: GpuOffer | None = None


@dataclass(frozen=True)
class GpuAvailabilityResult:
    available: bool
    usd_per_hour: float | None = None
    usd_per_gpu_hour: float | None = None
    region: str | None = None
    reason: str | None = None
    target: Any = None


@dataclass(frozen=True)
class GpuAdapterLaunchRequest:
    chip: str
    count: int
    pricing: GpuPricingMode
    ssh_public_key: str | None = None
    image: str | None = None
    region: str | None = None
    name: str | None = None
    target: Any = None


class GpuAdapterHandle(Protocol):
    @property
    def provider_id(self) -> str: ...
    @property
    def status(self) -> str: ...
    @property
    def chip(self) -> str | None: ...
    @property
    def count(self) -> int | None: ...
    @property
    def pricing(self) -> GpuPricingMode | None: ...
    @property
    def region(self) -> str | None: ...
    @property
    def image(self) -> str | None: ...
    @property
    def usd_per_hour(self) -> float | None: ...
    @property
    def ssh(self) -> GpuSshInfo | None: ...
    @property
    def created_at(self) -> str | None: ...

    def stop(self) -> None: ...


class AsyncGpuAdapterHandle(Protocol):
    @property
    def provider_id(self) -> str: ...
    @property
    def status(self) -> str: ...
    @property
    def chip(self) -> str | None: ...
    @property
    def count(self) -> int | None: ...
    @property
    def pricing(self) -> GpuPricingMode | None: ...
    @property
    def region(self) -> str | None: ...
    @property
    def image(self) -> str | None: ...
    @property
    def usd_per_hour(self) -> float | None: ...
    @property
    def ssh(self) -> GpuSshInfo | None: ...
    @property
    def created_at(self) -> str | None: ...

    async def stop(self) -> None: ...


class GpuAdapter(Protocol):
    @property
    def id(self) -> str: ...
    @property
    def cloud_aliases(self) -> tuple[str, ...]: ...

    def launch(self, req: GpuAdapterLaunchRequest, ctx: AdapterContext) -> GpuAdapterHandle: ...
    def get(self, provider_id: str, ctx: AdapterContext) -> GpuAdapterHandle: ...
    def list(self, ctx: AdapterContext) -> list[AdapterGpuInfo]: ...
    def stop(self, provider_id: str, ctx: AdapterContext) -> None: ...


class AsyncGpuAdapter(Protocol):
    @property
    def id(self) -> str: ...
    @property
    def cloud_aliases(self) -> tuple[str, ...]: ...

    async def launch(
        self, req: GpuAdapterLaunchRequest, ctx: AsyncAdapterContext
    ) -> AsyncGpuAdapterHandle: ...
    async def get(self, provider_id: str, ctx: AsyncAdapterContext) -> AsyncGpuAdapterHandle: ...
    async def list(self, ctx: AsyncAdapterContext) -> list[AdapterGpuInfo]: ...
    async def stop(self, provider_id: str, ctx: AsyncAdapterContext) -> None: ...


ConfirmFn = Callable[[GpuLaunchPlan], bool]
AsyncConfirmFn = Callable[[GpuLaunchPlan], bool | Awaitable[bool]]
NoticeFn = Callable[[str], None]
