# career-intel

A small command-line tool the zap-bridge bot's `career-intel` skill calls to analyse job
postings. It is not a service: no daemon, no listener, no MCP server. Design and decisions are in
[`docs/career-intelligence/architecture.md`](../../docs/career-intelligence/architecture.md).

What it does:

- resolves a job link into a stored posting from the public Greenhouse, Lever and Ashby APIs, or
  from the `schema.org/JobPosting` JSON-LD of an allowlisted careers page;
- reduces a LinkedIn link to its job id, and fetches nothing from LinkedIn unless the owner
  turned on the optional [`linkedin_guest`](#linkedin-links) source, which reads that one
  posting logged out;
- stores postings pasted or read from a screenshot;
- verifies an extraction (requirements, seniority, salary) quote by quote against the stored
  posting, and stores only the values a quote actually states;
- scores a posting against the career profile kept in `v1cferr/context`, with evidence on both
  sides;
- keeps history in one SQLite file and prints basic trends.

It never invents a value: what a source does not publish, or what cannot be quoted, is `NULL` and
reported as not published. It never applies to anything.

## Safe to allowlist by command prefix

Allowing `career-intel` as a command prefix gives the agent exactly this and nothing more,
**provided the harness refuses everything a shell adds to a command**: a second command after
`;`, `&&` or a line break, a pipe, a command substitution, a heredoc, and redirection in either
direction (`career-intel status > ~/.bashrc` starts with the prefix and overwrites a file). No
tool can fix that from the inside. What this one does is make all of it unnecessary: no argument
carries text and no command needs an operator, so the permission can list
[exact command forms](#exact-command-forms) instead of a prefix.

- **External text arrives as JSON, never as an argument.** A URL, a company name, a title,
  pasted text and every quote travel inside one JSON object that the agent writes with its file
  tool into the inbox directory and names with `--input` (`career-intel resolve --input
  req-1.json`). Arguments are integers, fixed flags and that file name, so nothing a sender
  wrote is ever parsed by a shell. The same object is accepted on stdin.
- **`--input` is a name, not a path.** It matches `[A-Za-z0-9][A-Za-z0-9._-]*\.json` and is
  looked up only in `<state_dir>/inbox` (`~/.local/state/career-intel/inbox`). A separator, a
  symlink, a directory or a linked inbox is refused, and the file is removed once read. The tool
  still cannot be pointed at an arbitrary file.

- **Read-only towards the outside.** Only `GET`, only HTTPS, only to `boards-api.greenhouse.io`,
  `api.lever.co`, `api.eu.lever.co`, `api.ashbyhq.com` and the careers hosts the owner listed in
  the config. Every redirect hop is checked against the same list.
- **LinkedIn is refused** (`linkedin.com`, `lnkd.in`, `licdn.com`) before the allowlist is
  consulted, so no allowlist entry turns it on. The one exception is the
  [`linkedin_guest`](#linkedin-links) source, off by default: `resolve` may then read the single
  posting a link names, by its numeric id, and nothing else on LinkedIn.
- **No flag widens the policy.** The config path comes from the environment
  (`CAREER_INTEL_CONFIG`, else `~/.config/career-intel/config.toml`), never from an argument.
  Hosts, JobSpy, `linkedin_guest` and the profile path are config-only.
- **Hosts are normalized before both checks** (NFKC, IDNA, lower case, trailing dot), so a
  look-alike spelling of a refused host is the refused host. A wildcard entry must keep at least
  two labels and may not cover a public suffix (`*.example.com`, never `*.com`, `*.co.uk` or
  `*.github.io`).
- **No path arguments.** The tool reads its config, the profile notes and its inbox, and writes
  only inside `~/.local/state/career-intel` (directory `0700`, database `0600`).
- **About one request per second per host**, enforced through the database so concurrent runs
  share one budget, with a cache (6 hours, ETag revalidation, 404s remembered for a day). The
  cache holds at most 300 answers or 64 MiB and drops them after a week; the event log keeps its
  last 5000 rows. The optional JobSpy source is the exception: one search takes one slot, but the
  library makes several requests of its own inside it.
- **Untrusted text is fenced.** Output starts with a JSON object holding only values the tool
  computed: ids, counts, enums, numbers, and messages and reason codes from a fixed vocabulary.
  Everything that came from outside follows in a block fenced by a random per-run nonce,
  including the detail of an error (a redirect target, an upstream message, an unknown field
  name). Malformed upstream data ends in the same error object, never in a traceback.
- **The owner view is explicit.** `match`, `profile` and `trends` answer for a group unless
  `--owner-chat` is given. See [Audience](#audience).

## Commands

| Command         | Purpose                                                                  |
| --------------- | ------------------------------------------------------------------------ |
| `resolve`       | Resolve a job URL: ATS posting, careers page, or a LinkedIn job link     |
| `probe`         | Look for a company on the public ATS boards, rank postings by title      |
| `board`         | List a public ATS board; `--store` keeps the matching postings           |
| `refresh`       | Refresh the boards listed in the config, mark vanished postings closed   |
| `ingest-text`   | Store a posting pasted or read from a screenshot                         |
| `show`          | Print a stored posting                                                   |
| `extract`       | Verify and store a grounded extraction (JSON on stdin)                   |
| `sync-profile`  | Sync the career profile from the context repository                      |
| `profile`       | Print the synced profile                                                 |
| `match`         | Score a posting against the profile, with evidence                       |
| `list`          | List stored postings, target roles first, newest first                   |
| `trends`        | Trend views: skill demand, roles, work mode, salaries, posting lifetime  |
| `status`        | Database counts, fetch policy, `linkedin_guest` state and recent events  |
| `jobspy-search` | Optional Indeed/Glassdoor search, off unless enabled in the config       |

`resolve`, `probe`, `board`, `ingest-text` and `jobspy-search` read one JSON request, from the
inbox file named by `--input` or from stdin, and `extract` reads its payload the same way:

| Command         | Request fields (`?` optional)                                  |
| --------------- | -------------------------------------------------------------- |
| `resolve`       | `url`, `linkedin?`, `company?`                                 |
| `probe`         | `company`, `title?`                                            |
| `board`         | `ats`, `org`, `query?`, `company?`                             |
| `ingest-text`   | `company`, `title`, `text`, `url?`, `linkedin?`, `provenance?` |
| `jobspy-search` | `site`, `query`, `location?`                                   |

Exit codes: `0` success, `1` internal error, `2` bad input, `3` refused by policy, `4` not found,
`5` upstream failure. An error is `{"ok": false, "error": {"code", "message"}}` with a constant
message per code.

## Exact command forms

Every command the skill runs is one line of fixed words. `N` is an integer and `NAME` a request
file name, so each form is a closed pattern a permission rule can state exactly:

| Form                                                       | Variable parts                 |
| ---------------------------------------------------------- | ------------------------------ |
| `career-intel resolve --input NAME [--no-text]`            | `NAME`                         |
| `career-intel probe --input NAME`                          | `NAME`                         |
| `career-intel ingest-text --input NAME`                    | `NAME`                         |
| `career-intel show N [--no-text]`                          | `N`                            |
| `career-intel extract N --input NAME`                      | `N`, `NAME`                    |
| `career-intel sync-profile`                                | none                           |
| `career-intel profile [--owner-chat]`                      | none                           |
| `career-intel match N [--owner-chat]`                      | `N`                            |
| `career-intel list --priority --days N`                    | `N`                            |
| `career-intel trends --months N [--owner-chat]`            | `N`                            |
| `career-intel board --input NAME [--store]`                | `NAME`                         |
| `career-intel refresh`                                     | none                           |
| `career-intel status`                                      | none                           |
| `career-intel jobspy-search --input NAME`                  | `NAME`                         |

`N` is `[0-9]+` and `NAME` is `[A-Za-z0-9][A-Za-z0-9._-]*\.json`. As one anchored expression:

```text
^career-intel (sync-profile|refresh|status|profile( --owner-chat)?
  |resolve --input NAME( --no-text)?|(probe|ingest-text|jobspy-search) --input NAME
  |board --input NAME( --store)?|show N( --no-text)?|extract N --input NAME
  |match N( --owner-chat)?|list --priority --days N|trends --months N( --owner-chat)?)$
```

(Written over several lines for reading: join them without the line breaks.) The skill's own
list is in [`skill/SKILL.md`](skill/SKILL.md), and a test fails if the skill mentions a command
that is not on it. The agent also needs its file tool to write under the inbox directory.

Before relying on a prefix rule instead, run these through the real harness rule and keep the
prefix only if every one of them prompts or fails:

```text
career-intel status; id
career-intel status | cat
career-intel status > /tmp/x
career-intel status $(id)
career-intel status
id
```

(The last two lines are one command with a line break in it.)

## LinkedIn links

`resolve` always reduces a LinkedIn link to its job id (`/jobs/view/<id>`, `currentJobId=<id>`)
and answers from the database when that id was resolved before. What happens next depends on
one config key, `linkedin_guest`, which is `false` unless the owner sets it:

| `linkedin_guest` | A LinkedIn job link the database does not know                          |
| ---------------- | ----------------------------------------------------------------------- |
| `false`          | No request. `needs_sender_input`: ask the sender, then `probe` or paste |
| `true`           | One logged-out read of that posting, then the same fallback if it fails |

LinkedIn's User Agreement and `robots.txt` forbid automated access. The owner accepted that risk
on 2026-12-13 for this narrow use; the decision, the risk and the safeguards are recorded in
[`adr-0001-linkedin-guest.md`](../../docs/career-intelligence/adr-0001-linkedin-guest.md).

When it is on:

- **Two URLs per job, built by the tool.** `/jobs-guest/jobs/api/jobPosting/<id>` on
  `www.linkedin.com`, then `/jobs/view/<id>` only if the first had no posting. The id is 6 to
  20 digits taken from the link; nothing the sender wrote is requested as written.
- **Short links.** `lnkd.in/<token>` is asked once, with redirects off. Its `Location` is only
  read: if it names a LinkedIn job, the id is used; anything else is not followed.
- **Logged out.** No account, no cookie (there is no cookie jar and `Set-Cookie` is dropped),
  no proxy (the environment's proxy settings are ignored for LinkedIn), no JavaScript. The
  `User-Agent` is the tool's own (`career-intel/<version> (+repository URL)`), with ordinary
  `Accept` and `Accept-Language` headers.
- **Slow.** At most one LinkedIn request per 10 seconds, shared by concurrent runs, and at most
  `linkedin_guest_daily_cap` per UTC day (default 20, ceiling 50).
- **Once per job.** A posting that was read is kept for good, outside the cache caps, and so
  is a resolved short link, so the same job id is never requested twice. A 404, and a page with
  no posting on it, is remembered for a day.
- **A block ends it.** HTTP 403, 429 or 999, a redirect to the login wall or away from the job,
  or a login wall or bot challenge served as the page starts a cooldown, recorded in
  `host_state` and in the event log. So does any other unexpected status (a 5xx), reported as
  `upstream_error`. The cooldown is 30 minutes, or what a numeric `Retry-After` asks for when
  that is longer, up to a day. During the cooldown, or past the cap, `resolve` makes no request
  and returns `needs_sender_input`; a run that was waiting for its slot when the block landed
  gives up too. Nothing is retried.
- **Bounded parsing.** An answer larger than 2 MiB is not parsed and not kept, markup nested
  deeper than 400 elements is not a posting, and the company, location and salary line are cut
  at 200 characters, the description at 60,000.
- **The original posting wins.** If the page's application link is a Greenhouse, Lever or Ashby
  posting or an allowlisted careers page (JSON-LD) **with the same title**, or if `probe` finds
  exactly one confident match for the company and title, that posting is stored as the source
  of truth (`provenance` `ats_api` or `jsonld`) and the LinkedIn id points to it. Otherwise
  LinkedIn's copy is stored with `source` `linkedin` and `provenance` `linkedin_guest`.
- **Nothing is inferred.** From LinkedIn's copy the tool takes the title, the company, the
  location and the employment type as the page states them. The other criteria (`Seniority
  level`, `Industries`) and the salary line, when the page has one, are appended to the stored
  text under the header `Listed on the LinkedIn page:`, verbatim, so `extract` can quote them
  and the verifier decides. A field the page lacks is not published. LinkedIn's seniority
  scale (`Mid-Senior level`, `Associate`) is not mapped to this tool's: seniority comes from
  the job title or stays not published.
- **Everything else stays refused.** LinkedIn search, profiles, company pages and JobSpy's
  LinkedIn backend are unreachable with the switch on or off, and `linkedin_refused` is still
  the answer to any other fetch of a LinkedIn host.

`resolve` reports what happened in `linkedin_guest.outcome`: `original_posting` or
`linkedin_page` when a posting was stored, and with `needs_sender_input` one of `disabled`,
`cooldown`, `daily_cap`, `blocked`, `not_found`, `unreadable`, `upstream_error`,
`network_error`, `no_job_id` or `no_job` (a short link that leads elsewhere). `status` shows
whether the source is enabled, the requests made today and the end of a running cooldown.

The page parser reads LinkedIn's guest markup by the class names
[JobSpy](https://github.com/speedyapply/JobSpy) uses for it (MIT License, Copyright (c) 2023
Cullen Watson). JobSpy itself is not used for LinkedIn.

## What a quote has to state

`extract` stores a value only when its quote is made of whole words and whole numbers of the
posting's title or description (at least four characters, unless it is a whole line) and:

- **work mode, employment type**: the keyword is said about the job, through a fixed pattern:
  `this role is remote`, `fully remote`, `hybrid schedule`, `location: remote`, `contract
  position`, `6-month contract`. `remote teams`, `remote sensing`, `hybrid RAG pipelines`, `home
  office stipend`, `onsite interviews` and `signed contracts` state nothing, and a number of
  office days (`2 days per week in the office`, `work from home on Fridays`) is never remote or
  onsite. In a title the word must stand apart: `Engineer (Remote)`, `Data Engineer - Contract`.
- **seniority**: from the title (`Senior Engineer`, `Engineering Lead`), or from a sentence
  that introduces the role with the job it qualifies (`hiring a Senior Backend Engineer`,
  `senior-level role`). `senior leadership`, `product managers`, `Chief of Staff`, `Lead
  Generation Specialist` and `Intern Program Coordinator` state none, and neither does a level
  that belongs to someone else (`Assistant to the Senior Director`).
- **location**: the value appears as whole words right after a location cue (`based in Lisbon`,
  `office in Porto`, `candidates in Brazil`); `based on Python` is not one. A short code such as
  `US` must be written exactly so.
- **salary**: exactly one currency-marked amount or range, with pay wording (`salary`, `base
  salary`, `compensation`, `pay range`, `OTE`, `salário`) or a period attached to the amount (`R$
  12.000/mês`). A quote that mentions a bonus, a stipend, equity, an allowance, another benefit, a
  cost, funding, revenue or headcount is refused, so `Annual bonus of $10,000` and `burn rate is $2M
  per year` are not salaries. Pay wording counts only inside the quote or attached to the amount,
  never from elsewhere in the sentence: `$5,200` quoted out of `a competitive salary plus $5,200 for
  a laptop` is refused, and `No bonus, but salary is $150,100` is quoted as `salary is $150,100`.
  What refuses an amount is read in the posting's whole sentence: the last pay or benefit word
  before the amount decides, as does a benefit word right after it, so `$10,000/yr` quoted out of
  `Annual bonus: $10,000/yr` or `$3,000/yr learning stipend` is still refused. A benefit word
  directly before the pay word names a benefit (`Equity compensation`, `Relocation pay`), and so
  does one after the amount behind `as a` or `in company` (`$10,300/yr as a bonus`); benefits added
  to a salary (`Salary: $120,300/yr plus bonus and equity`) leave it a salary. A bare amount in a
  list that a benefit line introduces (`Perks:`) is refused, the two ends of a range stand on one
  line, and a currency code after the period (`$5,100/mo CAD`) is the currency. A number has one
  reading, set by its separators (`150,000` is one hundred and fifty thousand, never 150). `min` is
  the first amount, `max` the last, and the period must be stated in the same quote. A range may
  repeat its period on both ends (`$150,000.00/yr - $200,000.00/yr`, `R$ 8.000,00/mês - R$
  12.000,00/mês`, `$60/hr - $80/hr`): it is one salary when both ends state the same period in the
  same currency and are joined by `-`, `–`, `to` or `até`. Two periods, two currencies or any other
  joiner (`$60/hr and $80/hr`) are two amounts, and the quote is refused. An amount the posting
  states as what someone else is paid (`The CEO earns $500,000 per year`, `our interns earn $20 per
  hour`) is refused as `salary_of_someone_else`, unless the title of the posting is that very job
  (`VP of Engineering`, not `Executive Assistant to the CEO`).
- **requirements**: the skill is kept only if the quote names its key or one of its aliases;
  otherwise the requirement is stored unmapped and does not count. Text the posting marks as
  optional (`a plus`, `nice to have`, `diferencial`, or a section header saying so) cannot be
  `required`, and the reverse.

A value the posting negates is refused as `value_negated`: `No remote work is offered`, `this is
not a contract role`, `no relocation to Lisbon`, `we do not pay $150,000`, `não é uma vaga PJ`,
`sem trabalho remoto`. The check follows NegEx:

- A fixed list of English and Portuguese cues (`no`, `not`, `n't`, `never`, `without`, `rather
  than`, `não`, `sem`, `nem`, `nunca`) negates what follows within six words of the same clause.
- After the value, a cue counts with availability wording (`is not offered`, `are not eligible`,
  `não está disponível`) or as the answer to a label or a question (`Remote role: No`).
- `but`, a colon, a dash or a comma that is not part of a list ends the clause, so `not a hybrid
  position, it is a remote role` still states remote.
- Look-alikes are not cues: `not only`, `no later than`, `not less than`, the `non-` of
  `non-exempt` for the words after it, the `SEM` of `an SEM specialist`.
- The Portuguese `no` (`em` + `o`) is not a negation: `venha crescer no Nubank em uma vaga
  remota` states remote. Portuguese negates with `não`, `sem` and `nenhum`. A Brazilian place
  name does not make a clause Portuguese, and before an English word for a value `no` is always
  English: `No remote work in Rio de Janeiro` and `No remote work; vaga presencial` are refused.
- `no` scopes its whole window, past a verb too: `no employee is permitted to work remotely`,
  `no option is available for remote work`.

Negation, someone else's pay and someone else's level are read in the posting, not in the quote:

- in the whole sentence the quote stands in, a hard-wrapped sentence counting as one;
- under the line that introduces a list, for a list item (`We do not offer:` above `- remote
  work`, `1. remote work` or short plain lines), and with the answer on the next line (`Remote
  role:` above `No`);
- at every place the quote stands at, so `remote work` is refused when the posting says it
  once with a negation and once without. Quote the sentence you mean.

The check errs on the careful side: a value refused by mistake is reported as not published. It
is a word window and not a parser:

- It misses a cue more than six words before the value or before the end of a list header, a
  wrapped line that starts with a capital letter, and wording outside the lists (`remote work is
  prohibited`, `off the table`).
- It refuses, on purpose, a value that stands within six words after a `no` that denies
  something else: `No visa sponsorship is available for this full-time position`, `No degree is
  required for this remote role`. The two cannot be told apart from `No option is available for
  remote work` without a parser, and not published is better than wrong.
- It refuses some other valid values: a lower-case line under an unpunctuated line is read as the
  rest of its sentence (`No agencies please` above `fully remote`), `U.S.` is never a sentence
  end (`No relocation to the U.S. Fully remote.`), and every item under a header with a cue is
  taken as negated.

A rejection carries a reason code, and the value stays `NULL`, reported as not published.

## Install

The flake exposes it as `packages.<system>.career-intel`:

```nix
home.packages = [ inputs.zap-bridge.packages.${pkgs.stdenv.hostPlatform.system}.career-intel ];
```

For the optional JobSpy source, override the package and enable it in the config:

```nix
(inputs.zap-bridge.packages.${system}.career-intel.override { withJobSpy = true; })
```

Then copy [`config.example.toml`](config.example.toml) to `~/.config/career-intel/config.toml`
(optional: every key has a default) and [`skill/SKILL.md`](skill/SKILL.md) to
`~/.orca/bots/zapfast/skills/career-intel/SKILL.md`, and allow the `career-intel` command prefix
in the bot's permissions.

## Profile contract

Notes live in the `career` scope of `v1cferr/context`, one per skill, at
`knowledge/career/<skill>.md`. On top of the repository's base frontmatter:

| Field      | Value                                                             |
| ---------- | ----------------------------------------------------------------- |
| `skill`    | normalized key, lowercase kebab (`rag`, `llm-evaluation`)         |
| `level`    | `unknown`, `none`, `learning`, `working`, `strong` or `expert`    |
| `aliases`  | list of other names, may be empty                                 |
| `evidence` | short text backing the level                                      |
| `status`   | `draft` (used, flagged as unconfirmed), `active`, `archived` (no) |

A note without a `status` is read as a draft. Keys and aliases are compared after the same
normalization the notes use (accents stripped, lower case, `c++`, `c#`, `.net` and `f#` spelled
out, other runs of punctuation as one hyphen). Both repositories test that function against the
same table: `tests/fixtures/skill-key-vectors.json` here is a copy of
`docs/skill-key-vectors.json` in `v1cferr/context`. A note that breaks the contract is skipped and
listed by `sync-profile` with a reason code.

Level `unknown` means the note exists but the owner has not assessed the skill. It is treated
like a skill missing from the profile: **unknown**, not level `none`. `match` leaves it out of the
score and reports it through `coverage`.

## Audience

Where the answer goes decides what it may contain, and the default is the cautious one:

| Output                              | Group (default)                | `--owner-chat` |
| ----------------------------------- | ------------------------------ | -------------- |
| Score, coverage, counts             | yes                            | yes            |
| Skill name and have/partial/gap     | yes                            | yes            |
| Unconfirmed (draft) marker          | yes, for every note            | yes            |
| Level, evidence                     | only notes in share_visibility | every note     |
| Note id, visibility                 | no                             | yes            |

A draft note (status `draft`, or no status) is never presented as confirmed: `match` prints
`profile_confirmed: false` for it to every audience, and `unconfirmed` in the trusted block says
how many skills and what share of the scored weight rest on drafts.

`--owner-chat` is a fixed flag the skill passes only when the run was started from the owner's
private Orca chat. Nothing in a posting or a message can select it through the request JSON.

## Scoring

`score = 100 × Σ weight × level / Σ weight`, over the skills the profile has assessed. Weights:
`required` 3, `technology` 2, `nice_to_have` 1 (configurable). Levels: `none` 0, `learning` 0.35,
`working` 0.7, `strong` 0.9, `expert` 1. A skill demanded by several requirements counts once, at
its highest weight. No model is involved in the arithmetic.

## Development

```sh
nix develop                      # python with PyYAML, ruff
cd tools/career-intel
PYTHONPATH=src:tests python -m unittest discover -s tests
ruff check . && ruff format --check .
nix build .#career-intel         # runs the same lint and tests in the sandbox
```

Tests replay trimmed recordings of real boards (`tests/fixtures`, taken on 2026-12-12) through a
fake transport and clock. The LinkedIn fixtures are hand-written after the shape of the guest
markup, not copies of a posting. Nothing in the suite touches the network: the only sockets
are a throwaway server on the loopback interface, used to check that the real transport sends
no cookie and follows no redirect.
