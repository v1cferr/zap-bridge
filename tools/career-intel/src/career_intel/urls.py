"""Classify a job URL without fetching anything."""

from __future__ import annotations

import re
from dataclasses import dataclass
from urllib.parse import parse_qs, urlsplit

from . import policy


@dataclass
class JobUrl:
    kind: str  # linkedin | greenhouse | lever | ashby | page
    url: str
    org: str | None = None
    job_id: str | None = None
    region: str | None = None  # lever: "eu" for the EU instance
    short: str | None = None  # linkedin: the token of an lnkd.in short link


def classify(url: str) -> JobUrl:
    url = url.strip()
    if "://" not in url:
        url = "https://" + url
    try:
        parts = urlsplit(url)
        host = policy.normalize_host(parts.hostname or "")
    except ValueError:
        parts = urlsplit("https://invalid.invalid/")
        host = ""
    segs = [s for s in parts.path.split("/") if s]
    query = parse_qs(parts.query)

    if policy.is_denied_host(host):
        # A LinkedIn link is an identifier. Only the linkedin_guest source, when the owner
        # enabled it, turns the id into a request, and it builds that URL itself.
        job_id = short = None
        m = re.search(r"/jobs/view/(?:[^/?#]*?-)?(\d{6,})(?:[/?#]|$)", parts.path + "/")
        current = query.get("currentJobId", [""])[0]
        if m:
            job_id = m.group(1)
        elif current.isascii() and current.isdigit():
            job_id = current
        elif host == "lnkd.in" and len(segs) == 1 and policy.LNKD_TOKEN.fullmatch(segs[0]):
            short = segs[0]
        if job_id and not policy.LINKEDIN_JOB_ID.fullmatch(job_id):
            job_id = None
        return JobUrl("linkedin", url, job_id=job_id, short=short)

    if host in ("boards.greenhouse.io", "job-boards.greenhouse.io", "job-boards.eu.greenhouse.io"):
        if segs[:1] == ["embed"] and query.get("for") and query.get("token"):
            return JobUrl("greenhouse", url, org=query["for"][0], job_id=query["token"][0])
        if len(segs) >= 3 and segs[1] == "jobs" and segs[2].isdigit():
            return JobUrl("greenhouse", url, org=segs[0], job_id=segs[2])
        if segs:
            return JobUrl("greenhouse", url, org=segs[0])
    if host == "boards-api.greenhouse.io" and len(segs) >= 4 and segs[:2] == ["v1", "boards"]:
        job_id = segs[5 - 1] if len(segs) >= 5 and segs[3] == "jobs" else None
        return JobUrl("greenhouse", url, org=segs[2], job_id=job_id)

    if host in ("jobs.lever.co", "jobs.eu.lever.co") and segs:
        region = "eu" if ".eu." in host else None
        return JobUrl("lever", url, org=segs[0], job_id=segs[1] if len(segs) > 1 else None,
                      region=region)  # fmt: skip

    if host == "jobs.ashbyhq.com" and segs:
        return JobUrl("ashby", url, org=segs[0], job_id=segs[1] if len(segs) > 1 else None)

    return JobUrl("page", url)
