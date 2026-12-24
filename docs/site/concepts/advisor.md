---
title: The advisor
description: A stronger model that agents and plain chats consult for a second opinion, on their plan, when stuck, or when you ask — and that reviews their finished work before they hand it over; what it sees, what it costs, and how to set it per project.
sidebar_position: 7.5
tags: [concepts, agents, models]
---

# The advisor

The **advisor** is a model your working chats consult for a second opinion. Typically it's a
stronger (or just different) model than the one doing the work. The chat that consults it keeps
working; the advisor only answers.

## Who has it

- **Agents** and **plain chats** can consult it, when their project has an advisor.
- **The coordinator never does.** It only plans and delegates, and it stays lean. If you ask it
  to consult the advisor, it asks the agent doing that work to.
- A **memory tidy** doesn't.

## When it's consulted

A chat consults it at three moments, and only these:

| Situation | When |
|---|---|
| **Stuck** | The same error or a failed approach twice, or it doesn't know how to go on. |
| **Plan** | It's unsure: a choice that matters, and neither the code nor the task settles it. |
| **Asked** | Whenever you (or the coordinator, passing you on) ask it to consult the advisor. |

Small models don't always think of it themselves, so Switchboard reminds a chat once per turn,
with the next tool result, after **three failed steps in a row**. Planning a task is the
[planner](stage-agents.md)'s, not the advisor's.

When a chat goes round in a **loop** (its last 20 tool calls are the same few calls with the same
results), Switchboard doesn't just remind it: it consults the advisor itself, on the chat's
behalf (situation `stuck`, with the calls it repeats and the workspace's uncommitted changes,
which the runner sends after the chat's next step), and hands the advice over with a warning.
A chat in a loop rarely thinks of consulting. This advice comes as Switchboard's instruction,
not as a second opinion to weigh: act on it now, and an agent whose record contradicts it tells
its coordinator what blocks it instead of going back to the loop. If it keeps looping after the
advice, or loops again later in the same turn, Switchboard ends its turn and tells its
coordinator. Without an advisor the warning comes alone. A chat that gets nowhere without
looping (calls that change nothing, results it has seen before) gets a plain warning: the
advisor isn't asked for that one. See [Stopping](projects-and-agents.md#stopping).

A chat can consult at
most **6 times per turn**; a consultation Switchboard makes for a chat caught in a loop counts
toward them.

<!-- source: internal/core/advisor.go (advisorWatch, maxConsultsPerTurn), internal/core/loopguard.go (warnLoop), internal/core/ctl.go (/events, /interject) -->

## It doesn't review finished work

The advisor answers one question, read-only. It is never asked to review a finished change, and it
doesn't stand in for a reviewer: a project that wants its agents' work reviewed sets a
**Reviewer** ([Stage agents](stage-agents.md)). With none set, the agent's own review counts
(HELP-024).

## What the advisor sees

Switchboard assembles the advisor's brief itself, from the chat's record. It doesn't rely on the
agent's own account of things, because a stuck agent tends to misread its situation. In order:

1. **The agent**: agent or plain chat, its model, the project and its repositories.
2. **Its task as given**: an agent's brief from its coordinator, in full.
3. **Your messages** to that chat, and what its coordinator passed on, oldest first.
4. **Its todo list.**
5. **Its recent steps**:
   - failed tool calls with the end of their output, where the error is;
   - the latest 8 successful calls with their output (its start and end): a call that
     "succeeds" can still hold the failure, as `make test | tail` does;
   - older successful calls in one line each, plus up to 3 of their lines that report a
     failure (`FAIL`, `error`, `panic`, `not found`…);
   - what it said, and messages;
   - repeats of the same call collapsed ("×3 in a row"), with the latest output.
6. **Its latest reasoning**, labelled as its own account to check against the steps. Without
   it the advisor once contradicted an agent's right diagnosis it had no way to see.
7. **Its workspace's uncommitted changes**: `git status`, the diff's summary, the diff for each
   repository, and the first few small new files as they are (git's diff leaves them out). The
   runner reads them inside the chat's container with each consultation, and for a loop
   consultation sends them after the chat's next step (the advisor waits up to 30 seconds,
   then goes without).
8. **The earlier advice** in that chat. The steps listed in item 5 are then only those after it;
   the tool calls before it come first, by name with what they were on (a read's path, a
   command, an id; never a write's content), a repeated call once with its count, so the
   advisor can tell what the agent had already done.
9. **What it works with**: an agent's rules as its prompt states them, and its Switchboard
   tools, one line each, so the advice fits what it can and may do (for instance, a screenshot
   goes in a pull request with `upload_media`, never committed).
10. **The agent's question, situation, plan** and any excerpts it quoted, last.

Each part has a size budget. Long parts keep their beginning and their end.

Tool outputs are excerpts twice over: the chat's record keeps 4000 characters of each (its start
and its end), and the brief less of most. The agent got every output whole, so each cut is marked
as the advisor's view ("…(16260 characters not shown to you; the agent got them)…") and the
advisor is told a cut is never a sign the agent missed something. Without that, an unexplained
cut read as a file the agent hadn't finished, and the advisor kept telling the agent to read a
spec it had read.

The brief goes to a **read-only guest**: a consult agent on the advisor's model, started in the
asking chat's own container (as [consult agents](consult-agents.md) are), with the brief as its
task. It reads the workspace itself — the checkout, its history, the uncommitted changes — so an
agent names the files that matter rather than quoting them. Its posture:

- **Reads only.** OpenCode's `edit` (edit, write, patch), `shell` and `webfetch` are denied (what
  it reads can't leave through a URL), as are its sub-agents and its own web search; reading,
  searching and listing files (`read`, `glob`, `grep`, `list`) stay.
- **Of Switchboard's tools** it keeps those that read — `memory_read`, `memory_search`,
  `memory_list`, `artifact_read`, `artifact_list`, `artifact_search`, `skill`, `web_search` —
  and `switchboard_report`, its answer. No messages, no writes, no pull requests, no consults
  of its own, and it isn't advised itself.
- Its answer is the `advise` call's result (a guest that answers in words instead of the report:
  its last words). It mails no one and needs no acknowledgement; the asking chat shows the
  advisor card, not a consult card. The guest's chat stays as a read-only archive under the
  asking chat, with its task (the brief, masked) and its steps.
- It ends with the call: when it answers, fails, or runs out of time, and when the asking chat
  is stopped or its turn ends first (the loop guard's own question included). A restart cancels
  any guest still open.

Any model that runs agents can be the advisor this way, a [Claude subscription](../how-to/claude-subscription.md)'s
included: its guest runs Claude Code like any agent on it, and the token stays in the gateway. A
model without tool support can't be an agent: Switchboard asks it directly instead, with the
provider's key, and it reads nothing (the agent quotes the code it needs). The same holds where a
guest can't start (the asking chat is at the last [level](consult-agents.md), or has no workspace
for one): an API model is asked directly; a subscription's model can't be, so that chat has no
advisor.

Project secrets are masked (`•••`) in the brief, before anything is cut to size, and in the
answer. A consultation may run for up to 270 seconds, the guest's start included.

<!-- source: internal/core/advisor.go (advisorBrief, recentSteps, callsBefore, excerpt, userMessages, helperTask, consult), internal/core/advisorguest.go, internal/core/agentcfg.go (chatPermissions), runner/toolcall.ts (recordOutput), runner/git.ts (workspaceChanges), runner/mcp.ts -->

## What happens with the answer

- The agent gets the advice framed as a second opinion to weigh. It carries no permissions.
  (Advice Switchboard asked for about a loop comes as its instruction instead; see above.)
- The chat shows an **advisor card**: the situation, the advisor's model and how long it took,
  the question, and the advice, folded to a few lines with **Show all advice**.
- **Cost:** the guest's requests go through its own gateway, so keys never enter a container.
  Its tokens count in **Usage** under the project and the advisor's model, like any consult
  agent's (the direct call for a model without tools counts under the asking chat).
- If the advisor fails or answers nothing, the agent is told and carries on with its own
  judgement.

## Setting it

| Where | What |
|---|---|
| **Project settings → Models → Stage agents → Advisor** | A model and its effort, or **None** (the default). |
| `swbctl project set <id> --stage advisor=<model>[:<effort>]` | The same; `--stage advisor=none` for none. `--advisor <model>\|off` sets the model alone. |
| `PATCH /projects/{id}` | `stages.advisor` (`model`, `effort`). `advisor` is its model alone, for older apps: `"off"` or `""` for none. |

It's one of the project's [stage agents](stage-agents.md). There is no server-wide default: a
project that sets no advisor has none.

Changing the setting takes effect at once for consultations (turning it off refuses the next
call), and running chats it affects reload their tools and instructions after their current turn. A model in use as an advisor can't be switched off in OpenRouter's model list. If its
provider is removed, chats simply have no advisor until you pick another.

<!-- source: internal/core/advisor.go (advisorFor), internal/core/projectpatch.go, internal/core/openrouter.go (modelInUse), internal/cli, Sh1d0w/switchboard:src/ProjectDialog.qml -->
