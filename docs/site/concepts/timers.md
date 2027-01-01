---
title: Timers and wake-ups
description: How agents wait for things without stalling: what wakes them by itself, and timers they set for what Switchboard can't see.
sidebar_position: 9.5
tags: [concepts, agents, timers]
---

# Timers and wake-ups

An agent that ends its turn waiting for something has to be woken when it's there, or it sits
idle until you ask. Switchboard wakes agents in two ways, and never with a heartbeat: nothing
wakes a chat that isn't waiting for something.

## What wakes an agent by itself

Whatever Switchboard itself knows about starts the agent's next turn, a success as much as a
failure:

- the outcome of its approval cards: a push or pull request, a connected tool's call, a
  skill, an automation, and a bootstrap script (once its image is built, or fails to build);
- its pull request: checks failing or passing on its latest commit, merge conflicts, new
  reviews or comments, merged or closed ([Pull requests](pull-requests.md));
- its agents' reports and messages, your messages, and the answers to its questions.

A coordinator hears a one-line summary of its agents' approval outcomes: at once for a
decline or a failure, otherwise with the agent's own report.

## Timers: for what Switchboard can't see

For anything else (a deploy on another system, a job somewhere else, a page that should
change) an agent sets a **timer** with `set_timer`, a note of what to check, and ends its
turn. When the timer is due, a message with the note starts its next turn. A timer fires once
or repeats; the agent cancels it with `cancel_timer` as soon as it no longer needs it.
Every agent is told so: it never ends a turn promising to check back without a timer, since
nothing else would wake it.

| Limit | |
|---|---|
| First fire | 1 minute to 24 hours from now |
| Repeating | at least 5 minutes apart, at most 12 fires, for 24 hours at most |
| Per chat | at most 3 timers |

A longer or regular job (a nightly check) is an [automation](automations.md), which you
set up and approve. A wait of a few minutes on something in the agent's own container (a
build, a server coming up) is `wait_for`, inside its turn.

What happens to a timer:

- **It fires:** a message starts the chat's turn (a stopped container starts again). If the
  chat hasn't taken the previous fire's message yet, the next one isn't added: the same news
  waits once. A repeating timer counts from the fire, so a server restart doesn't make it
  fire several times at once.
- **It goes with its chat:** you stop the chat, it's finished or archived, or it's deleted
  (or its project is): its timers are removed and never fire. A timer never brings a
  finished chat back.
- **You cancel it:** the chat header shows a timers chip (desktop and Android) with the next
  one's time; cancel any of them there. When the header is narrow the chip leaves
  it, and the header's **•••** menu (Android: **•••** sheet) has a **Timers** row (with how many) that opens the same
  list. The agent hears of it with its next turn, or at once
  when that was the last timer it waited on, so it decides what's next instead of sitting
  idle.
- **Not everywhere:** a chat an automation started and its agents have no timers (the
  automation decides when its run ends), nor does a memory tidy. A restored backup has no
  timers: it wakes no chat by itself.

A coordinator's state note shows an agent waiting on a timer ("idle, waiting on its timer …
in 12m"), and an agent waiting on one isn't reported as having ended its turn without a word,
nor nudged about its open todos: it's waiting on purpose. (One thing wakes a chat that set no timer:
a coordinator whose [todo list](todos-and-plan.md#a-coordinators-list-is-checked-against-the-records)
a new fact contradicts.)

<!-- source: internal/core/timers.go, internal/core/prompts/common.md (Check back later), internal/core/outcome.go, internal/core/pulls.go, internal/store/timers.go -->
