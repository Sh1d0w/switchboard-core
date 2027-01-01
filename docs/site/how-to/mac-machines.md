---
title: Use a Mac as a machine
description: Run chats on an Apple Silicon Mac through Docker Desktop, with one command; what can't run there, how its isolation is weaker, and how to repair or remove it.
sidebar_position: 6.05
tags: [how-to, machines, operations, security]
---

# Use a Mac as a machine

An Apple Silicon Mac can run chats for your server. One command installs Switchboard's machine
agent on the Mac, and its chats run in the Linux virtual machine (VM) that Docker Desktop already has. You make no
VM yourself and run nothing as root.

## What can run there

| | |
|---|---|
| Chats, repositories, project images | ✅ The Mac builds the images itself, so its first chat takes longer. |
| [Browser for agents](browser-for-agents.md) | ✅ |
| [Docker for agents](docker-for-agents.md): `docker`, Compose, builds | ✅ Each chat has a Docker engine of its own. Images must have an arm64 build. |
| k3d, kind and everything else that needs `--privileged` | ❌ Refused, with the reason. |
| [Android devices](android-devices.md) | ❌ Google has no Android emulator for Linux on ARM. |
| Xcode, iOS and macOS projects | ❌ Chats run Linux, not macOS. |

A project that has Android devices turned on never starts a chat on a Mac. If the Mac is its only
machine, the chat says so instead of starting.

A project's [bootstrap script](bootstrap-script.md) must install arm64 builds: check what it
downloads by name (`linux-amd64`, `x86_64`).

## How it is isolated

**This is weaker than on a Linux machine with KVM**, where each chat's Docker is a VM of its own.
The install shows this and goes on only when you type `yes`:

- All chats share the kernel of Docker Desktop's VM. A chat, its Docker and its browser are
  containers in it. An agent that breaks out of a container reaches the other chats, and the
  containers and volumes you run in Docker Desktop yourself.
- None of the Mac's folders are given to chats, and the machine's token stays on the Mac, outside
  the VM.
- A chat's Docker has no network card. All it loads goes through the chat's own proxy, under the
  project's [network policy](secrets-and-network.md).
- The agent opens no port on the Mac.

Want a VM for each chat's Docker, on an M3 or later? [Run the machine in a Linux
VM](arm-machines.md) instead. What exactly is weaker: [Access decisions](../concepts/access-decisions.md#decision-log).

## Before you start

- A Mac with Apple Silicon, and **[Docker Desktop](https://docs.docker.com/desktop/setup/install/mac-install/)**
  installed and opened once. In its **Settings → General**, turn on **Start Docker Desktop when you sign in**.
- In Docker Desktop's **Settings → Resources**, give it memory for the chats you want at once. One
  chat may use up to 8 GB, and its Docker and browser take more beside that.
- The Mac reaches the server: on the server's tailnet, or on its mesh
  ([Choose the server's network](networks.md)). The setup doesn't install Tailscale on a Mac.

## Add it

1. In the app: **Settings → Machines → Add a machine**, a name and a label (for example `mac`), then
   **Install it by hand**. You get a machine token, shown once, and a command.
2. Paste the command into the Mac's Terminal, as your own user (no `sudo`), and give it the token.
   Over SSH it works only while you are signed in at the Mac's own screen.
3. Read how chats are isolated, and type `yes`.
4. It ends once the machine is online. The first time takes a few minutes, as it builds the helper's image.

In a script, put the token in `SB_TOKEN`, and accept the isolation with `SB_ACCEPT_ISOLATION=1`.

The Mac is an ordinary machine from here: [labels](add-machines.md#labels-send-projects-to-the-right-machines),
capacity, **Runs chats**, usage and storage work as on Linux.

## Living with it

- **The Mac has to be awake.** While it sleeps, its machine is offline, and after five minutes its
  running chats are taken as stopped.
- **The machine runs while you are signed in.** It starts Docker Desktop if it isn't running, and connects again by
  itself after Docker Desktop restarts.
- **It updates itself** with the server, from the server's signed release. Running chats go on.
- **Never reset or purge Docker Desktop's data while chats have work there.** **Reset to factory
  defaults**, **Clean / Purge data** and uninstalling Docker Desktop delete every chat's workspace. What
  the chats had pushed or published to the server is safe; everything else is lost.
  `docker volume prune --all` and `docker system prune --volumes` are safe only while the machine
  runs, as a running helper holds the volume.
- **A container's own memory limit isn't applied** in a chat's Docker (`docker run -m`, `mem_limit`
  in a compose file). The chat's Docker as a whole has a limit.

## When something is wrong

The log is `~/Library/Logs/switchboard-machine.log`. **Run the install command again** to repair the
machine: it keeps its token and its chats.

| You see | Do |
|---|---|
| `Docker Desktop is required` | Install it, open it once, run the command again. |
| The machine is offline and Docker Desktop shows an error | Restart Docker Desktop. The machine connects again by itself. |
| `the route to … goes through …, not a mesh this computer can trust` | Connect the Mac to the server's mesh, then run `swbctl machine check` with the same `SB_SERVER` and `SB_PLAIN_OK`. |

To look at the parts: `docker ps --filter label=switchboard.helper` lists the helper, and
`launchctl print gui/$(id -u)/dev.switchboard.machine` the service.

## Remove it

**Settings → Machines** → pencil → **Remove machine**. The Mac then removes its chats, containers,
images, volumes, files and service by itself. Docker Desktop and your own containers stay. If the
server is gone, run `~/.local/bin/swbctl machine uninstall` on the Mac.

## How it works

```mermaid
flowchart LR
  S[Server] <-->|HTTPS, outgoing only| A[Machine agent on macOS<br/>token, updates, starts Docker]
  A <-->|docker exec| H
  subgraph VM[Docker Desktop's Linux VM]
    H[Helper<br/>the Linux machine agent] --> C1[Chat]
    H --> E1[Its Docker]
    H --> B1[Its browser]
  end
```

- **The agent on macOS** is a LaunchAgent of your user (`dev.switchboard.machine`). It holds the
  token and is the only part that talks to the server.
- **The helper** is one container that runs the same code as a Linux machine. It is the only
  container that has Docker Desktop's socket, and it never has the token.
- **All chat data is in Docker volumes**, as shared Mac folders are slow: `switchboard-data` (workspaces,
  repositories, images' files), `switchboard-run` (sockets) and `switchboard-secrets` (in memory only).

<!-- source: internal/machine/macagent (agent.go, helper.go, install.go, provider.go); internal/daemon/mac.go; internal/daemon/helper.go; internal/sidecar/boxes.go; internal/chatvm/guard.go; internal/core/machines.go (chatNeeds); scripts/add-machine.sh -->
