"""Lever Postings API: https://github.com/lever/postings-api"""

from __future__ import annotations

import json
from urllib.parse import quote

from ..errors import UpstreamError
from ..model import (
    Posting,
    guarded,
    iso_datetime,
    norm_currency,
    norm_employment_type,
    norm_period,
    norm_work_mode,
    number,
    objects,
)  # fmt: skip
from ..textutil import clean_text, html_to_text


def _base(region: str | None) -> str:
    return (
        "https://api.eu.lever.co/v0/postings"
        if region == "eu"
        else "https://api.lever.co/v0/postings"
    )


def board_url(org: str, region: str | None = None) -> str:
    return f"{_base(region)}/{quote(org, safe='')}?mode=json"


def job_url(org: str, job_id: str, region: str | None = None) -> str | None:
    return f"{_base(region)}/{quote(org, safe='')}/{quote(job_id, safe='')}"


def _posting(org: str, job: dict) -> Posting:
    cats = job.get("categories") if isinstance(job.get("categories"), dict) else {}
    parts = [job.get("descriptionPlain") or html_to_text(job.get("description") or "")]
    for block in objects(job.get("lists")):
        parts.append(str(block.get("text") or ""))
        parts.append(html_to_text(block.get("content") or ""))
    parts.append(job.get("additionalPlain") or html_to_text(job.get("additional") or ""))
    parts.append(job.get("salaryDescriptionPlain") or "")
    posting = Posting(
        source="lever",
        external_id=str(job["id"]),
        org=org,
        url=job.get("hostedUrl"),
        title=job.get("text"),
        description_text=clean_text("\n\n".join(p for p in parts if p and p.strip())),
        department=cats.get("team") or cats.get("department") or None,
        location=cats.get("location") or None,
        work_mode=norm_work_mode(job.get("workplaceType")),
        employment_type=norm_employment_type(cats.get("commitment")),
        published_at=iso_datetime(job.get("createdAt")),
        raw=job,
    )
    salary = job.get("salaryRange") if isinstance(job.get("salaryRange"), dict) else {}
    currency = norm_currency(salary.get("currency"))
    low, high = number(salary.get("min")), number(salary.get("max"))
    if currency and (low or high):
        posting.salary_min, posting.salary_max = low, high
        posting.salary_currency = currency
        posting.salary_period = norm_period(salary.get("interval"))
    return posting


def _load(body: str):  # noqa: ANN202
    try:
        return json.loads(body)
    except ValueError as exc:
        raise UpstreamError("malformed_response") from exc


def parse_board(org: str, body: str) -> list[Posting]:
    data = _load(body)
    if not isinstance(data, list):
        raise UpstreamError("malformed_response")
    return [p for j in objects(data) if j.get("id") and (p := guarded(_posting, org, j))]


def parse_job(org: str, job_id: str, body: str) -> Posting | None:
    data = _load(body)
    if not isinstance(data, dict) or not data.get("id"):
        return None
    posting = guarded(_posting, org, data)
    if posting is None:
        raise UpstreamError("malformed_response")
    return posting
