"""Text helpers: HTML to plain text, whitespace canonicalization, key normalization."""

from __future__ import annotations

import hashlib
import re
import unicodedata
from html.parser import HTMLParser

_BLOCK = {
    "p", "div", "br", "li", "ul", "ol", "h1", "h2", "h3", "h4", "h5", "h6",
    "tr", "table", "section", "article", "header", "footer", "blockquote", "pre", "hr",
}  # fmt: skip
_SKIP = {"script", "style", "noscript", "template"}
_ZERO_WIDTH = dict.fromkeys(map(ord, "​‌‍⁠﻿"))


class _TextExtractor(HTMLParser):
    def __init__(self) -> None:
        super().__init__(convert_charrefs=True)
        self.parts: list[str] = []
        self._skip = 0

    def handle_starttag(self, tag: str, attrs: list) -> None:
        if tag in _SKIP:
            self._skip += 1
        elif tag in _BLOCK:
            self.parts.append("\n- " if tag == "li" else "\n")

    def handle_endtag(self, tag: str) -> None:
        if tag in _SKIP:
            self._skip = max(0, self._skip - 1)
        elif tag in _BLOCK:
            self.parts.append("\n")

    def handle_data(self, data: str) -> None:
        if not self._skip:
            self.parts.append(data)


def html_to_text(html: str) -> str:
    """Render HTML as plain text. Scripts and styles are dropped, never executed."""
    parser = _TextExtractor()
    parser.feed(html or "")
    parser.close()
    return clean_text("".join(parser.parts))


def clean_text(text: str) -> str:
    """Canonical stored form: NFC, no zero-width characters, trimmed lines, single blank lines."""
    text = unicodedata.normalize("NFC", text or "").translate(_ZERO_WIDTH)
    lines = [re.sub(r"[^\S\n]+", " ", line).strip() for line in text.splitlines()]
    out: list[str] = []
    for line in lines:
        if line or (out and out[-1]):
            out.append(line)
    return "\n".join(out).strip()


def collapse(text: str) -> str:
    """Whitespace-insensitive form used to compare a quote with its source."""
    text = unicodedata.normalize("NFC", text or "").translate(_ZERO_WIDTH)
    return re.sub(r"\s+", " ", text).strip()


def strip_accents(text: str) -> str:
    return "".join(c for c in unicodedata.normalize("NFKD", text) if not unicodedata.combining(c))


def norm_name(text: str) -> str:
    """Comparison key for company names, titles and locations."""
    return re.sub(r"[^a-z0-9]+", " ", strip_accents(text or "").casefold()).strip()


_SKILL_SPECIAL = {"c++": "cpp", "c#": "csharp", ".net": "dotnet", "f#": "fsharp"}


def skill_key(text: str) -> str:
    """Normalized skill key: lowercase kebab, the same shape the career notes use."""
    raw = strip_accents(text or "").casefold().strip()
    for needle, repl in _SKILL_SPECIAL.items():
        raw = raw.replace(needle, f" {repl} ")
    return re.sub(r"[^a-z0-9]+", "-", raw).strip("-")


def sha256(text: str) -> str:
    return hashlib.sha256(text.encode("utf-8")).hexdigest()
