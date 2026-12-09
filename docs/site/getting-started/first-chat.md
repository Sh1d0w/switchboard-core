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

- The **status pill** under the title says what the chat is doing (Working, Ready…).
- The coordinator writes a **plan** as a todo list. It appears in the plan panel at the top
  right and ticks off live.
- It starts **agents**. Each shows as a card in the chat with its role, model, task and
  progress, and under the project in the sidebar.
- When an agent finishes it **reports back**; the report appears in the coordinator's chat.

![Two agents working, shown as cards in the coordinator's chat](../assets/helpers-working.png)

While the agent works you can keep typing: your message is "delivered after the current
step", not when the whole turn ends.

<!-- source: internal/core/prompts/orchestrator.md:16-40; runner/opencode-plugin/index.ts; Sh1d0w/switchboard:src/MessageDelegate.qml -->

## 2. Look inside an agent

Click an agent in the sidebar to open its chat. It has its own container and its own
branch, `sb/<agent id>`. You can talk to it directly; the coordinator learns what you told it
with its next turn, and the agent asks it for anything only it can do.

Under the chat's header, the **dock** shows a pill for each of the chat's views, with its
state. Click one to open that view large over the window; Esc, a click outside or its key
again closes it, and another view's key switches to that one. The first two are this chat's
work, the rest the project's:

- **Changes** (Ctrl+Shift+D): what this chat committed on its branch, per repository and file;
  the pill shows how many files and lines; it opens with the files beside the diff, to read
  and review it. The coordinator changes no code, so it has no Changes.
- **Pull request** (Ctrl+Shift+P): the request this chat opened, its number and how it stands
  (a draft, failing checks, a conflict). In the coordinator: its agents' open requests only.
- **Artifacts** (Ctrl+Shift+A): documents agents wrote, such as plans and reports.
- **Memory** (Ctrl+Shift+M): the project's memory files.
- **Skills** (Ctrl+Shift+K): the project's skills, to run with `/name`.

Hover a pill for the details and its shortcut. In a narrow window the pills keep their
numbers and drop their words.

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
under **Needs you** (Ctrl+I). **Approve** publishes exactly that commit. See
[Grants and approvals](../concepts/grants-and-approvals.md).

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:22-28,461-478; internal/core/tools.go:352-393 -->

## 6. Finish

When you're happy, tell the coordinator the job is delivered. It marks its agents **done**:
they're archived and their containers and files are freed at once. Their transcripts and
branches stay. You can also mark a chat done yourself, or archive it. See
[Done, archive, retention and deletion](../concepts/done-archive-retention.md).

## Stop anything

- **Ctrl+.** stops this chat.
- **Ctrl+Shift+.** stops the chat and all its agents.

## From the terminal

```sh
swbctl chat new <project-id> --orchestrator "Add Div with tests"
swbctl send <chat-id> --allow push,pr "Push it and open a PR"
swbctl chats <project-id>        # the tree of chats and agents
swbctl watch <project-id>        # live activity
swbctl stop <chat-id> --tree
```

<!-- source: internal/cli -->

Next, learn how it all fits: [Projects, the coordinator and agents](../concepts/projects-and-agents.md).
