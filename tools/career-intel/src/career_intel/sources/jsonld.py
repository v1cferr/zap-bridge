"""schema.org JobPosting JSON-LD embedded in a careers page: https://schema.org/JobPosting"""

from __future__ import annotations

import json
import re
from html.parser import HTMLParser
from typing import Any
from urllib.parse import parse_qsl, urlencode, urlsplit

from ..model import (
    Posting,
    guarded,
    iso_datetime,
    norm_currency,
    norm_employment_type,
    norm_period,
    norm_work_mode,
    number,
)  # fmt: skip
from ..textutil import html_to_text, sha256

# Query parameters that say where a visitor came from, not which posting this is.
_TRACKING = re.compile(
    r"utm_.*|gclid|gbraid|wbraid|fbclid|msclkid|yclid|igshid|mc_cid|mc_eid|_hs.*|hsa_.*|"
    r"ref|referrer|referer|source|src|gh_src|trk|trackingid|lever-source.*|lever-origin",
    re.I,
)


def page_key(page_url: str) -> str:
    """Stable id for a posting page: host, path and the query that identifies the posting.

    Identifiers inside the JSON-LD are only unique within one site, so the page address is
    the key. Many career sites select the posting in the query (`?id=`, `?gh_jid=`), so the
    query stays; only tracking parameters and the fragment are dropped.
    """
    parts = urlsplit(page_url)
    query = sorted(
        (k, v)
        for k, v in parse_qsl(parts.query, keep_blank_values=True)
        if not _TRACKING.fullmatch(k)
    )
    canonical = f"{(parts.hostname or '').lower()}{parts.path.rstrip('/')}?{urlencode(query)}"
    return "url-" + sha256(canonical)[:16]


class _LdScripts(HTMLParser):
    def __init__(self) -> None:
        super().__init__(convert_charrefs=False)
        self.blocks: list[str] = []
        self._buf: list[str] | None = None

    def handle_starttag(self, tag: str, attrs: list) -> None:
        if tag == "script" and (dict(attrs).get("type") or "").lower() == "application/ld+json":
            self._buf = []

    def handle_endtag(self, tag: str) -> None:
        if tag == "script" and self._buf is not None:
            self.blocks.append("".join(self._buf))
            self._buf = None

    def handle_data(self, data: str) -> None:
        if self._buf is not None:
            self._buf.append(data)


def _walk(node: Any):  # noqa: ANN202
    if isinstance(node, list):
        for item in node:
            yield from _walk(item)
    elif isinstance(node, dict):
        types = node.get("@type")
        if "JobPosting" in (types if isinstance(types, list) else [types]):
            yield node
        else:
            yield from _walk(node.get("@graph"))


def _first(value: Any) -> Any:
    return value[0] if isinstance(value, list) and value else value


def _text(value: Any) -> str | None:
    value = _first(value)
    if isinstance(value, dict):
        value = value.get("name") or value.get("value")
    return str(value).strip() or None if isinstance(value, str | int | float) else None


def _location(node: dict) -> str | None:
    places = node.get("jobLocation")
    names = []
    for place in places if isinstance(places, list) else [places]:
        address = place.get("address") if isinstance(place, dict) else None
        if isinstance(address, str):
            names.append(address.strip())
        elif isinstance(address, dict):
            bits = [
                _text(address.get(k))
                for k in ("addressLocality", "addressRegion", "addressCountry")
            ]
            names.append(", ".join(b for b in bits if b))
    return "; ".join(dict.fromkeys(n for n in names if n)) or None


def _posting(node: dict, page_url: str) -> Posting | None:
    title = _text(node.get("title"))
    raw = node.get("description")
    description = html_to_text(raw) if isinstance(raw, str) else ""
    if not title or not description:
        return None
    org = node.get("hiringOrganization")
    posting = Posting(
        source="jsonld",
        external_id=page_key(page_url),
        company=_text(org) if isinstance(org, dict | str) else None,
        url=page_url,
        title=title,
        description_text=description,
        location=_location(node),
        work_mode=norm_work_mode(_first(node.get("jobLocationType"))),
        employment_type=norm_employment_type(_first(node.get("employmentType"))),
        published_at=iso_datetime(_first(node.get("datePosted"))),
        provenance="jsonld",
        raw=node,
    )
    salary = _first(node.get("baseSalary"))
    if isinstance(salary, dict):
        value = salary.get("value")
        currency = norm_currency(salary.get("currency"))
        if isinstance(value, dict):
            low = number(value.get("minValue")) or number(value.get("value"))
            high = number(value.get("maxValue")) or number(value.get("value"))
            period = norm_period(value.get("unitText"))
        else:
            low = high = number(value)
            period = None
        if currency and (low or high):
            posting.salary_min, posting.salary_max = low, high
            posting.salary_currency, posting.salary_period = currency, period
    return posting


def parse_page(page_url: str, html: str) -> list[Posting]:
    """Every JobPosting on the page, in document order. Malformed blocks are skipped."""
    scanner = _LdScripts()
    scanner.feed(html or "")
    scanner.close()
    out: list[Posting] = []
    for block in scanner.blocks:
        try:
            data = json.loads(block, strict=False)
        except (ValueError, RecursionError):
            continue
        try:
            nodes = list(_walk(data))
        except RecursionError:
            continue
        for node in nodes:
            posting = guarded(_posting, node, page_url)
            if posting:
                out.append(posting)
    return out
