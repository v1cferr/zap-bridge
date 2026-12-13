"""One LinkedIn job posting, read logged out, from the HTML LinkedIn serves to guests.

Off unless the owner sets `linkedin_guest = true`: LinkedIn's User Agreement and robots.txt
forbid automated access, and the owner accepted that for single postings a person sent
(docs/career-intelligence/adr-0001-linkedin-guest.md). This module only parses; the requests,
their limits and the cooldown live in fetch.py.

The selectors are the ones JobSpy uses for the same two documents (the
`jobs-guest/jobs/api/jobPosting/<id>` fragment and the public `jobs/view/<id>` page):
https://github.com/speedyapply/JobSpy, `jobspy/linkedin`, MIT License, Copyright (c) 2023
Cullen Watson. Only the class names and the `applyUrl` convention are borrowed, not the code.
"""

from __future__ import annotations

import html
import json
import re
from collections import Counter
from dataclasses import dataclass, field
from html.parser import HTMLParser
from urllib.parse import parse_qs, urlsplit

from .. import policy
from ..model import Posting, norm_employment_type
from ..textutil import collapse, html_to_text

_VOID = frozenset({
    "area", "base", "br", "col", "embed", "hr", "img", "input", "link", "meta", "param",
    "source", "track", "wbr",
})  # fmt: skip

# field -> class tokens that mark its element. The first element found wins.
_SELECTORS = {
    "title": ("top-card-layout__title", "topcard__title"),
    "company_link": ("topcard__org-name-link",),
    "flavor": ("topcard__flavor",),
    "description": ("show-more-less-html__markup",),
    "salary": ("compensation__salary",),
    "criteria_label": ("description__job-criteria-subheader",),
    "criteria_value": ("description__job-criteria-text",),
}
_SKIP = frozenset({"script", "style", "noscript", "template"})
_LOCATION_CLASS = "topcard__flavor--bullet"

# Bounds on what one page may cost and may store. A real posting is far inside all of them;
# a page outside them is not parsed, or has the field cut.
MAX_DOCUMENT = 2 * 1024 * 1024
MAX_DEPTH = 400
MAX_REPEATS = 40  # captures kept per repeated field (criteria, top-card flavors)
MAX_CAPTURE = 300_000  # characters of markup kept for one field
MAX_FIELD = 200  # company, location, salary line
MAX_DESCRIPTION = 60_000


class _TooDeep(Exception):
    """The markup nests deeper than any posting does."""


_REPEATED = ("flavor", "criteria_label", "criteria_value")

# What a page with no posting on it looks like when LinkedIn is turning the client away.
_WALL = re.compile(
    r"authwall|/uas/login|checkpoint/challenge|captcha|http-equiv=[\"']?refresh|"
    r"sign in to (?:view|see|continue)|join linkedin",
    re.I,
)


@dataclass
class GuestPage:
    """What the page states. A field the page lacks is None: nothing is filled in."""

    title: str
    description: str
    company: str | None = None
    location: str | None = None
    salary: str | None = None
    apply_url: str | None = None
    criteria: list[tuple[str, str]] = field(default_factory=list)

    def criterion(self, label: str) -> str | None:
        for name, value in self.criteria:
            if name.casefold() == label.casefold():
                return value
        return None


@dataclass
class _Capture:
    key: str
    depth: int
    keep_html: bool
    location: bool = False
    parts: list[str] = field(default_factory=list)
    size: int = 0

    def add(self, text: str) -> None:
        if self.size < MAX_CAPTURE:
            self.parts.append(text)
            self.size += len(text)


class _Page(HTMLParser):
    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.open: list[str] = []
        self.counts: Counter[str] = Counter()  # open tags by name, so lookups stay constant
        self.hidden = 0  # open script, style, noscript and template elements
        self.active: list[_Capture] = []
        self.found: dict[str, list[tuple[str, bool]]] = {}
        self.apply_comment: str | None = None
        self._in_apply = False

    def handle_starttag(self, tag: str, attrs: list) -> None:
        for capture in self.active:
            if capture.keep_html:
                capture.add(self.get_starttag_text() or "")
        if tag in _VOID:
            return
        if len(self.open) >= MAX_DEPTH:
            raise _TooDeep
        self.open.append(tag)
        self.counts[tag] += 1
        self.hidden += tag in _SKIP
        values = dict(attrs)
        if tag == "code" and values.get("id") == "applyUrl":
            self._in_apply = True
        classes = (values.get("class") or "").split()
        for key, tokens in _SELECTORS.items():
            if not any(t in classes for t in tokens):
                continue
            if key in self.found and key not in _REPEATED:
                continue
            if any(c.key == key for c in self.active):
                continue
            if len(self.found.get(key, ())) >= MAX_REPEATS:
                continue
            self.active.append(
                _Capture(key, len(self.open), key == "description", _LOCATION_CLASS in classes)
            )

    def handle_startendtag(self, tag: str, attrs: list) -> None:
        for capture in self.active:
            if capture.keep_html:
                capture.add(self.get_starttag_text() or "")

    def handle_endtag(self, tag: str) -> None:
        if tag in _VOID or not self.counts[tag]:
            return
        # An end tag closes everything opened inside it that was left unclosed.
        while self.open:
            closed = self.open.pop()
            self.counts[closed] -= 1
            self.hidden -= closed in _SKIP
            if closed == tag:
                break
        if tag == "code":
            self._in_apply = False
        still = []
        for capture in self.active:
            if len(self.open) < capture.depth:
                self.found.setdefault(capture.key, []).append(
                    ("".join(capture.parts), capture.location)
                )
            else:
                if capture.keep_html:
                    capture.add(f"</{tag}>")
                still.append(capture)
        self.active = still

    def handle_data(self, data: str) -> None:
        for capture in self.active:
            if capture.keep_html:
                # Kept with its tags: html_to_text drops scripts and styles itself.
                capture.add(html.escape(data, quote=False))
            elif not self.hidden:
                capture.add(data)

    def handle_comment(self, data: str) -> None:
        if self._in_apply and self.apply_comment is None:
            self.apply_comment = data


def _apply_url(comment: str | None) -> str | None:
    """The external application link, when the posting has one.

    LinkedIn writes it as a JSON string inside a comment, usually wrapped in its own
    `externalApply` redirect with the real address in the `url` parameter.
    """
    if not comment:
        return None
    text = comment.strip()
    try:
        value = json.loads(text)
    except ValueError:
        value = text.strip("\"'")
    if not isinstance(value, str):
        return None
    value = value.strip()
    for _ in range(2):
        try:
            parts = urlsplit(value)
            host = parts.hostname or ""
        except ValueError:
            return None
        if not policy.is_denied_host(host):
            break
        inner = parse_qs(parts.query).get("url", [""])[0].strip()
        if not inner:
            return None  # an application that stays on LinkedIn
        value = inner
    else:
        return None
    if parts.scheme != "https" or not host or parts.username or parts.password:
        return None
    # A plain address only: no whitespace or control character anywhere in it.
    if len(value) > 2000 or re.search(r"[\s\x00-\x1f\x7f]", value):
        return None
    return value


def parse(document: str) -> GuestPage | None:
    """The posting on a guest fragment or a public job page; None when there is none."""
    if len(document or "") > MAX_DOCUMENT:
        return None
    page = _Page()
    try:
        page.feed(document or "")
        page.close()
    except (_TooDeep, AssertionError, ValueError, RecursionError):
        return None

    def first(key: str) -> str | None:
        for text, _ in page.found.get(key, []):
            if collapse(text):
                return collapse(text)
        return None

    title = first("title")
    raw = next((t for t, _ in page.found.get("description", []) if t.strip()), "")
    description = html_to_text(raw)[:MAX_DESCRIPTION].rstrip()
    if not title or not description:
        return None

    def short(text: str | None) -> str | None:
        return text[:MAX_FIELD].rstrip() if text else None

    flavors = [(collapse(t), loc) for t, loc in page.found.get("flavor", []) if collapse(t)]
    labels = [collapse(t) for t, _ in page.found.get("criteria_label", [])]
    values = [collapse(t) for t, _ in page.found.get("criteria_value", [])]
    return GuestPage(
        title=title[:300],
        description=description,
        company=short(first("company_link") or next((t for t, loc in flavors if not loc), None)),
        location=short(next((t for t, loc in flavors if loc), None)),
        salary=short(first("salary")),
        apply_url=_apply_url(page.apply_comment),
        # A label without its value (or the reverse) is dropped rather than paired by guess.
        criteria=(
            [(k[:80], v[:200]) for k, v in zip(labels, values, strict=True) if k and v]
            if len(labels) == len(values)
            else []
        ),
    )


def is_wall(document: str) -> bool:
    """Whether a page without a posting is a login wall or a bot challenge."""
    return bool(_WALL.search(document or ""))


def to_posting(job_id: str, page: GuestPage) -> Posting:
    """The posting as LinkedIn shows it, for when the original cannot be found.

    Location and employment type are the page's own structured values. What the page lists
    beside the description (criteria, the salary line) is appended to the stored text under
    a fixed header, verbatim, so a later extraction can quote it and the quote verifier
    decides what it states. Nothing is mapped here that the page does not spell out.
    """
    lines = [f"{label}: {value}" for label, value in page.criteria]
    if page.salary:
        lines.append(f"Salary: {page.salary}")
    text = page.description
    if lines:
        text += "\n\nListed on the LinkedIn page:\n" + "\n".join(lines)
    return Posting(
        source="linkedin",
        external_id=job_id,
        company=page.company,
        url=policy.linkedin_view_url(job_id),
        title=page.title,
        description_text=text,
        location=page.location,
        employment_type=norm_employment_type(page.criterion("Employment type")),
        provenance="linkedin_guest",
        raw={
            "title": page.title,
            "company": page.company,
            "location": page.location,
            "salary": page.salary,
            "apply_url": page.apply_url,
            "criteria": [list(c) for c in page.criteria],
        },  # fmt: skip
    )
