"""The only code that talks to the network.

GET only, policy-checked on every hop (redirects included), rate limited per host across
processes, cached in the database with ETag revalidation.
"""

from __future__ import annotations

import sqlite3
import time
import urllib.error
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass
from urllib.parse import urljoin, urlsplit

from . import __version__, policy
from .config import Config
from .db import log_event, tx
from .errors import PolicyError, UpstreamError
from .textutil import sha256

USER_AGENT = f"career-intel/{__version__} (+https://github.com/v1cferr/zap-bridge)"
MAX_BODY = 32 * 1024 * 1024
MAX_REDIRECTS = 5

# (url, headers, timeout) -> (status, lowercase headers, body). Never follows redirects.
Transport = Callable[[str, dict[str, str], float], tuple[int, dict[str, str], bytes]]


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):  # noqa: ANN002, ANN003
        return None


def urllib_transport(url: str, headers: dict[str, str], timeout: float) -> tuple:
    opener = urllib.request.build_opener(_NoRedirect)
    request = urllib.request.Request(url, headers=headers, method="GET")  # noqa: S310
    try:
        with opener.open(request, timeout=timeout) as resp:
            body = resp.read(MAX_BODY + 1)
            status, hdrs = resp.status, resp.headers
    except urllib.error.HTTPError as exc:
        body = exc.read(MAX_BODY + 1) if exc.fp else b""
        status, hdrs = exc.code, exc.headers
    except (urllib.error.URLError, OSError, ValueError) as exc:
        raise UpstreamError(f"request to {urlsplit(url).hostname} failed: {exc}") from exc
    if len(body) > MAX_BODY:
        raise UpstreamError("response larger than the 32 MiB limit", "body_too_large")
    return status, {k.lower(): v for k, v in hdrs.items()}, body


@dataclass
class FetchResult:
    url: str
    final_url: str
    status: int
    body: bytes
    from_cache: bool
    fetched_at: float

    def text(self) -> str:
        return self.body.decode("utf-8", errors="replace")


class Fetcher:
    def __init__(
        self,
        conn: sqlite3.Connection,
        config: Config,
        transport: Transport | None = None,
        clock: Callable[[], float] = time.time,
        sleep: Callable[[float], None] = time.sleep,
    ) -> None:
        self.conn = conn
        self.config = config
        self.transport = transport or urllib_transport
        self.clock = clock
        self.sleep = sleep

    def _refuse(self, exc: PolicyError, url: str) -> None:
        stamp = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(self.clock()))
        with tx(self.conn):
            log_event(self.conn, stamp, "fetch_refused", f"{exc.code}: {url}")

    def check(self, url: str) -> str:
        try:
            return policy.check_url(url, self.config.careers_hosts)
        except PolicyError as exc:
            self._refuse(exc, url)
            raise

    def throttle(self, key: str, interval: float) -> None:
        """Reserve the next slot for this host atomically, then wait for it.

        The reservation lives in the database, so concurrent CLI runs share one budget.
        """
        now = self.clock()
        with tx(self.conn):
            row = self.conn.execute(
                "SELECT next_slot FROM host_state WHERE host = ?", (key,)
            ).fetchone()
            slot = max(now, row["next_slot"] if row else 0.0)
            self.conn.execute(
                "INSERT INTO host_state (host, next_slot) VALUES (?, ?) "
                "ON CONFLICT (host) DO UPDATE SET next_slot = excluded.next_slot",
                (key, slot + interval),
            )
        if slot > now:
            self.sleep(slot - now)

    def get(
        self, url: str, accept: str = "application/json", ttl: int | None = None
    ) -> FetchResult:
        self.check(url)
        ttl = self.config.cache_ttl_s if ttl is None else ttl
        now = self.clock()
        cached = self.conn.execute("SELECT * FROM fetch_cache WHERE url = ?", (url,)).fetchone()
        if cached and now - cached["fetched_at"] < cached["ttl_s"]:
            return FetchResult(
                url, cached["final_url"], cached["status"], cached["body"] or b"", True,
                cached["fetched_at"],
            )  # fmt: skip

        current = url
        for _ in range(MAX_REDIRECTS + 1):
            host = self.check(current)
            headers = {"User-Agent": USER_AGENT, "Accept": accept}
            if cached and cached["etag"] and cached["status"] == 200 and current == url:
                headers["If-None-Match"] = cached["etag"]
            self.throttle(host, self.config.min_interval_s)
            status, resp_headers, body = self.transport(current, headers, self.config.timeout_s)
            if status in (301, 302, 303, 307, 308):
                location = resp_headers.get("location")
                if not location:
                    raise UpstreamError(f"redirect without Location from {host}")
                target = urljoin(current, location)
                try:
                    policy.check_url(target, self.config.careers_hosts)
                except PolicyError as exc:
                    self._refuse(exc, target)
                    raise PolicyError(
                        f"redirect from {host} to {urlsplit(target).hostname!r} refused: {exc}",
                        "redirect_refused",
                    ) from exc
                current = target
                continue
            break
        else:
            raise UpstreamError("too many redirects", "too_many_redirects")

        now = self.clock()
        if status == 304 and cached:
            with tx(self.conn):
                self.conn.execute(
                    "UPDATE fetch_cache SET fetched_at = ?, ttl_s = ? WHERE url = ?",
                    (now, ttl, url),
                )
            return FetchResult(url, cached["final_url"], 200, cached["body"] or b"", True, now)
        if status in (200, 404, 410):
            keep = ttl if status == 200 else self.config.negative_ttl_s
            with tx(self.conn):
                self.conn.execute(
                    "INSERT OR REPLACE INTO fetch_cache "
                    "(url, final_url, status, etag, body, content_hash, fetched_at, ttl_s) "
                    "VALUES (?, ?, ?, ?, ?, ?, ?, ?)",
                    (
                        url, current, status, resp_headers.get("etag"),
                        body if status == 200 else None,
                        sha256(body.decode("utf-8", errors="replace")), now, keep,
                    ),
                )  # fmt: skip
            return FetchResult(url, current, status, body, False, now)
        retry = resp_headers.get("retry-after")
        hint = f" (Retry-After: {retry})" if retry else ""
        code = "rate_limited" if status == 429 else "upstream_error"
        raise UpstreamError(f"{host} answered HTTP {status}{hint}", code)
