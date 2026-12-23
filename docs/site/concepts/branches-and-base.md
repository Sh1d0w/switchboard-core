---
title: Branches, the mirror and the project base
description: Where each chat's branch lives, how work is published and shared, and how accepted work becomes sb/main.
sidebar_position: 2
tags: [concepts, git, branches]
---

# Branches, the mirror and the project base

Every chat works on its own branch, so agents never step on each other. Switchboard keeps
the shared copies of your repositories on the control plane and moves work between them in
a way agents can't abuse.

## The three copies of a repository

For each repository in a project, the control plane keeps:

| Copy | Path (in the data directory) | Who writes it | Mounted into chats as |
|---|---|---|---|
| **Upstream copy** | `projects/<id>/upstream/<repo>.git` | Only the host, with your Git connection's credentials | `/sb/upstream/<repo>.git`, **read-only**, remote `upstream` — one mount per repository, never the directory |
| **Mirror** | `projects/<id>/repos/<repo>.git` | Chats (they publish their branches here) | `/sb/repos/<repo>.git`, remote `origin` — one mount per repository, never the directory |
| **Workspace** | `threads/<chat>/work/<repo>` | The chat's agent | `/work/<repo>` |

Repositories with a URL get an upstream copy. It's refreshed before every turn (at most
once a minute), so `git merge upstream/<default-branch>` always picks up the latest work
from GitHub or GitLab.

A repository that leaves the project is cleaned up on the save: its mirror is moved to
`projects/<id>/removed/` (kept — it may hold branches agents published but never pushed — and
never mounted by a container; one a running chat still holds waits for that chat), its
upstream copy and push staging are deleted, and its recorded tips go with it. A chat that was
already started keeps its own `/work` checkout until it is deleted or moved — but its
`upstream` remote for the removed repository stops working as soon as the copy is deleted
(the checkout and the mirror's branches remain until the chat stops). Renaming a repository
(the same URL under a new name) is a removal and a fresh add: the new name starts from the
remote, without the old name's mirror history.

<!-- source: internal/core/repocleanup.go (sweepRemovedRepos, deleteRepoData, setAside); internal/core/runtime.go:892-906 (the per-repository mounts); internal/core/env.go:230-241,334-346; internal/core/upstream.go:30; internal/core/runtime.go:456-462; workspace.md prompt -->

**Why three copies?** The mirror and the workspaces are writable by agents. Running git on
the host inside an agent-writable repository could run hooks or config an agent planted.
So the host never runs git there: cloning, checking out and publishing happen inside the
chat's container, and the few changes the host makes to a mirror run in a throwaway
container with no network. Even there, git ignores what the mirror's own config could
switch on: every protocol is off (so no "promisor" remote can be fetched from), as are
signatures, diff drivers, replace refs and grafts, and fetches go through a clean
repository that only borrows the mirror's objects. The upstream copy is the host's alone,
so your credentials are only ever used there.

<!-- source: internal/core/env.go:232-237,342-346; internal/core/base.go:16-26; docs/STATUS.md "The host never runs git inside agent-writable repos" -->

### How a new agent gets its checkout

Nothing is downloaded from GitHub or GitLab per agent:

- **The control plane fetches, once for everyone.** Before a chat starts or takes a turn,
  the upstream copies are refreshed, all repositories at the same time, each at most once a
  minute. Agents starting together share one fetch. The first fetch of a repository brings
  its history; later ones bring only what's new.
- **The agent's container copies locally.** Its workspace is a clone of the project's mirror
  on the same machine, all repositories at the same time, checked out on the chat's branch
  (its parent's branch for a new agent, else the default branch). For three repositories of
  about 30 MB of history each, that measured about 0.6 s, against 1.1 s and more one at a
  time.
- **Branches cost next to nothing.** A branch is a pointer to commits the copy already has,
  so leaving branches out (`--single-branch`) measured no faster. The clone does copy the
  history (the mirror and the workspace are separate mounts), so its time grows with the
  repository: measured at about 0.3 s for 30 MB. A shallow clone would skip older history for
  very large repositories, but agents then can't read the whole `git log` or `blame`, or
  find where their branch left the default one, so Switchboard doesn't make one.
- **Anything else is on demand.** `git fetch upstream` (the read-only copy, refreshed before
  every turn) and `git fetch origin <branch>` (another chat's published work) take a moment,
  as they read from the same machine.

The server log notes a repository fetch that took over 2 s and a chat's preparation that
took over 3 s; the container's log notes how long each checkout took.

<!-- source: internal/core/upstream.go (refreshUpstream, refreshOneUpstream, fetchUpstream); internal/core/runtime.go (prepareProject); runner/git.ts (prepareWorkspace) -->

### When a mirror is missing or damaged

Before a chat starts, and before an agent's work is accepted, Switchboard makes sure every
mirror of the project can be cloned:

- **Checked first.** A mirror that changed since the last check is looked at: its `HEAD`, its
  branches, and that their commits and files are there. One that didn't change isn't looked at
  again. Chats starting together share one check and one repair.
- **Repaired in place.** Objects that are damaged or gone come back from the upstream copy,
  `HEAD` names the default branch again, `sb/main` and the chats' branches go back to their
  recorded tips, and links, hooks and settings written into the mirror go. A branch whose newest
  commits are gone goes back to its recorded tip, and the message names it. The directory stays, so
  running chats keep publishing to the same mirror. What was damaged is kept inside it, in
  `sb-damaged/`.
- **Made again only as a last resort**, when the mirror is gone or a repair in place isn't
  possible. The old one is kept in `projects/<id>/removed/` (the first one replaced and the latest).
  A check or repair that was cut short, or ran out of memory, never leads to it. A mirror a running chat uses isn't
  replaced: the start fails and says so.
- **Never at the cost of work.** If `sb/main` or a chat's branch has commits that are neither in
  the mirror any more nor upstream, nothing is replaced: the start fails and names the
  branches. Restore the repository from a [backup](../how-to/backup-restore.md), or remove it from the
  project and add it again to go on without that work.

**A chat never starts with a repository missing.** If a repository still can't be checked out,
the chat's start ends in an error with the repository, the mirror, and git's exit code and
output, which are also in the server's log. When git refused the clone, the mirror is first
read in full and repaired, with the server's copy of the remote (cloned again when that's the
damaged one), and the start tried once more. A first checkout may take 20 minutes.

**Resync** does the thorough check, every object read, when you ask: the button on the
repository's row in Project settings → General, `swbctl project resync <id> [<repository>]`, or
`POST /api/v1/projects/{id}/repos/{repo}/resync`. It fetches the remote first, uses the same
repair, and has every online machine check its own copy. What went wrong beside it (the remote
didn't answer, a machine's copy couldn't be repaired) comes with the answer.

<!-- source: internal/core/mirrorheal.go; internal/core/setupfailed.go; internal/machine/heal.go; runner/git.ts (prepareWorkspace) -->

## A chat's branch

Each chat gets the branch `sb/<chat id>` in every repository of the project. When its
workspace is first made, it starts from:

1. its own published branch, if it has one (a chat reopened after its disk was freed
   carries on from where it was);
2. otherwise its **base**: for agents of the coordinator, the project base `sb/main` (or,
   when its work goes out as a pull request, the repository's branch upstream: see
   [Pull requests](pull-requests.md)); for other agents, their parent's published branch;
3. otherwise the repository's branch upstream: the one the project sets (below), else
   upstream's default branch (or the mirror's `HEAD` for repositories without a URL).

### The repository's branch

A project works on each repository's **default branch** unless the repository's settings name
another (Project settings → General → Repositories → **Branch**; `repos[].branch` in the API;
`swbctl project set --repo name=url#branch`). With `develop` set:

- a chat with no parent, and an agent whose work goes out as a pull request, start from
  `upstream/develop`;
- `sb/main` is made from `develop`;
- a pull request goes into `develop` unless the agent names another base, and the approval's
  diff and the chat's branch in **Pull requests** compare with `develop`;
- the agents' instructions name the branch beside the repository.

Saving refuses a branch the repository doesn't have (when the server has its copy; a
repository added in the same save is checked when its first chat starts, which then warns
and starts from the default branch). Changing the branch moves `sb/main` to the new one while
`sb/main` holds no work accepted from agents (its tip is on the old branch upstream). With
accepted work it stays, and the coordinator gets a warning: an agent can merge the new branch
into its own and have that accepted. Chats already running keep the branch they started from.

<!-- source: internal/core/repobranch.go; internal/core/runtime.go (chatSpec); internal/core/base.go (ensureBase) -->

<!-- source: runner/git.ts:25-46 (prepareWorkspace); internal/core/env.go:446-458 (parentBranch); internal/core/runtime.go:350-356 -->

## Publishing

After every turn, the runner pushes the chat's committed work to `origin` (the mirror) as
`sb/<chat id>`. Other agents can then fetch `origin/sb/<chat id>`. Uncommitted changes stay
private to the chat.

A published branch **only moves forward**. A rewritten history is refused, never forced,
and the agent is told to merge instead. That protects work others may have built on. After
each publish the runner tells the server which commits it published, so a branch someone
rewinds later can be put back (see [Guarded against tampering](#guarded-against-tampering)).

<!-- source: runner/git.ts:89-131 (publishBranches); docs/STATUS.md "Multiple repositories per project" -->

## The project base, `sb/main`

The coordinator has no checkout and no branch of its own. Instead, each repository's mirror
has a branch **`sb/main`**, the project's base: the work accepted so far. Its agents (and
scheduled runs) start from it.

- It's made from the repository's branch (the project's, else upstream's default branch; the
  mirror's `HEAD` for a repository without a URL) the first time it's needed. With an upstream copy, the commit first recorded is
  always that branch's commit in the copy: a `sb/main` an agent made in the mirror before
  then is set back to it. Once recorded, a `sb/main` that disappears is put back as
  recorded, not made again.
- It **follows the repository's branch** as your team moves it on: before a chat starts
  (after Switchboard fetches the repository), `sb/main` goes to the branch's newest commit
  when it holds nothing the branch lacks. A chat that starts from `sb/main` therefore starts
  from the branch as it is now. While it holds work accepted from agents that the branch
  doesn't have yet (not pushed, or not merged), it stays where it is, since moving it would
  drop that work for the next chat, and the coordinator is told once. It follows again once
  that work is upstream, or once an agent merges `upstream/<branch>` into its branch and is
  accepted.
- Otherwise it only moves forward through the coordinator's `switchboard_accept(chat)`.
  Accept takes the commits the agent's **report** was made at (Switchboard records them
  when the agent reports), or a commit the coordinator names that is on the agent's branch. Commits
  the agent made after reporting aren't accepted by accident.
- It's **all or none** across repositories: either every repository with something new
  moves, or none does.
- If the agent's work doesn't contain the current base, accept refuses: accepting it would
  drop accepted work. An **integrator** agent (which starts from the base) merges the
  branch, verifies, and the coordinator accepts the integrator instead. If the base already
  has the work, there's nothing to do.
- Only the coordinator can accept, and only its own agents' work. Deleting chats never
  touches `sb/main`.

### Guarded against tampering

The mirror is writable by agents, so what counts is kept where they can't reach it: the
server records `sb/main`'s tip for each repository, and each chat's last published tip.
Every ten minutes, and before a chat starts, Switchboard checks the mirrors. If `sb/main`
isn't its recorded tip, or a chat's branch no longer contains what it last published (a
rewind or a force-push from inside a container), the branch is **put back** and the
coordinator's chat gets a warning naming the chat that ran last (likely, not certainly,
the one that did it).

<!-- source: internal/core/base.go:15-27,118-250,252-345; internal/core/prompts/workspace-lean.md; internal/core/runtime.go:693,795 -->

```mermaid
flowchart LR
  up[(upstream copy<br/>read-only)] -->|first use, then each start<br/>while nothing accepted is ahead| base[sb/main]
  base -->|agents start here| h1[sb/agent A]
  base --> h2[sb/agent B]
  base --> int[sb/integrator]
  h1 -->|merge| int
  h2 -->|merge| int
  int -->|accept: fast-forward only| base
  int -->|push_branch / open_pull_request<br/>with your permission| gh[(GitHub / GitLab)]
```

<!-- source: internal/core/base.go; internal/core/tools.go:352-393 -->

### Projects from before the lean coordinator

A coordinator that used to have a checkout comes up lean on its next start, keeping its
session. Its old branch, holding the work it merged, becomes the base when that's a
fast-forward (or there's no base yet); otherwise it stays on its branch and the coordinator
is told how to build on it. Its old checkouts move to `threads/<id>/work-before-lean`, so
nothing is lost.

<!-- source: internal/core/base.go:350-396 (goLean); internal/core/runtime.go:478-489 -->

## Getting work out

Agents have no Git credentials; `git push` to the real remote doesn't work from a
container. An agent uses `switchboard_push_branch` and `switchboard_open_pull_request`.
Switchboard exports the branch from the mirror in a throwaway container with no network,
checks the objects as it imports them into a host-only staging repository, and pushes from
there with your connection's token. Only the chat's own branch is force-updated on the
remote. Whether that happens without asking depends on your
[grants and approvals](grants-and-approvals.md).

<!-- source: internal/core/upstream.go; docs/STATUS.md "Git hosts, pushing and pull requests" -->

## Seeing what changed

The **Pull requests** view (Ctrl+P → Pull requests) has it all: open a request and its
**Changes** tab shows each file's diff. What the open chat committed that no request shows yet
is under the list, "On this chat's branch", per repository, compared with the default branch;
it updates after each turn.

The diff is read in a throwaway container that sees only that repository's mirror and upstream copy, read-only, and
never runs git in them. The branch is read from the mirror's ref files, as a commit id; a
branch that is a symbolic ref, or a link, shows "This branch isn't a plain commit;
Switchboard won't show or push it." (and a push refuses it too), so what you see is what
would be pushed. The objects come into a fresh repository through a fetch, which hashes and
checks each one, so an object file an agent overwrote with other bytes can't change the diff
(it shows the honest diff, or "Couldn't read the changes."). The default branch's side comes
from the host-only upstream copy, and only the chat's new objects are fetched; a repository
with no remote is fetched whole (about 2 seconds for a 90 MB repository). Nothing an agent
put in the mirror's config or attributes applies (a signature program, `-diff` to hide a
change, a replace ref showing other commits, a promisor remote), and the output's section
markers are a secret the container gets on stdin.

A push or pull request approval card has its own **Show changes**: the staged commit's
diff, read on the host from the stage repository the agent's request filled. That is
exactly what approving publishes, whatever the agent did to its branch since.

<!-- source: internal/core/changes.go (changesScript) -->

<!-- source: internal/core/changes.go; internal/api/api.go:383 (GET /threads/{id}/changes) -->
<!-- screenshot needed: a request's Changes tab with a file's diff -->
