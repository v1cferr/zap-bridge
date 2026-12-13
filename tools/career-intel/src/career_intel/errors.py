"""Typed failures. Each one maps to a stable code, a fixed message and an exit status.

The message printed for a code is a constant from MESSAGES. Whatever came from outside (a
URL, a host, a header, a library's exception text, a value from the request) travels in
`detail`, which the CLI prints only inside the nonce-fenced block. `facts` are values this
tool computed or observed as numbers (an HTTP status, a count) and are safe to print as is.
"""

from __future__ import annotations

from typing import Any

MESSAGES = {
    # usage (exit 2)
    "usage": "The request is not valid.",
    "bad_config": "The configuration file is missing or invalid.",
    "bad_request": "The request must be one JSON object with the documented fields.",
    "input_too_large": "The input is larger than 2 MiB.",
    "bad_input_name": "--input takes the name of a .json file in the inbox directory: letters, "
    "digits, dot, underscore and hyphen, no path.",
    "input_not_found": "No such request file in the inbox directory.",
    "bad_extraction": "The extraction must be a JSON object with 'fields' and 'requirements'.",
    "not_a_posting": "This link is an ATS board, not a single posting. List it with the "
    "board command.",
    "bad_company": "The company name is empty after normalization.",
    "bad_ats": "Unknown ATS. Use greenhouse, lever or ashby.",
    "no_boards": "No [[boards]] are configured: nothing to refresh.",
    "bad_provenance": "Provenance must be sender_paste or screenshot.",
    "text_too_short": "The posting text is too short to be a job description.",
    "missing_field": "A required field is missing from the request.",
    "bad_linkedin_ref": "The LinkedIn reference carries no job id.",
    "jobspy_missing": "JobSpy is enabled but not installed: build the package with "
    "withJobSpy = true.",
    # policy (exit 3)
    "policy_refused": "The request is refused by policy.",
    "bad_url": "The URL cannot be used: it is malformed, has no host, carries credentials or "
    "is not plain ASCII.",
    "linkedin_refused": "LinkedIn is refused here. Only resolve reads LinkedIn, one job "
    "posting per link, and only when the owner enabled linkedin_guest. Use the "
    "sender-assisted path instead.",
    "scheme_refused": "Only https URLs are fetched.",
    "port_refused": "Only the default https port is fetched.",
    "host_not_allowlisted": "The host is not on the allowlist. The ATS APIs are built in; a "
    "careers page host must be added by the owner to fetch.careers_hosts in the config.",
    "redirect_refused": "The source redirected to a host that is refused by policy. The "
    "redirect was not followed.",
    "jobspy_site_refused": "That JobSpy site is refused: only indeed and glassdoor are "
    "permitted, and LinkedIn never is.",
    "jobspy_disabled": "JobSpy, or that site, is disabled. The owner enables it in the config.",
    # not found (exit 4)
    "not_found": "No stored job has that id.",
    "profile_missing": "The career notes folder does not exist. Check profile.context_path in "
    "the config and that the checkout has the career scope.",
    "page_gone": "The careers page did not answer with a posting.",
    "no_jsonld": "The page has no schema.org JobPosting JSON-LD. Ask the sender to paste the "
    "description or send a screenshot, then use ingest-text.",
    "posting_gone": "The ATS has no such posting on that board: it may be closed or the link "
    "may be wrong.",
    "board_not_found": "There is no public board under that name on that ATS.",
    # upstream (exit 5)
    "upstream_error": "The source answered with an error.",
    "network_error": "The request to the source failed.",
    "rate_limited": "The source is rate limiting requests. Try again later.",
    "body_too_large": "The response is larger than the 32 MiB limit.",
    "too_many_redirects": "The source redirected too many times.",
    "malformed_response": "The source answered with data in an unexpected shape.",
    "jobspy_failed": "JobSpy failed on that site.",
    # internal (exit 1)
    "internal_error": "career-intel failed unexpectedly. Nothing was changed by this command.",
}


class CareerIntelError(Exception):
    exit_code = 1
    code = "internal_error"

    def __init__(self, code: str | None = None, detail: Any = None, **facts: int | None) -> None:
        if code:
            if code not in MESSAGES:
                raise ValueError(f"unknown error code {code!r}")
            self.code = code
        self.detail = detail
        self.facts = {k: v for k, v in facts.items() if isinstance(v, int)}
        super().__init__(MESSAGES[self.code])

    def trusted(self) -> dict:
        """Constant text and numbers only: nothing in here was written by a third party."""
        return {"code": self.code, "message": MESSAGES[self.code], **self.facts}


class UsageError(CareerIntelError):
    exit_code = 2
    code = "usage"


class PolicyError(CareerIntelError):
    """The request is refused by design (host allowlist, LinkedIn, disabled source)."""

    exit_code = 3
    code = "policy_refused"


class NotFoundError(CareerIntelError):
    exit_code = 4
    code = "not_found"


class UpstreamError(CareerIntelError):
    """The remote source answered with an error or with something unusable."""

    exit_code = 5
    code = "upstream_error"
