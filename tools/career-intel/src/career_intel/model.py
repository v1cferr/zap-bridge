"""The normalized posting every source produces, and the normalizers they share.

Normalizers only map values the source states explicitly. Anything else stays None, which
is stored as NULL and rendered as "not published".
"""

from __future__ import annotations

import math
import re
from collections.abc import Callable
from dataclasses import dataclass, field
from datetime import UTC, datetime
from typing import Any


@dataclass
class Posting:
    source: str
    external_id: str
    title: str
    description_text: str
    org: str | None = None
    company: str | None = None
    url: str | None = None
    department: str | None = None
    location: str | None = None
    work_mode: str | None = None
    employment_type: str | None = None
    salary_min: float | None = None
    salary_max: float | None = None
    salary_currency: str | None = None
    salary_period: str | None = None
    published_at: str | None = None
    provenance: str = "ats_api"
    raw: Any = field(default=None, repr=False)

    def __post_init__(self) -> None:
        """Enforce the shape whatever the source sent. Raises ValueError for an unusable one.

        A field of the wrong type becomes None (not published) rather than a stringified
        guess; a posting without an id, a title or a description is not a posting.
        """
        for name in ("external_id", "title", "description_text"):
            value = getattr(self, name)
            if not isinstance(value, str) or not value.strip():
                raise ValueError(f"posting has no usable {name}")
            setattr(self, name, value.strip())
        for name in ("org", "company", "url", "department", "location", "published_at"):
            value = getattr(self, name)
            setattr(self, name, value.strip() or None if isinstance(value, str) else None)
        self.salary_min, self.salary_max = number(self.salary_min), number(self.salary_max)

    def structured_fields(self) -> list[str]:
        """Fields the source itself stated, for the provenance table."""
        names = ["location", "work_mode", "employment_type", "salary_currency", "salary_period"]
        out = [n for n in names if getattr(self, n) is not None]
        if self.salary_min is not None or self.salary_max is not None:
            out.append("salary")
        return out


def _letters(value: Any) -> str:
    return re.sub(r"[^a-z]", "", str(value or "").lower())


def norm_work_mode(value: Any) -> str | None:
    return {"remote": "remote", "telecommute": "remote", "hybrid": "hybrid",
            "onsite": "onsite", "inoffice": "onsite"}.get(_letters(value))  # fmt: skip


def norm_employment_type(value: Any) -> str | None:
    return {
        "fulltime": "full_time", "parttime": "part_time", "contract": "contract",
        "contractor": "contract", "intern": "internship", "internship": "internship",
        "temporary": "temporary", "temp": "temporary",
    }.get(_letters(value))  # fmt: skip


def norm_period(value: Any) -> str | None:
    text = str(value or "").lower()
    for needle, period in (("year", "year"), ("annual", "year"), ("month", "month"),
                           ("week", "week"), ("day", "day"), ("hour", "hour")):  # fmt: skip
        if needle in text:
            return period
    return None


def norm_currency(value: Any) -> str | None:
    text = str(value or "").strip().upper()
    return text if re.fullmatch(r"[A-Z]{3}", text) else None


def number(value: Any) -> float | None:
    if isinstance(value, bool) or value is None:
        return None
    try:
        out = float(value)
    except (TypeError, ValueError):
        return None
    # NaN, infinity (a JSON 1e999) and non-positive values are "absent", never stored.
    return out if math.isfinite(out) and out > 0 else None


def dig(node: Any, *keys: str) -> Any:
    """Follow keys through nested objects; None as soon as the shape is not an object."""
    for key in keys:
        if not isinstance(node, dict):
            return None
        node = node.get(key)
    return node


def objects(node: Any) -> list[dict]:
    """The objects of a JSON array; anything else in it, or a non-array, is dropped."""
    return [item for item in node if isinstance(item, dict)] if isinstance(node, list) else []


class Listing(list):
    """The postings of one board answer, and how many of its entries could not be read."""

    skipped: int = 0


def listing(build: Callable[..., Posting | None], org: str, items: list,
            keep: Callable[[dict], bool] = lambda _: True) -> Listing:  # fmt: skip
    """Build every entry of a board array. An entry that is not an object, has no id or has
    an undocumented shape is counted in `skipped`, so the caller knows the listing is not
    the whole board."""
    out = Listing()
    for item in items:
        if not isinstance(item, dict) or not item.get("id"):
            out.skipped += 1
        elif keep(item):
            posting = guarded(build, org, item)
            if posting is None:
                out.skipped += 1
            else:
                out.append(posting)
    return out


def guarded(build: Callable[..., Posting | None], *args: Any) -> Posting | None:
    """Build one posting from untrusted JSON; None when its shape is not what was documented.

    Remote data can be anything. A malformed entry must cost that entry, not the command.
    """
    try:
        return build(*args)
    except (AttributeError, KeyError, IndexError, TypeError, ValueError, RecursionError):
        return None


def iso_datetime(value: Any) -> str | None:
    """Best-effort ISO 8601 UTC from epoch milliseconds or an ISO string. None when unsure."""
    if value is None or isinstance(value, bool):
        return None
    try:
        if isinstance(value, int | float):
            if value != value:
                return None
            moment = datetime.fromtimestamp(value / 1000 if value > 1e11 else value, tz=UTC)
        else:
            text = str(value).strip()
            if not text or text.lower() in ("nan", "nat", "none"):
                return None
            moment = datetime.fromisoformat(text.replace("Z", "+00:00"))
            if moment.tzinfo is None:
                moment = moment.replace(tzinfo=UTC)
    except (ValueError, OverflowError, OSError):
        return None
    return moment.astimezone(UTC).strftime("%Y-%m-%dT%H:%M:%SZ")
