---
title: Push and open pull requests
description: Get agents' work onto GitHub or GitLab, as the agents' own draft pull requests, with your permission on the message, or by approving the exact commit.
sidebar_position: 8
tags: [how-to, git]
---

# Push and open pull requests

Agents have no Git credentials, so `git push` to GitHub or GitLab doesn't work from a
container. They ask Switchboard instead, with two tools:

| Tool | What it does |
|---|---|
| `switchboard_push_branch` | Push the chat's committed branch to the repository's real remote. Optional `repo`, and `branch` (the remote branch name; defaults to the chat's own). |
| `switchboard_open_pull_request` | Push the branch and open a pull request (GitHub) or merge request (GitLab). `title` required; `body` (markdown) and `base` (target; defaults to the default branch) optional. If one is already open for the branch, it gets the new commits. |

<!-- source: internal/core/tools.go:74-77,395-425 -->

You need a [connected Git host](connect-git-hosts.md) for the repository.

**An agent the coordinator started needs no permission for its own work:** it opens a draft pull
request of its own branch, and pushes to that branch while the request is open
([Agents' pull requests](../concepts/pull-requests.md)). The rest of this page is for everything
else: a plain chat, another branch, or a request that isn't a draft.

## The quick way: allow it in your message

1. Open the chat that did the work: an agent, an integrator, or a plain chat. (Or ask the
   coordinator; see below.)
2. Type *"Push your branch and open a PR."*
3. The composer shows **Allow: push · open PR/MR**. Click **open PR/MR** (it turns on push
   too), then send.
4. The agent commits, makes sure the tests pass, and calls the tools. You get a
   **"Pushed sb/… to …"** card and an **"Opened pull request #N"** card with a link.

From the terminal:

```sh
swbctl send <chat-id> --allow push,pr "Push your branch and open a PR against main"
```

The permission lasts for this turn only (two hours at most) and covers only the chat's own
branch.

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:461-478; internal/store/store.go:1418-1429 -->

## Through the coordinator

The coordinator has no branch, so it can't push. Ask it anyway: *"Merge the agents' work,
run the tests, and open a PR."* With the chips on your message, it passes your permission on
to the integrator agent it starts for this, which pushes its own branch without asking.
Without the chips, the integrator can still open its own draft; anything else becomes an approval
card in the coordinator's tree, and the coordinator hears the result.

<!-- source: internal/core/tools.go:353-356; internal/core/base.go:38-48 -->

## Without permission: approve the exact commit

If your message didn't allow it (and it isn't a started agent's own draft), or the agent wants to
push to a branch other than its own, you get an **approval card** in the chat and under **Needs you**:

- it names the repository, branch and the **exact commit** Switchboard staged;
- **Show changes** unfolds that commit's diff, read from Switchboard's staged copy: what
  approving publishes, file by file;
- **Approve** publishes exactly that commit, even if the agent committed more since;
- **Deny** refuses, and the agent is told.

```sh
swbctl inbox
swbctl approve <inbox-id>      # or: swbctl deny <inbox-id>
```

<!-- source: internal/core/tools.go:376-393; internal/cli -->

## What gets pushed, and how

- The chat's branch `sb/<chat id>` (or the name it chose), from the project's mirror.
- Switchboard exports it in a throwaway container with no network, imports it with object
  checks into a host-only staging repository, and pushes from there with your connection's
  token. Host git never runs in a repository an agent can write.
- Only that branch is force-updated on the remote. Nothing else on your remote is touched.

<!-- source: internal/core/upstream.go; docs/STATUS.md "Pushing" -->

## Who agents' commits are by

| The repository is reached through | Commits are by |
|---|---|
| A GitHub App connection | The app's bot, `<app>[bot]` `<bot user id>+<app>[bot]@users.noreply.github.com`: GitHub links them to the app and shows its icon |
| A GitHub token, GitLab, or no connection | "Switchboard agent `<chat id>`" `<chat id>@switchboard.local`, an address that belongs to no account |

A token acts as the person who made it, so commits aren't given that person's address: an
agent's commit would pass as theirs. Either way, every commit an agent makes ends with one line
naming its chat:

```text
Fix the login redirect

Switchboard-Chat: a1b2c3d4
```

The line is added by Switchboard's git hooks in the agent's container, so it's there however the
agent commits (`git commit -m`, `--amend`, `--no-verify`, merges, cherry-picks, reverts,
rebases), and exactly once: an amend or a rebase replaces it, naming the chat that wrote the
commit last. The repository's own hooks (husky's, `.git/hooks`) still run first, and can still
refuse a commit. Nothing else is added: no `Co-Authored-By`. Commits made before this (in
workspaces of earlier chats) keep their old author and have no such line; Switchboard still tells
them apart by their committer address. Switchboard itself makes no commits on your branches:
it only moves them.

<!-- source: internal/core/ghbot.go (commitIdentity); internal/core/runtime.go (repoSpec); runner/git.ts (commitIdentity, COMMIT_HOOK, offBranch) -->

## Good pull requests

Agents are told to write PR titles and descriptions a reviewer can act on: what changed, why,
and how it was verified. Mention your own conventions in project memory ("PR titles in the
imperative, link the issue") and every agent follows them.

<!-- source: internal/core/prompts/common.md "Push and pull requests" -->

## Troubleshooting

- **"you have no checkout or branch to push"**: you asked the coordinator to push directly.
  It needs an agent; ask it to have one do it.
- **The push was rejected by the remote**: branch protection, or the GitHub App isn't
  installed on that repository. Check the installation on GitHub.
- **"it changes a GitHub Actions workflow (…), which needs the Workflows permission"**: the GitHub App
  was created before Switchboard asked for it, or the token lacks it.
  [Add it to the app](connect-git-hosts.md#add-a-permission-to-an-app-you-created-earlier), or
  edit the token, and push again.
- **No chips appear**: they show only when your text mentions push, publish, a pull request,
  a merge request, PR or MR.
