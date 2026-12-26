---
title: The tidy transcript and the debug view
description: How a chat folds the agent's steps into one line by default, and how to see every tool call and thought.
sidebar_position: 10
tags: [concepts, chat, app]
---

# The tidy transcript and the debug view

Agents take many small steps: read a file, search, run a command, edit, think. Showing each
one buries what matters. So the app shows a **tidy** transcript by default, and a **debug
view** when you want to see everything.

## The tidy transcript (default)

- Each run of steps between messages folds into **one line**. While the agent works, the
  line is live (a spinner and what it's doing now, with the elapsed time). When it's done,
  it becomes a short summary, for example
  `Read 1 file · 1 search · ran 1 command · edited 2 files · fetched 1 page · 1 more step · 7s`,
  or "Thought for 4s" when there were no tool calls.
- **The agent's narration joins that line.** Some agents (small models especially) write a
  line before almost every tool call: "pytest installed. Running the tests now." A short
  line like that, when the agent's next tool call follows it in the same turn, isn't shown as a message:
  the line of steps shows the newest one, dimmed, after its summary (or instead of the step
  while the agent works), and a click opens the line to every one of them, in order between
  the steps, where you can select and copy them. A turn of text, steps, text, steps becomes
  one line and its answer.
- **What stays a message:** the turn's answer (its last text), anything longer than about
  280 characters or with a list, heading, table, quote or code, a question, and a text right
  before a question for you, the agent's report or a new agent, which often says where things
  stand. When the agent's last line is followed only by more steps (a todo update, say), that
  line is its answer and stays a message. If you write while a command runs, the line before
  it stays a message too, as it is when you reopen the chat.
  The agent's report to its coordinator is a card, in markdown; a short closing line right
  after it ("Task complete — reported.") or after its question ("Asked — the question is
  above…") shows dimmed under that card. Nothing is lost: every word is in the opened line or under its card, and the debug
  view shows each text as a message.
- **Agents appear as cards** with their role, model, task, state and progress, instead of
  their individual steps.
- What matters stays visible in full: your messages, the agent's answers, artifact cards,
  attachments, questions, approvals, pushes and pull requests, memory saves, errors, warnings
  (such as a repository that couldn't be updated, so the chat may work from older commits), and
  "Context compacted" and "Context cleared" lines.
- When you write to a busy agent, your message reaches it after its current step, and your
  bubble then says **Reached the agent mid-task** (in both views; the mark isn't kept after a
  reload).

![The tidy transcript: one line of steps, then agent cards and results](../assets/transcript-tidy.png)

<!-- source: Sh1d0w/switchboard:src/MessageDelegate.qml (workC: caption, opened log); Sh1d0w/switchboard:src/chatmodel.cpp (narration, decideText, foldText, settleTurn); Sh1d0w/switchboard:src/ChatSettingsPane.qml:37-53; Sh1d0w/switchboard:src/chatmodel.cpp (interjected, warning); internal/core/ctl.go (POST /interject); internal/core/upstream.go (refreshUpstream) -->

## The debug view

Turn on **Settings → Chat → Show every tool call and thought**. Every step then shows on
its own line, with an icon for its kind (file, search, command, edit, web, Switchboard tool),
a ✓ or ✕, and a chevron to expand its input and output. Thinking shows as a collapsed
"Thought" line.

![The debug view of the same chat: every tool call](../assets/transcript-debug.png)

*Demo data from before the coordinator went lean: here the main chat reads a file and pushes
its own branch; today an agent does both.*
<!-- screenshot needed: tidy and debug views of a lean coordinator with agent cards (no own steps or branch) -->

![Settings → Chat: the debug view switch](../assets/settings-chat-debug.png)

The setting is kept by the app on this computer, not on the server: another device can
show the tidy view of the same chat.

<!-- source: Sh1d0w/switchboard:src/ChatSettingsPane.qml:37-53; Sh1d0w/switchboard:src/backend.cpp:59-71 (QSettings chat/showDetails) -->

## Code and copying

Answers are split into prose and **code blocks**. Each block shows its language and a
**copy** button and is highlighted to match your theme. Long lines wrap inside the block, so
it never scrolls sideways: between words where they can, and anywhere in a long URL, path or
token. The code's own lines and indentation stay as written, and **Copy** gives you the code
exactly, tabs included, without the wrapping (on the desktop a selection does too; on Android a
selection gives a tab as the spaces it shows). A block that takes more than 20 lines as it
shows, wrapped lines counted (so one very long line too), folds to its first 20 with
**Show all**, also while it's still streaming; folding stays as you left it while you scroll.
A line over 2000 characters shows its first 2000 and how many more there are; **Copy** still
gives all of it. Every message, yours and the agent's, has a copy button on hover.

<!-- source: Sh1d0w/switchboard:src/RichMessage.qml; Sh1d0w/switchboard:src/CodeBlock.qml:4-50; Sh1d0w/switchboard:src/CodeState.qml:4-6; Sh1d0w/switchboard:src/CopyButton.qml:4-6 -->
<!-- screenshot needed: an answer with a folded code block, its language label, copy button and "Show all" -->

## Other things in the chat

| You see | What it is |
|---|---|
| Status pill in the header | How the chat stands: Working, Idle, Stopped… (desktop: hover it for what it's doing; Android: tap it) |
| The branch | The chat's branch, `sb/<chat id>`: in the header's **•••** menu (desktop) or **•••** sheet (Android), under **Where it runs** |
| "58 tok/s" | The last answer's tokens per second; hover it (desktop) or tap it (Android) for context used / the model's context size, where it goes, time to first token and compactions, then how long ago the chat started and the tokens each model used in it, its agents included (hover or tap a model for what they were and their cost). In the coordinator's chat on Android: **Context, time and tokens** in the chat sheet |
| **•••** in the header | The views (Pull requests, Artifacts, Memory, Skills, Connected tools), this chat's routes (Project settings, Timers, Stop, Mark done, End) and where it runs; the desktop's rows carry their keys; on Android these are in the chat sheet, from the header's Chat details button |
| "Context compacted at N tokens" | The agent summarised the conversation to stay within the model's context; expand to read the summary |
| "Context cleared: the agent starts afresh from here" | You ran `/clear`: the agent's context begins again at this line, and so does the chat shown (the earlier conversation stays on the server as the record, not on screen) |
| "Switched model" | The chat moved to another model, with a hand-off brief |
| A dimmed bubble with "Queued" | You wrote while the agent works: it reads your message when its current step ends. **Send now** (or Ctrl+Enter as you send) stops that step so it reads it at once |
| "Interrupted: the agent reads your message now" | You used Send now: the agent's step was stopped and your message starts its next turn |
| "Your message reaches the agent when its command ends: …" | You used Send now while the agent ran a command (a build, a test run): the command goes on, and the agent reads your message with its result. **Interrupt anyway** stops it now |
| "The model couldn't be reached (…). This chat waits for it…" | The chat's model was down: the chat shows "Waiting for the model" and carries on by itself when the model answers again (the server checks every 30 s at first, then up to every 5 min). Nothing to do; Stop ends the wait |
| "Running bin/test · 2m 10s" under the transcript | The agent runs a command, for that long: a long build is working, not stuck. Its last output lines show under it when the agent streams them |

<!-- source: Sh1d0w/switchboard:src/ContextGauge.qml; Sh1d0w/switchboard:src/ChatPane.qml:114-410; Sh1d0w/switchboard:src/OverflowMenu.qml; docs/STATUS.md "Context and compaction" -->

The exact folding rules, for anyone building another client, are in the
[client contract](../reference/client-contract.md).
