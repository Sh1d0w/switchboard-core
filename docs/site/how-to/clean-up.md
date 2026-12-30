---
title: Clean up chats and artifacts
description: Free disk space, delete old chats, set a retention period, and tidy a project's artifacts.
sidebar_position: 10
tags: [how-to, lifecycle, disk, artifacts]
---

# Clean up chats and artifacts

Most cleanup happens on its own: agents are archived when they finish, and an archived
chat's disk is freed ten minutes later. This page is for when you want more. For how it all
works, see [Done, archive, retention and deletion](../concepts/done-archive-retention.md).

## Free a finished agent's disk now

Open the agent and press **Mark done** in its header's **•••** menu (Android: **•••** sheet; or hover its card in the coordinator's
chat). Its container, workspace and home go at once; its transcript, artifacts and branch
stay.

Or tell the coordinator the job is delivered: it marks its agents done itself.

If Switchboard finds unsaved work, it lists it. Choose **Keep it** and ask the agent to
commit, or **Discard and mark done** and confirm.

```sh
curl -s -X POST http://127.0.0.1:7777/api/v1/threads/$CHAT/done
curl -s -X POST "http://127.0.0.1:7777/api/v1/threads/$CHAT/done?discard=1"   # lose unsaved work
```

<!-- source: internal/api/api.go:527-539; Sh1d0w/switchboard:src/ChatPane.qml:131-141,206-221 -->

## Delete chats

- **One chat**: hover it in the sidebar, press the trash icon, and click again to confirm.
  Its agents go with it. (`swbctl rm <chat-id>`)
- **Many archived chats**: **Settings → Archived chats** (or a project's **•••** → **Archived
  chats**). It lists those older than 90 days; pick another age, a project or a word to search
  for. Tick chats, or **Select all**, which leaves those that still hold work, then **Delete**.

Deleting removes branches, transcripts, the artifacts those chats made and attachments
nothing else uses. It can't be undone. Anything already pushed to GitHub or GitLab stays
there.

<!-- source: Sh1d0w/switchboard:src/Sidebar.qml, src/ArchivedPane.qml; internal/cli ("rm") -->

## Delete old chats automatically

**Settings → Archived chats → Delete archived chats after**: Never (default), 7, 14, 30 or 90 days, or
**Custom…** (1–365 days).

```sh
curl -s -X PUT -H 'Content-Type: application/json' -d '{"days":30}' \
  http://127.0.0.1:7777/api/v1/settings/retention
```

Retention never deletes the main chat, a working chat, a chat with unsaved work, or a chat
whose commits aren't yet in `sb/main`, its parent's branch or upstream. Such a chat says so
once.

<!-- source: internal/core/retention.go; Sh1d0w/switchboard:src/ChatSettingsPane.qml:12-34,55-99 -->

## Tidy artifacts

- **By hand**: open the Artifacts browser (the search box at the top of the Artifacts tab), filter by kind or search, sort by size or date, select
  (Ctrl/Shift-click, Ctrl+A) and press **Delete**, then click again to confirm.
- **Ask the coordinator**: *"Delete the plans we no longer need."* It lists candidates with
  `artifact_list` (for example `older_than_days`), deletes them when it's clear which you mean
  (otherwise it asks), and tells you what went.

```sh
swbctl artifacts <project-id> plan       # find
swbctl artifact rm <id> <id>             # delete for good
```

<!-- source: Sh1d0w/switchboard:src/ArtifactsBrowser.qml; internal/core/prompts/orchestrator.md item 9 -->

## Reclaim Docker space

- Old project and base images are removed after a newer build.
- The server's **image registry** (`<data>/registry`, which machines pull from) keeps each
  project's current image, and the previous one for an hour after it's replaced. The hourly
  sweep removes the rest: older builds and deleted projects' images.
- **Machines** keep only each project's current pulled image, and remove the images they
  built themselves before, once they pull. They check every 10 minutes.
- Docker's **build cache** from Switchboard's own build steps: a project build's (the bootstrap
  script) is removed right after the build, built or failed, since builds don't use it; the base
  image's steps' once unused for a day, every hour, on the server and on machines. (On the
  containerd image store a build's cache is a full copy of the layer it built, so a project's
  image would otherwise take twice its size on the server.)
  Every step of Switchboard's images carries a mark in Docker's list, so what an earlier
  version built goes too. Other build cache on the same Docker is left alone (`docker builder
  prune` clears all of it).
- On Docker 29 fresh installs (the containerd image store), Docker keeps an image's
  compressed layers as well as its unpacked ones, so an image takes about its compressed
  size more on disk (the base image: about 950 MB plus 2.5 GB).
- **Inactive projects leave machines.** A machine keeps a project's copy and image only while
  one of its chats there runs, keeps its workspace, or is on its way there, and for 3 days
  after the last of them was active (so tomorrow's chat doesn't fetch a 5 GB image again). After
  that, the machine's next tidy-up (every 10 minutes) removes the project's copy, package
  cache, image build files and image. A chat of it starting there later fetches them again.
  Earlier, a project stayed on a machine as long as any chat of it had ever run there.
- **Package caches are capped on machines too**: a project's cache past 20 GB is emptied by the
  machine's tidy-up, as on the server.
- A **chat container on the server that stopped by itself** is removed when Switchboard
  notices (machines already did this).
- **Stopped chat disks:** a chat's Docker, browser and device disks go once a done or archived
  chat is finished, or after a day stopped while it idles (its workspace stays); a chat folder
  whose chat is gone goes at the next sweep ([Stopped chat disks](../concepts/done-archive-retention.md#stopped-chat-disks)).
- **Low on disk** (below 15% of the disk free, at least 5 GiB, at most 100 GiB): the server
  sweeps its images and caches, or a machine tidies itself, and done and archived chats'
  stopped disks there are freed, at once rather than at the next round (at most every 10
  minutes), besides placement avoiding it.
- Never cleaned automatically: what chats start from (the current base and project images, the
  shared registry and layer cache with private images, package caches under their cap).
- Not automatic: chats' motion and recording caches (cleared from the Storage tab only), and
  earlier versions' base images on the server (another Switchboard on the same Docker may
  still use one; the Storage tab shows them).
- See it all, item by item, and free what you want: Settings → Machines → a machine's
  **ⓘ** → **Storage** ([See and free a machine's storage](add-machines.md#see-and-free-a-machines-storage)).
- See what's running: `make status`, or `docker ps --filter label=switchboard=1`.

<!-- source: internal/core/env.go:104-123; internal/core/env.go (PruneBuildCache, sweepImagesNow); internal/core/imageshare.go (sweepRegistry); internal/machine/images.go (tidyPulled, pruneBuildCache); internal/core/storagereport.go (gcKeep, noteDisk); internal/machine/agent.go (gc); internal/core/runtime.go (reconcileOne); Makefile status -->

## Delete a whole project

**Project settings → Danger zone → Delete project…**, then **Delete project** in the dialog that
asks (or `swbctl project rm <id>`): all its chats, repositories, memory, secrets, schedules,
its image and build files, here and on every machine (its images in the server's image registry go with the next hourly sweep). Memory goes too, so copy anything you want to keep from the Memory tab first.
