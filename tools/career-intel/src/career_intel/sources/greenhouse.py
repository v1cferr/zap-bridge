"""Greenhouse Job Board API: https://developers.greenhouse.io/job-board.html"""

from __future__ import annotations

import html
import json
from urllib.parse import quote

from ..errors import UpstreamError
from ..model import (
    Posting,
    dig,
    guarded,
    iso_datetime,
    norm_currency,
    norm_period,
    number,
    objects,
)
from ..textutil import html_to_text

BASE = "https://boards-api.greenhouse.io/v1/boards"


def board_url(org: str, region: str | None = None) -> str:
    return f"{BASE}/{quote(org, safe='')}/jobs?content=true&pay_transparency=true"


def job_url(org: str, job_id: str, region: str | None = None) -> str | None:
    return f"{BASE}/{quote(org, safe='')}/jobs/{quote(job_id, safe='')}?pay_transparency=true"


def _posting(org: str, job: dict) -> Posting:
    departments = [
        d["name"] for d in objects(job.get("departments")) if isinstance(d.get("name"), str)
    ]
    posting = Posting(
        source="greenhouse",
        external_id=str(job["id"]),
        org=org,
        company=job.get("company_name") or None,
        url=job.get("absolute_url"),
        title=job.get("title"),
        # `content` is HTML that was itself HTML-escaped.
        description_text=html_to_text(html.unescape(job.get("content") or "")),
        department=", ".join(departments) or None,
        location=dig(job, "location", "name"),
        published_at=iso_datetime(job.get("first_published") or job.get("updated_at")),
        raw=job,
    )
    # Greenhouse repeats the range once per location. When every entry states the same
    # amounts it is one published range; differing ranges are left to the grounded
    # extraction, which must quote the description.
    ranges = objects(job.get("pay_input_ranges"))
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
        raise UpstreamError("malformed_response") from exc
    if not isinstance(data, dict):
        raise UpstreamError("malformed_response")
    return data


def parse_board(org: str, body: str) -> list[Posting]:
    jobs = _load(body).get("jobs")
    if not isinstance(jobs, list):
        raise UpstreamError("malformed_response")
    return [p for j in objects(jobs) if j.get("id") and (p := guarded(_posting, org, j))]


def parse_job(org: str, job_id: str, body: str) -> Posting | None:
    data = _load(body)
    if not data.get("id"):
        return None
    posting = guarded(_posting, org, data)
    if posting is None:
        raise UpstreamError("malformed_response")
    return posting
