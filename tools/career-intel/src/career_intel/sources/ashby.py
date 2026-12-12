"""Ashby public job posting API: https://developers.ashbyhq.com/docs/public-job-posting-api"""

from __future__ import annotations

import json
from urllib.parse import quote

from ..errors import UpstreamError
from ..model import (
    Posting,
    iso_datetime,
    norm_currency,
    norm_employment_type,
    norm_period,
    norm_work_mode,
    number,
)  # fmt: skip
from ..textutil import clean_text, html_to_text


def board_url(org: str, region: str | None = None) -> str:
    return (
        f"https://api.ashbyhq.com/posting-api/job-board/{quote(org, safe='')}"
        "?includeCompensation=true"
    )


def job_url(org: str, job_id: str, region: str | None = None) -> str | None:
    return None  # no single-posting endpoint: the board is fetched and filtered


def _posting(org: str, job: dict) -> Posting:
    comp = job.get("compensation") or {}
    text = job.get("descriptionPlain") or html_to_text(job.get("descriptionHtml") or "")
    summary = comp.get("compensationTierSummary")
    if summary and summary not in text:
        text = f"{text}\n\n{summary}"
    posting = Posting(
        source="ashby",
        external_id=str(job["id"]),
        org=org,
        url=job.get("jobUrl"),
        title=str(job.get("title") or "").strip(),
        description_text=clean_text(text),
        department=job.get("department") or job.get("team") or None,
        location=job.get("location") or None,
        work_mode=norm_work_mode(job.get("workplaceType")),
        employment_type=norm_employment_type(job.get("employmentType")),
        published_at=iso_datetime(job.get("publishedAt")),
        raw=job,
    )
    salaries = [
        c for c in comp.get("summaryComponents") or [] if c.get("compensationType") == "Salary"
    ]
    if len(salaries) == 1:
        low, high = number(salaries[0].get("minValue")), number(salaries[0].get("maxValue"))
        currency = norm_currency(salaries[0].get("currencyCode"))
        if currency and (low or high):
            posting.salary_min, posting.salary_max = low, high
            posting.salary_currency = currency
            posting.salary_period = norm_period(salaries[0].get("interval"))
    return posting


def parse_board(org: str, body: str) -> list[Posting]:
    try:
        data = json.loads(body)
    except ValueError as exc:
        raise UpstreamError(f"Ashby returned invalid JSON: {exc}") from exc
    if not isinstance(data, dict):
        raise UpstreamError("Ashby returned an unexpected shape")
    return [
        _posting(org, j)
        for j in data.get("jobs") or []
        if isinstance(j, dict) and j.get("id") and j.get("isListed", True)
    ]


def parse_job(org: str, job_id: str, body: str) -> Posting | None:
    for posting in parse_board(org, body):
        if posting.external_id == job_id:
            return posting
    return None
