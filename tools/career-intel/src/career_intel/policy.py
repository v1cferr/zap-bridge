"""Outbound request policy: the one place that decides what may be fetched.

Read-only (GET), HTTPS only, exact host allowlist. LinkedIn is refused before the allowlist
is even consulted, so no configuration can turn this tool into a LinkedIn scraper.
"""

from __future__ import annotations

import ipaddress
from urllib.parse import urlsplit

from .errors import PolicyError

# Public, keyless, documented posting APIs.
ATS_API_HOSTS = frozenset(
    {
        "boards-api.greenhouse.io",
        "api.lever.co",
        "api.eu.lever.co",
        "api.ashbyhq.com",
    }
)

# Never fetched, whatever the config says.
DENIED_SUFFIXES = ("linkedin.com", "lnkd.in", "licdn.com")


def is_denied_host(host: str) -> bool:
    host = host.lower().rstrip(".")
    return any(host == s or host.endswith("." + s) for s in DENIED_SUFFIXES)


def _host_allowed(host: str, extra: tuple[str, ...]) -> bool:
    if host in ATS_API_HOSTS:
        return True
    for entry in extra:
        entry = entry.lower().strip()
        if entry.startswith("*."):
            if host.endswith(entry[1:]) and host != entry[2:]:
                return True
        elif host == entry:
            return True
    return False


def check_url(url: str, extra_hosts: tuple[str, ...] = ()) -> str:
    """Return the validated host, or raise PolicyError."""
    try:
        parts = urlsplit(url)
        host = (parts.hostname or "").lower().rstrip(".")
        port = parts.port
    except ValueError as exc:
        raise PolicyError("bad_url", detail={"url": url}) from exc
    if not host:
        raise PolicyError("bad_url", detail={"url": url})
    if is_denied_host(host):
        raise PolicyError("linkedin_refused")
    if parts.scheme != "https":
        raise PolicyError("scheme_refused", detail={"url": url})
    if parts.username or parts.password:
        raise PolicyError("bad_url", detail={"url": url})
    if port not in (None, 443):
        raise PolicyError("port_refused", detail={"url": url})
    try:
        ipaddress.ip_address(host)
    except ValueError:
        pass
    else:
        raise PolicyError("host_not_allowlisted", detail={"host": host})
    if not _host_allowed(host, extra_hosts):
        raise PolicyError("host_not_allowlisted", detail={"host": host})
    return host
