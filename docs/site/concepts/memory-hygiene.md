---
title: Memory hygiene
description: How Switchboard keeps project memory free of near-duplicates and stale facts, and tidies it without touching your rules.
sidebar_position: 5
tags: [concepts, memory]
---

# Memory hygiene

Memory grows as agents save decisions and facts. Over months it collects near-duplicates
("use table-driven tests" and "tests should be table-driven") and facts that drifted out of
date. `RULES.md` goes into every agent's instructions, and the facts in `MEMORY.md` come up
with the messages they're about (see [Project memory](memory.md#how-agents-get-it)), so a
stale or duplicate line costs context and can mislead. Memory hygiene keeps it short and
trustworthy in two ways: a check on every write, and a tidy-up agent now and then. Your
rules are protected by the server, not only by the agent's instructions.

## A near-duplicate check on every write

<!-- source: internal/core/memdedup.go:23-27, internal/core/memdedup.go:148-200, internal/core/memdedup.go:218-338, internal/core/memdedup.go:357-384, internal/core/memdedup.go:409-495 -->

When an agent adds a line to `RULES.md` or `MEMORY.md` (with `memory_edit` or
`memory_write`), Switchboard compares it with the entries already there, and a fact also
with your rules. A near-duplicate isn't saved. The agent is told
which entry it resembles, with the line copied exactly, so it can update that entry instead
of adding a second one.

- Lines are compared without their list marker, dates, formatting and common words, as sets
  of word stems. They're near-duplicates when at least 70% of their words are shared, or 50%
  when one line's words all occur in the other.
- Two lines that differ in a negation (*not*, *no*, *never*, *don't*, *avoid*), a number, or
  a name-like token (a command, path, version or port: anything with digits, `-`, `_`, `.`,
  `/` or backticks) are never duplicates. "Port 8080" and "port 9090" are different facts.
- A line like one of your **rules** gets a different answer: the agent is told it's your rule
  and to ask you before changing it. A fact that repeats a rule isn't saved: the rule is
  enough.
- A new `notes/` file whose title (two or more words, with its file name) matches another
  note's is refused the same way.
- An agent that is sure its line is different passes `force: true`.
- No agent may empty `MEMORY.md`, put a Rules heading in it, or write the work log
  (`work/`), with or without `force`.
- Your own edits in the memory view are never checked.

No model is asked: the check is plain word comparison and takes no time.

A line over 240 characters that the call writes to `MEMORY.md` or `RULES.md` is saved with a
note pointing at `notes/` — never refused: memory is one bullet per row, and long lines are
moved out of the index, not blocked.

## The tidy agent

<!-- source: internal/core/memtidy.go:38-70, internal/core/memtidy.go:353-415, internal/core/memtidy.go:145-171, internal/core/prompts/memory-tidy.md, internal/core/env.go:447-459, internal/core/agentcfg.go:223-226 -->

Now and then a **memory tidy** goes through the project's memory. It's an agent under the
project's chat (role `memory`), on its own branch from the project's base (`sb/main`). It:

- merges duplicate **facts**, keeping the newest information and date;
- gives every `MEMORY.md` entry a **verdict** — keep, update or archive — citing the evidence:
  facts checked against the repositories (build and test commands against the Makefile and CI
  files, paths, pinned versions), and facts about a pull request or a release checked with `gh`
  before they're kept or retired (a deploy or server-state fact is checked where the
  repositories show it — `gh` can't see it); wrong ones corrected in place, anything nothing
  could check marked unverified rather than guessed, and its report lists the verdicts;
- moves long facts into `notes/<topic>.md` with a pointer line, and deletes notes nothing
  points to;
- moves facts that are only history (a finished investigation, a fixed bug, a status that's
  over) or that a newer fact replaced to `archive/<year>.md`, where search still finds them;
- keeps `MEMORY.md` under about 16 KB;
- leaves the work log alone.

### Facts are updated or archived, never dropped

<!-- source: internal/core/memdedup.go (checkTidyFacts, movedToNotes, similarEntries), internal/core/memnotes.go, internal/core/prompts/memory-tidy.md -->

Like the rules, the facts are guarded by the server: whatever the tidy asks, even with
`force`, a fact that was in `MEMORY.md` may go only when:

- a line saying the same thing stays (an exact repeat, or a near-duplicate as the write
  check judges it): that's how duplicates are merged;
- it's replaced in the same edit by a corrected version of the same fact: a new line that
  shares at least half of its words. One new line can replace several old ones only if those
  said the same thing; or
- it moved in full to a note the tidy wrote in this run, and `MEMORY.md` now points to that
  note; or
- its line stands word for word in an `archive/` file — whoever archived it, and whenever:
  the fact is kept there, searchable, so retiring it from `MEMORY.md` loses nothing.

Anything else is refused with "Facts can only be updated, not dropped: this edit removes
'…'", the change it attempted, and the two calls that retire a fact: append its line word for
word to `archive/<year>.md`, then remove it from `MEMORY.md`. A tidy can turn
`make build` into `make app`, but it can't delete the two "make test" lines or fold two
different facts into one. A wrong fact with nothing to correct it to goes to the archive, and
the tidy says why in its report.

Two more limits keep an "update" honest:

- **A negation is no update.** A line that only adds or takes away *not*, *never*, *no*,
  *don't* (and the like) turns the fact around, so it's refused, dates aside.
- **Updates are measured against the fact as it was when the tidy started**, not as it is
  after the tidy's last edit. Shortening a fact a little at a time, each step close to the
  one before, can't wear it away: once the line is too far from the original, it's refused.

The archive only grows: no agent takes a line out of an `archive/` file, and no agent deletes
one, or a work log file (you can, in the memory view).

The notes memory relies on are kept too. A tidy deletes a note (`memory_delete`) only when
`MEMORY.md` doesn't point to it and the tidy didn't move facts into it in this run. In such a
note it may add lines, and a line may go only when:

- a copy of it stays (a line of one or two words: under the same headings);
- a line or paragraph of the note still says all of it: the same words in order, with at most
  three others (and no number) between two of them, and no word in those sentences that turns
  it around (*not*, *never*, *instead*, *formerly*, *was*). Punctuation, formatting and
  articles don't count, and a `(2026-12-16)` stamp at the line's end may get later; numbers,
  names, code, checkboxes and dates in the text count as written; or
- it stands word for word in an `archive/` file.

Anything else is refused, and the refusal lists the lines that would be lost, not the amended
ones. So a fact moved into a note can't be dropped from there afterwards.

This check reads words, not meaning. It lets through a contradiction in a sentence of its own
("… Not true any more."), a later date in brackets that was no stamp, a line moved under
another heading or list item, and the removal of a repeat under another heading. Headings and
code blocks aren't checked. The tidy's diff shows all of these, and **Revert** undoes them.

It changes memory only. Its tools are the memory tools, a question about a rule, and its
report: it can't start agents, message agents, push, or write artifacts or skills, and no
agent can message it.

### When it runs

<!-- source: internal/core/memtidy.go:267-278, internal/core/memtidy.go:417-461, internal/core/memtidy.go:478-536 -->

| Trigger | When |
|---|---|
| Timetable | Weekly (default) or monthly, at night (server time; each project at its own minute between 01:00 and 05:00). Skipped when memory hasn't changed since the last tidy. |
| Size | When `MEMORY.md` grows past 24 KB, and past its size after the last tidy or revert. |
| Writes | After 20 writes by agents since the last tidy (your edits and the tidy's own don't count). |
| By hand | **Tidy memory now** in the memory view, or `swbctl memory tidy <project>`. |

The size and write triggers start at most one tidy a day. After a tidy that couldn't get
`MEMORY.md` under budget, they wait a week. Set the timetable to **Only when I ask** to turn
off every automatic start; the button still works. It runs on the project's
**housekeeping model** (default: the project's model), so you can pick a cheap one. Without a
usable model nothing starts on its own, and the button says why.

## Your rules stay yours

<!-- source: internal/core/memdedup.go:387-415, internal/core/memtidy.go:173-250, internal/core/tools.go:604-609 -->

Rules are the lines of `RULES.md`: your decisions. **Rules never change without you
asking.** The server refuses, from any agent and even with `force`, a write that adds,
rewords or removes a rule unless it comes in a turn your own message started (the same
check as deleting artifacts). In such a turn, saving the decision you just made, or changing
the rule you just changed your mind about, is the agent's job. A turn another agent's
message or an automation started never counts. Only exact repeats of a rule may go at any
time.

For everyone, `RULES.md` holds only rule lines: a heading, a code block or anything else
that isn't a rule is refused (it would read as a rule without being guarded as one). Your
own edits in the memory view are free.

<!-- source: internal/core/memrules.go; internal/core/memlayout.go -->

`MEMORY.md` holds facts. The guard reads it the way an agent does, as text: no agent adds a
heading there that reads as a Rules section, however it is written (`## Rules ##`, a tab
after the `#`s, an indent, upper case, `**Rules**`, or a line of `===` or `---` under the
word), even with `force` and in a turn of yours. Rules go in `RULES.md`, where they're
guarded.

No agent writes a line with a control character into memory (a tab, and the line end of a
Windows-style file, are fine), nor a bare carriage return, a Unicode line or paragraph
separator (U+2028, U+2029), an invisible formatting character (a zero-width space, a
direction override) or text that isn't valid UTF-8. Each can make one line read as two, or
a word read as another. This holds in your turns too, with or without `force`.

A note a rule points to (`notes/style.md`, a link to it, or `notes/style` without the
`.md`) is part of that rule. Outside a turn of yours, an agent may only add to the end of
it: what it holds stays, byte for byte. The memory tidy never deletes one.

The memory tidy is held to more: it never changes a rule, even in a turn of yours. The
server refuses any tidy write that would:

- drop a rule, or change one word of it (only exact repeats of a line may go);
- add a line to `RULES.md`;
- make `MEMORY.md` more than a tenth bigger (or 256 bytes, for a small one).

When a rule looks outdated or contradicted, or (in a long `RULES.md`) overlaps another one,
the tidy asks you instead. The question quotes
the rule, says what it found, and offers **Keep**, **Update** (to the wording it proposes)
or **Remove**. Your answer is applied by Switchboard itself, as a change to `RULES.md` by
you, to that rule's whole line (never to text inside another line; if the line changed since
the question, nothing is changed and you're told). No agent runs for it, and the tidy
doesn't hear back.

## What you see

<!-- source: internal/core/memtidy.go:538-610, internal/core/memtidy.go:673-718, Sh1d0w/switchboard:src/chatmodel.cpp:157-183, Sh1d0w/switchboard:src/chatmodel.cpp:484-500, Sh1d0w/switchboard:src/MessageDelegate.qml:650-760, Sh1d0w/switchboard:src/MemoryTidyCard.qml -->

When a tidy finishes, the project's chat gets one line, for example
*Memory tidied: 3 lines removed, 1 added, 1 note added, 1 question for you*. The counts are
worked out by Switchboard from the memory's history, not from what the tidy says it did. A
**rules changed** flag (with a warning icon) would show if the set of rules changed, which the
rule guard should never allow. Click the line to open the tidy's chat; the arrow shows
exactly what changed (the git diff) and the tidy's own report.

The tidy is then marked done and its container freed. The memory view's **Housekeeping**
card shows when memory was last tidied and when it runs next, starts one now, and sets the
timetable and model.

## Undo

<!-- source: internal/core/memtidy.go:722-810, internal/api/memtidy.go -->

Every change a tidy makes is a git commit in the memory folder. **Revert** on its line (or
`swbctl memory revert`, or `POST /api/v1/projects/{id}/memory/revert`) undoes all of them
with one new commit. Changes others made since are kept. If one of them touched the same
lines, nothing is reverted and you're told to edit by hand. The next tidy doesn't redo what
you undid unless memory changes again.

```mermaid
flowchart LR
  w[Agent saves to memory] --> dup{Near-duplicate<br/>of an entry?}
  dup -- yes, of a fact --> edit[Update that entry instead]
  dup -- yes, of a rule --> askr[Ask you first]
  dup -- no --> add[Line added]
  t[Weekly, memory too big,<br/>many writes, or you] --> tidy[Tidy agent]
  tidy --> merge[Merge facts, check them,<br/>move detail to notes/]
  tidy --> rule{A rule looks outdated?}
  rule --> q[Question: Keep / Update / Remove]
  q --> apply[Switchboard applies your answer]
  merge --> commit[Git commits: one Revert undoes them]
```

## Related

- [Project memory](memory.md)
