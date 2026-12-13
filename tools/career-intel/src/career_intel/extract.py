"""Grounded extraction write-back.

The calling agent's LLM proposes field values and requirements, each with a verbatim quote.
Nothing is stored unless the quote is a run of whole words of the stored posting and the
quote itself states the value: an enum keyword in a context that means it, a location named
as a location, a salary that is a currency-marked amount of pay. The sentence of the posting
the quote stands in must not negate it either: "remote work" quoted out of "No remote work is
offered" states nothing.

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
    "value_negated": "The posting negates this value where the quote stands.",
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
    "salary_of_someone_else": "The posting states this amount as what someone else is paid.",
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


Span = tuple[int, int]


def _sentences(folded: str) -> list[tuple[int, str]]:
    """The sentences of a folded text, each with its offset."""
    out, at = [], 0
    for m in re.finditer(r"(?<=[.!?;])\s+|\s[|•·]\s", folded):
        if m.start() > at:
            out.append((at, folded[at : m.start()]))
        at = m.end()
    if at < len(folded):
        out.append((at, folded[at:]))
    return out


def _blank(pattern: re.Pattern[str], folded: str) -> str:
    """Folded text with every match of pattern spaced out, offsets kept."""
    return pattern.sub(lambda m: " " * len(m.group()), folded)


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
            if len(line) <= 80 and not _BULLET.match(line) and line[-1] not in ".!?;,":
                return _fold(line)
        return ""

    def standalone(self, where: str, needle: str, start: int) -> bool:
        """Whether needle, found at start, is the whole title or a whole line."""
        if where == "title":
            return needle == self.title
        line = self.lines[self.line_at(start)]
        bullet = _BULLET.match(line)
        return needle == (line[bullet.end() :] if bullet else line)

    def occurrences(self, found: Found) -> list[Found]:
        """Every whole-word place the quote stands at, in the text it was found in."""
        text = self.title if found.where == "title" else self.text
        out, at, size = [], text.find(found.quote), len(found.quote)
        while at >= 0:
            if _aligned(text, at, at + size):
                alone = self.standalone(found.where, found.quote, at)
                out.append(Found(found.quote, at, at + size, found.where, alone))
            at = text.find(found.quote, at + 1)
        return out

    def _wraps(self, k: int) -> bool:
        """Whether line k reads as the rest of the sentence line k - 1 began (a hard wrap)."""
        above, line = self.lines[k - 1], self.lines[k]
        return above[-1] not in ".!?:;" and not _BULLET.match(line) and not line[0].isupper()

    def _list_header(self, i: int) -> str:
        """The line that introduces the list line i is an item of, folded; '' if none."""
        if _BULLET.match(self.lines[i]):
            # Up past the other items and the wrapped rest of an item.
            k = i - 1
            while k >= 0 and (_BULLET.match(self.lines[k]) or (k and self._wraps(k))):
                k -= 1
        else:
            # The line under a line that ends in a colon, and the plain lines after it that
            # read as more items: short, with no full stop.
            k = i if i and self.lines[i - 1][-1] != ":" else i - 1
            while k >= 0 and (k == i or self.lines[k][-1] != ":"):
                line = self.lines[k]
                if len(line) > 80 or line[-1] in ".!?;," or _BULLET.match(line) or i - k > 12:
                    return ""
                k -= 1
        return _fold(self.lines[k].translate(_APOSTROPHES)) if k >= 0 else ""

    def around(self, found: Found) -> Context:
        """The folded title or lines a quote stands in, and where the quote starts in them.

        A line break stays a line break, two lines being two statements, unless the sentence
        was wrapped. A list item also gets the line that introduces its list.
        """
        header = ""
        if found.where == "title":
            text, first = self.title, 0
        else:
            i, j = self.line_at(found.start), self.line_at(found.end - 1)
            header = self._list_header(i)
            low, high = i, j
            while low > 0 and i - low < _WRAPPED_LINES and self._wraps(low):
                low -= 1
            while (
                high + 1 < len(self.lines) and high - j < _WRAPPED_LINES and self._wraps(high + 1)
            ):
                high += 1
            # "Remote role:" with the answer on the next line.
            if high == j and j + 1 < len(self.lines) and self.lines[j][-1] in ":?":
                high += 1
            first = self.starts[low]
            chars = list(self.text[first : self.starts[high] + len(self.lines[high])])
            for k in range(low + 1, high + 1):
                if not self._wraps(k):
                    chars[self.starts[k] - 1 - first] = "\n"
            text = "".join(chars)
        # Folded in three parts, so the quote keeps the length it has when folded alone.
        text = text.translate(_APOSTROPHES)
        start, end = found.start - first, found.end - first
        before = _fold(text[:start])
        return Context(before + _fold(text[start:end]) + _fold(text[end:]), len(before), header)


_BULLET = re.compile(r"(?:[-–—*+•·◦▪‣✓]|\d+[.)])\s+")
_WRAPPED_LINES = 3  # how far a wrapped sentence is followed, each way
# What stands for an apostrophe in pasted text; "´" is the key a pt-BR keyboard has.
_APOSTROPHES = dict.fromkeys(map(ord, "’‘`´ʼ′"), "'")


class Context:
    """The part of the posting a quote is read in, folded."""

    def __init__(self, text: str, base: int, header: str) -> None:
        self.text = text
        self.base = base  # where the quote starts in text
        self.header = _for_negation(header)  # the line that introduces the quote's list item
        self.clean = _for_negation(text)

    def sentence(self, at: int) -> tuple[int, int]:
        """The bounds of the sentence around text[at]."""
        ends = [m.end() for m in _SENTENCE_END.finditer(self.clean, 0, at)]
        stop = _SENTENCE_END.search(self.clean, at)
        return (ends[-1] if ends else 0), (stop.start() if stop else len(self.clean))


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
        standalone = source.standalone(where, needle, at[0])
        if len(needle) < MIN_QUOTE and not standalone:
            reason = "quote_too_short"
            continue
        return Found(needle, at[0], at[1], where, standalone)
    return reason


# ---- negation --------------------------------------------------------------------------
#
# NegEx (Chapman et al., 2001) in small: a fixed list of cues, each negating what follows it
# within a few words of the same clause, a list of expressions that look like a cue and are
# not one, and a list of what ends a clause. It is read on the sentence of the posting, at
# every place the quote stands, so a quote cannot leave the cue out. An error on the careful
# side refuses a value the posting does state, which every reader reports as "not published".

_NEGATION_WINDOW = 6  # words that may stand between a cue and what it negates
_WORD = r"[a-z0-9]+(?:'[a-z]+)?"
_NOT = (
    r"not|[a-z]+n't|cannot|isnt|arent|wasnt|dont|doesnt|didnt|wont|cant|never|no longer|"
    r"nao|nunca|jamais"
)
_NEGATION = re.compile(
    rf"(?<![a-z0-9])(?:{_NOT}|no|non|without|neither|nor|rather than|instead of|unable to|"
    r"sem|nem|nenhuma?|tampouco|em vez de|ao inves de)(?![a-z0-9'])"
)
# Said after the value: "remote work is not offered", "remote work: not available",
# "candidates in Brazil are not eligible", "home office não está disponível", and the
# answer to a label or a question: "Remote role: No", "Is this a remote role? No."
_NEGATION_AFTER = re.compile(
    rf"(?:\s(?!(?:and|but|e|mas)\s){_WORD}){{0,3}}(?:\s?[:?]|\s[-–—])?\s"
    rf"(?:(?:{_NOT})\s(?:[a-z]+\s){{0,2}}(?:offered|available(?!\s(?:to|in|for|outside|only))|"
    r"possible|allowed|permitted|supported|provided|an option|on offer|guaranteed|accepted|"
    r"considered|eligible|something we (?:can )?offer|oferecid[oa]s?|disponivel|possivel|"
    r"permitid[oa]s?|uma opcao|aceit[oa]s?|previst[oa]s?|elegive(?:l|is))(?![a-z0-9])"
    r"|(?:unavailable|indisponivel)(?![a-z0-9])"
    r"|(?:no|nao|not|none)(?![a-z0-9'])\s*(?:[.!;]|\n|$))"
)
_NOT_NEGATION = re.compile(
    r"(?<![a-z0-9])(?:not only|not just|not limited to|not to mention|if not|why not|"
    r"whether or not|no later than|no more than|no less than|no fewer than|not less than|not below|"
    r"no lower than|nao menos (?:que|de)|nao inferior a|no matter|no doubt|"
    r"no problem|no[\s-]code|no[\s-]brainer|non[\s-]negotiable|non[\s-]profit|nao so|"
    r"nao apenas|nao somente|sem duvida|sem fins lucrativos)(?![a-z0-9])"
)
# A full stop that ends no sentence: "U.S. remote role", "e.g. remote", "Sr. Engineer".
_ABBREVIATION = re.compile(
    r"(?<![a-z0-9])(?:(?:[a-z]\.){2,}|(?:sr|jr|vs|etc|inc|ltd|dr|mr|mrs|ms|approx)\.)"
)
_CLAUSE_END = re.compile(
    r"[.!?]\s|[\n;:()\[\]|•·]|\s[-–—]\s|(?<![a-z0-9])(?:but|however|though|although|whereas|"
    r"while|because|since|mas|porem|contudo|entretanto|todavia|pois|porque)(?![a-z0-9])"
)
_BRACKETED = re.compile(r"\([^()\n]*\)|\[[^\[\]\n]*\]")
_SENTENCE_END = re.compile(r"[.!?]\s|\n")
_LIST = re.compile(r"(?<![a-z0-9])(?:or|nor|ou|nem)(?![a-z0-9])")
# "no" is also Portuguese for "in the", and Portuguese negates with "não", "sem" and
# "nenhum". It is the Portuguese word after one of these words ("residentes no Rio"), before
# one of those ("no modelo híbrido"), or in a clause with a word that is Portuguese ("venha
# crescer no Nubank em uma vaga remota"). A place name proves nothing ("No remote work in Rio
# de Janeiro"), and before an English word for a value "no" is always English, whatever else
# the clause says ("No remote work at Nossa Caixa", "No remote work; vaga presencial").
_AFTER_ENGLISH_NO = re.compile(
    r"\s(?:remote|remotely|hybrid|on[\s-]?site|in[\s-]person|relocation|contract|contractors?|"
    r"freelance|full[\s-]?time|part[\s-]?time|temporary|internship|visa|sponsorship)(?![a-z0-9])"
)
_PORTUGUESE = re.compile(
    r"(?<![a-z0-9])(?:voce|noss[oa]s?|uma|que|esta|nao|vagas?|trabalho|buscamos|procuramos|venha|"
    r"experiencia|modelo|formato|escritorio|presencial|atuacao|residentes|somos|temos|cliente|"
    r"empresa|equipe|remot[oa]|hibrid[oa]|oportunidade|projeto|contratacao|segmento|setor|"
    r"desenvolvimento|area)(?![a-z0-9])"
)
_BEFORE_PORTUGUESE_NO = re.compile(
    r"(?<![a-z0-9])(?:residentes|trabalh(?:o|ar)|atua(?:cao|r)|presencial(?:mente)?|remot[oa]|"
    r"remotamente|hibrid[oa]|sede|escritorio|vaga|basead[oa]s?|localizad[oa]s?|situad[oa]s?|"
    r"fica|esta|estar|ou|e)\s$"
)
_AFTER_PORTUGUESE_NO = re.compile(
    r"\s(?:modelo|regime|formato|brasil|escritorio|noss[oa]|momento|dia|caso|centro|exterior|"
    r"pais|estado|mercado|setor|mundo|maximo|minimo|ambito|periodo|horario)(?![a-z0-9])"
)
# "sem" is also search engine marketing: "an SEM specialist", "SEO/SEM".
_BEFORE_ENGLISH_SEM = re.compile(r"(?:(?<![a-z0-9])(?:an?|the|of|in|and|or|seo|ppc|paid)\s|/)$")
_AFTER_ENGLISH_SEM = re.compile(
    r"(?:\s(?:specialist|manager|analyst|campaigns?|marketing|strategy|and|or)(?![a-z0-9])|/)"
)


def _for_negation(folded: str) -> str:
    """Folded text with what only looks like a cue or a sentence end spaced out."""
    text = _blank(_NOT_NEGATION, folded)
    return _ABBREVIATION.sub(lambda m: m.group().replace(".", " "), text)


def _is_cue(text: str, cue: re.Match[str]) -> bool:
    word = cue.group()
    if word == "no":
        if _AFTER_ENGLISH_NO.match(text, cue.end()):
            return True
        ends = [m.end() for m in _CLAUSE_END.finditer(text, 0, cue.start())]
        stop = _CLAUSE_END.search(text, cue.end())
        clause = text[ends[-1] if ends else 0 : stop.start() if stop else len(text)]
        return not (
            _BEFORE_PORTUGUESE_NO.search(text, 0, cue.start())
            or _AFTER_PORTUGUESE_NO.match(text, cue.end())
            or _PORTUGUESE.search(clause)
        )
    if word == "sem":
        return not (
            _BEFORE_ENGLISH_SEM.search(text, 0, cue.start())
            or _AFTER_ENGLISH_SEM.match(text, cue.end())
        )
    return True


def _scopes(text: str, cue: re.Match[str], start: int, end: int) -> bool:
    """Whether the cue negates text[start:end], which begins after it or holds it."""
    if not _is_cue(text, cue):
        return False
    # Brackets end the clause only when the cue or the value is inside them alone.
    between = _BRACKETED.sub(" ", text[cue.end() : max(cue.end(), start)])
    words = len(re.findall(_WORD, between))
    if _CLAUSE_END.search(between) or words > _NEGATION_WINDOW:
        return False
    # "non-exempt full-time position": a prefix negates the word it is attached to.
    if cue.group() == "non" and words:
        return False
    # A comma ends the clause ("no visa sponsorship, remote role") unless it separates
    # the items of a list ("no remote, hybrid or flexible work").
    comma = between.find(",")
    return comma < 0 or bool(_LIST.search(between[comma:] + text[end : end + 12]))


def _negated(context: Context, start: int, end: int) -> bool:
    """Whether a negation cue scopes the part of the quote from start to end."""
    text, start, end = context.clean, context.base + start, context.base + end
    if _NEGATION_AFTER.match(text, end):
        return True
    first, _ = context.sentence(start)
    if any(_scopes(text, cue, start, end) for cue in _NEGATION.finditer(text, first, end)):
        return True
    # "We do not offer:" above a list negates its items.
    header = context.header.rstrip(" :")
    return any(_scopes(header, cue, len(header), len(header)) for cue in _NEGATION.finditer(header))


# ---- enums -----------------------------------------------------------------------------
#
# A keyword alone proves nothing: "remote teams", "hybrid RAG pipelines", "senior
# leadership" and a "Smart Contract Engineer" all contain one. A value is accepted only
# through a pattern in which the keyword is said about the job itself.

_ROLE = (
    "role|position|job|opportunity|vaga|cargo|contract|employment|engagement|assignment|"
    "contrato|contratacao"
)
# What a sentence about the job is about: "this role is ...", "location: ...".
_SUBJECT = r"(?:this|the|our)?\s?(?:role|position|job|opportunity|vaga|work|location|workplace)"
_IS = r"(?:\s(?:is|will be|can be|e|sera))?[:\s]\s?(?:a\s|an\s|uma?\s)?"
_FULLY = r"(?:fully|100%|completely|entirely|totally|totalmente|permanently)"
_MODE_LABEL = (
    r"(?:work mode|work model|working model|workplace type|work arrangement|"
    r"modelo(?: de trabalho)?|regime(?: de trabalho)?|modalidade|formato(?: de trabalho)?)"
)
# A stated number of office days is a hybrid arrangement, whatever the other words say.
_SOME_DAYS = re.compile(
    r"(?<![a-z0-9])(?:[1-4]|one|two|three|four|um|dois|duas|tres|quatro|some|few|couple)"
    r"(?:\sor\s[1-4])?\s(?:[a-z-]+\s)?(?:days?|dias?|x)(?![a-z0-9])"
    r"|(?<![a-z0-9])(?:on|every|as|nas|aos)\s(?:mondays?|tuesdays?|wednesdays?|thursdays?|"
    r"fridays?|segundas?|tercas?|quartas?|quintas?|sextas?)(?![a-z0-9])"
    r"|(?<![a-z0-9])(?:occasional|occasionally|sometimes|may|can|option to|flexibility to)(?![a-z0-9])"
)


def _mode(words: str, nouns: str) -> re.Pattern[str]:
    """Patterns in which one of `words` is the work mode of the job."""
    w = rf"(?:{words})"
    return re.compile(
        rf"(?<![a-z0-9])(?:"
        rf"{_FULLY}\s{w}"  # fully remote
        rf"|{w}[\s-](?:{nouns})"  # remote role, hybrid schedule
        rf"|{_SUBJECT}{_IS}(?:{_FULLY}\s)?{w}"  # this role is remote, location: hybrid
        rf"|{_MODE_LABEL}{_IS}(?:{_FULLY}\s)?{w}"  # modelo: hibrido
        rf"|(?:work|working|works|trabalho|trabalhar|atuacao)\s(?:{_FULLY}\s)?{w}"  # work remotely
        rf")(?![a-z0-9])"
    )


_MODE_NOUNS = "role|position|job|opportunity|vaga|work|working|first|schedule|arrangement|policy"
_MODE_FORMS = {
    "remote": "remote|remotely|remoto|remota|remotamente|home office|work from home|wfh",
    "hybrid": "hybrid|hibrido|hibrida",
    "onsite": "on[\\s-]?site|in[\\s-]person|in[\\s-]office|in the office|in our office|presencial|"
    "presencialmente",
}
_WORK_MODE = {
    "remote": _mode(_MODE_FORMS["remote"], _MODE_NOUNS + "|within|from|in"),
    "hybrid": _mode(_MODE_FORMS["hybrid"], _MODE_NOUNS + "|work model|working model|with|in"),
    "onsite": _mode(_MODE_FORMS["onsite"], _MODE_NOUNS + "|in|em"),
}
_MODE_WORDS = {
    "remote": "remote|remoto|remota|home office",
    "hybrid": "hybrid|hibrido|hibrida",
    "onsite": "on[\\s-]?site|in[\\s-]person|presencial",
}
# A title states a mode when the word stands apart: "Engineer (Remote)", "Engineer - Hybrid".
_SEGMENT = r"(?:^|[-–—(\[|·,/@]\s?){body}\s?(?:$|[-–—)\]|·,/])"

_ADJECTIVE_LEVELS = {
    "junior": "junior|jr|entry[\\s-]level",
    "mid": "mid[\\s-]level|mid|pleno|plena|intermediate",
    "senior": "senior|sr",
    "staff": "staff",
    "principal": "principal",
}
_NOUN_LEVELS = {
    "intern": "intern|estagiario|estagiaria|trainee",
    "lead": "lead|tech lead|team lead|lider",
    "manager": "manager|gerente",
    "director": "director|diretor|diretora",
}
# What a level can qualify in a description: one person's job, never a group ("leadership").
_ROLE_NOUN = (
    "engineer|developer|scientist|analyst|designer|architect|researcher|specialist|"
    "consultant|programmer|sre|administrator|lead|manager|role|position|hire|"
    "engenheiro|engenheira|desenvolvedor|desenvolvedora|cientista|analista|arquiteto|"
    "arquiteta|pessoa|profissional"
)
_ROLE_INTRO = (
    r"(?:as (?:a|an|our)|hiring (?:a|an|our)|looking for (?:a|an|our)|seeking (?:a|an|our)|"
    r"searching for (?:a|an)|need (?:a|an)|this is (?:a|an)|role of|position of|"
    r"vaga (?:de|para)|buscamos (?:um|uma)?|procuramos (?:um|uma)?|contratando(?: um| uma)?|"
    r"seniority(?: level)?:?|level:?|nivel:?|senioridade:?)"
)
# A word that may stand between the introduction and the level: "as a hands-on senior".
# A preposition ends the introduction: "as a partner to senior leadership" introduces a
# partner.
_FREE = r"(?:(?!(?:to|of|with|for|and|in|on|at|by|from|de|da|do|para|com|e)\s)[a-z0-9-]+\s)"
# Titles in which the keyword is not a level.
_NOT_LEVEL = re.compile(
    r"(?<![a-z0-9])(?:"
    r"chief of staff|staff(?:ing)? (?:accountant|nurse|attorney|writer|augmentation)|"
    r"(?:lead|leads) (?:generation|gen|qualification|nurturing|management|acquisition|scoring|"
    r"times?|magnets?)|(?:sales|marketing|inbound|outbound|qualified) leads?|"
    r"(?:intern|internship|trainee) (?:program|programme|programs|coordinator|recruiter|"
    r"recruiting|recruitment|experience|supervisor|mentor)|"
    r"principal (?:investigator|component|components)|senior (?:living|care|citizens?|housing)"
    r")(?![a-z0-9])"
)
# A level that belongs to someone else: "Assistant to the Senior Director", "reporting to
# the Engineering Manager", "Assistente da Diretora".
_ALL_LEVELS = "|".join((_ADJECTIVE_LEVELS | _NOUN_LEVELS).values())
_NOT_OWN_LEVEL = re.compile(
    r"(?<![a-z0-9])(?:(?:to|under)\s(?:the|a|an|our|your)"
    r"|(?:assistant|aide|secretary|advisor|adviser|reports?|reporting|support|supporting|"
    r"assistente|secretari[oa]|assessor[a]?|reporta|reportando)\s(?:to|for|ao?|para|d[oa]s?))\s"
    rf"(?:[a-z0-9-]+\s){{0,3}}?(?:{_ALL_LEVELS})(?![a-z0-9])"
    rf"(?:\s(?:{_ALL_LEVELS})(?![a-z0-9]))*"
)

_EMPLOYMENT_WORDS = {
    "full_time": "full[\\s-]?time|tempo integral|clt|permanent|efetivo|efetiva",
    "part_time": "part[\\s-]?time|meio periodo",
    "contract": "contract|contractor|pj|freelance|freelancer|contract[\\s-]to[\\s-]hire",
    "internship": "internship|intern|estagio",
    "temporary": "temporary|temp|temporario|temporaria",
}
# Uses of the keyword that are not a type of employment.
_NOT_EMPLOYMENT = re.compile(
    r"(?<![a-z0-9])(?:"
    r"smart contracts?|contract (?:law|management|manager|managers|negotiation|negotiations|"
    r"review|reviews|lifecycle|administrator|administration|specialist|analyst|drafting|testing|"
    r"tests?)|(?:data|api|service|social|government|federal|vendor|supplier|customer|client|"
    r"sales|legal|commercial|signed|sign|signing|negotiate|negotiating) contracts?|"
    r"(?:intern|internship|trainee) (?:program|programme|programs|coordinator|recruiter|"
    r"recruiting|recruitment|experience|supervisor|mentor)|"
    r"full[\s-]?time (?:equivalent|equivalents)|part[\s-]?time (?:study|studies|students?)|"
    r"temp (?:table|tables|file|files|directory|directories)|permanent (?:resident|residency|"
    r"residents)"
    r")(?![a-z0-9])"
)
_EMPLOYMENT_STATED = (
    r"(?<![a-z0-9])(?:"
    r"(?:this is|is|on|as|we offer|offering) (?:a |an )(?:\d+[\s-](?:month|months|week|weeks|"
    r"year|years)[\s-])?{w}(?: (?:{role}|basis))?"
    r"|{w} (?:{role}|basis)"
    r"|(?:employment|contract|job) type:? {w}"
    r"|(?:tipo|regime|contratacao|modelo de contratacao|vinculo)(?: de contratacao)?:? {w}"
    r"|\d+[\s-](?:month|months|week|weeks|year|years|meses)[\s-]{w}"
    r")(?![a-z0-9])"
)
# Words that state the type wherever they stand.
_EMPLOYMENT_PLAIN = {
    "full_time": _rx("full time", "fulltime", "tempo integral", "clt"),
    "part_time": _rx("part time", "parttime", "meio periodo"),
    "contract": _rx("pj", "freelance", "freelancer", "contract to hire"),
    "internship": _rx("internship", "estagio"),
}


def _lone(found: Found, words: str, at: int, rest: str) -> list[Span]:
    """A whole line, or a whole title segment, that says nothing but the keyword."""
    if found.where == "title":
        m = re.search(_SEGMENT.format(body=rf"(?:{_FULLY}\s)?(?:{words})"), rest)
    else:
        m = re.fullmatch(rf"\W*(?:{_FULLY}\s)?(?:{words})\W*", rest) if found.standalone else None
    return [(at + m.start(), at + m.end())] if m else []


def _spans(pattern: re.Pattern[str] | str, text: str, at: int = 0) -> list[Span]:
    return [(at + m.start(), at + m.end()) for m in re.finditer(pattern, text)]


# Each of these returns where the folded quote states the value; nowhere means it does not.


def _states_work_mode(value: str, found: Found, source: Source) -> list[Span]:
    out: list[Span] = []
    for at, sentence in _sentences(_fold(found.quote)):
        lone = _lone(found, _MODE_WORDS[value], at, sentence)
        # "2 days per week in the office", "work from home on Fridays": some days, so not
        # remote and not onsite. Hybrid is exactly that.
        if lone or value == "hybrid" or not _SOME_DAYS.search(sentence):
            out += lone or _spans(_WORK_MODE[value], sentence, at)
    return out


def _states_seniority(value: str, found: Found, source: Source) -> list[Span]:
    # Read in the title or the lines of the posting: "Senior Director" quoted out of
    # "Assistant to the Senior Director" is still the director's level.
    context = source.around(found)
    text = _blank(_NOT_OWN_LEVEL, _blank(_NOT_LEVEL, context.text))
    folded = text[context.base : context.base + len(_fold(found.quote))].replace("\n", " ")
    adjective = value in _ADJECTIVE_LEVELS
    level = rf"(?:{(_ADJECTIVE_LEVELS if adjective else _NOUN_LEVELS)[value]})"
    if found.where == "title":
        if adjective:
            # "Senior Engineer", "Staff Software Engineer": the level qualifies what follows.
            return _spans(rf"(?<![a-z0-9]){level}[\s,.-]+[a-z]", folded)
        return _spans(rf"(?<![a-z0-9]){level}(?![a-z0-9])", folded)
    # In a description, an adjective level needs the job it qualifies.
    noun = rf"\s(?:[a-z0-9+#/-]+\s){{0,3}}(?:{_ROLE_NOUN})" if adjective else ""
    stated = re.compile(
        rf"(?<![a-z0-9]){_ROLE_INTRO}\s{_FREE}{{0,2}}{level}{noun}(?![a-z0-9])"
        rf"|(?<![a-z0-9]){level}[\s-]level\s(?:{_ROLE})(?![a-z0-9])"
    )
    return [span for at, s in _sentences(folded) for span in _spans(stated, s, at)]


def _states_employment(value: str, found: Found, source: Source) -> list[Span]:
    folded = _blank(_NOT_EMPLOYMENT, _fold(found.quote))
    words = _EMPLOYMENT_WORDS[value]
    if found.where == "title":
        # "Data Engineer (Contract)", "Contract - Data Engineer", "Software Engineer Intern".
        out = _spans(_SEGMENT.format(body=rf"(?:{words})"), folded)
        if not out and value == "internship":
            out = _spans(rf"(?<![a-z0-9])(?:{words})\s?(?:$|[-–—(\[|·,/])", folded)
        return out
    plain = _EMPLOYMENT_PLAIN.get(value)
    out = _spans(plain, folded) if plain else []
    stated = re.compile(_EMPLOYMENT_STATED.format(w=rf"(?:{words})", role=_ROLE))
    return out + [span for at, s in _sentences(folded) for span in _spans(stated, s, at)]


_STATES = {
    "work_mode": _states_work_mode,
    "seniority": _states_seniority,
    "employment_type": _states_employment,
}
_KEYWORDS = {
    "work_mode": _MODE_FORMS,
    "seniority": _ADJECTIVE_LEVELS | _NOUN_LEVELS,
    "employment_type": _EMPLOYMENT_WORDS,
}


def _check_enum(name: str, value: str, found: Found, source: Source) -> str | None:
    """A reason code, or None when the quote states the value and the posting does not negate it.

    Every place the quote stands at must pass: a short quote is not read where it suits.
    """
    reasons = (_check_enum_at(name, value, each, source) for each in source.occurrences(found))
    return next((reason for reason in reasons if reason), None)


def _check_enum_at(name: str, value: str, found: Found, source: Source) -> str | None:
    context = source.around(found)

    def live(spans: list[Span]) -> bool:
        return any(not _negated(context, a, b) for a, b in spans)

    stated = _STATES[name](value, found, source)
    if live(stated):
        return None
    # A keyword that states nothing is "negated" when that is why: "this role is not remote".
    keyword = rf"(?<![a-z0-9])(?:{_KEYWORDS[name][value]})(?![a-z0-9])"
    mentions = stated or _spans(keyword, _fold(found.quote))
    return "value_negated" if mentions and not live(mentions) else "value_not_stated"


# ---- location --------------------------------------------------------------------------

# The cue must lead to the value: "based in Lisbon", not "based on Python" and not a cue
# somewhere else in the sentence. Written for norm_name text: lower case, no punctuation.
_LOCATION_CUE = (
    "location|locations|located in|based in|based out of|office in|offices in|office|"
    "headquartered in|hq in|headquarters in|candidates in|candidates from|candidates based in|"
    "residents of|residents in|relocate to|relocation to|remote in|remote from|remote within|"
    "anywhere in|onsite in|on site in|hybrid in|live in|living in|reside in|"
    "sede em|localizacao|local de trabalho|cidade|baseado em|baseada em|escritorio em|"
    "residentes em|residentes no|residentes na"
)


def _check_location(value: str, found: Found, source: Source) -> str | None:
    if not _states_location(value, found):
        return "location_not_stated"
    # "No relocation to Lisbon", "we do not have an office in Berlin".
    places = _spans(rf"(?<![a-z0-9]){re.escape(_fold(value))}(?![a-z0-9])", _fold(found.quote))
    for each in source.occurrences(found):
        context = source.around(each)
        if places and all(_negated(context, a, b) for a, b in places):
            return "value_negated"
    return None


def _states_location(value: str, found: Found) -> bool:
    name = norm_name(value)
    quote = norm_name(found.quote)
    if not name or f" {name} " not in f" {quote} ":
        return False
    # A short value is a code (US, UK, SP): it must be written exactly so, not found in "us".
    if len(value) <= 3 and not re.search(rf"(?<![^\W_]){re.escape(value)}(?![^\W_])", found.quote):
        return False
    # "Engineer - Berlin", "Engineer (Berlin)", "Engineer, Berlin"
    delimited = rf"[-–—(|·,@/]\s*{re.escape(_fold(value))}"
    if found.where == "title" and re.search(delimited, _fold(found.quote)):
        return True
    # Up to three words may stand between the cue and the place: "office in the city of".
    led = rf"(?<![a-z0-9])(?:{_LOCATION_CUE})(?: [a-z0-9]+){{0,3}} {re.escape(name)}(?![a-z0-9])"
    return bool(re.search(led, quote))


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
# Pay wording. A period alone is not on this list: "costs $2M per year" has one.
_PAY_CUE = _rx(
    "salary", "salaries", "compensation", "base salary", "base pay", "pay range", "pay band",
    "pay scale", "pay rate", "rate of pay", "annual pay", "total pay", "pay is", "pay of",
    "pays", "paying", "wage", "wages", "remuneration", "ote", "on target earnings",
    "hourly rate", "day rate", "daily rate", "salario", "salarios", "remuneracao",
    "faixa salarial", "bolsa",
)  # fmt: skip
# A period attached to the amount also makes it pay: "R$ 18.000/mês", "$150,000 per year".
_PAY_PERIOD = re.compile(
    r"\s?(?:(?:/\s?|per\s|a\s|an\s|por\s|ao\s|each\s)"
    r"(?:year|yr|annum|month|mo|week|wk|day|hour|hr|h|ano|mes|semana|dia|hora)"
    r"|annually|yearly|monthly|weekly|hourly|mensal|mensais|anual|anuais)(?![a-z0-9])"
)
# Money a posting mentions that is not what the job pays.
_NOT_PAY = _rx(
    "funding", "funded", "raised", "raise", "raising", "series [a-h]", "seed", "valuation",
    "valued", "worth", "market cap", "revenue", "arr", "burn", "runway", "budget", "cost",
    "costs", "spend", "spending", "expenses", "savings", "customers", "users", "clients",
    "employees", "headcount", "investors", "investment", "years of experience",
    "anos de experiencia", "bonus", "bonuses", "bonificacao", "premiacao", "plr", "stipend",
    "stipends", "allowance", "allowances", "benefit", "benefits", "beneficio", "beneficios",
    "perk", "perks", "equity", "stock", "rsu", "rsus", "options", "signing", "sign on",
    "relocation", "reimbursement", "reimburse", "reimbursed", "grant", "grants", "learning",
    "education", "training", "wellness", "home office", "equipment", "referral", "reward",
    "rewards", "prize", "auxilio", "vale", "ajuda de custo", "401k", "tuition", "commission",
    "commissions", "comissao", "comissoes", "incentive", "incentives",
)  # fmt: skip
# What an amount is, said right after it: "$10,000/yr bonus", "(bonus)", "in equity", "as an
# annual bonus", "in company stock", ", paid as a bonus". One word may stand in between, but
# not one that adds a second thing to the salary: "$120,000/yr plus bonus", "and equity",
# "with benefits", "mais benefícios" leave the amount a salary, and so does a comma that
# opens a new clause (", benefits include health").
_ALSO = r"(?:plus|and|with|mais|e|com)"
_NOT_PAY_NEXT = re.compile(
    r"\s?\(?(?:,\s(?=(?:paid|given|granted)\s))?(?:(?:paid|given|granted)\s)?"
    rf"(?:as\san?\s|in\scompany\s)?(?:(?!{_ALSO}\s)[a-z][a-z-]*\s)?{_NOT_PAY.pattern}"
)
# A benefit word directly before the pay word names something that is not the salary:
# "Equity compensation", "Bonus pay", "Relocation pay".
_NOT_PAY_COMPOUND = re.compile(rf"{_NOT_PAY.pattern}[\s-]$")
# A currency code written after the period: "$5,100/mo - $6,100/mo CAD".
_CODE_AFTER_PERIOD = re.compile(r"\s?\(?([A-Z]{3})(?![A-Za-z0-9])")
# Pay the posting reports that is not the pay of the role: "the CEO earns $500,000",
# "our founders' salary is $1 per year", "our interns earn $20 per hour". Read on the
# sentence of the posting, like negation. A posting for that very job is not someone else:
# the title is checked for the word.
_SOMEONE_ELSE = (
    r"(?:ceo|cto|cfo|coo|cio|cmo|cpo|chief [a-z]+ officer|co[\s-]?founders?|founders?|president|"
    r"chairman|chairwoman|board members?|executives?|vp|vice president|boss|predecessor|"
    r"competitors?|colleagues|peers|teammates|(?:your|our|hiring) (?:manager|director|lead|"
    r"supervisor)|fundador(?:es|a|as)?|socios?|presidente|diretoria)"
)
_PAY_NOUN = (
    r"(?:salary|salaries|pay|compensation|remuneration|package|earnings|salario|remuneracao)"
)
_PAY_VERB = (
    r"(?:earn(?:s|ed)?|ma(?:kes?|de)|(?:is|are|was|were|gets?) paid|receive[sd]?|takes? home|"
    r"ganha[m]?|recebe[m]?)"
)
# What may stand between the person and the verb: a name, an aside, "of the company
# currently". A new subject or a new clause may not: "reporting to the CEO, you will earn",
# "work with the CEO and earn".
_ASIDE = (
    r"(?:(?!(?<![a-z0-9])(?:you|your|we|this|voce|sua|seu|and|e)(?![a-z0-9]))[^.!?\n;:]){0,60}?"
    r"(?<![a-z0-9])"
)
_PAY_OF_SOMEONE_ELSE = [
    re.compile(pattern)
    for pattern in (
        rf"(?<![a-z0-9])(?P<who>{_SOMEONE_ELSE})(?:'s?)?(?![a-z0-9]){_ASIDE}{_PAY_VERB}(?![a-z0-9])",
        rf"(?<![a-z0-9])(?P<who>{_SOMEONE_ELSE})(?:'s?)?\s(?:[a-z]+\s){{0,3}}{_PAY_NOUN}(?![a-z0-9])",
        rf"(?<![a-z0-9])(?:{_PAY_NOUN}|{_PAY_VERB})\s(?:of|for|to|do|da|dos|das|de)\s"
        rf"(?:(?:the|our|a|an|o|os|as|noss[oa]s?)\s)?(?P<who>{_SOMEONE_ELSE})(?![a-z0-9])",
        # Any group of people: "our interns earn", "os estagiários recebem".
        r"(?<![a-z0-9])(?:our|the|their|other|most|some|noss[oa]s|os|as)\s(?P<who>[a-z]+s)\s"
        r"(?:[a-z]+\s){0,2}(?:earn|are paid|get paid|receive|take home|ganham|recebem)"
        r"(?![a-z0-9])",
    )
]


# Words a title may open with before it names the job: "Senior VP of Sales".
_TITLE_LEAD = (
    r"\W*(?:(?:senior|sr|junior|jr|associate|assistant|deputy|executive|global|regional|group|"
    r"vice)\W+)*"
)


def _pay_of_someone_else(sentence: str, title: str) -> bool:
    for index, pattern in enumerate(_PAY_OF_SOMEONE_ELSE):
        for m in pattern.finditer(sentence):
            who = re.escape(m.group("who").split()[-1].removesuffix("s"))
            if index < 3:
                # "VP of Engineering" is the VP; "Executive Assistant to the CEO" is not the CEO.
                own = re.match(rf"{_TITLE_LEAD}{who}", title)
            else:
                own = re.search(rf"(?<![a-z0-9]){who}", title) and not re.search(
                    rf"(?<![a-z0-9])(?:to|of|for|with|under)\s(?:[a-z]+\s){{0,2}}{who}", title
                )
            if not own:
                return True
    return False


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


# A range whose two ends each carry the period: "$150,000.00/yr - $200,000.00/yr",
# "R$ 8.000,00/mês - R$ 12.000,00/mês". Fewer joiners than a plain range: "and", "a" and
# "e" between two complete rates read as two rates, not one.
_PERIODIC_JOIN = re.compile(r"\s?(?:-|–|—|to|ate)\s?")
_PERIOD_UNIT = {
    "year": ("year", "yr", "annum", "annually", "yearly", "ano", "anual", "anuais"),
    "month": ("month", "mo", "monthly", "mes", "mensal", "mensais"),
    "week": ("week", "wk", "weekly", "semana"),
    "day": ("day", "dia"),
    "hour": ("hour", "hr", "h", "hourly", "hora"),
}
_UNIT_OF = {word: unit for unit, words in _PERIOD_UNIT.items() for word in words}


def _attached_period(folded: str) -> tuple[str, int] | None:
    """(unit, length) of the pay period that opens a folded text, if one does."""
    m = _PAY_PERIOD.match(folded)
    if not m:
        return None
    unit = _UNIT_OF.get(re.split(r"[/\s]+", m.group().strip())[-1])
    return (unit, m.end()) if unit else None


def _periodic_range(quote: str, previous: dict, amount: dict) -> bool:
    """Whether two amounts are the ends of one range that states its period on both.

    Both periods must be the same unit and the currency marks must not disagree, so
    "$60/hr - $120,000/yr" and "$5,000/mo - R$ 8.000/mês" stay two amounts.
    """
    gap = _fold(quote[previous["end"] : amount["start"]])
    first = _attached_period(gap)
    if not first or not _PERIODIC_JOIN.fullmatch(gap[first[1] :]):
        return False
    second = _attached_period(_fold(quote[amount["end"] :]))
    if not second or second[0] != first[0]:
        return False
    return all(a & b for a in previous["marks"] for b in amount["marks"])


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
        if previous and (
            _RANGE.fullmatch(quote[previous["end"] : amount["start"]])
            or (len(groups[-1]) == 1 and _periodic_range(quote, previous, amount))
        ):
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
        out.append(
            {
                "values": [a["value"] for a in group],
                "marks": marks,
                "start": group[0]["start"],
                "end": group[-1]["end"],
            }
        )
    return out


def _check_salary(item: dict, found: Found, source: Source) -> dict | str:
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
    values, marks = groups[0]["values"], list(groups[0]["marks"])
    tail = quote[groups[0]["end"] :]
    attached = _PAY_PERIOD.match(_fold(tail))
    if attached and len(_fold(tail)) == len(tail):
        code = _CODE_AFTER_PERIOD.match(tail, attached.end())
        if code and code.group(1) in _CODES:
            marks.append({code.group(1)})
    # Every mark must allow the currency, and a bare "$" next to an explicit code follows it.
    explicit = [m for m in marks if m != {"USD"} or "$" not in quote]
    if any(currency not in m for m in (explicit or marks)):
        return "salary_currency_mismatch"
    cue = bool(_PAY_CUE.search(folded) or attached)
    if _NOT_PAY.search(folded):
        return "salary_not_pay"
    # The sentence of the posting around the amount, at every place the quote stands, so a
    # narrower quote changes nothing: "$10,000/yr" out of "Annual bonus: $10,000/yr" is
    # still a bonus.
    start, end = (len(_fold(quote[: groups[0][key]])) for key in ("start", "end"))
    occurrences = source.occurrences(found)
    if not occurrences and not cue:
        return "salary_not_pay"
    for each in occurrences:
        context = source.around(each)
        if _negated(context, start, end):
            return "value_negated"
        first, last = context.sentence(context.base + start)
        sentence = context.clean[first:last]
        if _pay_of_someone_else(sentence, _fold(source.title)):
            return "salary_of_someone_else"
        # The quote must carry the pay wording itself, or the period on the amount: a
        # salary named elsewhere in the sentence does not make every amount in it pay
        # ("a competitive salary plus $5,200 for a laptop"). What the sentence adds is
        # only a reason to refuse: the last such word before the amount decides ("Annual
        # bonus: $10,000/yr", but "No bonus, but salary is $150,000"), or a word right
        # after it ("$10,000 bonus"). Benefits named later say nothing about this amount.
        before = sentence[: context.base + start - first]
        after = sentence[context.base + end - first :]
        unit = _PAY_PERIOD.match(after)
        after = after[unit.end() :] if unit else after
        stated = other = 0
        for m in _PAY_CUE.finditer(before):
            if _NOT_PAY_COMPOUND.search(before[: m.start()]):
                other = max(other, m.end())
            else:
                stated = max(stated, m.end())
        other = max([other, *(m.end() for m in _NOT_PAY.finditer(before))])
        if other > stated or _NOT_PAY_NEXT.match(after) or not cue:
            return "salary_not_pay"
        # An amount with nothing but its period, in a list a benefit line introduces.
        if not stated and not _PAY_CUE.search(folded) and _NOT_PAY.search(context.header):
            return "salary_not_pay"
        # The two ends of a range stand on one line: two list items are two amounts.
        if found.where != "title" and len(values) == 2:
            at = each.start + groups[0]["start"], each.start + groups[0]["end"] - 1
            if source.line_at(at[0]) != source.line_at(at[1]):
                return "salary_several_amounts"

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
            checked = _check_salary(item, found, source)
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
                reason = _check_location(value, found, source)
            elif value not in _ENUMS[name]:
                reason = "value_not_allowed"
            else:
                reason = _check_enum(name, value, found, source)
            if reason:
                reject(name, reason)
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
