---
title: Automations
description: Agents that start on their own on a timetable (hourly, daily, weekly, once, or any cron), as an agent under the coordinator or in a chat of their own.
order: 15
sidebar_position: 15
tags: [concepts, automations]
---

# Automations

An **automation** starts an agent with your instructions on a timetable: a nightly
dependency check, a Monday changelog, an hourly issue triage, a one-off reminder on Friday at
16:00. Each time it comes due, Switchboard starts a **run**. A run is an ordinary chat in
its own container, so it has everything a chat you start yourself has: the project's
image, memory, skills, secrets and network rules. It starts fresh every time, with only the
instructions you wrote plus the project's memory and skills.

Automations used to be called *scheduled runs* and lived in the project settings. Those
rows became automations unchanged (see [Migration](#migration)).

<!-- source: internal/core/automations.go (package comment), internal/store/automations.go -->

## What an automation is

| Field | Meaning |
|---|---|
| Name | Shown in lists, chat titles (`<Name> · Nov 28 09:00`) and notifications. |
| Instructions | The text each run starts with. Write it self-contained. |
| Project | Where it runs. Fixed once it exists (duplicate it to copy it elsewhere). |
| Model | The project's default, or a model you pick. |
| Repositories | All of the project's (including ones added later), or a subset. |
| When | A timetable: **Once** (a date and time), Hourly, Daily, Weekdays, Weekly, Monthly, or **Cron** (any five-field expression). |
| Time zone | An IANA zone (`Europe/Berlin`). The timetable is read in it, daylight saving included. |
| Run as | **Agent under the coordinator** (default) or **Own chat**. |
| Notify | Never · Only when it needs me (default) · Every time it finishes. |
| After the run | Archive when it finishes (default) · Keep it open until I mark it done. |
| Allow push / Allow PR | Off by default. Only you can switch them on. |
| May use 'Ask' tools without asking | Off by default. Only you can switch it on. See [Connected tools in a run](#connected-tools-in-a-run). |
| On / Paused | Paused automations never start on their own; you can still run them by hand. |

## Timetables

The presets are cron expressions of a recognisable shape, so any automation can be shown
and edited as a preset when it fits one, and as cron otherwise.

| Preset | Example | Cron |
|---|---|---|
| Once | 1 Dec 2026, 09:30 | (none: a moment) |
| Hourly | every 4 hours at :30 | `30 */4 * * *` |
| Daily | 03:05 | `5 3 * * *` |
| Weekdays | 09:00 | `0 9 * * 1-5` |
| Weekly | Sun, Wed, Fri at 18:15 | `15 18 * * 0,3,5` |
| Monthly | day 31 at 06:00 | `0 6 31 * *` (months without day 31 are skipped) |
| Cron | first Monday-or-1st-7th at 09:00 | `0 9 1-7 * 1` |

Cron fields are `minute hour day month weekday`, with `*`, numbers, `a-b` ranges, `/n`
steps and comma lists; Sunday is `0` or `7`. When both day fields are restricted, a day
matching either one runs (as in cron).

- **Time zones and daylight saving.** A time that doesn't exist on the day the clocks go
  forward (02:30 in New York on 8 March 2026) doesn't run that day; a time in the hour the
  clocks go back over (01:30 on 1 November 2026) runs once, not twice; a daily 09:00 stays at
  09:00 local time across either change.
- **At most every 15 minutes.** A timetable that would start runs closer together than 15
  minutes is refused, whatever its shape (`*/5 * * * *` and `0,5 * * * *` alike).
- **Missed times.** If the server was off when an automation came due, it runs once when
  the server starts, not once per missed time. Changing the timetable or switching it on
  counts from that moment: no catch-up runs for times under the old timetable.
- **Once** runs at its moment (or as soon as the server is up after it) and then switches
  itself off. It can't be switched back on without a new time in the future.

<!-- source: internal/core/timetable.go (checkTimetable, presetOf, describeTimetable), internal/core/cron.go, internal/core/automations.go (dueAutomations) -->

## How a run works

**Agent under the coordinator.** The run is an agent of the project's main chat (the
coordinator), started with the instructions as its task. The coordinator's transcript shows
"*Name* started" with a link to the run. The agent reports to the coordinator when it
finishes, as any agent does.

**Own chat.** The run is a standalone chat in the project, shown in the sidebar with a
calendar-clock icon. The coordinator isn't involved. The instructions appear as your
message (you wrote them), but the turn they start isn't yours: see
[Safety](#safety).

**Repositories.** With a subset chosen, the run's container sees only those repositories:
only their mirrors are mounted, and only they are checked out under `/work`. If every
chosen repository has since been removed from the project, the run can't start (it never
falls back to all of them).

**Overlap.** If an automation comes due while any run of it is still starting or running,
that time is recorded as **skipped**; skips in a row share one history row ("Skipped ×3").
**Run now** always starts a run.

**Couldn't start.** When a run can't start for now (the project's agent limit reached), it's
recorded as *couldn't start* and retried every 5 minutes until it starts. When it can't start
until you change something (its repositories or model are gone, the project has no default
model), it isn't retried: it tries again at its next time. Either way you're told once, in
the inbox. A run whose chat hasn't begun working 35 minutes after it was made (a project
image's first build can take up to half an hour) is recorded as *couldn't start* too.

### Run history

Each automation keeps its newest **50 runs**: when, trigger (*scheduled* or *run now*),
status and the run's chat. Deleting an automation deletes its history (the runs' chats
stay); deleting a project deletes both.

| Status | Meaning |
|---|---|
| starting | Its chat is being made and its container started. |
| running | Its agent is working. |
| done | Its agent finished: an agent when it reports; an own-chat run when its turn ends with none of its own agents still working. |
| needs you | It asked a question or is waiting for an approval. When you answer and it then finishes, it shows *needed you · answered*. |
| error | Its chat stopped with an error. |
| stopped | It was stopped, or its chat deleted. |
| skipped | It came due while the previous run was still going. |
| couldn't start | It couldn't start; retried (the count of tries is kept). |

### Notifications and the archive

- **Notify.** *Only when it needs me* tells you when a run needs you, failed, was stopped, or
  couldn't start; *Every time* also tells you about runs that finished fine. You're told
  with a toast and the red badge on the sidebar's Automations row; a run that couldn't
  start also goes in the inbox.
- **After the run.** *Archive* moves a finished run's chat to the project's archive.
  *Keep it open* leaves it in the sidebar until you mark it done. A run that **needs you is
  never archived**.

<!-- source: internal/core/automations.go (runStatus, statusChanged, keepRunOpen, runDue, automationNotice) -->

## Pushes and pull requests

A run can push its own branch, or push and open a pull request, only when you switched on
**Allow push** or **Allow PR** for its automation. That works like the push and PR chips on
your own message, for the run's own branch only, and only while the run is going (not for
whatever happens in its chat later). It's read live: switching it off holds at once, even
for a run already going. Without them, a run that tries to push asks you to
approve, as any chat does. Agents can't switch these on.

<!-- source: internal/core/automations.go (automationGrant), internal/core/tools.go (gitAction) -->

## Connected tools in a run

A run can use the project's [connected tools](connected-tools.md) like any chat. Tools set
to **Allow** run at once. A tool set to **Ask** waits for your approval, so the run shows as
**needs you** until you answer, which doesn't suit a run at 03:00.

**May use 'Ask' tools without asking** (in the editor's **Permissions**, beside Allow push and
Allow PR) lets the automation's runs call **Ask** tools without waiting for you:

- It's **off by default**, and only you can switch it on, in the app, `swbctl` or the API.
  An agent's proposal can't set it: the proposal card says "Push, pull requests and 'Ask'
  tools stay off: only you can allow them."
- It holds **only while a run is going**, for the run's own chat and the agents it starts,
  and it's read at each call: switching it off holds from the next call.
- **Off** tools stay off, and in an **Ask me first** project every call still asks.
- Each call it lets through is logged as *automation* in the project's Activity, and shows in
  the run's chat as a line ending "ran without asking: this automation may". The agent's
  result starts with "[Ran without asking: this automation may use 'Ask' tools]".
- The editor shows the switch when the project has connected tools switched on (or when it's
  already on). The automations list marks such an automation with a plug icon.

Use it only for instructions you trust to run unattended: a run that reads something hostile
(an issue's text, say) could be steered into a write you'd have declined. See
[Security model → Worth knowing](security-model.md#worth-knowing).

<!-- source: internal/core/mcp.go (mcpAutomationMay); internal/core/automation_tools.go (allow_mcp_ask ignored in proposals); Sh1d0w/switchboard:src/AutomationEditor.qml -->

## Asking an agent

The coordinator and your own standalone chats can list, propose, pause and delete
automations when you ask them to ("every weekday at 9, summarise yesterday's merged PRs").

| What the agent does | What it needs |
|---|---|
| List automations | Nothing. |
| Create one; change what one does or when; switch one on | A turn **your own message** started, **and** your approval of the exact proposal. |
| Pause or delete one | A turn your own message started. Happens at once; the chat shows it with **Resume** / **Restore**. |
| Allow push / Allow PR, May use 'Ask' tools without asking | Never: only you can set these. |

The approval card shows exactly what will be saved: name and project, the timetable in
words with the time zone and next runs, repositories, model, mode, notify, the full
instructions, and for a change every changed field as old → new. You can **Approve**,
**Decline**, or **Review in editor**, which opens the proposal as an unsaved draft in the
Automations screen; saving your own version declines the agent's proposal and tells it so.
A proposal is bound to the revision the agent saw: if the automation changed since
(including being paused or switched on), approving saves nothing and the agent is told to look
again. Approving a change saves only the fields the card lists; everything else, the on/off
switch included, stays as it is unless the agent proposed changing it. An agent may have at most 3 proposals
waiting per chat.

## Safety

Automations run with nobody watching, so who can change them is narrow:

- The automation tools are offered only to the coordinator and your standalone chats.
  Agents never have them, and neither does any chat an automation started, even when you
  later write in it.
- A run's turn is never "the user's turn": its instructions travel as a system message, so
  it gets none of the permissions your own messages give (such as deleting artifacts or
  proposing automations).
- Pushes and PRs come only from the toggles you set, and so do connected tool calls that
  run without asking.
- Names, instructions and reasons an agent wrote are shown as plain text.

<!-- source: internal/core/automation_tools.go (automationToolsFor, automationTool, toolAutomationSave, applyProposal) -->

## Migration

Scheduled runs from before became automations with the settings that keep them working as
they did: run as an agent, in the server's time zone (shown as *Server time*), on every
repository, notify when they need you, archive when done, no push or PR. The
`/projects/{id}/schedules` routes and `swbctl schedule` still work. The first time the
Automations screen shows such a row, it says "Scheduled runs now live here."

**Restoring a backup** pauses every automation (the server the backup came from may still
run them) and ends the runs that were going; each project with automations that were on gets
a notice in the inbox. Switch them back on when the restored server is the one to keep.

**Pausing** always works, even for an automation whose repositories or model are gone, and a
one-off that already ran can still be renamed and edited; giving it a new time arms it again.

## See also

- [Set up an automation](../how-to/automations.md)
- [Feature inventory: AUTO](../reference/features.md#auto-automations)
