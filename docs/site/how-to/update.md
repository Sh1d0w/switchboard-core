---
title: Update the server and app
description: Update the desktop app, then let it update the server; machines follow on their own, and chats keep running.
sidebar_position: 12
tags: [how-to, operations, updates]
---

# Update the server and app

`swbctl` (the server, its machines and the CLI, in one binary) carries a **SemVer version**
from the release tags. A release is `1.0.0` (or a release candidate, `1.0.0-rc.1`); any other
build is the next patch's development version, `1.0.1-dev.<commits since v1.0.0>+g<commit>`,
with `.dirty` for uncommitted changes, so it sorts after the release it counts from and before
the next one. The control plane and its machines compare versions by equality; the setup
script and `swbctl version --compare` order them. Releases are signed and published by the
release workflow (`docs/RELEASING.md` in the repository).

`scripts/version.sh` needs the whole history and a `vX.Y.Z` tag: in a shallow clone
(`git clone --depth 1`), a clone without tags, a copy without `.git` (a tarball), or a checkout
git refuses (owned by another user) it stops with what to do (`git fetch --unshallow`,
`git fetch --tags`, `git config --global --add safe.directory …`). To build without the
history, pass the version worked out where it is: `SB_VERSION=1.0.1-dev.5+g1e276b0 make build`
(it must be SemVer).

The apps number themselves from their own repositories. They compare the server's client API
level (`api` and `api_min` in `/whoami`), not its version.

```sh
make version
swbctl version            # this build's version, alone on one line
swbctl version --json     # and the levels it speaks (api, api_min, protocol, setup_schema)
```

Beside the version, each build speaks a **client API level**. A server serves a range of
levels, and an app or `swbctl` older than that range is refused with "update the app". See
[Versions and compatibility](../reference/versions.md).

<!-- source: scripts/version.sh; Makefile:12-19; internal/release/semver.go; internal/daemon/serve.go -->

## 1. Update the app

In the desktop app's checkout ([Sh1d0w/switchboard](https://github.com/Sh1d0w/switchboard)),
`git pull`, then install it again as its README says.

This rebuilds the package (the app) and installs it. The app pins one `swbctl` release
(`Sh1d0w/switchboard:swbctl.lock`); a newer app may pin a newer one, which it downloads the next
time it needs it ("Getting Switchboard's tools", [Install](../getting-started/install.md#1-install-the-app)).

## 2. Update the server

When you reconnect, the app reads the server's version and API levels (`GET /api/v1/whoami`)
and offers what fits, in **Settings → Server** (and, for an update, at the foot of the sidebar).
It updates a server only to the release it pins, the version shown as **Installs** in
Settings → Server, and only from an older release: never to an older one, and never from or to
a development build.

| You see | Meaning | What happens |
|---|---|---|
| **Update server** ("Update it to Switchboard 1.0.0") | The server runs an older release than the one the app pins | The app gets that release for the server's CPU with `swbctl release fetch --arch <its arch> --version <pinned> --json` (checked against the release's signed manifest; downloaded into `~/.cache/switchboard/releases/` when the CPU isn't this computer's), checks that the file is the one the app pins for that CPU and that the signature names it (nothing is uploaded otherwise), uploads `swbctl` and its `swbctl.sig`, asks the server to install it, and waits up to 90 s for that version to answer (a server that comes back as its old version: "the update didn't take"). Until the upload starts, **Stop** ends it. The server checks the signature and the upload, swaps it in atomically and restarts into it. |
| "installed there by a package" | The server is older, and its binary is where only root can write | Update the package on the server. |
| "from before Switchboard's releases" | The server runs a build from before the single binary (`0.1.0.r…`) | Update it once on its computer: run `swbctl setup server` for it again (or [By hand](#by-hand)). After that, the app updates it. |
| "The server is newer than this app: everything works" (a muted line) | The server speaks a newer API level than the app, inside the range it still serves | Nothing to do; an app update brings what's new. |
| **This app is too old for this server** (covers the window) | The server no longer serves the app's API level (it answers 426) | Update the app (its README: pull, install again). |
| **This server is too old for this app** (covers the window) | The server is below the oldest level the app works with | **Update server** when the app could offer it anyway: the server runs a release below the pin and is `updatable`, neither the server's version nor the pin is a development build, the server's version can be ordered (not `0.1.0.r…`), and the pin has hashes. Otherwise update it on its computer. |

When the server refuses an update, the app says why in its own words, by the refusal's `code`
([Refusal codes](../reference/rest-api.md#server-update-and-restart); by its words for a server
from before the codes): the last
update "hasn't proven itself yet" (wait a minute and try again, or read `journalctl --user -u
switchboard` on the server); the server runs a newer release than the one the app installs
(update the app instead); its version is from before the releases; it doesn't trust the key the
release is signed with, or the release didn't match its signature; the release doesn't run
there; or a package installed it. A refusal it has no words for is said plainly, without the
server's text.

While the app is too old for the server, it stops asking the server for its events (each request
would be refused) and asks `/whoami` every 30 s instead; once the server serves the app again
(it was updated, or went back), the app picks up where it was.

<!-- source: Sh1d0w/switchboard:src/backend.cpp (serverUpdate, updateServer, updateRefusal, compareApi); Sh1d0w/switchboard:src/ServerPane.qml; Sh1d0w/switchboard:src/VersionBlock.qml; Sh1d0w/switchboard:src/Sidebar.qml; internal/api/update.go -->

**Chats keep running** across the restart and reconnect.

A server update carries one file, `swbctl`: the server, the machines' binary and the CLI. The
server keeps the build it ran before beside the new one, as `swbctl.prev` until the new one
answers its own `/health`, then as `swbctl.old`: the last build that is known to have come up,
to go back to by hand ([Going back](#going-back)). Until it has answered, another update is
refused ("the last update hasn't proven itself yet"): try again in a moment.
A server on the single binary refuses the two files an app from before it uploads
(`switchboardd` and `sbctl`) with "this app is older than the server: update the app".

**From a terminal**, `swbctl server update` updates the server at `SB_ADDR`:

```sh
swbctl server update                 # to this swbctl's own version
swbctl server update --to latest     # the newest release
swbctl server update --to 1.0.0      # a release by name (never older than the server: below)
```

It downloads the release's `swbctl` for the server's CPU (`arch` in `whoami`), checks it
against the signed release manifest, uploads it with the manifest and signature, asks the
server to install it, and waits until `/health` reports the new version. With no `--to`, or
`--to latest`, it never installs an older version than the server has. `--json` prints NDJSON
events (`hello`, `progress`, `result`, then `done` or `error`). It downloads from the release's
public URLs, with no token or sign-in; `--from DIR` takes the release's files from a folder
instead.

**Only a development server you started with `-allow-unsigned-updates` takes any build.** A
server whose version has the development shape (`1.0.1-dev.5+g…`, `1.0.0-rc.1.dev.3+g…`, or
`dev`) and that was started with `swbctl serve -allow-unsigned-updates` (`make start` passes it)
takes any build, from an Owner device, which is how you update it with one of your own:
`swbctl server update --binary ./bin/swbctl`. Without the flag, a development server takes only
signed releases, as every other server does. A release build ignores the flag (it logs that it
did), so a development server updated to a release still starts. Every other server (a release,
`1.0.0` or `1.0.0-rc.1`, and any version of another shape, such as `1.0.0+local`) takes an update
only with its release's signed manifest, only when the binary's SHA-256 is the manifest's for its
CPU, and **never an older release than itself**: an older release may trust a release key that
was revoked since. `swbctl server update --to <older>` says so and stops; going back is done on
the server's computer ([Going back](#going-back)). A server that runs a release moves to a
pre-release (`1.1.0-rc.1`) only when asked for one by name: `swbctl server update --to
1.1.0-rc.1` asks; without `--to`, or with `--to latest`, it is refused. A server takes one upload
at a time, and installing the very build it runs is refused (it would push the last known-good
build out of `swbctl.old`). The server logs which kind it is when it starts (`updates: …`).

Over the API: `PUT /api/v1/server/update/swbctl` (the binary), `PUT
/api/v1/server/update/swbctl.sig` (its release's manifest and signature), then
`POST /api/v1/server/update`; or `POST /api/v1/server/restart`. An update asks for one
confirmation, for the install (the bootstrap secret, or one approval on another Owner device):
the uploads need none, and the install names their SHA-256s, so that approval covers exactly
what is installed. See the
[REST API](../reference/rest-api.md#server-update-and-restart).

<!-- source: internal/api/update.go; internal/cli/update.go; internal/release -->

## Paired devices only

A server released after 26 December 2026 serves **paired devices only**. Before, one set up in an
older version could still serve devices that weren't paired (its `optional` and `grace` modes).
At its first start on the new version such a server:

- with an Owner device: refuses every device that isn't paired. Paired ones carry on.
- with none: is locked until you claim it.

An app that isn't paired shows its pairing screen. Make a code on an Owner device (**Settings →
Security → Add a device**), or pair the first one with the bootstrap secret, which the server's
own shell shows:

```sh
swbctl auth bootstrap            # the secret that claims a server with no Owner
swbctl auth recover              # every device lost: a new secret, and every device revoked
```

Before you update, note:

- **If your only device is a phone that isn't paired, you need the server's shell** for that
  secret.
- **An app from before the pairing screen can't connect** until you update it.
- `swbctl` and your scripts need a token too: `swbctl auth claim` or `swbctl auth pair`.
- `-auth optional`, `-auth grace` and `-grace` in a service file are ignored, with a warning in
  its log: take them out.

<!-- source: internal/core/auth.go (InitAuth); internal/daemon/serve.go -->

## Update swbctl on your own computer

```sh
swbctl self-update                  # to the newest release
swbctl self-update --to 1.0.0       # a release by name
```

It downloads the release for this computer's CPU into `~/.cache/switchboard/releases`, checks
the signature and the hash, copies it beside the `swbctl` you ran (hashing it again), checks it
runs, and puts it in place, with the release's signature beside it as `swbctl.sig`, keeping the
previous one as `swbctl.old`. It never goes back to an older version unless you name it. A copy a
package installed (where only root writes) is updated with the package.

When the Switchboard server on this computer runs that same file (`switchboard.service`),
`self-update` refuses: replacing it would change the server's build at its next restart,
unannounced. Use `swbctl server update` instead, or `swbctl self-update --restart`, which
replaces it and restarts the server (the previous build is then `swbctl.prev` until the server
answers, as with `server update`). On a machine of a pool it refuses too: a machine takes its
server's build by itself. When systemd can't be asked which services run that file (no user
session), it refuses rather than guess; `--force` replaces it anyway.

<!-- source: internal/cli/update.go (selfUpdateEntry) -->

## 3. Machines follow on their own

A pool machine whose build differs from the control plane's downloads the control plane's
binary (`swbctl`) when it reconnects and restarts into it. The CLI on that computer moves with it.
Nothing to do.

This holds for a machine set up before the single binary too: it runs
`~/.local/bin/switchboardd machine` from `switchboard-machine.service`, takes the new binary over
that file and restarts with that same command line, which the single binary still understands
when it is started as `switchboardd` (as `swbctl machine serve`; `switchboardd [flags]` is
`swbctl serve`). The unit and the file keep their old names until you set the machine up again;
`switchboardd machine uninstall` still removes them.

**A machine runs only a signed release, unless it is a development build.** The control plane
serves the release's manifest and signature beside its binary (`GET /machine/v1/binary.sig`: the
`swbctl.sig` kept beside its own binary, the one that matches the build it runs). A machine whose
own version isn't of the development shape checks the binary against it before running it at
all, and refuses an unsigned or mismatched one, saying why in its log and, from its next try, in
Settings → Machines (`not taking the control plane's binary: …`), and stays on its build.
Since the control plane takes only machines of its own build, such a machine is then offline until its control plane serves a signature (or it is
updated by hand); this is also what a release machine meets under a development control plane,
which has no signature to serve. A development machine takes any binary from its control
plane, as before. A new machine's installer checks its first download the same way: the binary must match its
release's signed manifest, and verify against the signature, before it is installed (with no
signature it installs a development build, saying "Installing swbctl <version>, an unsigned
development build from <server>", and warns for any other). A machine keeps what it
followed the way a server keeps an update: the
release's signature beside its binary (`swbctl.sig`), and the build it replaced as `swbctl.old`
(with its `swbctl.old.sig`), to go back to by hand. **A release machine never goes back on its
own:** it refuses a signed release older than itself, as a server does (an older release may
trust a release key revoked since), logging `not taking the control plane's binary: … older than
this machine …`. So when you take the server back by hand ([Going back](#going-back)), take its
machines back by hand too. A release
control plane has the signature when it was installed by `swbctl server update`, `swbctl
self-update` or `swbctl setup server` (which says so when it couldn't find one); one put in
place another way needs its release's `swbctl.sig` beside it
(`~/.local/bin/swbctl.sig`), or its release machines won't follow it; it says so in its log when
it starts. A signature put there later is found at the next request, no restart needed.

**A machine on another kind of CPU** (an arm64 VM on a Mac, say) gets the server's own release for
its CPU: the server downloads it from GitHub, checks it against the release's signature, keeps it in
`<data>/releases` and serves it. The machine checks it again. Machines set up before this follow too,
with nothing to do on them. If the server can't reach GitHub, the machine's row in Settings →
Machines and `swbctl machine list` say so, and it is tried again. A server on a **development build**
has no release to download: when an update changes the runner or the machine protocol, such a
machine shows `outdated … update it by hand`: put a `swbctl` built from the server's commit
(`make dist ARCH=arm64`) in its `~/.local/bin` and restart `switchboard-machine`
([after a server update](arm-machines.md#after-a-server-update)).

When the update brings a new base image, the server builds it (and the project images on
next use); machines don't build anything (except one with another kind of CPU than the
server, which builds its own). A machine pulls the new base image from the server
once, with the first chat it starts after the update (or when it next needs the base image
for its own work), and then each project's new image as its chats start. Only the layers it
lacks travel.

<!-- source: internal/machine/update.go:19-70; internal/core/machineapi.go (hello); internal/core/machinerelease.go; internal/core/machineapi.go (GET /machine/v1/base); internal/machine/images.go (baseImage, chatImage) -->

## By hand

On a server you set up from the app (or with `swbctl setup`), the binary is
`~/.local/bin/swbctl` and the service is the systemd user unit `switchboard`. Set it up again
with the new swbctl, from your computer or on the server itself:

```sh
swbctl setup server box                                  # over SSH; --binary dist/swbctl-linux-arm64 for another CPU
swbctl setup server --here                               # on the server, with the new swbctl
```

The setup script keeps an installed server that's newer than the one you're installing
(`swbctl version --compare`). It puts the new one in place as an update does (`swbctl install-self`):
the build there before is kept as `~/.local/bin/swbctl.old` (unless it was this very build), and
it is refused while another update of that file runs. A `--binary` swbctl from before
`install-self` is refused: use a newer one. `make dist ARCH=amd64|arm64` in a checkout of switchboard-core builds
`dist/swbctl-linux-<arch>`.

A server set up before the single binary runs `~/.local/bin/switchboardd` from
`switchboardd.service`. The setup stops at its first step while that one is running or
enabled; stop and disable it first, so both don't try to listen on port 7777, then set it up
again:

```sh
systemctl --user disable --now switchboardd
swbctl setup server --here
```

For a development server: `git pull && make restart` (it runs `bin/swbctl serve`).

A new `swbctl` copied over a running server's file by hand takes effect when the server next
restarts: until then it runs, and gives its machines, the build it started with (machines get
the running program, not the file now at its path). Restart it right after the copy
(`systemctl --user restart switchboard`), or use `swbctl server update`, which does both. Put
the release's `swbctl.sig` beside it too (`swbctl release fetch --version V` writes it to
`~/.cache/switchboard/releases/V/swbctl.sig`), or machines that aren't development builds won't
take it.

<!-- source: internal/setup/setup-host.sh; internal/setup/engine.go; Makefile dist -->

## Updating from 1.14: workflows are removed

Server 1.14 had workflows and a Control Room. Later servers don't, and **the first start of one
deletes the saved workflows and the run history for good**. Going back to 1.14 doesn't bring them
back. Stop your running workflows in the Control Room before you update.

A run that is still going is stopped at that first start:

- Its agents end where they are. The run's chat, workspace and branch are kept, uncommitted changes
  and unpublished commits included, and the pull requests it opened stay open.
- Its question leaves the inbox, and so does an agent's proposal to save a workflow.
- One note in each project's feed on the Dashboard lists its runs that were stopped. A chat whose
  agent started one is told with its next message; no chat is woken.
- An agent on a machine that is offline is ended when the machine comes back.

Consult agents and everything else in progress carry on. Only `swbctl serve` does this: another
command that opens the database, such as `swbctl auth`, leaves it as it is.

<!-- source: internal/core/workflowremoval.go; internal/store/workflowremoval.go; internal/daemon/serve.go -->

## Going back

There is no automatic rollback: a new server may already have moved the database on, and an
older build refuses a database made by a newer one ("update Switchboard first"). A server never
goes back through the API either. On the server's computer:

- `swbctl.prev` (with `swbctl.prev.sig`) is there when the last update never answered its own
  `/health`: it is the build that ran before it.
- Otherwise `swbctl.old` (with `swbctl.old.sig`) is the build before the current one.

```sh
systemctl --user stop switchboard
cd ~/.local/bin
cp swbctl.prev swbctl && cp swbctl.prev.sig swbctl.sig   # or swbctl.old and swbctl.old.sig
rm -f swbctl.trial
systemctl --user start switchboard
```

If it then refuses the database ("made by a newer Switchboard"), restore the backup taken
before the update instead ([Back up and restore](backup-restore.md)), or go forward again.

Machines follow a newer build the server runs, never an older one on their own: a release
machine stays offline (`not taking the control plane's binary: … older than this machine`) until
it is taken back too. On each machine's computer:

```sh
systemctl --user stop switchboard-machine
cd ~/.local/bin
cp swbctl.old swbctl && cp swbctl.old.sig swbctl.sig   # the build it followed before
systemctl --user start switchboard-machine
```

(or set the machine up again). A development machine follows any build.

<!-- source: internal/release/rollout.go; internal/daemon/serve.go (passTrial) -->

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

<!-- source: internal/core/images.go:31-40; internal/core/runnerrenew.go (renewRunner); internal/core/imageshare.go (staleImage); internal/daemon/serve.go; internal/store/store.go (migrations) -->
