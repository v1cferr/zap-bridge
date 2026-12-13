"""Outbound request policy: the one place that decides what may be fetched.

Read-only (GET), HTTPS only, exact host allowlist. LinkedIn is refused before the allowlist
is even consulted, so no allowlist entry can turn this tool into a LinkedIn scraper.

The one exception is spelled out at the bottom of this file: the `linkedin_guest` source
(off by default, see docs/career-intelligence/adr-0001-linkedin-guest.md) may read a single
job posting by its numeric id. It does not go through `check_url`: it has its own closed
set of URL shapes, built from digits this tool extracted, and every other LinkedIn URL
stays refused.
"""

from __future__ import annotations

import contextlib
import ipaddress
import re
import unicodedata
from urllib.parse import parse_qs, urlsplit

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

# Never fetched through `check_url`, whatever the config says.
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


# Suffixes under which anyone can register or publish. A wildcard over one of them is as
# wide as `*.com`. This is not the Public Suffix List (the tool has no dependency for it):
# it is the second-level registry pattern of country domains plus the common hosting
# suffixes. The owner writes this file, so the check guards against a slip, not an attack.
_REGISTRY_LABELS = frozenset(
    [
        "ac",
        "co",
        "com",
        "edu",
        "gob",
        "gov",
        "gv",
        "ind",
        "inf",
        "ltd",
        "me",
        "mil",
        "ne",
        "net",
        "nom",
        "or",
        "org",
        "plc",
        "sch",
    ]
)
_SHARED_SUFFIXES = frozenset(
    [
        "github.io",
        "gitlab.io",
        "pages.dev",
        "workers.dev",
        "vercel.app",
        "netlify.app",
        "herokuapp.com",
        "web.app",
        "firebaseapp.com",
        "appspot.com",
        "cloudfront.net",
        "amazonaws.com",
        "azurewebsites.net",
        "azurestaticapps.net",
        "blogspot.com",
        "wordpress.com",
        "wixsite.com",
        "notion.site",
        "webflow.io",
        "fly.dev",
        "onrender.com",
        "render.com",
        "surge.sh",
        "glitch.me",
        "repl.co",
        "replit.app",
        "ngrok.io",
        "ngrok.app",
        "trycloudflare.com",
        "myshopify.com",
        "squarespace.com",
        "carrd.co",
        "framer.website",
        "bubbleapps.io",
        "readthedocs.io",
        "gitbook.io",
        "substack.com",
        "medium.com",
        "tumblr.com",
        "weebly.com",
    ]
)


def is_public_suffix(base: str) -> bool:
    """Whether a name is a suffix that many unrelated parties share."""
    labels = base.split(".")
    if len(labels) < 2:
        return True
    if any(base == s or base.endswith("." + s) for s in _SHARED_SUFFIXES):
        return True
    # co.uk, com.br, gov.au: a registry label under a two-letter country domain.
    return len(labels) == 2 and len(labels[1]) == 2 and labels[0] in _REGISTRY_LABELS


def valid_host_entry(entry: str) -> bool:
    """A config allowlist entry: an exact host, or `*.` plus a name one organization owns.

    `*.com`, `*.co.uk` and `*.github.io` would allowlist everyone registered or hosted
    there, so a wildcard needs a base that is not a public suffix.
    """
    wildcard = entry.startswith("*.")
    base = entry[2:] if wildcard else entry
    labels = base.split(".")
    if not all(labels) or "*" in base or is_denied_host(base):
        return False
    try:
        if normalize_host(base) != base:
            return False
    except ValueError:
        return False
    return len(labels) >= 2 and not (wildcard and is_public_suffix(base))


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


# ---- linkedin_guest: one job posting by id, logged out ----------------------------------

LINKEDIN_JOB_ID = re.compile(r"[0-9]{6,20}")
LNKD_TOKEN = re.compile(r"[A-Za-z0-9_-]{3,40}")
_LINKEDIN_JOB_HOST = re.compile(r"(?:(?:www|[a-z]{2})\.)?linkedin\.com")
_AUTHWALL_PATH = re.compile(r"/(?:authwall|login|uas/|checkpoint/|signup|m/login|start/)", re.I)


def linkedin_guest_url(job_id: str) -> str:
    """The logged-out fragment LinkedIn serves for one posting."""
    if not LINKEDIN_JOB_ID.fullmatch(job_id):
        raise PolicyError("linkedin_refused")
    return f"https://www.linkedin.com/jobs-guest/jobs/api/jobPosting/{job_id}"


def linkedin_view_url(job_id: str) -> str:
    """The public page of one posting."""
    if not LINKEDIN_JOB_ID.fullmatch(job_id):
        raise PolicyError("linkedin_refused")
    return f"https://www.linkedin.com/jobs/view/{job_id}"


def lnkd_url(token: str) -> str:
    """A LinkedIn short link, rebuilt from its token."""
    if not LNKD_TOKEN.fullmatch(token):
        raise PolicyError("linkedin_refused")
    return f"https://lnkd.in/{token}"


def _plain_https(url: str) -> tuple[str, str, str] | None:
    """(host, path, query) of an https URL with no credentials and no port, else None."""
    try:
        parts = urlsplit(url)
        if parts.scheme != "https" or parts.username or parts.password or parts.port:
            return None
        return (parts.hostname or "").lower(), parts.path, parts.query
    except ValueError:
        return None


def is_linkedin_job_url(url: str, job_id: str) -> bool:
    """Whether a URL is this very posting on LinkedIn: the only LinkedIn URLs ever requested.

    Used for the first request and again for a redirect target, so a redirect is followed
    only when it stays on the same job (`www` to a country host, an id to its slug form).
    """
    found = _plain_https(url)
    if not found or not LINKEDIN_JOB_ID.fullmatch(job_id):
        return False
    host, path, _ = found
    if not _LINKEDIN_JOB_HOST.fullmatch(host):
        return False
    if path == f"/jobs-guest/jobs/api/jobPosting/{job_id}":
        return True
    return re.fullmatch(rf"/jobs/view/(?:[^/]*-)?{job_id}/?", path) is not None


def is_linkedin_authwall(url: str) -> bool:
    """Whether a redirect target is LinkedIn's login wall rather than content."""
    found = _plain_https(url)
    if not found:
        return False
    host, path, query = found
    if not is_denied_host(host):
        return False
    return bool(_AUTHWALL_PATH.match(path)) or "session_redirect" in parse_qs(query)
