"""SQLite store: one career.db under a 0700 state directory."""

from __future__ import annotations

import contextlib
import os
import sqlite3
from collections.abc import Iterator
from pathlib import Path

SCHEMA_VERSION = 3

WORK_MODES = ("remote", "hybrid", "onsite")
EMPLOYMENT_TYPES = ("full_time", "part_time", "contract", "internship", "temporary")
SENIORITIES = (
    "intern", "junior", "mid", "senior", "staff", "principal", "lead", "manager", "director",
)  # fmt: skip
SALARY_PERIODS = ("hour", "day", "week", "month", "year")
REQUIREMENT_KINDS = ("required", "nice_to_have", "technology")
PROVENANCES = ("ats_api", "jsonld", "sender_paste", "screenshot", "jobspy", "linkedin_guest")
# `unknown` is a note the owner has not assessed yet: it says nothing about the skill.
LEVELS = ("unknown", "none", "learning", "working", "strong", "expert")


def _in(values: tuple[str, ...]) -> str:
    return ", ".join(f"'{v}'" for v in values)


SCHEMA = f"""
CREATE TABLE companies (
    id INTEGER PRIMARY KEY,
    name TEXT NOT NULL,
    normalized_name TEXT NOT NULL UNIQUE,
    ats_kind TEXT,
    ats_org TEXT,
    created_at TEXT NOT NULL
);
CREATE INDEX companies_ats ON companies (ats_kind, ats_org);

CREATE TABLE jobs (
    id INTEGER PRIMARY KEY,
    company_id INTEGER REFERENCES companies (id),
    source TEXT NOT NULL,           -- greenhouse|lever|ashby|jsonld|manual|indeed|glassdoor|linkedin
    external_id TEXT NOT NULL,
    org TEXT,                       -- ATS board slug, when the source has one
    url TEXT,
    title TEXT NOT NULL,
    department TEXT,
    location TEXT,
    work_mode TEXT CHECK (work_mode IN ({_in(WORK_MODES)})),
    seniority TEXT CHECK (seniority IN ({_in(SENIORITIES)})),
    employment_type TEXT CHECK (employment_type IN ({_in(EMPLOYMENT_TYPES)})),
    salary_min REAL,                -- NULL means "not published", never estimated
    salary_max REAL,
    salary_currency TEXT,
    salary_period TEXT CHECK (salary_period IN ({_in(SALARY_PERIODS)})),
    description_text TEXT NOT NULL, -- plain text; the grounding source for every quote
    raw_json TEXT,                  -- the source's verbatim answer
    content_hash TEXT NOT NULL,
    provenance TEXT NOT NULL CHECK (provenance IN ({_in(PROVENANCES)})),
    priority_role TEXT,             -- configured target-role category matched by the title
    duplicate_of INTEGER REFERENCES jobs (id),
    published_at TEXT,
    first_seen_at TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    closed_at TEXT,
    extracted_at TEXT,
    UNIQUE (source, external_id)
);
CREATE INDEX jobs_company ON jobs (company_id);
CREATE INDEX jobs_hash ON jobs (content_hash);

-- Where each normalized field came from: the source's structured data or a verified quote.
CREATE TABLE job_field_evidence (
    job_id INTEGER NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    field TEXT NOT NULL,
    origin TEXT NOT NULL CHECK (origin IN ('source', 'extraction')),
    quote TEXT,
    PRIMARY KEY (job_id, field)
);

CREATE TABLE job_requirements (
    id INTEGER PRIMARY KEY,
    job_id INTEGER NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    kind TEXT NOT NULL CHECK (kind IN ({_in(REQUIREMENT_KINDS)})),
    quote TEXT NOT NULL,            -- verbatim from description_text
    quote_start INTEGER NOT NULL,   -- offsets into the whitespace-collapsed description
    quote_end INTEGER NOT NULL,
    normalized_skill TEXT           -- proposed mapping to a skill key; NULL when unmapped
);
CREATE INDEX job_requirements_job ON job_requirements (job_id);

-- References that are identifiers only (a LinkedIn job id), resolved elsewhere or not at all.
CREATE TABLE job_refs (
    kind TEXT NOT NULL,
    ref TEXT NOT NULL,
    job_id INTEGER REFERENCES jobs (id) ON DELETE SET NULL,
    first_seen_at TEXT NOT NULL,
    last_seen_at TEXT NOT NULL,
    PRIMARY KEY (kind, ref)
);

CREATE TABLE profile_skills (
    skill TEXT PRIMARY KEY,
    level TEXT NOT NULL CHECK (level IN ({_in(LEVELS)})),
    aliases TEXT NOT NULL,          -- JSON list
    evidence TEXT,
    title TEXT,
    source_note_id TEXT,
    visibility TEXT,
    status TEXT,                    -- draft means the owner has not confirmed the note yet
    note_path TEXT,
    synced_at TEXT NOT NULL
);

CREATE TABLE matches (
    id INTEGER PRIMARY KEY,
    job_id INTEGER NOT NULL REFERENCES jobs (id) ON DELETE CASCADE,
    profile_version TEXT NOT NULL,
    score REAL,                     -- over the skills the profile knows; NULL when none
    coverage REAL,                  -- weight share of the job's skills the profile knows
    computed_at TEXT NOT NULL
);
CREATE TABLE match_evidence (
    id INTEGER PRIMARY KEY,
    match_id INTEGER NOT NULL REFERENCES matches (id) ON DELETE CASCADE,
    skill TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('have', 'partial', 'gap', 'unknown')),
    kind TEXT NOT NULL,
    weight REAL NOT NULL,
    job_quote TEXT NOT NULL,
    profile_level TEXT,
    profile_evidence TEXT,
    confirmed INTEGER,              -- 0 when the profile note is still a draft
    source_note_id TEXT
);

CREATE TABLE fetch_cache (
    url TEXT PRIMARY KEY,
    final_url TEXT NOT NULL,
    status INTEGER NOT NULL,
    etag TEXT,
    body BLOB,
    content_hash TEXT,
    fetched_at REAL NOT NULL,
    ttl_s INTEGER NOT NULL
);
CREATE TABLE host_state (
    host TEXT PRIMARY KEY,
    next_slot REAL NOT NULL,        -- earliest time the next request to this host may start
    blocked_until REAL,             -- cooldown after a block signal; no request before it
    day TEXT,                       -- UTC day that day_count belongs to
    day_count INTEGER NOT NULL DEFAULT 0  -- requests made that day, for a daily cap
);
CREATE TABLE events (
    id INTEGER PRIMARY KEY,
    at TEXT NOT NULL,
    kind TEXT NOT NULL,
    detail TEXT
);

CREATE VIEW v_jobs_all AS
SELECT j.*, c.name AS company FROM jobs j LEFT JOIN companies c ON c.id = j.company_id;

-- Trend views count each posting once: cross-source duplicates are left out.
CREATE VIEW v_jobs AS
SELECT j.*, c.name AS company,
       substr(coalesce(j.published_at, j.first_seen_at), 1, 7) AS month
FROM jobs j LEFT JOIN companies c ON c.id = j.company_id
WHERE j.duplicate_of IS NULL;

CREATE VIEW v_role_monthly AS
SELECT month, coalesce(priority_role, 'other') AS role, count(*) AS postings
FROM v_jobs GROUP BY month, coalesce(priority_role, 'other');

CREATE VIEW v_work_mode_monthly AS
SELECT month, coalesce(work_mode, 'not published') AS work_mode, count(*) AS postings
FROM v_jobs GROUP BY month, coalesce(work_mode, 'not published');
"""


def connect(path: Path) -> sqlite3.Connection:
    """Open (and create) the database. Directory 0700, file 0600."""
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    with contextlib.suppress(OSError):
        os.chmod(path.parent, 0o700)
    conn = sqlite3.connect(path, timeout=30, isolation_level=None)
    conn.row_factory = sqlite3.Row
    conn.execute("PRAGMA journal_mode = WAL")
    conn.execute("PRAGMA foreign_keys = ON")
    conn.execute("PRAGMA busy_timeout = 30000")
    with contextlib.suppress(OSError):
        os.chmod(path, 0o600)
    if conn.execute("PRAGMA user_version").fetchone()[0] == 0:
        with tx(conn):
            # Re-check under the write lock: another run may have created it meanwhile.
            if conn.execute("PRAGMA user_version").fetchone()[0] == 0:
                for statement in SCHEMA.split(";\n"):
                    if statement.strip():
                        conn.execute(statement)
                conn.execute(f"PRAGMA user_version = {SCHEMA_VERSION}")
    if conn.execute("PRAGMA user_version").fetchone()[0] == 1:
        _migrate_1_to_2(conn)
    if conn.execute("PRAGMA user_version").fetchone()[0] == 2:
        _migrate_2_to_3(conn)
    version = conn.execute("PRAGMA user_version").fetchone()[0]
    if version != SCHEMA_VERSION:
        raise RuntimeError(f"career.db has schema {version}, this build expects {SCHEMA_VERSION}")
    return conn


def _migrate_1_to_2(conn: sqlite3.Connection) -> None:
    """Version 2 adds the profile level `unknown` and drops the unwindowed trend views.

    profile_skills is a copy of the notes, so it is rebuilt empty and the next
    `sync-profile` fills it.
    """
    create = next(s for s in SCHEMA.split(";\n") if "CREATE TABLE profile_skills" in s)
    with tx(conn):
        if conn.execute("PRAGMA user_version").fetchone()[0] == 1:
            conn.execute("DROP TABLE profile_skills")
            conn.execute(create)
            # Views that ignored the --months window; trends now queries v_jobs directly.
            for view in ("v_skill_demand_monthly", "v_salary_published", "v_company_activity",
                         "v_posting_lifetime"):  # fmt: skip
                conn.execute(f"DROP VIEW IF EXISTS {view}")
            conn.execute("PRAGMA user_version = 2")


def _migrate_2_to_3(conn: sqlite3.Connection) -> None:
    """Version 3 adds the provenance `linkedin_guest` and per-host cooldown and daily count.

    A CHECK constraint cannot be altered, so `jobs` is rebuilt the way SQLite documents it:
    foreign keys off, copy into a new table, drop, rename, then indexes and views again.
    """
    statements = [s.strip() for s in SCHEMA.split(";\n") if s.strip()]
    create = next(s for s in statements if s.startswith("CREATE TABLE jobs "))
    # A statement may open with a comment line, so these are searched, not prefix-matched.
    after = [s for s in statements if "CREATE INDEX jobs_" in s or "CREATE VIEW " in s]
    columns = ", ".join(r["name"] for r in conn.execute("PRAGMA table_info(jobs)"))
    views = [r["name"] for r in conn.execute("SELECT name FROM sqlite_master WHERE type = 'view'")]
    conn.execute("PRAGMA foreign_keys = OFF")
    try:
        with tx(conn):
            if conn.execute("PRAGMA user_version").fetchone()[0] != 2:
                return
            for view in views:
                conn.execute(f"DROP VIEW {view}")
            conn.execute(create.replace("CREATE TABLE jobs ", "CREATE TABLE jobs_v3 ", 1))
            conn.execute(f"INSERT INTO jobs_v3 ({columns}) SELECT {columns} FROM jobs")
            conn.execute("DROP TABLE jobs")
            conn.execute("ALTER TABLE jobs_v3 RENAME TO jobs")
            for statement in after:
                conn.execute(statement)
            have = {r["name"] for r in conn.execute("PRAGMA table_info(host_state)")}
            for name, kind in (("blocked_until", "REAL"), ("day", "TEXT"),
                               ("day_count", "INTEGER NOT NULL DEFAULT 0")):  # fmt: skip
                if name not in have:
                    conn.execute(f"ALTER TABLE host_state ADD COLUMN {name} {kind}")
            if conn.execute("PRAGMA foreign_key_check").fetchone():
                raise RuntimeError("career.db: foreign keys broken by the schema 3 migration")
            conn.execute("PRAGMA user_version = 3")
    finally:
        conn.execute("PRAGMA foreign_keys = ON")


@contextlib.contextmanager
def tx(conn: sqlite3.Connection) -> Iterator[sqlite3.Connection]:
    """Write transaction. IMMEDIATE so two CLI runs serialize instead of deadlocking."""
    if conn.in_transaction:
        yield conn
        return
    conn.execute("BEGIN IMMEDIATE")
    try:
        yield conn
    except BaseException:
        if conn.in_transaction:
            conn.execute("ROLLBACK")
        raise
    else:
        if conn.in_transaction:
            conn.execute("COMMIT")


# Housekeeping bounds. The cache is a convenience and the event log a diagnostic aid:
# neither is a record, so both stay small.
EVENTS_KEEP = 5000
CACHE_KEEP_S = 7 * 86400  # an expired body stays this long, for ETag revalidation
CACHE_MAX_ROWS = 300
CACHE_MAX_BYTES = 64 * 1024 * 1024


def log_event(conn: sqlite3.Connection, at: str, kind: str, detail: str = "") -> None:
    cursor = conn.execute(
        "INSERT INTO events (at, kind, detail) VALUES (?, ?, ?)", (at, kind, detail[:2000])
    )
    conn.execute("DELETE FROM events WHERE id <= ?", ((cursor.lastrowid or 0) - EVENTS_KEEP,))


# A linkedin_guest answer is kept for good (one request per job id, ever), so it is outside
# the caps. The daily cap on that source bounds how fast these rows can grow.
KEPT_URLS = ("https://www.linkedin.com/jobs%", "https://lnkd.in/%")
_NOT_KEPT = " AND ".join("url NOT LIKE ?" for _ in KEPT_URLS)


def prune_cache(conn: sqlite3.Connection, now: float) -> None:
    """Drop cached answers that are old, then the oldest ones beyond the row and size caps."""
    conn.execute(
        "DELETE FROM fetch_cache WHERE fetched_at + max(ttl_s, ?) < ?", (CACHE_KEEP_S, now)
    )
    conn.execute(
        "DELETE FROM fetch_cache WHERE url IN (SELECT url FROM fetch_cache "
        f"WHERE {_NOT_KEPT} ORDER BY fetched_at DESC, url LIMIT -1 OFFSET ?)",
        (*KEPT_URLS, CACHE_MAX_ROWS),
    )
    total = 0
    for row in conn.execute(
        f"SELECT url, length(body) AS size FROM fetch_cache WHERE {_NOT_KEPT} "
        "ORDER BY fetched_at DESC, url",
        KEPT_URLS,
    ).fetchall():
        total += row["size"] or 0
        if total > CACHE_MAX_BYTES:
            conn.execute("DELETE FROM fetch_cache WHERE url = ?", (row["url"],))
