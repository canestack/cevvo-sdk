"""Multi-provider GPU routers (sync and async)."""

from __future__ import annotations

import asyncio
from collections.abc import Callable, Mapping, Sequence
from dataclasses import dataclass
from datetime import datetime, timezone
import inspect
import math
import re
import sys
from types import TracebackType
from typing import Any, Generic, TypeVar

import httpx

from .config import read_state, record_gpu_state, remove_gpu_state
from .errors import CevvoError, LaunchCancelledError
from .prices import AsyncPriceClient, PriceClient
from .redact import Redactor, sanitize_message
from .types import (
    AdapterContext,
    AdapterGpuInfo,
    AsyncAdapterContext,
    AsyncConfirmFn,
    AsyncGpuAdapter,
    AsyncGpuAdapterHandle,
    ConfirmFn,
    GpuAdapter,
    GpuAdapterHandle,
    GpuAdapterLaunchRequest,
    GpuAvailabilityRequest,
    GpuAvailabilityResult,
    GpuDetailResponse,
    GpuInfo,
    GpuLaunchPlan,
    GpuOffer,
    GpuPricingMode,
    GpuRouteCandidate,
    GpuRouteDecision,
    GpuRouteRequest,
    GpuSshInfo,
    NoticeFn,
    ProviderKeyValues,
    ProviderStatus,
    RoutingPolicy,
    is_int,
    is_number,
    round_usd,
)

_PRIVATE_KEY_RE = re.compile(r"-----BEGIN [A-Z0-9 ]*PRIVATE KEY-----")
_SEGMENT_SPLIT_RE = re.compile(r"(?:[,;/|]|\band\b|\bor\b)", re.IGNORECASE)
_RANGE_RE = re.compile(r"^(\d+)\s*x?\s*[-–]\s*(\d+)\s*x?$", re.IGNORECASE)
_EXPLICIT_X_RE = re.compile(r"\b(\d+)\s*x\b", re.IGNORECASE)
_PLAIN_COUNT_RE = re.compile(r"^(\d+)\s*(?:gpus?|cards?|chips?)?$", re.IGNORECASE)
_MISSING_CEVVO_KEY_NOTICE = (
    "CEVVO_API_KEY is not set; querying configured GPU provider APIs directly for live pricing."
)
_AdapterT = TypeVar("_AdapterT")


def _utc_now_iso() -> str:
    return datetime.now(tz=timezone.utc).isoformat(timespec="milliseconds").replace("+00:00", "Z")


def parse_gpu_id(gpu_id: str) -> tuple[str, str]:
    """Split a '<provider>:<provider_id>' GPU identifier into (provider, provider_id)."""
    trimmed = gpu_id.strip()
    sep = trimmed.find(":")
    if sep <= 0 or sep == len(trimmed) - 1:
        raise ValueError(f'Invalid GPU id "{gpu_id}". Expected format "<provider>:<id>".')
    return trimmed[:sep].lower(), trimmed[sep + 1 :]


def parse_sold_as_counts(sold_as: Any) -> list[int] | None:
    """Parse an offer's sold_as field into sorted allowed GPU counts, or None if unrestricted."""
    if sold_as is None:
        return None
    counts: set[int] = set()

    def _collect(value: Any) -> None:
        if is_int(value):
            if value > 0:
                counts.add(value)
            return
        if isinstance(value, (list, tuple)):
            for item in value:
                _collect(item)
            return
        if not isinstance(value, str):
            return
        trimmed = value.strip()
        if not trimmed:
            return
        for raw_segment in _SEGMENT_SPLIT_RE.split(trimmed):
            segment = raw_segment.strip()
            if not segment:
                continue
            range_match = _RANGE_RE.match(segment)
            if range_match:
                low = int(range_match.group(1))
                high = int(range_match.group(2))
                if 1 <= low <= high <= 1024:
                    counts.update(range(low, high + 1))
                    continue
            explicit_x = _EXPLICIT_X_RE.findall(segment)
            if explicit_x:
                for token in explicit_x:
                    n = int(token)
                    if n > 0:
                        counts.add(n)
                continue
            plain = _PLAIN_COUNT_RE.match(segment)
            if plain:
                n = int(plain.group(1))
                if n > 0:
                    counts.add(n)

    _collect(sold_as)
    return sorted(counts) if counts else None


def assert_public_ssh_key(ssh_public_key: str | None) -> None:
    """Raise ValueError when handed PEM/OpenSSH private key material."""
    if ssh_public_key and _PRIVATE_KEY_RE.search(ssh_public_key):
        raise ValueError("Expected an SSH public key, not a private key.")


def _offer_matches_adapter(offer: Mapping[str, Any], adapter: Any) -> bool:
    aliases = {s.strip().lower() for s in (adapter.id, *adapter.cloud_aliases)}
    for key in ("slug", "cloud_slug", "cloud", "provider"):
        field_val = offer.get(key)
        if isinstance(field_val, str) and field_val.strip().lower() in aliases:
            return True
    return False


def _offer_unit_price(offer: Mapping[str, Any], pricing: GpuPricingMode) -> float | None:
    raw = offer.get("spot_usd") if pricing == "spot" else offer.get("on_demand_usd")
    return float(raw) if is_number(raw) and raw >= 0 else None


def _summarize_candidates(candidates: Sequence[GpuRouteCandidate]) -> str:
    return "; ".join(f"{c.provider} ({c.reason or c.status})" for c in candidates)


@dataclass(frozen=True)
class _GpuMeta:
    chip: str | None
    count: int | None
    pricing: GpuPricingMode | None
    region: str | None
    image: str | None
    usd_per_hour: float | None
    usd_per_gpu_hour: float | None


class GpuMachine:
    """Running synchronous GPU handle; stops automatically on context manager exit."""

    def __init__(
        self,
        *,
        provider: str,
        handle: GpuAdapterHandle,
        meta: _GpuMeta,
        route: GpuRouteDecision | None,
        state_path: str | None,
    ) -> None:
        self.id = f"{provider}:{handle.provider_id}"
        self.provider = provider
        self.provider_id = handle.provider_id
        self.chip = meta.chip
        self.count = meta.count
        self.pricing = meta.pricing
        self.status = handle.status
        self.region = meta.region
        self.image = meta.image
        self.usd_per_hour = meta.usd_per_hour
        self.usd_per_gpu_hour = meta.usd_per_gpu_hour
        self.ssh: GpuSshInfo | None = handle.ssh
        self.route = route
        self._handle = handle
        self._state_path = state_path

    def stop(self) -> None:
        self._handle.stop()
        if self._state_path:
            remove_gpu_state(self._state_path, self.id)

    def __enter__(self) -> GpuMachine:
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
            "chip": self.chip,
            "count": self.count,
            "pricing": self.pricing,
            "status": self.status,
            "region": self.region,
            "image": self.image,
            "usdPerHour": self.usd_per_hour,
            "usdPerGpuHour": self.usd_per_gpu_hour,
            "ssh": self.ssh.to_dict() if self.ssh is not None else None,
            "route": self.route.to_dict() if self.route is not None else None,
        }

    def __repr__(self) -> str:
        return (
            f"GpuMachine(id={self.id!r}, provider={self.provider!r}, "
            f"status={self.status!r}, usd_per_hour={self.usd_per_hour!r})"
        )


class AsyncGpuMachine:
    """Running asynchronous GPU handle; stops automatically on async context manager exit."""

    def __init__(
        self,
        *,
        provider: str,
        handle: AsyncGpuAdapterHandle,
        meta: _GpuMeta,
        route: GpuRouteDecision | None,
        state_path: str | None,
    ) -> None:
        self.id = f"{provider}:{handle.provider_id}"
        self.provider = provider
        self.provider_id = handle.provider_id
        self.chip = meta.chip
        self.count = meta.count
        self.pricing = meta.pricing
        self.status = handle.status
        self.region = meta.region
        self.image = meta.image
        self.usd_per_hour = meta.usd_per_hour
        self.usd_per_gpu_hour = meta.usd_per_gpu_hour
        self.ssh: GpuSshInfo | None = handle.ssh
        self.route = route
        self._handle = handle
        self._state_path = state_path

    async def stop(self) -> None:
        await self._handle.stop()
        if self._state_path:
            remove_gpu_state(self._state_path, self.id)

    async def __aenter__(self) -> AsyncGpuMachine:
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
            "chip": self.chip,
            "count": self.count,
            "pricing": self.pricing,
            "status": self.status,
            "region": self.region,
            "image": self.image,
            "usdPerHour": self.usd_per_hour,
            "usdPerGpuHour": self.usd_per_gpu_hour,
            "ssh": self.ssh.to_dict() if self.ssh is not None else None,
            "route": self.route.to_dict() if self.route is not None else None,
        }

    def __repr__(self) -> str:
        return (
            f"AsyncGpuMachine(id={self.id!r}, provider={self.provider!r}, "
            f"status={self.status!r}, usd_per_hour={self.usd_per_hour!r})"
        )


@dataclass
class _PreEligible(Generic[_AdapterT]):
    adapter: _AdapterT
    candidate: GpuRouteCandidate
    index: int


@dataclass
class _ReadyEntry(Generic[_AdapterT]):
    adapter: _AdapterT
    candidate: GpuRouteCandidate
    index: int
    checked: bool
    offer: GpuOffer | None = None
    target: Any = None


class _BaseGpuRouter(Generic[_AdapterT]):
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
                f'Unknown GPU provider "{provider}". Supported providers: {supported}.'
            )
        if not self._is_configured(provider):
            raise RuntimeError(
                f'Provider "{provider}" has no credentials configured. Run "cevvo keys set {provider}".'
            )
        return adapter

    def _validate_and_pre_filter(
        self,
        *,
        chip: str,
        count: int,
        pricing: GpuPricingMode,
        ssh_public_key: str | None,
        provider: str | None,
        region: str | None,
        image: str | None,
        name: str | None,
        has_cevvo_key: bool,
    ) -> tuple[
        str,
        str | None,
        str | None,
        str | None,
        str | None,
        str | None,
        list[GpuRouteCandidate],
        list[_PreEligible[_AdapterT]],
    ]:
        clean_chip = chip.strip() if isinstance(chip, str) else ""
        if not clean_chip:
            raise ValueError("chip must be a non-empty string.")
        if not is_int(count) or count <= 0:
            raise ValueError("count must be a positive integer.")
        if pricing not in ("on-demand", "spot"):
            raise ValueError('pricing must be "on-demand" or "spot".')
        clean_key = ssh_public_key.strip() if ssh_public_key and ssh_public_key.strip() else None
        assert_public_ssh_key(clean_key)
        req_provider = provider.strip().lower() if provider and provider.strip() else None
        clean_region = region.strip() if region and region.strip() else None
        clean_image = image.strip() if image and image.strip() else None
        clean_name = name.strip() if name and name.strip() else None

        if req_provider and req_provider not in self._adapter_map:
            supported = ", ".join(getattr(a, "id") for a in self._adapters)
            raise RuntimeError(
                f'Unknown GPU provider "{provider}". Supported providers: {supported}.'
            )

        candidates: list[GpuRouteCandidate] = []
        pre_eligible: list[_PreEligible[_AdapterT]] = []
        for index, adapter in enumerate(self._adapters):
            adapter_id: str = getattr(adapter, "id")
            candidate = GpuRouteCandidate(
                provider=adapter_id,
                chip=clean_chip,
                count=count,
                pricing=pricing,
                usd_per_gpu_hour=None,
                usd_per_hour=None,
                price_source="none",
                status="candidate",
            )
            candidates.append(candidate)
            if req_provider and adapter_id != req_provider:
                candidate.status = "skipped"
                candidate.reason = f'excluded by provider "{req_provider}"'
                continue
            if not req_provider and self.only is not None and adapter_id not in self.only:
                candidate.status = "skipped"
                candidate.reason = "excluded by only filter"
                continue
            if not self._is_configured(adapter_id):
                candidate.status = "skipped"
                candidate.reason = "no credentials configured"
                continue
            pre_eligible.append(_PreEligible(adapter=adapter, candidate=candidate, index=index))

        if not pre_eligible:
            configured_count = sum(1 for a in self._adapters if self._is_configured(getattr(a, "id")))
            if configured_count == 0 and not req_provider:
                if not has_cevvo_key:
                    raise RuntimeError(
                        'No CEVVO_API_KEY or GPU provider keys are configured; set RUNPOD_API_KEY, LAMBDA_API_KEY, or VAST_API_KEY (and optionally CEVVO_API_KEY) or run "cevvo keys set <provider>".'
                    )
                raise RuntimeError(
                    'No configured GPU providers; set RUNPOD_API_KEY, LAMBDA_API_KEY, or VAST_API_KEY or run "cevvo keys set <provider>".'
                )
            raise RuntimeError(
                f"No suitable GPU provider available: {_summarize_candidates(candidates)}."
            )

        return (
            clean_chip,
            clean_key,
            req_provider,
            clean_region,
            clean_image,
            clean_name,
            candidates,
            pre_eligible,
        )

    def _apply_direct_availability(
        self,
        item: _PreEligible[_AdapterT],
        avail: GpuAvailabilityResult,
        count: int,
        ready: list[_ReadyEntry[_AdapterT]],
    ) -> None:
        candidate = item.candidate
        if not avail.available:
            candidate.status = "skipped"
            candidate.reason = sanitize_message(avail.reason or "no live capacity", self._redact)
            return
        if not is_number(avail.usd_per_hour):
            candidate.status = "skipped"
            candidate.reason = "CEVVO_API_KEY is not set and provider API did not return a price"
            return
        candidate.usd_per_hour = round_usd(float(avail.usd_per_hour))
        candidate.usd_per_gpu_hour = (
            round_usd(float(avail.usd_per_gpu_hour))
            if is_number(avail.usd_per_gpu_hour)
            else round_usd(candidate.usd_per_hour / count)
        )
        candidate.price_source = "provider"
        if avail.region:
            candidate.region = avail.region
        ready.append(
            _ReadyEntry(
                adapter=item.adapter,
                candidate=candidate,
                index=item.index,
                checked=True,
                target=avail.target,
            )
        )

    def _apply_cevvo_offers(
        self,
        detail: GpuDetailResponse | None,
        pre_eligible: Sequence[_PreEligible[_AdapterT]],
        candidates: Sequence[GpuRouteCandidate],
        *,
        chip: str,
        count: int,
        pricing: GpuPricingMode,
        requested_provider: str | None,
    ) -> list[_ReadyEntry[_AdapterT]]:
        raw_offers = detail.get("offers") if isinstance(detail, dict) else None
        offers = [o for o in raw_offers if isinstance(o, dict)] if isinstance(raw_offers, list) else []
        ready: list[_ReadyEntry[_AdapterT]] = []

        for item in pre_eligible:
            adapter = item.adapter
            candidate = item.candidate
            adapter_id: str = getattr(adapter, "id")
            provider_offers = [o for o in offers if _offer_matches_adapter(o, adapter)]
            if not provider_offers:
                if requested_provider == adapter_id:
                    ready.append(
                        _ReadyEntry(adapter=adapter, candidate=candidate, index=item.index, checked=False)
                    )
                else:
                    candidate.status = "skipped"
                    candidate.reason = f'no offer for "{chip}" in /v1/gpus/{chip}'
                continue

            priced_offers: list[tuple[GpuOffer, float, list[int] | None]] = []
            for offer in provider_offers:
                unit_price = _offer_unit_price(offer, pricing)
                if unit_price is not None:
                    priced_offers.append((offer, unit_price, parse_sold_as_counts(offer.get("sold_as"))))  # type: ignore[arg-type]

            if not priced_offers:
                candidate.status = "skipped"
                candidate.reason = f"no {pricing} offer listed in /v1/gpus/{chip}"
                continue

            count_offers = [
                entry for entry in priced_offers if entry[2] is None or count in entry[2]
            ]
            if not count_offers:
                allowed = sorted({c for _, _, sold in priced_offers if sold for c in sold})
                candidate.sold_as = allowed
                candidate.status = "skipped"
                formatted = ", ".join(f"{c}x" for c in allowed)
                candidate.reason = f"sold as {formatted} only (requested {count}x)"
                continue

            in_stock = [
                entry
                for entry in count_offers
                if entry[0].get("in_stock") is not False and entry[0].get("available") is not False
            ]
            if not in_stock:
                candidate.status = "skipped"
                candidate.reason = f"listed out of stock in /v1/gpus/{chip}"
                continue

            in_stock.sort(key=lambda entry: entry[1])
            best_offer, best_unit, best_sold_as = in_stock[0]
            candidate.usd_per_gpu_hour = round_usd(best_unit)
            candidate.usd_per_hour = round_usd(best_unit * count)
            candidate.price_source = "cevvo"
            if best_sold_as is not None:
                candidate.sold_as = best_sold_as
            ready.append(
                _ReadyEntry(
                    adapter=adapter,
                    candidate=candidate,
                    index=item.index,
                    offer=best_offer,
                    checked=False,
                )
            )

        if not ready:
            raise RuntimeError(
                f"No suitable GPU provider available for {count}x {chip} ({pricing}): {_summarize_candidates(candidates)}."
            )
        return ready

    def _sort_ready(self, ready: list[_ReadyEntry[_AdapterT]]) -> None:
        def _prefer_rank(provider_id: str) -> int:
            try:
                return self.prefer.index(provider_id)
            except ValueError:
                return sys.maxsize

        def _price_rank(usd: float | None) -> float:
            return math.inf if usd is None else usd

        if self.policy == "prefer":
            ready.sort(
                key=lambda e: (
                    _prefer_rank(getattr(e.adapter, "id")),
                    _price_rank(e.candidate.usd_per_hour),
                    e.index,
                )
            )
        else:
            ready.sort(
                key=lambda e: (
                    _price_rank(e.candidate.usd_per_hour),
                    _prefer_rank(getattr(e.adapter, "id")),
                    e.index,
                )
            )

    def _apply_lazy_availability(
        self,
        entry: _ReadyEntry[_AdapterT],
        avail: GpuAvailabilityResult,
        count: int,
    ) -> bool:
        candidate = entry.candidate
        if not avail.available:
            candidate.status = "skipped"
            candidate.reason = sanitize_message(avail.reason or "no live capacity", self._redact)
            return False
        if is_number(avail.usd_per_hour):
            candidate.usd_per_hour = round_usd(float(avail.usd_per_hour))
            candidate.usd_per_gpu_hour = (
                round_usd(float(avail.usd_per_gpu_hour))
                if is_number(avail.usd_per_gpu_hour)
                else round_usd(candidate.usd_per_hour / count)
            )
            candidate.price_source = "provider"
        if avail.region:
            candidate.region = avail.region
        entry.target = avail.target
        return True

    def _finalize_launch(
        self,
        *,
        adapter_id: str,
        candidate: GpuRouteCandidate,
        candidates: list[GpuRouteCandidate],
        handle: GpuAdapterHandle | AsyncGpuAdapterHandle,
        chip: str,
        count: int,
        pricing: GpuPricingMode,
        requested_provider: str | None,
        requested_region: str | None,
        requested_image: str | None,
        use_direct_pricing: bool,
        notice: str | None,
    ) -> tuple[_GpuMeta, GpuRouteDecision]:
        final_count = handle.count if handle.count is not None else count
        final_usd = (
            round_usd(float(handle.usd_per_hour))
            if is_number(handle.usd_per_hour)
            else candidate.usd_per_hour
        )
        final_usd_per_gpu = (
            round_usd(final_usd / final_count)
            if final_usd is not None and final_count > 0
            else candidate.usd_per_gpu_hour
        )
        final_region = handle.region if handle.region is not None else candidate.region
        final_image = handle.image if handle.image is not None else requested_image
        final_chip = handle.chip if handle.chip is not None else chip
        final_pricing = handle.pricing if handle.pricing is not None else pricing

        candidate.usd_per_hour = final_usd
        candidate.usd_per_gpu_hour = final_usd_per_gpu
        if final_region:
            candidate.region = final_region
        candidate.status = "selected"

        route = GpuRouteDecision(
            policy=self.policy,
            price_source="provider" if use_direct_pricing else "cevvo",
            notice=notice,
            requested=GpuRouteRequest(
                chip=chip,
                count=count,
                pricing=pricing,
                provider=requested_provider,
                region=requested_region,
            ),
            chosen=adapter_id,
            usd_per_hour=final_usd,
            usd_per_gpu_hour=final_usd_per_gpu,
            candidates=candidates,
        )
        if self._state_path:
            state_entry: dict[str, Any] = {
                "id": f"{adapter_id}:{handle.provider_id}",
                "provider": adapter_id,
                "providerId": handle.provider_id,
                "chip": final_chip,
                "count": final_count,
                "pricing": final_pricing,
                "usdPerHour": final_usd,
                "usdPerGpuHour": final_usd_per_gpu,
                "createdAt": handle.created_at or _utc_now_iso(),
            }
            if final_region:
                state_entry["region"] = final_region
            if final_image:
                state_entry["image"] = final_image
            record_gpu_state(self._state_path, state_entry)

        meta = _GpuMeta(
            chip=final_chip,
            count=final_count,
            pricing=final_pricing,
            region=final_region,
            image=final_image,
            usd_per_hour=final_usd,
            usd_per_gpu_hour=final_usd_per_gpu,
        )
        return meta, route

    def _raise_exhausted(
        self,
        failures: Sequence[str],
        candidates: Sequence[GpuRouteCandidate],
        chip: str,
        count: int,
        pricing: GpuPricingMode,
    ) -> None:
        if failures:
            raise RuntimeError(self._redact(f"All GPU providers failed ({'; '.join(failures)})."))
        raise RuntimeError(
            self._redact(
                f"No GPU provider currently has capacity for {count}x {chip} ({pricing}): {_summarize_candidates(candidates)}."
            )
        )

    def _stored_by_id(self) -> dict[str, dict[str, Any]]:
        if not self._state_path:
            return {}
        return {entry["id"]: entry for entry in read_state(self._state_path)["gpus"]}

    def _meta_for_get(
        self, handle: GpuAdapterHandle | AsyncGpuAdapterHandle, stored: Mapping[str, Any] | None
    ) -> _GpuMeta:
        count = handle.count if handle.count is not None else (stored.get("count") if stored else None)
        usd_per_hour = (
            handle.usd_per_hour
            if handle.usd_per_hour is not None
            else (stored.get("usdPerHour") if stored else None)
        )
        usd_per_gpu_hour = (
            round_usd(float(usd_per_hour) / count)
            if is_number(usd_per_hour) and is_number(count) and count > 0
            else (stored.get("usdPerGpuHour") if stored else None)
        )
        return _GpuMeta(
            chip=handle.chip if handle.chip is not None else (stored.get("chip") if stored else None),
            count=count,
            pricing=(
                handle.pricing if handle.pricing is not None else (stored.get("pricing") if stored else None)
            ),
            region=(
                handle.region if handle.region is not None else (stored.get("region") if stored else None)
            ),
            image=handle.image if handle.image is not None else (stored.get("image") if stored else None),
            usd_per_hour=usd_per_hour,
            usd_per_gpu_hour=usd_per_gpu_hour,
        )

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
        items: Sequence[AdapterGpuInfo],
        stored_by_id: Mapping[str, Mapping[str, Any]],
    ) -> list[GpuInfo]:
        merged: list[GpuInfo] = []
        for item in items:
            full_id = f"{adapter_id}:{item.provider_id}"
            stored = stored_by_id.get(full_id)
            count = item.count if item.count is not None else (stored.get("count") if stored else None)
            has_usd = item.usd_per_hour is not None or (stored is not None and "usdPerHour" in stored)
            usd_per_hour = (
                item.usd_per_hour
                if item.usd_per_hour is not None
                else (stored.get("usdPerHour") if stored else None)
            )
            if item.usd_per_gpu_hour is not None:
                usd_per_gpu_hour: float | None = item.usd_per_gpu_hour
                has_usd_per_gpu = True
            elif is_number(usd_per_hour) and is_number(count) and count > 0:
                usd_per_gpu_hour = round_usd(float(usd_per_hour) / count)
                has_usd_per_gpu = True
            elif stored is not None and "usdPerGpuHour" in stored:
                usd_per_gpu_hour = stored.get("usdPerGpuHour")
                has_usd_per_gpu = True
            else:
                usd_per_gpu_hour = None
                has_usd_per_gpu = False
            merged.append(
                GpuInfo(
                    id=full_id,
                    provider=adapter_id,
                    provider_id=item.provider_id,
                    status=item.status,
                    chip=item.chip if item.chip is not None else (stored.get("chip") if stored else None),
                    count=count,
                    pricing=(
                        item.pricing
                        if item.pricing is not None
                        else (stored.get("pricing") if stored else None)
                    ),
                    region=(
                        item.region
                        if item.region is not None
                        else (stored.get("region") if stored else None)
                    ),
                    image=item.image if item.image is not None else (stored.get("image") if stored else None),
                    usd_per_hour=usd_per_hour,
                    usd_per_gpu_hour=usd_per_gpu_hour,
                    ssh=item.ssh,
                    created_at=(
                        item.created_at
                        if item.created_at is not None
                        else (stored.get("createdAt") if stored else None)
                    ),
                    _has_usd_per_hour=has_usd,
                    _has_usd_per_gpu_hour=has_usd_per_gpu,
                    _has_ssh=item.has_ssh or item.ssh is not None,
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


class GpuRouter(_BaseGpuRouter[GpuAdapter]):
    """Synchronous router selecting the cheapest available GPU provider with fallback."""

    def __init__(
        self,
        *,
        adapters: Sequence[GpuAdapter],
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

    def launch(
        self,
        *,
        chip: str,
        count: int = 1,
        pricing: GpuPricingMode = "on-demand",
        ssh_public_key: str | None = None,
        image: str | None = None,
        provider: str | None = None,
        region: str | None = None,
        name: str | None = None,
        confirm: ConfirmFn | None = None,
        on_notice: NoticeFn | None = None,
    ) -> GpuMachine:
        """Choose the cheapest matching GPU provider with live capacity and launch a machine."""
        (
            clean_chip,
            clean_key,
            req_provider,
            clean_region,
            clean_image,
            clean_name,
            candidates,
            pre_eligible,
        ) = self._validate_and_pre_filter(
            chip=chip,
            count=count,
            pricing=pricing,
            ssh_public_key=ssh_public_key,
            provider=provider,
            region=region,
            image=image,
            name=name,
            has_cevvo_key=self._prices.has_api_key,
        )

        detail: GpuDetailResponse | None = None
        use_direct = not self._prices.has_api_key
        if not use_direct:
            try:
                detail = self._prices.gpu(clean_chip)
            except CevvoError as err:
                if err.status == 401 and err.code == "missing_api_key":
                    use_direct = True
                else:
                    raise

        ready: list[_ReadyEntry[GpuAdapter]] = []
        failures: list[str] = []
        notice: str | None = None

        if use_direct:
            notice = _MISSING_CEVVO_KEY_NOTICE
            if on_notice is not None:
                on_notice(notice)
            for item in pre_eligible:
                check_fn = getattr(item.adapter, "check_availability", None)
                if not callable(check_fn):
                    item.candidate.status = "skipped"
                    item.candidate.reason = (
                        "CEVVO_API_KEY is not set and provider API does not expose pricing"
                    )
                    continue
                try:
                    avail = check_fn(
                        GpuAvailabilityRequest(
                            chip=clean_chip, count=count, pricing=pricing, region=clean_region
                        ),
                        self._adapter_context(item.adapter.id),
                    )
                    self._apply_direct_availability(item, avail, count, ready)
                except Exception as err:
                    reason = sanitize_message(err, self._redact)
                    item.candidate.status = "failed"
                    item.candidate.reason = reason
                    failures.append(f"{item.adapter.id}: {reason}")
            if not ready:
                raise RuntimeError(
                    self._redact(
                        f"CEVVO_API_KEY is not set and no configured GPU provider returned available pricing for {count}x {clean_chip} ({pricing}): {_summarize_candidates(candidates)}."
                    )
                )
        else:
            ready = self._apply_cevvo_offers(
                detail,
                pre_eligible,
                candidates,
                chip=clean_chip,
                count=count,
                pricing=pricing,
                requested_provider=req_provider,
            )

        self._sort_ready(ready)
        attempt = 0

        for entry in ready:
            adapter = entry.adapter
            candidate = entry.candidate
            ctx = self._adapter_context(adapter.id)
            check_fn = getattr(adapter, "check_availability", None)
            if not entry.checked and callable(check_fn):
                try:
                    avail = check_fn(
                        GpuAvailabilityRequest(
                            chip=clean_chip,
                            count=count,
                            pricing=pricing,
                            region=clean_region,
                            offer=entry.offer,
                        ),
                        ctx,
                    )
                except Exception as err:
                    reason = sanitize_message(err, self._redact)
                    candidate.status = "failed"
                    candidate.reason = reason
                    failures.append(f"{adapter.id}: {reason}")
                    continue
                if not self._apply_lazy_availability(entry, avail, count):
                    continue

            if confirm is not None:
                attempt += 1
                approved = confirm(
                    GpuLaunchPlan(
                        provider=adapter.id,
                        chip=clean_chip,
                        count=count,
                        pricing=pricing,
                        usd_per_hour=candidate.usd_per_hour,
                        usd_per_gpu_hour=candidate.usd_per_gpu_hour,
                        price_source=candidate.price_source,
                        region=candidate.region,
                        attempt=attempt,
                    )
                )
                if not approved:
                    raise LaunchCancelledError()

            try:
                handle = adapter.launch(
                    GpuAdapterLaunchRequest(
                        chip=clean_chip,
                        count=count,
                        pricing=pricing,
                        ssh_public_key=clean_key,
                        image=clean_image,
                        region=clean_region,
                        name=clean_name,
                        target=entry.target,
                    ),
                    ctx,
                )
                meta, route = self._finalize_launch(
                    adapter_id=adapter.id,
                    candidate=candidate,
                    candidates=candidates,
                    handle=handle,
                    chip=clean_chip,
                    count=count,
                    pricing=pricing,
                    requested_provider=req_provider,
                    requested_region=clean_region,
                    requested_image=clean_image,
                    use_direct_pricing=use_direct,
                    notice=notice,
                )
                return GpuMachine(
                    provider=adapter.id,
                    handle=handle,
                    meta=meta,
                    route=route,
                    state_path=self._state_path,
                )
            except Exception as err:
                reason = sanitize_message(err, self._redact)
                candidate.status = "failed"
                candidate.reason = reason
                failures.append(f"{adapter.id}: {reason}")

        self._raise_exhausted(failures, candidates, clean_chip, count, pricing)
        raise AssertionError("unreachable")

    def get(self, gpu_id: str) -> GpuMachine:
        """Fetch live state and SSH details for '<provider>:<provider_id>'."""
        provider, provider_id = parse_gpu_id(gpu_id)
        adapter = self._require_configured_adapter(provider)
        handle = adapter.get(provider_id, self._adapter_context(provider))
        stored = self._stored_by_id().get(f"{provider}:{provider_id}")
        return GpuMachine(
            provider=provider,
            handle=handle,
            meta=self._meta_for_get(handle, stored),
            route=None,
            state_path=self._state_path,
        )

    def list(self) -> list[GpuInfo]:
        """List GPU machines across all configured providers."""
        active = self._active_adapters()
        if not active:
            return []
        stored_by_id = self._stored_by_id()
        results: list[GpuInfo] = []
        for adapter in active:
            items = adapter.list(self._adapter_context(adapter.id))
            results.extend(self._merge_list_items(adapter.id, items, stored_by_id))
        return results

    def stop(self, gpu_id: str) -> None:
        """Terminate/destroy a GPU machine by its '<provider>:<provider_id>' id."""
        provider, provider_id = parse_gpu_id(gpu_id)
        adapter = self._require_configured_adapter(provider)
        adapter.stop(provider_id, self._adapter_context(provider))
        if self._state_path:
            remove_gpu_state(self._state_path, f"{provider}:{provider_id}")


class AsyncGpuRouter(_BaseGpuRouter[AsyncGpuAdapter]):
    """Asynchronous router selecting the cheapest available GPU provider with fallback."""

    def __init__(
        self,
        *,
        adapters: Sequence[AsyncGpuAdapter],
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

    async def launch(
        self,
        *,
        chip: str,
        count: int = 1,
        pricing: GpuPricingMode = "on-demand",
        ssh_public_key: str | None = None,
        image: str | None = None,
        provider: str | None = None,
        region: str | None = None,
        name: str | None = None,
        confirm: AsyncConfirmFn | None = None,
        on_notice: NoticeFn | None = None,
    ) -> AsyncGpuMachine:
        """Choose the cheapest matching GPU provider with live capacity and launch asynchronously."""
        (
            clean_chip,
            clean_key,
            req_provider,
            clean_region,
            clean_image,
            clean_name,
            candidates,
            pre_eligible,
        ) = self._validate_and_pre_filter(
            chip=chip,
            count=count,
            pricing=pricing,
            ssh_public_key=ssh_public_key,
            provider=provider,
            region=region,
            image=image,
            name=name,
            has_cevvo_key=self._prices.has_api_key,
        )

        detail: GpuDetailResponse | None = None
        use_direct = not self._prices.has_api_key
        if not use_direct:
            try:
                detail = await self._prices.gpu(clean_chip)
            except CevvoError as err:
                if err.status == 401 and err.code == "missing_api_key":
                    use_direct = True
                else:
                    raise

        ready: list[_ReadyEntry[AsyncGpuAdapter]] = []
        failures: list[str] = []
        notice: str | None = None

        if use_direct:
            notice = _MISSING_CEVVO_KEY_NOTICE
            if on_notice is not None:
                on_notice(notice)

            async def _probe(item: _PreEligible[AsyncGpuAdapter]) -> None:
                check_fn = getattr(item.adapter, "check_availability", None)
                if not callable(check_fn):
                    item.candidate.status = "skipped"
                    item.candidate.reason = (
                        "CEVVO_API_KEY is not set and provider API does not expose pricing"
                    )
                    return
                try:
                    avail = await check_fn(
                        GpuAvailabilityRequest(
                            chip=clean_chip, count=count, pricing=pricing, region=clean_region
                        ),
                        self._adapter_context(item.adapter.id),
                    )
                    self._apply_direct_availability(item, avail, count, ready)
                except Exception as err:
                    reason = sanitize_message(err, self._redact)
                    item.candidate.status = "failed"
                    item.candidate.reason = reason
                    failures.append(f"{item.adapter.id}: {reason}")

            await asyncio.gather(*(_probe(item) for item in pre_eligible))
            if not ready:
                raise RuntimeError(
                    self._redact(
                        f"CEVVO_API_KEY is not set and no configured GPU provider returned available pricing for {count}x {clean_chip} ({pricing}): {_summarize_candidates(candidates)}."
                    )
                )
        else:
            ready = self._apply_cevvo_offers(
                detail,
                pre_eligible,
                candidates,
                chip=clean_chip,
                count=count,
                pricing=pricing,
                requested_provider=req_provider,
            )

        self._sort_ready(ready)
        attempt = 0

        for entry in ready:
            adapter = entry.adapter
            candidate = entry.candidate
            ctx = self._adapter_context(adapter.id)
            check_fn = getattr(adapter, "check_availability", None)
            if not entry.checked and callable(check_fn):
                try:
                    avail = await check_fn(
                        GpuAvailabilityRequest(
                            chip=clean_chip,
                            count=count,
                            pricing=pricing,
                            region=clean_region,
                            offer=entry.offer,
                        ),
                        ctx,
                    )
                except Exception as err:
                    reason = sanitize_message(err, self._redact)
                    candidate.status = "failed"
                    candidate.reason = reason
                    failures.append(f"{adapter.id}: {reason}")
                    continue
                if not self._apply_lazy_availability(entry, avail, count):
                    continue

            if confirm is not None:
                attempt += 1
                approved_raw = confirm(
                    GpuLaunchPlan(
                        provider=adapter.id,
                        chip=clean_chip,
                        count=count,
                        pricing=pricing,
                        usd_per_hour=candidate.usd_per_hour,
                        usd_per_gpu_hour=candidate.usd_per_gpu_hour,
                        price_source=candidate.price_source,
                        region=candidate.region,
                        attempt=attempt,
                    )
                )
                approved = await approved_raw if inspect.isawaitable(approved_raw) else approved_raw
                if not approved:
                    raise LaunchCancelledError()

            try:
                handle = await adapter.launch(
                    GpuAdapterLaunchRequest(
                        chip=clean_chip,
                        count=count,
                        pricing=pricing,
                        ssh_public_key=clean_key,
                        image=clean_image,
                        region=clean_region,
                        name=clean_name,
                        target=entry.target,
                    ),
                    ctx,
                )
                meta, route = self._finalize_launch(
                    adapter_id=adapter.id,
                    candidate=candidate,
                    candidates=candidates,
                    handle=handle,
                    chip=clean_chip,
                    count=count,
                    pricing=pricing,
                    requested_provider=req_provider,
                    requested_region=clean_region,
                    requested_image=clean_image,
                    use_direct_pricing=use_direct,
                    notice=notice,
                )
                return AsyncGpuMachine(
                    provider=adapter.id,
                    handle=handle,
                    meta=meta,
                    route=route,
                    state_path=self._state_path,
                )
            except Exception as err:
                reason = sanitize_message(err, self._redact)
                candidate.status = "failed"
                candidate.reason = reason
                failures.append(f"{adapter.id}: {reason}")

        self._raise_exhausted(failures, candidates, clean_chip, count, pricing)
        raise AssertionError("unreachable")

    async def get(self, gpu_id: str) -> AsyncGpuMachine:
        """Fetch live state and SSH details for '<provider>:<provider_id>'."""
        provider, provider_id = parse_gpu_id(gpu_id)
        adapter = self._require_configured_adapter(provider)
        handle = await adapter.get(provider_id, self._adapter_context(provider))
        stored = self._stored_by_id().get(f"{provider}:{provider_id}")
        return AsyncGpuMachine(
            provider=provider,
            handle=handle,
            meta=self._meta_for_get(handle, stored),
            route=None,
            state_path=self._state_path,
        )

    async def list(self) -> list[GpuInfo]:
        """List GPU machines concurrently across all configured providers."""
        active = self._active_adapters()
        if not active:
            return []
        stored_by_id = self._stored_by_id()
        pages = await asyncio.gather(
            *(adapter.list(self._adapter_context(adapter.id)) for adapter in active)
        )
        results: list[GpuInfo] = []
        for adapter, items in zip(active, pages):
            results.extend(self._merge_list_items(adapter.id, items, stored_by_id))
        return results

    async def stop(self, gpu_id: str) -> None:
        """Terminate/destroy a GPU machine by its '<provider>:<provider_id>' id."""
        provider, provider_id = parse_gpu_id(gpu_id)
        adapter = self._require_configured_adapter(provider)
        await adapter.stop(provider_id, self._adapter_context(provider))
        if self._state_path:
            remove_gpu_state(self._state_path, f"{provider}:{provider_id}")
