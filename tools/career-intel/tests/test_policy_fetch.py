"""Policy tests: what the fetcher refuses, and that it rate-limits and caches."""

from __future__ import annotations

import unittest

from helpers import GH_JOB, LEVER_JOB, AppCase

from career_intel import policy
from career_intel.errors import PolicyError, UpstreamError


class CheckUrl(unittest.TestCase):
    def code(self, url: str, extra: tuple[str, ...] = ()) -> str:
        with self.assertRaises(PolicyError) as ctx:
            policy.check_url(url, extra)
        return ctx.exception.code

    def test_ats_api_hosts_are_allowed(self) -> None:
        for host in policy.ATS_API_HOSTS:
            self.assertEqual(policy.check_url(f"https://{host}/x"), host)

    def test_linkedin_is_refused_in_every_shape(self) -> None:
        for url in (
            "https://www.linkedin.com/jobs/view/4501552099",
            "https://linkedin.com/jobs-guest/jobs/api/jobPosting/4501552099",
            "https://br.linkedin.com/jobs/view/1",
            "http://www.linkedin.com/jobs/view/1",
            "https://LinkedIn.com./jobs/view/1",
            "https://lnkd.in/abc",
            "https://media.licdn.com/x",
        ):
            self.assertEqual(self.code(url), "linkedin_refused", url)

    def test_linkedin_stays_refused_even_if_the_config_lists_it(self) -> None:
        extra = ("www.linkedin.com", "*.linkedin.com", "linkedin.com")
        self.assertEqual(
            self.code("https://www.linkedin.com/jobs/view/1", extra), "linkedin_refused"
        )

    def test_hosts_off_the_allowlist_are_refused(self) -> None:
        for url in (
            "https://example.com/careers",
            "https://boards-api.greenhouse.io.evil.example/x",
            "https://evilboards-api.greenhouse.io/x",
            "https://127.0.0.1/x",
            "https://[::1]/x",
            "https://169.254.169.254/latest/meta-data",
        ):
            self.assertEqual(self.code(url), "host_not_allowlisted", url)

    def test_only_plain_https_get_targets(self) -> None:
        self.assertEqual(self.code("http://api.lever.co/v0/postings/x"), "scheme_refused")
        self.assertEqual(self.code("file:///etc/hostname"), "bad_url")
        self.assertEqual(self.code("https://api.lever.co:8443/x"), "port_refused")
        # Built from parts so secret scanners do not read a dummy userinfo as a credential.
        userinfo = ":".join(["someone", "x"])
        self.assertEqual(self.code(f"https://{userinfo}@api.lever.co/x"), "bad_url")

    def test_configured_careers_hosts(self) -> None:
        extra = ("careers.example.com", "*.jobs.example.org")
        self.assertEqual(
            policy.check_url("https://careers.example.com/a", extra), "careers.example.com"
        )
        self.assertEqual(
            policy.check_url("https://eu.jobs.example.org/a", extra), "eu.jobs.example.org"
        )
        self.assertEqual(self.code("https://jobs.example.org/a", extra), "host_not_allowlisted")
        self.assertEqual(self.code("https://example.com/a", extra), "host_not_allowlisted")


class FetcherPolicy(AppCase):
    def test_linkedin_never_reaches_the_transport(self) -> None:
        with self.assertRaises(PolicyError) as ctx:
            self.app.fetcher.get("https://www.linkedin.com/jobs/view/4501552099")
        self.assertEqual(ctx.exception.code, "linkedin_refused")
        self.assertEqual(self.transport.calls, [])
        self.assertEqual(len(self.events("fetch_refused")), 1)

    def test_redirect_off_the_allowlist_is_refused(self) -> None:
        self.transport.routes[GH_JOB] = (302, {"location": "https://evil.example/steal"}, b"")
        with self.assertRaises(PolicyError) as ctx:
            self.app.fetcher.get(GH_JOB)
        self.assertEqual(ctx.exception.code, "redirect_refused")
        self.assertEqual(self.transport.urls(), [GH_JOB])  # the target was never requested
        self.assertIn("evil.example", self.events("fetch_refused")[0])

    def test_redirect_to_linkedin_is_refused(self) -> None:
        self.transport.routes[GH_JOB] = (
            301, {"location": "https://www.linkedin.com/jobs/view/1"}, b"",
        )  # fmt: skip
        with self.assertRaises(PolicyError) as ctx:
            self.app.fetcher.get(GH_JOB)
        self.assertEqual(ctx.exception.code, "redirect_refused")
        self.assertEqual(self.transport.urls(), [GH_JOB])

    def test_redirect_inside_the_allowlist_is_followed(self) -> None:
        moved = "https://boards-api.greenhouse.io/v1/boards/scaleai/jobs/1"
        self.transport.routes[moved] = (302, {"location": "/v1/boards/scaleai/jobs/2"}, b"")
        self.transport.routes["https://boards-api.greenhouse.io/v1/boards/scaleai/jobs/2"] = "{}"
        result = self.app.fetcher.get(moved)
        self.assertEqual(result.status, 200)
        self.assertTrue(result.final_url.endswith("/jobs/2"))

    def test_redirect_loops_end(self) -> None:
        self.transport.routes[GH_JOB] = (302, {"location": GH_JOB}, b"")
        with self.assertRaises(UpstreamError) as ctx:
            self.app.fetcher.get(GH_JOB)
        self.assertEqual(ctx.exception.code, "too_many_redirects")

    def test_one_request_per_second_per_host(self) -> None:
        base = "https://boards-api.greenhouse.io/v1/boards/scaleai/jobs/"
        for n in range(3):
            self.app.fetcher.get(base + str(n))
        self.assertEqual(len(self.clock.slept), 2)
        self.assertTrue(all(s >= 1.0 for s in self.clock.slept), self.clock.slept)
        # Another host has its own budget.
        self.app.fetcher.get(LEVER_JOB)
        self.assertEqual(len(self.clock.slept), 2)

    def test_the_rate_limit_floor_cannot_be_configured_away(self) -> None:
        import os
        import tempfile

        from career_intel import config

        with tempfile.NamedTemporaryFile("w", suffix=".toml", delete=False) as fh:
            fh.write("[fetch]\nmin_interval_s = 0.01\n[jobspy]\nmin_interval_s = 0\n")
        self.addCleanup(os.unlink, fh.name)
        loaded = config.load(type(self.tmp)(fh.name))
        self.assertEqual(loaded.min_interval_s, 1.0)
        self.assertGreaterEqual(loaded.jobspy_min_interval_s, 5.0)

    def test_cache_serves_repeat_requests_without_the_network(self) -> None:
        first = self.app.fetcher.get(GH_JOB)
        second = self.app.fetcher.get(GH_JOB)
        self.assertFalse(first.from_cache)
        self.assertTrue(second.from_cache)
        self.assertEqual(first.body, second.body)
        self.assertEqual(self.transport.urls(), [GH_JOB])

    def test_expired_cache_revalidates_with_etag(self) -> None:
        body = self.transport.routes[GH_JOB]

        def route(headers: dict) -> tuple:
            if headers.get("If-None-Match") == '"v1"':
                return 304, {}, b""
            return 200, {"etag": '"v1"'}, body

        self.transport.routes[GH_JOB] = route
        self.app.fetcher.get(GH_JOB)
        self.clock.advance(self.config.cache_ttl_s + 1)
        again = self.app.fetcher.get(GH_JOB)
        self.assertEqual(again.status, 200)
        self.assertEqual(again.text(), body)
        self.assertEqual(self.transport.calls[1][1].get("If-None-Match"), '"v1"')
        self.assertTrue(self.app.fetcher.get(GH_JOB).from_cache)
        self.assertEqual(len(self.transport.calls), 2)

    def test_missing_boards_are_cached_negatively(self) -> None:
        url = "https://api.lever.co/v0/postings/nope?mode=json"
        self.assertEqual(self.app.fetcher.get(url).status, 404)
        self.assertEqual(self.app.fetcher.get(url).status, 404)
        self.assertEqual(self.transport.urls(), [url])

    def test_throttling_and_server_errors_are_reported_not_cached(self) -> None:
        self.transport.routes[GH_JOB] = (429, {"retry-after": "30"}, b"")
        with self.assertRaises(UpstreamError) as ctx:
            self.app.fetcher.get(GH_JOB)
        self.assertEqual(ctx.exception.code, "rate_limited")
        self.assertEqual(ctx.exception.trusted()["retry_after_s"], 30)
        self.assertEqual(ctx.exception.trusted()["http_status"], 429)
        self.transport.routes[GH_JOB] = (503, {}, b"")
        with self.assertRaises(UpstreamError):
            self.app.fetcher.get(GH_JOB)
        self.assertEqual(len(self.transport.calls), 2)

    def test_requests_are_get_with_an_honest_user_agent(self) -> None:
        self.app.fetcher.get(GH_JOB)
        agent = self.transport.calls[0][1]["User-Agent"]
        self.assertTrue(agent.startswith("career-intel/"))
        self.assertNotIn("Mozilla", agent)

    def test_state_is_private(self) -> None:
        self.assertEqual(self.config.state_dir.stat().st_mode & 0o777, 0o700)
        self.assertEqual(self.config.db_path.stat().st_mode & 0o777, 0o600)


if __name__ == "__main__":
    unittest.main()
