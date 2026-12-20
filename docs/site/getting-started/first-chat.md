---
title: Your first chat
description: Talk to the project's coordinator, watch agents work, give push permission, and finish the job.
sidebar_position: 4
tags: [getting-started, chats]
---

# Your first chat

Opening a project starts its **coordinator**, the project's main chat. It has no checkout,
so its container is up in under a second and it answers quickly. It plans, starts agents
and reports; the agents do the code work.

![A new project's chat with suggestions](../assets/new-project-chat.png)

<!-- source: internal/core/prompts/orchestrator.md; internal/core/prompts/workspace-lean.md; internal/api/api.go:650-658 (POST /projects/{id}/main warms the coordinator) -->

## 1. Ask for something

Type a task and press **Enter** (Shift+Enter for a new line), or click a suggestion. Try:

> Add a `Div` function to the calc module, with table-driven tests.

What you'll see:

- The **status pill** beside the title says how the chat stands (Working, Idle…); hover it
  on the desktop (tap it on Android) for what it's doing right now.
- The coordinator writes a **plan** as a todo list. It appears in the plan ribbon above the
  composer and ticks off live.
- It starts **agents**. Each shows as a card in the chat with its role, model, task and
  progress, and under the project in the sidebar.
- When an agent finishes it **reports back**; the report appears in the coordinator's chat.

![Two agents working, shown as cards in the coordinator's chat](../assets/agents-working.png)

While the agent works you can keep typing: your message is "delivered after the current
step", not when the whole turn ends.

<!-- source: internal/core/prompts/orchestrator.md:16-40; runner/opencode-plugin/index.ts; Sh1d0w/switchboard:src/MessageDelegate.qml -->

## 2. Look inside an agent

Click an agent in the sidebar to open its chat. It has its own container and its own
branch, `sb/<agent id>`. You can talk to it directly; the coordinator learns what you told it
with its next turn, and the agent asks it for anything only it can do.

Under the chat's header, the **dock** shows a pill for each of the chat's views, with its
state. Click one to open that view large over the window; Esc, a click outside or its key
again closes it, and another view switches to that one. The first two are this chat's
work, the rest the project's:

- **Changes** (Ctrl+P → Changes): what this chat committed on its branch, per repository and file;
  the pill shows how many files and lines; it opens with the files beside the diff, to read
  and review it. The coordinator changes no code, so it has no Changes.
- **Pull request** (Ctrl+P → Pull requests): the request this chat opened, its number and how it stands
  (a draft, failing checks, a conflict). In the coordinator: its agents' open requests only.
- **Artifacts** (Ctrl+P → Artifacts): documents agents wrote, such as plans and reports.
- **Memory** (Ctrl+P → Memory): the project's memory files.
- **Skills** (Ctrl+P → Skills): the project's skills, to run with `/name`.
- **Tools**: the [connected tools](../concepts/connected-tools.md) this project's agents get,
  and how many. A red alert means one can't be reached, a yellow one that one needs you to
  sign in again. Dimmed when none are on, unplugged and dimmed when the project has no
  network. Click it for the list under it, with a way to the project's settings; click it again
  or press Esc to close the list.

Hover a pill for the details and its shortcut (Tools has none). In a narrow window the pills
keep their numbers and drop their words.

<!-- source: Sh1d0w/switchboard:src/ChatDock.qml; Sh1d0w/switchboard:src/Main.qml (inspect); internal/core/prompts/orchestrator.md:46-58 -->

## 3. Teach it a rule

Say *"From now on we always use table-driven tests."* The agent saves it to the project's
memory and tells you in one line ("Saved to memory: …"). Every new chat, on any model,
starts with it.

## 4. Keep the work

When an agent's work is verified and you want to build on it, tell the coordinator. It
**accepts** the agent's branch: the project's base `sb/main` moves forward to it, and new
agents start from there. See [Branches and the project base](../concepts/branches-and-base.md).

## 5. Push and open a pull request

Ask: *"Push it and open a PR."* As soon as your text mentions push, PR or MR, the composer
shows **Allow: push · open PR/MR** chips. Click them to give that permission **with this
message**. Words alone never grant anything.

![The composer with the Allow: push and open PR/MR chips](../assets/attachments-composer-full.png)

Without the chips, you get an **approval card** showing the exact commit, in the chat and
under **Needs you**. **Approve** publishes exactly that commit. See
[Grants and approvals](../concepts/grants-and-approvals.md).

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:22-28,461-478; internal/core/tools.go:352-393 -->

## 6. Finish

When you're happy, tell the coordinator the job is delivered. It marks its agents **done**:
they're archived and their containers and files are freed at once. Their transcripts and
branches stay. You can also mark a chat done yourself, or archive it. See
[Done, archive, retention and deletion](../concepts/done-archive-retention.md).

## In the message box

- **`@`** lists the models: pick one to start an agent on it, or to ask it as a consult
  agent ([Choose a model for an agent](../how-to/agent-model.md)). Its first row is **Color**.
- **`#`** lists the project's artifacts: pick one to link it, and the agent reads it
  ([Artifacts](../concepts/artifacts.md)).
- **`/`** lists the actions and the project's skills ([Skills](../concepts/skills.md)).

### Colors

Type `@color` (or just `@col`) and press **Enter**: a color picker opens (a bottom sheet on
Android). Drag in the square and the hue bar, or type a hex such as `#f80` or `ff8800`, and
press **Enter** (or **Insert**): the color goes into your message as its hex, `#ff8800`. The
picker keeps your last 8 colors on the device. The agent gets the hex as text.

A hex color shows a small swatch after it: in the message box, in your sent message and in the
agent's answer (in code too). Click (tap) a swatch in the message box to change that color;
in the chat a click copies it. An issue's number such as `#123` stays plain text (outside code a color needs all six
digits), and colors in code blocks and links have no swatch. Copying text never copies a swatch.

<!-- source: switchboard-core docs/site/reference/client-contract.md "Hex colours"; Sh1d0w/switchboard:src/ColorPicker.qml, src/hexcolors.cpp; switchboard-android app/src/main/java/app/switchboard/chat/ColorPicker.kt -->

## Stop anything

- **■** (or Ctrl+P → Stop) stops this chat.
- In a coordinator or main chat, it stops the chat and all its agents.

## From the terminal

```sh
swbctl chat new <project-id> --coordinator "Add Div with tests"
swbctl send <chat-id> --allow push,pr "Push it and open a PR"
swbctl chats <project-id>        # the tree of chats and agents
swbctl watch <project-id>        # live activity
swbctl stop <chat-id> --tree
```

<!-- source: internal/cli -->

Next, learn how it all fits: [Projects, the coordinator and agents](../concepts/projects-and-agents.md).
