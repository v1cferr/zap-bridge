"""Parsers against recorded responses (Scale AI, Palantir, Cohere; recorded 2026-12-12)."""

from __future__ import annotations

import copy
import json
import unittest

from helpers import CAREERS_PAGE, fixture

from career_intel import urls
from career_intel.errors import UpstreamError
from career_intel.model import iso_datetime, norm_employment_type, norm_work_mode
from career_intel.sources import ashby, greenhouse, jsonld, lever
from career_intel.textutil import clean_text, collapse, html_to_text, skill_key


class Greenhouse(unittest.TestCase):
    def setUp(self) -> None:
        self.board = greenhouse.parse_board("scaleai", fixture("greenhouse_board_scaleai.json"))

    def test_board(self) -> None:
        self.assertEqual([p.external_id for p in self.board],
                         ["4751149005", "4753839005", "4758377005"])  # fmt: skip
        first = self.board[0]
        self.assertEqual(first.title, "Senior Applied AI Engineer")
        self.assertEqual(first.company, "Scale AI")
        self.assertEqual(first.location, "Kuwait City, Kuwait")
        self.assertEqual(first.published_at, "2026-11-10T14:48:49Z")
        self.assertIn("retrieval-augmented generation", first.description_text)
        self.assertNotIn("<", first.description_text[:200])

    def test_nothing_is_guessed(self) -> None:
        first = self.board[0]
        # Greenhouse has no structured work mode or employment type, and this posting has
        # no pay range: all of it stays unpublished.
        self.assertIsNone(first.work_mode)
        self.assertIsNone(first.employment_type)
        self.assertIsNone(first.salary_min)
        self.assertIsNone(first.salary_currency)
        self.assertEqual(first.structured_fields(), ["location"])

    def test_pay_range_repeated_per_location_is_one_range(self) -> None:
        paid = self.board[1]
        self.assertEqual((paid.salary_min, paid.salary_max, paid.salary_currency),
                         (203200.0, 254000.0, "USD"))  # fmt: skip
        self.assertIsNone(paid.salary_period)  # the API does not state the period

    def test_differing_pay_ranges_are_left_unpublished(self) -> None:
        data = json.loads(fixture("greenhouse_board_scaleai.json"))
        job = copy.deepcopy(data["jobs"][1])
        job["pay_input_ranges"][0]["max_cents"] += 100
        self.assertIsNone(greenhouse.parse_board("x", json.dumps({"jobs": [job]}))[0].salary_min)

    def test_single_job_endpoint(self) -> None:
        job = greenhouse.parse_job("scaleai", "4751149005",
                                   fixture("greenhouse_job_scaleai_4751149005.json"))  # fmt: skip
        self.assertEqual(job.description_text, self.board[0].description_text)

    def test_garbage_is_an_upstream_error(self) -> None:
        with self.assertRaises(UpstreamError):
            greenhouse.parse_board("x", "<html>challenge</html>")


class Lever(unittest.TestCase):
    def test_board(self) -> None:
        board = lever.parse_board("palantir", fixture("lever_board_palantir.json"))
        first = board[0]
        self.assertEqual(first.title, "Software Engineer - Applied AI, Defense Applications")
        self.assertEqual((first.work_mode, first.employment_type), ("hybrid", "full_time"))
        self.assertEqual(first.location, "Washington, D.C.")
        self.assertIsNone(first.company)  # Lever does not publish the company's name
        self.assertIsNone(first.salary_min)
        self.assertEqual((board[1].work_mode, board[1].employment_type), ("onsite", "internship"))

    def test_single_posting_and_structured_salary(self) -> None:
        raw = json.loads(fixture("lever_job_palantir_ca222ecd.json"))
        job = lever.parse_job("palantir", raw["id"], json.dumps(raw))
        self.assertEqual(job.external_id, "ca222ecd-b659-4e3e-aee5-d85655c7bbc8")
        raw["salaryRange"] = {"min": 120000, "max": 160000, "currency": "USD",
                              "interval": "per-year-salary"}  # fmt: skip
        paid = lever.parse_job("palantir", raw["id"], json.dumps(raw))
        self.assertEqual((paid.salary_min, paid.salary_max, paid.salary_currency, paid.salary_period),
                         (120000.0, 160000.0, "USD", "year"))  # fmt: skip


class Ashby(unittest.TestCase):
    def setUp(self) -> None:
        self.body = fixture("ashby_board_cohere.json")
        self.board = ashby.parse_board("cohere", self.body)

    def test_board(self) -> None:
        first = self.board[0]
        self.assertEqual(first.title, "AI Engineer - Cybersecurity")
        self.assertEqual(first.employment_type, "full_time")
        self.assertIsNone(first.work_mode)  # workplaceType is null in the source
        self.assertIsNone(first.salary_min)

    def test_published_compensation(self) -> None:
        paid = self.board[1]
        self.assertEqual((paid.salary_min, paid.salary_max, paid.salary_currency, paid.salary_period),
                         (250000.0, 535000.0, "CAD", "year"))  # fmt: skip
        self.assertEqual(paid.work_mode, "remote")
        self.assertIn("CA$250K", paid.description_text)

    def test_single_posting_is_filtered_from_the_board(self) -> None:
        job = ashby.parse_job("cohere", "1fa01a03-9253-4f62-8f10-0fe368b38cb9", self.body)
        self.assertEqual(job.title, "Forward Deployed Engineer, Agentic Platform")
        self.assertIsNone(ashby.parse_job("cohere", "missing", self.body))

    def test_unlisted_postings_are_skipped(self) -> None:
        data = json.loads(self.body)
        data["jobs"][0]["isListed"] = False
        self.assertEqual(len(ashby.parse_board("cohere", json.dumps(data))), 2)


class JsonLd(unittest.TestCase):
    def test_recorded_careers_page(self) -> None:
        found = jsonld.parse_page(CAREERS_PAGE, fixture("careers_page_jsonld.html"))
        self.assertEqual(len(found), 1)
        job = found[0]
        self.assertEqual(job.source, "jsonld")
        self.assertEqual(job.provenance, "jsonld")
        self.assertEqual(job.title, "Software Engineer - Applied AI, Defense Applications")
        self.assertEqual(job.company, "Palantir Technologies")
        self.assertEqual(job.employment_type, "full_time")
        self.assertEqual(job.url, CAREERS_PAGE)
        self.assertIsNone(job.salary_min)
        self.assertGreater(len(job.description_text), 1000)

    def test_graph_salary_and_remote(self) -> None:
        node = {
            "@context": "https://schema.org",
            "@graph": [
                {"@type": "Organization", "name": "Acme"},
                {
                    "@type": ["JobPosting"],
                    "title": "LLM Engineer",
                    "description": "<p>Build <b>RAG</b> systems.</p><script>alert(1)</script>",
                    "hiringOrganization": {"@type": "Organization", "name": "Acme"},
                    "jobLocationType": "TELECOMMUTE",
                    "employmentType": ["FULL_TIME"],
                    "datePosted": "2026-12-01",
                    "jobLocation": {"address": {"addressLocality": "Recife",
                                                "addressCountry": "BR"}},
                    "baseSalary": {"@type": "MonetaryAmount", "currency": "BRL",
                                   "value": {"minValue": 15000, "maxValue": 22000,
                                             "unitText": "MONTH"}},
                },
            ],
        }  # fmt: skip
        # Real pages escape the closing tag inside JSON, or the script element would end.
        body = json.dumps(node).replace("</", "<\\/")
        page = f'<script type="application/ld+json">{body}</script>'
        job = jsonld.parse_page("https://careers.example.com/a?utm_source=x", page)[0]
        self.assertEqual(job.description_text, "Build RAG systems.")
        self.assertEqual((job.work_mode, job.employment_type), ("remote", "full_time"))
        self.assertEqual(job.location, "Recife, BR")
        self.assertEqual((job.salary_min, job.salary_max, job.salary_currency, job.salary_period),
                         (15000.0, 22000.0, "BRL", "month"))  # fmt: skip
        same = jsonld.parse_page("https://careers.example.com/a/?gclid=2&utm_medium=y#x", page)[0]
        self.assertEqual(job.external_id, same.external_id)

    def test_pages_without_a_posting(self) -> None:
        self.assertEqual(jsonld.parse_page("https://x", "<html><body>hi</body></html>"), [])
        broken = '<script type="application/ld+json">{not json</script>'
        self.assertEqual(jsonld.parse_page("https://x", broken), [])
        other = '<script type="application/ld+json">{"@type": "Organization"}</script>'
        self.assertEqual(jsonld.parse_page("https://x", other), [])


class Urls(unittest.TestCase):
    def test_linkedin_is_reduced_to_the_job_id(self) -> None:
        cases = {
            "https://www.linkedin.com/jobs/view/4501552099": "4501552099",
            "https://www.linkedin.com/jobs/view/4477227218/?refId=abc": "4477227218",
            "linkedin.com/jobs/view/senior-ai-engineer-at-acme-4501552099?trk=x": "4501552099",
            "https://www.linkedin.com/jobs/search/?currentJobId=4501552099&keywords=llm": "4501552099",
            "https://br.linkedin.com/comm/jobs/view/4501552099": "4501552099",
            "https://lnkd.in/dAbCdEf": None,
            "https://www.linkedin.com/in/someone": None,
        }
        for url, job_id in cases.items():
            parsed = urls.classify(url)
            self.assertEqual((parsed.kind, parsed.job_id), ("linkedin", job_id), url)

    def test_ats_urls(self) -> None:
        cases = {
            "https://boards.greenhouse.io/scaleai/jobs/4751149005": ("greenhouse", "scaleai", "4751149005"),
            "https://job-boards.greenhouse.io/scaleai/jobs/4751149005?gh_src=x": ("greenhouse", "scaleai", "4751149005"),
            "https://boards.greenhouse.io/embed/job_app?for=scaleai&token=4751149005": ("greenhouse", "scaleai", "4751149005"),
            "https://boards.greenhouse.io/scaleai": ("greenhouse", "scaleai", None),
            "https://jobs.lever.co/palantir/ca222ecd-b659-4e3e-aee5-d85655c7bbc8/apply": ("lever", "palantir", "ca222ecd-b659-4e3e-aee5-d85655c7bbc8"),
            "https://jobs.ashbyhq.com/cohere/6feace09-9785-4f66-92e7-a310dd513cb0": ("ashby", "cohere", "6feace09-9785-4f66-92e7-a310dd513cb0"),
            "https://jobs.ashbyhq.com/cohere": ("ashby", "cohere", None),
        }  # fmt: skip
        for url, expected in cases.items():
            parsed = urls.classify(url)
            self.assertEqual((parsed.kind, parsed.org, parsed.job_id), expected, url)
        self.assertEqual(urls.classify("https://jobs.eu.lever.co/acme/1").region, "eu")
        self.assertEqual(urls.classify("https://acme.gupy.io/jobs/123").kind, "page")


class Text(unittest.TestCase):
    def test_html_to_text(self) -> None:
        html = (
            "<h2>Role</h2><p>Build&nbsp;things &amp; ship.</p><ul><li>Python</li><li>Go</li></ul>"
        )
        self.assertEqual(html_to_text(html), "Role\n\nBuild things & ship.\n\n- Python\n\n- Go")
        self.assertEqual(html_to_text("<style>p{}</style><script>x()</script>ok"), "ok")

    def test_canonical_text(self) -> None:
        self.assertEqual(clean_text("  a ​ b\t c \n\n\n\n d  "), "a b c\n\nd")
        self.assertEqual(collapse("a\n\n b c"), "a b c")

    def test_skill_keys(self) -> None:
        cases = {"RAG": "rag", "C++": "cpp", "C#": "csharp", ".NET": "dotnet",
                 "Retrieval Augmented Generation": "retrieval-augmented-generation",
                 "Node.js": "node-js", "  LLMOps ": "llmops", "Programação": "programacao"}  # fmt: skip
        for raw, key in cases.items():
            self.assertEqual(skill_key(raw), key)

    def test_normalizers_only_map_explicit_values(self) -> None:
        self.assertEqual(norm_work_mode("OnSite"), "onsite")
        self.assertEqual(norm_work_mode("on-site"), "onsite")
        self.assertIsNone(norm_work_mode("unspecified"))
        self.assertIsNone(norm_work_mode(None))
        self.assertEqual(norm_employment_type("Full-time"), "full_time")
        self.assertIsNone(norm_employment_type("Scholarship"))
        self.assertEqual(iso_datetime(1793658066000), "2026-11-02T22:21:06Z")
        self.assertIsNone(iso_datetime("not a date"))
        self.assertIsNone(iso_datetime(float("nan")))


if __name__ == "__main__":
    unittest.main()


class SkillKeyVectors(unittest.TestCase):
    def test_skill_key_matches_the_vectors_shared_with_the_context_repository(self) -> None:
        # The same file is docs/skill-key-vectors.json in v1cferr/context, where the notes'
        # validator runs it. Two copies of one function drift unless one table fails both.
        vectors = json.loads(fixture("skill-key-vectors.json"))
        self.assertGreater(len(vectors), 20)
        for raw, expected in vectors:
            self.assertEqual(skill_key(raw), expected, raw)


class JsonLdPageKey(unittest.TestCase):
    """Review finding 6: postings selected by a query parameter are different postings."""

    def test_identifying_query_parameters_are_part_of_the_key(self) -> None:
        key = jsonld.page_key
        base = "https://careers.example.com/job"
        distinct = {
            key(base), key(base + "?id=1"), key(base + "?id=2"), key(base + "?gh_jid=1"),
            key(base + "?jobId=1"), key(base + "?id=1&lang=pt"), key(base + "/1"),
            key("https://other.example.com/job?id=1"),
        }  # fmt: skip
        self.assertEqual(len(distinct), 8)

    def test_tracking_parameters_order_case_and_fragment_are_not(self) -> None:
        key = jsonld.page_key
        same = {
            key("https://careers.example.com/job?id=1&lang=pt"),
            key("https://CAREERS.example.com/job/?lang=pt&id=1"),
            key("https://careers.example.com/job?utm_source=li&id=1&lang=pt&gh_src=abc#apply"),
            key(
                "https://careers.example.com/job?id=1&fbclid=x&lang=pt&ref=whatsapp&UTM_Campaign=z"
            ),
        }
        self.assertEqual(len(same), 1)


class MalformedUpstream(unittest.TestCase):
    """Review finding 10: remote data of the wrong shape must cost one entry, not a traceback."""

    def gh_job(self, **changes: object) -> dict:
        job = json.loads(fixture("greenhouse_board_scaleai.json"))["jobs"][0]
        job.update(changes)
        return job

    def test_greenhouse_entries_of_the_wrong_shape_are_skipped(self) -> None:
        good = self.gh_job()
        board = {"jobs": [
            "not an object", 7, None, ["x"],
            self.gh_job(id=1, location="Remote, as a string"),
            self.gh_job(id=2, location={"name": ["a", "list"]}),
            self.gh_job(id=3, title={"not": "a string"}),
            self.gh_job(id=4, content=None),
            self.gh_job(id=5, departments="Engineering", pay_input_ranges={"min_cents": 1}),
            self.gh_job(id=6, departments=[None, "x", {"name": 5}]),
            good,
        ]}  # fmt: skip
        found = greenhouse.parse_board("scaleai", json.dumps(board))
        self.assertEqual([p.external_id for p in found], ["1", "2", "5", "6", str(good["id"])])
        # A field of the wrong type is "not published", never a stringified guess.
        self.assertIsNone(found[0].location)
        self.assertIsNone(found[1].location)
        self.assertIsNone(found[2].department)
        self.assertIsNone(found[2].salary_min)

    def test_wrong_top_level_shapes_are_upstream_errors(self) -> None:
        for body in ('{"jobs": "x"}', '{"jobs": {"a": 1}}', "[]", '"x"', "null", "{}"):
            with self.assertRaises(UpstreamError, msg=body) as ctx:
                greenhouse.parse_board("x", body)
            self.assertEqual(ctx.exception.code, "malformed_response")
        for body in ("{}", '"x"', "null", '{"jobs": 3}'):
            with self.assertRaises(UpstreamError, msg=body):
                ashby.parse_board("x", body)
            with self.assertRaises(UpstreamError, msg=body):
                lever.parse_board("x", body)
        with self.assertRaises(UpstreamError):
            greenhouse.parse_job("x", "1", json.dumps(self.gh_job(title=None)))
        with self.assertRaises(UpstreamError):
            lever.parse_job("x", "1", '{"id": "1", "text": 5}')

    def test_lever_and_ashby_tolerate_odd_fields(self) -> None:
        job = json.loads(fixture("lever_job_palantir_ca222ecd.json"))
        job.update(categories="x", lists=["a", {"text": 1, "content": None}], salaryRange=[1])
        parsed = lever.parse_board("palantir", json.dumps([job, 5, "x", {"id": "z"}]))
        self.assertEqual(len(parsed), 1)
        self.assertIsNone(parsed[0].location)
        board = json.loads(fixture("ashby_board_cohere.json"))
        board["jobs"][0].update(compensation="lots", location=["x"], workplaceType={"a": 1})
        board["jobs"].insert(0, "junk")
        parsed = ashby.parse_board("cohere", json.dumps(board))
        self.assertEqual(len(parsed), 3)
        self.assertIsNone(parsed[0].location)
        self.assertIsNone(parsed[0].work_mode)

    def test_deeply_nested_json_ld_is_skipped(self) -> None:
        deep = "[" * 100_000 + "]" * 100_000
        nested = '{"@graph": [' * 5000 + '{"@type": "Thing"}' + "]}" * 5000
        page = (
            f'<script type="application/ld+json">{deep}</script>'
            f'<script type="application/ld+json">{nested}</script>'
            '<script type="application/ld+json">{"@type": "JobPosting", "title": ["x"],'
            ' "description": {"a": 1}}</script>'
            '<script type="application/ld+json">{"@type": "JobPosting", "title": "LLM Engineer",'
            ' "description": "Build RAG systems with Python.", "jobLocation": "x",'
            ' "hiringOrganization": 5, "baseSalary": "a lot"}</script>'
        )
        found = jsonld.parse_page("https://careers.example.com/a", page)
        self.assertEqual([p.title for p in found], ["LLM Engineer"])
        self.assertIsNone(found[0].company)

    def test_non_finite_numbers_are_not_published(self) -> None:
        from career_intel.model import number

        for value in (float("inf"), float("-inf"), float("nan"), 1e999, "1e999", "inf", -5, 0,
                      True, None, "x", [1]):  # fmt: skip
            self.assertIsNone(number(value), repr(value))
        self.assertEqual(number("150000"), 150000.0)
        node = {
            "@type": "JobPosting",
            "title": "LLM Engineer",
            "description": "Build RAG systems with Python.",
            "baseSalary": {"currency": "USD", "value": {"minValue": 1e999, "maxValue": 1e999}},
        }
        page = f'<script type="application/ld+json">{json.dumps(node)}</script>'
        self.assertIn("Infinity", page)
        job = jsonld.parse_page("https://careers.example.com/a", page)[0]
        self.assertEqual((job.salary_min, job.salary_max, job.salary_currency), (None, None, None))
