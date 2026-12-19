---
name: plan-format
description: Write a plan, spec, proposal, review or report as a plan artifact the app shows as a structured visual page (summary, tables with size and risk, flows, timeline, callouts, decisions)
arguments: optional notes on the plan
---

# The plan format

A plan is an artifact of kind `plan`: you write its text in the format below and Switchboard builds
the page the user sees: the title and the lines under it become a header, every `##` section
becomes a numbered card in a contents list, and the blocks below become visuals. The same format
suits a spec, a proposal, a review or a report. People scan a plan: write it to be scanned.

Send it with `switchboard_artifact_create` (kind `plan`), and every later change with
`switchboard_artifact_update` on that artifact. It is the only copy: no `PLAN.md` beside it.

Shape it like this (keep the order; leave out what doesn't apply):

````markdown
# Quick scan: first scan without a card
Status: Draft
Effort: 18–26 days
Owner: planner

New users scan their site straight after sign-up, on a 14-day trial with no card.

## Summary
```stats
14 days | Free trial | was 7
0 | Card details to start | was required
2 clicks | Sign-up to first scan | was 6
```
- The trial becomes the only trial; paid plans lose theirs.
- Quick start replaces the empty dashboard after sign-up.

## Current vs proposed
```flow
Current: Sign up -> Choose plan -> Card details -> Empty dashboard -> New scan form -> Add URLs
Proposed: Sign up -> Quick start (new) -> First results (changed)
```

## Changes
| Area | Change | Size | Risk |
|---|---|---|---|
| Sign-up | Email + password, Google, Microsoft | M · 3–5 d | medium |
| Quick start | New screen: URL field, Start a scan | L · 5–8 d | low |

## Milestones
```timeline
Week 1 | Trial without a card | Backend, billing
Week 2 | Quick start screen | Frontend
```

## Risks
> [!RISK] Billing provider
> The trial without a card needs Recurly's free-trial plans: check before week 1.

## Decisions needed
> [!QUESTION] Keep the 7-day trial for existing users?

- [ ] Confirm the 50-page trial limit with sales
- [ ] Pick the quick start's empty state
````

Blocks (fenced, one item a line, fields split by `|`) are drawn as diagrams with icons and
colours: use one wherever a process, a sequence, numbers, a choice or a structure would otherwise be
prose. A long plan without any is sent back.
- ```` ```stats ````: `value | label | change` — the numbers that matter, 2–6 of them. `45%` or
  `3 of 5` as a value also draws a bar.
- ```` ```flow ````: `Lane: step -> step -> step`, at least two steps a line; `a | b` between arrows
  are two steps side by side. Mark a step `(new)`, `(changed)`, `(removed)`, `(done)`, `(now)`,
  `(blocked)` or `(optional)`; `step :: detail` adds a small line under it. Lanes named
  `Today:`/`Current:` and `Proposed:` are drawn as before and after.
- ```` ```steps ````: `title | detail | who or state` — numbered steps for the reader to follow.
- ```` ```timeline ````: `when | what | who` — six or fewer run across the page; end `what` with
  `(done)` or `(now)`.
- ```` ```compare ````: first line `| Today | Proposed`, then `aspect | one | other`.
- ```` ```bars ````: `label | value | note` — a bar chart (`45%` and `3/7` fill to their whole).
- ```` ```layers ````: `layer | part, part, part` — an architecture, top to bottom.
- ```` ```cards ````: `title | one sentence | state` — options, components, screens.
- ```` ```diagram ````: a system: things as `kind: Name :: detail` (kind is `user`, `users`,
  `browser`, `phone`, `laptop`, `server`, `database`, `cloud` or `agent`; anything else is a box
  with an icon), then arrows `A -> B : label` (`-->` dashed, `<->` both ways), all inside the
  fence; an arrow names things as written after their kind. 3–8 things.
- ```` ```swatches ````: `#hex | name | where it's used` — colours.
- An icon is picked from the words; `:name:` first names one (`:rocket: Launch`): rocket, users,
  server, database, smartphone, globe, shield-check, credit-card, bug, flask-conical, workflow,
  chart-column, clock, calendar, flag, target, mail, bell, lightbulb, palette, package, code.
- No mermaid or other diagram code: it shows as code.
- Callouts: `> [!NOTE]`, `> [!TIP]`, `> [!DECISION]`, `> [!RISK]`, `> [!QUESTION]`, `> [!WARNING]`,
  text on the lines after; one point each.
- Task lists `- [ ]` become checkboxes with a progress bar.

The page opens on its lead: the title with its Status as a chip, the other `Key: value` lines
as up to 4 fact tiles (or the summary's `stats`; tiles need 2 or more values of 22 characters or
fewer), then the first `[!DECISION]` callout ("Decision for you") and the first `flow`, both moved
up out of their sections. Put the one decision you need from the reader in that callout. A table
of up to 15 rows and 6 columns, with a Size column after the first and no cell over 140
characters, reads as numbered step rows; a table of more than 8 rows without sizes or states
starts folded, and so does a section named Reference, Appendix, Glossary, Fields, Schema or Raw
data.

Tables: a column named Size, Effort or Estimate shows `S`/`M`/`L`/`XL` as badges and totals
the days ("M · 3–5 d"); Status, Risk, Priority or Confidence columns show `done`,
`in progress`, `blocked`, `high`, `medium`, `low`, `new` as coloured pills.

Rules:
- Lists, tables and blocks, not prose: at most 3 sentences in a paragraph, at most 25 words in a
  table cell, one idea per bullet.
- The first section is the summary: stats and at most 5 bullets. Someone who reads only that
  knows what, why, how big and what's needed from them.
- Every estimate has a size and a range in days; every risk has a level.
- Put long evidence (endpoints, file lists, verbatim quotes) in a separate artifact of its own
  (kind `plan` too, titled `Research notes: …`: a short summary, then tables, lists and `>` quotes) and link it
  (`[Research notes](artifact:<id>)`), not in the plan. It holds the evidence, never a second copy
  of the plan.
- No HTML: it shows as text. Code in backticks or a fenced block is fine.
