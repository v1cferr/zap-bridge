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


def read_frontmatter(path: Path) -> dict:
    text = path.read_text(encoding="utf-8")
    if not text.startswith("---"):
        raise ValueError("no YAML frontmatter")
    parts = text.split("\n---", 1)
    if len(parts) != 2:
        raise ValueError("unterminated frontmatter")
    data = yaml.safe_load(parts[0][3:])
    if not isinstance(data, dict):
        raise ValueError("frontmatter is not a mapping")
    return data


def _parse(path: Path) -> dict | None:
    """One profile row, None for a note that is deliberately not part of the profile."""
    meta = read_frontmatter(path)
    if meta.get("scope") != "career":
        raise ValueError(f"scope is {meta.get('scope')!r}, expected 'career'")
    if "skill" not in meta:
        return None  # a career note that is not a skill (an index, a plan)
    if meta.get("status") == "archived":
        return None
    skill, level = meta.get("skill"), meta.get("level")
    if not isinstance(skill, str) or not _SKILL_RE.fullmatch(skill):
        raise ValueError(f"skill {skill!r} is not a lowercase kebab key")
    if level not in LEVELS:
        raise ValueError(f"level {level!r} is not one of {', '.join(LEVELS)}")
    aliases = meta.get("aliases") or []
    if not isinstance(aliases, list) or not all(isinstance(a, str | int | float) for a in aliases):
        raise ValueError("aliases must be a list of strings")
    evidence = meta.get("evidence")
    return {
        "skill": skill,
        "level": level,
        "aliases": [str(a) for a in aliases],
        "evidence": str(evidence).strip() if evidence is not None else None,
        "title": str(meta.get("title") or skill),
        "source_note_id": str(meta["id"]) if meta.get("id") else None,
        "visibility": str(meta.get("visibility") or "private"),
        "status": str(meta.get("status") or "active"),
        "note_path": path.name,
    }


def sync(conn: sqlite3.Connection, config: Config, now: str) -> dict:
    """Replace the profile with what the notes say now. Caller holds the transaction."""
    folder = config.context_path / config.career_subdir
    if not folder.is_dir():
        raise NotFoundError(
            f"career notes folder {folder} does not exist. Check profile.context_path in the "
            "config and that the checkout has the career scope.",
            "profile_missing",
        )
    parsed: list[tuple[Path, dict]] = []
    skipped: list[dict] = []
    for path in sorted(folder.glob("*.md")):
        if path.name.lower() == "readme.md":
            continue
        try:
            row = _parse(path)
        except (ValueError, OSError, yaml.YAMLError) as exc:
            skipped.append({"note": path.name, "reason": str(exc).splitlines()[0][:200]})
            continue
        if row is not None:
            parsed.append((path, row))

    # Keys and aliases are unique, case-insensitively. A note's own key always wins over
    # another note's alias, whatever the file order.
    taken: dict[str, str] = {}
    rows: list[dict] = []
    for path, row in parsed:
        if row["skill"] in taken:
            skipped.append(
                {
                    "note": path.name,
                    "reason": f"key {row['skill']!r} already used by {taken[row['skill']]}",
                }
            )
            row["skill"] = None
        else:
            taken[row["skill"]] = path.name
    for path, row in parsed:
        if row["skill"] is None:
            continue
        aliases = {skill_key(a) for a in row["aliases"]} - {"", row["skill"]}
        clash = sorted(k for k in aliases if k in taken)
        if clash:
            del taken[row["skill"]]
            skipped.append(
                {
                    "note": path.name,
                    "reason": f"alias {clash[0]!r} already used by {taken[clash[0]]}",
                }
            )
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
