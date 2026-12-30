---
title: Done, archive, retention and deletion
description: What happens to a chat's container, workspace, branch and transcript when it's archived, marked done, kept, or deleted.
sidebar_position: 12
tags: [concepts, lifecycle, data-safety, disk]
---

# Done, archive, retention and deletion

A chat makes things as it works: a container, a workspace with your repositories, a home
full of build caches and test output, a branch, a transcript, artifacts. Disk space follows
the chat: everything lives in places tied to it, and goes with it, wherever it ran. What
goes when depends on how far you take it.

| Step | Container, workspace, home | Branch | Transcript, artifacts, attachments | Can come back? |
|---|---|---|---|---|
| **Archived** (and left alone 10 minutes) | Freed, if nothing is unsaved | Kept | Kept | Yes: a message brings it back, starting fresh from its branch |
| **Marked done** | Freed **at once**, if nothing is unsaved | Kept | Kept | Yes, the same way |
| **Deleted** | Gone | **Deleted** | **Deleted** (with attachments nothing else uses) | No |

Project memory, the project base `sb/main`, other chats' artifacts, and anything pushed to
GitHub or GitLab (branches, pull requests) are never touched by any of these.

<!-- source: internal/core/cleanup.go:16-48; internal/core/retention.go:19-23 -->

```mermaid
stateDiagram-v2
  [*] --> Active
  Active --> Archived: archive, or an agent finishes
  Archived --> Active: a message brings it back
  Archived --> Freed: 10 min idle, workspace checked
  Active --> Freed: Mark done (checked)
  Archived --> Kept: unsaved work found
  Kept --> Active: a message brings it back
  Kept --> Freed: Mark done, discarding unsaved work
  Freed --> Active: a message (fresh workspace from its branch)
  Archived --> Deleted: delete, or retention
  Freed --> Deleted: delete, or retention
  Kept --> Deleted: you delete it (retention never does)
  Active --> Deleted: you delete it
  Deleted --> [*]
```

## Unsaved work is never thrown away silently

Before freeing a workspace, Switchboard checks it for anything its copies don't have:

- changed or untracked files, in any worktree but one in `/work/.scratch` (a throwaway
  checkout of the base, say: its changes go with it);
- commits that no branch or tag of the project's copies (mirror or upstream) has, so a
  failed publish counts (and an upstream release tag on a commit no branch has doesn't). In
  a repository that isn't one of the project's (a third-party clone), commits its own
  remotes have don't count: that's the clone's history, published where it came from;
- stashes;
- anything in `/work` outside the repositories, except:
  - `/work/.scratch`, where agents are told to put throwaway output (logs, screenshots,
    recordings, downloads): it goes with the workspace;
  - a log or pid file at the top of `/work` (`*.log`, `*.pid`, `nohup.out`: a server
    started there with `> app.log &`);
  - files the chat keeps already: an entry (a file or a folder) whose every non-empty file
    has the contents of a file shown or sent in that chat (a screenshot the agent attached,
    a file you sent, which is copied to `/work/.attachments`). The check hashes them, up to
    200 files an entry and 256 MB for all entries together; an entry it can't hash (one with
    a link or a special file in it, or over those limits) counts. Its file names and empty
    files aren't kept. A machine that runs an older Switchboard doesn't hash, so there
    these (and `/work/.scratch`) count until the machine is updated;
  - Switchboard's own read-only stand-ins there (`AGENTS.md`, `CLAUDE.md`, `CONTEXT.md`,
    `opencode.json`, `opencode.jsonc`, `.opencode`, which keep the agent's tools from
    reading instructions it could plant) while they are empty. One with something in it
    dates from before the stand-ins and counts.

Files git ignores and the chat's home aren't checked. The check runs git in a throwaway,
read-only container with no network, where the workspace is, with the repository's filters
switched off: the workspace is agent-written, so host git never runs in it. If the chat's
machine is offline, the answer is "can't tell", never a guess, and nothing is freed.

Nothing is freed that changed while it was being checked: a chat that started a turn
meanwhile is left alone.

<!-- source: internal/core/done.go:21-35,413-495,680-830; internal/core/cleanup.go:136-187; internal/core/prompts/workspace.md -->

## Archive

You archive a chat yourself (hover it in the sidebar), and **agents are archived when they
finish**. Archived chats leave the sidebar for **Settings → Archived chats**, where you
search, open, restore or delete them, for every project or one. A new message to an archived chat brings it back. An agent that has reported and
is brought back by its coordinator's (or another agent's) message goes back to the archive when
that turn ends, unless more messages wait for it; if you write in its chat, it stays open.

After an archived chat has been left alone for **10 minutes**, a sweep (every 10 minutes)
frees its container, workspace and home, here and on its machine. The 10 minutes let a quick
follow-up reuse the workspace. If the workspace holds unsaved work, it's **kept** instead,
and the chat says so once, in its own transcript (housekeeping, not news for its coordinator's
chat; a Done that keeps a workspace tells the coordinator too).

<!-- source: internal/core/cleanup.go:50,96-187; internal/core/runtime.go:791-803; Sh1d0w/switchboard:src/Sidebar.qml:381-421 -->

## Done

**Mark done** says a job is finished. The chat and its finished agents are archived and
their disk is freed **at once**.

- **In the app:** an agent's chat has a **Mark done** row in its header's **•••** menu (Android: **•••** sheet), and agent cards
  in the coordinator's chat have one on hover.
- **Agents:** `switchboard_mark_done` marks the agent itself (agents only, as their last act)
  or one of its own agents. Agents are told to do this **only after you confirm** the job is
  delivered (merged, PR opened, accepted).
- **API:** `POST /api/v1/threads/{id}/done`.

Done is **refused** (HTTP 409, with the reason and a list of unsaved files) when:

- an agent in the tree is still working (stop it or wait), or
- a chat in the tree has a question open to you and it's an agent or Switchboard (after a merge)
  marking it done, not you: your own **Mark done** closes the question, or
- a workspace holds unsaved work, or can't be checked.

The app then shows what's unsaved, with **Keep it** (nothing changes; ask the agent to
commit it) or **Discard and mark done**, which asks you to confirm (`?discard=1`). A chat in the middle of a turn is freed once the turn ends
and its branch is published.

The project's main chat can't be marked done: it runs the project. Mark its agents done
instead.

<!-- source: internal/core/done.go (ErrMainChat, DoneRefusal, MarkDone, markDoneTool); internal/api/api.go:527-539; Sh1d0w/switchboard:src/ChatPane.qml:29-41,131-141,206-221; Sh1d0w/switchboard:src/MessageDelegate.qml:541-556 -->

```mermaid
sequenceDiagram
  actor You
  participant App
  participant Server
  participant Box as Check container
  You->>App: Mark done
  App->>Server: POST /threads/ID/done
  Server->>Server: agents still working? → 409
  Server->>Box: read the workspace (read-only, no network)
  Box-->>Server: unsaved files / commits / stashes
  alt nothing unsaved
    Server-->>App: 200 {done: [...], later: [...]}
    Server->>Server: archive, free container + workspace + home
  else unsaved work
    Server-->>App: 409 {error, uncommitted}
    App-->>You: list + "Discard and mark done"
    You->>App: Discard (confirm)
    App->>Server: POST /threads/ID/done?discard=1
  end
```

## Delete

Deleting removes a chat **and its agents** with everything they made: container, workspace
and home wherever they ran, their branches, transcripts, the artifacts they made, and the
attachments and images nothing else refers to.

- **One chat:** hover it in the sidebar and press the trash button, then click again to
  confirm (a second click within half a second is ignored, so a double click can't delete).
  Or `swbctl rm <chat>`, or `DELETE /api/v1/threads/{id}`. Any chat but the project's main
  chat, which goes only with its project.
- **Archived chats in bulk:** **Settings → Archived chats**: tick chats, or **Select all**,
  which takes only those that lose nothing by it. Each row says what a chat still holds. API:
  `POST /api/v1/projects/{id}/archive/delete` with `{"ids": [...]}` or
  `{"older_than_days": N}`. Each chat is looked at once more just before it goes; a tree
  with a member that isn't archived any more (an agent brought back) is skipped, and the
  apps hear what was deleted and skipped (`archive_deleted`).
  A chat that holds unsaved work, or commits that aren't merged anywhere, is kept, and so is
  one that can't be checked (the server's copy of its branch is damaged, say);
  `"discard_work": true` deletes those too. As in retention, a commit that differs from a merged
  one only in whitespace counts as merged. `GET /api/v1/archived` lists every archived chat with
  what it still holds.
- **A project:** **Project settings → Danger zone → Delete project…**, then **Delete project** in the
  dialog that asks (on the desktop it starts on Cancel), or `swbctl project rm <id>`: all its chats,
  repositories, memory, secrets, schedules, its Docker image and build files, here and on
  every machine.

A delete doesn't wait for a check of the chat's workspace for unsaved work (**Done**, or the
sweep of finished chats): that check can take minutes on a machine, so the delete gives it up
and the chat goes at once (Done on a chat being deleted is refused). If a bulk delete skips the
chat after all, its Done request stays and the sweep of finished chats completes it later.

<!-- source: internal/core/cleanup.go (DeleteChat, ErrDeleteMain, deleteTree, deleteLocked, lockForDelete, DeleteProject); internal/core/done.go (workspaceChecks); internal/core/retention.go (PlanArchiveDelete, DeleteArchived); internal/api/api.go:162-179,486-512; Sh1d0w/switchboard:src/Sidebar.qml:340-370,420-460 -->

## Retention

**Settings → Archived chats → Delete archived chats after** (Never, 7, 14, 30, 90 days, or a custom
1–365) deletes archived chats on their own. It's **off by default**.

A chat goes this many days after it was archived or last active, whichever is later, but
only when:

- its workspace was checked and freed (one not checked yet waits for the next sweep);
- it isn't the main chat, isn't active, and isn't working;
- all its agents may go too;
- none of them holds committed work that isn't yet in the project base `sb/main`, its
  parent's branch or upstream. Accepted work is judged by **patch**, not commit id: the same
  change under a different id (squash- or rebase-merged, or merged into a rebuilt history)
  counts as accepted. A merge's conflict resolution counts by what it leaves in the tree:
  every file it settled on must be in the target's history, and a file it deleted must be
  absent there too, so a resolution whose content (or deletion) went nowhere keeps the chat
  (git's own cherry-pick check skips merges; this one checks them).

Retention **never** deletes a chat holding unsaved work or unaccepted commits; it says so
once in the chat (and its parent's). Your own delete doesn't ask: you decide.

API: `GET/PUT /api/v1/settings/retention` with `{"days": N}` (0 = never).

<!-- source: internal/core/retention.go (applyRetention, holdsUnaccepted, retentionNotice); internal/api/api.go:514-526; Sh1d0w/switchboard:src/ChatSettingsPane.qml:12-34,55-99 -->

## Machines catch up

Machines are told what they should still hold whenever they connect (and every 10 minutes),
so one that was offline removes copies of deleted or finished chats when it's back. A
project's copy and image stay on a machine while one of its chats there runs, keeps its
workspace or is on its way there, and for 3 days after the last of them was active; then the
machine removes them too (a later chat of it there fetches them again). A machine low on disk
is told at once, and the stopped Docker, browser and device disks of its done and archived
chats are freed. Containers of deleted chats found when the server starts are removed, and a
chat's container on the server that stopped by itself is removed when Switchboard notices.

## Stopped chat disks

A chat's Docker, browser and Android device each keep a disk while stopped, so the next start
is quick. Switchboard frees them (the workspace always stays):

- a done or archived chat's, once it is finished (marked done, or 10 minutes after
  archiving), at the next sweep;
- an idle chat's, once stopped for a day; its agent is told with its next tool result;
- any of these at once with **Tidy now** in the machine's Storage tab, or when the machine is
  low on disk (an archived chat's too, unfinished or not).

Never a running one, a chat mid-turn or starting, one an archived chat's consult still works
in, nor what chats start from: the base image and the current images of projects used there,
the shared registry and layer cache (private images included), package caches under their
cap, the machines' VM, browser and Android images. A chat folder whose chat is gone (a delete cut
short) is removed at the next sweep once it is an hour old; the Storage tab shows it as
**deleted** until then.

<!-- source: internal/core/cleanup.go:438-485 (machineGC); internal/core/storagereport.go (gcKeep, noteDisk); internal/core/runtime.go:791-803, reconcileOne; internal/core/diskfree.go -->

## Not removed

- What was spent: a chat's usage stays in the totals (requests one by one for 30 days, then
  a total per day for a year). Its own sums per model stay with the chat, archived or not, and
  go when it's deleted.
- Docker's build cache of your other builds on the same Docker: `docker builder prune`.
  Switchboard's own build cache is removed right after a project build (the base image's once
  unused for a day).

<!-- source: docs/STATUS.md "Disk space"; internal/core/env.go (PruneBuildCache) -->
