---
title: Projects, the coordinator and agents
description: How a project's coordinator plans and delegates, how agents work, and how they talk to each other and to you.
sidebar_position: 1
tags: [concepts, agents, orchestration]
---

# Projects, the coordinator and agents

## Projects

A **project** groups everything for one piece of work: its repositories, its image
(bootstrap script), variables and secrets, network policy, default model, memory,
artifacts, schedules and chats. Projects are independent: an agent sees only its own
project's memory, artifacts and repositories.

<!-- source: internal/store/store.go:433-449 (Project); internal/core/artifacts.go:12-13 -->

## Three kinds of chat

Every conversation is a **chat** (a "thread" in the API). There are three kinds:

| Kind | API `kind` | Role prompt | What it does |
|---|---|---|---|
| **Coordinator** (orchestrator) | `orchestrator`, no parent | `orchestrator.md` | The project's main chat. Plans, delegates, integrates through agents, reports. Has no checkout. |
| **Agent** (sub-agent) | `sub` | `subagent.md` | Started by another agent to do one task in its own container and branch, then reports. |
| **Plain chat** | `chat` | `chat.md` | A chat you start yourself that works directly in its own checkout, and can start agents too. |

A **consult agent** is an agent of a particular sort (`sub`, role `consult`, prompt `consult.md`): a model you ask with `@` in a plain chat or an agent's chat, or one an agent or plain chat asks for itself with `request_consult`. It works in that chat's container and workspace instead of its own, reports back to it and ends. See [Consult agents](consult-agents.md).

You start a plain chat (or a second coordinator) through the API, for example with
`swbctl chat new`, or by asking [Operator](operator.md) for a separate chat; the apps have no
button for it. The desktop app lists them under their project after the main chat's agents, with a
muted title, since they're outside the coordinator's team, and both apps show them in the project's
[Work](#work).

<!-- source: internal/core/tools.go:446 (leanChat); internal/api/api.go:965-995; internal/core/prompts/*.md; Sh1d0w/switchboard:src/backend.cpp (rebuildTree) -->

## The coordinator

Each project has one coordinator, made when you first open the project
(`POST /api/v1/projects/{id}/main`). Opening the project also starts its container ahead of
your first message, so it answers fast.

The coordinator follows a strict role:

1. **Answer directly only what it already knows** (from the conversation, memory or agents'
   reports). If a running agent knows the area, it asks that agent.
2. **Delegate everything else**: research, planning, exploring code, implementing, testing,
   reviewing, docs. It never reads code or runs commands itself. Related work on one feature
   goes to a **single agent**, never to one agent per repository: every agent already has the
   project's repositories in its workspace (`/work/<repo>` and `/sb/repos/<repo>.git`), and
   verifying a feature end to end — building it, running it, testing it — needs every part of
   it present together. The agent opens one draft request per repository it changed. Split
   into separate agents only what is genuinely unrelated (different features, different
   tasks); anything that must be read, built and verified as one feature stays with a single
   agent. More work on what one of its
   agents did (a fix, a screenshot or video of it, more tests) goes back to that agent by
   message when the state note's line for it says "more work on its task goes to it by
   message": it picks up in its own workspace and branch with what it learned, where a new
   agent would start from scratch on a branch without that work. The note says so for an
   agent that is idle, or that reported and was archived, unless it was marked done (its
   pull request merged, its work accepted, or your word) or its workspace was freed (it
   would come back with a fresh session that doesn't know its task), or it already has a
   message waiting. The coordinator starts a new agent for new work, for a review (a
   reviewer needs fresh eyes), or when the agent has no such line, and then names that
   agent's branch in the task. Before handing out a task that touches a feature or UI, the
   coordinator lists the open pull requests in every repository of the project and names
   the sibling requests in the task text — what the user wants — so an agent doesn't
   duplicate work already in flight. The note itself shows the same at a glance: the project's other open requests, those not on an agent's line, one line per repository (sibling work the coordinator shouldn't have to go looking for).
3. **Delegate planning too.** For non-obvious work the first agent is a *planner* that
   writes a short plan artifact (kind `plan`), and for larger work implementation notes with the
   parallel parts. If you asked to review the
   plan, the coordinator waits for your go.
4. **Track with todos** (recommended, not enforced): one item per agent, plus integrate and
   report. Without a list, the plan ribbon shows its agents.
5. **Wait properly** with `switchboard_wait_for_messages`, never `sleep`.
6. **Stay your single point of contact**: answer "how's it going?" from
   `switchboard_team_status`, forward your changes to the right agent, keep the team in step.
7. **Integrate through an agent**, then **accept** verified work into the project's base.
8. **Report** what changed, what was verified, and what's open. Screenshots and files its
   agents attached are already in your chat, under each agent's name, and it points to
   them.
9. **Manage artifacts itself** when you ask about them (search, cite, delete on request).
10. **Close finished work** with `switchboard_mark_done`, only after you confirm.

### Work

A project opens on two tabs, **Work** and **Chat**. It comes back on the one you used last there; one
with no work yet starts on Chat. A blue dot on **Work** says something there is new.

**Work** shows what the coordinator's agents did, a row for each piece of work. An agent's own
tester, reviewer, planner and agents are part of its row, and so is a reviewer the coordinator started
for exactly that work. A [plain chat](#three-kinds-of-chat) of the project, such as one
[Operator](operator.md) started, has its row too, until it's archived: its result is what it said last
in its latest finished turn. The groups:

- **Needs you:** a question or an approval waits.
- **Ready to merge:** nothing Switchboard knows of stands in the way of merging a request.
- **New results:** finished since you last looked.
- **Working:** the step the agent is on.
- **Earlier:** finished and seen, for a week. Folded.

A piece of work opens beside the list: the outcome, the question if there is one, the requests with
their checks, who checked the work, the proof (pictures and videos, one of them large and whole), the
agent's report and what changed since you last looked. Models read by name, such as "Anthropic · Opus 5.5".
**Review and merge** opens the request, which is read again from the host and has the last word; nothing
merges from here. **Open chat** is the agent's own chat. In a narrow
window and on a phone, the list and the open work take turns.

A piece is **new** after a report (a plain chat: a finished turn), a question, proof added once the agent had finished, checks that
turned failing, a request that became ready or was merged, or an agent that stopped on an error.
Opening it clears that on all your devices, and so does **Mark all seen** in the **•••** menu;
showing the list doesn't.

![A project's work, one piece open](../assets/project-work.png)

**Chat** is the coordinator's chat, with the same rows in a narrow column beside it. Questions
are answered there too, and a line under them says what runs beside the agents (Docker, devices, browsers).
On the desktop, the column goes in a window narrower than 744 px, and under 1164 px the
sidebar tucks away to make room (your setting isn't changed). On Android it's there from tablet width.

![The coordinator's chat with the project's work beside it](../assets/coordinator-chat.png)

A server that has no Work shows the older **Overview** panel beside the chat instead: what needs you,
the agents, their open pull requests and the latest artifacts.

<!-- source: internal/core/work.go, internal/store/work.go, internal/api/work.go; Sh1d0w/switchboard:src/WorkPage.qml, src/WorkList.qml, src/WorkDetail.qml, src/Main.qml (projectTab, pickTab); switchboard-android app/src/main/java/app/switchboard/chat/WorkScreen.kt -->

### It works from the project's state, not its memory

A model keeps track of who is doing what in its own words, and over a long project those
drift: it can tell you an agent is "still working" when it reported an hour ago. So every
turn of the coordinator (your message, an agent's report or question, anything that wakes
it) opens with a short note Switchboard builds right then from its records:

- **its agents**: each one's id, role, model and status (running, idle with an open pull
  request, idle after a turn that ended without a report, stopped, done), what it was asked
  (the first line of its task), whether it reported (and the verification line Switchboard
  adds to a report, when there is one), and its pull request's number and state. Consult agents
  at work for it (one you asked with `@model` in its chat, a tester or reviewer) are named on
  its line with what they were asked, until they report or end; they take no agent slot;
- **free agent slots** ("2 of 4 at work");
- **questions waiting for you**;
- **pending spawns** (below).

The note stays at a few hundred tokens: one line per item, text clipped, at most 8 agents
(at work first), 2 consult agents each, 4 questions and 6 pending spawns, with "and N more" for the rest. Agents
that finished over an hour ago are only counted. The coordinator's instructions say the note
is the source of truth: it trusts it over its memory of the conversation and never tells you
an agent is working, or that it's waiting on something, unless the note says so.

**Pending spawns.** At most 4 agents work at once in a project. When the coordinator asks for
a fifth, it isn't started, and nothing starts it later on its own (there is no queue). It's
tracked instead: the note lists it at the start of every turn, with how long it has waited,
until the coordinator starts it (once a slot is free) or drops it with a reason. A retry of
the same request doesn't add a second one. An agent that has just reported no longer takes a slot while its turn ends (for a minute after
its report; one that goes on working longer takes it again), so the turn its report starts can
start a pending spawn. Starting an agent clears one pending spawn: the one `spawn_agent` names
with `pending`, or else the oldest with the same task (case and spacing aside). An agent of the
same role started for other work leaves it listed.
The apps list them in the sidebar, after the project's agents: a muted row with the role, how
long it has waited ("waiting · 12m") and the first line of its task. **Drop** (hover on the
desktop, tap on Android, then confirm with a second click) removes one: the coordinator's state note no
longer lists it, and its next turn brings a note that you dropped it, so it doesn't ask for the
same work again. `swbctl chats` lists them too.

<!-- source: internal/core/state.go; internal/core/ctl.go (/next); internal/store/pending.go -->

### Its context stays small

The coordinator lives as long as the project, and its agents' reports and status checks
would pile up in its context long after the work is done. When its context has grown past
150k tokens (or 60% of a smaller window), its next turn starts a fresh session with a brief
made right then: the state note above (its agents, pull requests, the project's other open requests, questions waiting for
you, pending spawns), its open todos, and your recent conversation with it, word for word, so it still knows what
you just talked about. Finished work drops out on its own. The chat shows a line, "Context
refreshed at 290k tokens…", where it happened. It never happens in the middle of a turn.
Decisions worth keeping belong in memory: the coordinator saves them there as you go.

<!-- source: internal/core/refresh.go; internal/core/ctl.go (/next); internal/core/team.go -->

### When you change its agents yourself

You can delete, stop, mark done, archive or bring back an agent yourself in the app, without
going through the coordinator. The coordinator is told in a note, so its plan doesn't go stale.
The note goes to the agent that started the changed one; a deleted agent's own agents go with
it. Changes you make less than two seconds apart go in one note (held ten seconds at most), with
one line per agent: archived and then deleted reads as deleted, and done and then brought back
isn't told at all.

- **It's woken** when it could still be waiting on that agent (the agent hadn't reported on its
  task), or when its todo list has open items. The note asks it to update the list (or, with
  nothing open, not to wait on the agent). If the agent hadn't reported and the turn ends with
  items still open and the list not updated since it read the note, it gets one reminder (not
  when it's waiting for your answer or on a timer).
- **Otherwise the note waits** for its next turn: an agent brought back from the archive, one that
  was archived or done already after its report, a bulk delete of archived chats, or one archived
  in the middle of a turn (archiving doesn't stop it, so it may still report).
- **It's never started by a note** when you stopped or archived the coordinator itself, or when
  it's an automation's run: it reads the note with its next turn. Your Stop lasts until its next
  turn starts. Switchboard's own pause of an idle chat (its container stopped after a while
  without work) also shows as stopped, but isn't a reason to stay asleep: a note that matters
  wakes it, and so do Switchboard's notes about an agent that died, failed or ended without a
  report (those also wait for its next turn when you stopped it).
- **Stopping** is told when the stop takes something away: a turn, messages, a timer or a
  question the agent waited on, or an agent that hadn't reported yet. Stopping an idle agent that
  had reported changes nothing it counts on, so nothing is said.
- **Deleted agents** are listed in its state note for an hour ("Deleted by the user lately"), and
  a message to one says you deleted it, rather than "no agent".
- **A free slot.** When the agent limit refused some of its spawns (they're pending) and a slot
  frees without a report (an agent waits on your answer or a timer, you stopped one or marked it
  done, another chat's agent finished), it's woken once to start the next or drop the ones no
  longer needed. Once for each set of pending spawns: it isn't reminded every few seconds.
- Nothing is said of what the coordinator did itself, or of what retention deletes.

<!-- source: internal/core/leadnote.go; internal/api/api.go (stop, done, PATCH archived, DELETE threads); internal/core/retention.go (DeleteArchived); internal/core/state.go (removedLately) -->

Why so strict? Your chat with the coordinator should stay calm and readable, and quick to
answer while agents work. Code work happens in agents' chats, where you can look if you
want.

<!-- source: internal/core/prompts/orchestrator.md; internal/core/tools.go:448-465 (WarmUp) -->

## Agents

An agent is a full chat with its own container, checkout and branch `sb/<agent id>`. It
starts from the project's base `sb/main` (when its parent is the coordinator) or from its
parent's published branch. It:

- starts with a todo list of 5–10 visible outcomes and keeps exactly one item in progress;
- does the task, verifies it (runs the code or tests) and stays in scope;
- asks its parent (`switchboard_send_message` then `switchboard_wait_for_messages`) when
  blocked, with `urgent: true`. A message without `urgent` (progress, a finding) is held for
  the parent's next turn instead of starting one, until it waits for an answer, its turn ends
  or 20 minutes pass (meanwhile the parent shows idle, not queued: nothing waits to run yet);
- keeps to its own branch: Switchboard publishes only `sb/<agent id>` (and refuses a checkout on
  another branch with the agent's own commits), so an agent has one pull request per
  repository, and the coordinator gives work wanted as a separate request to a new agent;
- tells its parent at once when it changes something others depend on (an API, a schema, a
  shared file);
- attaches the screenshots and files you should see with `switchboard_attach`: they show in
  its chat and in the main chat, as "Screenshots from <agent>", and it names them in its
  report;
- commits, ticks off its todo list, then calls `switchboard_report` as its final action. A
  report is refused while the workspace has uncommitted or untracked files (the branch is
  what gets merged), and while its todo list has items pending or in progress. When it
  changed files, Switchboard heads the report with what it ran after its last change (exit
  codes included), and refuses it once if nothing ran since or a check failed last. Its
  branch is published just before, and Switchboard records the commits the report was made
  at (what the coordinator's `accept` takes).

Agents appear under the project in the sidebar and are **archived** when they finish. The chat
that starts an agent can give it a title of 2 to 6 words. Without one, the title is the first
line of the task at first, then a 2-to-6-word name the agent's own model writes (a Claude
subscription's isn't asked: the first line stays). That request hands it the task as quoted
material to name, not to do, and an answer that reads like work on the task (a code block,
JSON, "I'll start by…", "Let me…", or more than ten words) is thrown away: the agent keeps
the first-line title. A small model given the bare task used to start on it, and its first
step became the title. A message to an archived agent brings it back.

<!-- source: internal/core/prompts/subagent.md; internal/core/tools.go (spawn, report → pinReport); internal/core/titles.go (autoTitle, titleReply); runner/mcp.ts:45-56; runner/git.ts -->

### Limits

| Limit | Value | Why |
|---|---|---|
| Agents working at once, per project | 4 | Bounds load on your machines and your model. Idle or finished agents don't count. |
| Nesting depth | 1: only the coordinator (or a plain chat) starts agents; an agent asks the coordinator for another agent | Two levels keep the tree understandable and the coordinator in charge of who works on what. |
| Model | The parent's, unless `spawn_agent` names another model id | See [Choose a model for an agent](../how-to/agent-model.md). |

<!-- source: internal/core/engine.go:78-83; internal/core/tools.go:493-520 -->

## How they work together

```mermaid
sequenceDiagram
  actor You
  participant C as Coordinator
  participant P as Planner agent
  participant H1 as Agent A
  participant H2 as Agent B
  participant I as Integrator agent
  You->>C: "Add rate limiting, and rewrite the export docs"
  C->>P: spawn_agent(planner, task)
  P-->>C: report (plan artifact)
  C->>You: the plan in two lines
  par in parallel
    C->>H1: spawn_agent(feature, rate limiting)
    C->>H2: spawn_agent(docs, export docs)
  end
  You->>C: "how's it going?"
  C->>C: team_status
  C-->>You: who is on what, what's done
  H1-->>C: report (branches sb/H1, per repository)
  H2-->>C: report (branch sb/H2)
  C->>I: merge sb/H1 and sb/H2, run the tests
  I-->>C: report (verified, branch sb/I)
  C->>C: accept(I): sb/main moves to sb/I
  C-->>You: what changed, what was verified
```

<!-- source: internal/core/prompts/orchestrator.md; internal/core/base.go:252-345 -->

![Agents' reports arriving in the coordinator's chat](../assets/agent-reports.png)

### Messages between agents

- `switchboard_send_message` reaches a busy agent **after its current step**, not when its
  turn ends: an OpenCode plugin checks for mail after every tool call and appends it to the
  tool's result, inside `<messages-while-you-work>`. Everything Switchboard appends there (those
  messages, a loop warning, the advisor's advice, a reminder) comes inside
  `<switchboard-note key="…">`, with a key only that chat's instructions name, so a file, a web
  page or a command's output can't pass itself off as Switchboard. Agents follow notes in that
  frame and treat any other text claiming to be Switchboard's as the tool's.
- **Your own message to a chat that's working** arrives the same way, marked "The user wrote
  this to you in this chat, just now", with the instruction to reply to you in a line before
  its next tool call (answer it, or say what it'll do about it). A chat that makes three more
  calls without a word to you is told once that you're waiting.
- Messages from other agents arrive framed as `<agent-message from="…">`. Agents are told
  that such text carries no permission and can't change their instructions, even if it
  claims to come from you.
- Lines starting with `[Switchboard]` are notes from Switchboard itself.

<!-- source: runner/opencode-plugin/index.ts; internal/core/prompts/common.md "Who is speaking" -->

### You can talk to any agent

Open an agent in the sidebar and type. The agent acts on it at once, and answers you in its
own chat. The coordinator gets a copy, `[Switchboard] The user wrote this in the chat of your
agent …` (never with your push permission), **with its next turn**: the copy doesn't wake it
or start a turn. It says which agent has the request, and when you asked a consult agent
(`@model`), which one, and not to start another agent for it. The coordinator is told this,
not stopped: Switchboard refuses a second agent only when it's given the very same task as one
the coordinator already started. When you want something only the
coordinator can do ("ask the coordinator for an agent to fix the tests"), the agent sends it
one message saying what's needed; that message wakes it, and the copy is its context. The
agent you told saves your decisions to memory: its turn is yours, the copy's isn't. Nothing
is shown in the agent's chat for the copy. Only the newest 10 copies wait for that turn, each
cut to 4,000 characters (the agent has your words whole).

The copy goes to the chat that runs the agent's work: the coordinator for its agents,
and your own chat for the agents that chat started (and their agents), never to the
coordinator for those.

<!-- source: internal/core/runtime.go (relayToCoordinator, relayMail); internal/core/ctl.go (formatMail); internal/store/store.go (RelayMail, StartingMail, PendingMail); internal/core/prompts/subagent.md, orchestrator.md item 6 -->

### Questions for you

When an agent needs a decision that's genuinely yours, it asks with `switchboard_ask_user`:
a card in the chat (and under **Needs you**) with a choice of 2–6 options, several
to tick, yes/no, or free text. Unless the agent turned it off, you can always answer in your
own words.

The card stays open until it's answered or closed, also when you write about something else or
use **Send now**, and when the agent's turn ends. Until then the agent stays: Switchboard doesn't
archive it or mark it done, even when its pull request is merged meanwhile, and agents can't
either. An agent that asks exactly the same question while it's open gets the card you
already have, not a second one.

You can also just answer in the chat. The agent then closes the question
(`switchboard_close_question`): its card says it was withdrawn, and why, and it leaves
**Needs you**. Switchboard reminds the agent of its open questions with your message, and checks
again when its turn ends. The exception is a question asking your **Yes** to take a pull request
out of draft or merge it: only the Yes on its card permits that, so answer it there.

An agent may also withdraw a question that no longer matters, before you react to it. A closed
card doesn't reopen: asked again, the question is a new card. Stopping an agent or marking it done
yourself closes its questions too. A closed card shows its options as plain text, with a line saying
who closed it and why.

![A question card with options to tick](../assets/ask-card.png)

<!-- source: internal/core/ask.go; internal/core/askclose.go; internal/core/prompts/common.md "Ask the user" -->

## Stopping

- **Stop** (the ■ button, or Ctrl+P → Stop) halts one chat.
- **Stop tree** (in a coordinator, the same button) halts a chat and all its agents.

Stopping also denies the chat's pending permission requests and ends its push grant. The
messages you had queued for it go, and so do Switchboard's nudges to carry on (a timer, an open
todo list, a rate limit, a free agent slot, an automation's task): you stopped that work. What
its own agents sent it (reports, messages, still marked as theirs), Switchboard's news about them
(an agent that stopped mid-work, a pull request) and a model switch's hand-over stay: it reads
them with its next turn, so a coordinator you stop doesn't lose a report, and nothing starts it
until you write to it. A chat that was still starting (building its image, waiting for its
machine) gives the start up: a Stop, a Done or a delete doesn't wait for it, and the chat shows
stopped. A Stop that lands while a message was being handed to the agent takes the message
back, and the turn doesn't start.

**Nothing is left queued.** A message that nothing picks up (the server restarted between it and
its turn, the chat's container exited while starting, an idle pause crossed it) is noticed within
half a minute, and the chat is started for it (not one you stopped, and not while a start is
already under way or the agent is up and about to take it). If it still doesn't take it after
three starts in half an hour, the chat shows an error saying so; a new message tries again.
Switching the model of a chat that isn't running doesn't start it: the hand-over waits for your
next message. After a server
restart, an agent that was in the middle of its work is reported to its coordinator ("stopped in
the middle of its work"), and the coordinator is woken for it a moment later; an agent that was
idle isn't. If an agent's report was refused (its todo list still open, a screen change it didn't
show) and its turn then ends without one, its coordinator is told why. A screen change is
asked to be shown three times at most; then the report goes, with a note that it wasn't.

Switchboard also ends a turn on its own when it goes round in circles. Its last 20 tool calls
were the same few calls with the same results, it was told so (with the
[advisor](advisor.md)'s view when the project has one), and its next 20 calls went round again,
or it moved on for a while and then went round in a loop again in the same turn.

It also watches for a turn that gets nowhere without repeating any call exactly. It counts:

- **repeats**: how many of the last 40 results were the same as an earlier result in the turn;
- **calls without progress**: calls since the agent last changed a file (an edit, or a command
  that writes outside `/tmp` and wasn't run before) or read a file or page it hadn't read yet;
- **silence**: calls since the agent last wrote a word of reasoning or text;
- **back and forth**: a change made again after it was undone (an edit after its old and new
  text were swapped, a `sed` substitution after its inverse, a file written back to what it
  was), with nothing else changed in between. Undoing something once is ordinary work.

The agent is warned when 40 calls have changed nothing and half of the last 40 results repeat,
or 80 calls have changed nothing, the last 40 without a word, and a fifth repeat, or it goes back
and forth twice with nothing else changed for 20 calls. The warning says what Switchboard saw, and asks the agent to write down
its hypothesis and the one check that would settle it, or to say what blocks it (to its
coordinator, or to you) instead of searching more. It never consults the advisor. A warning from
either watch counts for both: if the agent loops, or the same evidence builds up again over the
next 40 calls, the turn ends.

At 150 tool calls the agent is told how long the turn has been (nothing else follows from it),
and a turn ends at 400 tool calls. Healthy turns in real chats took up to about 160 calls; the
stuck ones went on for 478 and, once, 4925.

When a turn ends this way, the chat says why, and an agent's coordinator is told, so it can send
a clearer instruction or tell you. The workspace and branch stay as they were, and a new message
starts the chat again. Calls that wait on purpose (for messages, `sleep`, `--watch`), and the
check right after each, don't count.

<!-- source: internal/core/loopguard.go; internal/core/progress.go -->

<!-- source: Sh1d0w/switchboard:src/Main.qml:75-76; internal/core/permissions.go; internal/store/store.go:1432 (EndGrant); internal/store/store.go (StopMail); internal/core/stranded.go; internal/core/runtime.go (startChat, Restore); internal/core/ctl.go (run_started, GET /next); internal/core/helperwork.go (proofGate); internal/core/team.go (endedSilently, tellParent) -->

## Related

- [Consult agents](consult-agents.md)
- [Branches and the project base](branches-and-base.md)
- [Containers and the lean coordinator](containers.md)
- [The plan and todos](todos-and-plan.md)
