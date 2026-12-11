"""Secret redaction helpers."""

from __future__ import annotations

from collections.abc import Callable, Iterable
from urllib.parse import quote

REDACTED = "[REDACTED]"
Redactor = Callable[[str], str]
_URI_COMPONENT_SAFE = "-_.!~*'()"


def _normalize_secrets(secrets: Iterable[str | None]) -> list[str]:
    unique: set[str] = set()
    for raw in secrets:
        if not isinstance(raw, str):
            continue
        value = raw.strip()
        if not value:
            continue
        unique.add(value)
        encoded = quote(value, safe=_URI_COMPONENT_SAFE)
        if encoded != value:
            unique.add(encoded)
    return sorted(unique, key=len, reverse=True)


def _apply(text: str, ordered_secrets: list[str]) -> str:
    if not ordered_secrets or not text:
        return text
    result = text
    for secret in ordered_secrets:
        if secret in result:
            result = result.replace(secret, REDACTED)
    return result


def redact_secrets(text: str, secrets: Iterable[str | None]) -> str:
    """Replace every supplied secret value (raw or URL-encoded) with [REDACTED]."""
    return _apply(text, _normalize_secrets(secrets))


def create_redactor(secrets: Iterable[str | None]) -> Redactor:
    """Build a reusable redaction function for the given secrets."""
    ordered = _normalize_secrets(secrets)
    if not ordered:
        return lambda text: text

    def _redact(text: str) -> str:
        return _apply(text, ordered)

    return _redact


def extend_redactor(base: Redactor, extra_secrets: Iterable[str | None]) -> Redactor:
    """Layer additional secret strings onto an existing redactor."""
    extra = create_redactor(extra_secrets)

    def _redact(text: str) -> str:
        return extra(base(text))

    return _redact


def sanitize_message(err: object, redact: Redactor) -> str:
    """Return a redacted message string for an exception or arbitrary value."""
    if isinstance(err, BaseException):
        message = str(err) or type(err).__name__
        return redact(message)
    return redact(str(err))
