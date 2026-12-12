# Career Intelligence: architecture proposal

Status: **proposal, nothing implemented**. Research done 2026-12-12. The owner picks one of the
options in [Decisions for the owner](#decisions-for-the-owner) before any code is written.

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

**Option B.** The incident that motivates this work was a *policy* failure (unvetted fetch
refused, LinkedIn blocked) as much as a technical one. A small, read-only, explicitly-scoped
service is the only shape that fixes both: the classifier can allow `career-intel`'s named
tools because they are provably read-only and host-allowlisted, and the ToS posture is
enforced in one place (the fetcher refuses non-allowlisted hosts, so nobody — including a
prompt-injected agent — can turn it into a LinkedIn scraper). zap-bridge stays a WhatsApp
bridge. The cost (one more small Go repo deployed exactly like this one) is the kind of cost
the owner's stack already absorbs well.

## Data model sketch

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

## Nix packaging and deploy plan

Mirror zap-bridge exactly:

1. New repo `v1cferr/career-intel`: Go module, `flake.nix` with `buildGoModule`
   (`vendorHash` pinned), `nix/hm-module.nix` exposing `services.career-intel` (user service,
   `ExecStart`, loopback listen, state dir), `nix/options.nix` for config.
2. dotfiles: `modules/home/services/career-intel.nix` imports the flake input, enables the
   service; `flake.lock` pins it; Renovate bumps it. No secrets needed at all (keyless APIs) —
   simpler than zap-bridge.
3. The MCP server is the same binary (`career-intel mcp`, stdio), registered in the Orca bot's
   MCP config declaratively; the skill lands in `~/.orca/bots/zapfast/skills/career-intel/`.
4. If JobSpy is ever wanted for non-LinkedIn boards, nixpkgs already has
   [`python3Packages.python-jobspy`][jobspy-nix] — a separate, owner-approved decision.

## Test plan

- **Unit**: URL detection/classification (LinkedIn, each ATS, careers pages); normalizers
  (salary strings, work mode, seniority); quote verifier (exact match, offset mapping,
  rejection of near-misses and invented text); dedup (same job two sources, reposts); scoring
  (hand-built profiles × hand-built jobs with expected evidence).
- **Fixtures**: recorded JSON from each ATS API and real JSON-LD blocks as golden files;
  parsers tested only against fixtures, never live (CI stays hermetic, like today).
- **Integration**: service against `httptest` servers replaying fixtures end-to-end
  (resolve → persist → extract write-back → match); MCP tools exercised over stdio.
- **Policy tests**: fetcher refuses non-allowlisted hosts (including `linkedin.com`), refuses
  redirects off-allowlist, honors rate limit; write endpoint rejects ungrounded fields.
- **CI**: same gate as zap-bridge (gofmt, vet, `go test -race -shuffle=on`, golangci-lint,
  govulncheck, `nix build`, `nix flake check`).

## Known limitations

- A LinkedIn job id alone is often **unresolvable** without the sender's help; the module is
  honest about it rather than magical. Postings on ATSs with no public API (Gupy — common in
  Brazil — iCIMS, Workday without a public feed) need path 2 (paste/screenshot).
- Salary is published for a minority of postings; trend analytics over salary will be sparse.
- Org-slug probing can mismatch companies with ambiguous names; a confirmation step ("found
  Acme on Greenhouse — this one?") is needed before persisting.
- Skill taxonomy normalization is opinionated and will need owner curation (a small YAML
  taxonomy in the repo, or notes in v1cferr/context).
- Trends need months of data before they say anything; early reports should show counts, not
  conclusions.
- Workable's public API status is unverified; RemoteOK requires attribution.

## Phased implementation plan

1. **Fetch + store (no LLM)**: repo scaffold, fetcher for Greenhouse/Lever/Ashby +
   JSON-LD, SQLite schema, dedup, cache, `career-intel fetch/show` CLI, fixtures + CI, Nix
   module, deployed as a user service. Exit: an ATS URL pasted in chat gets stored and echoed
   back normalized.
2. **MCP + skill + extraction**: stdio MCP server (read-only tools), write-back endpoint with
   quote verification, Orca permission allowlist, `career-intel` bot skill, WhatsApp reply
   format. Exit: the two LinkedIn links from 2026-12-12, re-sent, produce either a resolved
   posting (via sender-assisted path) or an honest unresolved answer — no classifier refusal.
3. **Profile + matching**: `career` scope/export in v1cferr/context, `profile_skills` sync,
   deterministic scoring + evidence, gap analysis in the reply, prioritization of AI/ML/LLM
   engineering roles (owner's target list as config).
4. **Trends + extras**: SQL views, monthly summary command (`/zap tendências`), optional
   SmartRecruiters/Recruitee/Remotive sources, optional dashboard (static HTML or Orca chat
   visual), optional DuckDB export for heavier analysis.

Each phase lands as reviewed commits in its own repo with the usual incremental-commit rule;
nothing in zap-bridge changes in any phase.

## Decisions for the owner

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
