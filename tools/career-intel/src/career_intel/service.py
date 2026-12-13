"""The operations behind the CLI. Each returns (trusted, untrusted) for output.emit."""

from __future__ import annotations

import difflib
import json
import sqlite3
import time
from collections.abc import Callable
from typing import Any

from . import db, extract, match, profile, store, urls
from .config import Config
from .errors import CareerIntelError, NotFoundError, PolicyError, UpstreamError, UsageError
from .fetch import Fetcher, GuestAnswer, Transport
from .model import Posting
from .sources import ATS, jobspy_source, jsonld, linkedin_guest
from .textutil import clean_text, collapse, norm_name, sha256

_COMPANY_NOISE = {"inc", "llc", "ltd", "ltda", "sa", "corp", "corporation", "co", "gmbh", "the"}
_NULLABLE = ("location", "work_mode", "seniority", "employment_type")

# How alike two titles must be for an original posting to stand in for LinkedIn's copy.
_SAME_TITLE = 0.92

# Why a LinkedIn link ended on the sender-assisted path. Fixed text per outcome.
_LINKEDIN_REASONS = {
    "disabled": "LinkedIn is not fetched: the linkedin_guest source is off. The link was "
    "reduced to its job id, which is not in the local cache yet.",
    "no_job_id": "This LinkedIn link carries no job id, so there is nothing to look up.",
    "no_job": "The short link does not lead to a LinkedIn job posting.",
    "cooldown": "LinkedIn turned this tool away recently. No request is made until the "
    "cooldown ends.",
    "daily_cap": "Today's cap of LinkedIn requests is used up. No request was made.",
    "blocked": "LinkedIn turned the request away (rate limit, login wall or a redirect off "
    "the job). A cooldown started. Do not try again.",
    "not_found": "LinkedIn has no public posting under that job id. It may be closed.",
    "unreadable": "LinkedIn answered, but the page carries no readable posting.",
    "upstream_error": "LinkedIn answered with an error. A cooldown started. Do not try again.",
    "network_error": "The request to LinkedIn failed.",
}
_LINKEDIN_STEPS = [
    "Ask the sender, in one short message, for the company name and the job title, "
    "or for a screenshot / the pasted description.",
    "With company and title: write them to a request file and run career-intel probe "
    "with that file on stdin.",
    "With pasted or screenshot text: write company, title, text and this LinkedIn "
    "job id to a request file and run career-intel ingest-text with it on stdin.",
]


def canonical_url(source: str, org: str, job_id: str) -> str:
    """A locator `resolve` understands, whatever URL the company shows on its own site."""
    return {
        "greenhouse": f"https://boards.greenhouse.io/{org}/jobs/{job_id}",
        "lever": f"https://jobs.lever.co/{org}/{job_id}",
        "ashby": f"https://jobs.ashbyhq.com/{org}/{job_id}",
    }[source]


def slug_candidates(company: str) -> list[tuple[str, str]]:
    """(slug, basis) guesses for a company's ATS board. 'partial' guesses need confirmation."""
    words = [w for w in norm_name(company).split() if w not in _COMPANY_NOISE]
    if not words:
        return []
    out = [("".join(words), "exact")]
    if len(words) > 1:
        out.append(("-".join(words), "exact"))
        if len(words[0]) >= 3:
            out.append((words[0], "partial"))
    return out


def similarity(a: str, b: str) -> float:
    a, b = norm_name(a), norm_name(b)
    if not a or not b:
        return 0.0
    ratio = difflib.SequenceMatcher(None, a, b).ratio()
    ta, tb = set(a.split()), set(b.split())
    overlap = len(ta & tb) / len(ta | tb)
    return round(max(ratio, overlap), 3)


class App:
    def __init__(
        self,
        config: Config,
        conn: sqlite3.Connection | None = None,
        transport: Transport | None = None,
        clock: Callable[[], float] = time.time,
        sleep: Callable[[float], None] = time.sleep,
    ) -> None:
        self.config = config
        self.conn = conn or db.connect(config.db_path)
        self.clock = clock
        self.fetcher = Fetcher(self.conn, config, transport, clock, sleep)

    def now(self) -> str:
        return time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(self.clock()))

    def close(self) -> None:
        self.conn.close()

    # ---- views -------------------------------------------------------------------------

    def job_view(self, job_id: int, with_text: bool = False, **extra: Any) -> tuple[dict, dict]:
        job = self.conn.execute("SELECT * FROM v_jobs_all WHERE id = ?", (job_id,)).fetchone()
        if not job:
            raise NotFoundError("not_found")
        origins = {
            r["field"]: r["origin"]
            for r in self.conn.execute(
                "SELECT field, origin FROM job_field_evidence WHERE job_id = ?", (job_id,)
            )
        }
        quotes = {
            r["field"]: r["quote"]
            for r in self.conn.execute(
                "SELECT field, quote FROM job_field_evidence WHERE job_id = ? AND quote IS NOT NULL",
                (job_id,),
            )
        }
        salary = None
        if job["salary_currency"] and (job["salary_min"] or job["salary_max"]):
            salary = {
                "min": job["salary_min"], "max": job["salary_max"],
                "currency": job["salary_currency"], "period": job["salary_period"],
            }  # fmt: skip
        not_published = [f for f in _NULLABLE if job[f] is None] + ([] if salary else ["salary"])
        reqs = self.conn.execute(
            "SELECT kind, quote, normalized_skill AS skill FROM job_requirements "
            "WHERE job_id = ? ORDER BY id",
            (job_id,),
        ).fetchall()
        trusted = {
            "ok": True,
            **extra,
            "job_id": job["id"],
            "source": job["source"],
            "provenance": job["provenance"],
            "priority_role": job["priority_role"],
            "work_mode": job["work_mode"],
            "seniority": job["seniority"],
            "employment_type": job["employment_type"],
            "salary": salary,
            "not_published": not_published,
            "field_origins": origins,
            "published_at": job["published_at"],
            "first_seen_at": job["first_seen_at"],
            "last_seen_at": job["last_seen_at"],
            "closed_at": job["closed_at"],
            "duplicate_of": job["duplicate_of"],
            "extracted_at": job["extracted_at"],
            "requirements_stored": len(reqs),
            "description_chars": len(job["description_text"]),
        }
        untrusted: dict[str, Any] = {
            "title": job["title"],
            "company": job["company"],
            "location": job["location"],
            "department": job["department"],
            "url": job["url"],
        }
        if quotes:
            untrusted["field_quotes"] = quotes
        if reqs:
            untrusted["requirements"] = [dict(r) for r in reqs]
        if with_text:
            untrusted["description_text"] = job["description_text"]
        return trusted, untrusted

    # ---- resolve -----------------------------------------------------------------------

    def resolve(self, url: str, linkedin: str | None = None, company: str | None = None,
                with_text: bool = True) -> tuple[dict, Any]:  # fmt: skip
        target = urls.classify(url)
        now = self.now()
        if target.kind == "linkedin":
            return self._resolve_linkedin(target, now, with_text)
        ref = store.linkedin_ref(linkedin) if linkedin else None

        if target.kind in ATS:
            if not target.org or not target.job_id:
                raise UsageError("not_a_posting")
            posting = self._fetch_ats_job(target)
        else:
            page = self.fetcher.get(target.url, accept="text/html,application/xhtml+xml")
            if page.status != 200:
                raise NotFoundError("page_gone", http_status=page.status)
            found = jsonld.parse_page(page.final_url, page.text())
            if not found:
                raise NotFoundError("no_jsonld")
            posting = found[0]

        if company and not posting.company:
            posting.company = collapse(company)
        with db.tx(self.conn):
            job_id, status = store.upsert(self.conn, self.config, posting, now)
            if ref:
                store.link_ref(self.conn, "linkedin", ref, job_id, now)
            db.log_event(
                self.conn, now, "resolved", f"job {job_id} via {posting.source} ({status})"
            )
        return self.job_view(job_id, with_text, status=status, linkedin_job_id=ref)

    def _fetch_ats_job(self, target: urls.JobUrl) -> Posting:
        module = ATS[target.kind]
        single = module.job_url(target.org, target.job_id, target.region)
        result = self.fetcher.get(single or module.board_url(target.org, target.region))
        if result.status != 200:
            raise NotFoundError("posting_gone", http_status=result.status)
        posting = module.parse_job(target.org, target.job_id, result.text())
        if not posting:
            raise NotFoundError("posting_gone")
        if not posting.title or not posting.description_text:
            raise UpstreamError("malformed_response")
        return posting

    def _resolve_linkedin(self, target: urls.JobUrl, now: str, with_text: bool) -> tuple[dict, Any]:
        """Cache first, then the linkedin_guest source when the owner enabled it, and
        otherwise (or when that source may not or could not read it) the sender."""
        guest = self.fetcher.linkedin
        enabled = self.config.linkedin_guest
        job_id, answer = target.job_id, None
        if not job_id and enabled and target.short:
            answer = guest.short_link(target.short)
            job_id = answer.job_id
        if not job_id:
            return self._needs_sender(None, answer.outcome if answer else "no_job_id", answer)

        row = self.conn.execute(
            "SELECT job_id FROM job_refs WHERE kind = 'linkedin' AND ref = ?", (job_id,)
        ).fetchone()
        if row and row["job_id"]:
            with db.tx(self.conn):
                store.link_ref(self.conn, "linkedin", job_id, None, now)
            return self.job_view(
                row["job_id"], with_text, status="resolved_from_cache", fetched=False,
                linkedin_job_id=job_id,
            )  # fmt: skip

        spent = answer.requests if answer else 0
        if enabled:
            answer = guest.job(job_id)
            answer.requests += spent
            if answer.page:
                return self._store_linkedin(job_id, answer, now, with_text)
        with db.tx(self.conn):
            store.link_ref(self.conn, "linkedin", job_id, None, now)
            db.log_event(self.conn, now, "linkedin_unresolved", job_id)
        return self._needs_sender(job_id, answer.outcome if answer else "disabled", answer)

    def _guest_info(self, outcome: str, answer: GuestAnswer | None) -> dict:
        state = self.fetcher.linkedin.state()
        return {
            "enabled": state["enabled"],
            "outcome": outcome,
            "requests": answer.requests if answer else 0,
            "from_cache": bool(answer and answer.from_cache),
            "cooldown_until": state["cooldown_until"],
        }

    def _needs_sender(self, job_id: str | None, outcome: str,
                      answer: GuestAnswer | None) -> tuple[dict, Any]:  # fmt: skip
        return {
            "ok": True, "status": "needs_sender_input",
            "fetched": bool(answer and answer.requests),
            "linkedin_job_id": job_id,
            "linkedin_guest": self._guest_info(outcome, answer),
            "reason": _LINKEDIN_REASONS[outcome],
            "next_steps": _LINKEDIN_STEPS,
        }, None  # fmt: skip

    def _store_linkedin(self, linkedin_id: str, answer: GuestAnswer, now: str,
                        with_text: bool) -> tuple[dict, Any]:  # fmt: skip
        """Keep the original posting when it can be found, LinkedIn's copy otherwise."""
        page = answer.page
        posting = self._original_posting(page)
        outcome = "original_posting" if posting else "linkedin_page"
        if posting is None:
            posting = linkedin_guest.to_posting(linkedin_id, page)
        elif not posting.company and page.company:
            posting.company = page.company
        with db.tx(self.conn):
            job_id, status = store.upsert(self.conn, self.config, posting, now)
            store.link_ref(self.conn, "linkedin", linkedin_id, job_id, now)
            db.log_event(
                self.conn, now, "resolved",
                f"job {job_id} via {posting.source} ({status}), from linkedin {linkedin_id}",
            )  # fmt: skip
        trusted, untrusted = self.job_view(
            job_id, with_text, status=status, fetched=answer.requests > 0,
            linkedin_job_id=linkedin_id, linkedin_guest=self._guest_info(outcome, answer),
        )  # fmt: skip
        if page.apply_url:
            untrusted["apply_url"] = page.apply_url
        return trusted, untrusted

    def _original_posting(self, page: linkedin_guest.GuestPage) -> Posting | None:
        """The posting where the company published it, when LinkedIn's copy points there.

        First the application link, when it is a Greenhouse, Lever or Ashby posting or an
        allowlisted careers page (JSON-LD), and only if what it holds carries this title. Then the company's ATS
        boards, only when `probe` finds one posting it would not ask the sender to confirm.
        Any failure on the way means LinkedIn's copy is kept: never a similar-looking job.
        """
        if page.apply_url:
            target = urls.classify(page.apply_url)
            try:
                if target.kind in ATS:
                    if target.org and target.job_id:
                        found = self._fetch_ats_job(target)
                        # The link is LinkedIn's word for where to apply, not proof of which
                        # posting that is: a link to another job must not replace this one.
                        if similarity(found.title, page.title) >= _SAME_TITLE:
                            return found
                elif target.kind == "page":
                    answer = self.fetcher.get(target.url, accept="text/html,application/xhtml+xml")
                    if answer.status == 200:
                        for found in jsonld.parse_page(answer.final_url, answer.text()):
                            if similarity(found.title, page.title) >= _SAME_TITLE:
                                return found
            except CareerIntelError:
                pass
        if page.company:
            try:
                trusted, listed = self.probe(page.company, page.title)
                if (
                    trusted["status"] == "found"
                    and not trusted["needs_confirmation"]
                    and listed["candidates"]
                ):
                    top = urls.classify(listed["candidates"][0]["resolve_with"])
                    return self._fetch_ats_job(top)
            except CareerIntelError:
                pass
        return None

    # ---- probe -------------------------------------------------------------------------

    def probe(self, company: str, title: str | None = None) -> tuple[dict, Any]:
        slugs = slug_candidates(company)
        if not slugs:
            raise UsageError("bad_company")
        key = norm_name(company)
        local = []
        for row in self.conn.execute(
            "SELECT id, title, company, location, closed_at FROM v_jobs_all "
            "WHERE company IS NOT NULL ORDER BY last_seen_at DESC"
        ):
            name = norm_name(row["company"])
            if name == key or key in name.split() or name in key.split():
                score = similarity(title, row["title"]) if title else None
                if score is None or score >= 0.6:
                    local.append({"job_id": row["id"], "title": row["title"],
                                  "company": row["company"], "location": row["location"],
                                  "closed": bool(row["closed_at"]), "similarity": score})  # fmt: skip
        local.sort(key=lambda m: -(m["similarity"] or 0))

        boards, candidates, errors = [], [], []
        for ats, module in ATS.items():
            for slug, basis in slugs:
                try:
                    result = self.fetcher.get(module.board_url(slug))
                    if result.status != 200:
                        continue
                    postings = module.parse_board(slug, result.text())
                except CareerIntelError as exc:
                    if isinstance(exc, PolicyError):
                        raise
                    errors.append({"ats": ats, "org": slug, "error": exc.code})
                    continue
                if not postings:
                    continue
                boards.append({"ats": ats, "org": slug, "slug_basis": basis,
                               "postings": len(postings)})  # fmt: skip
                for p in postings:
                    score = similarity(title, p.title) if title else None
                    if title and score < 0.5:
                        continue
                    if not title and not store.priority_role(self.config, p.title):
                        continue
                    candidates.append({
                        "ats": ats, "org": slug, "title": p.title, "location": p.location,
                        "company": p.company, "similarity": score,
                        "resolve_with": canonical_url(ats, slug, p.external_id),
                    })  # fmt: skip
        candidates.sort(key=lambda c: (-(c["similarity"] or 0), c["title"]))
        candidates = candidates[:8]

        reasons = []
        if len(boards) > 1:
            reasons.append("more than one ATS board matches this company name")
        if any(b["slug_basis"] == "partial" for b in boards):
            reasons.append("a board was found only by the first word of the company name")
        if not title:
            reasons.append("no title was given, so no single posting can be selected")
        elif not candidates:
            reasons.append("no posting on the boards found resembles the title")
        else:
            top = candidates[0]["similarity"]
            if top < 0.92:
                reasons.append("the best title match is not close enough to be sure")
            if len(candidates) > 1 and candidates[1]["similarity"] > top - 0.1:
                reasons.append("several postings have near-identical titles")
        trusted = {
            "ok": True,
            "status": "found" if boards else "not_found",
            "boards_found": len(boards),
            "candidates_listed": len(candidates),
            "local_matches": len(local),
            "needs_confirmation": bool(boards) and bool(reasons),
            "confirmation_reasons": reasons if boards else [],
            "source_errors": len(errors),
            "next_step": (
                "Confirm the company and posting with the sender, then resolve the chosen "
                "candidate's resolve_with URL." if boards and reasons
                else "Resolve the top candidate's resolve_with URL." if boards
                else "No public Greenhouse, Lever or Ashby board matches. Ask the sender for "
                     "the careers page link, a paste or a screenshot."
            ),
        }  # fmt: skip
        return trusted, {
            "boards": boards, "candidates": candidates, "local_matches": local[:5],
            "source_errors": errors,
        }  # fmt: skip

    # ---- boards ------------------------------------------------------------------------

    def board(self, ats: str, org: str, query: str | None = None, do_store: bool = False,
              store_all: bool = False, company: str | None = None,
              limit: int = 40) -> tuple[dict, Any]:  # fmt: skip
        ats = ats.lower()
        if ats not in ATS:
            raise UsageError("bad_ats")
        result = self.fetcher.get(ATS[ats].board_url(org))
        if result.status != 200:
            raise NotFoundError("board_not_found", http_status=result.status)  # fmt: skip
        postings = ATS[ats].parse_board(org, result.text())
        now = self.now()
        needle = norm_name(query) if query else None

        def wanted(p: Posting) -> bool:
            if needle:
                return needle in norm_name(p.title)
            return store_all or store.priority_role(self.config, p.title) is not None

        known = {
            r["external_id"]: r["id"]
            for r in self.conn.execute(
                "SELECT id, external_id FROM jobs WHERE source = ? AND org = ?", (ats, org)
            )
        }
        counts = {"new": 0, "updated": 0, "fields_updated": 0, "unchanged": 0}
        ids: dict[str, int] = dict(known)
        with db.tx(self.conn):
            for p in postings:
                if not p.title or not p.description_text:
                    continue
                if company and not p.company:
                    p.company = collapse(company)
                if p.external_id in known or (do_store and wanted(p)):
                    job_id, status = store.upsert(self.conn, self.config, p, now)
                    ids[p.external_id] = job_id
                    counts[status] += 1
            # A posting is closed only when a complete listing no longer has it. An entry
            # that could not be read may be any stored posting, so nothing is closed then.
            closed = 0
            if not postings.skipped:
                seen = {p.external_id for p in postings}
                closed = store.mark_closed(self.conn, ats, org, seen, now)
            db.log_event(self.conn, now, "board", f"{ats}/{org}: {len(postings)} listed, {counts}")

        shown = [p for p in postings if not needle or needle in norm_name(p.title)]
        shown.sort(key=lambda p: (store.priority_role(self.config, p.title) is None,
                                  -(time_key(p.published_at))))  # fmt: skip
        listing = [
            {
                "job_id": ids.get(p.external_id),
                "title": p.title,
                "location": p.location,
                "priority_role": store.priority_role(self.config, p.title),
                "published_at": p.published_at,
                "resolve_with": canonical_url(ats, org, p.external_id),
            }
            for p in shown[:limit]
        ]
        trusted = {
            "ok": True, "ats": ats, "from_cache": result.from_cache,
            "postings_listed": len(postings), "matching": len(shown), "shown": len(listing),
            "priority_postings": sum(
                1 for p in postings if store.priority_role(self.config, p.title)
            ),
            "stored": counts, "closed": closed, "unreadable_entries": postings.skipped,
        }  # fmt: skip
        return trusted, {"org": org, "postings": listing}

    def refresh(self) -> tuple[dict, Any]:
        if not self.config.boards:
            raise UsageError("no_boards")
        results = []
        for b in self.config.boards:
            try:
                trusted, _ = self.board(b.ats, b.org, do_store=True, store_all=b.store_all,
                                        company=b.company)  # fmt: skip
                # ats and org here are the owner's own config values.
                results.append({"ats": b.ats, "org": b.org,
                                **{k: trusted[k] for k in ("postings_listed", "priority_postings",
                                                           "stored", "closed")}})  # fmt: skip
            except CareerIntelError as exc:
                results.append({"ats": b.ats, "org": b.org, "error": exc.code})
            except Exception:  # noqa: BLE001 - one board must not abort the others
                results.append({"ats": b.ats, "org": b.org, "error": "internal_error"})
        return {"ok": True, "boards": results}, None

    # ---- sender-provided text ----------------------------------------------------------

    def ingest_text(self, text: str, company: str, title: str, url: str | None = None,
                    linkedin: str | None = None,
                    provenance: str = "sender_paste") -> tuple[dict, Any]:  # fmt: skip
        if provenance not in ("sender_paste", "screenshot"):
            raise UsageError("bad_provenance")
        body = clean_text(text)
        company, title = collapse(company), collapse(title)
        if len(collapse(body)) < 40:
            raise UsageError("text_too_short")
        if not company or not title:
            raise UsageError("missing_field")
        ref = store.linkedin_ref(linkedin) if linkedin else None
        if url and urls.classify(url).kind == "linkedin" and not ref:
            ref = urls.classify(url).job_id
        posting = Posting(
            source="manual",
            external_id=sha256("\x1f".join([norm_name(company), norm_name(title), collapse(body)]))[
                :20
            ],
            company=company,
            title=title,
            url=url,
            description_text=body,
            provenance=provenance,
        )
        now = self.now()
        with db.tx(self.conn):
            job_id, status = store.upsert(self.conn, self.config, posting, now)
            if ref:
                store.link_ref(self.conn, "linkedin", ref, job_id, now)
            db.log_event(self.conn, now, "ingested", f"job {job_id} from {provenance} ({status})")
        return self.job_view(job_id, False, status=status, linkedin_job_id=ref)

    # ---- extraction, profile, match ----------------------------------------------------

    def extract(self, job_id: int, payload: Any) -> tuple[dict, Any]:
        now = self.now()
        with db.tx(self.conn):
            result, echo = extract.apply(self.conn, job_id, payload, now)
            db.log_event(
                self.conn, now, "extracted",
                f"job {job_id}: {len(result['accepted'])} accepted, "
                f"{len(result['rejected'])} rejected",
            )  # fmt: skip
        return {"ok": True, **result}, echo or None

    def sync_profile(self) -> tuple[dict, Any]:
        now = self.now()
        with db.tx(self.conn):
            result = profile.sync(self.conn, self.config, now)
            db.log_event(self.conn, now, "profile_synced", f"{result['synced']} skills")
        return {"ok": True, **result}, None

    def show_profile(self, audience: str = "group") -> tuple[dict, Any]:
        """The skill keys, for mapping requirements. What a note says only where it may go."""
        skills = []
        for row in self.conn.execute("SELECT * FROM profile_skills ORDER BY skill"):
            # The draft status is shown to every audience: a draft is never passed as confirmed.
            entry = {"skill": row["skill"], "aliases": json.loads(row["aliases"]),
                     "status": row["status"]}  # fmt: skip
            if match.shareable(row, self.config, audience):
                entry["level"] = row["level"]
                if audience == "owner":
                    entry.update(visibility=row["visibility"], evidence=row["evidence"])
            skills.append(entry)
        return {"ok": True, "audience": audience, "profile_version": profile.version(self.conn),
                "skills": skills}, None  # fmt: skip

    def match(self, job_id: int, audience: str = "group") -> tuple[dict, Any]:
        now = self.now()
        with db.tx(self.conn):
            result = match.compute(self.conn, self.config, job_id, now, audience)
        job, info = self.job_view(job_id)
        evidence = result.pop("evidence")
        unmapped = result.pop("unmapped_requirements")
        trusted = {"ok": True, **result, "audience": audience,
                   "priority_role": job["priority_role"], "salary": job["salary"],
                   "not_published": job["not_published"]}  # fmt: skip
        return trusted, {
            "title": info["title"], "company": info["company"], "location": info["location"],
            "evidence": evidence, "unmapped_requirements": unmapped,
        }  # fmt: skip

    # ---- listing and trends ------------------------------------------------------------

    def list_jobs(self, days: int | None = None, priority_only: bool = False,
                  include_closed: bool = False, limit: int = 30) -> tuple[dict, Any]:  # fmt: skip
        where, args = ["1 = 1"], []
        if days:
            cutoff = time.strftime("%Y-%m-%dT%H:%M:%SZ", time.gmtime(self.clock() - days * 86400))
            where.append("coalesce(j.published_at, j.first_seen_at) >= ?")
            args.append(cutoff)
        if priority_only:
            where.append("j.priority_role IS NOT NULL")
        if not include_closed:
            where.append("j.closed_at IS NULL")
        rows = self.conn.execute(
            "SELECT j.id, j.title, j.company, j.location, j.priority_role, j.work_mode, "
            "j.seniority, j.source, j.closed_at, coalesce(j.published_at, j.first_seen_at) AS at, "
            "m.score, m.coverage FROM v_jobs j LEFT JOIN matches m ON m.job_id = j.id "
            f"WHERE {' AND '.join(where)} "
            "ORDER BY (j.priority_role IS NULL), at DESC, j.id DESC",
            args,
        ).fetchall()
        return {"ok": True, "total": len(rows), "shown": min(len(rows), limit)}, {
            "jobs": [
                {"job_id": r["id"], "title": r["title"], "company": r["company"],
                 "location": r["location"], "priority_role": r["priority_role"],
                 "work_mode": r["work_mode"], "seniority": r["seniority"], "source": r["source"],
                 "date": r["at"], "closed": bool(r["closed_at"]), "score": r["score"],
                 "coverage": r["coverage"]}
                for r in rows[:limit]
            ]
        }  # fmt: skip

    def trends(self, months: int = 6, audience: str = "group") -> tuple[dict, Any]:
        cutoff = time.strftime("%Y-%m", time.gmtime(self.clock() - months * 30.5 * 86400))
        q = self.conn.execute
        total = q("SELECT count(*) FROM v_jobs WHERE month >= ?", (cutoff,)).fetchone()[0]
        extracted = q(
            "SELECT count(*) FROM v_jobs WHERE month >= ? AND extracted_at IS NOT NULL", (cutoff,)
        ).fetchone()[0]
        # Aliases are resolved here, at read time, so a requirement stored as `k8s` before
        # the profile knew the alias still counts under `kubernetes`.
        table = profile.lookup(self.conn)
        demand: dict[str, dict] = {}
        for r in q(
            "SELECT j.id, r.kind, r.normalized_skill FROM v_jobs j "
            "JOIN job_requirements r ON r.job_id = j.id "
            "WHERE j.month >= ? AND r.normalized_skill IS NOT NULL",
            (cutoff,),
        ):
            row = table.get(r["normalized_skill"])
            key = row["skill"] if row is not None else r["normalized_skill"]
            entry = demand.setdefault(key, {"jobs": set(), "required": set(), "row": row})
            entry["jobs"].add(r["id"])
            if r["kind"] == "required":
                entry["required"].add(r["id"])
        ranked = sorted(demand.items(), key=lambda kv: (-len(kv[1]["jobs"]), kv[0]))
        # A key the profile has is the owner's own word. Any other key was proposed for a
        # posting and named in its text, so it is third-party text and goes in the fence.
        skills, outside, gaps = [], [], []
        for key, entry in ranked:
            row = entry["row"]
            line = {"skill": key, "postings": len(entry["jobs"]),
                    "required_in": len(entry["required"])}  # fmt: skip
            if row is None:
                outside.append(line)
                continue
            skills.append(line)
            if row["level"] in ("unknown", "none", "learning"):
                gap = {"skill": key, "postings": len(entry["jobs"]),
                       "status": match.status_for(row["level"]),
                       "profile_confirmed": row["status"] != "draft"}  # fmt: skip
                # The level itself only where the note may be shown to this audience.
                if match.shareable(row, self.config, audience):
                    gap["profile_level"] = row["level"]
                gaps.append(gap)
        salary_where = (
            "month >= ? AND salary_currency IS NOT NULL "
            "AND coalesce(salary_min, salary_max) IS NOT NULL"
        )
        with_salary = q(f"SELECT count(*) FROM v_jobs WHERE {salary_where}", (cutoff,)).fetchone()[
            0
        ]
        caveats = []
        if total < 30:
            caveats.append(f"Small sample ({total} postings): report counts, not conclusions.")
        if extracted < total:
            caveats.append(
                f"Skill demand covers only the {extracted} of {total} postings that have a "
                "verified extraction."
            )
        caveats.append(
            f"{total - with_salary} of {total} postings do not publish a salary; salary rows "
            "describe only the ones that do."
        )
        trusted = {
            "ok": True, "audience": audience, "since_month": cutoff,
            "totals": {"postings": total, "with_extraction": extracted,
                       "with_published_salary": with_salary},
            "roles_by_month": [dict(r) for r in q(
                "SELECT * FROM v_role_monthly WHERE month >= ? ORDER BY month, postings DESC",
                (cutoff,))],
            "work_mode_by_month": [dict(r) for r in q(
                "SELECT * FROM v_work_mode_monthly WHERE month >= ? ORDER BY month, postings DESC",
                (cutoff,))],
            "skill_demand": skills[:25],
            "demanded_skills_weak_in_profile": gaps[:15],
            "demanded_skills_absent_from_profile": len(outside),
            # Every view below covers the same window as the totals.
            "published_salaries": [dict(r) for r in q(
                "SELECT coalesce(priority_role, 'other') AS role, "
                "coalesce(seniority, 'not published') AS seniority, salary_currency AS currency, "
                "coalesce(salary_period, 'not published') AS period, count(*) AS postings, "
                "min(coalesce(salary_min, salary_max)) AS lowest, "
                "max(coalesce(salary_max, salary_min)) AS highest, "
                "avg((coalesce(salary_min, salary_max) + coalesce(salary_max, salary_min)) / 2.0) "
                f"AS avg_mid FROM v_jobs WHERE {salary_where} "
                "GROUP BY 1, 2, 3, 4 ORDER BY postings DESC, 1, 2, 3, 4",
                (cutoff,))],
            "posting_lifetime": [dict(r) for r in q(
                "SELECT coalesce(priority_role, 'other') AS role, count(*) AS closed_postings, "
                "avg(julianday(closed_at) - julianday(coalesce(published_at, first_seen_at))) "
                "AS avg_days FROM v_jobs WHERE month >= ? AND closed_at IS NOT NULL "
                "GROUP BY 1 ORDER BY 1",
                (cutoff,))],
            "caveats": caveats,
        }  # fmt: skip
        companies = q(
            "SELECT company, count(*) AS postings, "
            "count(CASE WHEN closed_at IS NULL THEN 1 END) AS open_postings, "
            "count(priority_role) AS priority_postings, max(last_seen_at) AS last_seen_at "
            "FROM v_jobs WHERE month >= ? GROUP BY company "
            "ORDER BY priority_postings DESC, postings DESC, company LIMIT 15",
            (cutoff,),
        ).fetchall()
        return trusted, {
            "companies": [dict(r) for r in companies],
            "skill_demand_absent_from_profile": outside[:25],
        }

    def _inbox(self) -> Any:
        inbox = self.config.state_dir / "inbox"
        inbox.mkdir(parents=True, exist_ok=True, mode=0o700)
        return inbox

    def status(self) -> tuple[dict, Any]:
        q = self.conn.execute
        counts = {
            name: q(f"SELECT count(*) FROM {name}").fetchone()[0]
            for name in (
                "jobs",
                "companies",
                "job_requirements",
                "profile_skills",
                "matches",
                "fetch_cache",
            )  # fmt: skip
        }
        unresolved = q(
            "SELECT count(*) FROM job_refs WHERE kind = 'linkedin' AND job_id IS NULL"
        ).fetchone()[0]
        events = q("SELECT at, kind, detail FROM events ORDER BY id DESC LIMIT 10").fetchall()
        from .policy import ATS_API_HOSTS, DENIED_SUFFIXES

        trusted = {
            "ok": True,
            "db": str(self.config.db_path),
            # Where the agent writes request files for --input. Created here if missing.
            "inbox": str(self._inbox()),
            "counts": counts,
            "unresolved_linkedin_ids": unresolved,
            "allowed_hosts": sorted(ATS_API_HOSTS) + sorted(self.config.careers_hosts),
            "always_refused": list(DENIED_SUFFIXES),
            "min_interval_s": self.config.min_interval_s,
            "jobspy_enabled": self.config.jobspy_enabled,
            # Enabled or not, requests made today against the cap, and a running cooldown.
            "linkedin_guest": self.fetcher.linkedin.state(),
            "boards_configured": len(self.config.boards),
            "target_roles": list(self.config.target_roles),
            "profile_source": str(self.config.context_path / self.config.career_subdir),
        }
        return trusted, {"recent_events": [dict(e) for e in events]}

    # ---- optional JobSpy ---------------------------------------------------------------

    def jobspy_search(self, site: str, query: str, location: str | None = None,
                      results: int = 15, hours_old: int | None = None) -> tuple[dict, Any]:  # fmt: skip
        site = jobspy_source.check_site(self.config, site)
        self.fetcher.throttle(f"jobspy:{site}", self.config.jobspy_min_interval_s)
        postings = jobspy_source.search(self.config, site, query, location, results, hours_old)
        now = self.now()
        listing, counts = [], {"new": 0, "updated": 0, "fields_updated": 0, "unchanged": 0}
        with db.tx(self.conn):
            for p in postings:
                job_id, status = store.upsert(self.conn, self.config, p, now)
                counts[status] += 1
                listing.append({"job_id": job_id, "title": p.title, "company": p.company,
                                "location": p.location,
                                "priority_role": store.priority_role(self.config, p.title)})  # fmt: skip
            db.log_event(self.conn, now, "jobspy", f"{site}: {len(postings)} postings, {counts}")
        return {"ok": True, "site": site, "provenance": "jobspy", "stored": counts}, {
            "postings": listing
        }


def time_key(stamp: str | None) -> float:
    if not stamp:
        return 0.0
    try:
        return time.mktime(time.strptime(stamp, "%Y-%m-%dT%H:%M:%SZ"))
    except ValueError:
        return 0.0
