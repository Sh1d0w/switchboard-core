---
title: Android devices
description: How a chat's Android emulator is made, sandboxed, networked and cleaned up, and how its screen reaches the apps.
tags: [concepts, android, resources, security]
---

# Android devices

A chat's **Android device** is an Android emulator of its own, a [chat resource](../reference/client-contract.md#chat-resources-docker-for-agents)
of kind `android` beside its container. How to use it: [Android devices for agents](../how-to/android-devices.md).

## The shape

- **One unit per device.** The machine agent (or the server, for its own chats) runs each
  device as a transient systemd unit, `sb-dev-<id>-<chat>`: the launcher (`swbctl device
  launch`) and the emulator under it. As root, the unit runs as the chats' user with no
  capabilities, a read-only system, private `/tmp`, only `/dev/kvm` and an empty network
  namespace; otherwise Switchboard's user runs it in a user and network namespace of its own
  (see below: that is all of its sandbox there).
  Memory is capped at 8 GB (no swap), CPU at 4 cores, and a device isn't started where the
  unit's control group shows the cap wasn't applied (a user manager without the memory
  controller). A reboot leaves no device running.
- **What an emulator that was broken out of could reach.** The emulator runs an agent's
  apps, so the unit is drawn for the case that the guest gets out of it. On a root install
  it would be the chats' user in the unit: no network, no capabilities, a read-only system,
  its own device folder to write, and Switchboard's data and runtime folders and the host's
  `/run` (D-Bus, Docker's socket) out of its sight (the other chats' devices, workspaces, sockets and secrets are the same user's; the
  unit sees only its own device, the shared images and its network's socket). Switchboard reaches into that folder (the launcher's
  control and adb sockets, its last word, the console log) without following any link in it,
  and takes a socket only if it is that user's own, so a link planted there can't make the
  server connect the chat's adb, or its own calls, to another socket of the machine. **On an
  install that doesn't run as root** the unit has the memory and CPU limits and the empty
  network namespace, and nothing else: the emulator runs as Switchboard's own user, which
  owns the server's data, so an emulator that was broken out of is that user (without a
  network of its own). A root install is the one to use where agents test apps you
  don't trust.
- **Memory over time.** A booted device holds about 4.3 GB (3 GB of it the guest's RAM). Under
  continuous heavy use (instrumentation tests and random UI input without pause) the
  emulator's own host-side memory grows by 30 to 40 MB a minute, with or without anyone
  watching the screen (measured with no screen client at all); ordinary sessions end by the
  idle rules (5 minutes while the chat isn't working, 20 during a turn) long before the cap. Past 8 GB the kernel ends the emulator (the unit's
  `OOMPolicy=continue` keeps the launcher, which reports why): the device is `failed` with
  "the emulator ran out of the device's 8 GB of memory", keeps its apps and data, and the
  agent is told it can start it again (a cold boot, about 20 seconds).
- **Thin copies.** Each machine keeps, per Android version, Google's system image (read-only)
  and a **fresh device** booted once (its settings made: no lock screen, Wi-Fi joined). A
  chat's device is three small copy-on-write disks over that fresh device; its writes stay in
  its own folder (`android/chats/<chat>/`). Freeing it removes that folder; starting again
  begins from the fresh device.
- **Cold boot.** A device starts from its disks in about 20 seconds (measured 16 to 19 s);
  no snapshots are kept.

## The network

The unit has no network device: only loopback. The emulator's virtual Wi-Fi goes out through
the launcher's relay, which answers the guest's DNS with addresses it makes up (from
198.18.0.0/15) and turns each connection to one of them back into the name, sent through the
chat's own egress proxy (its network policy). Any address the relay didn't hand out (a literal
IP, the emulator's host aliases, the machine itself) is refused, and nothing but TCP by name
leaves. The guest can't reach the emulator's console, gRPC or adb ports.

## adb

The chat's container gets the adb client (`/sb/android/bin`) and its runner listens on
`127.0.0.1:5555`, connecting each connection through the chat's own socket (`adb.sock`) to
the device's adbd. The chat's adb server therefore finds `emulator-5554` by itself. Google
APIs images accept adb without a key; the socket, reachable only from that chat's container,
is the boundary.

## The screen

The launcher reads the screen through the emulator's gRPC (with the emulator's own token,
inside the unit) only while someone watches: at most 5 frames a second while the picture
changes, once a second when it is still, identical frames not sent, JPEG at most 1280 px,
under 4 Mbit/s. One capture serves every viewer of a device (up to 4). The frames go to the
control plane, which passes them to the apps; nothing goes the other way. Measured: watching
slows a test run on the device by 2 to 10 %.

## Lifecycle

Three mechanisms, so one failing leaves nothing behind:

1. **Hooks**: every path that stops or frees a chat stops or frees its device (the table in
   the how-to).
2. **Self-stop**: the launcher stops the device by its own clock: 20 minutes without adb
   use, or 2 hours with nobody asking for its state (a machine agent that never came back).
   While the chat isn't working (no turn under way) the control plane stops it sooner: 5
   minutes without adb use, counted from the later of the last use and the turn's end (the
   setting `android_idle_quiet_min`; 0: only the 20-minute rule). The user's Stop of the chat,
   done, archive and delete stop it at once.
3. **Sweep**: every 10 minutes with the server's list of chats, devices of chats that are
   gone are stopped and their folders removed, and stray units stopped. A restarted machine
   agent adopts the devices still running.

## Agents stop it

Each device holds up to 8 GB of its machine's memory, so agents are asked to stop it as soon
as they're done testing: `switchboard_device_stop`'s description, `switchboard_device_start`'s
and its answer, and the `android-device` skill say so (and before a report, a handover or the
end of the work). A turn that ends with the device still running gets one reminder with the
next turn's context, once per start of the device. Stopping costs the agent little: the next
start brings the device back with its apps and data in about 20 seconds.

## Tidy

When a machine is low on disk, the disks of stopped devices whose chat is done or archived
go at once (a running device, and a working chat's, stay). Every 10 minutes, and at once
when a machine is low on disk: half downloads older than a day,
fresh devices and images of pins that moved (once no disk builds on them), and versions that
aren't kept ready in Settings, have no chat's device disk on them, aren't the version of a
project with devices on that has a live chat on the machine, and haven't started a
device for 14 days (the last start is stamped in the version's folder, so a restart keeps
it). Never a kept version, never a live chat's disk.

## Pins

The emulator, adb and the system images are downloaded only from `dl.google.com`, each
checked against a SHA-256 compiled into `swbctl`, and only after the Android SDK licence is
accepted for the server. `scripts/bump-android` moves the pins.
