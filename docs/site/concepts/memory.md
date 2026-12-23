---
title: Project memory
description: How a project remembers your rules, its facts and the work done, across chats and models; what every agent carries and what comes up when it's needed.
sidebar_position: 4
tags: [concepts, memory]
---

# Project memory

Each project has a **memory**: a folder of markdown files on the control plane, shared by
every chat and every model in the project. It's how a new chat, on any model, already knows
that "we always use table-driven tests", how the build works, and what was done last week.

Memory keeps three things apart:

- **Your rules** (`RULES.md`): your decisions, which every agent follows. Every agent has all
  of them in its instructions.
- **Facts** (`MEMORY.md` and `notes/`): what future chats need to know about the project.
- **The work log** (`work/`): what agents did, written by Switchboard from their reports.

Facts and the work log aren't in agents' instructions. The passages a message is about come
with it, so memory can grow without crowding every chat's context.

## Where it lives

Memory is in the data directory, `projects/<project id>/memory/`, never in your code
repositories. Git runs in that folder only for history and undo; it's never pushed
anywhere. Plain files mean you can read and edit memory in the app or in any editor.

Chat containers see it read-only at `/sb/memory`. Agents change it only through
Switchboard's memory tools, and each change is a git commit with the agent's chat as its
author and a one-line reason.

<!-- source: internal/core/engine.go (memoryDir); internal/core/memlayout.go; internal/core/env.go -->

```text
projects/<id>/memory/
├── RULES.md           your rules, one line each; in every agent's instructions
├── MEMORY.md          facts, one line each; recalled when a message is about them
├── notes/
│   ├── testing.md     detail on one topic, with a pointer line in MEMORY.md
│   └── …
├── work/
│   └── 2026-12.md     the work log: one entry per finished agent, by month
└── archive/
    └── 2026.md        facts the memory tidy retired: searched, never recalled
```

## Rules

- **Rules** are your decisions: preferences, conventions, choices, the model to use for a kind
  of work, things never to do again. One line each, with the date. A correction is a rule
  too: "don't do X" puts X off limits from now on.
- When the reason matters for applying a rule later, the agent adds `notes/<topic>.md` with
  **Why** (your words) and **How to apply**, and points to it from the line. Outside a turn
  of yours, agents only add to the end of a note a rule points to (see
  [Memory hygiene](memory-hygiene.md#your-rules-stay-yours)).
- `RULES.md` holds rule lines only: no headings or code blocks after its title, and no
  history or status ("fixed in PR #12" belongs in a fact or the work log).

### Agents capture decisions without being asked

Whenever you decide something about the project or how to work on it, the agent saves it in
`RULES.md` at once and says so in one line ("Saved to memory: …"), and the chat shows a
"Saved to memory" line. "Remember…", "from now on…", "always…" and "never…" are the obvious
cases, but agents don't wait for those words.

### Changing your mind

A rule stays until you change it. When you decide differently, the agent **replaces** the
rule's line rather than adding a second one, and when you drop a rule it removes the line.
That happens only in a turn your own message started: any other change to a rule is refused,
and the agent asks you instead (see
[Memory hygiene](memory-hygiene.md#your-rules-stay-yours)). When your request conflicts with
a rule, the agent says so and asks which wins. You can also edit `RULES.md` yourself.

<!-- source: internal/core/prompts/common.md "Memory"; internal/core/memdedup.go (checkMemoryWrite, checkRules) -->

## Facts

Facts are what future chats will need: how to build and test, gotchas, decisions about the
product and their reasons. Agents search memory before adding one, edit an existing entry
when something changed rather than adding a second, and remove facts that became wrong.
Detail goes to `notes/<topic>.md` with a pointer line in `MEMORY.md`.

## The work log

When an agent reports its task done, Switchboard adds an entry to `work/<year>-<month>.md`:
the date, the chat's title, which agent, and its report (long reports are cut at about
2,400 bytes; the chat keeps the whole). Agents don't write the log, and the memory tidy
leaves it alone; you can edit or delete its files. It's how "what did we do about the
scroll bug?" gets an answer weeks later.

<!-- source: internal/core/worklog.go; internal/core/tools.go (report) -->

## How agents get it

- **`RULES.md` is in every agent's instructions, whole.** Past 16,000 bytes the rest is left
  out with a note saying how many rules are missing and to read `RULES.md`; rules are never
  cut silently.
- **Recall:** when you write to a chat, Switchboard looks up the memory passages your message
  is about (facts, notes and the work log; never the archive) and adds the best few under it,
  as "From project memory": at most 3 passages and 1,800 bytes. Each passage comes to a chat
  once per session, and again after the chat's context is cleared or compacted. When nothing
  matches well enough, nothing comes: a wrong recall costs more than none.
- **Agents' tasks** get no recall: tasks open with the same boilerplate ("In the repo …"),
  which matched memory at random when measured. The coordinator, which gets recall on your
  messages, passes the rules and facts that apply into the tasks it hands out, and agents
  search memory before they start.
- Anything else, agents find with `switchboard_memory_search` or read with
  `switchboard_memory_read`.

The instructions are written when the chat's container starts, so a running chat sees later
rule changes through the tools.

### How recall matches

Recall compares a message's distinctive words with each passage. `MEMORY.md`, `RULES.md` and
the archive are an entry a line, so each line is a passage of its own; other files are cut
at their headings. Words are stemmed, everyday words are left out, and each word is weighted
by how rare it is in the project's memory (BM25's IDF, with its length normalisation). A
passage comes up when it shares at least two rare words with the message and their weight
together passes a bar that rises with the message's length. Only the first 1,500 bytes of a
long message are read: its start says what it's about, and a pasted log after it would match
anything. With an embedding model set (below), a passage close enough in meaning comes up
too.

<!-- source: internal/core/memrecall.go; internal/core/ctl.go (recallNoteFor) -->

## The memory tools

| Tool | What it does |
|---|---|
| `switchboard_memory_edit` | Replace exact text that occurs once (`old` and `new`), remove it (`old`, with `new` empty), or append a line (`new` alone). Both empty is refused. Safe while other agents save at the same time (preferred for `RULES.md` and `MEMORY.md`). Every write is verified after it's written and rolled back if it didn't take; the result reports what changed (lines and a short diff), and a refusal shows the change it attempted. |
| `switchboard_memory_write` | Create or replace a whole file in one verified call (at most 64 KB): for new notes files, and for a file a tidy reworks throughout. |
| `switchboard_memory_read` | Read one file. |
| `switchboard_memory_search` | Search by words and meaning. |
| `switchboard_memory_list` | List the files. |

A line over 240 characters that a call writes to `MEMORY.md` or `RULES.md` earns a note in the
result pointing at `notes/` — memory is one bullet per row. The note never refuses the write.

Agents are told never to store secrets in memory, and the work log masks the project's
secrets in reports.

<!-- source: internal/core/tools.go; internal/core/env.go; internal/core/memverify.go -->

## Search

Memory search is hybrid, over every file, the archive included:

- **Keywords, always on:** BM25 over passages (a line of `RULES.md`, `MEMORY.md` or the
  archive; a heading-sized section of any other file) with SQLite FTS5 and Porter stemming,
  using up to 32 distinct words of the query.
- **Meaning, optional:** when you pick an embedding model in **Settings → Models → Memory
  search**, passages are embedded in the background and searched by cosine similarity
  (matches below 0.3 are dropped). Any provider that serves an OpenAI-compatible
  `/embeddings` endpoint works. EmbeddingGemma-300M runs on a small CPU-only server (about
  700 MB of memory, about 15 ms per query); Qwen3-Embedding-0.6B is larger and slower.
- The two rankings are merged with Reciprocal Rank Fusion. Without an embedding model, or
  when it's down, search is keywords alone.

Vectors are keyed by passage content and model, so nothing is embedded twice; changing the
model starts over. The settings page shows "N of M memory passages embedded".

<!-- source: internal/core/memsearch.go; internal/store/memory.go -->

To serve an embedding model yourself:

```sh
vllm serve Qwen/Qwen3-Embedding-0.6B --runner pooling --port 8001
swbctl provider add embed http://localhost:8001/v1
# then Settings → Models → Memory search → pick it → Use
```

<!-- source: docs/TESTING.md 4b -->

## Editing memory yourself

Open **Memory** (Ctrl+P → Memory, or the **Memory** pill in the chat's dock; on the desktop it
opens over the window) to list and search the files: `RULES.md`
first, then `MEMORY.md`, notes, the work log (newest month first) and the archive. A file
opens large over the window, as an artifact does: read it, edit it (Ctrl+S to save) or delete
it; **New note** writes one there. Esc or a click outside closes it, never while an edit is
open. `RULES.md` and `MEMORY.md` can be edited but not deleted. Your edits are commits too,
authored by "user". The Android app's Memory screen lists and opens files the same way.

![The Memory view](../assets/memory-panel.png)

From the terminal: `swbctl memory <project-id> [path]`. Over the API:
`GET/PUT/DELETE /api/v1/projects/{id}/memory/{path}`.

<!-- source: Sh1d0w/switchboard:src/MemoryView.qml; Sh1d0w/switchboard:src/Ui.qml (memoryOrder); internal/core/env.go (MemoryDelete); internal/cli -->

## Memory from before RULES.md

Memory used to keep the rules under a `## Rules` heading in `MEMORY.md`. On its first start
after the update, the server moves that section to `RULES.md` for every project, once, in a
commit by "Switchboard", and leaves the facts in `MEMORY.md`. A project whose rules were
never under that heading starts with an empty `RULES.md`: move your rules there yourself (or
ask an agent to, in a message of yours).

<!-- source: internal/core/memlayout.go (migrateMemoryLayout) -->

## Keeping memory tidy

When an agent saves a line very like one already there, or a fact that repeats one of your
rules, it's refused and pointed at that entry. A memory tidy agent (weekly by default, when
`MEMORY.md` grows past 24 KB, or when you press **Tidy memory now** in the memory view)
merges duplicate facts, checks them against the repositories, moves detail into notes and
moves facts that are only history to the archive. It never changes your rules: about one
that looks outdated it asks you, and Switchboard applies your answer. Each tidy can be
reverted from its line in the chat. See [Memory hygiene](memory-hygiene.md).
