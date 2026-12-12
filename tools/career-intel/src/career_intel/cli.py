"""career-intel command line.

Arguments carry only values with a closed shape: integers, fixed flags and the name of a
request file. Everything a third party can influence (a URL, a company name, a title,
pasted text, an extraction) arrives as one JSON object, so no caller ever has to place
external text inside a shell command. The agent writes that object with its file tool into
the inbox directory and names it with `--input`; the same object is accepted on stdin.

`--input` is not a path. It is a file name looked up in `<state_dir>/inbox` and nowhere
else, so the tool still cannot be asked to read an arbitrary file, and the bot's commands
need no shell operator at all: each one is a single line of fixed words, which is what lets
a harness allowlist exact command forms instead of a prefix.

Every subcommand is read-only towards the outside (GET requests to an allowlisted host, or
nothing), writes only inside its own state directory, and has no flag that widens the config.
"""

from __future__ import annotations

import argparse
import contextlib
import json
import os
import re
import stat
import sys
import traceback
from pathlib import Path
from typing import Any

from . import __version__, config, output
from .config import Config
from .errors import CareerIntelError, NotFoundError, UsageError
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


INPUT_NAME = re.compile(r"[A-Za-z0-9][A-Za-z0-9._-]{0,99}\.json")
INPUT_HELP = (
    "name of a request file in <state_dir>/inbox (a name, not a path); it is read once "
    "and removed. Without it the request is read from stdin"
)


def inbox_dir(cfg: Config) -> Path:
    """The only directory `--input` reads from. Created 0700, like the state directory."""
    inbox = cfg.state_dir / "inbox"
    inbox.mkdir(parents=True, exist_ok=True, mode=0o700)
    return inbox


def _from_inbox(cfg: Config, name: str) -> str:
    """Read one request file by name and remove it.

    The name cannot hold a separator, the inbox must be a real directory and the file a
    regular file that is not a symlink, so the read cannot be pointed anywhere else.
    """
    if not INPUT_NAME.fullmatch(name):
        raise UsageError("bad_input_name")
    inbox = inbox_dir(cfg)
    if inbox.is_symlink():
        raise UsageError("bad_input_name")
    try:
        fd = os.open(inbox / name, os.O_RDONLY | os.O_NOFOLLOW | os.O_NONBLOCK)
    except OSError as exc:
        raise NotFoundError("input_not_found") from exc
    try:
        info = os.fstat(fd)
        if not stat.S_ISREG(info.st_mode):
            raise NotFoundError("input_not_found")
        if info.st_size > MAX_STDIN:
            raise UsageError("input_too_large")
        raw = b""
        while len(raw) <= MAX_STDIN and (chunk := os.read(fd, 1 << 16)):
            raw += chunk
    finally:
        os.close(fd)
    if len(raw) > MAX_STDIN:
        raise UsageError("input_too_large")
    # A request is used once: a stale file must not be picked up by a later run.
    with contextlib.suppress(OSError):
        os.unlink(inbox / name)
    try:
        return raw.decode("utf-8")
    except UnicodeDecodeError as exc:
        raise UsageError("bad_request") from exc


def _payload(cfg: Config, name: str | None) -> str:
    if name is not None:
        return _from_inbox(cfg, name)
    data = sys.stdin.read(MAX_STDIN + 1)
    if len(data) > MAX_STDIN:
        raise UsageError("input_too_large")
    return data


def read_request(command: str, cfg: Config, name: str | None) -> dict[str, str | None]:
    """One JSON object of strings, checked against the command's field list."""
    spec = REQUESTS[command]
    try:
        data = json.loads(_payload(cfg, name))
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
        "(request) read one JSON object, from the inbox file named by --input or from "
        "stdin; external text is never an argument.",
    )
    parser.add_argument("--version", action="version", version=f"career-intel {__version__}")
    sub = parser.add_subparsers(dest="command", required=True, metavar="command")

    p = sub.add_parser(
        "resolve",
        help="(request) resolve a job URL: {url, linkedin?, company?}",
    )
    p.add_argument("--no-text", action="store_true", help="omit the description text")
    p.add_argument("--input", metavar="NAME", help=INPUT_HELP)

    p = sub.add_parser(
        "probe", help="(request) find a company on the ATS boards: {company, title?}"
    )
    p.add_argument("--input", metavar="NAME", help=INPUT_HELP)

    p = sub.add_parser("board", help="(request) list an ATS board: {ats, org, query?, company?}")
    p.add_argument(
        "--store",
        action="store_true",
        help="store the matching postings (target roles when there is no query)",
    )
    p.add_argument("--all", action="store_true", help="with --store: store every posting")
    p.add_argument("--limit", type=int, default=40)
    p.add_argument("--input", metavar="NAME", help=INPUT_HELP)

    sub.add_parser("refresh", help="refresh every board listed in the config")

    p = sub.add_parser(
        "ingest-text",
        help="(request) store pasted or screenshot text: "
        "{company, title, text, url?, linkedin?, provenance?}",
    )
    p.add_argument("--input", metavar="NAME", help=INPUT_HELP)

    p = sub.add_parser("show", help="print a stored posting")
    p.add_argument("job_id", type=int)
    p.add_argument("--no-text", action="store_true")

    p = sub.add_parser("extract", help="(request) verify and store a grounded extraction")
    p.add_argument("job_id", type=int)
    p.add_argument("--input", metavar="NAME", help=INPUT_HELP)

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
        help="(request) optional Indeed/Glassdoor search, off unless enabled: "
        "{site, query, location?}",
    )
    p.add_argument("--results", type=int, default=15)
    p.add_argument("--hours-old", type=int)
    p.add_argument("--input", metavar="NAME", help=INPUT_HELP)
    return parser


def run(app: App, args: argparse.Namespace) -> tuple[dict, Any]:
    cmd = args.command
    if cmd == "resolve":
        req = read_request(cmd, app.config, args.input)
        return app.resolve(req["url"], req["linkedin"], req["company"], not args.no_text)
    if cmd == "probe":
        req = read_request(cmd, app.config, args.input)
        return app.probe(req["company"], req["title"])
    if cmd == "board":
        req = read_request(cmd, app.config, args.input)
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
        req = read_request(cmd, app.config, args.input)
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
            payload = json.loads(_payload(app.config, args.input))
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
        req = read_request(cmd, app.config, args.input)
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
