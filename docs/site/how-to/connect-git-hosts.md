---
title: Connect GitHub and GitLab
description: Let Switchboard list, clone and push your repositories with one or more GitHub accounts (a private GitHub App or a fine-grained token each) or a GitLab token.
sidebar_position: 3
tags: [how-to, git]
---

# Connect GitHub and GitLab

Connecting a Git host lets you pick repositories from a list when you create a project, and
lets Switchboard push agents' branches and open pull requests or merge requests for you.

Credentials stay on the control plane. Agents never see them: their containers get only the
repository files, and their branches are pushed by Switchboard.

![Settings → Connections](../assets/settings-connections.png)

<!-- source: Sh1d0w/switchboard:src/GitConnections.qml; internal/core/connections.go -->

## GitHub: one or more named accounts

You can connect several GitHub accounts, e.g. one for work and one of your own. Each gets a
**name** ("Work", "Personal": required, unique, at most 60 characters) that shows wherever
you pick a repository, and signs in one of two ways:

| | GitHub App (recommended) | Fine-grained token |
|---|---|---|
| Set up | A private app created for you in the browser | A token you create on GitHub and paste |
| Pushes and pull requests show as | the app | you |
| Expires | no (short-lived tokens, renewed by Switchboard) | yes; Switchboard warns you a week before |
| Sees check runs (GitHub Actions) | yes | no: GitHub has no Checks permission for these tokens |

**Settings → Connections → GitHub → Add GitHub account** (with no account yet, the form is
already open): type the name, choose how it signs in, **Continue**. Every step has **Back**
and **Cancel**.

### With a GitHub App

Switchboard creates a **GitHub App that belongs to your account**, private, with no webhooks,
asking only for:

| Permission | Why |
|---|---|
| **Contents** · read & write | Clone the repositories you allow, and push the agents' branches ([what needs your permission](push-and-prs.md)) |
| **Pull requests** · read & write | Open pull requests for finished work, and follow them |
| **Issues** · read & write | Read and comment on issues |
| **Workflows** · read & write | Push branches that change GitHub Actions workflows (`.github/workflows`) |
| **Checks** · read | See whether a pull request's checks pass ([Agents' pull requests](../concepts/pull-requests.md)) |
| **Commit statuses** · read | The same, for CI that reports statuses |
| **Metadata** · read | List those repositories |

**Workflows lets an agent's push change what GitHub Actions runs.** GitHub may run a changed
workflow as soon as the branch is pushed, before anyone reviews it. The run gets the secrets the
repository can use (its own and those its organization shares with it), its self-hosted runners,
and a `GITHUB_TOKEN`. Started agents push their own branch as a draft pull request without
asking.

- **To limit it:** protect the default branch, keep the repository's default workflow permission
  read-only (**Settings → Actions → General**), and keep sensitive secrets in GitHub environments
  that need a reviewer.
- **To stop agents changing the workflow files,** set **Workflows** to **No access** on your app:
  pushes that change one are then refused, and everything else works. Workflows that run a
  branch's code (its tests, its build scripts) still run what an agent pushed.

Switchboard doesn't ask for **Actions**: that separate permission is for starting, re-running
and cancelling workflow runs, which it has no tool for. A workflow that runs on push or on pull
requests starts by itself.

<!-- source: internal/core/connections.go (GitHubManifest) -->

1. **Create app on GitHub.** Your browser opens GitHub with a ready-made app; confirm its
   name.
2. GitHub asks **where to install it**: all repositories or only some.
3. Come back to Switchboard: the account turns ready by itself.
4. Optional: the last page, "GitHub is connected", offers to
   [give the app Switchboard's icon](#give-the-app-switchboards-icon). You can skip it, or do
   it later.

The browser flow goes through the server's own address
(`/connect/github/start` → GitHub → `/connect/github/callback` → GitHub →
`/connect/github/installed`), so the browser on your computer must reach the server at its
public URL (your tailnet address). The steps that create or save something are authorised by
a single-use random `state` that expires.

Switchboard reads the app's installations live with the app's key, so repositories you add
to the installation on GitHub show up without reconnecting.

<!-- source: internal/api/api.go (connectRoutes) -->

### Add a permission to an app you created earlier

GitHub never gives an existing app new permissions by itself. An app created before Issues,
Checks, Commit statuses or Workflows were added lacks them: checks show as unknown, and a push
that changes a workflow is refused. You don't need to reinstall or reconnect it:

1. On GitHub, open **Settings → Developer settings → GitHub Apps**, click **Edit** next to your
   Switchboard app, then **Permissions & events**. (An organization's app is under the
   organization's settings.)
2. Under **Repository permissions**, set what's missing from the table above, such as
   **Workflows: Read and write**, and click **Save changes**.
3. Accept it on every account the app is installed on: open **Settings → Applications →
   Installed GitHub Apps** (an organization: its **Settings → GitHub Apps**), click
   **Configure** next to the app, and review and accept the requested permissions. GitHub also
   emails the account's owner. Until then the app keeps its old permissions.
4. Try again. Switchboard may still hold a GitHub token made before the change, for up to an
   hour; a push or merge refused for a missing Workflows permission drops it, so the next one
   uses a new token.

<!-- source: internal/core/upstream.go (workflowPushRefused); internal/core/issues.go (workflowsRefused, githubWorkflowsHint) -->

### Give the app Switchboard's icon

A new GitHub App has no logo, so GitHub shows a generated pattern (an identicon) next to
everything the app does: the pull requests your agents open, their comments and reviews. It
already carries the name "Switchboard …". To show Switchboard's icon instead, upload it once:

1. On the "GitHub is connected" page, click **Download the icon** (`switchboard-icon.png`, a
   512 × 512 PNG).
2. Click **Open the app's settings on GitHub**. With several GitHub App accounts, the page has a
   link for each, by name.
3. Under **Display information**, click **Upload a logo**, pick the file, and click
   **Set new avatar**.

GitHub has no manifest field or API for an app's logo, so Switchboard can't set it for you.
Skipping it changes nothing else.

**For an app you connected earlier**, click **Set its icon on GitHub** on the account's row in
**Settings → Connections → GitHub** (the image icon on the desktop; on Android, **Settings →
Connections → Git hosts**): it opens the same step for that app in your browser. You can also
open `<server>/connect/github/icon` in your browser
(e.g. `http://127.0.0.1:7777/connect/github/icon` on the server's computer): it shows the step
for each GitHub App account. A server older than this page (1.0.0-rc.1 and before) answers
"404 page not found" there: update the server first. Or do it on GitHub alone: download the icon from
`<server>/connect/github/logo.png`, then on
GitHub open **Settings → Developer settings → GitHub Apps**, click **Edit** next to the
Switchboard app, and upload it under **Display information**.

The link goes to the app's settings under your account
(`https://github.com/settings/apps/<app>`). For an app that belongs to an organization it goes
to `https://github.com/organizations/<org>/settings/apps/<app>`; if you moved the app to an
organization after connecting it, open it from the organization's settings.

The icon also shows on agents' commits. In a repository the app reaches, agents commit as the
app's bot account, `<app>[bot]` with the address GitHub gives it
(`<bot user id>+<app>[bot]@users.noreply.github.com`), so GitHub links each commit to the app
and shows its picture; which chat made it is in the commit message, a
`Switchboard-Chat: <chat id>` line at the end. Switchboard looks the bot's id up when you
connect the app (for an app connected earlier, when a chat first needs it) and keeps it with
the app's credentials. Until GitHub has answered (it was unreachable, or its rate limit was
reached; Switchboard asks again after 10 minutes), commits carry the chat's own identity, as
with a token below. See [Who agents' commits are by](push-and-prs.md#who-agents-commits-are-by).

<!-- source: internal/api/api.go (connectRoutes, iconStep); internal/core/connections.go (githubAppSettings, GitHubApps); docs/images/logo.go; scripts/logo-png.sh; internal/core/ghbot.go (commitIdentity); runner/git.ts (commitIdentity, COMMIT_HOOK) -->

### With a fine-grained token

1. **Open GitHub token page**, pick the repositories Switchboard may use, and give the token
   these repository permissions:

   | Permission | Why |
   |---|---|
   | **Contents** · read & write | Clone and push agents' branches |
   | **Pull requests** · read & write | Open pull requests for finished work |
   | **Issues** · read & write | Read and comment on issues |
   | **Workflows** · read & write | Optional: push branches that change GitHub Actions workflows |
   | **Commit statuses** · read | See results that CI reports as statuses |
   | **Metadata** · read | List those repositories (GitHub adds it by itself) |

2. **I have a token** → paste it → **Connect**. Switchboard checks it right away and shows
   which GitHub account it belongs to and when it expires.

If the name was taken meanwhile, the form goes back to the name and keeps the token you
pasted.

<!-- source: Sh1d0w/switchboard:src/GitConnections.qml; internal/core/connections.go (ConnectGitHubToken) -->

### Rename an account, replace its token

Each account's row has:

- **Rename** (the pencil): change the name in place.
- **Replace token** (the key; token accounts only): paste a new token **for the same GitHub
  account**. The connection keeps its name, and the projects that use it keep working. Use
  this when a token is about to expire, has expired ("Token expired") or was revoked ("Token
  not accepted"). Don't disconnect the account for that: its projects would lose their
  repositories' access. A token of another GitHub account is refused; add that one as a new
  account instead.

Over the API, both are `PATCH /api/v1/connections/{id}` with `{"name": "…"}` and/or
`{"token": "…"}`; a taken name answers 409.

<!-- source: Sh1d0w/switchboard:src/GitConnections.qml (rename, replaceToken); internal/core/connections.go (RenameConnection, ReplaceToken); internal/api/api.go -->

## GitLab: a personal access token

1. **Settings → Connections → GitLab**, then **gitlab.com** or **Self-hosted** with its
   URL (must be `https://`) → **Continue**.
2. **Open GitLab token page.** The token's name (`Switchboard`) and scopes are pre-filled:
   `api`, `read_repository`, `write_repository`. Create it and copy it.
3. **I have a token** → paste → **Connect**. You'll see "Connected · @you" and a repository
   count.

Over the API:

```sh
curl -s -H 'Content-Type: application/json' \
  -d '{"base_url":"https://gitlab.com","token":"glpat-…"}' \
  http://127.0.0.1:7777/api/v1/connections/gitlab
```

<!-- source: Sh1d0w/switchboard:src/GitConnections.qml:330-341; internal/core/connections.go:350-365; internal/api/api.go:617-630 -->

## Use it in a project

In **Project settings → General → Repositories → Add repository**, pick a connected account — or
**Add from URL** — and search. Switchboard clones the repository on the control plane (a read-only
**upstream** copy, refreshed before every turn at most once a minute) and hands each chat its
own copy.

### The branch the project works on

Each repository row has a **Branch** field. Empty, the project works on the repository's
default branch, as GitHub or GitLab names it. Type another branch, `develop` say, when that's
where your team's work goes: agents then start from it, their pull requests go into it (unless
an agent names another base), and what a chat has on its branch is compared with it. Saving refuses a branch the
repository doesn't have. See [Branches and the project base](../concepts/branches-and-base.md#the-repositorys-branch).

You can also add any repository **by URL**. Don't put credentials in the URL (Switchboard
refuses `https://user:token@…`); connect the host instead. For an SSH URL without a
connection, the server clones with its own user's SSH setup.

<!-- source: internal/core/env.go:36-77,250-272; internal/core/upstream.go -->

## How tokens are used

- Tokens are encrypted in the database (see [Back up and restore](backup-restore.md) for why
  `vault.key` matters).
- A token reaches git only through the environment of one command (`GIT_CONFIG_*`), never in
  its arguments, and only for its own host.
- Pushing never runs host git in an agent-writable repository: the branch is exported in a
  throwaway container with no network, checked as it's imported into a host-only staging
  repository, and pushed from there. Only the chat's own branch is force-updated on the
  remote.

<!-- source: internal/core/env.go:36-45; internal/core/upstream.go; docs/STATUS.md "Git hosts, pushing and pull requests" -->

## Remove a connection

Remove it in **Settings → Connections** (**Disconnect**), or `DELETE /api/v1/connections/{id}`.
Projects that use the connection lose their access through it. For a GitHub App, also
uninstall or delete the app on GitHub if you no longer want it there; for a token, revoke it
on GitHub.

Next: [push and open pull requests](push-and-prs.md).
