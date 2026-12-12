"""Typed failures. Each one maps to a stable error code and process exit status."""

from __future__ import annotations


class CareerIntelError(Exception):
    exit_code = 1
    code = "error"

    def __init__(self, message: str, code: str | None = None) -> None:
        super().__init__(message)
        if code:
            self.code = code


class UsageError(CareerIntelError):
    exit_code = 2
    code = "usage"


class PolicyError(CareerIntelError):
    """The request is refused by design (host allowlist, LinkedIn, disabled source)."""

    exit_code = 3
    code = "policy_refused"


class NotFoundError(CareerIntelError):
    exit_code = 4
    code = "not_found"


class UpstreamError(CareerIntelError):
    """The remote source answered with an error or with something unusable."""

    exit_code = 5
    code = "upstream_error"
