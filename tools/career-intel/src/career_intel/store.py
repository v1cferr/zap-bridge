"""Persisting postings: upsert, dedup, priority tagging, board lifecycle."""

from __future__ import annotations

import json
import re
import sqlite3

from .config import Config
from .db import log_event
from .model import Posting
from .textutil import collapse, norm_name, sha256


def priority_role(config: Config, title: str) -> str | None:
    """First configured target-role category whose keyword appears in the title as a word."""
    folded = " " + norm_name(title) + " "
    for role, keywords in config.target_roles.items():
        for keyword in keywords:
            key = norm_name(keyword)
            if key and f" {key} " in folded:
                return role
    return None


def content_hash(company: str | None, title: str, description: str) -> str:
    return sha256("\x1f".join([norm_name(company or ""), norm_name(title), collapse(description)]))


def company_id(conn: sqlite3.Connection, posting: Posting, now: str) -> int | None:
    if posting.org and posting.source in ("greenhouse", "lever", "ashby"):
        row = conn.execute(
            "SELECT id, name FROM companies WHERE ats_kind = ? AND ats_org = ?",
            (posting.source, posting.org),
        ).fetchone()
        if row:
            # A real name (from the API or the sender) replaces a slug placeholder.
            if posting.company and norm_name(row["name"]) == norm_name(posting.org):
                clash = conn.execute(
                    "SELECT 1 FROM companies WHERE normalized_name = ? AND id != ?",
                    (norm_name(posting.company), row["id"]),
                ).fetchone()
                if not clash:
                    conn.execute(
                        "UPDATE companies SET name = ?, normalized_name = ? WHERE id = ?",
                        (posting.company, norm_name(posting.company), row["id"]),
                    )
            return row["id"]
    name = posting.company or posting.org
    if not name or not norm_name(name):
        return None
    ats = posting.source if posting.org else None
    row = conn.execute(
        "SELECT id, ats_kind FROM companies WHERE normalized_name = ?", (norm_name(name),)
    ).fetchone()
    if row:
        if ats and not row["ats_kind"]:
            conn.execute(
                "UPDATE companies SET ats_kind = ?, ats_org = ? WHERE id = ?",
                (ats, posting.org, row["id"]),
            )
        return row["id"]
    cur = conn.execute(
        "INSERT INTO companies (name, normalized_name, ats_kind, ats_org, created_at) "
        "VALUES (?, ?, ?, ?, ?)",
        (name, norm_name(name), ats, posting.org if ats else None, now),
    )
    return cur.lastrowid


def _find_duplicate(conn: sqlite3.Connection, job_id: int, posting: Posting, cid: int | None,
                    digest: str) -> int | None:  # fmt: skip
    """An older, non-duplicate job that is the same posting seen through another door."""
    row = conn.execute(
        "SELECT id FROM jobs WHERE content_hash = ? AND id != ? AND duplicate_of IS NULL "
        "ORDER BY id LIMIT 1",
        (digest, job_id),
    ).fetchone()
    if row:
        return row["id"]
    if cid is None:
        return None
    # Across sources only: one board legitimately lists the same title twice.
    for other in conn.execute(
        "SELECT id, title, location FROM jobs WHERE company_id = ? AND source != ? "
        "AND id != ? AND duplicate_of IS NULL ORDER BY id",
        (cid, posting.source, job_id),
    ):
        same_title = norm_name(other["title"]) == norm_name(posting.title)
        loc_a, loc_b = norm_name(other["location"] or ""), norm_name(posting.location or "")
        if same_title and (not loc_a or not loc_b or loc_a == loc_b):
            return other["id"]
    return None


_FIELDS = (
    "url", "title", "department", "location", "work_mode", "employment_type", "salary_min",
    "salary_max", "salary_currency", "salary_period", "published_at",
)  # fmt: skip


def upsert(conn: sqlite3.Connection, config: Config, posting: Posting, now: str) -> tuple[int, str]:
    """Store a posting. Returns (job id, 'new' | 'updated' | 'unchanged'). Caller holds the tx."""
    cid = company_id(conn, posting, now)
    digest = content_hash(posting.company or posting.org, posting.title, posting.description_text)
    raw = (
        json.dumps(posting.raw, ensure_ascii=False, default=str)
        if posting.raw is not None
        else None
    )
    role = priority_role(config, posting.title)
    existing = conn.execute(
        "SELECT id, content_hash FROM jobs WHERE source = ? AND external_id = ?",
        (posting.source, posting.external_id),
    ).fetchone()

    if existing and existing["content_hash"] == digest:
        conn.execute(
            "UPDATE jobs SET last_seen_at = ?, closed_at = NULL, priority_role = ? WHERE id = ?",
            (now, role, existing["id"]),
        )
        return existing["id"], "unchanged"

    values = [getattr(posting, f) for f in _FIELDS]
    if existing:
        job_id = existing["id"]
        # The text changed, so quotes verified against the old text no longer hold.
        conn.execute("DELETE FROM job_requirements WHERE job_id = ?", (job_id,))
        conn.execute("DELETE FROM job_field_evidence WHERE job_id = ?", (job_id,))
        conn.execute(
            f"UPDATE jobs SET {', '.join(f + ' = ?' for f in _FIELDS)}, seniority = NULL, "
            "company_id = ?, org = ?, description_text = ?, raw_json = ?, content_hash = ?, "
            "provenance = ?, priority_role = ?, last_seen_at = ?, closed_at = NULL, "
            "extracted_at = NULL WHERE id = ?",
            (*values, cid, posting.org, posting.description_text, raw, digest,
             posting.provenance, role, now, job_id),
        )  # fmt: skip
        log_event(conn, now, "job_changed", f"job {job_id}: content changed, extraction reset")
        status = "updated"
    else:
        cur = conn.execute(
            f"INSERT INTO jobs ({', '.join(_FIELDS)}, company_id, source, external_id, org, "
            "description_text, raw_json, content_hash, provenance, priority_role, "
            f"first_seen_at, last_seen_at) VALUES ({', '.join('?' * (len(_FIELDS) + 11))})",
            (*values, cid, posting.source, posting.external_id, posting.org,
             posting.description_text, raw, digest, posting.provenance, role, now, now),
        )  # fmt: skip
        job_id = cur.lastrowid
        status = "new"

    for name in posting.structured_fields():
        conn.execute(
            "INSERT OR REPLACE INTO job_field_evidence (job_id, field, origin) "
            "VALUES (?, ?, 'source')",
            (job_id, name),
        )
    dup = _find_duplicate(conn, job_id, posting, cid, digest)
    conn.execute("UPDATE jobs SET duplicate_of = ? WHERE id = ?", (dup, job_id))
    return job_id, status


def mark_closed(conn: sqlite3.Connection, source: str, org: str, seen_ids: set[str],
                now: str) -> int:  # fmt: skip
    """After a full board listing: stored postings that are gone from it are closed."""
    closed = 0
    for row in conn.execute(
        "SELECT id, external_id FROM jobs WHERE source = ? AND org = ? AND closed_at IS NULL",
        (source, org),
    ).fetchall():
        if row["external_id"] not in seen_ids:
            conn.execute("UPDATE jobs SET closed_at = ? WHERE id = ?", (now, row["id"]))
            closed += 1
    return closed


def link_ref(conn: sqlite3.Connection, kind: str, ref: str, job_id: int | None, now: str) -> None:
    conn.execute(
        "INSERT INTO job_refs (kind, ref, job_id, first_seen_at, last_seen_at) "
        "VALUES (?, ?, ?, ?, ?) ON CONFLICT (kind, ref) DO UPDATE SET "
        "last_seen_at = excluded.last_seen_at, job_id = coalesce(excluded.job_id, job_refs.job_id)",
        (kind, ref, job_id, now, now),
    )


def linkedin_ref(value: str) -> str:
    """Reduce a LinkedIn URL or id to the numeric job id. Never fetches."""
    from . import urls
    from .errors import UsageError

    value = value.strip()
    if re.fullmatch(r"\d{6,}", value):
        return value
    parsed = urls.classify(value)
    if parsed.kind != "linkedin" or not parsed.job_id:
        raise UsageError(f"no LinkedIn job id in {value!r}", "bad_linkedin_ref")
    return parsed.job_id
