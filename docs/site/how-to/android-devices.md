---
title: Android devices for agents
description: Let agents run, test and show Android apps on an emulator of each chat's own, watch its screen, and set the Android versions up ahead.
sidebar_position: 6.3
tags: [how-to, android, resources, machines]
---

# Android devices for agents

Agents can run an Android app and its tests on a real Android system: install the app, run
its instrumentation tests (`connectedDebugAndroidTest`), read logcat, tap through it, take
screenshots and screen recordings for you. Each chat gets **its own Android emulator**,
started beside its container on the machine the chat runs on, and drives it with plain
`adb` from its shell. You can **watch its screen** live from the chat (view only).

It is off until you turn it on for a project, and nothing is downloaded until you set it up
in Settings.

## What a machine needs

The server's computer and each [pool machine](add-machines.md) decide for themselves. A
machine can run Android devices when it has:

- Linux on **x86-64** (Google has no Android emulator for Linux on ARM) with hardware
  virtualisation (`/dev/kvm`; Switchboard's user in the `kvm` group when it doesn't run as root);
- systemd;
- the emulator's host libraries. Debian and Ubuntu:
  `sudo apt install --no-install-recommends libpulse0 libdrm2 libxi6 libxkbfile1 libsndfile1 libasyncns0 libx11-xcb1`.

**Settings → Machines** shows each machine's state, and what is missing when it can't
(**Check again** after you fix it). A device takes up to 8 GB of the machine's memory while
it runs (most of it only under load), 4 CPUs at most, and its own disk (a few hundred MB, more
with what the agent installs).

## Set it up

**Settings → Docker & devices → Android devices:**

1. Read the licence line: setting devices up downloads Google's Android emulator and Google
   APIs system images, which accepts the
   [Android Software Development Kit License Agreement](https://developer.android.com/studio/terms)
   for this server.
2. Tick the Android versions to keep ready (Android 14, 15 or 16; 15 by default).
3. **Set up**. Every machine that can run devices downloads them (about 350 MB for the
   emulator and 1.6 to 1.9 GB per version, once per machine) and boots a fresh device of each
   version once (about a minute and a half). The card shows each machine's progress and size.

A machine that joins later sets the kept versions up by itself. **Remove** frees a version
from a machine (refused while a device of it runs; stopped devices on it are freed with it).
A version you don't keep ready (set up for one project's first use) is removed by itself
14 days after a device last started from it, once no chat's device disk builds on it and
no project using it has a chat on that machine. A machine low on disk is tidied at once,
and frees the stopped devices of done or archived chats.

## Turn it on for a project

**Project settings → Docker & devices → Android devices**: on, with the Android version and
the device's shape (**Phone** 720×1600, **Phone HD** 1080×2400, **Tablet** 1200×1920).
**Prepare now** sets that version up on the project's machines ahead of the first use.

Turning it off stops the project's running devices at once; their apps and data are kept
until their chats are done. A chat running when you turn it on gets the device at its
container's next start.

## What the agent gets

Three tools and a skill (`android-device`, loaded on demand):

- `switchboard_device_start`: start the device (or answer at once when it runs) and wait
  until it has booted, about 20 seconds. A first start on a machine that hasn't set the
  version up yet downloads it first: the tool answers "still preparing" after a few minutes
  and the agent calls it again.
- `switchboard_device_status`: its state and what stops it.
- `switchboard_device_stop`: stop it (apps and data kept; `wipe` frees them). Agents are told
  to stop it as soon as they're done testing, and reminded once if a turn ends with it still
  running.

Then plain `adb` from its shell: the device is `emulator-5554` in `adb devices`, with no
`adb connect`. `adb reverse tcp:8080 tcp:8080` lets the device reach a server the agent runs
in its container. The emulator's console (`adb emu`) isn't offered.

**Network.** The device reaches the internet only as its chat does: through the chat's
network policy, by name. A host the policy doesn't allow fails in the app as a refused
connection and shows in the chat like the agent's own refusals (marked as the device's); the
background requests Android itself makes to Google aren't shown. A project without network
gets a device without network. The device can't reach your local network, the mesh or the
machine itself.

## Watch it

A running device's row in the chat's resources has **Watch**: its screen live, scaled to
your window, with how many are watching. You can't tap or type into it (view only). Up to
four people can watch one device; nothing is captured while nobody watches. When an app
turns the screen (a game in landscape), the picture turns with it, upright, usually within
2 seconds; while the agent's own adb is busy with the device it can take up to about 6.

A [consult agent](../concepts/consult-agents.md#the-device-browser-and-docker-it-shares) or stage
agent works on the same device as the chat that asked it; its turn keeps the device up too.

## What stops it, and what is kept

| What happens | The device | Its apps and data |
|---|---|---|
| The agent stops it | stops | kept (`wipe`: freed) |
| You press **Stop** | stops; the agent is told | kept |
| No adb use for 5 minutes while the chat isn't working (Settings → Docker & devices: **Stop an idle device after**), or 20 minutes during a turn | stops | kept |
| You stop the chat, or its container stops (idle) | stops with it, at once | kept |
| The chat restarts on a new image | keeps running | kept |
| The chat is archived | stops | freed once the chat is finished (10 minutes idle), or at once with **Tidy now** or a low disk |
| The chat is done or deleted | stops | freed |
| Stopped for a day while the chat is idle | n/a | freed (the agent is told; the next start is a fresh device) |
| The project's switch is turned off | stops ("Android devices were turned off for this project", where your own **Stop** reads "you stopped it"); the agent is told, and its device tools go (a machine that was away then stops it as soon as it's back) | kept until the chat is done |
| The emulator crashes or runs out of its memory | `failed`, with the reason; the agent starts it again | kept |
| The machine is removed | stops | freed |

**Free disk** on a stopped device frees its apps and data now; the next start is a fresh
device. **Settings → Machines →** a machine's **Storage** lists the devices' disks and the
versions.

## Limit how many run

**Settings → Machines →** edit a machine → **Android devices at once** (0: no limit, the
default). An agent that asks past it is told which chats hold the devices; three refusals in
an hour make a notice in **Needs you**.

## When it doesn't work

- **"can't run on this machine: the Android emulator needs libpulse0, …"**: install the
  packages above on that machine, then **Check again**.
- **"no /dev/kvm"**: the machine has no hardware virtualisation (a VPS without nested
  virtualisation, or it is off in the firmware).
- **"the licence isn't accepted"**: set devices up in Settings → Docker & devices.
- **The device failed: "ran out of the device's 8 GB of memory"**: a long, heavy session
  (many apps, a browser) grows the emulator's own memory; the agent starts it again with its
  apps and data.
- **The app can't reach a server**: allow its host in the project's network settings, or
  reverse the port to a server in the chat (`adb reverse`).

## Moving the pins

The emulator, adb and the system images are pinned by SHA-256 in
`internal/chatdev/android.lock`. Only `scripts/bump-android` moves them: it reads Google's
repository lists, downloads what changed, checks it against Google's SHA-1 and writes the
new sizes and SHA-256. Boot each new image once on a KVM machine
(`SB_ANDROID_E2E_DIR=… go test ./internal/chatdev -run TestE2E`) before committing it, and
check it still answers adb without a key (`ro.adb.secure=0`).
