"""Grounded extraction write-back.

The calling agent's LLM proposes field values and requirements, each with a verbatim quote.
Nothing is stored unless the quote is a substring of the stored description and, where the
value is mechanical (an enum, a number, a currency), the quote actually states it.
"""

from __future__ import annotations

import re
import sqlite3
from typing import Any

from .db import EMPLOYMENT_TYPES, REQUIREMENT_KINDS, SALARY_PERIODS, SENIORITIES, WORK_MODES
from .errors import NotFoundError, UsageError
from .textutil import collapse, skill_key, strip_accents

MAX_QUOTE = 600
MIN_QUOTE = 2

# The quote must contain one of these for the enum value to be accepted.
_EVIDENCE: dict[str, dict[str, str]] = {
    "work_mode": {
        "remote": r"remot|work from home|wfh|home office|anywhere|distributed",
        "hybrid": r"hybrid|hibrid",
        "onsite": r"on-?\s?site|in-?\s?office|in the office|in person|in-person|presencial",
    },
    "seniority": {
        "intern": r"\bintern|estagi",
        "junior": r"\bjunior|\bjr\b|entry[- ]level|new grad",
        "mid": r"\bmid\b|mid-level|mid level|\bpleno",
        "senior": r"\bsenior|\bsr\b",
        "staff": r"\bstaff\b",
        "principal": r"\bprincipal",
        "lead": r"\blead\b|\blider|tech lead",
        "manager": r"\bmanager|\bgerente",
        "director": r"\bdirector|\bdiretor",
    },
    "employment_type": {
        "full_time": r"full[- ]?time|tempo integral|\bclt\b|\bpermanent",
        "part_time": r"part[- ]?time|meio periodo",
        "contract": r"contract|\bpj\b|freelanc",
        "internship": r"\bintern|estagi",
        "temporary": r"temporar",
    },
}
_ENUMS = {"work_mode": WORK_MODES, "seniority": SENIORITIES, "employment_type": EMPLOYMENT_TYPES}
_CURRENCY = {
    "USD": r"usd|us\$|(?<![a-z])\$",
    "BRL": r"brl|r\$|reais",
    "EUR": r"eur|€",
    "GBP": r"gbp|£",
}
_PERIOD = {
    "year": r"year|annual|/yr|\byr\b|per annum|\bano\b|anual|\bp\.?a\b",
    "month": r"month|/mo\b|\bmes\b|mensal|mensais",
    "week": r"week|semana",
    "day": r"\bday\b|\bdaily\b|\bdia\b|diaria",
    "hour": r"hour|/hr|/h\b|\bhora",
}


def _fold(text: str) -> str:
    return strip_accents(text).casefold()


def find_quote(source_collapsed: str, quote: Any) -> tuple[str, int, int] | str:
    """Locate a quote in the collapsed source. Returns (quote, start, end) or a reason."""
    if not isinstance(quote, str):
        return "quote is missing"
    needle = collapse(quote)
    if len(needle) < MIN_QUOTE:
        return "quote is too short"
    if len(needle) > MAX_QUOTE:
        return f"quote is longer than {MAX_QUOTE} characters"
    start = source_collapsed.find(needle)
    if start < 0:
        return "quote is not a verbatim substring of the stored posting text"
    return needle, start, start + len(needle)


def numbers_in(text: str) -> set[float]:
    """Every amount a stretch of text can be read as (150k, 150,000, 15.000,50, 1.5M)."""
    out: set[float] = set()
    for digits, suffix in re.findall(r"(\d[\d.,]*)\s?([kKmM](?![a-zA-Z]))?", text):
        digits = digits.rstrip(".,")
        mult = {"k": 1e3, "m": 1e6}.get(suffix.lower(), 1.0)
        readings = {re.sub(r"[.,]", "", digits)}
        last = max(digits.rfind("."), digits.rfind(","))
        if last > 0:
            readings.add(re.sub(r"[.,]", "", digits[:last]) + "." + digits[last + 1 :])
        for reading in readings:
            try:
                out.add(float(reading) * mult)
            except ValueError:
                continue
    return out


def _check_salary(item: dict, quote: str) -> dict | str:
    folded = _fold(quote)
    amounts = numbers_in(quote)
    out: dict[str, Any] = {}
    for key in ("min", "max"):
        value = item.get(key)
        if value is None:
            out[key] = None
            continue
        if isinstance(value, bool) or not isinstance(value, int | float) or value <= 0:
            return f"salary {key} is not a positive number"
        if not any(abs(a - value) < 0.005 for a in amounts):
            return f"salary {key} {value:g} does not appear in the quote"
        out[key] = float(value)
    if out["min"] is None and out["max"] is None:
        return "salary has neither min nor max"
    if out["min"] and out["max"] and out["min"] > out["max"]:
        return "salary min is greater than max"
    currency = str(item.get("currency") or "").upper()
    if not re.fullmatch(r"[A-Z]{3}", currency):
        return "salary currency must be a 3-letter code"
    if not re.search(_CURRENCY.get(currency, re.escape(currency.lower())), folded):
        return f"currency {currency} is not stated in the quote"
    if currency == "USD" and re.search(r"r\$|c\$|a\$|cad|aud", folded):
        return "the quote states another dollar currency, not USD"
    period = item.get("period")
    if period is not None:
        if period not in SALARY_PERIODS:
            return f"salary period must be one of {', '.join(SALARY_PERIODS)}"
        if not re.search(_PERIOD[period], folded):
            return f"period {period!r} is not stated in the quote"
    out.update(currency=currency, period=period)
    return out


def apply(conn: sqlite3.Connection, job_id: int, payload: Any, now: str) -> dict:
    """Verify and store one extraction. Caller holds the transaction.

    Re-running replaces the previous extraction of the job; fields that came from the
    source's structured data are never overwritten.
    """
    job = conn.execute("SELECT * FROM jobs WHERE id = ?", (job_id,)).fetchone()
    if not job:
        raise NotFoundError(f"no job with id {job_id}")
    if not isinstance(payload, dict):
        raise UsageError("extraction must be a JSON object", "bad_extraction")
    fields = payload.get("fields") or {}
    requirements = payload.get("requirements") or []
    if not isinstance(fields, dict) or not isinstance(requirements, list):
        raise UsageError("'fields' must be an object and 'requirements' a list", "bad_extraction")

    source = collapse(job["description_text"])
    from_source = {
        r["field"]
        for r in conn.execute(
            "SELECT field FROM job_field_evidence WHERE job_id = ? AND origin = 'source'", (job_id,)
        )
    }
    accepted: list[dict] = []
    rejected: list[dict] = []

    def reject(what: str, reason: str) -> None:
        rejected.append({"item": what, "reason": reason})

    # Drop the previous extraction before applying this one.
    for row in conn.execute(
        "SELECT field FROM job_field_evidence WHERE job_id = ? AND origin = 'extraction'", (job_id,)
    ).fetchall():
        if row["field"] == "salary":
            conn.execute(
                "UPDATE jobs SET salary_min = NULL, salary_max = NULL, salary_currency = NULL, "
                "salary_period = NULL WHERE id = ?",
                (job_id,),
            )
        else:
            conn.execute(f"UPDATE jobs SET {row['field']} = NULL WHERE id = ?", (job_id,))
    conn.execute(
        "DELETE FROM job_field_evidence WHERE job_id = ? AND origin = 'extraction'", (job_id,)
    )
    conn.execute("DELETE FROM job_requirements WHERE job_id = ?", (job_id,))

    for name, item in fields.items():
        if name not in (*_ENUMS, "location", "salary"):
            reject(name, "unknown field")
            continue
        if name in from_source:
            reject(name, "already published by the source as structured data")
            continue
        if not isinstance(item, dict):
            reject(name, "field must be an object with a quote")
            continue
        found = find_quote(source, item.get("quote"))
        if isinstance(found, str):
            reject(name, found)
            continue
        quote = found[0]
        if name == "salary":
            checked = _check_salary(item, quote)
            if isinstance(checked, str):
                reject(name, checked)
                continue
            conn.execute(
                "UPDATE jobs SET salary_min = ?, salary_max = ?, salary_currency = ?, "
                "salary_period = ? WHERE id = ?",
                (checked["min"], checked["max"], checked["currency"], checked["period"], job_id),
            )
        else:
            value = item.get("value")
            if not isinstance(value, str) or not value.strip():
                reject(name, "value is missing")
                continue
            if name == "location":
                value = collapse(value)
                if _fold(value) not in _fold(quote):
                    reject(name, "the location value does not appear in the quote")
                    continue
            else:
                if value not in _ENUMS[name]:
                    reject(name, f"value must be one of {', '.join(_ENUMS[name])}")
                    continue
                if not re.search(_EVIDENCE[name][value], _fold(quote)):
                    reject(name, f"the quote does not state {value!r}")
                    continue
            conn.execute(f"UPDATE jobs SET {name} = ? WHERE id = ?", (value, job_id))
        conn.execute(
            "INSERT OR REPLACE INTO job_field_evidence (job_id, field, origin, quote) "
            "VALUES (?, ?, 'extraction', ?)",
            (job_id, name, quote),
        )
        accepted.append({"item": name})

    seen: set[tuple[str, str, str | None]] = set()
    for index, item in enumerate(requirements):
        label = f"requirements[{index}]"
        if not isinstance(item, dict):
            reject(label, "requirement must be an object")
            continue
        kind = item.get("kind")
        if kind not in REQUIREMENT_KINDS:
            reject(label, f"kind must be one of {', '.join(REQUIREMENT_KINDS)}")
            continue
        found = find_quote(source, item.get("quote"))
        if isinstance(found, str):
            reject(label, found)
            continue
        quote, start, end = found
        skill = skill_key(item["skill"]) if isinstance(item.get("skill"), str) else None
        key = (kind, quote, skill or None)
        if key in seen:
            continue
        seen.add(key)
        conn.execute(
            "INSERT INTO job_requirements (job_id, kind, quote, quote_start, quote_end, "
            "normalized_skill) VALUES (?, ?, ?, ?, ?, ?)",
            (job_id, kind, quote, start, end, skill or None),
        )
        accepted.append({"item": label, "skill": skill or None})

    conn.execute("UPDATE jobs SET extracted_at = ? WHERE id = ?", (now, job_id))
    return {"job_id": job_id, "accepted": accepted, "rejected": rejected}
