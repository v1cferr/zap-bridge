# career-intel

A small command-line tool the zap-bridge bot's `career-intel` skill calls to analyse job
postings. It is not a service: no daemon, no listener, no MCP server. Design and decisions are in
[`docs/career-intelligence/architecture.md`](../../docs/career-intelligence/architecture.md).

What it does:

- resolves a job link into a stored posting from the public Greenhouse, Lever and Ashby APIs, or
  from the `schema.org/JobPosting` JSON-LD of an allowlisted careers page;
- reduces a LinkedIn link to its job id and never fetches it;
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
**provided the harness refuses compound input**. A prefix rule that also approves
`career-intel ...; other-command`, a pipe, a command substitution or a heredoc approves whatever
rides along, and no tool can fix that from the inside. What the tool does about it is make such
input unnecessary: no argument carries text.

- **External text arrives on stdin only, as JSON.** A URL, a company name, a title, pasted text
  and every quote travel inside one JSON object that the agent writes to a file with its file
  tool and redirects in (`career-intel resolve < request.json`). Arguments are integers and
  fixed flags, so nothing a sender wrote is ever parsed by a shell.

- **Read-only towards the outside.** Only `GET`, only HTTPS, only to `boards-api.greenhouse.io`,
  `api.lever.co`, `api.eu.lever.co`, `api.ashbyhq.com` and the careers hosts the owner listed in
  the config. Every redirect hop is checked against the same list.
- **LinkedIn is refused** (`linkedin.com`, `lnkd.in`, `licdn.com`) before the allowlist is
  consulted, so no configuration turns it on.
- **No flag widens the policy.** The config path comes from the environment
  (`CAREER_INTEL_CONFIG`, else `~/.config/career-intel/config.toml`), never from an argument.
  Hosts, JobSpy and the profile path are config-only.
- **Hosts are normalized before both checks** (NFKC, IDNA, lower case, trailing dot), so a
  look-alike spelling of a refused host is the refused host. A wildcard entry must keep at least
  two labels (`*.example.com`, never `*.com`).
- **No file arguments.** The tool reads its config and the profile notes, and writes only
  `~/.local/state/career-intel/career.db` (directory `0700`, file `0600`).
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
| `resolve`       | Resolve a job URL: ATS posting, careers page, or LinkedIn link to its id |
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
| `status`        | Database counts, fetch policy and recent events                          |
| `jobspy-search` | Optional Indeed/Glassdoor search, off unless enabled in the config       |

`resolve`, `probe`, `board`, `ingest-text` and `jobspy-search` read one JSON request from stdin,
and `extract` reads its payload there:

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

## What a quote has to state

`extract` stores a value only when its quote is made of whole words and whole numbers of the
posting's title or description (at least four characters, unless it is a whole line) and:

- **work mode, seniority, employment type**: the keyword is a whole word in a context that means
  it. `remote sensing`, `hybrid search`, `internal tools`, `signed contracts`, `product managers`
  and `senior leadership` state nothing. Seniority is accepted from the title, or from a sentence
  that introduces the role (`as a Senior ...`, `senior-level role`).
- **location**: the value appears as whole words in a quote with a location cue (`based in`,
  `office`, `candidates in`). A short code such as `US` must be written exactly so.
- **salary**: exactly one currency-marked amount or range, with a word that makes it pay
  (`salary`, `compensation`, `per year`, `por mês`). Funding, revenue, headcount and years of
  experience are refused. A number has one reading, set by its separators (`150,000` is one
  hundred and fifty thousand, never 150). `min` is the first amount, `max` the last, and the
  period must be stated in the same quote.
- **requirements**: the skill is kept only if the quote names its key or one of its aliases;
  otherwise the requirement is stored unmapped and does not count. Text the posting marks as
  optional (`a plus`, `nice to have`, `diferencial`, or a section header saying so) cannot be
  `required`, and the reverse.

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
out, other runs of punctuation as one hyphen). A note that breaks the contract is skipped and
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
| Level, draft flag, evidence         | only notes in share_visibility | every note     |
| Note id, visibility                 | no                             | yes            |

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
fake transport and clock. Nothing in the suite touches the network.
