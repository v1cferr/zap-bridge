"""Optional JobSpy source, Indeed and Glassdoor only, off unless the config enables it.

JobSpy scrapes those two sites outside their terms; the owner accepted that trade-off for
them and only for them. Its LinkedIn backend (and every other one) is unreachable from
here: the site list is intersected with a hard-coded pair, and no credential, cookie or
proxy is ever passed.
"""

from __future__ import annotations

import importlib
from typing import Any

from ..config import JOBSPY_ALLOWED_SITES, Config
from ..errors import PolicyError, UpstreamError, UsageError
from ..model import Posting, iso_datetime, norm_currency, norm_employment_type, norm_period, number
from ..textutil import clean_text


def _clean(value: Any) -> Any:
    """pandas uses NaN/NaT for missing cells; treat them as absent."""
    if value is None or value != value:
        return None
    text = str(value).strip()
    return None if text in ("", "nan", "NaN", "NaT", "None") else value


def check_site(config: Config, site: str) -> str:
    site = site.lower().strip()
    if site not in JOBSPY_ALLOWED_SITES:
        raise PolicyError(
            f"JobSpy site {site!r} is refused: only {', '.join(JOBSPY_ALLOWED_SITES)} are "
            "permitted, and LinkedIn never is.",
            "jobspy_site_refused",
        )
    if not config.jobspy_enabled:
        raise PolicyError(
            "JobSpy is disabled. The owner enables it with [jobspy] enabled = true.",
            "jobspy_disabled",
        )
    if site not in config.jobspy_sites:
        raise PolicyError(f"JobSpy site {site!r} is not enabled in the config", "jobspy_disabled")
    return site


def search(config: Config, site: str, query: str, location: str | None, results: int,
           hours_old: int | None) -> list[Posting]:  # fmt: skip
    site = check_site(config, site)
    try:
        jobspy = importlib.import_module("jobspy")
    except ImportError as exc:
        raise UsageError(
            "JobSpy is enabled but not installed: build the package with withJobSpy = true",
            "jobspy_missing",
        ) from exc
    try:
        frame = jobspy.scrape_jobs(
            site_name=[site],
            search_term=query,
            location=location,
            results_wanted=max(1, min(results, 50)),
            hours_old=hours_old,
            country_indeed=config.jobspy_country,
            description_format="markdown",
            verbose=0,
        )
    except Exception as exc:  # noqa: BLE001 - third-party scraper: any failure is upstream
        raise UpstreamError(f"JobSpy failed on {site}: {exc}", "jobspy_failed") from exc

    out: list[Posting] = []
    for row in frame.to_dict("records"):
        row = {k: _clean(v) for k, v in row.items()}
        # Defense in depth: drop anything that is not the site that was asked for.
        if str(row.get("site") or "").lower() != site:
            continue
        title, description = row.get("title"), row.get("description")
        if not (row.get("id") and title and description):
            continue
        posting = Posting(
            source=site,
            external_id=str(row["id"]),
            company=str(row["company"]) if row.get("company") else None,
            url=row.get("job_url"),
            title=str(title).strip(),
            description_text=clean_text(str(description)),
            location=str(row["location"]) if row.get("location") else None,
            employment_type=norm_employment_type(row.get("job_type")),
            published_at=iso_datetime(row.get("date_posted")),
            provenance="jobspy",
            raw={
                k: (v if isinstance(v, str | int | float | bool) else str(v))
                for k, v in row.items()
                if v is not None
            },  # fmt: skip
        )
        # JobSpy can also guess a salary by parsing the description. Only the site's own
        # structured value counts as published here.
        if row.get("salary_source") == "direct_data":
            low, high = number(row.get("min_amount")), number(row.get("max_amount"))
            currency = norm_currency(row.get("currency"))
            if currency and (low or high):
                posting.salary_min, posting.salary_max = low, high
                posting.salary_currency = currency
                posting.salary_period = norm_period(
                    {"yearly": "year", "monthly": "month", "weekly": "week", "daily": "day",
                     "hourly": "hour"}.get(str(row.get("interval") or "").lower())
                )  # fmt: skip
        out.append(posting)
    return out
