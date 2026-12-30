---
title: Add an arm64 machine (Apple Silicon Mac)
description: Run chats in a Linux arm64 virtual machine, for example with UTM or Lima on an Apple Silicon Mac, set up by hand and updated by the server.
sidebar_position: 6.1
tags: [how-to, machines, operations]
---

# Add an arm64 machine (Apple Silicon Mac)

An Apple Silicon Mac can run chats for your server in a Linux arm64 virtual machine (VM). The
same steps fit any other arm64 Linux computer with systemd and `apt`: skip to
[step 2](#2-get-a-machine-token).

It is set up **by hand**, with a script. **Set it up** in the app, the install command it shows
and `swbctl setup machine` are for x86-64 and refuse arm64. Once it is in the pool, it updates
itself like any other machine ([After a server update](#after-a-server-update)).

## What works there

| | |
|---|---|
| Chats, repositories, project images | ✅ The machine builds the base image and the projects' images itself, so its first chat takes longer. |
| [Browser for agents](browser-for-agents.md) | ✅ |
| [Docker for agents](docker-for-agents.md) | ✅ With hardware virtualisation in the VM: a Mac with an M3 or later and macOS 15 or later ([step 5](#5-docker-for-agents)). ❌ Otherwise. |
| [Android devices](android-devices.md) | ❌ Google has no Android emulator for Linux on ARM. |

A project's [bootstrap script](bootstrap-script.md) must install arm64 builds there: check what
it downloads by name (`linux-amd64`, `x86_64`). Until it does, keep the project off this machine
([step 4](#4-choose-what-runs-there)).

**The Mac has to stay awake.** While it sleeps, so does the VM: the machine goes offline, and after
five minutes its running chats are taken as stopped. How well a chat carries on after the lid was
closed hasn't been confirmed yet.

## 1. Create the VM

Give it **Debian 13 (arm64)**, 4 or more CPU cores, 60 GB or more of disk, and memory for the
chats you want at once. One chat may use up to 8 GB, its Docker takes more beside that
([step 5](#5-docker-for-agents)), and macOS needs its share:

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
   Under **Software selection**, **standard system utilities** is enough (a desktop isn't needed).
4. When it restarts, remove the ISO from the VM if the installer comes up again. Sign in as your
   user and get the script:

   ```sh
   wget https://raw.githubusercontent.com/Sh1d0w/switchboard-core/main/scripts/macbook-spike/hand-install.sh
   ```

Set a root password after all? Then your user can't use `sudo` yet: run
`su -c "/usr/sbin/usermod -aG sudo $USER"` and restart the VM.

### With Lima

[Lima](https://lima-vm.io) runs from the Terminal and installs Debian for you (2.3 or later). These
steps haven't been tried on a Mac yet; the UTM ones have. In the Mac's Terminal, with the VM's
memory in GB as `MEM`:

```sh
brew install lima
MEM=8
BASE=https://raw.githubusercontent.com/Sh1d0w/switchboard-core/main/scripts/macbook-spike
curl -fsSLO "$BASE/lima.yaml" && curl -fsSLO "$BASE/hand-install.sh"
limactl create -y --name=switchboard --memory="$MEM" lima.yaml
limactl start switchboard
limactl copy hand-install.sh switchboard:hand-install.sh
limactl shell switchboard
```

On an M1 or M2, or before macOS 15, Lima refuses to start that VM: add
`--set '.nestedVirtualization=false'` before `lima.yaml` (it then has no Docker for agents).

The last command opens a shell inside the VM, where step 3 runs. The VM's network only dials out,
and none of the Mac's files are shared with it.

## 2. Get a machine token

In the app: **Settings → Machines → Add a machine**, a name and a label (for example `macbook`),
then **Install it by hand**. Confirm it on another Owner device or with the bootstrap secret, and
copy the **token** (`sbm_…`, shown once). Ignore the command beside it: that installer refuses
arm64.

## 3. Install

Inside the VM, as your own user (not root), with your server's address:

```sh
bash ~/hand-install.sh https://<server>.<tailnet>.ts.net
```

1. Paste the token when it asks (it isn't shown).
2. Open the Tailscale link it prints and sign the VM in. If your tailnet uses device approval or
   Tailnet Lock, approve or sign it too: the script waits up to 30 minutes for each.
3. It ends with **Done**, and the machine is online in **Settings → Machines**.
   Where Docker for agents can run, it also prints the command for [step 5](#5-docker-for-agents).

It installs git, Tailscale, Docker CE, the server's version of `swbctl` (from its GitHub release,
its signature checked) and the machine service. On a Debian where Tailscale's DNS would be
overwritten, it also [moves DNS to `systemd-resolved`](networks.md#dns-on-debian). If it stops, it says why: fix that and run it
again. What is done is skipped, and a token it saved is kept. `--dry-run` checks everything and
installs nothing.

The script reaches the server over **Tailscale** (or an SSH tunnel to `http://127.0.0.1:<port>`);
it doesn't set up another mesh.

## 4. Choose what runs there

As soon as it is online, any project without **Runs on** labels can start chats there.

- Set **Runs on** to the machine's label for the projects that should use it, and to another
  machine's label for those that can't run on arm64.
- Set its capacity (the pencil button) to the number in the table. It is a preference, not a limit.
- Turn **Runs chats** off while you need the Mac for yourself.

## 5. Docker for agents

Each chat's Docker runs in a small VM inside yours, so yours needs `/dev/kvm`:

```sh
ls -l /dev/kvm
```

**It's there:** install what those VMs need:

```sh
sudo ~/.local/bin/swbctl machine setup --kvm --user "$USER"
```

Restart your VM, so your user's new `kvm` group takes effect, and press **Check again** in
**Settings → Machines**: the machine says "Docker (VM)". The first `docker` command there builds the VM's image, which
takes a few minutes, once.

**"No such file or directory":** the Mac needs an M3 or later and macOS 15 or later, and the VM needs
nested virtualisation: in UTM **Use Apple Virtualization** with UTM 4.6 or later (a VM made before
that may have to be made again), in Lima `nestedVirtualization: true`. Chats run without Docker
meanwhile.

- **Images:** one made only for x86-64 fails there with "exec format error". Use one that has arm64
  too; agents are told so.
- **Memory:** a chat's Docker may take up to three quarters of the VM's memory (20 GB at most),
  beside the chat's own 8 GB. It gives back what its containers free. Set a lower limit under
  **Settings → Docker & devices**.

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
  in the VM, or run `hand-install.sh` again, which puts the server's version in place and keeps the
  token ([Troubleshooting](../troubleshooting.md)).

**A server that runs a development build** has no release to download, so its machine says "update it
by hand" when an update changes the runner or the protocol. In a checkout of the server's own
commit, run `make dist ARCH=arm64`, copy `dist/swbctl-linux-arm64` into the VM, and there:

```sh
bash ~/hand-install.sh --binary ~/swbctl-linux-arm64 https://<server>.<tailnet>.ts.net
```

## Remove it

**Settings → Machines** → pencil → **Remove machine**. Once it is gone from the list, delete the VM
(in UTM, or `limactl delete --force switchboard`) and its device in Tailscale's admin console.

<!-- source: scripts/macbook-spike/hand-install.sh; scripts/macbook-spike/lima.yaml; internal/setup/setup-host.sh (the os step refuses arm64 for a machine); internal/api/assets/install-machine.sh; internal/core/machinerelease.go; internal/core/machineapi.go (hello); internal/api/machines.go (GET /machine/v1/binary); internal/machine/update.go; internal/chatvm/capability.go; internal/chatdev/prepare.go; internal/chatweb/lock.go; docs.getutm.app/guides/debian -->
