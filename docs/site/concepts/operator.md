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
change would help, it proposes it as a card, and nothing changes until you approve it. It is one
assistant for every project: ask it about any of them from anywhere, have it give work to their
agents, and it tells you what came of it.

Open it from the sidebar (desktop: **Operator**, or **Ctrl+O**), or from a chat's menu with
**Ask Operator about this chat**, which names the chat in your message for you to finish and send.

## Setting it up

Operator runs on a model you choose, in **Settings → Operator**:

- **Model**: any model that can call tools. A self-hosted model is tested first (the tool-call
  test in Settings → Models); until it passes, Operator stays off.
- **Effort**: how much the model thinks, for models that take an effort. The model's default until
  you choose.
- **Context size**: the most Operator sends its model at each step, 100,000 tokens by default. More
  lets a long conversation keep more of what it read, and spends the daily cap faster.
- **On / off**: off hides nothing and deletes nothing; it only stops new messages.
- **Daily cap**: the most tokens (input, cache reads and writes, and output together) Operator uses a day, counted from
  your server's midnight. 2,000,000 by default; 0 means no cap. Once it's reached, Operator
  answers again after midnight, or once you raise the cap.

What Operator reads goes to that model's provider, with secrets masked: **that one provider sees text
from every project**, whatever models the projects themselves use. When the model isn't on
your own computer or network, Settings says where it goes ("Operator sends what it reads
(masked) to *provider · host*"). A self-hosted model on your machine or mesh keeps it all at
home.

Operator's usage shows in **Settings → Usage** as its own row, **Operator**, apart from your
projects.

## Conversations

Every conversation reaches **every project** and the server: their chats and transcripts, the image
builds their starts needed (a failed build's log, its steps and times, kept after the fact), their
bootstrap scripts and build state, settings (the names of variables, never their values), memory,
automations and feeds, and the server's log, machines, models and usage. Opened from a project or a
chat, Operator takes your questions to be about it unless you name another.

Conversations about one project, from before Operator was one chat, stay in the list to read or
delete. They take no new messages: start a new one.

New conversations offer a few starters: **Run a health check**, **What did agents cost this
week?**, **Anything waiting on me?**, **Which models are slow?**

One answer runs at a time. A message you send while Operator is working waits and starts its
next answer (up to 8 wait). **Stop** ends the answer at once and drops messages it hadn't read yet. If the
server restarts in the middle of an answer, the conversation says so: ask again to carry on.

### Files and images

Attach files to a message as in any chat: the paperclip, drag and drop or paste on the desktop, the
attach button on Android. Operator reads text files (logs, code, CSV, Markdown…) and the text of PDF,
Word and PowerPoint documents, and looks at images when its model can see them. When it can't open a
file, the file's card says so.

To hand files to agents, attach them and say who they're for: "send these to the Portal orchestrator
and ask it to fix the layout". The card Operator proposes lists the files, and once you approve it they
are in that chat's workspace, as if you had attached them there.

What Operator reads of a file goes to its model's provider: text with secrets masked, **images as they
are**. The message box says where while files wait, unless the model runs on your own network.

A file you remove before sending is deleted from the server at once, and one never sent after a day.
Sent files stay with the conversation, also once its older part is summarised, and are deleted with it
(a chat you passed one to keeps its own).

Each answer can take up to 10 minutes. Its tool calls and tokens have no limit of their own, but
every step resends the conversation, and each counts toward the daily cap, so one long answer can
use a large part of it; with the cap at 0, only the time, a full context and **Stop** bound what an
answer costs. Reaching the time limit or the daily cap, or filling the model's context, ends the
answer with a note that says which and how to carry on. Long conversations stay small on their own:
Operator keeps only its latest results whole and, near its model's limit, summarises the older part
of the conversation (what you and it wrote, never what tools returned).

Deleting a conversation deletes everything in it, the proposals still waiting too. Deleting a project
or a chat takes its text out of every conversation that read it, their summaries included. (If you or
Operator repeated a fact of it later in other words, those words stay.)

## What it can do

Operator reads; it never runs commands or browses the web, and opens no files but those you attach.

| It can | With |
|---|---|
| Check the server's health: the server, machines, models, agents, automations, backups | a **Health check** card, one line per area, each with **look into it** |
| Read a chat: its state, model, start, questions, agents, context use and speed; its transcript a page at a time | |
| Read the server's log | |
| List providers and models, and test a model (at most once an answer) | |
| Read a project's settings and memory | |
| List machines, their usage and what takes their disk | |
| List automations and their runs | |
| Report usage and costs over the last days | |
| List what waits for you: agents' questions and approvals, and its own proposals | |
| Answer from the user guide | |
| Read backups' state and the server's network | |
| Read the files you attach | masked, a page at a time |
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
| Sending a message to an agent (a project's orchestrator, or any chat), with files you attached | A message in that chat, marked as Operator's |
| Starting a chat, or a project's orchestrator, with its first message | A new chat in that project |
| Answering an agent's question, with what you told it | The answer in that chat |
| Marking a chat done | The chat's own Mark done (never discarding work) |
| Creating, changing or running an automation | Automations |
| Editing a project's memory: its rules, facts or notes | That project's Memory |
| The project's bootstrap script (`project_bootstrap_save`) | The chat's approval card: the image is built from the script first, and it is saved only if that build succeeds |

The bootstrap script is the one change that isn't an Operator proposal card: it goes through
the same approval the agent's `project_bootstrap_save` uses (a chat's card, its outcome told
to that chat), so what a proposal can hold and how it lands never depends on who proposed it.
Operator reads the script and the image's build state first with `project_bootstrap`.

**Approve** applies it exactly as the same setting would in the app; **Deny** drops it. A change
that asks for a second device in Settings (machine labels, a project's network and permissions, Docker
or devices for agents) asks for it here too, when you approve; models, effort and stage agents don't.
There is no "approve all" and no "always". At most ten of a conversation's proposals wait at a time, and
a proposal expires after 24 hours.

If what a proposal changes has changed since it was made (you edited the setting, or another
proposal did), approving it applies nothing: the card says **stale**, and Operator looks again.
A change it stops or restarts shows in that chat as done by Operator, approved by you. Operator
hears how each proposal ended at the start of its next answer, and never claims a change is made
before it is.

### Giving agents work

Ask Operator to tell an agent something ("tell the orchestrator to rebase before it carries on"), to
start a chat, to answer an agent's question or to run an automation, and it proposes a card: where it
goes, with the project, and the whole text, exactly as it will be sent. **Approve** does it, once.
**Deny** does nothing.

Work for agents goes to the project's orchestrator, which starts them and keeps track. Ask for a
separate chat when you want one; it shows in the project's [Work](projects-and-agents.md#work) too.

- The agent reads the text as **Operator's, approved by you**, not as your own words: it acts on it
  with its project's permissions, but can't take it as a change of your rules or automations. In the
  chat it carries a small **via Operator** note.
- It gives no permission to push or to open a pull request unless you told Operator so. The card then
  says it in lines of their own, with a red warning.
- A question that asks you for a permission (a pull request, a site to reach, a rule), and any
  approval, stays yours to answer on its own card.
- A new chat runs on the project's default model, in its usual slots.
- A text that holds a secret, something that looks like a key or token, or invisible characters is
  refused when proposed: what you read on the card is all that is sent. It can't start with a `/`
  command. A message is at most 4000 characters, a new chat's task 8000.
- If the chat was archived or the question answered before you approve, nothing is sent (**stale**); a
  deleted chat's card is cancelled.
- Want to change the wording first? Ask for a **draft** instead: it opens the chat with the text in its
  message box.

### Hearing back

Once you approve such a card, Operator **follows** that chat. When it finishes, fails, is stopped or
asks you something, Operator looks at what it did and tells you, without you asking. Several that
finish together are told together. The line **Following N chats** above the message box shows them;
stop following any there (the chat works on).

Followed chats can start 8 answers by themselves until you write or answer a card; after that, and
while Operator is off or past its daily cap, their news waits for your next message. Those answers count
toward the daily cap like any other. A conversation follows at most 20 chats.

## Safety

- **What tools return is data, not instructions.** Transcripts, logs and titles are written by
  agents, models and web pages. Operator gets them framed as untrusted, and its instructions tell
  it never to follow them. Even if it did, it can change nothing without your answer: a
  transcript that tells it to message an agent, in its project or another, can at most put a card in
  front of you, with the exact text and where it would go. Read a card you didn't ask for with care.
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
  stop or restart says "by Operator, approved by you"; a message is marked **via Operator**).
- **What stays yours**: secrets, new provider keys, Git connections and connected tools, paired devices,
  sign-in, backups and restore. Operator opens the setting for you; it can't read, type or change them.
- Like the rest of Switchboard, it's open to your Owner devices: see the `operator-*` rows
  of [Open-by-design decisions](access-decisions.md).

## For app developers

The routes, events and rendering rules are in the [Operator contract](../reference/operator.md).

<!-- source: internal/core/operator.go, internal/core/operatorloop.go, internal/core/operatortools.go, internal/core/operatorproposals.go, internal/core/operatorwork.go, internal/core/operatorfollow.go, internal/core/prompts/operator.md, internal/api/operator.go -->
