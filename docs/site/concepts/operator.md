---
title: Operator
description: The assistant built into the server. Ask it why an agent is stuck, what something costs or what a setting does; it reads the server for you and proposes changes you approve.
sidebar_position: 7.6
tags: [concepts, operator, models]
---

# Operator

Operator is an assistant built into your Switchboard server. It isn't an agent: it doesn't work
on your code. It helps you run Switchboard itself. Ask it things like:

- "Why is the booking agent stuck?"
- "What did agents cost this week?"
- "Anything waiting on me?"
- "Which models are slow?"
- "How do I add a machine?"

It looks before it answers: it reads chats' records and transcripts, the server's log, your
models, machines, automations, usage and backups, and Switchboard's own user guide. When a
change would help, it proposes it as a card, and nothing changes until you approve it.

Open it from the sidebar (desktop: **Operator**, or **Ctrl+O**), or from a chat's menu with
**Ask Operator about this chat**.

## Setting it up

Operator runs on a model you choose, in **Settings → Operator**:

- **Model**: any model that can call tools. A self-hosted model is tested first (the tool-call
  test in Settings → Models); until it passes, Operator stays off.
- **On / off**: off hides nothing and deletes nothing; it only stops new messages.
- **Daily cap**: the most tokens (input, cache reads and writes, and output together) Operator uses a day, counted from
  your server's midnight. 2,000,000 by default; 0 means no cap. Once it's reached, Operator
  answers again after midnight, or once you raise the cap.

What Operator reads goes to that model's provider, with secrets masked. When the model isn't on
your own computer or network, Settings says where it goes ("Operator sends what it reads
(masked) to *provider · host*"). A self-hosted model on your machine or mesh keeps it all at
home.

Operator's usage shows in **Settings → Usage** as its own row, **Operator**, apart from your
projects.

## Conversations

Each conversation is about **one project**, or about **the server** (settings, machines,
models, providers, health and usage).

- A **project** conversation reads that project's chats and transcripts, the image builds their
  starts needed (a failed build's log, its steps and times, kept after the fact), the project's
  bootstrap script and its build state, its settings (the names of its variables, never their
  values), its memory, automations and feed, and the server-wide views. It refuses other
  projects: for those, open a conversation there.
- A **server** conversation sees every project's chats by title and state, their build logs, and
  the server's log, but reads no transcript, memory or feed item.

New conversations offer a few starters: **Run a health check**, **What did agents cost this
week?**, **Anything waiting on me?**, **Which models are slow?**

One answer runs at a time. A message you send while Operator is working waits and starts its
next answer (up to 8 wait). **Stop** ends the answer at once and drops messages it hadn't read yet. If the
server restarts in the middle of an answer, the conversation says so: ask again to carry on.

Each answer can take up to 10 minutes. Its tool calls and tokens have no limit of their own, but
every step resends the conversation, and each counts toward the daily cap, so one long answer can
use a large part of it; with the cap at 0, only the time, a full context and **Stop** bound what an
answer costs.
Reaching the time limit or the daily cap, or filling the model's context, ends the answer with a
note that says which and how to carry on. Long conversations stay small on their own: Operator
keeps only its latest results whole and, near its model's limit, summarises the older part of the
conversation (what you and it wrote, never what tools returned).

Deleting a conversation deletes everything in it, the proposals still waiting too.

## What it can do

Operator reads; it never runs commands, opens files or browses the web.

| It can | With |
|---|---|
| Check the server's health: the server, machines, models, agents, automations, backups | a **Health check** card, one line per area, each with **look into it** |
| Read a chat: its state, model, start, questions, agents, context use and speed; its transcript a page at a time | project conversations (transcripts) |
| Read the server's log | server conversations |
| List providers and models, and test a model (at most once an answer) | |
| Read a project's settings and memory | project conversations (memory) |
| List machines, their usage and what takes their disk | |
| List automations and their runs | |
| Report usage and costs over the last days | |
| List what waits for you: agents' questions and approvals, and its own proposals | |
| Answer from the user guide | |
| Read backups' state and the server's network | |
| Read a project's feed, post a short note to it (at most 3 an answer), dismiss its own notes | |

Operator's feed notes are ordinary feed items marked **Operator**. They're plain text: no links
of any kind. **Undo** on the post's card dismisses it.

Operator links you to where you act: buttons that open a chat, a setting, a project's section,
a machine or an automation inside the app. It can also open a chat with a suggested message in
its box (**draft**), for you to read, edit and send yourself. Any other link it writes shows as
plain text, never clickable.

## Proposals

When a change would help, Operator proposes it as a card. The card is the server's, written from
the change itself: what it changes (shown as a diff, before in red, after in green), what that
does, and a red line when the change sends a project's data somewhere new (a model or stage agent on
a provider outside your network). Operator's own words are one line at the bottom.

Operator can propose:

| Change | Applies as |
|---|---|
| A model's display name, prices or context size | Settings → Models |
| A project's models (default, agents', fallback), default effort, the agent model's effort, stage agents, Docker or Android for agents, machine labels | Project settings |
| Tighter project permissions: Ask instead of Auto, a stricter network, fewer allowed domains | Project settings (only ever stricter) |
| A machine's capacity or image cache | Settings → Machines |
| Turning an automation off | Automations |
| Stopping a chat (and its agents), restarting it, or retrying a start that failed | The chat's own Stop, and a fresh start |
| Sending a message to an agent (a project's orchestrator, or any chat) | Your own message in that chat |
| The project's bootstrap script (`project_bootstrap_save`) | The chat's approval card: the image is built from the script first, and it is saved only if that build succeeds |

A project conversation proposes changes to its own project: its settings, automations and
chats. Models and machines are shared by every project, so
Operator proposes those from a **server** conversation only.

The bootstrap script is the one change that isn't an Operator proposal card: it goes through
the same approval the agent's `project_bootstrap_save` uses (a chat's card, its outcome told
to that chat), so what a proposal can hold and how it lands never depends on who proposed it.
Operator reads the script and the image's build state first with `project_bootstrap`.

**Approve** applies it exactly as the same setting would in the app; **Deny** drops it. There is
no "approve all" and no "always". At most two of a conversation's proposals wait at a time, and
a proposal expires after 24 hours.

If what a proposal changes has changed since it was made (you edited the setting, or another
proposal did), approving it applies nothing: the card says **stale**, and Operator looks again.
A change it stops or restarts shows in that chat as done by Operator, approved by you. Operator
hears how each proposal ended at the start of its next answer, and never claims a change is made
before it is.

### Messages to agents

Ask Operator to tell an agent something ("tell the orchestrator to rebase before it carries
on") and it proposes a **Send a message** card: the chat it goes to, with its project, and the
whole message, exactly as it will be sent. **Approve** sends it as your own message: the agent
reads it and acts on it with its project's permissions, as if you had typed it there. In the
chat it carries a small **via Operator** note. **Deny** sends nothing.

- Operator never messages an agent on its own, and it starts no agents: only your Approve sends
  the message, once.
- The message gives no extra permission (nothing to push or open a pull request beyond what the
  project allows), carries no files, and can't start with a `/` command.
- A message that holds a secret, something that looks like a key or token, or invisible
  characters is refused when proposed: what you read on the card is all that is sent.
- At most 4000 characters. A message to an archived chat isn't proposed, and if the chat was
  archived before you approve, nothing is sent (**stale**); a deleted chat's card is cancelled.
- The card says how it reaches the agent: it starts the chat's next turn, waits for the agent's
  current step, or waits until the chat's machine is back.
- Want to change the wording first? Ask for a **draft** instead: it opens the chat with the text
  in its message box.

## Safety

- **What tools return is data, not instructions.** Transcripts, logs and titles are written by
  agents, models and web pages. Operator gets them framed as untrusted, and its instructions tell
  it never to follow them. Even if it did, it can change nothing without your answer: a
  transcript that tells it to message an agent can at most put a card in front of you, with
  the exact text and where it would go.
- **Secrets are masked** before anything reaches its model or its conversation: every project's
  secrets, every credential the server holds, and anything that looks like a key or token, even
  one you paste into a message. A conversation is masked again each time it is sent, so a secret
  you save later is masked in what Operator had already read. What a model thought (its
  reasoning) is masked too, and goes back only to the model that wrote it: after you choose
  another model, the conversation carries on from its words and results alone.
- **It is separate from your chats.** Operator's conversations have their own records and stream.
  No agent can reach it, read it or message it, and nothing of its conversations appears in
  your chats, Needs you or a project's events. What it leaves in a project is what you asked
  for or approved: its feed notes, and in a chat the changes and messages you approved (a
  stop or restart says "by Operator, approved by you"; a message is yours, marked
  **via Operator**).
- Like the rest of Switchboard, it's open to whoever reaches your server: see the `operator-*` rows
  of [Open-by-design decisions](access-decisions.md).

## For app developers

The routes, events and rendering rules are in the [Operator contract](../reference/operator.md).

<!-- source: internal/core/operator.go, internal/core/operatorloop.go, internal/core/operatortools.go, internal/core/operatorproposals.go, internal/core/prompts/operator.md, internal/api/operator.go -->
