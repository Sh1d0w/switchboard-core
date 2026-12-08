---
title: Update the server and app
description: Update the desktop app, then let it update the server; machines follow on their own, and chats keep running.
sidebar_position: 12
tags: [how-to, operations, updates]
---

# Update the server and app

Everything in Switchboard carries **one version**, from git: `<VERSION>.r<commits>.g<commit>`
(for example `0.1.0.r57.g1e276b0`), with `.dirty` for a build with uncommitted changes. A
higher `r` is newer. The app, the server it carries, the control plane and the machines all
compare this version. The commit is always its first 7 characters, so every full clone of a
commit builds the same version.

`scripts/version.sh` needs the whole history: in a shallow clone (`git clone --depth 1`), a
copy without `.git` (a tarball), or a checkout git refuses (owned by another user) it stops
with what to do (`git fetch --unshallow`, `git config --global --add safe.directory …`). To
build without the history, pass the version worked out where it is: `SB_VERSION=0.1.0.r57.g1e276b0 make build`.

The Android app numbers itself the same way from its own repository (`versionCode` is its `r`).
It compares the server's client API level (`api` in `/whoami`), not this version.

```sh
make version
switchboardd version
```

<!-- source: scripts/version.sh; Makefile:12-16; cmd/switchboardd/main.go:33-36 -->

## 1. Update the app

```sh
git pull
make install
```

This rebuilds the package (the app, plus `switchboardd` and `swbctl` for this computer and
for servers) and installs it.

## 2. Update the server

When you reconnect, the app compares its version with the server's (`GET /api/v1/whoami`)
and offers what fits, in the sidebar and in **Settings → Server**:

| You see | Meaning | What happens |
|---|---|---|
| **Update the server to this version** | The server is older | The app uploads the server it carries for the server's CPU; the server checks the upload runs there and is that version, swaps it in atomically, and restarts into it. |
| **Restart the server to update it** | A newer version is already installed on this computer (the package updated it) | The server restarts into the installed binary. |
| "installed there by a package" | The server's binary is where only root can write | Update the package on the server. |
| **This app is older than the server** | — | Update the app (`make install`). |

<!-- source: clients/desktop/src/ServerPane.qml:81-114; clients/desktop/src/Sidebar.qml:108; internal/api/update.go:21-243 -->

**Chats keep running** across the restart and reconnect. The previous server is kept beside
the new one as `switchboardd.old`, so you can go back by hand.

Over the API: `PUT /api/v1/server/update/{file}` (the binaries), then
`POST /api/v1/server/update`; or `POST /api/v1/server/restart`.

The CLI was called `sbctl` until it clashed with Arch's Secure Boot `sbctl`; it is `swbctl`
now. Updating a server that still has `sbctl` works as before: the server ends up with
`swbctl` beside `switchboardd`, and its own old `sbctl` goes (another program called `sbctl`
is left alone). Setting a server up again does the same in `~/.local/bin` when it installs
(not when the server there is newer than the app's, which it keeps as it is). Scripts or
tool settings of yours that call `sbctl` need the new name.

<!-- source: internal/api/update.go:153-160,217-243 -->

## 3. Machines follow on their own

A pool machine whose build differs from the control plane's downloads the control plane's
binary when it reconnects and restarts into it, as long as it has the server's kind of CPU.
Nothing to do.

When the update brings a new base image, the server builds it (and the project images on
next use); machines don't build anything (except one with another kind of CPU than the
server, which builds its own). A machine pulls the new base image from the server
once, with the first chat it starts after the update (or when it next needs the base image
for its own work), and then each project's new image as its chats start. Only the layers it
lacks travel.

<!-- source: internal/machine/update.go:19-70; internal/core/machineapi.go:75-95; internal/core/machineapi.go (GET /machine/v1/base); internal/machine/images.go (baseImage, chatImage) -->

## By hand

On a server you set up from the app (or with `setup-host.sh`), the binaries are in
`~/.local/bin` and the service is a systemd user unit:

```sh
make server-bundle ARCH=amd64
scp dist/switchboard-server-linux-amd64.tar.gz box:
ssh box 'tar xzf switchboard-server-linux-amd64.tar.gz && cd linux-amd64 && ./setup-host.sh server'
```

The setup script keeps an installed server that's newer than the one you're installing.

For a development server: `git pull && make restart`.

<!-- source: scripts/setup-host.sh:131-142; Makefile -->

## What updates don't touch

- **The base image** is rebuilt only when its Dockerfile changes (its tag is a hash of it);
  then project images are rebuilt on next use, on the server, and machines pull them.
- **The runner** inside containers is mounted from the server, and each container is labelled
  with the runner it started with (`switchboard.runner`) and its image (`switchboard.image`).
  A chat that kept running across the update keeps its old runner and image until it next
  gets work: then, while it's idle (no turn under way), its container is restarted with the
  new runner, on the project's current image, before the message is handed over. The agent's
  session carries on. This works the same for chats on pool machines. Containers from before
  the image label are restarted once, on their next message.
- **Your data**: the database migrates itself on start.

<!-- source: internal/core/images.go:31-40; internal/core/runnerrenew.go (renewRunner); internal/core/imageshare.go (staleImage); cmd/switchboardd/main.go:69-82; internal/store/store.go (migrations) -->
