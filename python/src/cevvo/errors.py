"""Public exception types for the Cevvo SDK."""

from __future__ import annotations

from typing import TYPE_CHECKING

if TYPE_CHECKING:
    from .types import RateLimitInfo


class CevvoError(Exception):
    """Typed error raised on non-2xx or invalid responses from the Cevvo API."""

    def __init__(
        self,
        message: str,
        *,
        status: int,
        code: str,
        retry_after: int | None = None,
        rate_limit: RateLimitInfo | None = None,
    ) -> None:
        super().__init__(message)
        self.message = message
        self.status = status
        self.code = code
        self.retry_after = retry_after
        self.rate_limit = rate_limit


class LaunchCancelledError(Exception):
    """Raised when a GPU launch confirmation callback declines to proceed."""

    def __init__(self, message: str = "Launch cancelled.") -> None:
        super().__init__(message)
