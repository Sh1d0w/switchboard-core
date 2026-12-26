---
title: Keeping the docs current
description: How every feature change updates these pages and the feature inventory, how IDs work, and how to mark client parity.
sidebar_position: 1
tags: [contributing, docs]
---

# Keeping the docs current

These docs are the user manual **and** the specification other clients (the Android app
first) are built against. They are only useful if they match the code. So documentation is
part of every feature change, not a follow-up.

## The rule

**Every change that adds, changes or removes something a user can see or do updates, in the
same branch:**

1. **The feature inventory**, [`reference/features.md`](../reference/features.md): add,
   change or retire the item (see IDs below), and its parity row.
2. **The pages that describe it**: the concept page (how it works and why), the how-to
   (steps), and every reference page it touches:
   - a new or changed route → [`reference/rest-api.md`](../reference/rest-api.md);
   - a new or changed event → [`reference/events.md`](../reference/events.md) and the event
     table in [`reference/client-contract.md`](../reference/client-contract.md);
   - an agent tool → [`reference/agent-tools.md`](../reference/agent-tools.md);
   - a `swbctl` command or flag → [`reference/swbctl.md`](../reference/swbctl.md);
   - a setting, default or limit → [`reference/settings.md`](../reference/settings.md);
   - a path on disk → [`reference/data-directory.md`](../reference/data-directory.md);
   - a flag or environment variable → [`reference/environment.md`](../reference/environment.md);
   - a shortcut → [`reference/keyboard-shortcuts.md`](../reference/keyboard-shortcuts.md);
   - client-side behaviour another client must copy (folding rules, card states, local
     preferences) → [`reference/client-contract.md`](../reference/client-contract.md).
3. **`<!-- source: … -->` comments** next to what you wrote, naming the files and lines you
   checked. A path in this repository (switchboard-core) is written as it is. The clients
   live in their own repositories, so their paths carry the repository's name: the desktop
   app's as `Sh1d0w/switchboard:src/Main.qml` (from that repository's root), Android's as
   `switchboard-android feature/artifacts/Sandbox.kt`.

A reviewer should be able to say "this PR has no docs change" only for changes nobody can
observe (refactors, tests).

## Open-by-design decisions

When a feature leaves something open to any paired device (there are no accounts yet), or the owner
decides to keep something open, add a row to
[Open-by-design decisions and future permissions](../concepts/access-decisions.md), with the
routes, today's safeguard and the proposed permission, plus a dated entry in its decision log.
That page is the checklist for adding user accounts.

## Write from the code

- Check every claim against the code, not against older docs or memory. Where an older doc
  (README, STATUS, TESTING, the plan) disagrees, follow the code and fix or flag the older
  doc.
- Name sources precisely: `internal/core/done.go:167-265`, or a function name when lines
  shift often.
- When you can't confirm something, leave it out.

## Features that aren't merged yet

A page for work on a branch, or only designed, gets:

```yaml
status: draft
```

in its front matter, and a note at the top:

```markdown
> **Coming soon.** … being built on a separate branch … This page describes the design;
> details may change when it merges.
```

Its inventory items get the status `in progress` (built on a branch) or `planned` (design
only). When the branch merges: re-verify against the merged code, remove the draft marker
and the note, update the sources and set the inventory status to `shipped`.

## Feature IDs

Each inventory item has a stable ID: `AREA-NNN`, for example `CHAT-012`.

- **Areas** are fixed prefixes, listed at the top of the inventory (`CHAT`, `TRANS`, `HELP`,
  `PLAN`, `COMP`, `SKILL`, `ART`, `CHG`, `MEM`, `PROJ`, `MODEL`, `GIT`, `MACH`, `BACK`,
  `NOTIF`, `LIFE`, `SRV`, `SET`, `SEC`, `PLACE`, `AUTO`, `SEARCH`, `MCP`…). Add a new area only for a genuinely new
  part of the product, and list it there.
- **Numbers** go up within an area and are **never reused**. A removed feature keeps its row
  with status `removed` and a note of what replaced it. A feature that splits gets new IDs,
  and the old row says `split into …`.
- **Link to IDs** from tests, issues and PR descriptions ("implements CHAT-012 on Android").

## Parity

Each item is one `###` heading (`### CHAT-012 · Name`) followed by a flat bullet list:
**Status** (when not shipped), **Behaviour**, **Acceptance**, **API / events / tools**,
**Desktop**, and a one-line **Parity**:

```markdown
- **Parity:** Desktop ✅ · Android ☐ · swbctl ✅ (`chats`)
```

Keeping one heading per ID and no tables inside items lets branches add items without
merge conflicts.

| Mark | Meaning |
|---|---|
| ✅ | Implemented and matching this item's acceptance criteria |
| n/a (server) | Lives entirely on the server; clients only render what it produces |
| ◐ | Partly implemented (say what's missing in the item) |
| ☐ | Not implemented yet, but in scope |
| n/a | Doesn't apply to this client (say why if it isn't obvious) |

- A client is at **100% parity** when no in-scope item for it is ☐ or ◐.
- Mark ✅ only when the acceptance criteria are met, not when "something like it" exists.
- `swbctl` is a power-user tool: many visual features are `n/a` there, but anything that is a
  server capability should be reachable from it or the REST API.
- When you ship a feature on one client only, the others get ☐ in the same PR, so the gap is
  visible.

## Screenshots

Put images in `docs/site/assets/` with a descriptive name, and reference them relatively.
Check a screenshot shows what the text says, and that it shows no real tailnet names,
tokens or private repository names. Where a picture would help but none exists yet, leave
`<!-- screenshot needed: what to capture -->`.

## Style

Clear, friendly and concise; plain words; short sentences; second person. Explain the why
where it matters, especially for security and data safety. Use real commands. Use mermaid
for flows. Keep `{…}` and `<…>` inside code spans or code blocks, because Docusaurus reads
`.md` as MDX.
