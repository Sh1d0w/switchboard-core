---
title: Grants and approvals
description: How your own message permits a push or pull request, how approvals bind to an exact commit, and how ask mode works.
sidebar_position: 11
tags: [concepts, security, git]
---

# Grants and approvals

Agents work freely inside their containers, but publishing code to GitHub or GitLab leaves
the sandbox. Switchboard lets that happen in two ways: **your message granted it**, or **you
approved the exact commit**.

One thing needs neither: a started agent opens a **draft** pull request of its **own branch**, and
pushes to that branch while the request is open ([Agents' pull requests](pull-requests.md)). An
automation's agents don't: they follow the automation's own switches.

## Why permission comes from your message, not the agent

When you say "push it and open a PR", the agent should just do it. But Switchboard can't let
the agent decide that you said so: a prompt-injected agent (for example one that read a
hostile README) would claim exactly that. So the permission travels **with your message**,
set by the app, never inferred from words.

<!-- source: docs/plan.html "Grants travel with your message"; internal/store/store.go:1404-1416 -->

## Grants

As soon as your text mentions pushing, publishing, a pull request or a merge request, the
composer shows two chips: **Allow: push** and **open PR/MR**. They start **off**. Click them
to grant that permission with this message; "open PR/MR" turns push on too, since a pull
request needs a push. Words alone never grant anything ("don't push yet" mentions push too).

![The Allow: push and open PR/MR chips in the composer](../assets/attachments-composer-full.png)

From the terminal: `swbctl send <chat> --allow push,pr "Push it and open a PR"`. Over the API:
`"grant": {"push": true, "pr": true}` on `POST /api/v1/threads/{id}/messages`.

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:22-28,461-478; internal/cli; internal/api/api.go:445-454 -->

A grant:

- holds for **the turn your message starts**, and at most **two hours** (the turn's end is
  reported from inside the container, which a hijacked agent could hold back);
- ends when the turn ends, the chat is stopped, or its runner restarts;
- is dropped if your message waited more than two hours before a turn took it;
- covers only the chat's **own branch**: `push_branch` with a push or PR grant,
  `open_pull_request` with a PR grant;
- comes only from your own messages and answers. Mail from other agents, the system,
  schedules or relays carries none.

<!-- source: internal/store/store.go:1418-1436,1049-1056; internal/core/tools.go:371-375 -->

### Grants and the coordinator

The coordinator has no branch, so it can't push. When your message to it carries a grant, it
**passes your permission on** to the agents it starts or messages during that turn. Each
agent still uses it only for its own branch, and its card in the coordinator's chat shows
a chip such as **push allowed** ("Your message allowed this, so it happens without asking,
on this agent's own branch only"). If an approval is needed for one of those agents, the
card appears in the coordinator's tree and the coordinator gets a short summary of the
result.

Copies of what you tell an agent directly, relayed to the coordinator, never carry a grant.

<!-- source: internal/core/base.go:37-46 (passOn); internal/core/tools.go (deliver, resolveApproval); internal/core/runtime.go (relayToCoordinator); Sh1d0w/switchboard:src/MessageDelegate.qml:450-456 -->

## Approvals

Without a grant, or for any branch other than the chat's own, the agent's request (its own draft
aside) becomes an **approval card**:

1. Switchboard **stages** the branch's current commit first.
2. The card shows the action (push, or open a PR/MR), the repository and branch, and the
   exact commit: "exactly this commit is published if you approve". **Show changes** unfolds
   that commit's own diff (its files, lines added and removed, commits and patch), read by the
   server from its own staged copy, not from the agent's copy of the repository: an agent
   can't change what you see there after asking. It's compared with the branch the PR targets,
   or the remote's default branch.
3. It appears in the chat, in the project's work and under **Needs you** on the Dashboard, whose
   sidebar entry counts what needs you.
4. **Approve** publishes exactly the staged commit, even if the agent committed more since.
   **Deny** refuses. Either way the agent is told.

The agent carries on with other work meanwhile.

![An approval card for a push, denied, and later push and PR cards](../assets/transcript-tidy.png)

*Demo data from before the coordinator went lean: here the main chat reads a file and pushes
its own branch; today an agent does both.*
<!-- screenshot needed: an agent's push approval card and the Pushed / Opened pull request cards -->

From the terminal: `swbctl inbox`, then `swbctl approve <inbox-id>` or `swbctl deny <inbox-id>`.

<!-- source: internal/core/tools.go:376-393 (stage and inbox), 404-420 (approved: publish the staged commit); internal/cli -->

```mermaid
flowchart TD
  a[Agent calls push_branch / open_pull_request] --> lean{Coordinator?}
  lean -- yes --> refuse[Refused: ask an agent]
  lean -- no --> draft{Started agent, own branch:<br/>a draft, or a push to<br/>its open request?}
  draft -- yes --> run
  draft -- no --> own{Own branch and<br/>a live grant?}
  own -- yes --> run[Switchboard pushes / opens the PR]
  own -- no --> stage[Stage the exact commit]
  stage --> card[Approval card: chat + Needs you]
  card -- Approve --> pub[Publish exactly that commit]
  card -- Deny --> told[Agent is told]
```

## Connected tool calls

A [connected tool](connected-tools.md) (Jira, Linear, GitHub and so on) set to **Ask** for a
project doesn't run when the agent calls it. The call becomes an approval card instead:

- The card says "*Jira* wants to: *Create an issue*", with the tool's name and **each
  argument exactly as it will be sent** (long ones fold: "8 lines, Show all"), and "This runs
  with your Jira sign-in, with exactly these arguments."
- **Approve** runs exactly those arguments. **Approve and always allow this tool** also sets
  the tool to **Allow** for this project. **Decline** refuses. Either way the agent is told;
  an approved call's result reaches it as a system message, which carries no permission of
  yours.
- Before running, Switchboard checks again that the server is still on for the project
  (switched off there, or off everywhere for a project that never switched it on, means no),
  the project still has network access, the tool isn't **Off** and its definition hasn't
  changed, the arguments hold no project secret (one may have been added since), and the
  chat isn't stopped. Otherwise nothing runs, the card shows **Not run: the tool or its
  server changed since**, and the agent is told why.
- Stopping the chat declines its waiting calls. At most 3 wait per chat.
- In an **Ask me first** project (below), every connected tool call asks, whatever the tool's
  policy.

![An approval card for a Jira call](../assets/connected-tools-approval.png)

The agent doesn't wait for your answer: it carries on, and the result arrives when you
decide. An automation run, though, shows as needing you while its call waits, unless you
turned on its [**May use 'Ask' tools without asking**](automations.md#connected-tools-in-a-run)
switch.

From the terminal: `swbctl approve <inbox-id>` (add `--always` to also allow the tool) or
`swbctl deny <inbox-id>`.

<!-- source: internal/core/mcp.go (approval binding, resolve); Sh1d0w/switchboard:src/McpApprovalCard.qml; internal/cli (approve --always) -->

## Ask mode: approving commands and edits

By default agents **run freely** inside their container. For a project where you want to
see everything first, set **Project settings → Permissions → Commands and edits → Ask me first**. From the
next chat start, every command and file edit the agent wants waits as a card (in the chat
and under **Needs you**) showing the exact command or file: **Allow** or **Deny**.

- Unanswered requests are denied after **30 minutes**, and when you stop the chat or the
  server restarts.
- OpenCode sometimes asks twice for one command.
- A scheduled agent in such a project waits for you at each step.
- OpenCode's **formatters and language servers are off** in ask mode: they run programs from
  the repositories (a formatter or language server their `node_modules` or config names)
  after each edit, without asking. The agent can still format by running the command, which
  asks. (In the default mode they stay on: the agent runs anything anyway.)

<!-- source: internal/core/permissions.go:11-40; Sh1d0w/switchboard:src/ProjectDialog.qml ("Commands and edits") -->

## Other things that need you

**Needs you** also collects agents' **questions** (`ask_user`). Answer them there or in the
chat. See [Projects, the coordinator and agents](projects-and-agents.md#questions-for-you).

![Needs you: everything waiting for you, across projects](../assets/needs-you.png)
