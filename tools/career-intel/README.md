# career-intel

A small command-line tool the zap-bridge bot's `career-intel` skill calls to analyse job
postings. It is not a service: no daemon, no listener, no MCP server. Design and decisions are in
[`docs/career-intelligence/architecture.md`](../../docs/career-intelligence/architecture.md).

What it does:

- resolves a job link into a stored posting from the public Greenhouse, Lever and Ashby APIs, or
  from the `schema.org/JobPosting` JSON-LD of an allowlisted careers page;
- reduces a LinkedIn link to its job id and never fetches it;
- stores postings pasted or read from a screenshot;
- verifies an extraction (requirements, seniority, salary) quote by quote against the stored text;
- scores a posting against the career profile kept in `v1cferr/context`, with evidence on both
  sides;
- keeps history in one SQLite file and prints basic trends.

It never invents a value: what a source does not publish, or what cannot be quoted, is `NULL` and
reported as not published. It never applies to anything.

## Safe to allowlist by command prefix

Allowing `career-intel` as a command prefix gives the agent exactly this and nothing more:

- **Read-only towards the outside.** Only `GET`, only HTTPS, only to `boards-api.greenhouse.io`,
  `api.lever.co`, `api.eu.lever.co`, `api.ashbyhq.com` and the careers hosts the owner listed in
  the config. Every redirect hop is checked against the same list.
- **LinkedIn is refused** (`linkedin.com`, `lnkd.in`, `licdn.com`) before the allowlist is
  consulted, so no configuration turns it on.
- **No flag widens the policy.** The config path comes from the environment
  (`CAREER_INTEL_CONFIG`, else `~/.config/career-intel/config.toml`), never from an argument.
  Hosts, JobSpy and the profile path are config-only.
- **No file arguments.** Pasted text and extraction JSON arrive on stdin. The tool reads its
  config and the profile notes, and writes only `~/.local/state/career-intel/career.db` (directory
  `0700`, file `0600`).
- **About one request per second per host**, enforced through the database so concurrent runs
  share one budget, with a cache (6 hours, ETag revalidation, 404s remembered for a day).
- **Untrusted text is fenced.** Output starts with a JSON object holding only values the tool
  computed. Text that came from outside follows in a block fenced by a random per-run nonce.

## Commands

| Command         | Purpose                                                                  |
| --------------- | ------------------------------------------------------------------------ |
| `resolve`       | Resolve a job URL: ATS posting, careers page, or LinkedIn link to its id |
| `probe`         | Look for a company on the public ATS boards, rank postings by title      |
| `board`         | List a public ATS board; `--store` keeps the matching postings           |
| `refresh`       | Refresh the boards listed in the config, mark vanished postings closed   |
| `ingest-text`   | Store a posting pasted or read from a screenshot (text on stdin)         |
| `show`          | Print a stored posting                                                   |
| `extract`       | Verify and store a grounded extraction (JSON on stdin)                   |
| `sync-profile`  | Sync the career profile from the context repository                      |
| `profile`       | Print the synced profile                                                 |
| `match`         | Score a posting against the profile, with evidence                       |
| `list`          | List stored postings, target roles first, newest first                   |
| `trends`        | Trend views: skill demand, roles, work mode, salaries, posting lifetime  |
| `status`        | Database counts, fetch policy and recent events                          |
| `jobspy-search` | Optional Indeed/Glassdoor search, off unless enabled in the config       |

Exit codes: `0` success, `2` bad input, `3` refused by policy, `4` not found, `5` upstream failure.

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
| `level`    | `none`, `learning`, `working`, `strong` or `expert`               |
| `aliases`  | list of other names, may be empty                                 |
| `evidence` | short text backing the level                                      |
| `status`   | `draft` (used, flagged as unconfirmed), `active`, `archived` (no) |

A skill missing from the profile is **unknown**, not level `none`: `match` leaves it out of the
score and reports it through `coverage`.

## Scoring

`score = 100 × Σ weight × level / Σ weight`, over the skills the profile knows. Weights:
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
