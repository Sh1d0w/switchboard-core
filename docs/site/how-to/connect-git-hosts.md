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
| **Contents** · read & write | Clone the repositories you allow, and push agents' branches when you say so |
| **Pull requests** · read & write | Open pull requests for finished work, and follow them |
| **Issues** · read & write | Read and comment on issues |
| **Checks** · read | See whether a pull request's checks pass ([Agents' pull requests](../concepts/pull-requests.md)) |
| **Commit statuses** · read | The same, for CI that reports statuses |
| **Metadata** · read | List those repositories |

An app created before Issues, Checks and Commit statuses were added lacks them. In that case
add them under your app's **Permissions & events** on GitHub and accept the change. Until
then, checks show as unknown.

<!-- source: internal/core/connections.go (GitHubManifest) -->

1. **Create app on GitHub.** Your browser opens GitHub with a ready-made app; confirm its
   name.
2. GitHub asks **where to install it**: all repositories or only some.
3. Come back to Switchboard: the account turns ready by itself.

The browser flow goes through the server's own address
(`/connect/github/start` → GitHub → `/connect/github/callback`), so the browser on your
computer must reach the server at its public URL (your tailnet address). Each step is
authorised by a single-use random `state` that expires.

Switchboard reads the app's installations live with the app's key, so repositories you add
to the installation on GitHub show up without reconnecting.

<!-- source: internal/api/api.go (connectRoutes) -->

### With a fine-grained token

1. **Open GitHub token page**, pick the repositories Switchboard may use, and give the token
   these repository permissions:

   | Permission | Why |
   |---|---|
   | **Contents** · read & write | Clone and push agents' branches |
   | **Pull requests** · read & write | Open pull requests for finished work |
   | **Issues** · read & write | Read and comment on issues |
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

In **Project settings → General → Repositories → Add repository**, choose **From GitHub** or **From
GitLab** and search. Switchboard clones the repository on the control plane (a read-only
**upstream** copy, refreshed before every turn at most once a minute) and hands each chat its
own copy.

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
