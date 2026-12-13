# Career Intelligence: architecture

Status: **phases 1 to 3 implemented** as a skill-backed CLI, `career-intel`, in
[`tools/career-intel`](../../tools/career-intel). The research below was done on 2026-12-12 and
recommended a separate service with an MCP server; the owner decided otherwise the same day. The
decisions are recorded in [Owner decisions](#owner-decisions-2026-12-12) and the resulting design
in [Design as built](#design-as-built-skill-backed-cli). Sections written for the proposal are
kept as the record of what was considered, and say so where a decision overrode them.

On 2026-12-13 the owner reversed one of those decisions: `career-intel` may read a single
LinkedIn job posting, logged out, behind a switch that is off by default. That decision, the
terms-of-use risk it accepts and its safeguards are in
[ADR 0001](adr-0001-linkedin-guest.md). Where this document says LinkedIn is never fetched, it
describes the default configuration and every LinkedIn page other than that one posting.

## Why this exists

On 2026-12-12 the owner sent two LinkedIn job links (`jobs/view/4501552099`,
`jobs/view/4477227218`) to the bot and asked for an analysis. It failed three ways at once:

1. LinkedIn's guest endpoint (`jobs-guest/jobs/api/jobPosting/<id>`) returned a ~24 KB
   JavaScript anti-bot challenge with a meta refresh and no job content.
2. The agent's auto-mode permission classifier refused the generic fetch tools (ad-hoc `curl`
   of an arbitrary URL).
3. Web search by job id found nothing.

The goal is a module that detects job URLs in WhatsApp messages, extracts the posting with
source grounding, compares it with the owner's professional context, and keeps a local history
for trend analysis — without LinkedIn credentials, without violating any platform's access
rules, and without touching the bot's existing features.

## Owner decisions (2026-12-12)

| Topic      | Decision                                                                                  |
| ---------- | ----------------------------------------------------------------------------------------- |
| Shape      | Skill-only with scripts: a versioned CLI in this repo. No daemon, no MCP server           |
| Sources    | Greenhouse, Lever, Ashby APIs; JobPosting JSON-LD; pasted or screenshot text              |
| JobSpy     | Optional, Indeed and Glassdoor only, off by default; never its LinkedIn backend           |
| LinkedIn   | Never fetched, no credentials or cookies; a link is reduced to its job id (see ADR 0001)  |
| Profile    | New `career` scope in v1cferr/context, one note per skill, synced into the database       |
| Results    | Short answer in the WhatsApp group; long analyses in the Orca chat; dashboard is phase 4  |
| Storage    | SQLite, one `career.db` under `~/.local/state/career-intel` (0700)                        |
| Extraction | By the calling agent's LLM, one verbatim quote per field, verified by the CLI             |
| Matching   | Hybrid: deterministic per-skill score with evidence; the LLM only proposes mappings       |
| Ambiguity  | Confirm in chat when the company to ATS match is ambiguous                                |
| Gupy       | Paste or screenshot                                                                       |
| Language   | Replies in pt-BR with technical terms in English                                          |
| Priorities | Recent AI/ML/LLM Engineering, RAG, LLMOps and AI Systems Engineering roles (configurable) |
| Never      | Invent a requirement, salary or description; apply to a job; trust fetched content        |

Two of these override the proposal: the shape (the proposal recommended option B, a separate
service with an MCP server) and JobSpy (the proposal ruled it out; the owner accepted the terms
of use trade-off for Indeed and Glassdoor, and only for those two).

## Design as built: skill-backed CLI

```text
WhatsApp message ──► zap-bridge ──► webhook ──► Orca bot (Claude run)
                                                   │ skill: career-intel (SKILL.md)
                                                   ▼
                                    career-intel <subcommand>     allowed by command prefix
                                                   │
        ┌──────────────┬───────────────┬───────────┴───────┬──────────────────┐
        ▼              ▼               ▼                   ▼                  ▼
   resolve/probe    ingest-text     extract              match             trends
   GET to an        stdin JSON      stdin JSON,          arithmetic over   counts over
   allowlisted      from a paste    each quote checked   profile_skills    a time window
   host, or none    or screenshot   against the text
        └──────────────┴───────────────┴─────────┬─────────┴──────────────────┘
                                                 ▼
                         ~/.local/state/career-intel/career.db (SQLite, WAL)
```

The policy the proposal wanted enforced by a service is enforced by the CLI instead, in code and
under test. A command prefix is safe to allow only if the harness refuses everything a shell
adds to a command: a second command after `;`, `&&` or a line break, a pipe, a substitution, a
heredoc and redirection in either direction (`career-intel status > ~/.bashrc` starts with the
prefix). Since that is a property of the harness, the tool is built so the permission does not
have to be a prefix at all:

- **No text on the command line, and no operator.** A URL, a company name, a title, pasted text
  and every quote reach the tool inside one JSON object, which the agent writes with its file
  tool into `~/.local/state/career-intel/inbox` and names with `--input <name>.json`. The name
  is not a path: it has a fixed charset, is looked up in the inbox only, may not be a symlink,
  and the file is removed once read, so the tool still cannot be asked to read an arbitrary
  file. Arguments are integers, fixed flags and that name. The first skill draft used a heredoc
  with a fixed delimiter and quoted arguments; a pasted line equal to the delimiter, or a name
  with a quote in it, ended the quoting and ran as shell. The interface no longer has that
  shape, and stdin remains only as an alternative for a caller that has no file tool.
- **Exact command forms.** Every command the skill runs is one line of fixed words with at
  most an integer and a request file name varying. `skill/SKILL.md` lists them, the README gives
  them as one anchored pattern, and a test fails if the skill mentions a command outside the
  list. The bot's permissions can allow those forms and nothing else.

- **One network path.** `fetch.py` is the only module that opens a connection. It sends `GET`
  over HTTPS to an exact host allowlist: the three ATS API hosts, plus the careers hosts the owner
  lists in the config. Every redirect hop is checked again.
- **LinkedIn is refused first.** `linkedin.com`, `lnkd.in` and `licdn.com` are rejected before the
  allowlist is consulted, so listing them in the config changes nothing. `resolve` never passes a
  LinkedIn URL to the fetcher at all: it extracts the job id and stops, unless the owner enabled
  `linkedin_guest` ([ADR 0001](adr-0001-linkedin-guest.md)), in which case a separate client
  with its own closed set of URLs reads that one posting. Hosts are normalized
  (NFKC, IDNA, lower case, trailing dot) before both checks, a URL spelled with non-ASCII
  look-alikes is refused outright, and a wildcard entry must keep two labels.
- **No flag widens the policy.** The config path comes from the environment, not from an
  argument. Hosts, the JobSpy switch and the profile path exist only in the config file.
- **No path arguments.** The only file the caller can name is a request in the inbox, so the
  tool cannot be asked to read an arbitrary file into its output.
- **Rate limit and cache without a daemon.** The next free slot per host is reserved in the
  database inside a write transaction, so concurrent runs share one budget of about one request
  per second. Responses are cached for six hours with ETag revalidation; a 404 is remembered for
  a day so probing does not repeat itself. The cache and the event log are pruned on write.
- **Untrusted text is fenced.** Output starts with a JSON object that holds only values the tool
  computed (ids, enums, numbers, timestamps) and messages from a fixed vocabulary. Text from
  outside follows in a block fenced by a random per-run nonce, with a line stating it is data.
  That includes error details: a redirect target, a `Retry-After` that is not a number, a JobSpy
  exception and an unknown payload key never appear in the first object. Malformed upstream
  data is an `upstream` error like any other, and non-finite numbers are rejected.
- **The audience is not the agent's choice.** `match`, `profile` and `trends` answer for a group
  by default. The owner view needs the fixed flag `--owner-chat`, which the skill passes only for
  a run started from the owner's private Orca chat.

How the proposal's pieces map:

| Proposal (option B)                | As built                                                  |
| ---------------------------------- | --------------------------------------------------------- |
| Fetcher inside a service           | `career-intel resolve`, `probe`, `board`, `refresh`       |
| Read-only MCP tools                | CLI subcommands, allowed by the `career-intel` prefix     |
| `POST /extract` on localhost       | `career-intel extract <job_id>`, JSON on stdin            |
| Tool arguments                     | one JSON request file per command, no text in argv        |
| `get_match(job_id)`                | `career-intel match <job_id>`                             |
| Go, `modernc.org/sqlite`, own repo | Python standard library plus PyYAML, `tools/career-intel` |
| Own flake, home-manager service    | `packages.career-intel` in this flake; nothing runs       |

Python over Go: the standard library already covers HTTP, SQLite, JSON, TOML and HTML parsing, so
the only dependency is PyYAML (profile frontmatter), and JobSpy, a Python library, plugs in
without a second runtime. The Go module and the zap-bridge binary are untouched.

### What each requirement became

- **Resolution order for a LinkedIn link**: cache (`job_refs` maps the id to a stored job), then
  the optional `linkedin_guest` read (off by default, [ADR 0001](adr-0001-linkedin-guest.md)), then
  ask the sender, then `probe` over the ATS boards, then a careers page through JSON-LD, then an
  explicit "unresolved". `probe` stores nothing: it lists candidates and says whether the sender
  must confirm.
- **Nothing invented**: source modules map only fields the source states. `extract` accepts a
  quote only when it is whole words and whole numbers of the title or the description, and only
  when the quote states the value: an enum keyword as a token in a context that means it (not
  `remote sensing`, `internal tools` or `senior leadership`), a location beside a location cue,
  a salary that is one currency-marked amount or range with pay wording and no benefit, cost or
  funding word, read one way by its separators, with `min` first and `max` last. A requirement
  keeps its skill only if the quote names the key or an alias, and its kind only if the posting
  presents it that way. What fails
  stays `NULL`, is printed under `not_published` and carries a reason code.
- **Explainable score**: `score = 100 × Σ weight × level / Σ weight` over the skills the profile
  has assessed, with the job quote and the profile evidence stored per skill. A skill absent from
  the profile, or present with level `unknown`, is `unknown`: left out of the score and reported
  through `coverage`. Notes with `status: draft`, or with no status, count but are flagged as
  unconfirmed for every audience, and `unconfirmed` states what share of the scored weight
  rests on them.
- **Profile privacy**: for a group, a note whose visibility is not in `share_visibility` shows
  the skill name, the have/partial/gap/unknown status and whether it is confirmed, never its
  level or evidence. The owner's chat sees every note.
- **Provenance and history**: every job records its source, provenance, first and last sighting
  and closing date; `job_field_evidence` records whether each normalized field came from the
  source or from a verified quote; `events` records refusals and resolutions.
- **Dedup**: `(source, external id)` identifies a posting; a JSON-LD page is keyed by its path
  and its query without tracking parameters, so `?id=1` and `?id=2` are two postings. A duplicate
  is only ever another source's copy: same text or same company and title, with locations that
  do not disagree. One board listing a role in two cities keeps both. A posting is marked closed
  only when a complete listing no longer has it: one unreadable entry and nothing is closed,
  because that entry may be any stored posting. A changed description
  resets the extraction, because its quotes no longer hold; changed structured fields (salary,
  location, URL) are written even when the description is the same.
- **Trends**: `career-intel trends` counts over `v_jobs` inside one `--months` window that every
  view honours, resolves skill aliases through the profile the way `match` does, and prints the
  caveats that go with a small sample. Skill keys the profile has are printed in the trusted
  object; keys that only postings name are counted there and listed inside the fence.
  `v_role_monthly` and `v_work_mode_monthly` remain as views.

### Live validation (2026-12-12)

Run once by hand against real public boards, through the same fetcher the tests exercise:

| Board                  | Result                                                                    |
| ---------------------- | ------------------------------------------------------------------------- |
| Greenhouse `anthropic` | 718 postings listed                                                       |
| Greenhouse `scaleai`   | 162 listed; one posting resolved, company name and location structured    |
| Lever `palantir`       | 309 listed; one resolved with work mode and employment type structured    |
| Lever `mistral`        | 404: no public board under that slug, reported as `board_not_found`       |
| Ashby `openai`         | 905 listed, 697 with published compensation                               |
| Ashby `cohere`         | 116 listed; one resolved; `probe` found it by company and title           |
| JSON-LD (two pages)    | One `JobPosting` parsed from a Lever-hosted and an Ashby-hosted page each |
| LinkedIn link          | Reduced to its id, `needs_sender_input`, no request made                  |

The recordings under `tools/career-intel/tests/fixtures` are trimmed copies of those answers.

## Current architecture summary

What exists today, read from this repo, the dotfiles module and `v1cferr/context`:

- **zap-bridge** (this repo, Go 1.26): logs into WhatsApp as a dedicated bot number via
  whatsmeow, stores messages of active groups in SQLite (`modernc.org/sqlite`, pure Go), and
  serves a localhost-only HTTP API on `127.0.0.1:8787`: `POST /send`, `GET /messages`,
  `GET /healthz`, `GET/POST /quota*`, and the media endpoints (`GET /media`,
  `POST /media/fetch|retry|import|description`). A `/zap` call in an allowed group POSTs a
  `TriggerPayload` (chat, sender, role, text, quoted message with media summary) to the Orca
  bot's webhook; the Claude run answers via `POST /send`. The API refuses non-loopback
  listeners and refuses `POST /send` to chats that are not active groups.
- **Media pipeline**: images, PDFs, audio (whisper.cpp transcripts) and video frames are
  downloaded, indexed and described by the bot (zap-media skill). The bot can already read a
  screenshot or pasted text of a job posting — this is the working fallback today.
- **Deploy**: declarative, from the NixOS dotfiles. `modules/home/services/zap-bridge.nix`
  imports this repo's home-manager module (`nix/hm-module.nix`), runs it as a user service,
  keeps the webhook secret in an `EnvironmentFile` outside the Nix store, and points at a
  whisper model downloaded by hand. The flake pins everything; Renovate and a CI gate (gofmt,
  `go vet`, `go test -race`, lint, govulncheck, `nix build`, `nix flake check`) keep it fresh.
- **Bot skills** (`~/.orca/bots/zapfast/skills`, read-only here): `zapfast-read` (read-only
  SQL over an encrypted ZapFast archive, key from the keyring, allowed command prefix) and
  `zap-media` (read, describe and backfill media via the localhost API).
- **v1cferr/context**: the owner's personal context as code. Markdown notes with versioned
  YAML frontmatter (immutable UUIDv7 `id`, `type`, `scope`, `visibility`, mandatory `sources`
  provenance), JSON Schemas, scopes `personal`, `projects`, `study`, `fai` (work, with a
  `private/` local-only area). Canonical state is committed; everything derived (indexes,
  embeddings) is rebuilt, never committed. Served to agents via basic-memory over MCP. A
  matcher can consume it as plain Markdown + frontmatter — there is no machine-readable skills
  inventory yet, only prose facts and dossiers.

## Dependency evaluation

GitHub figures checked 2026-12-12 via the GitHub API.

| Tool                                    | License    | Stars | Last push  | LinkedIn access            | Verdict                   |
| --------------------------------------- | ---------- | ----- | ---------- | -------------------------- | ------------------------- |
| [speedyapply/JobSpy][jobspy]            | MIT        | 5 022 | 2026-11-20 | guest scraping, no account | No for LinkedIn; optional |
| [ynsz-66/mcp-linkedin][ynsz]            | MIT        | 0     | 2026-10-19 | guest scraping, no account | Ruled out                 |
| [EAlonzoCode/linkedin-jobs-mcp][ea]     | MIT        | 1     | 2026-10-13 | guest scraping, no account | Not as dep; borrow design |
| [stickerdaniel/linkedin-mcp-server][sd] | Apache-2.0 | 4 466 | 2026-12-12 | your logged-in session     | Ruled out                 |

Details and reasoning:

- **JobSpy** is the mature one: 5k stars, actively maintained (last push 2026-11-20), MIT,
  packaged in nixpkgs as [`python3Packages.python-jobspy`][jobspy-nix], so NixOS packaging is
  already solved. It scrapes LinkedIn, Indeed, Glassdoor and others **without credentials**,
  but by scraping pages and private page endpoints the platforms do not offer for automated
  use. Its own README says LinkedIn answers bursts with 429 and recommends proxies, and a 2026
  [Scrapfly roundup][scrapfly] warns its endpoints break without notice. Plainly: **its
  LinkedIn (and Indeed/Glassdoor) backends scrape against those platforms' terms**, which the
  owner's "respect each platform's access rules" requirement rules out. It is also a Python
  dependency in an otherwise Go stack. At most, an optional, separately-approved ingester for
  boards whose terms allow it — not part of the core.
- **ynsz-66/mcp-linkedin** is a single-author FastMCP wrapper around JobSpy plus its own HTML
  parsing of `linkedin.com/jobs-guest/jobs/api/jobPosting/{id}` — **exactly the endpoint that
  returned the anti-bot challenge** in the triggering incident. Zero stars, no community, no
  tests visible, and its entire value is the access LinkedIn is actively blocking and
  [prohibits by contract][li-ua]. Ruled out.
- **EAlonzoCode/linkedin-jobs-mcp** is a zero-dependency Node MCP server over 7 boards. Its
  LinkedIn source scrapes public logged-out pages (same ToS problem, ruled out), but its ATS
  sources (Greenhouse, Lever, Ashby, RemoteOK, Remotive) use **published public APIs**, and
  its design — one small file per source implementing `search()`/`details()`, keyed by company
  `org` so coverage grows with the ATS platform — is worth copying. With 1 star and one
  author, it is an inspiration, not a dependency.
- **stickerdaniel/linkedin-mcp-server** is popular and maintained, but it works by driving
  **your own logged-in LinkedIn browser session** (profiles, companies, jobs, messages). That
  directly violates the owner's "no personal LinkedIn credentials or cookies" requirement and
  risks the personal account, which LinkedIn's [User Agreement][li-ua] (§8.2: no scraping,
  no automated access) and the [hiQ v. LinkedIn outcome][hiq] (its user agreement
  "unambiguously prohibits scraping", upheld; confidential settlement with a broad consent
  judgment) make a real hazard. Ruled out.

### LinkedIn ToS posture, in one paragraph

LinkedIn's User Agreement prohibits scraping and automated access even of public pages, the
courts have enforced that contract claim against hiQ ([Proskauer summary][hiq],
[LinkedIn's statement][li-hiq]), LinkedIn ships active countermeasures (the challenge the bot
hit), and there is no official third-party job-search API. Any component whose value is
"reads LinkedIn for you" is therefore excluded — whether it uses the guest endpoints (JobSpy,
both small MCP servers) or the owner's session (stickerdaniel). The module treats a LinkedIn
URL as an **identifier to resolve elsewhere**, never as something to fetch.

## Job sources that are legitimate

Published, keyless, read-only APIs the module can use as first-class sources:

| Source          | Endpoint (GET)                                               | Salary                      | Notes                                                                   |
| --------------- | ------------------------------------------------------------ | --------------------------- | ----------------------------------------------------------------------- |
| Greenhouse      | `boards-api.greenhouse.io/v1/boards/{org}/jobs?content=true` | `pay_input_ranges` (opt-in) | [Job Board API][gh-api]                                                 |
| Lever           | `api.lever.co/v0/postings/{org}?mode=json`                   | sometimes in text           | [Postings API][lever]; ~1 rps; EU host exists                           |
| Ashby           | `api.ashbyhq.com/posting-api/job-board/{org}`                | `?includeCompensation=true` | [Posting API][ashby]                                                    |
| SmartRecruiters | `api.smartrecruiters.com/v1/companies/{org}/postings`        | sometimes structured        | [Posting API][sr]; 100/page                                             |
| Recruitee       | `{org}.recruitee.com/api/offers/`                            | rarely                      | [Careers Site API][rec]; keyless                                        |
| Workable        | public widget API                                            | unverified                  | To confirm before use                                                   |
| Remotive        | `remotive.com/api/remote-jobs`                               | sometimes                   | [Public JSON API][remotive]                                             |
| RemoteOK        | public JSON feed                                             | ranges included             | Attribution required                                                    |
| JSON-LD         | any careers page with `schema.org/JobPosting`                | when published              | [schema.org][jsonld]; Google [requires it for job rich results][g-jobs] |

Field coverage: all of these give title, location and full description; employment type,
workplace type (remote/hybrid/onsite) and seniority are structured in Ashby and SmartRecruiters,
partly structured in Greenhouse/Lever, and otherwise extracted from text. Published salary is
structured only where the table says so — everywhere else it is **extracted from the
description or absent, never inferred**. Rate limits are mostly unpublished; the module should
self-limit (~1 request/second per host, cache aggressively) regardless.

The JSON-LD fallback matters most: because Google requires `JobPosting` structured data for
job rich results, a large share of careers pages carry a machine-readable copy of the posting
in a `<script type="application/ld+json">` block — a deterministic parse, no LLM needed.

## Resolving a blocked LinkedIn link

What is legitimately extractable from a LinkedIn job URL without logging in: **the job id and
nothing else**. The resolution path, in order:

1. **Cache**: if this job id or a matching (company, title) was seen before, answer from the DB.
2. **Ask the sender** (one short question in the chat): company name and job title — or a
   screenshot / pasted description, which the existing media pipeline already reads. This is
   the cheapest reliable path and it is already how the bot works today.
3. **Company → ATS probe**: with a company name, normalize it into candidate org slugs and
   probe the public ATS endpoints above (`boards-api.greenhouse.io/v1/boards/<slug>/jobs`,
   Lever, Ashby, SmartRecruiters, Recruitee). A hit gives the canonical posting, usually richer
   than LinkedIn's copy (LinkedIn postings are commonly syndicated from these ATSs).
4. **Careers page JSON-LD**: web-search the company's careers portal (title + company), fetch
   the matching page, parse `JobPosting` JSON-LD.
5. **Give up explicitly**: store the job id as `unresolved`, tell the sender what is missing.
   Never silently substitute a similar-looking job.

Every stored posting records which path produced it (`provenance`), so a match report can say
"from the company's Greenhouse board", "from your screenshot", or "unresolved".

## Inspirations

Existing open-source projects in this space, checked 2026-12-12:

| Project                                | Maturity                        | Borrow                                                                     | Avoid                                                 |
| -------------------------------------- | ------------------------------- | -------------------------------------------------------------------------- | ----------------------------------------------------- |
| [Resume-Matcher][rm]                   | 29.6k stars, Apache-2.0, active | local-first matching, 100+ LLM providers via config                        | web-app scope; no ToS-clean ingestion                 |
| [AIHawk Jobs_Applier_AI_Agent][aihawk] | 32.8k stars, MIT, active        | demand proof: the niche is real                                            | auto-apply, LinkedIn automation — both forbidden here |
| [JobSync][jobsync]                     | 1.6k stars, MIT, active         | self-hosted tracker UX, Ollama-local AI, match scoring                     | Next.js monolith; scraping-based discovery            |
| [JobFunnel][jobfunnel]                 | 2.2k stars, MIT, **archived**   | dedup model (content hash + fuzzy title/company), cache layout             | dead project; scraping-only sources                   |
| [linkedin-mcp-server][sd]              | 4.5k stars, Apache-2.0, active  | MCP tool shapes for job lookup                                             | drives your logged-in session                         |
| [linkedin-jobs-mcp][ea]                | 1 star, MIT, 2026-10            | one file per source, `search()`/`details()`, ATS-org reach                 | LinkedIn source; no persistence                       |
| [mcp-linkedin][ynsz]                   | 0 stars, MIT, 2026-10           | batch lookup + LRU cache + 429 backoff ergonomics                          | its whole access method                               |
| [llmground][llmground]                 | small PyPI tool, 2026           | verify extracted values are substrings of the source; fail ambiguous dates | n/a — concept, not a dependency                       |

## Architecture options

### Option A: module inside zap-bridge

New `internal/career` package, new endpoints on the existing `127.0.0.1:8787` API, same SQLite
file or a second one, same home-manager module.

- Pros: one service, one deploy, reuses the store/http/test patterns, trigger payload already
  flows through it.
- Cons: couples an internet-facing fetcher to the component whose one job is **keeping a
  stable WhatsApp session** (its README treats restarts as ban risk — every career-intel bug
  now restarts the WhatsApp bridge); scope creep in a deliberately narrow bridge; LLM-adjacent
  churn lands in a repo with a strict quality gate and a "WhatsApp bridge" identity; no MCP
  surface (the bridge has none and shouldn't grow one).

### Option B: separate service + MCP server (recommended)

A new repo/binary, `career-intel` (Go, same stack as zap-bridge: stdlib HTTP,
`modernc.org/sqlite`, TOML config), running as its own user service:

- **Fetcher**: resolves a job URL to a canonical source (ATS APIs, JSON-LD), deterministic
  normalization, per-host rate limiting, ETag/content-hash caching. The only component that
  touches the network.
- **Store**: its own `career.db` (SQLite), schema below.
- **MCP server (stdio, read-only)**: tools like `resolve_job(url)`, `get_job(id)`,
  `search_board(org, query)`, `list_jobs(filter)`, `get_profile()`, `get_match(job_id)`,
  `trends(query)` — all annotated `readOnlyHint: true` and actually read-only server-side
  (annotations are hints for clients, not a security boundary: [MCP blog][mcp-ann],
  [OWASP MCP cheat sheet][owasp-mcp]). `resolve_job` reads the network but writes nothing the
  caller controls; it is the single, explicitly-allowed fetch path.
- **Write-back endpoint (localhost HTTP, not MCP)**: the agent posts extraction results
  (requirements, technologies, seniority, salary) **with a grounding quote per field**; the
  service verifies each quote is a verbatim substring of the stored source text and rejects
  the rest (the llmground/LMDX pattern). Same shape as zap-bridge's `POST /media/description`.
- **The bot skill** orchestrates: detect URL → `resolve_job` → extract (the agent's own LLM,
  whichever provider Orca runs) → write back → `get_match` → answer in the chat.

LLM-provider independence falls out: the service contains **no LLM calls at all**; whatever
model the Orca bot runs does the extraction and matching narrative, and the service only
verifies and stores.

- Pros: zap-bridge untouched (hard requirement "preserve all current bot features" satisfied
  by construction); clean read-only MCP surface that the permission classifier can allowlist
  by name; own release cadence; reusable from any MCP client, not only the WhatsApp bot.
- Cons: one more repo, flake, module and service to maintain; two SQLite files; the skill
  spans two systems.

### Option C: skill-only (no new service)

A `career-intel` skill like `zap-media`: scripts in the skill directory, `sqlite3` CLI against
a DB file, `curl` to the ATS APIs with an allowed command prefix.

- Pros: cheapest to build; no daemon; iterates fastest.
- Cons: the fetch policy (rate limits, caching, host allowlist, quote verification) lives in
  prompt text and shell scripts — nothing enforces it; ad-hoc `curl` is exactly what the
  permission classifier refused (an allowed-prefix wrapper script helps, but every new
  endpoint re-fights that battle); concurrent runs race on the DB; no MCP surface for other
  agents; trend queries and dedup in shell/SQL glue rot fast.

### Recommendation

> Superseded: the owner chose option C, with its code versioned and tested in this repo. The
> cons listed for option C are answered in [Design as built](#design-as-built-skill-backed-cli).

**Option B.** The incident that motivates this work was a *policy* failure (unvetted fetch
refused, LinkedIn blocked) as much as a technical one. A small, read-only, explicitly-scoped
service is the only shape that fixes both: the classifier can allow `career-intel`'s named
tools because they are provably read-only and host-allowlisted, and the ToS posture is
enforced in one place (the fetcher refuses non-allowlisted hosts, so nobody — including a
prompt-injected agent — can turn it into a LinkedIn scraper). zap-bridge stays a WhatsApp
bridge. The cost (one more small Go repo deployed exactly like this one) is the kind of cost
the owner's stack already absorbs well.

## Data model sketch

> The schema as built is in `tools/career-intel/src/career_intel/db.py`. It follows this sketch
> and adds `job_field_evidence`, `job_refs`, `host_state` and the trend views.

SQLite, WAL mode, one file `~/.local/state/career-intel/career.db` (0700 directory, like
zap-bridge's state):

```sql
companies(id, name, normalized_name UNIQUE, ats_kind, ats_org, careers_url, created_at);

jobs(id, company_id, source,              -- greenhouse|lever|ashby|smartrecruiters|recruitee|jsonld|manual
     external_id, url, canonical_url,
     title, location, work_mode,          -- remote|hybrid|onsite|NULL (never guessed)
     seniority, employment_type,
     salary_min, salary_max, salary_currency, salary_period,  -- only if published
     description_text,                    -- normalized plain text, the grounding source
     raw_json,                            -- the source's verbatim answer
     content_hash,                        -- sha256 of normalized content, for dedup
     provenance,                          -- ats_api|jsonld|sender_paste|screenshot|unresolved
     published_at, first_seen_at, last_seen_at, closed_at,
     UNIQUE(source, external_id));

job_requirements(id, job_id, kind,        -- required|nice_to_have|technology
     text, quote_start, quote_end,        -- char offsets into description_text, verified
     normalized_skill);                   -- taxonomy key, e.g. "rag", "llmops", "go"

profile_skills(id, skill, level, evidence, source_note_id, synced_at);  -- from v1cferr/context

matches(id, job_id, profile_version, score, computed_at);
match_evidence(id, match_id, skill, status,   -- have|partial|gap
     job_quote, profile_evidence, weight);

fetch_cache(url PRIMARY KEY, etag, content_hash, fetched_at, status, ttl_s);
events(id, at, kind, detail);             -- resolution attempts, refusals, errors
```

Dedup: `UNIQUE(source, external_id)` within a source; across sources, `content_hash` plus
fuzzy `(normalized company, title, location)` marks duplicates into a `duplicate_of` column
(JobFunnel's model). Timestamps everywhere; `last_seen_at` vs `closed_at` powers trend math
(median posting lifetime, demand per skill per month).

Trends: plain SQL views over `jobs` × `job_requirements` (e.g. count of postings mentioning
"RAG" per month, salary ranges per seniority). SQLite handles this volume (tens of jobs/week)
trivially; see storage decision below for the DuckDB question.

## Ingestion flow

```text
WhatsApp message ──► zap-bridge ──► webhook ──► Orca bot (Claude run)
                                                   │ skill: career-intel
                                                   ▼
                              career-intel MCP: resolve_job(url)
                                                   │
                      ┌────────────────────────────┼─────────────────────────────┐
                      ▼                            ▼                             ▼
            LinkedIn URL?                 ATS / careers URL?              pasted text / screenshot
            id only, never fetched        fetch via public API            (media pipeline reads it)
                      │                   or JSON-LD, normalize,                 │
                      ▼                   cache, persist                         ▼
            cache hit? ──no──► ask sender company+title ──► ATS probe ──► JSON-LD search
                      │                                        │                │
                      └──── hit ◄──────────────────────────────┴── miss ──► store unresolved,
                      │                                                     say what is missing
                      ▼
            agent extracts requirements/tech/seniority/salary WITH grounding quotes
                      ▼
            POST /extract (localhost): service verifies each quote is a substring, rejects rest
                      ▼
            get_match(job_id): deterministic score over profile_skills + per-skill evidence
                      ▼
            bot answers in the group: match %, haves, gaps, salary if published, source named
```

## Security model

- **Untrusted content**: every fetched description is attacker-controlled input. The skill
  wraps it in explicit delimiters with a per-run nonce before the agent reads it, instructs
  the agent that it is data, and the service never executes anything from it — the layered
  approach OWASP [LLM01:2026][owasp-llm01] and its [prevention cheat sheet][owasp-cs] and
  [Microsoft MSRC][msrc] describe. The lethal-trifecta check ([Willison][trifecta]) passes by
  construction: the career flow reads untrusted content and private context, but its only
  outbound channel is `POST /send` to an active family group — no arbitrary exfiltration
  target. The host allowlist in the fetcher means injected text cannot make the service fetch
  attacker URLs either.
- **Read-only MCP**: all MCP tools are read-only, annotated and enforced server-side;
  annotations alone are a UX hint, not security ([MCP blog][mcp-ann], [OWASP][owasp-mcp]).
  Writes go through the localhost HTTP endpoint with schema validation and quote verification.
- **No credentials**: no LinkedIn account, cookies or API keys for any source; all sources are
  keyless public APIs. Nothing to leak, nothing to ban.
- **No invention**: a field without a verified grounding quote (or a structured API value) is
  NULL and rendered as "not published". Salary especially.
- **Never auto-apply**: no tool writes to any external system. Applying stays human.
- **Permission classifier**: the bot's Orca permissions allowlist the named MCP tools (and/or
  one wrapper CLI, `career-intel fetch <url>`), replacing ad-hoc `curl`. A dedicated,
  documented, read-only tool with a host allowlist is exactly what an auto-mode classifier can
  approve; arbitrary `curl` is exactly what it should keep refusing.
- **Local state**: DB and caches under `~/.local/state/career-intel/` (0700), loopback-only
  HTTP, same posture as zap-bridge.

## What the owner does today vs current best practice

### Read-only MCP

| Aspect            | Today                                                              | Best practice (2025–2026)                                                                                            |
| ----------------- | ------------------------------------------------------------------ | -------------------------------------------------------------------------------------------------------------------- |
| Agent data access | Skills shell out (curl, sqlcipher) behind allowed command prefixes | MCP tools with `readOnlyHint`, enforced server-side, not trusted as a hint ([MCP blog][mcp-ann], [OWASP][owasp-mcp]) |
| Context serving   | basic-memory MCP over v1cferr/context                              | Same pattern — already aligned                                                                                       |

### Prompt-injection defense for fetched content

| Aspect              | Today                                        | Best practice (2025–2026)                                                                                                                                      |
| ------------------- | -------------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| WhatsApp text       | Treated as data; strict trigger/sender rules | Aligned with [LLM01:2026][owasp-llm01] input gating                                                                                                            |
| Fetched web content | No convention yet (fetches were refused)     | Delimit with per-run nonce, treat as data, least-privilege tools, no open outbound channel ([OWASP cheat sheet][owasp-cs], [MSRC][msrc], [Willison][trifecta]) |

### Structured extraction with source grounding

| Aspect             | Today                                  | Best practice (2025–2026)                                                                                                                                |
| ------------------ | -------------------------------------- | -------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Media descriptions | Free-text, factual by instruction only | Per-field verbatim grounding quotes, mechanically verified, unverified fields dropped ([llmground][llmground], [LMDX][lmdx], [SAFEPASSAGE][safepassage]) |

### Matching, scoring and explainability

| Aspect       | Today         | Best practice (2025–2026)                                                                                                                                               |
| ------------ | ------------- | ----------------------------------------------------------------------------------------------------------------------------------------------------------------------- |
| Job matching | None (manual) | Deterministic per-skill scoring with evidence on both sides; LLM proposes mappings, never the arithmetic ([Resume-Matcher][rm], [JobSync][jobsync] as working examples) |

### Persistence, dedup, cache

| Aspect  | Today                                                  | Best practice (2025–2026)                                                                |
| ------- | ------------------------------------------------------ | ---------------------------------------------------------------------------------------- |
| Storage | SQLite (modernc, WAL) per service — zap-bridge pattern | SQLite remains the right call for a local, single-writer app ([sqlite.org][sqlite-when]) |
| Dedup   | Message id uniqueness; media skip-if-downloaded        | Content hash + source external id + fuzzy cross-source match ([JobFunnel][jobfunnel])    |
| Cache   | Media files with status + retry                        | Add ETag/TTL HTTP cache with recorded fetch provenance                                   |

### Nix packaging and pinning

| Aspect    | Today                                                                              | Best practice (2025–2026)                                      |
| --------- | ---------------------------------------------------------------------------------- | -------------------------------------------------------------- |
| Packaging | Flake + `buildGoModule`, hm-module, secrets as strings outside the store, Renovate | Already best practice; repeat it unchanged for the new service |

### Testing

| Aspect | Today                                                                              | Best practice (2025–2026)                                                      |
| ------ | ---------------------------------------------------------------------------------- | ------------------------------------------------------------------------------ |
| Tests  | Table-driven Go tests, `-race -shuffle`, CI gate with lint, govulncheck, nix build | Same, plus recorded API fixtures (golden files) so no test touches the network |

## Nix packaging and deploy

1. This flake exposes `packages.<system>.career-intel` (`nix/career-intel.nix`,
   `buildPythonApplication` on nixpkgs' Python, PyYAML as the only dependency). Its check phase
   runs ruff and the unit tests.
2. dotfiles add the package to `home.packages`. There is no service, no secret and no state
   outside `~/.local/state/career-intel`. The existing home-manager and NixOS modules of
   zap-bridge are unchanged.
3. The owner copies `tools/career-intel/skill/SKILL.md` into
   `~/.orca/bots/zapfast/skills/career-intel/` and allows the `career-intel` command prefix in the
   bot's permissions. An optional `~/.config/career-intel/config.toml` lists careers hosts,
   followed boards and target roles (`tools/career-intel/config.example.toml`).
4. JobSpy: `career-intel.override { withJobSpy = true; }` adds [`python-jobspy`][jobspy-nix] from
   nixpkgs, and `[jobspy] enabled = true` in the config turns the source on. Both are needed.

## Tests

- **Unit**: URL classification (LinkedIn shapes, each ATS, careers pages); normalizers; the quote
  verifier and the salary checks; dedup; profile sync against the contract; the score against a
  hand-computed value.
- **Adversarial**: every value the independent review got stored from a quote that did not state
  it (mid-word slices, `internal` for an internship, funding and headcount as salary, a currency
  code inside a word, the upper bound as the floor) is a rejection test; so are malformed
  upstream answers, look-alike hosts, sender text aimed at the trusted object and a skill file
  that must contain no heredoc and no quoted argument.
- **Fixtures**: trimmed recordings of real Greenhouse, Lever and Ashby answers and of a real
  JSON-LD block. Parsers are tested only against them.
- **Integration**: the CLI in-process over a fake transport and clock, end to end: resolve,
  extract, sync, match, trends; the LinkedIn path through `probe` and through pasted text.
- **Policy**: LinkedIn refused in every shape and never reaching the transport; a redirect off
  the allowlist refused without requesting the target; the rate limit honoured and its floor not
  configurable; ungrounded fields rejected and left `NULL`; JobSpy off by default and unable to
  reach LinkedIn even when enabled; the group view never carrying what a private note says.
- **CI**: the `nix` job builds `.#career-intel`, whose check phase runs all of the above, and
  `nix flake check` builds it again as a flake check. No test touches the network.

## Limitations

- **LinkedIn links need the sender, by default.** The tool gets a job id from the link and
  nothing else. With no company and title, or paste, or screenshot, the posting stays
  unresolved, and short `lnkd.in` links carry no id at all. With `linkedin_guest` enabled
  ([ADR 0001](adr-0001-linkedin-guest.md)) the tool reads the posting itself when LinkedIn
  serves it, and falls back to the sender when it does not.
- **Careers pages need an owner-approved host.** JSON-LD is read only from hosts listed in
  `fetch.careers_hosts`. An unlisted company page is refused, and the path is a paste.
  Pages that build their JSON-LD in the browser have nothing to read: the tool runs no JavaScript.
- **Only three ATSs.** Greenhouse, Lever and Ashby. SmartRecruiters, Recruitee, Workable,
  Workday, iCIMS and Gupy are not implemented; Gupy and the others go through paste or screenshot.
  Lever's EU instance resolves from a link but is not covered by `probe`.
- **The probe guesses slugs.** It tries the company name joined, hyphenated and by its first
  word. A company whose board slug is unrelated to its name is not found, and a first-word match
  can be another company, which is why it always asks for confirmation.
- **Company names.** Lever and Ashby publish only the board slug, so the company is stored under
  the slug unless the sender or the config gives its name. Cross-source dedup depends on that name.
- **Extraction quality is the calling model's.** The CLI proves that a quote exists, that a
  mechanical value is stated by it, that a mapped skill is named in it and that an optional
  marker was not ignored. It cannot prove that nothing was missed, nor that an unmarked
  requirement is really required.
- **The verifier is narrow on purpose.** Values are accepted only through fixed English and
  Portuguese patterns, so true statements phrased another way are rejected and stay "not
  published": seniority implied by years of experience, a location with no cue word, a salary
  with no word that makes it pay, a two-letter skill quoted alone outside a list. It is still
  pattern matching: a sentence built to satisfy a pattern while meaning something else would
  pass, and a posting's own text may lie.
- **A prefix rule depends on the harness.** The tool takes no text in arguments and needs no
  shell operator, but a harness that approves by the first word also approves a second command,
  a pipe or an output redirection after it. Allow the exact command forms instead, or check the
  prefix rule against the five probes the README lists before relying on it.
- **The wildcard check is not the Public Suffix List.** `fetch.careers_hosts` refuses wildcards
  over country registry labels (`*.co.uk`) and common hosting suffixes (`*.github.io`), from a
  built-in list. A suffix outside that list is the owner's to judge.
- **Salary is sparse and partly unstructured.** Greenhouse states no period, and differing
  per-location ranges are not merged. Ashby's summary can span several tiers. Most postings
  publish nothing, so salary trends describe a minority.
- **The score is simple.** Fixed weights and level values, no notion of years, no partial credit
  between related skills. `unknown` skills lower `coverage`, not the score, so a high score with
  low coverage means little. Skill keys are proposed by the model: two runs may name one skill
  differently unless the profile's keys are reused.
- **Trends need data.** Views count what was stored. Until boards are followed with `refresh` for
  months, they are counts of a small sample. Closing dates are only as precise as the refresh
  interval, and only ATS boards can be seen closing.
- **Profile privacy has a floor.** A group never sees the level or evidence of a private note,
  but it does see the skill name, whether it is have, partial, gap or unknown, whether the note
  is confirmed, and the score: that is the owner's decision, and it is a coarse reading of the
  level. A note marked `shareable` shows its level and evidence text to the group. The
  owner view depends on the skill passing `--owner-chat` only in the owner's chat; the tool
  cannot see where its output goes.
- **JobSpy is unverified live.** Its mapping was checked against the library's code and a fake,
  not against Indeed or Glassdoor, and those sites change without notice. It makes its own
  requests, outside this tool's allowlist and cache; only the pause between searches applies, so
  "about one request per second" does not describe it.
- **No concurrency beyond SQLite.** Runs serialize on the database lock. Fine for one bot.
- **Prompt injection is contained, not solved.** The nonce fence and the instructions in the
  skill reduce the risk; the real limit is that the flow has no outbound channel except the group.

## Phases

1. **Fetch and store**: done. Fetcher, three ATS sources, JSON-LD, schema, dedup, cache.
2. **Skill and extraction**: done. CLI, grounded write-back, the skill draft, the reply format.
   The MCP server of the proposal was dropped with the shape decision.
3. **Profile and matching**: done. Profile sync from the `career` scope, deterministic score,
   target-role tagging.
4. **Trends and extras**: basic trend views and `career-intel trends` are done. Still open:
   a monthly summary command, more ATS sources, a dashboard, a DuckDB export.

## Decisions for the owner

> Answered on 2026-12-12: 1c (with the code versioned here), 2a, 3a, 4a, 5a, 6a and 7a with a
> new `career` scope. See [Owner decisions](#owner-decisions-2026-12-12).

1. **Architecture shape** — (a) module inside zap-bridge; (b) **separate `career-intel`
   service + read-only MCP server (recommended)**; (c) skill-only with scripts.
2. **Storage engine** — (a) **SQLite, one `career.db`, SQL views for trends (recommended)**;
   (b) DuckDB from day one; (c) SQLite now + DuckDB export later if analytics outgrow it.
3. **Extraction method** — (a) **agent-side LLM with per-field grounding quotes, verified
   server-side (recommended)**; (b) LLM calls inside the service (breaks provider
   independence); (c) deterministic-only (structured API fields, no requirement extraction).
4. **Matching approach** — (a) **hybrid: deterministic per-skill scoring, LLM only proposes
   grounded skill mappings and writes the narrative (recommended)**; (b) pure LLM judgment per
   job (unexplainable, drifts); (c) pure keyword overlap (explainable but dumb).
5. **Where results appear** — (a) **WhatsApp reply first; Orca chat for deep dives;
   dashboard only as phase 4 (recommended)**; (b) WhatsApp only; (c) dashboard-first.
6. **LinkedIn-blocked fallback** — (a) **ask sender for company+title or screenshot, then
   ATS probe + JSON-LD (recommended)**; (b) third-party scraping APIs (paid, ToS-laundering —
   against the requirements); (c) headless-browser scraping (against ToS, already blocked).
7. **Profile source** — (a) **machine-readable career profile exported from v1cferr/context
   (new notes/frontmatter in the `fai`/`projects` scopes), synced into the DB
   (recommended)**; (b) hand-written `skills.yaml` inside career-intel (simpler, but a second
   source of truth).

## Open questions for the owner

> Answered on 2026-12-12: groups only, as today; a new `career` scope; confirmation in chat is
> acceptable; JobSpy for Indeed and Glassdoor only, optional; paste is enough for Gupy; pt-BR
> with technical terms in English.

1. Where does the career flow run — in a group (visible to members, quota applies) or in a
   direct chat with the bot? zap-bridge currently serves only groups.
2. Should the canonical career profile live in v1cferr/context (decision 7a implies yes) and,
   if so, in which scope — `fai`, `projects`, or a new `career` scope?
3. Is a confirmation round-trip in chat acceptable when the company→ATS probe is ambiguous?
4. Are non-LinkedIn scraping sources (Indeed, Glassdoor via JobSpy) wanted at all, or is the
   module ATS-API + JSON-LD + paste only? (Recommendation: the latter.)
5. Brazil focus: Gupy has no public posting API — is sender-paste good enough for Gupy
   postings, or is that worth separate research?
6. Replies in pt-BR (like quota/refusal texts today) with technical terms in English?

## Sources

- JobSpy: <https://github.com/speedyapply/JobSpy>; nixpkgs packaging:
  <https://github.com/NixOS/nixpkgs/blob/master/pkgs/development/python-modules/python-jobspy/default.nix>;
  Scrapfly roundup: <https://scrapfly.io/blog/posts/best-open-source-job-scrapers>
- MCP servers evaluated: <https://github.com/ynsz-66/mcp-linkedin>,
  <https://github.com/EAlonzoCode/linkedin-jobs-mcp>,
  <https://github.com/stickerdaniel/linkedin-mcp-server>
- LinkedIn User Agreement: <https://www.linkedin.com/legal/user-agreement>; hiQ v. LinkedIn:
  <https://newmedialaw.proskauer.com/2022/11/11/court-finds-hiq-breached-linkedins-terms-prohibiting-scraping-but-in-mixed-ruling-declines-to-grant-summary-judgment-to-either-party-as-to-certain-key-issues/>,
  <https://news.linkedin.com/2022/november/court-order-affirms-linkedin-s-legal-positions-against-hiq-in-da>
- ATS APIs: Greenhouse <https://developers.greenhouse.io/job-board.html>; Lever
  <https://github.com/lever/postings-api>; Ashby
  <https://developers.ashbyhq.com/docs/public-job-posting-api>; SmartRecruiters
  <https://developers.smartrecruiters.com/docs/posting-api>; Recruitee
  <https://docs.recruitee.com/reference/offers>; Remotive <https://remotive.com/api/remote-jobs>
- JobPosting structured data: <https://schema.org/JobPosting>,
  <https://developers.google.com/search/docs/appearance/structured-data/job-posting>
- Prompt injection: <https://genai.owasp.org/llm2026/llm012026-prompt-injection/>,
  <https://cheatsheetseries.owasp.org/cheatsheets/LLM_Prompt_Injection_Prevention_Cheat_Sheet.html>,
  <https://www.microsoft.com/msrc/blog/2025/07/how-microsoft-defends-against-indirect-prompt-injection-attacks>,
  <https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/>
- MCP annotations and security: <https://blog.modelcontextprotocol.io/posts/2026-03-16-tool-annotations/>,
  <https://cheatsheetseries.owasp.org/cheatsheets/MCP_Security_Cheat_Sheet.html>
- Grounded extraction: <https://pypi.org/project/llmground/>, LMDX
  <https://arxiv.org/abs/2309.10952>, SAFEPASSAGE <https://arxiv.org/abs/2510.00276>
- Storage: <https://sqlite.org/whentouse.html>
- Inspirations: <https://github.com/srbhr/Resume-Matcher>,
  <https://github.com/feder-cr/Jobs_Applier_AI_Agent>, <https://github.com/Gsync/jobsync>,
  <https://github.com/PaulMcInnis/JobFunnel>

[jobspy]: https://github.com/speedyapply/JobSpy
[jobspy-nix]: https://github.com/NixOS/nixpkgs/blob/master/pkgs/development/python-modules/python-jobspy/default.nix
[scrapfly]: https://scrapfly.io/blog/posts/best-open-source-job-scrapers
[ynsz]: https://github.com/ynsz-66/mcp-linkedin
[ea]: https://github.com/EAlonzoCode/linkedin-jobs-mcp
[sd]: https://github.com/stickerdaniel/linkedin-mcp-server
[li-ua]: https://www.linkedin.com/legal/user-agreement
[li-hiq]: https://news.linkedin.com/2022/november/court-order-affirms-linkedin-s-legal-positions-against-hiq-in-da
[hiq]: https://newmedialaw.proskauer.com/2022/11/11/court-finds-hiq-breached-linkedins-terms-prohibiting-scraping-but-in-mixed-ruling-declines-to-grant-summary-judgment-to-either-party-as-to-certain-key-issues/
[gh-api]: https://developers.greenhouse.io/job-board.html
[lever]: https://github.com/lever/postings-api
[ashby]: https://developers.ashbyhq.com/docs/public-job-posting-api
[sr]: https://developers.smartrecruiters.com/docs/posting-api
[rec]: https://docs.recruitee.com/reference/offers
[remotive]: https://remotive.com/api/remote-jobs
[jsonld]: https://schema.org/JobPosting
[g-jobs]: https://developers.google.com/search/docs/appearance/structured-data/job-posting
[rm]: https://github.com/srbhr/Resume-Matcher
[aihawk]: https://github.com/feder-cr/Jobs_Applier_AI_Agent
[jobsync]: https://github.com/Gsync/jobsync
[jobfunnel]: https://github.com/PaulMcInnis/JobFunnel
[llmground]: https://pypi.org/project/llmground/
[lmdx]: https://arxiv.org/abs/2309.10952
[safepassage]: https://arxiv.org/abs/2510.00276
[owasp-llm01]: https://genai.owasp.org/llm2026/llm012026-prompt-injection/
[owasp-cs]: https://cheatsheetseries.owasp.org/cheatsheets/LLM_Prompt_Injection_Prevention_Cheat_Sheet.html
[owasp-mcp]: https://cheatsheetseries.owasp.org/cheatsheets/MCP_Security_Cheat_Sheet.html
[msrc]: https://www.microsoft.com/msrc/blog/2025/07/how-microsoft-defends-against-indirect-prompt-injection-attacks
[mcp-ann]: https://blog.modelcontextprotocol.io/posts/2026-03-16-tool-annotations/
[trifecta]: https://simonwillison.net/2025/Jun/16/the-lethal-trifecta/
[sqlite-when]: https://sqlite.org/whentouse.html
