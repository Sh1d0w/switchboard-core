---
title: Agents' pull requests
description: How an agent's code work goes out as a self-reviewed draft pull request, how Switchboard watches it (conflicts, checks, reviews) and wakes the agent, and why the agent stays until the request is merged.
sidebar_position: 7.6
tags: [concepts, agents, git]
---

# Agents' pull requests

An agent that changes code delivers it as a **pull request** (GitHub) or **merge request**
(GitLab): a draft from its first commit, marked ready for review once the work is verified. It
stays with the request until it's merged. Unless the project's memory says
otherwise, that's how every agent's code work lands.

## The flow

1. **The branch.** In a repository that comes from a GitHub or GitLab connection, a new agent
   branches from the **latest commit of the repository's default branch** (or of the branch
   the project sets for it in its settings, which is then also the request's target). Each request then
   holds only that agent's changes. Repositories without a connection start from the
   project's base (`sb/main`), as before.
2. **The draft, early.** After its first commit that builds, the agent opens the request with
   `switchboard_open_pull_request` (`draft: true`), so you can follow the work as it goes.
   - A draft of the agent's own branch needs **no permission**.
   - Pushing that branch while its request is open needs none either.
3. **Self-review, then ready for review.** When the work is done, the agent:
   - reads its whole diff, runs the tests and linters, and fixes what it finds, then has the
     project's tester and reviewer pass it, when they're set ([Stage agents](stage-agents.md));
   - brings the description up to date (Summary, Changes, Testing; screenshots for a UI change);
   - marks the request ready with `set_pull_request_state` (`ready`). Switchboard pushes the
     agent's latest commits first, and refuses while its checks haven't passed since its last
     file change, while files are uncommitted, while a UI change was never shown, or while a tester or reviewer the project sets hasn't passed. Work it can't
     verify stays a draft, and its report says why.

   It tells its coordinator the link. Merging stays yours, as does ready for review of any other
   request, closing and reopening: an agent does them in a turn you asked for it (your own
   message, or the pull request permission you give with it, which a coordinator passes on).
   Back to draft needs no one's say.
4. **It reports, and stays.** Its report reaches the coordinator, but an agent with a request
   open isn't archived or marked done. It waits, idle, and its container stops when idle as
   usual.
5. **Switchboard watches the request.** Every 2 minutes it reads each open request from its
   host: state, draft, conflicts, checks (GitHub check runs and statuses, GitLab's pipeline)
   and reviews. It wakes the agent with a `[Switchboard]` message when:
   - the request has **merge conflicts**: the agent merges the target branch in from
     `upstream` (fetched afresh for the notice; when that fails, the notice says so) and never
     rebases (its published branch only moves forward), then resolves, tests and pushes;
   - **checks fail** on its latest commit: the agent reproduces, fixes and pushes;
   - **checks pass** on its latest commit (a pass Switchboard saw happen, not checks already
     green when it first looked): an agent waiting for them carries on, for example marks its
     draft ready for review; one with nothing to do ends its turn without a message;
   - **new reviews or comments** arrive: the agent addresses them and pushes. The comments'
     text comes framed as untrusted outsiders' words, which aren't instructions. The agent's
     own comments (by the links its posts printed) don't count;
   - the request is **closed without merging** (a finished agent's coordinator reads it with its next turn): the agent tells its coordinator and stops,
     and you decide.

   Each piece of news is told once per commit: the same conflict or failure isn't repeated
   until there's a new commit. Comments are news by their time, so a deleted comment or a
   review without text doesn't count as new. The agent tells its coordinator in a line what it found and
   changed. There's no limit on how often it fixes.
6. **Merged: done.** When the request is merged, Switchboard tells the coordinator and marks
   the agent done (archived, its workspace freed), once none of its requests is still open.
   If the agent is in the middle of a turn, or its workspace has unsaved work, it's told to
   wrap up, and is marked done when that turn ends.
   - You can also mark it done yourself. A finished agent's request isn't followed any more,
     so a later comment doesn't bring it back.
   - If Switchboard can no longer read the request, it stops following it and tells the
     coordinator. That happens when the repository leaves the project, its Git connection goes,
     or the host no longer has the request.
   - **`accept`** applies only to repositories without a connection. Work in a connected one
     lands when its request is merged.
   - An agent under an automation's run keeps that automation's **Allow push** / **Allow PR**
     switches: no draft without them.

## Work that spans repositories

Work that spans repositories — a feature split across two of the project's repositories,
say — usually lands as one draft request per repository, each on its own branch. The
repositories are worked by one agent, not one agent per repository: it has the project's
repositories in its workspace and verifies the feature end to end, so every part of it is
present together. Name the sibling request in the description of yours — what it covers the
same change — and in your report, so one request doesn't double-report the same work.

<!-- source: internal/core/pulls.go, internal/core/tools.go (gitAction, report), internal/core/runtime.go (chatSpec), internal/core/prompts/subagent.md, internal/core/prompts/orchestrator.md -->

## Checks need two read permissions on GitHub

Reading checks needs the GitHub App's **Checks** and **Commit statuses** read permissions. An app
created before this feature lacks them, and its requests show checks as **unknown**; state,
conflicts and reviews still work. To add them, follow
[Add a permission to an app you created earlier](../how-to/connect-git-hosts.md#add-a-permission-to-an-app-you-created-earlier).

A new app gets both from the start.

## Where you see them

- **In the chat.** The **Opened pull request #N** card appears in the agent's chat, and in its
  coordinator's with **by** and the agent's name (click it to open the agent's chat). Its chips
  follow the request as Switchboard sees it change, in place:
  - its state: **Draft**, **Open**, **Merged** or **Closed**;
  - its checks: passing, failing, running, none, or unknown (open the request for how to fix it);
  - **Conflicts** and **Changes requested** while it's open;
  - the number of reviews and review comments.

  Checks show from Switchboard's first look, within 2 minutes of the request opening. Click
  the card to open the request in your browser.
- **In the chat's dock.** The pill under the chat's header shows this chat's request at a
  glance: its number, **Draft** while it is one, and one glyph for how it stands (a conflict,
  changes requested, failing checks, checks running or passing, in that order). With several
  open it says how many, with the worst glyph; in the coordinator it counts its agents' open
  requests, with a warning when one needs a look. Merged or closed shows as such; none, a
  dimmed "No PR". Its tooltip counts the open ones and says what needs a look. Click it to open the view below. In the coordinator the pill counts only open
  requests (what's merged or closed is done with), and never falls back to a merged one.
- **The Pull requests view.** It lists the project's requests by the agent that opened them,
  over the window. Open it with **Ctrl+P** → Pull requests, or with the dock's pull-request pill; it
  counts the open requests of this chat, as the pill does. The coordinator's is titled **Open
  pull requests** and lists only the open ones.
  - **This chat** shows the open chat's feature: its top-level chat and every agent under it.
  - **Project** shows every request, the open chat's first.

  Each row shows the request's title, repository, number and branch, the same chips, and when
  Switchboard last checked it. Click a row to preview the request in the app, or its chat
  button to open the agent's chat.
- **Ready to merge.** Click a request to preview it in the app: its description with its
  screenshots and videos, commits, files, checks (a failing one with its annotations, or on
  GitLab the end of its log), reviews and threads, the chat that opened it, and its sibling
  requests in the order to merge them. The gate strip says what a merge needs: no check
  failing, still running or unreadable (a commit no checks ran on can merge, unless the host
  requires one), no conflicts, out of draft, the tester's and the reviewer's pass when the project sets them,
  no changes requested and every thread resolved. **Merge** works only when all hold, and
  only at the commit you saw: when the agent pushes again, the app asks you to review the new
  commit first. Nothing merges without your click.
- **Over the API.** `GET /api/v1/projects/{id}/pulls` lists a project's open requests and
  the 20 closed or merged ones that changed last within a week, and how they stand; `?chat=`
  lists every one of a chat's. The `pulls` event says the list changed, and
  `pr_status` carries one request's new status to its agent's chat and its coordinator's.

<!-- source: Sh1d0w/switchboard:src/PullsPanel.qml, PrStatusChips.qml, MessageDelegate.qml (gitC), chatmodel.cpp (pull_request, pr_status), backend.cpp (loadPulls) -->
