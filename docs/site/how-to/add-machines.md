---
title: Add machines
description: Add Linux computers (x86-64 or arm64) to the pool that runs chats, label them, watch their load, and pause or remove (uninstall) them.
sidebar_position: 6
tags: [how-to, machines, operations]
---

# Add machines

Chats run in Docker on a pool of machines. The control plane's own computer is the first,
**This machine**. Add more Linux computers on the server's network (its tailnet or mesh) to
run more chats at once, or to give some projects bigger hardware.

![Settings → Machines with three machines, one offline](../assets/machines-pane.png)

<!-- source: internal/core/machines.go; Sh1d0w/switchboard:src/MachinesPane.qml -->

## Before you start

- The machine runs **Linux on x86-64 or arm64** with systemd, and your user there can use `sudo`.
  The setup installs what's missing: git, Docker, Tailscale when the server is on Tailscale, and
  what [Docker for agents](docker-for-agents.md) needs where the hardware has it. It is tried on
  Debian 13 and Ubuntu 24.04. An Apple Silicon Mac needs only Docker Desktop: [Use a Mac as a
  machine](mac-machines.md); the rest of this page is about Linux.
- Agents never run as root. Where the machine agent runs as root, it makes the `sb-chat`
  system user (no login, no home, no sudo) at start, and chats run as it; otherwise they run
  as the user the agent runs as. See [Containers](../concepts/containers.md).
- Docker runs **on the machine itself, as the system daemon** (what the setup installs). It
  pulls the base image through the machine agent on `127.0.0.1`, which a rootless Docker,
  Docker Desktop or a remote Docker host can't reach, and builds the projects' images on it.
  The server's own Docker needs the same, since it pushes the base image the same way.
- The control plane must be reachable from it on the server's network, so the machine's
  token and its chats' secrets never travel in the clear:
  - **Tailscale:** over HTTPS (a server set up from the app already is; for one you started
    with `make start`: `tailscale serve --bg 7777`, and start the daemon with
    `PUBLIC_URL=https://<server>.<tailnet>.ts.net`).
  - **Headscale, WireGuard, NetBird, ZeroTier, Nebula:** join the machine to the same mesh
    first. It then reaches the server at its mesh address over plain http (the mesh encrypts
    it): the install command carries `--plain-ok`, which allows http to that **IP
    address** only, and only because the server's main address is one of its mesh
    listeners. A name is never allowed over plain http. The setup, the installer and the
    agent (before every connection) check that the route to that address goes out of a mesh
    interface (WireGuard or tun/tap, no default route) and bind to it: while the mesh is down,
    or if the machine's LAN uses the same range, nothing is sent. Check it by hand with
    `SB_SERVER=http://10.8.0.1:7777 SB_PLAIN_OK=1 swbctl machine check`.
  - **Local only / SSH tunnel:** the server can't be reached from other computers, and
    Settings → Machines says so. A machine can still join over its own tunnel: run
    `ssh -N -L 7777:127.0.0.1:7777 you@server` on it (kept up by a service) and use
    `http://127.0.0.1:7777` as the server address.

See [Choose the server's network](networks.md).

### Docker: Docker CE, kept up to date, with live-restore

The setup (and **Set up again**) installs **Docker CE** from Docker's own repository
(`docker-ce`, `docker-ce-cli`, `containerd.io` and the buildx and compose plugins), with
Docker's installer, on Debian, Ubuntu, Fedora and the other distributions it supports; on
Arch it installs Arch's `docker` package (with buildx and compose), which pacman keeps up to
date.

- **A distribution's own Docker** (Debian's and Ubuntu's `docker.io`, Fedora's `moby-engine`)
  is older than Docker CE (Debian 13's `docker.io` 26.1.5 with buildx 0.13 can't prune the
  build cache by its steps' descriptions: Switchboard then lists its records and prunes its own
  one by one, which works but is slower). The setup removes it (removed, not purged: images, volumes and containers in `/var/lib/docker`
  stay) and installs Docker CE in its place.
- **Docker CE with an update**: the setup installs it, and any plugin an older install lacks.
- Both restart Docker (and its containerd). The move, and an update to a new minor or major
  release, **wait while chats run**: the step says "N chats are running: the update waits
  until they stop", and **Set up again** does it once they have. Docker keeps containers
  running through a restart only with live-restore and only between patch releases, and the
  move swaps containerd itself.
- **A patch release** (29.10.0 to 29.10.2) with live-restore on goes ahead while chats run:
  measured on Debian 13, a running container kept its process, published port, `exec` and
  logs through the update and the restart of Docker and containerd.
- **The move never leaves a computer without a Docker**: Docker's installer is downloaded and
  its repository checked before anything is stopped or removed ("nothing was changed" when
  either fails), and if Docker CE then doesn't install, the distribution's packages are
  installed again and started, and the step fails saying whether that Docker runs again.
- **An update that can't be installed** (a held `docker-ce`, apt locked by another run) doesn't
  fail the setup while Docker still answers: the step says "the update to N couldn't be
  installed (…); Docker was left as it is".
- **Other containers on that Docker** (your own, not Switchboard's) hold the move, and an
  update that would stop them, back too: the step names them (the first 10) and says how to
  go on: stop them and **Set up again**, or run the setup again with `--move-docker-anyway`
  (at the end of the install command, `swbctl setup … --move-docker-anyway`, or `sudo swbctl docker-config update
  --move-docker-anyway`), which goes ahead; the step then names those the restart stopped
  (live-restore can keep them running through it; those with a restart policy come back). A patch update with live-restore on keeps them running, so it doesn't wait for them.
  Chats still make it wait, flag or not.
- A Docker from a snap, Docker Desktop, a static install, or an rpm distribution without
  `dnf` is left as it is.

It then turns on Docker's **live-restore**, so containers keep running while Docker
restarts or updates: it adds `"live-restore": true` to `/etc/docker/daemon.json`, keeping
every other setting as it is (the file as it was is kept as `daemon.json.before-switchboard`),
and applies it with a reload, which leaves running containers alone. It is left off, and the
step says why, when the file isn't valid JSON (fix it, then **Set up again**), when Docker
runs in swarm mode (which can't have it), for a rootless Docker or a snap (their own
settings), when `--live-restore` is already on `dockerd`'s command line (Docker refuses to
start with a setting given both ways), and when Docker's own check (`dockerd --validate`,
Docker 23 on) refuses the file with the setting added. The file keeps its owner and mode
(one kept private stays private), and a link to it is followed, not replaced.

Where the network's only DNS servers are ones Docker's image builds can't reach (a router's
link-local `fe80::…`, or IPv6 ones while Docker has no IPv6), the setup also adds
`"dns": ["8.8.8.8", "8.8.4.4"]` to that file, Google's public servers, which `docker run` uses there
anyway. That takes a restart of Docker: with live-restore on, containers run on, and an image build
under way is stopped; without it, it waits while containers run. A `dns` you set yourself is kept.
The setting stays when the computer moves to another network: to undo it, remove `dns` from the file and
restart Docker.

To run only this step on a computer, as root: `sudo swbctl docker-config update` (the same
waits and reasons, `--move-docker-anyway` as above; nothing else is changed).

**Settings → Machines** shows each machine's Docker version and where it came from, and says
when something is to be done, with that command to copy: "Docker 26.1.5 is the distribution's (docker.io), older than
Docker CE: Set up again installs Docker CE", "an update is available (29.2.1): Set up again",
"live-restore is off", or that Switchboard's build cache couldn't be pruned (with why).
A machine reads its Docker again every 10 minutes, and at once when Docker's settings, its
binary or its socket change, and tells the server with its next poll: a notice that Set up
again fixed goes away within about 30 seconds, draining or not.

<!-- source: internal/setup/setup-host.sh (docker step, docker_restart); internal/api/network.go (machineCreated, plainOK); internal/machine/agent.go (secureServer); internal/api/assets/install-machine.sh; internal/core/dockerhost.go; internal/cli/setupcmd.go (docker-config) -->

## Add a machine

Two ways, with the same result. **Over SSH** the app does everything, if you can reach the computer
with `ssh`. **With the install command** you paste one line into the computer's own terminal.

### Over SSH, from the app

1. **Settings → Machines → Add a machine**: a name, optional labels (for example `gpu`), and
   its SSH address (`user@host`).
2. **Set it up.** Over SSH, with your keys, the app installs what's missing there, installs
   `swbctl` and the machine service (`swbctl machine serve`, the systemd user unit
   `switchboard-machine`), and joins the pool.
   It asks for a sudo password or a Tailscale approval only if it needs one. On a server
   that isn't on Tailscale, the machine must already be on its mesh: the setup only checks it
   can reach the server.

   **Tailnet Lock or device approval on your tailnet?** After signing in, the machine has no
   connection until an admin approves it (device approval: approve it under **Machines** in
   Tailscale's admin console) or a signing device signs it (Tailnet Lock), so the setup waits,
   up to 30 minutes for each. Under Tailnet Lock it shows the command to run on one of your
   signing devices, `tailscale lock sign nodekey:… tlpub:…`, with a copy button; the admin
   console gives it too (**Machines**, the locked-out device, **Sign machine**). If this
   computer is a signing device, the card names the device as this computer's Tailscale sees
   it ("box (100.64.0.7)") once it shows up held back, and **Sign from this computer** signs
   it, after checking again that it's still held back and still the same device. Sign it
   only if that's the machine you're adding. Either way the setup continues by itself.
   Adding a machine needs a **confirmation**, since its token lets a computer run your chats
   and hold their secrets: approve it on another Owner device, or enter the bootstrap secret.
3. Within seconds the machine shows **online** with its CPUs and memory.

### With the install command

1. **Settings → Machines → Add a machine**, a name and optional labels, then **Install it by hand**.
   Confirm it on another Owner device or with the bootstrap secret. You get a **machine token**
   (`sbm_…`, shown once) and a command. `swbctl machine add big-box --label gpu --capacity 8` prints
   the same two.
2. Paste the command into a terminal on the new computer, as your own user:

   ```sh
   if command -v curl >/dev/null; then curl -fsSL https://raw.githubusercontent.com/Sh1d0w/switchboard-core/v<version>/scripts/add-machine.sh; else wget -nv -O- https://raw.githubusercontent.com/Sh1d0w/switchboard-core/v<version>/scripts/add-machine.sh; fi | sh -s -- <version> https://<server>.<tailnet>.ts.net
   ```

3. Answer what it asks: the token, your `sudo` password if you have one, and Tailscale's sign-in
   link. If your tailnet uses device approval or Tailnet Lock, approve or sign the computer too: it
   waits up to 30 minutes for each.
4. It ends with **It's ready** once the machine is online, with [Docker for agents](docker-for-agents.md)
   working where the hardware allows. Nothing is left to do or to restart. Where Docker for agents can't
   run, it says why and where to change that.

**Run the same command again** whenever it stopped, and to repair a machine. What is done is skipped,
the token isn't asked for again, and a machine that is already in the pool keeps its own. If the
server refuses the kept token (the machine was removed), it asks for a new one.

- **Only one setup at a time** runs on a computer: a second command says so and changes nothing.
- **Automatic updates** on a new computer lock `apt` for a few minutes: it waits, and says so.
- **Where it comes from:** the server's own release on GitHub, since a new computer can't reach the
  server yet. It checks the program against the release's signed manifest before running it, then
  installs the server's `swbctl` for this computer's CPU in `~/.local/bin`, with the machine service
  (`switchboard-machine`, a systemd user unit).
- **Another mesh than Tailscale:** join the computer to it first. The setup checks that the route to
  the server goes out of a mesh interface that can carry nothing else, and binds to it.
- **Without a terminal** (a script): put the token in `SB_TOKEN`, and let the user run `sudo` without a
  password.
- **A command that starts with `curl … /machine/install.sh`** is from a server that is older or a
  development build. It only installs the machine service: Docker and the network must be there.

<!-- source: internal/api/machines.go (POST /machines); internal/api/network.go (machineCreated); internal/cli (machine add); internal/setup/setup-host.sh (machine); internal/core/machineapi.go (bye); internal/core/machines.go (machineGrace, takeBackStatus); internal/machine/agent.go (bye, busy) -->

## How the pool works

- **Machines dial the control plane**; nothing dials them. Commands (start, stop, config,
  memory, policy) arrive on a 20-second long poll. A machine that hasn't polled for 45
  seconds is offline. A machine whose service stops or restarts (`systemctl --user stop` or
  `restart switchboard-machine`, a reboot) says so as it goes and is offline at once: no new
  chat is placed on it in the meantime. A new chat goes to another machine, or waits up to a
  minute for one when none fits; a chat whose home it is waits for it. Its running chats
  aren't taken for stopped (their containers keep running): a restart's agent reports them
  again within seconds and the machine is back online. The goodbye is best effort (3
  seconds at most at the stop): a machine that is killed, loses power or can't reach the
  server falls under the 45 seconds. (Its self-update after a server update re-execs at once
  and says hello again, with no goodbye.)
- **A machine away for a few minutes keeps its chats.** A machine on a flaky link — a
  saturated download, a Wi-Fi drop-out — keeps its containers running while its polls fail.
  For **five minutes** after its last poll the control plane takes nothing about its chats as
  gone: containers, statuses and mail stay as they are, no "stopped in the middle of its
  work" notice goes out, and a start or a message for a chat whose home it is waits the rest
  of that time rather than fail (the machine itself still shows **offline** after 45 seconds,
  and no new chat is placed on it). If it comes back within the five minutes, nothing about
  its chats changed. Past it, its chats are taken as stopped as before — and when the machine
  returns, each comes back as the machine says it is: **running** if its container runs and
  its turn is still on (a machine reports which of its chats are mid-turn), **idle** if the
  turn ended or was never on. A chat taken as gone mid-turn on a machine too old to report
  its turns' state comes back **running** (the control plane remembers the drop); one taken
  as idle comes back idle.
- **Tailscale stays current on its own.** The setup turns on Tailscale's auto-update, and a
  tailscale restart on a machine is a few seconds' blip the agent absorbs (it reconnects on
  its own; running chats keep going). Don't update a machine while its setup is running, and
  update the server's own Tailscale last in a tailnet-wide round:
  [Keeping Tailscale up to date](networks.md#keeping-tailscale-up-to-date).
- **Versions must match.** A machine whose build differs replaces itself with the control
  plane's binary (`swbctl`, so the CLI there moves too) and restarts. Until it's back, it shows as **outdated**: "updating itself" in the app
  (Settings → Machines and the Dashboard, with the build it runs), "outdated" in
  `swbctl machine list`. A machine on **another kind of CPU** can't run the server's binary, so the
  server downloads its own release for that CPU from GitHub (once, checked against the
  release's signature, kept in its data directory) and serves that. Until it is there, a machine
  with the same runner and machine protocol keeps working on its older build; one without them
  is outdated. If the download fails, the machine's row says why, and it is tried again. A
  server on a **development build** has no release to download: when the runner or the protocol
  changes, such a machine stays outdated ("update it by hand", with the build and CPU it runs
  and the reason) and runs no chats until you copy a `swbctl` built from the server's commit
  into its `~/.local/bin` and restart `switchboard-machine`. A machine **newer than the server**
  (the server went back to an older release) never goes back on its own: update the server. The
  server keeps this state in memory, from the machine's refused hellos (one every 5 minutes): after 15 minutes without one (switched
  off, gone) it shows **offline** again, and after a restart of the server it is outdated again
  from its next hello.
- **Keys never leave the control plane.** A machine forwards each chat's model calls to the
  control plane's gateway. It does receive the **Start and Chat secrets of the chats it
  runs** (never provider keys or Git credentials), and the **build secrets of the projects
  whose images it builds**, for the build only.
- **Project images are built on the machine.** The base image comes from the control plane's
  image registry, by digest (Docker fetches only the layers the machine lacks); the machine
  builds each project's image on it, with the project's bootstrap script. Saving a script
  builds it on one machine to check it, and machines that ran the project before build its
  new image ahead, so a chat seldom waits for a build. A machine with another kind of CPU
  than the server builds its base image too. See
  [Containers → Built on the machine that runs it](../concepts/containers.md#built-on-the-machine-that-runs-it).
- **Repositories:** the control plane's copies stay the source of truth. A machine fetches
  the branches it lacks before a prompt and sends its chat's branch back after each turn.
  A project's first chat on a machine brings its repositories over whole, which for a large
  repository takes minutes on a slow link: the chat's start shows "Copying repositories
  20/21" and the bytes received. Each repository's history crosses once (the machine keeps
  two copies, the project's and the upstream one, and fills the first from the second), and
  later starts fetch only what's new.
- **The network policy** is enforced on the machine and pushed to it when it changes.

<!-- source: internal/core/machines.go:31-34; internal/core/machineapi.go (hello); internal/core/machinerelease.go; Sh1d0w/switchboard:src/MachinesPane.qml (outdatedText); Sh1d0w/switchboard:src/DashboardPage.qml (machineOffline); internal/core/imageshare.go (shareBase, machineSharesImages); internal/core/workerbuilds.go; internal/machine/images.go; internal/machine/agent.go (reconnects); internal/setup/setup-host.sh (Tailscale auto-update); docs/STATUS.md "Machines (a pool to run chats on)" -->

## Where chats go

A new chat goes to the machine with the **most room** among those that have **Runs chats**
on, are online, and have all of the project's labels: a score of free CPU, memory and disk
and running chats against capacity (orchestrators aside), with a bonus where the project's current image is already
there (no pull needed) and a small tie-break for cheaper machines. With one candidate, it simply goes there. Then it
stays there: its workspace, uncommitted work and agent session live on that machine. See
[Where a chat runs](../concepts/placement.md) for the details.

The chat header's **•••** menu (Android: **•••** sheet) shows **on `<machine>`** under **Where it runs** when a chat
runs elsewhere; hover it (desktop) to see why it started there; Android says so under it.

## Labels: send projects to the right machines

Give machines labels (`gpu`, `big`, `trusted`), then set a project's **Runs on** to those
labels. Its chats start only on machines that have **all** of them.

```sh
swbctl project set <project-id> --machine-label gpu
```

With no matching machine online, a chat waits a minute, then says so.

Use labels for trust too: a machine receives the Start and Chat secrets of the chats it runs
(and the build secrets of the projects it builds images for), so give sensitive
projects a label only trusted machines have.

<!-- source: internal/core/machines.go:320-365; Sh1d0w/switchboard:src/ProjectDialog.qml ("Runs on") -->

## The memory chats share

Each chat may use up to 8 GB, so a few heavy ones together can want more memory than the computer has.
All chats' work (containers, image builds, Docker VMs, Android devices and browsers) therefore runs in one
systemd slice, `switchboard.slice`, with a memory ceiling below the computer's memory and half the usual
share of CPU and disk when they are short:

| Computer's memory | Kept free of chats | Chats' ceiling |
|---|---|---|
| 8 GB | 1.5 GB | 6.5 GB |
| 16 GB | 2 GB | 14 GB |
| 32 GB | 4 GB | 28 GB |
| 64 GB and more | 8 GB | the rest |

At the ceiling the kernel takes back what it can, then ends the biggest process among them. The server, the machine agent and Docker
aren't in the slice, and their OOM scores make them the last to go. No chat is stopped, paused or
held back by Switchboard.

The setup sets the ceiling when it may use sudo without asking again. Where it's missing, **Settings → Machines** says
so with the command to run once there:

```bash
sudo ~/.local/bin/swbctl machine setup --limits                # what suits this computer
sudo ~/.local/bin/swbctl machine setup --limits --memory 24G   # or your own: 24G, 2048M, 75%
```

Setting the machine up again keeps your own ceiling; `--memory auto` goes back to the table's.

Before raising it: each chat's container still has at most 8 GB (its Docker VM and Android device have limits of their
own), so a higher ceiling only lets more of them be heavy at once, and it comes out of what the server, the
machine agent, Docker and the system have. Leave them at least a tenth of the memory:
`28G` is the most for a computer sold with 32 GB, which has about 31 GB to use (the table's ceiling is 27.2 GB there).
The command refuses only what leaves less than 1 GB, which is too little to rely on. When a machine is short of memory,
run fewer heavy chats at once or add another machine rather than raise the ceiling. (A lower capacity helps only
where new chats have another machine to go to.)

It applies at once, to running chats in the slice too, and at every boot. A chat whose container was started by
an older version joins the slice when its container next starts. To see it, and to undo it:

```bash
systemctl show switchboard.slice -p MemoryCurrent -p MemoryMax
sudo systemctl set-property switchboard.slice MemoryHigh=infinity MemoryMax=infinity
sudo systemctl revert switchboard.slice
```

- **An install that isn't root's** has two slices of that name: the system's, with the containers, and the
  user's own, with the VMs, devices and browsers. The server or machine agent gives the second the same
  ceiling by itself. Together they can pass it: then the computer's own memory runs out, and the kernel
  still picks a chat's process first. The pressure shows the one nearest to its ceiling.
- **What a server or agent running as root starts on the computer itself** (git, the docker command) has its
  low OOM score too. Chats' work never does.
- **Docker must group containers with systemd on cgroup v2** (`docker info`: "Cgroup Driver: systemd",
  "Cgroup Version: 2"), as on current Debian, Ubuntu and Fedora. Elsewhere containers stay outside the slice, with their own
  limits and OOM score only.

<!-- source: internal/hostlimit/hostlimit.go; internal/core/slice.go; internal/cli/machine.go (machineSetup); internal/setup/setup-host.sh (chat_limits) -->

## Watch a machine

Press **ⓘ** next to a machine for a live view: CPU and load, memory and swap, disks (the root,
Docker's data root and Switchboard's data, once per filesystem), Docker (chats and containers
running, images, build cache) and host facts. The machine reads these itself from `/proc` and
`statfs`.

![A machine's live usage](../assets/machine-usage.png)

API: `GET /api/v1/machines/{id}/usage`.

The machine's row also shows its disk under its name ("120 GB of 475 GB disk free", or "low
on disk: 3.4 GB free" below 5 GB), from the last reading Switchboard took (every
30 seconds, and each time this view reads it).

A machine under **pressure** says so in its row: **busy** (another heavy run would be slow and slow the others) or **high**
(work there is waiting for memory or the disk, or is about to run out of memory), with the reason. It is measured, from the CPU,
the memory available, the chats' memory against [their ceiling](#the-memory-chats-share) and the time work stood still for want of
CPU, memory or disk (the kernel's pressure figures), never a count of chats. This view has the figures, and an agent can ask for
them before a heavy build (`machine_status`).

<!-- source: internal/core/hostusage.go; internal/api/machines.go:86-97; internal/core/storagereport.go (machineDisk); internal/core/pressure.go -->

## See and free a machine's storage

The same view's **Storage** tab lists everything Switchboard keeps on that machine's disk, each
item with its size and what it is, and the clean-ups it allows:

- **Images**: the base image and each project's image, each image once with all its names
  (a tag, the registry name it was pulled as). The size is what removing it frees: the layers no
  other image shares (hover it for the whole image's). Each says whether it is the current one
  for its project and whether a running chat's container uses it.
- **Build cache**: what Switchboard's own image builds left in Docker.
- **Projects**: each project's copy here (repositories, package cache, image build files),
  with how many of its chats run here, keep a workspace here, or finished, and when one last
  ran.
- **Chats**: each chat's workspace and home here, split into its work, the caches tools make
  again (motion and recording caches, stills), its videos and recordings, and its home, with
  its state (running, idle, done, archived, or unknown: a folder no chat of this server owns).
- **Switchboard's own files** (runner and image sources, temporary files; on the server also
  the image registry and attachments), and **other images on this Docker** (not
  Switchboard's: shown so you know what else takes room, never removed).

The summary on top shows what Switchboard takes against the disk, by kind, and what the
buttons could free. The tab is read when you open it, after each clean-up and on **Measure
again**; it is never polled (it walks every file Switchboard keeps there, up to two minutes
on a big machine; the server keeps a reading for a minute).

Every button asks once more, then acts at once; nothing goes to a trash, and everything it
removes comes back by itself when a chat needs it. The second click's label says what it costs
(for example **Remove? Rebuilt next start (minutes)**); hover for the whole note. A button the
item doesn't allow is greyed out; hover it for the reason. When the machine's storage can't
be read just then (it's busy, or measuring takes too long), **Tidy now** is still offered: it
needs no reading.

| Button | What goes | What it costs later |
|---|---|---|
| Image → **Remove** | That image (all its names) | A chat of that project starting here builds it again (minutes) |
| **Build cache → Clear** | Switchboard's own build cache (other build cache on the same Docker stays) | Image builds don't reuse earlier steps |
| Project → **Remove** (machines only) | The project's copy, package cache, image build files and images here | The next chat of it here fetches the repositories and image again |
| Project → **Empty cache** | The project's package cache here | Its chats download packages again |
| Chat → **Clear caches** | The chat's motion and recording caches and stills | Tools make them again when needed; videos, recordings and motion compositions stay |
| **Tidy now** | What the regular tidy-up removes, now: copies of finished and deleted chats, projects no chat needs here (their images too), earlier images, oversized package caches, the build cache unused for a day, the stopped Docker, browser and device disks of done and archived chats and of idle chats stopped a day, folders of deleted chats. Never the shared registry and layer cache, the current images of projects used here, or package caches under their cap | As above |

What can't be cleaned, and why:

- the current base image, an image a container uses, and images another Switchboard on the
  same Docker made or also names; on the server itself, earlier base images too (another
  Switchboard on the same Docker, such as a test server, may still build on one: the regular
  tidy-up removes them when it's safe); and a project image marked **unknown** (the server
  can't read its base image just then, so it can't tell whether chats start from it);
- the server's own copy of a project (it holds the project's repositories and memory);
- a project's copy on a machine while one of its chats runs or keeps its workspace there
  (finish or mark those chats done first); and a running chat's caches.

![A machine's storage](../assets/machine-storage.png)

API: `GET /api/v1/machines/{id}/storage`, `POST /api/v1/machines/{id}/storage/clean`. A machine
running an older Switchboard can't report its storage: the tab says to update it.

<!-- source: internal/core/storage.go; internal/core/storagereport.go; internal/machine/storage.go; internal/api/machines.go (storage routes); Sh1d0w/switchboard:src/MachineStorage.qml -->

## Change capacity and labels

The pencil button on a machine's row opens it in place, to rename it, change its labels, its capacity (1–256; new machines
default to 4) or its price per hour (any currency, the same for every machine; empty means
free). Capacity is a preference, not a limit: a machine at capacity comes after the ones
with room. Projects' orchestrators take none of it. The price only breaks near-ties.

<!-- source: internal/core/machines.go (CreateMachine, UpdateMachine); internal/core/placement.go; internal/api/machines.go (PATCH price) -->

## Take a machine out

| Action | In the app | `swbctl` | What happens |
|---|---|---|---|
| Pause (stop new chats) | **Runs chats** off | `swbctl machine drain <id>` | Running chats carry on; new ones go elsewhere. Nothing on the machine is removed. |
| Undo | **Runs chats** on / **Keep** | `swbctl machine resume <id>` | Takes chats again. |
| Remove when idle | pencil → **Remove machine** | `swbctl machine rm <id>` | Drains it (idle chats stop at once), then deletes it and revokes its token once its chats are done. The machine then uninstalls itself. |
| Remove now | **Remove now** (under a machine being removed) | `swbctl machine rm <id> --now` | Stops its chats and deletes it at once. The machine then uninstalls itself. |
| Uninstall by hand | — | on the machine: `~/.local/bin/swbctl machine uninstall` | For a machine whose server is gone. It stops the service and does the same clean-up. |

A chat whose machine is drained or removed moves on its next start: it starts from its
branch on another machine with a hand-off brief. **Uncommitted work stays behind**, and the
old machine deletes its copy.

### What removing a machine cleans up

The server keeps a record of each removed machine's token. Within a minute of its removal (or
whenever it next comes online), the machine's agent connects, learns it was removed and
uninstalls itself:

- its chat containers, running or stopped;
- the images it pulled from the server or built itself, the base image and Switchboard's
  Docker build cache;
- its data: project copies, chat workspaces and memory (`~/.local/share/switchboard-machine`),
  and its runtime files (`$XDG_RUNTIME_DIR/sbm`). **Uncommitted work there is lost**;
- its token (`~/.config/switchboard-machine`) and the setup files (`~/.cache/switchboard-setup`);
- its service (`switchboard-machine`) and its binary (`~/.local/bin/swbctl`).

It leaves Docker, Tailscale (or your mesh), git and curl, the docker and kvm group memberships,
lingering and the DNS lines in `/etc/dhcpcd.enter-hook` ([DNS on Debian](networks.md#dns-on-debian)) alone, and the `sb-chat` user an agent that ran as root made (a control plane or
another agent on the computer may run its chats as it; `userdel sb-chat` removes it once
none does). The limits of [`switchboard.slice`](#the-memory-chats-share) go when the agent runs as root and
nothing else uses the same Docker; else they stay, and the commands there undo them. When the same Docker also serves a control plane or another machine agent
(or a control plane is enabled there for the same user), only this agent's containers and images go.
The base image, the build cache and (if the control plane runs as the same user, from
`switchboard.service`) the binary stay. The agent logs what it removed (`journalctl --user -u switchboard-machine`) and exits.

Docker goes first and the token, service and binary last. If Docker doesn't answer, nothing is
removed. If a step fails, the agent keeps what it needs to try again, and does so every five
minutes while the server still says it was removed.

Only a server that removed the machine tells it to uninstall. A server that never knew its
token (a wrong address, or a new server not restored yet) gets the agent to stop, and nothing
is deleted.

Turn **Runs chats** off on **This machine** to keep the server's CPU and memory for itself.

<!-- source: internal/core/machines.go:380-460; internal/cli; docs/STATUS.md "Machines" -->

## Known limits

- Pool machines run Linux, on x86-64 or arm64, or are an [Apple Silicon Mac](mac-machines.md), whose
  chats run Linux too, not macOS. An Intel Mac can't be one.
- An arm64 machine has no Android devices.
- Run one machine service on a computer, for one user: preparing Docker for agents for a second
  user takes `/dev/kvm` from the first until the next restart.
- Branch deletions don't propagate between copies.
- A machine removed before this release (its agent stopped) doesn't uninstall itself: run
  `~/.local/bin/switchboardd machine uninstall` on it (a machine from before the single
  binary), or `~/.local/bin/swbctl machine uninstall`.

<!-- source: internal/setup/setup-host.sh; docs/STATUS.md "Not yet" -->
