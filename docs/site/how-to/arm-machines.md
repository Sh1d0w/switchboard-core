---
title: Run a machine in a Linux VM on a Mac
description: Make a Linux arm64 virtual machine with UTM or Lima on an Apple Silicon Mac, add it with the one install command, and choose what runs there.
sidebar_position: 6.1
tags: [how-to, machines, operations]
---

# Run a machine in a Linux VM on a Mac

**Most Macs don't need this**: [Use a Mac as a machine](mac-machines.md) sets one up with one command and
Docker Desktop. Make a VM of your own, as here, when you want each chat's Docker in a VM for its
stronger isolation (an M3 or later), or k3d and kind.

An Apple Silicon Mac can run chats for your server in a Linux arm64 virtual machine (VM). This page is about that VM. Once it runs, it is added like every other
computer, with the same command: [Add machines](add-machines.md). An arm64 computer that isn't a
Mac needs nothing from this page but [what works on arm64](#what-works-there).

## What works there

| | |
|---|---|
| Chats, repositories, project images | ✅ The machine builds the base image and the projects' images itself, so its first chat takes longer. |
| [Browser for agents](browser-for-agents.md) | ✅ |
| [Docker for agents](docker-for-agents.md) | ✅ With hardware virtualisation in the VM: a Mac with an M3 or later and macOS 15 or later ([step 4](#4-docker-for-agents)). ❌ Otherwise. |
| [Android devices](android-devices.md) | ❌ Google has no Android emulator for Linux on ARM. |

A project's [bootstrap script](bootstrap-script.md) must install arm64 builds there: check what
it downloads by name (`linux-amd64`, `x86_64`). Until it does, keep the project off this machine
([step 3](#3-choose-what-runs-there)).

**The Mac has to stay awake.** While it sleeps, so does the VM: the machine goes offline, and after
five minutes its running chats are taken as stopped. How well a chat carries on after the lid was
closed hasn't been confirmed yet.

## 1. Create the VM

Give it **Debian 13 (arm64)**, 4 or more CPU cores, 60 GB or more of disk, and memory for the
chats you want at once. One chat may use up to 8 GB, its Docker takes more beside that
([step 4](#4-docker-for-agents)), and macOS needs its share:

| Mac's memory | VM | Chats at once, roughly |
|---|---|---|
| 16 GB | 8 GB | 1 |
| 24 GB | 14 GB | 2–3 |
| 36 GB or more | 20 GB | 4 |

Don't turn on Rosetta or other x86 emulation in the VM: Switchboard doesn't use it.

### With UTM

[UTM](https://mac.getutm.app) is an app with windows and buttons.

1. Download the **netinst** image for **arm64** from
   [debian.org](https://cdimage.debian.org/debian-cd/current/arm64/iso-cd/).
2. In UTM: **+** → **Virtualize** → **Linux**. Set memory and CPU cores, choose the image as the
   boot ISO, set the disk size, and share no folder. Keep the default network. For Docker for
   agents, tick **Use Apple Virtualization** (UTM 4.6 or later): UTM turns nested virtualisation on
   for such a VM where the Mac can.
3. Start the VM and install Debian. **Leave the root password empty**, so your user can use `sudo`.
   Under **Software selection**, tick **SSH server** and **standard system utilities** (a desktop
   isn't needed).
4. When it restarts, remove the ISO from the VM if the installer comes up again. Sign in as your
   user and run `ip -4 addr` to see the VM's address.
5. In the Mac's Terminal, `ssh <user>@<that address>`: there you can paste, which the VM's own
   window can't.

Set a root password after all? Then your user can't use `sudo` yet: run
`su -c "/usr/sbin/usermod -aG sudo $USER"` and sign in again.

### With Lima

[Lima](https://lima-vm.io) runs from the Terminal and installs Debian for you (2.3 or later). These
steps haven't been tried on a Mac yet; the UTM ones have. In the Mac's Terminal, with the VM's
memory in GB as `MEM`:

```sh
brew install lima
MEM=8
BASE=https://raw.githubusercontent.com/Sh1d0w/switchboard-core/main/scripts/macbook-spike
curl -fsSLO "$BASE/lima.yaml"
limactl create -y --name=switchboard --memory="$MEM" lima.yaml
limactl start switchboard
limactl shell switchboard
```

On an M1 or M2, or before macOS 15, Lima refuses to start that VM: add
`--set '.nestedVirtualization=false'` before `lima.yaml` (it then has no Docker for agents).

The last command opens a shell inside the VM, where step 2 runs. The VM's network only dials out,
and none of the Mac's files are shared with it.

## 2. Add it

In the app: **Settings → Machines → Add a machine**, a name and a label (for example `macbook`),
then **Install it by hand**. Paste the command it shows into the VM's shell, as your own user (not
root), and answer its questions: [what it asks and does](add-machines.md#with-the-install-command).

## 3. Choose what runs there

As soon as it is online, any project without **Runs on** labels can start chats there.

- Set **Runs on** to the machine's label for the projects that should use it, and to another
  machine's label for those that can't run on arm64.
- Set its capacity (the pencil button) to the number in the table. It is a preference, not a limit.
- Turn **Runs chats** off while you need the Mac for yourself.

## 4. Docker for agents

Each chat's Docker runs in a small VM inside yours. The install command sets that up by itself where
the VM has `/dev/kvm`, and says so where it doesn't: the Mac needs an M3 or later and macOS 15 or
later, and the VM needs nested virtualisation, in UTM **Use Apple Virtualization** with UTM 4.6 or
later (a VM made before that may have to be made again), in Lima `nestedVirtualization: true`. Chats
run without Docker meanwhile. After changing the VM, run the install command again.

- **Images:** one made only for x86-64 fails there with "exec format error". Use one that has arm64
  too; agents are told so.
- **Memory:** a chat's Docker may take up to three quarters of the VM's memory (at least 4 GB, at most 20),
  beside the chat's own 8 GB. It gives back what its containers free. There is no setting for this
  limit: it follows the VM's memory, so give the VM less (in UTM or Lima) to lower it.
  **Settings → Docker & devices** has the memory per browser, and whether new machines set Docker up.

## After a server update

Nothing to do. The server downloads its own release for arm64 from GitHub, checks it, and hands it
to the machine, which checks the signature again, replaces its `swbctl` and restarts. The machine
itself needs no access to GitHub for this.

- **Machines set up earlier follow too.** The part that changed is in the server, so there is no
  last update by hand: update the server to the first release with this and they come along.
- **While the server downloads it**, the machine keeps running chats if the update left the chat
  runner and the machine protocol alone. Once the download is there, the update waits for the chats
  to end their turns, 30 minutes at most; running chats carry on after it. Otherwise it shows "updating itself" and takes no chats
  until it's done.
- **If the server can't download it**, **Settings → Machines** says why. The server tries again
  every 5 minutes, or every 15 for a machine that keeps running chats meanwhile.
- **If the machine can't put it in place**, it tries again every 5 minutes, and **Settings →
  Machines** says why from the next try. Its log has more: `journalctl --user -u switchboard-machine` on the machine.
- **It shows "updating itself", then "offline"**: run `systemctl --user restart switchboard-machine`
  in the VM, or run the install command again, which puts the server's version in place and keeps the
  token ([Troubleshooting](../troubleshooting.md)).

**A server that runs a development build** has no release to download, so its machine says "update it
by hand" when an update changes the runner or the protocol. In a checkout of the server's own
commit, run `make dist ARCH=arm64` and copy `dist/swbctl-linux-arm64` and
`scripts/macbook-spike/hand-install.sh` into the VM. There, which also adds a new machine:

```sh
bash ~/hand-install.sh --binary ~/swbctl-linux-arm64 https://<server>.<tailnet>.ts.net
```

## Remove it

**Settings → Machines** → pencil → **Remove machine**. Once it is gone from the list, delete the VM
(in UTM, or `limactl delete --force switchboard`) and its device in Tailscale's admin console.

<!-- source: scripts/macbook-spike/lima.yaml; scripts/macbook-spike/hand-install.sh; scripts/add-machine.sh; internal/setup/setup-host.sh (docker_for_agents); internal/api/assets/install-machine.sh; internal/core/machinerelease.go; internal/core/machineapi.go (hello); internal/api/machines.go (GET /machine/v1/binary); internal/machine/update.go; internal/chatvm/capability.go; internal/chatdev/prepare.go; internal/chatweb/lock.go; docs.getutm.app/guides/debian -->
