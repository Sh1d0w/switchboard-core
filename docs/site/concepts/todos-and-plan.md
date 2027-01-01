---
title: Todos and the plan
description: How agents keep a live todo list, and how the plan ribbon shows it or, for a coordinator, its agents.
sidebar_position: 9
tags: [concepts, todos, chat]
---

# Todos and the plan

Agents plan out loud with a **todo list** you watch tick off live. It's how you see progress
without reading every step.

## How agents use todos

Every agent is told to start any task with more than one step by writing a todo list, and
to keep it current: exactly one item `in_progress` at a time, ticked as soon as it's done.
When the plan changes (you ask for something new, or drop something), the agent updates the
list first, then carries on.

- **Agents** start with 5–10 items, each a visible outcome ("Upload endpoint for images",
  not "look at code"). An agent can't report while its list has items `pending` or
  `in_progress`: `report` answers "Update your todo list first: mark finished items completed
  and dropped ones cancelled", so a finished agent's list is always ticked off. An item
  that is the report itself ("Report to the coordinator", "Write review report", "Report findings
  ordered by severity") is ticked when the report goes. An agent that
  never wrote a list may still report; the reminder after its task asks for one.
- **Keeping it current is checked.** When an agent's list has an open item and hasn't changed
  for 25 tool calls and 8 minutes, Switchboard reminds it with its next tool result to bring
  the list up to date, and to tell you in a line anything it has found that you should know
  (a bug, a blocker, a result that changes the picture). An agent with no list is asked to
  write one. Waiting doesn't count; at most four reminders a turn.
- **A plain chat's list is checked when its turn ends.** A chat that answers and stops with
  items still open (and isn't waiting for your answer: no open question, and its last words
  don't end with a question mark) gets one Switchboard note to update its list and do nothing
  else, once per message of yours (not when a message you just sent starts its next turn anyway). Agents are held to it by their report instead.
- **Findings come as they happen.** Agents are told to say what matters in their chat as
  soon as they find it, in a line or two, rather than saving everything for the report; routine
  steps aren't narrated.
- **The coordinator** is encouraged to keep one item per agent (named after what it
  delivers), for work an agent is doing or has a request open for, and nothing else. It isn't
  forced to: without a list of its own, the plan ribbon shows its agents instead (below).
  Switchboard checks it against its own records (next).

The todo tool is the agent harness's own (OpenCode's). The runner picks up any tool call
whose title mentions "todo" and whose input has a `todos` list, and ACP plan updates, and
turns them into `todo_update` events with each item's `content`, `status` (`pending`,
`in_progress`, `completed`, `cancelled`) and `priority`. The server stores the latest list
per chat (at most 200 items of 500 bytes each), and an agent whose container restarts finds
its open todos in its instructions. The list is the agent's own to rewrite at any time (when
you ask it to tick or clear items, it does). `/clear` empties it with the context: it was the
cleared conversation's plan, and the agent's fresh session starts without one.

<!-- source: internal/core/prompts/common.md "Todos"; internal/core/prompts/subagent.md; internal/core/todowatch.go; internal/core/helperwork.go (reportTodo); internal/core/prompts/orchestrator.md item 4; runner/main.ts:204-227; internal/core/ctl.go:349-368; internal/store/store.go:1255-1269; internal/core/agentcfg.go:204-207 -->

## A coordinator's list is checked against the records

A list is text its agent writes, so a merge or a stopped agent doesn't change it. Switchboard
compares each open item with what it knows, without a model:

| What the records say of the item's agent | The item reads |
|---|---|
| At work (or one of its own agents is), or a message is about to start it | as usual |
| It waits for your answer, a timer, its model or a free slot, or its request is open | **waiting**, with what for |
| It was stopped, failed, or went idle without a report (a request of its closed without merging counts as outdated, one merged doesn't) | **paused**, with why |
| Its request was merged or closed, it finished or was deleted, or no agent is on the item | **outdated**, with why |

**Which agent is an item's:** the coordinator links them when it starts the agent (`todo`, the
item's text, on `spawn_agent`). Without a link, an agent's id in the item counts, or a pull request's
address or number ("PR #9", "app#9"; a bare "#9" doesn't, and a number two repositories have
counts only when the item names the repository).

**Ticked on merge.** Switchboard completes a linked item itself once each of its agents is done and
all their requests are merged. An item that only names a request is never ticked ("Release after
PR #9" isn't done when #9 lands), nor is anything ever cancelled for the coordinator. If the
coordinator then rewrites its list from an older copy, the tick stays; in a later turn it may
reopen the item. Rewording an item drops its link, and so does the
coordinator completing it, once its agents are done with no request open: opened again, it needs a new agent or
the agent's id. An agent that was deleted no longer counts when another has the item.

**Telling the coordinator.** Its state note shows the fact beside the item (`Fix login (records: PR #9
was merged)`), and so does the brief after a context refresh. When a turn that was shown one ends
with the list untouched, it's reminded once. Every 5 minutes Switchboard also looks at the lists of
idle coordinators, and wakes one when an item has been paused or outdated for 10 minutes and it
hasn't been told that yet: once per fact, all in one message, at most one an hour. It
never wakes one that waits for your answer (a question, or last words that end in a question
mark), for a timer or for a message, that you stopped or archived, that an automation
started, or that has been quiet for a week; nor for an agent whose request is open; nor, for an
item with no agent, while anything else of its agents' is under way (that starts a turn anyway) or
again before your next message. A project where nothing changes starts no turn.

In any other chat, the step it's on says why it stands still while the chat isn't working.

<!-- source: internal/core/todocheck.go; internal/store/todolinks.go -->

## The plan ribbon

The open chat's plan is a one-line **ribbon** above the composer: a progress ring, the
current step, and "Step 3 of 4 · 1 dropped" under it. Click (or tap) it to open the
**stepper**.

![The plan's stepper: done steps checked, the current one highlighted, a dropped step folded](../assets/plan-panel.png)

- The stepper shows "2 of 4 done" and a segmented bar (green done, accent current), then every
  step in order: done ones checked and muted, the current one bold and marked **now**, the
  rest as open circles. A step the records say stands still is marked **waiting**, **paused** or
  **outdated** instead, with the reason under it; the ribbon says so for the current step.
- Dropped steps don't count as steps: they're folded behind one line ("1 dropped step
  folded") that shows them on a click.
- The desktop opens the stepper as a popover over the transcript; the Android app as a bottom
  sheet. Both show the same words.
- New steps slide in and a step's change of state animates in place as the agent edits its list
  (the desktop also animates steps leaving and moving).

<!-- source: Sh1d0w/switchboard:src/TodoPanel.qml; switchboard-android app/src/main/java/app/switchboard/chat/PlanRibbon.kt -->

### The team plan fallback

A chat that hasn't written a todo list of its own but has agents (typically the
coordinator) still has a plan: its **agents** stand in for it, under the heading **Agents**. Each agent is one item, named by its title
(or role):

| Agent | Shown as |
|---|---|
| Reported back, or done | completed |
| Error or stopped | cancelled |
| Idle (waiting, not reported back) | pending |
| Anything else (working, starting…) | in progress |

<!-- source: Sh1d0w/switchboard:src/TodoPanel.qml:11-13; Sh1d0w/switchboard:src/backend.cpp:105-122 (teamPlan) -->

## Agents' progress

In the coordinator's chat, each agent's card shows a progress bar and the step it's on
("1 / 3 · Return an error on divide by zero"), from the agent's own todo list. The
coordinator reads the same lists with `switchboard_team_status` to answer "how's it going?".

![Agent cards with their progress](../assets/agents-working.png)

<!-- source: Sh1d0w/switchboard:src/backend.cpp:124-140 (loadHelperTodos); internal/core/team.go -->

## Over the API

`GET /api/v1/threads/{id}` returns the chat with its `todos`; later changes arrive as
`todo_update` events on the stream. An open item that stands still carries `check`:
`{"state": "waiting" | "paused" | "outdated", "why": "PR #9 is open"}`. When only that changes, the
`todo_update` is transient (not stored). A stored one is the list as its agent wrote it: it comes
with the `check`s live, without them in a replay, so read the chat again after a reconnect.

<!-- source: internal/api/api.go:391-403 -->
