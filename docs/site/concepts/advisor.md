---
title: The advisor
description: A stronger model that agents and plain chats consult for a second opinion, on their plan, when stuck, or when you ask — and that reviews their finished work before they hand it over; what it sees, what it costs, and how to set it per server and per project.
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
| **Plan** | Right after it writes its plan (its todo list) for a task, before carrying it out. |
| **Stuck** | The same error or a failed approach twice, or it doesn't know how to go on. |
| **Asked** | Whenever you (or the coordinator, passing you on) ask it to consult the advisor. |

Small models don't always think of it themselves, so Switchboard reminds a chat once per turn,
with the next tool result:

- after it writes a **new plan**: a todo list with three or more open items, where none were open;
- after **three failed steps in a row**.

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

A chat that already consulted on its plan in that turn isn't reminded. A chat can consult at
most **6 times per turn**; a consultation Switchboard makes for a chat caught in a loop counts
toward them.

<!-- source: internal/core/advisor.go (advisorWatch, maxConsultsPerTurn), internal/core/loopguard.go (warnLoop), internal/core/ctl.go (/events, /interject) -->

## The review gate

When a project has an advisor, a chat that changes code must have the advisor model review the
finished work before it considers the task done and hands it over (an agent reports to its
coordinator; a plain chat to you). The advisor of `switchboard_advise` can't run the review — it
can't read files — so it runs on a sub-agent started on the advisor model, with the `code-review`
skill: a full sweep of the codebase, not just the diff — bugs, tech debt, security, performance,
affected consumers, other repositories. The chat commits first and gets its branch published (a
reviewer sees the published branch, not the working tree: Switchboard publishes it when a turn
ends or when the reviewer is started); an agent asks its coordinator to start the reviewer on the
advisor, naming it by the model id its instructions show, and ends its turn while the review runs
(idle agents hold no agent slot); a plain chat starts one itself (naming its branch), and starts
one on that id when an agent it started asks, passing the findings back. It fixes everything the
review finds, re-runs its checks, and reports with what the review found and what it fixed — one
review pass: the fixes go in that report, and a second review only if they substantially changed
the work. A coordinator given a report of changed code without those findings sends the work
back, and relays the reviewer's findings only when the work has no open PR (the reviewer posts
them on the PR and Switchboard wakes the agent with them — the agent hears them once). An advisor
that can't run agents (no tool support) can't host a reviewer: the chat's instructions say the
review isn't available and the self-review is what counts. A consult agent's changes are covered
by the chat that asked it (a consult never commits). The reviewer is an ordinary agent chat: its
container and tokens count in **Usage** like any agent's. The gate is instructions, not a
refusal: the self-review gate (HELP-024) still refuses a report on changed code without the
`code-review` skill.

<!-- source: internal/core/advisor.go (advisorSection), internal/core/prompts/subagent.md, internal/core/prompts/orchestrator.md -->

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
   goes in a pull request with `upload_image`, never committed).
10. **The agent's question, situation, plan** and any excerpts it quoted, last.

Each part has a size budget. Long parts keep their beginning and their end.

Tool outputs are excerpts twice over: the chat's record keeps 4000 characters of each (its start
and its end), and the brief less of most. The agent got every output whole, so each cut is marked
as the advisor's view ("…(16260 characters not shown to you; the agent got them)…") and the
advisor is told a cut is never a sign the agent missed something. Without that, an unexplained
cut read as a file the agent hadn't finished, and the advisor kept telling the agent to read a
spec it had read.

The advisor can't run tools or read files: an agent quotes the code it needs. Project secrets are
masked (`•••`) in the brief, before anything is cut to size, and in the answer. The call may run
for up to 200 seconds (a reasoning model thinks first).

<!-- source: internal/core/advisor.go (advisorBrief, recentSteps, callsBefore, excerpt, userMessages, helperTask), runner/toolcall.ts (recordOutput), runner/git.ts (workspaceChanges), runner/mcp.ts -->

## What happens with the answer

- The agent gets the advice framed as a second opinion to weigh. It carries no permissions.
  (Advice Switchboard asked for about a loop comes as its instruction instead; see above.)
- The chat shows an **advisor card**: the situation, the advisor's model and how long it took,
  the question, and the advice, folded to a few lines with **Show all advice**.
- **Cost:** the control plane makes the call with the provider's key, so keys never enter a
  container. The tokens count in **Usage** under the project and the advisor's model, like the
  chat's own requests.
- If the advisor fails or answers nothing, the agent is told and carries on with its own
  judgement.

## Setting it

| Where | What |
|---|---|
| **Settings → Models → Advisor** (the server's default) | A model, or **None**, then **Use**. `swbctl advisor set <model>` / `swbctl advisor off`; `PUT /api/v1/settings/advisor`. |
| **Project settings → Models → Advisor** | **Server default**, **Off for this project**, or a model of its own. `swbctl project set <id> --advisor <model>\|off\|default`; `advisor` on `PATCH /projects/{id}`. |

Changing the setting takes effect at once for consultations (turning it off refuses the next
call), and running chats it affects reload their tools and instructions after their current turn. A model in use as an advisor can't be switched off in OpenRouter's model list. If its
provider is removed, chats simply have no advisor until you pick another.

<!-- source: internal/core/advisor.go (advisorFor, SetAdvisorModel), internal/api/api.go (settings/advisor, projectReq.Advisor), internal/core/openrouter.go (modelInUse), internal/cli, Sh1d0w/switchboard:src/ProjectDialog.qml -->
