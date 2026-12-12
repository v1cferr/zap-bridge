"""career-intel command line.

Arguments carry only values with a closed shape: integers and fixed flags. Everything a
third party can influence (a URL, a company name, a title, pasted text, an extraction)
arrives as one JSON object on stdin, so no caller ever has to place external text inside a
shell command. The agent writes that object to a file with its file tool and redirects it.

Safe to allowlist by command prefix as long as the harness refuses compound commands: every
subcommand is read-only towards the outside (GET requests to an allowlisted host, or
nothing), writes only its own database, and has no flag that widens the config.
"""

from __future__ import annotations

import argparse
import json
import os
import sys
import traceback
from typing import Any

from . import __version__, config, output
from .errors import CareerIntelError, UsageError
from .service import App

MAX_STDIN = 2 * 1024 * 1024

# Output is shaped for a WhatsApp group unless this flag says the answer goes to the
# owner's private Orca chat. There is no other way to get the owner view.
OWNER_CHAT_HELP = (
    "the answer goes to the owner's private Orca chat, never to a group: include levels and "
    "evidence from the profile notes"
)

# Request fields per command: name -> (required, maximum length).
REQUESTS: dict[str, dict[str, tuple[bool, int]]] = {
    "resolve": {"url": (True, 2000), "linkedin": (False, 2000), "company": (False, 200)},
    "probe": {"company": (True, 200), "title": (False, 300)},
    "board": {
        "ats": (True, 20),
        "org": (True, 100),
        "query": (False, 200),
        "company": (False, 200),
    },
    "ingest-text": {
        "company": (True, 200),
        "title": (True, 300),
        "text": (True, MAX_STDIN),
        "url": (False, 2000),
        "linkedin": (False, 2000),
        "provenance": (False, 20),
    },
    "jobspy-search": {"site": (True, 20), "query": (True, 200), "location": (False, 200)},
}


def _stdin() -> str:
    data = sys.stdin.read(MAX_STDIN + 1)
    if len(data) > MAX_STDIN:
        raise UsageError("input_too_large")
    return data


def read_request(command: str) -> dict[str, str | None]:
    """One JSON object of strings from stdin, checked against the command's field list."""
    spec = REQUESTS[command]
    try:
        data = json.loads(_stdin())
    except ValueError as exc:
        raise UsageError("bad_request") from exc
    if not isinstance(data, dict):
        raise UsageError("bad_request")
    unknown = sorted(set(data) - set(spec))
    if unknown:
        raise UsageError("bad_request", detail={"unknown_fields": [str(k)[:60] for k in unknown]})
    out: dict[str, str | None] = {}
    for name, (required, limit) in spec.items():
        value = data.get(name)
        if value is None or value == "":
            if required:
                raise UsageError("missing_field", detail={"field": name})
            out[name] = None
            continue
        if not isinstance(value, str) or len(value) > limit:
            raise UsageError("bad_request", detail={"field": name})
        out[name] = value
    return out


def build_parser() -> argparse.ArgumentParser:
    parser = argparse.ArgumentParser(
        prog="career-intel",
        description="Resolve public job postings, store them with provenance, verify grounded "
        "extractions and score them against the owner's career profile. Read-only towards "
        "the outside; never fetches LinkedIn; never applies to anything. Commands marked "
        "(stdin) read one JSON object from stdin; external text is never an argument.",
    )
    parser.add_argument("--version", action="version", version=f"career-intel {__version__}")
    sub = parser.add_subparsers(dest="command", required=True, metavar="command")

    p = sub.add_parser(
        "resolve",
        help="(stdin) resolve a job URL: {url, linkedin?, company?}",
    )
    p.add_argument("--no-text", action="store_true", help="omit the description text")

    sub.add_parser("probe", help="(stdin) find a company on the ATS boards: {company, title?}")

    p = sub.add_parser("board", help="(stdin) list an ATS board: {ats, org, query?, company?}")
    p.add_argument(
        "--store",
        action="store_true",
        help="store the matching postings (target roles when there is no query)",
    )
    p.add_argument("--all", action="store_true", help="with --store: store every posting")
    p.add_argument("--limit", type=int, default=40)

    sub.add_parser("refresh", help="refresh every board listed in the config")

    sub.add_parser(
        "ingest-text",
        help="(stdin) store pasted or screenshot text: "
        "{company, title, text, url?, linkedin?, provenance?}",
    )

    p = sub.add_parser("show", help="print a stored posting")
    p.add_argument("job_id", type=int)
    p.add_argument("--no-text", action="store_true")

    p = sub.add_parser("extract", help="(stdin) verify and store a grounded extraction")
    p.add_argument("job_id", type=int)

    sub.add_parser("sync-profile", help="sync the career profile from the context repository")
    p = sub.add_parser("profile", help="print the synced profile")
    p.add_argument("--owner-chat", action="store_true", help=OWNER_CHAT_HELP)

    p = sub.add_parser("match", help="score a posting against the profile, with evidence")
    p.add_argument("job_id", type=int)
    p.add_argument("--owner-chat", action="store_true", help=OWNER_CHAT_HELP)

    p = sub.add_parser("list", help="list stored postings, target roles first, newest first")
    p.add_argument("--days", type=int)
    p.add_argument("--priority", action="store_true", help="only configured target roles")
    p.add_argument("--include-closed", action="store_true")
    p.add_argument("--limit", type=int, default=30)

    p = sub.add_parser("trends", help="basic trend views over the stored postings")
    p.add_argument("--months", type=int, default=6)
    p.add_argument("--owner-chat", action="store_true", help=OWNER_CHAT_HELP)

    sub.add_parser("status", help="database counts, fetch policy and recent events")

    p = sub.add_parser(
        "jobspy-search",
        help="(stdin) optional Indeed/Glassdoor search, off unless enabled: "
        "{site, query, location?}",
    )
    p.add_argument("--results", type=int, default=15)
    p.add_argument("--hours-old", type=int)
    return parser


def run(app: App, args: argparse.Namespace) -> tuple[dict, Any]:
    cmd = args.command
    if cmd == "resolve":
        req = read_request(cmd)
        return app.resolve(req["url"], req["linkedin"], req["company"], not args.no_text)
    if cmd == "probe":
        req = read_request(cmd)
        return app.probe(req["company"], req["title"])
    if cmd == "board":
        req = read_request(cmd)
        return app.board(
            req["ats"],
            req["org"],
            req["query"],
            args.store,
            args.all,
            req["company"],
            max(1, args.limit),
        )
    if cmd == "refresh":
        return app.refresh()
    if cmd == "ingest-text":
        req = read_request(cmd)
        return app.ingest_text(
            req["text"],
            req["company"],
            req["title"],
            req["url"],
            req["linkedin"],
            req["provenance"] or "sender_paste",
        )
    if cmd == "show":
        return app.job_view(args.job_id, not args.no_text)
    if cmd == "extract":
        try:
            payload = json.loads(_stdin())
        except ValueError as exc:
            raise UsageError("bad_extraction") from exc
        return app.extract(args.job_id, payload)
    if cmd == "sync-profile":
        return app.sync_profile()
    if cmd == "profile":
        return app.show_profile("owner" if args.owner_chat else "group")
    if cmd == "match":
        return app.match(args.job_id, "owner" if args.owner_chat else "group")
    if cmd == "list":
        return app.list_jobs(args.days, args.priority, args.include_closed, max(1, args.limit))
    if cmd == "trends":
        return app.trends(max(1, args.months), "owner" if args.owner_chat else "group")
    if cmd == "status":
        return app.status()
    if cmd == "jobspy-search":
        req = read_request(cmd)
        return app.jobspy_search(
            req["site"], req["query"], req["location"], args.results, args.hours_old
        )
    raise UsageError("usage")


def main(argv: list[str] | None = None, app: App | None = None) -> int:
    args = build_parser().parse_args(argv)
    owned = app is None
    try:
        app = app or App(config.load())
        trusted, untrusted = run(app, args)
    except CareerIntelError as exc:
        # The error object is constant text and numbers. What the outside wrote goes in the
        # fenced block.
        output.emit(
            {"ok": False, "error": exc.trusted()},
            {"error_detail": exc.detail} if exc.detail else None,
        )
        return exc.exit_code
    except Exception:  # noqa: BLE001 - last line of the error contract: never a traceback
        if os.environ.get("CAREER_INTEL_DEBUG"):
            traceback.print_exc()
        output.emit({"ok": False, "error": CareerIntelError("internal_error").trusted()})
        return 1
    finally:
        if owned and app is not None:
            app.close()
    output.emit(trusted, untrusted)
    return 0


if __name__ == "__main__":
    sys.exit(main())
