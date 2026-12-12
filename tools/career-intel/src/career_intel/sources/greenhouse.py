"""Greenhouse Job Board API: https://developers.greenhouse.io/job-board.html"""

from __future__ import annotations

import html
import json
from urllib.parse import quote

from ..errors import UpstreamError
from ..model import Posting, iso_datetime, norm_currency, norm_period, number
from ..textutil import html_to_text

BASE = "https://boards-api.greenhouse.io/v1/boards"


def board_url(org: str, region: str | None = None) -> str:
    return f"{BASE}/{quote(org, safe='')}/jobs?content=true&pay_transparency=true"


def job_url(org: str, job_id: str, region: str | None = None) -> str | None:
    return f"{BASE}/{quote(org, safe='')}/jobs/{quote(job_id, safe='')}?pay_transparency=true"


def _posting(org: str, job: dict) -> Posting:
    departments = [d.get("name") for d in job.get("departments") or [] if d.get("name")]
    posting = Posting(
        source="greenhouse",
        external_id=str(job["id"]),
        org=org,
        company=job.get("company_name") or None,
        url=job.get("absolute_url"),
        title=str(job.get("title") or "").strip(),
        # `content` is HTML that was itself HTML-escaped.
        description_text=html_to_text(html.unescape(job.get("content") or "")),
        department=", ".join(departments) or None,
        location=((job.get("location") or {}).get("name") or "").strip() or None,
        published_at=iso_datetime(job.get("first_published") or job.get("updated_at")),
        raw=job,
    )
    # Greenhouse repeats the range once per location. When every entry states the same
    # amounts it is one published range; differing ranges are left to the grounded
    # extraction, which must quote the description.
    ranges = job.get("pay_input_ranges") or []
    distinct = {(r.get("min_cents"), r.get("max_cents"), r.get("currency_type")) for r in ranges}
    if len(distinct) == 1:
        low, high = number(ranges[0].get("min_cents")), number(ranges[0].get("max_cents"))
        currency = norm_currency(ranges[0].get("currency_type"))
        if currency and (low or high):
            posting.salary_min = low / 100 if low else None
            posting.salary_max = high / 100 if high else None
            posting.salary_currency = currency
            periods = {norm_period(r.get("title")) for r in ranges}
            posting.salary_period = periods.pop() if len(periods) == 1 else None
    return posting


def _load(body: str) -> dict:
    try:
        data = json.loads(body)
    except ValueError as exc:
        raise UpstreamError(f"Greenhouse returned invalid JSON: {exc}") from exc
    if not isinstance(data, dict):
        raise UpstreamError("Greenhouse returned an unexpected shape")
    return data


def parse_board(org: str, body: str) -> list[Posting]:
    return [_posting(org, j) for j in _load(body).get("jobs") or [] if j.get("id")]


def parse_job(org: str, job_id: str, body: str) -> Posting | None:
    data = _load(body)
    return _posting(org, data) if data.get("id") else None
