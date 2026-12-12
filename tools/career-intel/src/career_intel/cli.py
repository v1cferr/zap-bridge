"""career-intel command line.

Safe to allowlist by command prefix: every subcommand is read-only towards the outside
(GET requests to an allowlisted host, or nothing), writes only its own database, takes
bulk input on stdin rather than from a file path, and has no flag that widens the config.
"""

from __future__ import annotations

import argparse
import json
import sys

from . import __version__, config, output
from .errors import CareerIntelError, UsageError
from .service import App

MAX_STDIN = 2 * 1024 * 1024


def _stdin() -> str:
    data = sys.stdin.read(MAX_STDIN + 1)
    if len(data) > MAX_STDIN:
        raise UsageError("stdin is larger than 2 MiB", "input_too_large")
    return data


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="career-intel",
        description="Resolve public job postings, store them with provenance, verify grounded "
        "extractions and score them against the owner's career profile. Read-only towards "
        "the outside; never fetches LinkedIn; never applies to anything.",
    )
    parser.add_argument("--version", action="version", version=f"career-intel {__version__}")
    sub = parser.add_subparsers(dest="command", required=True, metavar="command")

    p = sub.add_parser("resolve", help="resolve a job URL (ATS posting, careers page, LinkedIn id)")
    p.add_argument("url")
    p.add_argument("--linkedin", metavar="URL_OR_ID",
                   help="LinkedIn link or job id this posting answers (stored as a reference)")  # fmt: skip
    p.add_argument("--company", help="company name given by the sender, when the source has none")
    p.add_argument("--no-text", action="store_true", help="omit the description text")

    p = sub.add_parser("probe", help="look for a company on the public ATS boards")
    p.add_argument("--company", required=True)
    p.add_argument("--title")

    p = sub.add_parser("board", help="list a public ATS board")
    p.add_argument("ats", choices=["greenhouse", "lever", "ashby"])
    p.add_argument("org")
    p.add_argument("--query", help="only postings whose title contains this")
    p.add_argument("--store", action="store_true",
                   help="store the matching postings (target roles when there is no --query)")  # fmt: skip
    p.add_argument("--all", action="store_true", help="with --store: store every posting")
    p.add_argument("--company", help="display name for the company")
    p.add_argument("--limit", type=int, default=40)

    sub.add_parser("refresh", help="refresh every board listed in the config")

    p = sub.add_parser(
        "ingest-text", help="store a posting pasted or read from a screenshot (stdin)"
    )
    p.add_argument("--company", required=True)
    p.add_argument("--title", required=True)
    p.add_argument("--url", help="the link the sender shared, kept as a reference only")
    p.add_argument("--linkedin", metavar="URL_OR_ID")
    p.add_argument("--provenance", choices=["sender_paste", "screenshot"], default="sender_paste")

    p = sub.add_parser("show", help="print a stored posting")
    p.add_argument("job_id", type=int)
    p.add_argument("--no-text", action="store_true")

    p = sub.add_parser("extract", help="verify and store a grounded extraction (JSON on stdin)")
    p.add_argument("job_id", type=int)

    sub.add_parser("sync-profile", help="sync the career profile from the context repository")
    sub.add_parser("profile", help="print the synced profile")

    p = sub.add_parser("match", help="score a posting against the profile, with evidence")
    p.add_argument("job_id", type=int)
    p.add_argument("--audience", choices=["group", "owner"], default="group",
                   help="group withholds evidence from notes that are not shareable")  # fmt: skip

    p = sub.add_parser("list", help="list stored postings, target roles first, newest first")
    p.add_argument("--days", type=int)
    p.add_argument("--priority", action="store_true", help="only configured target roles")
    p.add_argument("--company")
    p.add_argument("--include-closed", action="store_true")
    p.add_argument("--limit", type=int, default=30)

    p = sub.add_parser("trends", help="basic trend views over the stored postings")
    p.add_argument("--months", type=int, default=6)

    sub.add_parser("status", help="database counts, fetch policy and recent events")

    p = sub.add_parser("jobspy-search",
                       help="optional Indeed/Glassdoor search (off unless enabled in the config)")  # fmt: skip
    p.add_argument("--site", required=True, help="indeed or glassdoor")
    p.add_argument("--query", required=True)
    p.add_argument("--location")
    p.add_argument("--results", type=int, default=15)
    p.add_argument("--hours-old", type=int)
    return parser


def run(app: App, args: argparse.Namespace) -> tuple[dict, object]:
    cmd = args.command
    if cmd == "resolve":
        return app.resolve(args.url, args.linkedin, args.company, not args.no_text)
    if cmd == "probe":
        return app.probe(args.company, args.title)
    if cmd == "board":
        return app.board(args.ats, args.org, args.query, args.store, args.all, args.company,
                         max(1, args.limit))  # fmt: skip
    if cmd == "refresh":
        return app.refresh()
    if cmd == "ingest-text":
        return app.ingest_text(_stdin(), args.company, args.title, args.url, args.linkedin,
                               args.provenance)  # fmt: skip
    if cmd == "show":
        return app.job_view(args.job_id, not args.no_text)
    if cmd == "extract":
        try:
            payload = json.loads(_stdin())
        except ValueError as exc:
            raise UsageError(f"stdin is not valid JSON: {exc}", "bad_extraction") from exc
        return app.extract(args.job_id, payload)
    if cmd == "sync-profile":
        return app.sync_profile()
    if cmd == "profile":
        return app.show_profile()
    if cmd == "match":
        return app.match(args.job_id, args.audience)
    if cmd == "list":
        return app.list_jobs(args.days, args.priority, args.company, args.include_closed,
                             max(1, args.limit))  # fmt: skip
    if cmd == "trends":
        return app.trends(max(1, args.months))
    if cmd == "status":
        return app.status()
    if cmd == "jobspy-search":
        return app.jobspy_search(args.site, args.query, args.location, args.results,
                                 args.hours_old)  # fmt: skip
    raise UsageError(f"unknown command {cmd!r}")


def main(argv: list[str] | None = None, app: App | None = None) -> int:
    args = build_parser().parse_args(argv)
    owned = app is None
    try:
        app = app or App(config.load())
        trusted, untrusted = run(app, args)
    except CareerIntelError as exc:
        output.emit({"ok": False, "error": {"code": exc.code, "message": str(exc)}})
        return exc.exit_code
    finally:
        if owned and app is not None:
            app.close()
    output.emit(trusted, untrusted)
    return 0


if __name__ == "__main__":
    sys.exit(main())
