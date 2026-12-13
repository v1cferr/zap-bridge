# ADR 0001: read a single LinkedIn job, logged out, behind an opt-in switch

| Field    | Value                                                                    |
| -------- | ------------------------------------------------------------------------ |
| Status   | Accepted                                                                 |
| Date     | 2026-12-13                                                               |
| Decider  | The repository owner                                                     |
| Replaces | The "LinkedIn: never fetched" row of the 2026-12-12 owner decisions      |
| Code     | `tools/career-intel`: `sources/linkedin_guest.py`, `fetch.LinkedInGuest` |

## Context

[`architecture.md`](architecture.md) decided on 2026-12-12 that `career-intel` never fetches
LinkedIn: a LinkedIn link is reduced to its job id and the sender is asked for the company and
title, a paste or a screenshot. That works, but most job links sent in the groups are LinkedIn
links, so most analyses start with a question back to the sender, and a link sent with no one
around to answer stays unresolved.

LinkedIn serves a job posting to visitors who are not logged in, at
`https://www.linkedin.com/jobs/view/<id>` and as an HTML fragment at
`https://www.linkedin.com/jobs-guest/jobs/api/jobPosting/<id>`. Reading those with a program is
technically simple and is what [JobSpy](https://github.com/speedyapply/JobSpy) and several
smaller tools do.

## Decision

On 2026-12-13 the owner chose to add a source, `linkedin_guest`, that reads **one job posting
per LinkedIn link, logged out**, and to keep it **off by default**. It is enabled only by
`linkedin_guest = true` in the owner's `config.toml`. No command-line flag, request field or
environment variable turns it on.

Everything else in the 2026-12-12 position stands: no LinkedIn account, credential or cookie; no
LinkedIn search or listing; no profile, company or feed page; no JobSpy LinkedIn backend; and
the sender-assisted path remains, both as the default and as the fallback.

## The risk the owner accepted

This is not a grey area, and the decision does not pretend it is:

- **LinkedIn's [User Agreement](https://www.linkedin.com/legal/user-agreement) forbids it.**
  Its "Dos and Don'ts" prohibit using software, scripts, robots or any other automated means to
  access or scrape the services, with no exception for public pages or for small volumes.
- **LinkedIn's [`robots.txt`](https://www.linkedin.com/robots.txt) forbids it.** It disallows
  all automated access to anyone without LinkedIn's express written permission, which this tool
  does not have. `linkedin_guest` does not honour `robots.txt`, because honouring it means not
  running.
- **LinkedIn enforces both.** It answers automated clients with HTTP 429 and 999, login walls
  and JavaScript challenges, can block the IP address the requests come from, and has pursued
  scrapers in court (*hiQ Labs v. LinkedIn* ended in 2022 with a judgment that hiQ had breached
  the User Agreement).

What can follow from that, and what the owner accepted on 2026-12-13:

| Risk                                        | Exposure here                                       |
| ------------------------------------------- | --------------------------------------------------- |
| The home IP address gets rate limited       | Likely at some point; the tool then stops by itself |
| The home IP address gets blocked for a time | Possible; it would also affect normal browsing      |
| A claim for breach of the User Agreement    | Remote at this volume, but not zero                 |
| The owner's LinkedIn account is affected    | Not linked by the tool: no login, no cookie         |
| The guest markup changes or disappears      | Expected; the fallback is the sender-assisted path  |

The owner's account is never used, but the requests leave from the owner's network, so LinkedIn
can associate them with that address. The risk is the owner's alone: the source is off in the
defaults, in the example config and for anyone else who installs the tool.

## Safeguards

They exist to keep the footprint small and to make the tool stop instead of insisting. They do
not make the access permitted.

| Safeguard                | How it is enforced                                                      |
| ------------------------ | ----------------------------------------------------------------------- |
| Off by default           | `linkedin_guest` must be the boolean `true` in the config file          |
| One posting per link     | Only `resolve` reaches the source, with the job id taken from a link    |
| Closed set of URLs       | Guest fragment and public page of that id, built from 6 to 20 digits    |
| No other LinkedIn page   | `policy.check_url` still refuses every LinkedIn host for every fetch    |
| Short links              | `lnkd.in/<token>`: one request, redirects off, `Location` only read     |
| Redirects                | Followed once, and only to the same job; anything else is a block       |
| Logged out               | No cookie jar, `Set-Cookie` dropped, no credential, no JavaScript       |
| No evasion               | No proxy, no rotation, no browser disguise: the tool names itself       |
| Honest headers           | `User-Agent: career-intel/<version> (+repo URL)`, ordinary `Accept`     |
| Rate limit               | One LinkedIn request per 10 seconds, shared across concurrent runs      |
| Daily cap                | `linkedin_guest_daily_cap` requests per UTC day, default 20, ceiling 50 |
| Once per job id          | A posting is cached for good; a miss or an unreadable page for a day    |
| Cooldown                 | 403, 429, 999, login wall, 5xx: 30 minutes, or Retry-After if longer    |
| No retry                 | A failure ends the lookup; the caller gets `needs_sender_input`         |
| Prefer the original      | Greenhouse, Lever, Ashby or JSON-LD is stored instead when found        |
| Nothing inferred         | Fields the page lacks are not published; values pass the quote verifier |
| Untrusted text is fenced | Page text is printed only inside the nonce-fenced block                 |
| Visible state            | `status` shows the switch, today's count and the cooldown; events log   |

Two details worth spelling out:

- **The cooldown and the cap live in the database** (`host_state` row `linkedin_guest`, plus
  `linkedin_guest_request` and `linkedin_guest_cooldown` events), so they hold across separate
  runs of the CLI and across concurrent ones. During a cooldown or past the cap, `resolve` does
  not touch the network for LinkedIn at all and answers as if the source were off.
- **A block is read broadly.** Besides the status codes, a redirect to the login wall, a
  redirect to anything that is not the same job, and a login wall or bot challenge served with
  status 200 all count, and such a page is not cached. Any other unexpected status, a 5xx
  included, starts the same cooldown. A numeric `Retry-After` longer than 30 minutes is
  honored, up to a day, and a run that was waiting for its slot when another run got blocked
  makes no request.
- **The original posting must be the same job.** An application link, like a careers page, is
  used only when the posting behind it carries the same title as LinkedIn's page.
- **The page is untrusted input to the parser too.** An answer over 2 MiB is not parsed,
  nesting is bounded, and every field has a maximum length.

## Consequences

- A LinkedIn link can be analysed without asking the sender, when LinkedIn serves the page. When
  it does not, nothing changes for the sender: the bot asks, as before.
- The skill's rule changes from "LinkedIn is never fetched" to "only `career-intel resolve`
  reads LinkedIn, and only when the owner enabled it". The agent still never fetches LinkedIn
  with any other tool and never retries a failed read.
- The stored posting is the company's own whenever it can be found, so LinkedIn's copy is the
  source of truth only for companies without a public Greenhouse, Lever or Ashby board or an
  allowlisted careers page.
- The parser depends on class names LinkedIn can change at any time. When it stops matching,
  the outcome is `unreadable` and the fallback applies; such a page is remembered for a day,
  then asked for again.
- Schema 3 adds the `linkedin_guest` provenance and three `host_state` columns
  (`blocked_until`, `day`, `day_count`). Existing databases are migrated on first use.

## Alternatives considered

- **Keep the sender-assisted path only** (the 2026-12-12 decision). No terms are broken. The
  owner judged the friction too high for the main use of the bot.
- **JobSpy's LinkedIn backend.** Same terms problem, plus search, pagination and optional
  proxies that this use does not need. Rejected: a larger footprint for one posting.
- **A logged-in session** (browser automation or a session cookie). Puts the owner's account at
  risk and reaches far more than job postings. Ruled out on 2026-12-12 and still ruled out.
- **A search engine's cached copy.** Moves the automated access to another service's terms and
  was unreliable when tried.

## Credit

The parser finds the fields by the class names JobSpy uses for the same markup
(`top-card-layout__title`, `topcard__org-name-link`, `show-more-less-html__markup`,
`description__job-criteria-*`, `compensation__salary`, the `applyUrl` element). JobSpy is MIT
licensed, Copyright (c) 2023 Cullen Watson. No JobSpy code is copied or imported for LinkedIn.

## Live check

On 2026-12-13, with the source enabled in a throwaway state directory, the two links that
started this work were resolved once each:

| Job id       | Requests | HTTP | Outcome         | Read from the page                                |
| ------------ | -------- | ---- | --------------- | ------------------------------------------------- |
| `4501552099` | 1        | 200  | `linkedin_page` | title, company, location, description, 3 criteria |
| `4477227218` | 1        | 200  | `linkedin_page` | title, company, location, description, 3 criteria |

Neither page carried an external application link or a salary, and neither company has a public
Greenhouse, Lever or Ashby board under its name, so LinkedIn's copy was stored. No block was
met. The day before, the same endpoint had answered an ad-hoc `curl` with a JavaScript
challenge: what LinkedIn serves varies, which is why every failure path ends at the sender.
