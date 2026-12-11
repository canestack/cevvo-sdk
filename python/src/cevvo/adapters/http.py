"""Shared HTTP and credential helpers for provider adapters."""

from __future__ import annotations

from collections.abc import Mapping
import re
from typing import Any

import httpx

from ..redact import Redactor, sanitize_message

_MAX_ERROR_BODY_LENGTH = 240
_WHITESPACE_RE = re.compile(r"\s+")


def _check_status(res: httpx.Response, provider_label: str, redact: Redactor) -> httpx.Response:
    if not res.is_success:
        try:
            raw_body = res.text
        except Exception:
            raw_body = ""
        compact = redact(_WHITESPACE_RE.sub(" ", raw_body).strip())[:_MAX_ERROR_BODY_LENGTH]
        detail = f": {compact}" if compact else "."
        raise RuntimeError(f"{provider_label} returned HTTP {res.status_code}{detail}")
    return res


def perform_request(
    client: httpx.Client,
    method: str,
    url: str,
    provider_label: str,
    redact: Redactor,
    **kwargs: Any,
) -> httpx.Response:
    """Execute a synchronous provider HTTP request with redacted error reporting."""
    try:
        res = client.request(method, url, **kwargs)
    except (httpx.HTTPError, OSError) as err:
        raise RuntimeError(
            f"{provider_label} request failed: {sanitize_message(err, redact)}"
        ) from None
    return _check_status(res, provider_label, redact)


async def perform_async_request(
    client: httpx.AsyncClient,
    method: str,
    url: str,
    provider_label: str,
    redact: Redactor,
    **kwargs: Any,
) -> httpx.Response:
    """Execute an asynchronous provider HTTP request with redacted error reporting."""
    try:
        res = await client.request(method, url, **kwargs)
    except (httpx.HTTPError, OSError) as err:
        raise RuntimeError(
            f"{provider_label} request failed: {sanitize_message(err, redact)}"
        ) from None
    return _check_status(res, provider_label, redact)


def parse_json_response(res: httpx.Response, provider_label: str, redact: Redactor) -> Any:
    """Decode a JSON response body or raise a redacted RuntimeError."""
    try:
        return res.json()
    except ValueError as err:
        raise RuntimeError(
            f"{provider_label} returned invalid JSON: {sanitize_message(err, redact)}"
        ) from None


def require_credential(
    credentials: Mapping[str, str],
    env_name: str,
    provider_label: str,
) -> str:
    """Return a required trimmed provider credential or raise RuntimeError."""
    value = (credentials.get(env_name) or "").strip()
    if not value:
        raise RuntimeError(f"{provider_label} requires {env_name}.")
    return value
