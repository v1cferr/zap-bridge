"""Sync the owner's career profile from the `career` scope of v1cferr/context.

Contract: one Markdown note per skill at knowledge/career/<skill>.md, YAML frontmatter with
the repository's base fields plus `skill` (lowercase kebab), `level`, `aliases`, `evidence`
and `status`. The notes are the source of truth; the table is a rebuildable copy.
"""

from __future__ import annotations

import json
import re
import sqlite3
from pathlib import Path

import yaml

from .config import Config
from .db import LEVELS
from .errors import NotFoundError
from .textutil import sha256, skill_key

_SKILL_RE = re.compile(r"[a-z0-9]+(-[a-z0-9]+)*")


# Why a note was left out of the profile. Fixed vocabulary: a note's own text never reaches
# the trusted output.
SKIP_REASONS = {
    "unreadable": "The note could not be read.",
    "bad_frontmatter": "The note has no valid YAML frontmatter.",
    "wrong_scope": "The note's scope is not career.",
    "bad_skill_key": "The skill is not a lowercase kebab key.",
    "file_name_mismatch": "The file is not named after its skill.",
    "bad_level": "The level is not one of the allowed values.",
    "bad_aliases": "The aliases are not a list of strings.",
    "duplicate_key": "Another note already uses this skill key.",
    "duplicate_alias": "An alias is already used by another note.",
}


class Skip(Exception):
    """A note that is left out of the profile, with a reason code."""


def read_frontmatter(path: Path) -> dict:
    try:
        text = path.read_text(encoding="utf-8")
    except (OSError, UnicodeError) as exc:
        raise Skip("unreadable") from exc
    parts = text.split("\n---", 1)
    if not text.startswith("---") or len(parts) != 2:
        raise Skip("bad_frontmatter")
    try:
        data = yaml.safe_load(parts[0][3:])
    except yaml.YAMLError as exc:
        raise Skip("bad_frontmatter") from exc
    if not isinstance(data, dict):
        raise Skip("bad_frontmatter")
    return data


def _parse(path: Path) -> dict | None:
    """One profile row, None for a note that is deliberately not part of the profile."""
    meta = read_frontmatter(path)
    if meta.get("scope") != "career":
        raise Skip("wrong_scope")
    if "skill" not in meta:
        return None  # a career note that is not a skill (an index, a plan)
    if meta.get("status") == "archived":
        return None
    skill, level = meta.get("skill"), meta.get("level")
    if not isinstance(skill, str) or not _SKILL_RE.fullmatch(skill) or skill_key(skill) != skill:
        raise Skip("bad_skill_key")
    if path.stem != skill:
        raise Skip("file_name_mismatch")
    if level not in LEVELS:
        raise Skip("bad_level")
    aliases = meta.get("aliases") or []
    if not isinstance(aliases, list) or not all(isinstance(a, str | int | float) for a in aliases):
        raise Skip("bad_aliases")
    evidence = meta.get("evidence")
    status = meta.get("status")
    return {
        "skill": skill,
        "level": level,
        "aliases": [str(a) for a in aliases],
        "evidence": str(evidence).strip() if evidence is not None else None,
        "title": str(meta.get("title") or skill),
        "source_note_id": str(meta["id"]) if meta.get("id") else None,
        "visibility": str(meta.get("visibility") or "private"),
        # The contract requires a status. A note without one is not confirmed: a draft.
        "status": status if status in ("draft", "active") else "draft",
        "note_path": path.name,
    }


def sync(conn: sqlite3.Connection, config: Config, now: str) -> dict:
    """Replace the profile with what the notes say now. Caller holds the transaction."""
    folder = config.context_path / config.career_subdir
    if not folder.is_dir():
        raise NotFoundError("profile_missing", detail={"folder": str(folder)})
    parsed: list[tuple[Path, dict]] = []
    skipped: list[dict] = []

    def skip(path: Path, reason: str) -> None:
        skipped.append({"note": path.name, "reason": reason, "message": SKIP_REASONS[reason]})

    for path in sorted(folder.glob("*.md")):
        if path.name.lower() == "readme.md":
            continue
        try:
            row = _parse(path)
        except Skip as exc:
            skip(path, str(exc))
            continue
        if row is not None:
            parsed.append((path, row))

    # Keys and aliases are unique, case-insensitively. A note's own key always wins over
    # another note's alias, whatever the file order.
    taken: dict[str, str] = {}
    rows: list[dict] = []
    for path, row in parsed:
        if row["skill"] in taken:
            skip(path, "duplicate_key")
            row["skill"] = None
        else:
            taken[row["skill"]] = path.name
    for path, row in parsed:
        if row["skill"] is None:
            continue
        aliases = {skill_key(a) for a in row["aliases"]} - {"", row["skill"]}
        if any(k in taken for k in aliases):
            del taken[row["skill"]]
            skip(path, "duplicate_alias")
            continue
        taken.update(dict.fromkeys(aliases, path.name))
        rows.append(row)

    conn.execute("DELETE FROM profile_skills")
    for row in rows:
        conn.execute(
            "INSERT INTO profile_skills (skill, level, aliases, evidence, title, source_note_id, "
            "visibility, status, note_path, synced_at) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
            (row["skill"], row["level"], json.dumps(row["aliases"], ensure_ascii=False),
             row["evidence"], row["title"], row["source_note_id"], row["visibility"],
             row["status"], row["note_path"], now),
        )  # fmt: skip
    return {
        "synced": len(rows),
        "drafts": sum(1 for r in rows if r["status"] == "draft"),
        "not_assessed": sum(1 for r in rows if r["level"] == "unknown"),
        "skipped": skipped,
        "profile_version": version(conn),
        "source": str(folder),
    }


def version(conn: sqlite3.Connection) -> str:
    rows = conn.execute(
        "SELECT skill, level, aliases, evidence, status FROM profile_skills ORDER BY skill"
    ).fetchall()
    return sha256(json.dumps([tuple(r) for r in rows], ensure_ascii=False))[:16]


def lookup(conn: sqlite3.Connection) -> dict[str, sqlite3.Row]:
    """Every skill key and alias key, pointing at its profile row."""
    table: dict[str, sqlite3.Row] = {}
    rows = conn.execute("SELECT * FROM profile_skills ORDER BY skill").fetchall()
    for row in rows:
        table[row["skill"]] = row
    for row in rows:
        for alias in json.loads(row["aliases"]):
            table.setdefault(skill_key(alias), row)
    return table
