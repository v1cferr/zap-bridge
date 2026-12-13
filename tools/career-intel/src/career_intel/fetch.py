"""The only code that talks to the network.

GET only, policy-checked on every hop (redirects included), rate limited per host across
processes, cached in the database with ETag revalidation.

`Fetcher` serves the allowlisted hosts and refuses LinkedIn. `LinkedInGuest` is the separate,
much narrower client of the optional linkedin_guest source: one posting by id, with its own
limits, and no way to ask it for any other LinkedIn URL.
"""

from __future__ import annotations

import sqlite3
import time
import urllib.error
import urllib.request
from collections.abc import Callable
from dataclasses import dataclass
from urllib.parse import urljoin, urlsplit

from . import __version__, policy, urls
from .config import Config
from .db import log_event, prune_cache, tx
from .errors import PolicyError, UpstreamError
from .sources import linkedin_guest
from .textutil import sha256

USER_AGENT = f"career-intel/{__version__} (+https://github.com/v1cferr/zap-bridge)"
MAX_BODY = 32 * 1024 * 1024
MAX_REDIRECTS = 5

# (url, headers, timeout) -> (status, lowercase headers, body). Never follows redirects.
Transport = Callable[[str, dict[str, str], float], tuple[int, dict[str, str], bytes]]


class _NoRedirect(urllib.request.HTTPRedirectHandler):
    def redirect_request(self, *args, **kwargs):  # noqa: ANN002, ANN003
        return None


# Response headers that are never passed on: this tool keeps no cookie, for any host.
_DROPPED_HEADERS = frozenset({"set-cookie", "set-cookie2"})


def urllib_transport(url: str, headers: dict[str, str], timeout: float,
                     direct: bool = False) -> tuple:  # fmt: skip
    """One GET. No redirect is followed and no cookie jar exists, so no cookie is ever sent.

    `direct` ignores the proxy settings of the environment.
    """
    handlers: list = [_NoRedirect]
    if direct:
        handlers.append(urllib.request.ProxyHandler({}))
    opener = urllib.request.build_opener(*handlers)
    request = urllib.request.Request(url, headers=headers, method="GET")  # noqa: S310
    try:
        with opener.open(request, timeout=timeout) as resp:
            body = resp.read(MAX_BODY + 1)
            status, hdrs = resp.status, resp.headers
    except urllib.error.HTTPError as exc:
        body = exc.read(MAX_BODY + 1) if exc.fp else b""
        status, hdrs = exc.code, exc.headers
    except (urllib.error.URLError, OSError, ValueError) as exc:
        raise UpstreamError("network_error", detail={"error": str(exc)[:300]}) from exc
    if len(body) > MAX_BODY:
        raise UpstreamError("body_too_large")
    kept = {k.lower(): v for k, v in hdrs.items() if k.lower() not in _DROPPED_HEADERS}
    return status, kept, body


def direct_transport(url: str, headers: dict[str, str], timeout: float) -> tuple:
    return urllib_transport(url, headers, timeout, direct=True)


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
        # LinkedIn is asked directly or not at all: never through a proxy.
        self.linkedin = LinkedInGuest(self, transport or direct_transport)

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
                    raise UpstreamError("malformed_response", http_status=status)
                try:
                    target = urljoin(current, location)
                    policy.check_url(target, self.config.careers_hosts)
                except (PolicyError, ValueError) as exc:
                    # The Location header is written by the remote side: it is reported
                    # only as detail, never in the message.
                    refusal = exc if isinstance(exc, PolicyError) else PolicyError("bad_url")
                    self._refuse(refusal, location[:500])
                    raise PolicyError(
                        "redirect_refused",
                        detail={"location": location[:500], "reason": refusal.code},
                    ) from exc
                current = target
                continue
            break
        else:
            raise UpstreamError("too_many_redirects")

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
                prune_cache(self.conn, now)
            return FetchResult(url, current, status, body, False, now)
        # Retry-After is the remote side's text: only a plain number of seconds is kept.
        retry = str(resp_headers.get("retry-after") or "").strip()
        retry_after_s = (
            int(retry) if retry.isascii() and retry.isdigit() and len(retry) < 7 else None
        )
        code = "rate_limited" if status == 429 else "upstream_error"
        raise UpstreamError(code, http_status=status, retry_after_s=retry_after_s)


# ---- linkedin_guest ---------------------------------------------------------------------

LINKEDIN_KEY = "linkedin_guest"  # one budget for www.linkedin.com and lnkd.in together
LINKEDIN_MIN_INTERVAL_S = 10.0
LINKEDIN_COOLDOWN_S = 30 * 60
LINKEDIN_MAX_COOLDOWN_S = 24 * 3600  # a longer Retry-After is honored up to here
LINKEDIN_MAX_BODY = linkedin_guest.MAX_DOCUMENT
LINKEDIN_KEEP_S = 100 * 365 * 86400  # a posting is asked for once per job id
LINKEDIN_BLOCK_STATUSES = (403, 429, 999)
LINKEDIN_ACCEPT = "text/html,application/xhtml+xml,application/xml;q=0.9,*/*;q=0.8"
LINKEDIN_ACCEPT_LANGUAGE = "en-US,en;q=0.8"


@dataclass
class GuestAnswer:
    """How one linkedin_guest lookup ended. `outcome` is from a fixed vocabulary:

    ok, not_found, unreadable, network_error (nothing usable came back), blocked (LinkedIn
    turned the client away) and upstream_error (an unexpected status): both start a
    cooldown, cooldown and daily_cap (no request was made, or none after waiting for the
    slot), no_job (a short link that does not lead to a job).
    """

    outcome: str
    page: linkedin_guest.GuestPage | None = None
    job_id: str | None = None
    from_cache: bool = False
    requests: int = 0
    http_status: int | None = None
    cooldown_until: float | None = None


def _join(base: str, location: str | None) -> str | None:
    """A redirect target; "" when there is none, None when the header cannot be read.

    Location is the remote side's text, and urljoin raises on some of it ("https://[x"); a
    port that is not a number ("host:abc") only raises when it is read, so it is read here.
    """
    if not location:
        return ""
    try:
        target = urljoin(base, location)
        urlsplit(target).port  # noqa: B018
        return target
    except ValueError:
        return None


class LinkedInGuest:
    """Logged-out reading of single LinkedIn job postings, kept deliberately slow.

    Every request here: is built from a numeric job id or a short-link token, never from a
    URL someone wrote; sends no cookie (there is no jar, and Set-Cookie is dropped), no
    credential and no proxy; waits for a 10 second slot shared by all runs; counts against
    a daily cap; and is never repeated: a posting is cached for good, a miss for a day, a
    block or an unexpected status starts a cooldown of 30 minutes (longer when Retry-After
    asks for it) in which nothing is asked, and no failure is retried.
    """

    def __init__(self, fetcher: Fetcher, transport: Transport) -> None:
        self.f = fetcher
        self.conn = fetcher.conn
        self.config = fetcher.config
        self.transport = transport

    def _stamp(self, when: float | None = None) -> str:
        moment = time.gmtime(self.f.clock() if when is None else when)
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", moment)

    def state(self) -> dict:
        """Enabled, today's request count and the cooldown, for `status`."""
        now = self.f.clock()
        row = self.conn.execute(
            "SELECT blocked_until, day, day_count FROM host_state WHERE host = ?", (LINKEDIN_KEY,)
        ).fetchone()
        today = time.strftime("%Y-%m-%d", time.gmtime(now))
        blocked = row["blocked_until"] if row and (row["blocked_until"] or 0) > now else None
        return {
            "enabled": self.config.linkedin_guest,
            "requests_today": row["day_count"] if row and row["day"] == today else 0,
            "daily_cap": self.config.linkedin_guest_daily_cap,
            "min_interval_s": LINKEDIN_MIN_INTERVAL_S,
            "cooldown_until": self._stamp(blocked) if blocked else None,
        }

    def _reserve(self, what: str) -> GuestAnswer | None:
        """Take one request from today's budget, or say why none may be made."""
        if not self.config.linkedin_guest:
            raise PolicyError("linkedin_refused")
        now = self.f.clock()
        today = time.strftime("%Y-%m-%d", time.gmtime(now))
        with tx(self.conn):
            row = self.conn.execute(
                "SELECT blocked_until, day, day_count FROM host_state WHERE host = ?",
                (LINKEDIN_KEY,),
            ).fetchone()
            if row and (row["blocked_until"] or 0) > now:
                return GuestAnswer("cooldown", cooldown_until=row["blocked_until"])
            count = row["day_count"] if row and row["day"] == today else 0
            if count >= self.config.linkedin_guest_daily_cap:
                return GuestAnswer("daily_cap")
            self.conn.execute(
                "INSERT INTO host_state (host, next_slot, day, day_count) VALUES (?, 0, ?, 1) "
                "ON CONFLICT (host) DO UPDATE SET day = excluded.day, day_count = ?",
                (LINKEDIN_KEY, today, count + 1),
            )
            log_event(self.conn, self._stamp(now), "linkedin_guest_request", what)
        self.f.throttle(LINKEDIN_KEY, LINKEDIN_MIN_INTERVAL_S)
        # Another run may have been blocked while this one waited for its slot.
        row = self.conn.execute(
            "SELECT blocked_until FROM host_state WHERE host = ?", (LINKEDIN_KEY,)
        ).fetchone()
        if row and (row["blocked_until"] or 0) > self.f.clock():
            return GuestAnswer("cooldown", cooldown_until=row["blocked_until"])
        return None

    def _block(self, reason: str, status: int | None = None, headers: dict | None = None,
               outcome: str = "blocked") -> GuestAnswer:  # fmt: skip
        """Start the cooldown: 30 minutes, or what Retry-After asks for when that is longer.

        Retry-After is the remote side's text: only a plain number of seconds counts, and
        only up to a day. A cooldown already running is never shortened.
        """
        wait = LINKEDIN_COOLDOWN_S
        retry = str((headers or {}).get("retry-after") or "").strip()
        if retry.isascii() and retry.isdigit() and len(retry) < 10:
            wait = min(max(wait, int(retry)), LINKEDIN_MAX_COOLDOWN_S)
        until = self.f.clock() + wait
        with tx(self.conn):
            self.conn.execute(
                "INSERT INTO host_state (host, next_slot, blocked_until) VALUES (?, 0, ?) "
                "ON CONFLICT (host) DO UPDATE SET blocked_until = "
                "max(coalesce(host_state.blocked_until, 0), excluded.blocked_until)",
                (LINKEDIN_KEY, until),
            )
            until = self.conn.execute(
                "SELECT blocked_until FROM host_state WHERE host = ?", (LINKEDIN_KEY,)
            ).fetchone()["blocked_until"]
            log_event(
                self.conn, self._stamp(), "linkedin_guest_cooldown",
                f"{reason}: no LinkedIn request until {self._stamp(until)}",
            )  # fmt: skip
        return GuestAnswer(outcome, http_status=status, cooldown_until=until)

    def _send(self, url: str) -> tuple[int, dict[str, str], bytes]:
        headers = {
            "User-Agent": USER_AGENT,
            "Accept": LINKEDIN_ACCEPT,
            "Accept-Language": LINKEDIN_ACCEPT_LANGUAGE,
        }
        status, resp_headers, body = self.transport(url, headers, self.config.timeout_s)
        kept = {k: v for k, v in resp_headers.items() if k.lower() not in _DROPPED_HEADERS}
        return status, kept, body

    def _cached(self, url: str):  # noqa: ANN202
        row = self.conn.execute("SELECT * FROM fetch_cache WHERE url = ?", (url,)).fetchone()
        if row and self.f.clock() - row["fetched_at"] < row["ttl_s"]:
            return row
        return None

    def _remember(self, url: str, final_url: str, status: int, body: bytes | None,
                  keep: int) -> None:  # fmt: skip
        now = self.f.clock()
        with tx(self.conn):
            self.conn.execute(
                "INSERT OR REPLACE INTO fetch_cache "
                "(url, final_url, status, etag, body, content_hash, fetched_at, ttl_s) "
                "VALUES (?, ?, ?, NULL, ?, ?, ?, ?)",
                (url, final_url, status, body,
                 sha256((body or b"").decode("utf-8", errors="replace")), now, keep),
            )  # fmt: skip
            prune_cache(self.conn, now)

    def _forget(self, url: str) -> None:
        with tx(self.conn):
            self.conn.execute("DELETE FROM fetch_cache WHERE url = ?", (url,))

    def _document(self, url: str, job_id: str) -> tuple[GuestAnswer, str]:
        """One of the two documents of a posting: (how it ended, its text when it is 200)."""
        if not policy.is_linkedin_job_url(url, job_id):
            raise PolicyError("linkedin_refused")
        cached = self._cached(url)
        if cached:
            if cached["status"] == 200:
                body = (cached["body"] or b"").decode("utf-8", errors="replace")
                return GuestAnswer("ok", from_cache=True), body
            return GuestAnswer("not_found", from_cache=True, http_status=cached["status"]), ""

        current, requests = url, 0
        for _ in range(2):  # the document, and at most one redirect that stays on this job
            refused = self._reserve(f"job {job_id}")
            if refused:
                refused.requests = requests
                return refused, ""
            requests += 1
            try:
                status, headers, body = self._send(current)
            except UpstreamError:
                return GuestAnswer("network_error", requests=requests), ""
            if status in LINKEDIN_BLOCK_STATUSES:
                answer = self._block(f"http {status}", status, headers)
            elif status in (301, 302, 303, 307, 308):
                target = _join(current, headers.get("location"))
                # A redirect to the address just asked is not a step towards the posting.
                if target != current and policy.is_linkedin_job_url(target or "", job_id):
                    current = target
                    continue
                wall = policy.is_linkedin_authwall(target or "")
                answer = self._block(
                    "authwall redirect" if wall else "redirect off the job", status, headers
                )
            elif status == 200:
                if len(body) > LINKEDIN_MAX_BODY:
                    # Far larger than any posting: not parsed, and not kept.
                    self._remember(url, current, 200, b"", self.config.negative_ttl_s)
                    body = b""
                else:
                    self._remember(url, current, 200, body, LINKEDIN_KEEP_S)
                answer = GuestAnswer("ok")
                answer.requests = requests
                return answer, body.decode("utf-8", errors="replace")
            elif status in (404, 410):
                self._remember(url, current, status, None, self.config.negative_ttl_s)
                answer = GuestAnswer("not_found", http_status=status)
            else:
                # 5xx and anything else unexpected: LinkedIn is not serving this now, so
                # the next lookup does not ask again either.
                answer = self._block(f"http {status}", status, headers, "upstream_error")
            answer.requests = requests
            return answer, ""
        answer = self._block("redirect loop")
        answer.requests = requests
        return answer, ""

    def job(self, job_id: str) -> GuestAnswer:
        """Read one posting: the guest fragment, then the public page if that had none.

        The second document is asked only after a plain miss (404, or a page with no
        posting on it). A block, an unexpected status, a cooldown, the cap or a network
        failure ends the lookup at once: nothing is retried.
        """
        requests, last = 0, GuestAnswer("unreadable")
        for url in (policy.linkedin_guest_url(job_id), policy.linkedin_view_url(job_id)):
            answer, text = self._document(url, job_id)
            requests += answer.requests
            answer.requests, answer.job_id = requests, job_id
            if answer.outcome == "ok":
                page = linkedin_guest.parse(text)
                if page:
                    answer.page = page
                    return answer
                if linkedin_guest.is_wall(text):
                    # A wall served with status 200 is a block, and must not be kept.
                    self._forget(url)
                    blocked = self._block("login wall or challenge page", 200)
                    blocked.requests, blocked.job_id = requests, job_id
                    return blocked
                # Kept for a day, not for good: the page may be a posting next time.
                with tx(self.conn):
                    self.conn.execute(
                        "UPDATE fetch_cache SET ttl_s = ? WHERE url = ? AND ttl_s > ?",
                        (self.config.negative_ttl_s, url, self.config.negative_ttl_s),
                    )
                answer.outcome = "unreadable"
            if answer.outcome not in ("unreadable", "not_found"):
                return answer
            # A miss is reported as the more telling of the two: gone rather than unreadable.
            if last.outcome != "not_found" or answer.outcome == "not_found":
                last = answer
            last.requests = requests
        return last

    def short_link(self, token: str) -> GuestAnswer:
        """Where an lnkd.in link points, when that is a LinkedIn job: its job id.

        One request, redirects off. The Location header is only read, classified and reduced
        to a job id: it is never requested as written.
        """
        url = policy.lnkd_url(token)
        cached = self._cached(url)
        if cached:
            found = urls.classify(cached["final_url"]).job_id if cached["status"] == 301 else None
            return GuestAnswer("ok" if found else "no_job", job_id=found, from_cache=True)
        refused = self._reserve("short link")
        if refused:
            return refused
        try:
            status, headers, _ = self._send(url)
        except UpstreamError:
            return GuestAnswer("network_error", requests=1)
        redirect = _join(url, headers.get("location"))
        answer = None
        if status in LINKEDIN_BLOCK_STATUSES:
            answer = self._block(f"http {status} on a short link", status, headers)
        elif status in (301, 302, 303, 307, 308):
            if policy.is_linkedin_authwall(redirect or ""):
                answer = self._block("authwall redirect on a short link", status, headers)
            elif redirect is None:
                answer = self._block("unreadable redirect on a short link", status, headers)
        elif status not in (200, 404, 410):
            answer = self._block(
                f"http {status} on a short link", status, headers, "upstream_error"
            )
        if answer:
            answer.requests = 1
            return answer
        target = urls.classify(redirect) if redirect else None  # classify never raises
        found = target.job_id if target and target.kind == "linkedin" else None
        if found:
            self._remember(url, policy.linkedin_view_url(found), 301, None, LINKEDIN_KEEP_S)
        else:
            self._remember(url, url, 404, None, self.config.negative_ttl_s)
        return GuestAnswer(
            "ok" if found else "no_job", job_id=found, requests=1, http_status=status
        )
