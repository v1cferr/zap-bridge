"""Outbound request policy: the one place that decides what may be fetched.

Read-only (GET), HTTPS only, exact host allowlist. LinkedIn is refused before the allowlist
is even consulted, so no configuration can turn this tool into a LinkedIn scraper.
"""

from __future__ import annotations

import contextlib
import ipaddress
import unicodedata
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


_IDNA_DOTS = str.maketrans({"\u3002": ".", "\uff0e": ".", "\uff61": "."})


def normalize_host(host: str) -> str:
    """The ASCII name a resolver would look up: NFKC, IDNA, lowercase, no trailing dot.

    Fullwidth letters and ideographic dots resolve to their plain forms, so the checks must
    see what the network would see. Raises ValueError for a name IDNA cannot encode.
    """
    host = unicodedata.normalize("NFKC", host or "").translate(_IDNA_DOTS)
    host = host.strip().lower().rstrip(".")
    return host.encode("idna").decode("ascii").lower() if host else ""


def is_denied_host(host: str) -> bool:
    forms = {(host or "").lower().rstrip(".")}
    with contextlib.suppress(ValueError):
        forms.add(normalize_host(host))
    return any(h == s or h.endswith("." + s) for h in forms for s in DENIED_SUFFIXES)


def valid_host_entry(entry: str) -> bool:
    """A config allowlist entry: an exact host, or `*.` plus a name of two labels or more.

    `*.com` would allowlist a whole TLD, so a wildcard needs a registrable-looking base.
    """
    base = entry[2:] if entry.startswith("*.") else entry
    labels = base.split(".")
    if not all(labels) or "*" in base or is_denied_host(base):
        return False
    try:
        if normalize_host(base) != base:
            return False
    except ValueError:
        return False
    return len(labels) >= 2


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
        raw = (parts.hostname or "").lower().rstrip(".")
        port = parts.port
    except ValueError as exc:
        raise PolicyError("bad_url", detail={"url": url}) from exc
    if not raw:
        raise PolicyError("bad_url", detail={"url": url})
    if is_denied_host(raw):
        raise PolicyError("linkedin_refused")
    try:
        host = normalize_host(raw)
    except ValueError as exc:
        raise PolicyError("bad_url", detail={"url": url}) from exc
    if host != raw:
        # Only the plain ASCII spelling is fetched: what was checked is what is requested.
        raise PolicyError("bad_url", detail={"url": url})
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
