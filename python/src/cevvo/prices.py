"""Cevvo v1 pricing API clients (sync and async) and pricing/capability helpers."""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from dataclasses import dataclass
from decimal import Decimal, ROUND_HALF_UP, localcontext
import math
import re
import time
from typing import Any, cast
from urllib.parse import quote

import httpx

from .errors import CevvoError
from .redact import Redactor, create_redactor, sanitize_message
from .types import (
    FixedSizeTier,
    GpuDetailResponse,
    GpusResponse,
    GpuSummary,
    ModelDetailResponse,
    ModelsResponse,
    ModelSummary,
    PricesResponse,
    RateLimitInfo,
    SandboxSummary,
    is_number,
    js_round,
    round_usd,
)

DEFAULT_BASE_URL = "https://api.cevvo.ai/v1"
DEFAULT_CACHE_TTL_SECONDS = 600.0
DEFAULT_TIMEOUT_SECONDS = 30.0

_KIND_GROUPS: dict[str, tuple[str, ...]] = {
    "agents": ("agent-sandbox", "managed-tool"),
    "boxes": ("compute", "dev-env", "computer-use"),
    "browsers": ("browser",),
}

_NEGATIVE_VALUE_RE = re.compile(r"^(no|none|false|n/a|unavailable)\b", re.IGNORECASE)
_UNSET = object()


@dataclass
class _CacheEntry:
    data: Any
    expires_at: float


def _normalize_base_url(base_url: str | None) -> str:
    trimmed = (DEFAULT_BASE_URL if base_url is None else base_url).rstrip("/")
    return trimmed if trimmed.endswith("/v1") else f"{trimmed}/v1"


def _parse_int_header(headers: httpx.Headers, name: str) -> int | None:
    raw = headers.get(name)
    if raw is None or not raw.strip():
        return None
    try:
        value = float(raw)
    except ValueError:
        return None
    return math.trunc(value) if math.isfinite(value) else None


def parse_rate_limit(headers: httpx.Headers) -> RateLimitInfo | None:
    """Parse X-RateLimit-* response headers into RateLimitInfo, if all three are present."""
    limit = _parse_int_header(headers, "x-ratelimit-limit")
    remaining = _parse_int_header(headers, "x-ratelimit-remaining")
    reset = _parse_int_header(headers, "x-ratelimit-reset")
    if limit is None or remaining is None or reset is None:
        return None
    return RateLimitInfo(limit=limit, remaining=remaining, reset=reset)


def _encode_segment(value: str, label: str) -> str:
    trimmed = value.strip() if isinstance(value, str) else ""
    if not trimmed:
        raise ValueError(f"{label} must be a non-empty string.")
    return quote(trimmed, safe="")


def matches_kind(sandbox: Mapping[str, Any], kind: str | None = None) -> bool:
    """Return True when a sandbox category matches a specific kind or group alias."""
    if not kind or not kind.strip() or kind.strip().lower() == "all":
        return True
    normalized = kind.strip().lower()
    category = str(sandbox.get("category", "")).lower()
    group = _KIND_GROUPS.get(normalized)
    if group is not None:
        return category in group
    return category == normalized


def estimate_hourly_usd(
    sandbox: Mapping[str, Any],
    vcpu: float,
    memory_gib: float,
) -> float | None:
    """Compute hourly USD cost for a sandbox catalog record at the requested size."""
    is_browser = sandbox.get("category") == "browser"
    cpu = sandbox.get("cpu_usd_per_vcpu_hour")
    ram = sandbox.get("ram_usd_per_gib_hour")
    session = sandbox.get("session_usd_per_hour")

    if not is_browser and is_number(cpu) and is_number(ram):
        return round_usd(cpu * vcpu + ram * memory_gib)
    if is_number(session):
        return round_usd(float(session))
    ref = sandbox.get("ref_2cpu_4gib_hour_usd")
    if vcpu == 2 and memory_gib == 4 and is_number(ref):
        return round_usd(float(ref))
    return None


def select_fixed_size(
    tiers: Sequence[FixedSizeTier],
    vcpu: float,
    memory_gib: float,
) -> FixedSizeTier | None:
    """Pick the smallest fixed size tier that meets or exceeds vcpu and memory_gib."""
    fitting = [tier for tier in tiers if tier.vcpu >= vcpu and tier.memory_gib >= memory_gib]
    if not fitting:
        return None
    fitting.sort(key=lambda tier: (tier.vcpu, tier.memory_gib))
    return fitting[0]


def _is_truthy_capability(value: Any) -> bool:
    if isinstance(value, bool):
        return value
    if is_number(value):
        return value > 0
    if isinstance(value, list):
        return len(value) > 0
    if isinstance(value, str):
        trimmed = value.strip()
        return bool(trimmed) and _NEGATIVE_VALUE_RE.match(trimmed) is None
    return False


def find_unmet_needs(
    record: Mapping[str, Any] | None,
    needs: Sequence[str],
) -> list[str]:
    """Return descriptions of requested capabilities missing from a /v1/prices record."""
    unmet: list[str] = []
    for raw in needs:
        label = raw.strip()
        need = label.lower()
        if not need:
            continue
        if record is None:
            unmet.append(f"{label} (no price catalog record)")
            continue
        if need == "persistence":
            if not _is_truthy_capability(record.get("persistence")):
                unmet.append(label)
            continue
        if need == "gpu":
            if not _is_truthy_capability(record.get("gpu")):
                unmet.append(label)
            continue
        if need in ("open_source", "open-source"):
            if not _is_truthy_capability(record.get("open_source")):
                unmet.append(label)
            continue
        if need in ("self_host", "self-host"):
            if record.get("self_host") is not True:
                unmet.append(label)
            continue
        if need in ("free_tier", "free-tier"):
            credit = record.get("free_credit_usd")
            has_credit = is_number(credit) and credit > 0
            if not _is_truthy_capability(record.get("free_tier")) and not has_credit:
                unmet.append(label)
            continue
        field_key = need if need in record else need.replace("-", "_")
        if field_key not in record:
            unmet.append(f"{label} (not in /v1/prices)")
            continue
        if not _is_truthy_capability(record[field_key]):
            unmet.append(label)
    return unmet


def format_usd(value: int | float | None) -> str:
    """Format a USD number using the same display rules as the TypeScript CLI."""
    if value is None or isinstance(value, bool) or not isinstance(value, (int, float)):
        return "-"
    if math.isnan(value):
        return "-"
    if value == 0:
        return "$0"
    if value >= 1000:
        return f"${js_round(float(value)):,}"
    exact = Decimal.from_float(float(value))
    if value >= 1:
        quantized = exact.quantize(Decimal("0.01"), rounding=ROUND_HALF_UP)
        return f"${quantized}"
    if value >= 0.1:
        text = str(exact.quantize(Decimal("0.001"), rounding=ROUND_HALF_UP))
        if text.endswith("0"):
            text = text[:-1]
        return f"${text}"
    with localcontext() as ctx:
        ctx.prec = 2
        ctx.rounding = ROUND_HALF_UP
        rounded = +exact
    normalized = rounded.normalize()
    as_float = float(normalized)
    if as_float != 0 and abs(as_float) < 1e-6:
        rendered = format(normalized, "e").replace("e-0", "e-")
    else:
        rendered = format(normalized, "f")
        if "." in rendered:
            rendered = rendered.rstrip("0").rstrip(".")
    return f"${rendered}"


def _filter_sandboxes(
    res: PricesResponse,
    *,
    kind: str | None = None,
    max_usd: float | None = None,
    limit: int | float | None = None,
) -> list[SandboxSummary]:
    items = list(res["sandboxes"])
    if kind:
        items = [item for item in items if matches_kind(item, kind)]
    if max_usd is not None:
        items = [
            item
            for item in items
            if is_number(item.get("ref_2cpu_4gib_hour_usd"))
            and float(item["ref_2cpu_4gib_hour_usd"]) <= max_usd  # type: ignore[arg-type]
        ]

    def _ref_rank(item: SandboxSummary) -> float:
        val = item.get("ref_2cpu_4gib_hour_usd")
        return float(val) if is_number(val) else math.inf

    items.sort(key=_ref_rank)
    if limit is not None:
        if not is_number(limit) or limit < 0:
            raise ValueError("limit must be a non-negative number.")
        items = items[: math.trunc(limit)]
    return items


def _filter_models(
    res: ModelsResponse,
    *,
    maker: str | None = None,
    limit: int | float | None = None,
) -> list[ModelSummary]:
    items = list(res["models"])
    if maker and maker.strip():
        target = maker.strip().lower()
        items = [item for item in items if str(item.get("maker", "")).lower() == target]
    if limit is not None:
        if not is_number(limit) or limit < 0:
            raise ValueError("limit must be a non-negative number.")
        items = items[: math.trunc(limit)]
    return items


def _parse_api_response(
    res: httpx.Response,
    redact: Redactor,
) -> tuple[Any, RateLimitInfo | None]:
    rate_limit = parse_rate_limit(res.headers)
    text = res.text
    parsed: Any = None
    if text:
        try:
            parsed = res.json()
        except ValueError:
            parsed = None

    if not res.is_success:
        error_obj = parsed.get("error") if isinstance(parsed, dict) else None
        err_dict = error_obj if isinstance(error_obj, dict) else {}
        raw_type = err_dict.get("type")
        raw_msg = err_dict.get("message")
        code = redact(raw_type if isinstance(raw_type, str) else f"http_{res.status_code}")
        message = redact(
            raw_msg if isinstance(raw_msg, str) else f"Request failed with HTTP {res.status_code}."
        )
        retry_after = _parse_int_header(res.headers, "retry-after")
        raise CevvoError(
            message,
            status=res.status_code,
            code=code,
            retry_after=retry_after,
            rate_limit=rate_limit,
        )

    if parsed is None:
        raise CevvoError(
            "Expected a JSON response from the Cevvo API.",
            status=res.status_code,
            code="invalid_response",
            rate_limit=rate_limit,
        )

    return parsed, rate_limit


class _BasePriceClient:
    def __init__(
        self,
        *,
        api_key: str | None = None,
        base_url: str | None = None,
        timeout: float | None = DEFAULT_TIMEOUT_SECONDS,
        cache_ttl: float = DEFAULT_CACHE_TTL_SECONDS,
        redact: Redactor | None = None,
    ) -> None:
        cleaned_key = api_key.strip() if isinstance(api_key, str) and api_key.strip() else None
        self._get_api_key = lambda: cleaned_key
        self.base_url = _normalize_base_url(base_url)
        self._timeout = timeout
        self._cache_ttl = cache_ttl
        base_redact = redact if redact is not None else (lambda text: text)
        key_redact = create_redactor([cleaned_key])
        self._redact: Redactor = lambda text: key_redact(base_redact(text))
        self._cache: dict[str, _CacheEntry] = {}
        self._last_rate_limit: RateLimitInfo | None = None

    @property
    def has_api_key(self) -> bool:
        return self._get_api_key() is not None

    @property
    def last_rate_limit(self) -> RateLimitInfo | None:
        return self._last_rate_limit

    def clear_cache(self) -> None:
        self._cache.clear()

    def _headers(self) -> dict[str, str]:
        headers = {"accept": "application/json"}
        api_key = self._get_api_key()
        if api_key is not None:
            headers["authorization"] = f"Bearer {api_key}"
        return headers

    def _request_kwargs(self, timeout: object) -> dict[str, Any]:
        effective = self._timeout if timeout is _UNSET else timeout
        if effective is None:
            return {"timeout": None}
        return {"timeout": effective}

    def _read_cache(self, route_path: str, now: float) -> tuple[bool, Any]:
        entry = self._cache.get(route_path)
        if entry is not None and entry.expires_at > now:
            return True, entry.data
        return False, None

    def _store_cache(self, route_path: str, data: Any, now: float) -> None:
        if self._cache_ttl > 0:
            self._cache[route_path] = _CacheEntry(data=data, expires_at=now + self._cache_ttl)

    def to_dict(self) -> dict[str, Any]:
        return {"baseUrl": self.base_url, "hasApiKey": self.has_api_key}

    def __repr__(self) -> str:
        return f"{type(self).__name__}(base_url={self.base_url!r}, has_api_key={self.has_api_key!r})"


class PriceClient(_BasePriceClient):
    """Synchronous client for the Cevvo v1 pricing endpoints."""

    def __init__(
        self,
        *,
        api_key: str | None = None,
        base_url: str | None = None,
        http_client: httpx.Client | None = None,
        timeout: float | None = DEFAULT_TIMEOUT_SECONDS,
        cache_ttl: float = DEFAULT_CACHE_TTL_SECONDS,
        redact: Redactor | None = None,
    ) -> None:
        super().__init__(
            api_key=api_key,
            base_url=base_url,
            timeout=timeout,
            cache_ttl=cache_ttl,
            redact=redact,
        )
        self._owns_client = http_client is None
        self._client = (
            http_client
            if http_client is not None
            else httpx.Client(timeout=timeout, trust_env=True)
        )

    def close(self) -> None:
        if self._owns_client:
            self._client.close()

    def raw(self, *, timeout: float | None = cast(Any, _UNSET)) -> PricesResponse:
        """Fetch the full sandbox catalog payload from GET /v1/prices."""
        return cast(PricesResponse, self._get("/prices", timeout))

    def sandboxes(
        self,
        *,
        kind: str | None = None,
        max: float | None = None,
        limit: int | float | None = None,
        timeout: float | None = cast(Any, _UNSET),
    ) -> list[SandboxSummary]:
        """Fetch sandboxes sorted cheapest first by 2 vCPU / 4 GiB rate (unpriced last)."""
        return _filter_sandboxes(self.raw(timeout=timeout), kind=kind, max_usd=max, limit=limit)

    def gpus(self, *, timeout: float | None = cast(Any, _UNSET)) -> list[GpuSummary]:
        """Fetch GPU chip summaries from GET /v1/gpus."""
        res = cast(GpusResponse, self._get("/gpus", timeout))
        return res["chips"]

    def gpu(self, chip: str, *, timeout: float | None = cast(Any, _UNSET)) -> GpuDetailResponse:
        """Fetch per-cloud GPU offers for one chip from GET /v1/gpus/{chip}."""
        return cast(GpuDetailResponse, self._get(f"/gpus/{_encode_segment(chip, 'chip')}", timeout))

    def models(
        self,
        *,
        maker: str | None = None,
        limit: int | float | None = None,
        timeout: float | None = cast(Any, _UNSET),
    ) -> list[ModelSummary]:
        """Fetch model pricing summaries from GET /v1/models."""
        res = cast(ModelsResponse, self._get("/models", timeout))
        return _filter_models(res, maker=maker, limit=limit)

    def model(self, slug: str, *, timeout: float | None = cast(Any, _UNSET)) -> ModelDetailResponse:
        """Fetch model detail pricing from GET /v1/models/{slug}."""
        return cast(
            ModelDetailResponse, self._get(f"/models/{_encode_segment(slug, 'slug')}", timeout)
        )

    def _get(self, route_path: str, timeout: object) -> Any:
        now = time.monotonic()
        hit, cached = self._read_cache(route_path, now)
        if hit:
            return cached
        try:
            res = self._client.get(
                f"{self.base_url}{route_path}",
                headers=self._headers(),
                **self._request_kwargs(timeout),
            )
        except (httpx.HTTPError, OSError) as err:
            raise RuntimeError(
                f"Cevvo API request failed: {sanitize_message(err, self._redact)}"
            ) from None
        try:
            parsed, rate_limit = _parse_api_response(res, self._redact)
        except CevvoError as err:
            if err.rate_limit is not None:
                self._last_rate_limit = err.rate_limit
            raise
        if rate_limit is not None:
            self._last_rate_limit = rate_limit
        self._store_cache(route_path, parsed, now)
        return parsed


class AsyncPriceClient(_BasePriceClient):
    """Asynchronous client for the Cevvo v1 pricing endpoints."""

    def __init__(
        self,
        *,
        api_key: str | None = None,
        base_url: str | None = None,
        http_client: httpx.AsyncClient | None = None,
        timeout: float | None = DEFAULT_TIMEOUT_SECONDS,
        cache_ttl: float = DEFAULT_CACHE_TTL_SECONDS,
        redact: Redactor | None = None,
    ) -> None:
        super().__init__(
            api_key=api_key,
            base_url=base_url,
            timeout=timeout,
            cache_ttl=cache_ttl,
            redact=redact,
        )
        self._owns_client = http_client is None
        self._client = (
            http_client
            if http_client is not None
            else httpx.AsyncClient(timeout=timeout, trust_env=True)
        )

    async def aclose(self) -> None:
        if self._owns_client:
            await self._client.aclose()

    async def raw(self, *, timeout: float | None = cast(Any, _UNSET)) -> PricesResponse:
        """Fetch the full sandbox catalog payload from GET /v1/prices."""
        return cast(PricesResponse, await self._get("/prices", timeout))

    async def sandboxes(
        self,
        *,
        kind: str | None = None,
        max: float | None = None,
        limit: int | float | None = None,
        timeout: float | None = cast(Any, _UNSET),
    ) -> list[SandboxSummary]:
        """Fetch sandboxes sorted cheapest first by 2 vCPU / 4 GiB rate (unpriced last)."""
        res = await self.raw(timeout=timeout)
        return _filter_sandboxes(res, kind=kind, max_usd=max, limit=limit)

    async def gpus(self, *, timeout: float | None = cast(Any, _UNSET)) -> list[GpuSummary]:
        """Fetch GPU chip summaries from GET /v1/gpus."""
        res = cast(GpusResponse, await self._get("/gpus", timeout))
        return res["chips"]

    async def gpu(
        self, chip: str, *, timeout: float | None = cast(Any, _UNSET)
    ) -> GpuDetailResponse:
        """Fetch per-cloud GPU offers for one chip from GET /v1/gpus/{chip}."""
        return cast(
            GpuDetailResponse, await self._get(f"/gpus/{_encode_segment(chip, 'chip')}", timeout)
        )

    async def models(
        self,
        *,
        maker: str | None = None,
        limit: int | float | None = None,
        timeout: float | None = cast(Any, _UNSET),
    ) -> list[ModelSummary]:
        """Fetch model pricing summaries from GET /v1/models."""
        res = cast(ModelsResponse, await self._get("/models", timeout))
        return _filter_models(res, maker=maker, limit=limit)

    async def model(
        self, slug: str, *, timeout: float | None = cast(Any, _UNSET)
    ) -> ModelDetailResponse:
        """Fetch model detail pricing from GET /v1/models/{slug}."""
        return cast(
            ModelDetailResponse,
            await self._get(f"/models/{_encode_segment(slug, 'slug')}", timeout),
        )

    async def _get(self, route_path: str, timeout: object) -> Any:
        now = time.monotonic()
        hit, cached = self._read_cache(route_path, now)
        if hit:
            return cached
        try:
            res = await self._client.get(
                f"{self.base_url}{route_path}",
                headers=self._headers(),
                **self._request_kwargs(timeout),
            )
        except (httpx.HTTPError, OSError) as err:
            raise RuntimeError(
                f"Cevvo API request failed: {sanitize_message(err, self._redact)}"
            ) from None
        try:
            parsed, rate_limit = _parse_api_response(res, self._redact)
        except CevvoError as err:
            if err.rate_limit is not None:
                self._last_rate_limit = err.rate_limit
            raise
        if rate_limit is not None:
            self._last_rate_limit = rate_limit
        self._store_cache(route_path, parsed, now)
        return parsed
