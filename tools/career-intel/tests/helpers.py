"""Shared test scaffolding: a fake transport and clock, so no test touches the network."""

from __future__ import annotations

import contextlib
import io
import json
import re
import tempfile
import unittest
from pathlib import Path

from career_intel import cli
from career_intel.config import Config
from career_intel.service import App

FIXTURES = Path(__file__).parent / "fixtures"

GH_BOARD = (
    "https://boards-api.greenhouse.io/v1/boards/scaleai/jobs?content=true&pay_transparency=true"
)
GH_JOB = "https://boards-api.greenhouse.io/v1/boards/scaleai/jobs/4751149005?pay_transparency=true"
LEVER_BOARD = "https://api.lever.co/v0/postings/palantir?mode=json"
LEVER_JOB = "https://api.lever.co/v0/postings/palantir/ca222ecd-b659-4e3e-aee5-d85655c7bbc8"
ASHBY_BOARD = "https://api.ashbyhq.com/posting-api/job-board/cohere?includeCompensation=true"
CAREERS_PAGE = "https://careers.example.com/jobs/applied-ai"


def fixture(name: str) -> str:
    return (FIXTURES / name).read_text(encoding="utf-8")


def recorded_routes() -> dict:
    return {
        GH_BOARD: fixture("greenhouse_board_scaleai.json"),
        GH_JOB: fixture("greenhouse_job_scaleai_4751149005.json"),
        LEVER_BOARD: fixture("lever_board_palantir.json"),
        LEVER_JOB: fixture("lever_job_palantir_ca222ecd.json"),
        ASHBY_BOARD: fixture("ashby_board_cohere.json"),
        CAREERS_PAGE: fixture("careers_page_jsonld.html"),
    }


# Per command: positional request fields, and option -> request field.
_TEXT_ARGS = {
    "resolve": (["url"], {"--linkedin": "linkedin", "--company": "company"}),
    "probe": ([], {"--company": "company", "--title": "title"}),
    "board": (["ats", "org"], {"--query": "query", "--company": "company"}),
    "ingest-text": (
        [],
        {
            "--company": "company",
            "--title": "title",
            "--url": "url",
            "--linkedin": "linkedin",
            "--provenance": "provenance",
        },
    ),
    "jobspy-search": ([], {"--site": "site", "--query": "query", "--location": "location"}),
}


class FakeClock:
    """Time only moves when something sleeps or a test advances it."""

    def __init__(self, start: float = 1_797_000_000.0) -> None:
        self.t = start
        self.slept: list[float] = []

    def __call__(self) -> float:
        return self.t

    def sleep(self, seconds: float) -> None:
        self.slept.append(seconds)
        self.t += seconds

    def advance(self, seconds: float) -> None:
        self.t += seconds


class FakeTransport:
    """Replays recorded bodies. A route is a body, or (status, headers, body)."""

    def __init__(self, routes: dict | None = None) -> None:
        self.routes = dict(routes or {})
        self.calls: list[tuple[str, dict]] = []

    def __call__(self, url: str, headers: dict, timeout: float) -> tuple:
        self.calls.append((url, dict(headers)))
        route = self.routes.get(url)
        if route is None:
            return 404, {}, b"not found"
        if callable(route):
            route = route(headers)
        if isinstance(route, str | bytes):
            route = (200, {}, route)
        status, resp_headers, body = route
        return status, resp_headers, body.encode() if isinstance(body, str) else body

    def urls(self) -> list[str]:
        return [u for u, _ in self.calls]


class AppCase(unittest.TestCase):
    """A fresh database, the recorded routes and a fake clock per test."""

    careers_hosts: tuple[str, ...] = ("careers.example.com",)

    def setUp(self) -> None:
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.tmp = Path(tmp.name)
        self.config = Config(
            state_dir=self.tmp / "state",
            context_path=FIXTURES / "context",
            careers_hosts=self.careers_hosts,
        )
        self.clock = FakeClock()
        self.transport = FakeTransport(recorded_routes())
        self.app = App(self.config, transport=self.transport, clock=self.clock,
                       sleep=self.clock.sleep)  # fmt: skip
        self.addCleanup(self.app.close)

    def run_cli(self, *argv: str, stdin: str = "") -> tuple[int, dict, dict]:
        """Run the CLI in-process. Returns (exit code, trusted, untrusted).

        The CLI takes external text only as a JSON request on stdin. For readable tests,
        text arguments written here in option style are moved into that request; the real
        argv never carries them (see test_cli_contract for the interface itself).
        """
        command, rest = argv[0], list(argv[1:])
        if command in _TEXT_ARGS:
            positional, options = _TEXT_ARGS[command]
            request: dict[str, str] = {}
            flags: list[str] = []
            names = list(positional)
            while rest:
                arg = rest.pop(0)
                if arg in options:
                    request[options[arg]] = rest.pop(0)
                elif arg.startswith("--"):
                    flags.append(arg)
                    if arg in ("--limit", "--results", "--hours-old"):
                        flags.append(rest.pop(0))
                else:
                    request[names.pop(0)] = arg
            if command == "ingest-text":
                request["text"] = stdin
            stdin, rest = json.dumps(request), flags
        return self.raw_cli(command, *rest, stdin=stdin)

    def raw_cli(self, *argv: str, stdin: str = "") -> tuple[int, dict, dict]:
        """Run the CLI with exactly this argv and stdin."""
        out = io.StringIO()
        with contextlib.redirect_stdout(out), _stdin(stdin):
            code = cli.main(list(argv), app=self.app)
        return (code, *parse_output(out.getvalue()))

    def events(self, kind: str) -> list[str]:
        rows = self.app.conn.execute("SELECT detail FROM events WHERE kind = ?", (kind,))
        return [r["detail"] for r in rows]


@contextlib.contextmanager
def _stdin(text: str):  # noqa: ANN202
    import sys

    old = sys.stdin
    sys.stdin = io.StringIO(text)
    try:
        yield
    finally:
        sys.stdin = old


_FENCE = re.compile(
    r"\n<<<career-intel:([0-9a-f]{32}):begin>>>\n(.*)\n<<<career-intel:\1:end>>>\n\Z", re.S
)


def parse_output(text: str) -> tuple[dict, dict]:
    """Split CLI output into its trusted object and its nonce-fenced untrusted object."""
    match = _FENCE.search(text)
    if not match:
        return json.loads(text), {}
    head = text[: match.start()]
    notice = head.rindex("\nUNTRUSTED EXTERNAL DATA")
    assert match.group(1) in head[notice:], "the notice must name the nonce"
    return json.loads(head[:notice]), json.loads(match.group(2))
