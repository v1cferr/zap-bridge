"""Deterministic, explainable job-profile score.

The arithmetic lives here and only here. The LLM contributes the grounded requirement list
(which skill a quoted requirement maps to); it never produces or adjusts a number.
"""

from __future__ import annotations

import sqlite3

from . import profile
from .config import Config
from .errors import NotFoundError

LEVEL_SCORE = {"none": 0.0, "learning": 0.35, "working": 0.7, "strong": 0.9, "expert": 1.0}


def status_for(level: str | None) -> str:
    if level is None:
        return "unknown"  # absent from the profile: not a claim that the owner lacks it
    score = LEVEL_SCORE[level]
    return "have" if score >= 0.7 else "partial" if score > 0 else "gap"


def compute(conn: sqlite3.Connection, config: Config, job_id: int, now: str,
            audience: str = "group") -> dict:  # fmt: skip
    """Score one job and persist the result. Caller holds the transaction."""
    job = conn.execute("SELECT id, extracted_at FROM jobs WHERE id = ?", (job_id,)).fetchone()
    if not job:
        raise NotFoundError(f"no job with id {job_id}")
    table = profile.lookup(conn)
    reqs = conn.execute(
        "SELECT kind, quote, normalized_skill FROM job_requirements WHERE job_id = ? ORDER BY id",
        (job_id,),
    ).fetchall()

    skills: dict[str, dict] = {}
    unmapped: list[dict] = []
    for req in reqs:
        if not req["normalized_skill"]:
            unmapped.append({"kind": req["kind"], "quote": req["quote"]})
            continue
        row = table.get(req["normalized_skill"])
        key = row["skill"] if row else req["normalized_skill"]
        weight = config.weights.get(req["kind"], 1.0)
        entry = skills.setdefault(
            key, {"skill": key, "kind": req["kind"], "weight": weight, "job_quotes": [], "row": row}
        )
        if weight > entry["weight"]:
            entry["weight"], entry["kind"] = weight, req["kind"]
        if req["quote"] not in entry["job_quotes"]:
            entry["job_quotes"].append(req["quote"])

    total = sum(e["weight"] for e in skills.values())
    known = [e for e in skills.values() if e["row"] is not None]
    known_weight = sum(e["weight"] for e in known)
    earned = sum(e["weight"] * LEVEL_SCORE[e["row"]["level"]] for e in known)
    score = round(100 * earned / known_weight, 1) if known_weight else None
    coverage = round(known_weight / total, 3) if total else None
    version = profile.version(conn)

    conn.execute("DELETE FROM matches WHERE job_id = ?", (job_id,))
    match_id = conn.execute(
        "INSERT INTO matches (job_id, profile_version, score, coverage, computed_at) "
        "VALUES (?, ?, ?, ?, ?)",
        (job_id, version, score, coverage, now),
    ).lastrowid

    evidence: list[dict] = []
    order = {"gap": 0, "unknown": 1, "partial": 2, "have": 3}
    for entry in sorted(skills.values(), key=lambda e: (-e["weight"], e["skill"])):
        row = entry.pop("row")
        level = row["level"] if row else None
        status = status_for(level)
        confirmed = (row["status"] != "draft") if row else None
        conn.execute(
            "INSERT INTO match_evidence (match_id, skill, status, kind, weight, job_quote, "
            "profile_level, profile_evidence, confirmed, source_note_id) "
            "VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)",
            (match_id, entry["skill"], status, entry["kind"], entry["weight"],
             "\n".join(entry["job_quotes"]), level, row["evidence"] if row else None,
             None if confirmed is None else int(confirmed), row["source_note_id"] if row else None),
        )  # fmt: skip
        shareable = bool(row) and (
            audience == "owner" or row["visibility"] in config.share_visibility
        )
        evidence.append(
            {
                **entry,
                "status": status,
                "profile_level": level,
                "profile_confirmed": confirmed,
                "profile_evidence": row["evidence"] if shareable else None,
                "profile_evidence_withheld": bool(row) and not shareable and bool(row["evidence"]),
                "source_note_id": row["source_note_id"] if row else None,
            }
        )
    evidence.sort(key=lambda e: (order[e["status"]], -e["weight"], e["skill"]))

    notes = []
    if not reqs:
        notes.append("No requirements stored yet: run `extract` for this job first.")
    elif score is None:
        notes.append("No requirement maps to a skill in the profile: the score is not computable.")
    if any(e["status"] == "unknown" for e in evidence):
        notes.append(
            "Skills marked unknown are absent from the profile. They are excluded from the "
            "score and reported through coverage; they are not gaps."
        )
    if any(e["profile_confirmed"] is False for e in evidence):
        notes.append("Some profile notes are drafts the owner has not confirmed yet.")
    return {
        "job_id": job_id,
        "score": score,
        "coverage": coverage,
        "profile_version": version,
        "profile_skills": len({r["skill"] for r in table.values()}),
        "counts": {s: sum(1 for e in evidence if e["status"] == s) for s in order},
        "weights": config.weights,
        "level_scores": LEVEL_SCORE,
        "evidence": evidence,
        "unmapped_requirements": unmapped,
        "notes": notes,
    }
