"""Grounded extraction write-back.

The calling agent's LLM proposes field values and requirements, each with a verbatim quote.
Nothing is stored unless the quote is a run of whole words of the stored posting and the
quote itself states the value: an enum keyword in a context that means it, a location named
as a location, a salary that is a currency-marked amount of pay.

The checks are deliberately narrow. A value the verifier cannot see stated stays NULL, which
every reader reports as "not published"; that is the honest answer, and a wrong value stored
as verified is not.
"""

from __future__ import annotations

import re
import sqlite3
from typing import Any

from . import profile
from .db import EMPLOYMENT_TYPES, REQUIREMENT_KINDS, SALARY_PERIODS, SENIORITIES, WORK_MODES
from .errors import NotFoundError, UsageError
from .textutil import collapse, norm_name, skill_key, strip_accents

MAX_QUOTE = 600
MIN_QUOTE = 4  # shorter only when the quote is a whole line of the posting, or its title
MIN_LINE_QUOTE = 2

# Fixed vocabulary: the only text about a rejection that reaches the trusted output.
REASONS = {
    "unknown_field": "This field is not one the tool stores.",
    "already_from_source": "The source publishes this field as structured data; it is kept.",
    "not_an_object": "The item must be an object with a quote.",
    "quote_missing": "The quote is missing.",
    "quote_too_short": "The quote is too short to ground anything.",
    "quote_too_long": f"The quote is longer than {MAX_QUOTE} characters.",
    "quote_not_found": "The quote is not a verbatim part of the stored posting.",
    "quote_cuts_a_word": "The quote starts or ends inside a word or a number of the posting.",
    "value_missing": "The value is missing.",
    "value_not_allowed": "The value is not one of the allowed values of this field.",
    "value_not_stated": "The quote does not state this value.",
    "location_not_stated": "The quote does not name this value as a location.",
    "salary_bad_number": "Salary min and max must be positive, finite numbers.",
    "salary_empty": "The salary has neither min nor max.",
    "salary_min_above_max": "Salary min is greater than max.",
    "salary_bad_currency": "The salary currency must be a known 3-letter currency code.",
    "salary_bad_period": "The salary period is not one of the allowed values.",
    "salary_no_marked_amount": "The quote has no amount marked with a currency.",
    "salary_several_amounts": "The quote has more than one currency-marked amount or range.",
    "salary_currency_mismatch": "The quote states the amount in another currency.",
    "salary_not_pay": "The quote does not state this amount as the pay of the role.",
    "salary_amount_mismatch": "Min must be the first and max the last amount the quote states.",
    "salary_period_not_stated": "The quote does not state this pay period.",
    "bad_kind": "The requirement kind is not one of the allowed values.",
    "kind_not_supported": "The posting does not present this requirement as that kind.",
}

_ENUMS = {"work_mode": WORK_MODES, "seniority": SENIORITIES, "employment_type": EMPLOYMENT_TYPES}


def _rx(*alternatives: str) -> re.Pattern[str]:
    """Alternatives matched as whole tokens of accent-folded, case-folded text."""
    body = "|".join(a.replace(" ", r"[\s-]+") for a in alternatives)
    return re.compile(rf"(?<![a-z0-9])(?:{body})(?![a-z0-9])")


def _fold(text: str) -> str:
    return strip_accents(text).casefold()


def _sentences(folded: str) -> list[str]:
    return [s for s in re.split(r"(?<=[.!?;])\s+|\s[|•·]\s", folded) if s]


# ---- locating a quote ------------------------------------------------------------------


class Source:
    """The text quotes are verified against: the title and the description, line by line."""

    def __init__(self, title: str, description: str) -> None:
        self.title = collapse(title)
        self.lines = [c for c in (collapse(line) for line in description.splitlines()) if c]
        self.text = " ".join(self.lines)
        self.starts: list[int] = []
        offset = 0
        for line in self.lines:
            self.starts.append(offset)
            offset += len(line) + 1

    def line_at(self, offset: int) -> int:
        index = 0
        for i, start in enumerate(self.starts):
            if start > offset:
                break
            index = i
        return index

    def header_before(self, offset: int) -> str:
        """The nearest line above that reads as a section header, folded; '' if none."""
        for i in range(self.line_at(offset) - 1, -1, -1):
            line = self.lines[i]
            if len(line) <= 80 and not re.match(r"[-*•·]\s", line) and line[-1] not in ".!?;,":
                return _fold(line)
        return ""


class Found:
    def __init__(self, quote: str, start: int, end: int, where: str, standalone: bool) -> None:
        self.quote, self.start, self.end = quote, start, end
        self.where = where  # 'title' or 'description'
        self.standalone = standalone  # the quote is the whole title or a whole line


def _aligned(text: str, start: int, end: int) -> bool:
    """Whether text[start:end] is made of whole words and whole numbers of text."""
    first, last = text[start], text[end - 1]
    before = text[start - 1] if start else " "
    after = text[end] if end < len(text) else " "
    if first.isalnum() and before.isalnum():
        return False
    if last.isalnum() and after.isalnum():
        return False
    # "$15" out of "$150,000", "150" out of "150,000" or "150.5", "000" out of "150,000".
    if last.isdigit() and re.match(r"[.,]\d", text[end : end + 2]):
        return False
    return not (first.isdigit() and re.search(r"\d[.,]$", text[max(0, start - 2) : start]))


def _locate(text: str, needle: str) -> tuple[int, int] | str:
    """First whole-word occurrence of needle in text, or a reason code."""
    start = text.find(needle)
    if start < 0:
        return "quote_not_found"
    while start >= 0:
        if _aligned(text, start, start + len(needle)):
            return start, start + len(needle)
        start = text.find(needle, start + 1)
    return "quote_cuts_a_word"


def find_quote(source: Source, quote: Any, *, title: bool) -> Found | str:
    """Locate a quote in the posting. Returns where it is, or a reason code."""
    if not isinstance(quote, str) or not quote.strip():
        return "quote_missing"
    needle = collapse(quote)
    if len(needle) > MAX_QUOTE:
        return "quote_too_long"
    if len(needle) < MIN_LINE_QUOTE:
        return "quote_too_short"
    reason = "quote_not_found"
    # The title first: a pasted description often repeats it as its first line.
    places = ([("title", source.title)] if title else []) + [("description", source.text)]
    for where, text in places:
        at = _locate(text, needle)
        if isinstance(at, str):
            if at == "quote_cuts_a_word":
                reason = at
            continue
        if where == "title":
            standalone = needle == text
        else:
            line = source.lines[source.line_at(at[0])]
            standalone = needle == re.sub(r"^[-*•·]\s+", "", line)
        if len(needle) < MIN_QUOTE and not standalone:
            reason = "quote_too_short"
            continue
        return Found(needle, at[0], at[1], where, standalone)
    return reason


# ---- enums -----------------------------------------------------------------------------

_ROLE = (
    "role|roles|position|positions|job|opportunity|vaga|vagas|cargo|contract|employment|"
    "engagement|assignment|contrato|contratacao|regime"
)
_WORK_CONTEXT = _rx(
    _ROLE + "|work|works|working|workplace|location|team|teams|fully|first|friendly|based|"
    "hiring|candidates|option|eligible|policy|mode|modelo|modalidade|trabalho|office|days|"
    "schedule|week|company|100"
)
# Uses of the keyword that are about something else than where the work is done.
_NOT_WORK_MODE = _rx(
    "remote (sensing|sensor|sensors|control|controls|server|servers|procedure|access|desktop|"
    "repository|repositories|repo|repos|device|devices|monitoring|call|calls|execution|"
    "storage|data|site|sites|branch|branches|host|hosts|machine|machines)",
    "hybrid (search|cloud|clouds|retrieval|app|apps|mobile|infrastructure|architecture|"
    "architectures|system|systems|model|models|approach|approaches|engine|engines)",
    "on site (gym|parking|cafeteria|cafe|chef|childcare|daycare|deployment|deployments|"
    "installation|installations|support|visits|visit)",
)
_WORK_MODE = {
    # keyword pattern, self-sufficient pattern (states the mode without more context)
    "remote": (
        _rx("remote", "remotely", "remoto", "remota", "remotos"),
        _rx(
            "work from home",
            "working from home",
            "wfh",
            "home office",
            "teletrabalho",
            "fully remote",
            "remote first",
            "100% remoto",
            "100% remote",
        ),
    ),  # fmt: skip
    "hybrid": (_rx("hybrid", "hibrido", "hibrida"), None),
    "onsite": (
        _rx("on site", "onsite", "in person"),
        _rx("in office", "in the office", "presencial", "presenciais"),
    ),
}

_SENIORITY = {
    "intern": "intern|internship|estagiario|estagiaria|estagio|trainee",
    "junior": "junior|jr|entry level|new grad|new graduate",
    "mid": "mid level|mid|pleno|plena|intermediate",
    "senior": "senior|sr|senior level",
    "staff": "staff",
    "principal": "principal",
    "lead": "lead|tech lead|team lead|lider",
    "manager": "manager|gerente",
    "director": "director|diretor|diretora",
}
# How a description introduces the role it is hiring for. Up to two words may stand between
# the introduction and the level ("as a hands-on senior engineer").
_ROLE_INTRO = (
    r"(?:as (?:a|an|our)|hiring (?:a|an|our)|looking for (?:a|an|our)|seeking (?:a|an|our)|"
    r"searching for (?:a|an)|need (?:a|an)|this is (?:a|an)|role of|position of|"
    r"vaga (?:de|para)|buscamos (?:um|uma)?|procuramos (?:um|uma)?|contratando(?: um| uma)?|"
    r"seniority(?: level)?:?|level:?|nivel:?|senioridade:?)"
)

_EMPLOYMENT = {
    # keyword pattern, self-sufficient pattern
    "full_time": (
        _rx("permanent", "efetivo", "efetiva"),
        _rx("full time", "fulltime", "tempo integral", "clt"),
    ),
    "part_time": (None, _rx("part time", "parttime", "meio periodo")),
    "contract": (
        _rx("contract", "contractor"),
        _rx(
            "pj",
            "freelance",
            "freelancer",
            "contract to hire",
            r"\d+[\s-]+(?:month|months|week|weeks|year|years|meses)[\s-]+contract",
            "fixed term contract",
            "contract (?:" + _ROLE + "|basis|duration|length)",
        ),
    ),  # fmt: skip
    "internship": (
        _rx("intern"),
        _rx("internship", "estagio", "summer intern", "intern (?:" + _ROLE + "|program)"),
    ),
    "temporary": (_rx("temporary", "temp", "temporario", "temporaria"), None),
}
_EMPLOYMENT_CONTEXT = _rx(
    r"(?:this is (?:a|an)|is (?:a|an)|on (?:a|an)|as (?:a|an)|type:?|tipo:?|regime:?)"
    r"(?: [a-z0-9-]+){0,2} (?:permanent|efetivo|efetiva|contract|contractor|intern|temporary|temp|"
    r"temporario|temporaria)",
    r"(?:permanent|efetivo|efetiva|temporary|temp|temporario|temporaria) (?:" + _ROLE + ")",
)


def _states_work_mode(value: str, found: Found) -> bool:
    keyword, sufficient = _WORK_MODE[value]
    for sentence in _sentences(_NOT_WORK_MODE.sub(" ", _fold(found.quote))):
        if sufficient and sufficient.search(sentence):
            return True
        match = keyword.search(sentence)
        if not match:
            continue
        rest = sentence[: match.start()] + " " + sentence[match.end() :]
        if _WORK_CONTEXT.search(rest) or found.where == "title":
            return True
        if found.standalone and not re.search(r"[a-z0-9]", rest):
            return True  # a line that says nothing but the mode
    return False


def _states_seniority(value: str, found: Found) -> bool:
    words = _SENIORITY[value]
    folded = _fold(found.quote)
    if found.where == "title":
        return bool(_rx(words).search(folded))
    level = rf"(?:{words.replace(' ', '[ -]+')})"
    stated = re.compile(
        rf"(?<![a-z0-9]){_ROLE_INTRO} (?:[a-z0-9-]+ ){{0,2}}{level}(?![a-z0-9])"
        rf"|(?<![a-z0-9]){level}[ -]level (?:{_ROLE})(?![a-z0-9])"
    )
    return any(stated.search(s) for s in _sentences(folded))


def _states_employment(value: str, found: Found) -> bool:
    keyword, sufficient = _EMPLOYMENT[value]
    folded = _fold(found.quote)
    if sufficient and sufficient.search(folded):
        return True
    if not keyword:
        return False
    for sentence in _sentences(folded):
        match = keyword.search(sentence)
        if not match:
            continue
        if found.where == "title":
            return True
        context = _EMPLOYMENT_CONTEXT.search(sentence)
        if context and context.start() <= match.start() < context.end():
            return True
    return False


_STATES = {
    "work_mode": _states_work_mode,
    "seniority": _states_seniority,
    "employment_type": _states_employment,
}

# ---- location --------------------------------------------------------------------------

_LOCATION_CUE = _rx(
    "location", "locations", "located", "based", "office", "offices", "headquartered", "hq",
    "headquarters", "candidates in", "residents of", "residents in", "relocate", "relocation",
    "work from", "remote in", "remote from", "remote within", "remote across", "anywhere in",
    "open to", "timezone", "time zone", "onsite in", "on site in", "hybrid in", "sede",
    "localizacao", "local de trabalho", "cidade", "baseado em", "baseada em", "escritorio",
)  # fmt: skip


def _states_location(value: str, found: Found) -> bool:
    name = norm_name(value)
    if not name or f" {name} " not in f" {norm_name(found.quote)} ":
        return False
    # A short value is a code (US, UK, SP): it must be written exactly so, not found in "us".
    if len(value) <= 3 and not re.search(rf"(?<![^\W_]){re.escape(value)}(?![^\W_])", found.quote):
        return False
    if found.where == "title":
        # "Engineer - Berlin", "Engineer (Berlin)", "Engineer, Berlin"
        folded = _fold(found.quote)
        return bool(
            re.search(rf"[-–—(|·,@/]\s*{re.escape(_fold(value))}", folded)
            or _LOCATION_CUE.search(folded)
        )
    return bool(_LOCATION_CUE.search(_fold(found.quote)))


# ---- salary ----------------------------------------------------------------------------

_SYMBOLS = {
    "R$": {"BRL"},
    "US$": {"USD"},
    "C$": {"CAD"},
    "CA$": {"CAD"},
    "A$": {"AUD"},
    "AU$": {"AUD"},
    "$": {"USD"},
    "€": {"EUR"},
    "£": {"GBP"},
}
# Three capital letters next to a number are a currency only when they are one of these.
_CODES = frozenset(
    [
        "USD",
        "BRL",
        "EUR",
        "GBP",
        "CAD",
        "AUD",
        "NZD",
        "CHF",
        "JPY",
        "CNY",
        "INR",
        "MXN",
        "ARS",
        "CLP",
        "COP",
        "PEN",
        "UYU",
        "SGD",
        "HKD",
        "SEK",
        "NOK",
        "DKK",
        "PLN",
        "CZK",
        "HUF",
        "RON",
        "ILS",
        "AED",
        "SAR",
        "ZAR",
        "TRY",
        "KRW",
        "TWD",
        "THB",
        "IDR",
        "MYR",
        "PHP",
        "VND",
        "NGN",
        "KES",
        "EGP",
    ]
)
_AMOUNT = re.compile(
    r"(?:(?<![A-Za-z0-9])(?P<sym>US\$|CA\$|AU\$|R\$|C\$|A\$)|(?P<bare>(?<![A-Za-z])[$€£])"
    r"|(?<![A-Za-z0-9])(?P<code>[A-Z]{3}))?"
    r"\s?(?P<num>\d[\d.,]*\d|\d)"
    r"(?:\s?(?P<suffix>[kK]|[mM]{1,2})(?![A-Za-z0-9]))?"
    r"(?:\s?(?P<after>[A-Z]{3}|€)(?![A-Za-z0-9]))?"
)
_RANGE = re.compile(r"\s?(?:-|–|—|to|a|até|ate|and|e)\s?", re.I)
_PAY_CUE = _rx(
    "salary", "salaries", "compensation", "pay", "pays", "paid", "paying", "base", "wage",
    "wages", "remuneration", "rate", "ote", "stipend", "earn", "earns", "salario",
    "remuneracao", "faixa salarial", "bolsa", "annually", "annual", "yearly", "monthly",
    "hourly", "mensal", "mensais", "anual", "anuais", "clt", "pj",
    "(?:per|a|por|ao|each) (?:year|month|week|day|hour|annum|ano|mes|semana|dia|hora)",
)  # fmt: skip
_PAY_SLASH = re.compile(r"/\s?(?:yr|year|mo|month|wk|week|day|hr|hour|h|ano|mes|hora|dia)\b")
_NOT_PAY = _rx(
    "funding", "funded", "raised", "raise", "raising", "series [a-h]", "seed", "valuation",
    "valued", "revenue", "arr", "customers", "users", "clients", "employees", "headcount",
    "investors", "investment", "years of experience", "anos de experiencia", "budget",
)  # fmt: skip
_PERIOD = {
    "year": _rx("year", "yearly", "annual", "annually", "annum", "yr", "ano", "anual", "anuais"),
    "month": _rx("month", "monthly", "mo", "mes", "mensal", "mensais"),
    "week": _rx("week", "weekly", "wk", "semana", "semanal"),
    "day": _rx("day", "daily", "dia", "diaria"),
    "hour": _rx("hour", "hourly", "hr", "hora"),
}
_ONLY_MAX = _rx("up to", "ate", "maximum", "max", "no more than")
_ONLY_MIN = _rx("from", "starting at", "starts at", "a partir de", "minimum", "min", "at least")


def read_amount(digits: str, suffix: str | None = None) -> float | None:
    """The one reading a written number has, decided by the shape of its separators.

    150,000 and 18.000 are thousands; 1.5 and 18.000,50 end in decimals. A shape that is
    neither (1,50,0) has no reading.
    """
    if re.fullmatch(r"\d+", digits):
        text = digits
    elif re.fullmatch(r"\d{1,3}(?:([.,])\d{3})(?:\1\d{3})*", digits):
        text = re.sub(r"[.,]", "", digits)
    elif m := re.fullmatch(r"(\d{1,3}(?:([.,])\d{3})(?:\2\d{3})*|\d+)([.,])(\d{1,2})", digits):
        if m.group(2) and m.group(2) == m.group(3):
            return None
        text = re.sub(r"[.,]", "", m.group(1)) + "." + m.group(4)
    else:
        return None
    scale = {"k": 1e3, "m": 1e6, "mm": 1e6}[suffix.lower()] if suffix else 1.0
    return float(text) * scale


def _money_groups(quote: str) -> list[dict] | None:
    """Currency-marked amounts of a quote, a range counting as one. None if unreadable."""
    amounts = []
    for m in _AMOUNT.finditer(quote):
        value = read_amount(m.group("num"), m.group("suffix"))
        marks = []
        if m.group("sym") or m.group("bare"):
            marks.append(_SYMBOLS[m.group("sym") or m.group("bare")])
        for code in (m.group("code"), m.group("after")):
            if code == "€":
                marks.append({"EUR"})
            elif code in _CODES:
                marks.append({code})
        amounts.append({"value": value, "marks": marks, "start": m.start(), "end": m.end()})
    groups: list[list[dict]] = []
    for amount in amounts:
        previous = groups[-1][-1] if groups else None
        if previous and _RANGE.fullmatch(quote[previous["end"] : amount["start"]]):
            groups[-1].append(amount)
        else:
            groups.append([amount])
    out = []
    for group in groups:
        marks = [mark for amount in group for mark in amount["marks"]]
        if not marks:
            continue  # plain numbers: years of experience, a 401k, a headcount
        if len(group) > 2 or any(a["value"] is None for a in group):
            return None
        out.append({"values": [a["value"] for a in group], "marks": marks})
    return out


def _check_salary(item: dict, found: Found) -> dict | str:
    out: dict[str, Any] = {}
    for key in ("min", "max"):
        value = item.get(key)
        if value is None:
            out[key] = None
            continue
        if isinstance(value, bool) or not isinstance(value, int | float):
            return "salary_bad_number"
        if not (0 < value < float("inf")):
            return "salary_bad_number"
        out[key] = float(value)
    if out["min"] is None and out["max"] is None:
        return "salary_empty"
    if out["min"] and out["max"] and out["min"] > out["max"]:
        return "salary_min_above_max"
    currency = item.get("currency")
    if not isinstance(currency, str) or not re.fullmatch(r"[A-Za-z]{3}", currency):
        return "salary_bad_currency"
    currency = currency.upper()
    if currency not in _CODES:
        return "salary_bad_currency"
    period = item.get("period")
    if period is not None and period not in SALARY_PERIODS:
        return "salary_bad_period"

    quote, folded = found.quote, _fold(found.quote)
    groups = _money_groups(quote)
    if not groups:
        return "salary_no_marked_amount"
    if len(groups) > 1:
        return "salary_several_amounts"
    values, marks = groups[0]["values"], groups[0]["marks"]
    # Every mark must allow the currency, and a bare "$" next to an explicit code follows it.
    explicit = [m for m in marks if m != {"USD"} or "$" not in quote]
    if any(currency not in m for m in (explicit or marks)):
        return "salary_currency_mismatch"
    if not (_PAY_CUE.search(folded) or _PAY_SLASH.search(folded)) or _NOT_PAY.search(folded):
        return "salary_not_pay"

    def same(a: float | None, b: float) -> bool:
        return a is not None and abs(a - b) < 0.005

    if len(values) == 2:
        if values[0] > values[1]:
            return "salary_amount_mismatch"
        if out["min"] is not None and not same(out["min"], values[0]):
            return "salary_amount_mismatch"
        if out["max"] is not None and not same(out["max"], values[1]):
            return "salary_amount_mismatch"
    else:
        if any(v is not None and not same(v, values[0]) for v in (out["min"], out["max"])):
            return "salary_amount_mismatch"
        if _ONLY_MAX.search(folded) and out["min"] is not None:
            return "salary_amount_mismatch"
        if _ONLY_MIN.search(folded) and out["max"] is not None:
            return "salary_amount_mismatch"
    if period is not None and not (
        _PERIOD[period].search(folded) or re.search(rf"/\s?{_PERIOD[period].pattern}", folded)
    ):
        return "salary_period_not_stated"
    out.update(currency=currency, period=period)
    return out


# ---- requirements ----------------------------------------------------------------------

_OPTIONAL = _rx(
    "nice to have", "nice to haves", "good to have", "(?:a|big|huge|definite|strong|nice) plus",
    "pluses", "bonus", "bonus points", "preferred", "preferably", "ideally", "optional",
    "optionally", "desirable", "desired", "not required", "not a requirement", "would be great",
    "would be nice", "diferencial", "diferenciais", "desejavel", "desejaveis",
)  # fmt: skip


def _supported_skill(skill: str, found: Found, table: dict) -> str | None:
    """The canonical key when the quote names the skill, by its key or one of its aliases."""
    key = skill_key(skill)
    if not key:
        return None
    row = table.get(key)
    names = {key}
    if row is not None:
        names = {row["skill"], *(k for k, r in table.items() if r["skill"] == row["skill"])}
    words = skill_key(found.quote).split("-")
    for name in names:
        want = name.split("-")
        for i in range(len(words) - len(want) + 1):
            window = words[i : i + len(want)]
            if window[:-1] == want[:-1] and window[-1] in (want[-1], want[-1] + "s"):
                return row["skill"] if row is not None else key
    return None


def _kind_supported(kind: str, found: Found, source: Source) -> bool:
    """A requirement is optional when its own words or its section header say so."""
    if kind == "technology":
        return True
    optional = bool(
        _OPTIONAL.search(_fold(found.quote)) or _OPTIONAL.search(source.header_before(found.start))
    )
    return optional == (kind == "nice_to_have")


# ---- applying --------------------------------------------------------------------------


def _clear_previous(conn: sqlite3.Connection, job_id: int) -> None:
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


def apply(conn: sqlite3.Connection, job_id: int, payload: Any, now: str) -> tuple[dict, dict]:
    """Verify and store one extraction. Caller holds the transaction.

    Returns (result, echo). The result holds only fixed vocabulary and counts; anything
    that repeats the payload (field names, skills, quotes) is in the echo, which the caller
    prints as untrusted text.

    Re-running replaces the previous extraction of the job; fields that came from the
    source's structured data are never overwritten.
    """
    job = conn.execute("SELECT * FROM jobs WHERE id = ?", (job_id,)).fetchone()
    if not job:
        raise NotFoundError("not_found")
    if not isinstance(payload, dict):
        raise UsageError("bad_extraction")
    fields = payload.get("fields") or {}
    requirements = payload.get("requirements") or []
    if not isinstance(fields, dict) or not isinstance(requirements, list):
        raise UsageError("bad_extraction")

    source = Source(job["title"], job["description_text"])
    table = profile.lookup(conn)
    from_source = {
        r["field"]
        for r in conn.execute(
            "SELECT field FROM job_field_evidence WHERE job_id = ? AND origin = 'source'", (job_id,)
        )
    }
    accepted: list[dict] = []
    rejected: list[dict] = []
    echo: dict[str, list] = {"unknown_fields": [], "requirements": []}

    def reject(what: str, reason: str) -> None:
        rejected.append({"item": what, "reason": reason, "message": REASONS[reason]})

    _clear_previous(conn, job_id)

    for name, item in fields.items():
        if name not in (*_ENUMS, "location", "salary"):
            reject("unknown_field", "unknown_field")
            echo["unknown_fields"].append(str(name)[:80])
            continue
        if name in from_source or (name == "salary" and "salary_currency" in from_source):
            reject(name, "already_from_source")
            continue
        if not isinstance(item, dict):
            reject(name, "not_an_object")
            continue
        found = find_quote(source, item.get("quote"), title=True)
        if isinstance(found, str):
            reject(name, found)
            continue
        if name == "salary":
            checked = _check_salary(item, found)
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
                reject(name, "value_missing")
                continue
            if name == "location":
                value = collapse(value)
                if not _states_location(value, found):
                    reject(name, "location_not_stated")
                    continue
            else:
                if value not in _ENUMS[name]:
                    reject(name, "value_not_allowed")
                    continue
                if not _STATES[name](value, found):
                    reject(name, "value_not_stated")
                    continue
            conn.execute(f"UPDATE jobs SET {name} = ? WHERE id = ?", (value, job_id))
        conn.execute(
            "INSERT OR REPLACE INTO job_field_evidence (job_id, field, origin, quote) "
            "VALUES (?, ?, 'extraction', ?)",
            (job_id, name, found.quote),
        )
        accepted.append({"item": name, "quoted_from": found.where})

    seen: set[tuple[str, str, str | None]] = set()
    for index, item in enumerate(requirements):
        label = f"requirements[{index}]"
        if not isinstance(item, dict):
            reject(label, "not_an_object")
            continue
        kind = item.get("kind")
        if kind not in REQUIREMENT_KINDS:
            reject(label, "bad_kind")
            continue
        found = find_quote(source, item.get("quote"), title=False)
        if isinstance(found, str):
            reject(label, found)
            continue
        if not _kind_supported(kind, found, source):
            reject(label, "kind_not_supported")
            continue
        proposed = item.get("skill") if isinstance(item.get("skill"), str) else None
        skill = _supported_skill(proposed, found, table) if proposed else None
        key = (kind, found.quote, skill)
        if key in seen:
            continue
        seen.add(key)
        conn.execute(
            "INSERT INTO job_requirements (job_id, kind, quote, quote_start, quote_end, "
            "normalized_skill) VALUES (?, ?, ?, ?, ?, ?)",
            (job_id, kind, found.quote, found.start, found.end, skill),
        )
        # A skill the quote does not name is not stored: the requirement stays unmapped.
        mapping = "mapped" if skill else "skill_not_in_quote" if proposed else "no_skill_given"
        accepted.append({"item": label, "kind": kind, "skill": mapping})
        echo["requirements"].append({"item": label, "skill": skill, "quote": found.quote})

    conn.execute("UPDATE jobs SET extracted_at = ? WHERE id = ?", (now, job_id))
    result = {
        "job_id": job_id,
        "accepted": accepted,
        "rejected": rejected,
        "requirements_mapped": sum(1 for a in accepted if a.get("skill") == "mapped"),
        "requirements_unmapped": sum(
            1 for a in accepted if a.get("skill") in ("skill_not_in_quote", "no_skill_given")
        ),
    }
    return result, {k: v for k, v in echo.items() if v}
