"""The normalized posting every source produces, and the normalizers they share.

Normalizers only map values the source states explicitly. Anything else stays None, which
is stored as NULL and rendered as "not published".
"""

from __future__ import annotations

import re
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
    return out if out == out and out > 0 else None  # NaN and non-positive are "absent"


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
