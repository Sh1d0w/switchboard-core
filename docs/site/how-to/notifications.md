---
title: Get notified
description: Desktop and Android notifications, with a chime, when agents need you or a chat finishes; what's told, what isn't, and how a click brings you back.
sidebar_position: 13
tags: [how-to, notifications, desktop, android, needs-you]
status: draft
---

# Get notified

> **Coming soon.** Notifications are being built on a separate branch of each app
> (Sh1d0w/switchboard#84, Sh1d0w/switchboard-android#40). This page describes the design;
> details may change when it merges.

Agents carry on with other work while a question or an approval waits for you, but the
waiting step stays blocked until you answer. While the app runs, it can tell you right
away, even when its window is in the background or you're looking at another chat. It shows
a desktop notification with a short chime, either of them alone, or nothing.

## Choose how you're told

**Settings → Notifications** (in the **Agents** group) has one choice and three switches:

| Setting | What it does | Default |
|---|---|---|
| **Notifications** | **Off**: nothing. **Sound only**: the chime, no notification. **Notification only**: a notification, no sound (on the phone, no vibration either). **Sound and notification**: a notification and the chime. | Sound and notification |
| **Needs you** | Questions and approvals from your agents, sign-ins to connected tools, and automations that couldn't start: everything in **Needs you**. | On |
| **Agent finished** | A chat you started finished its turn, and none of its agents is still working. | Off |
| **Approval requests from your other devices** | Another of your Owner devices asks to confirm a risky change. Shown as a notification even with **Sound only**. | On |

**Test notification** does what the mode says: it shows one ("Notifications work"), plays the
chime, or both.
The choices are kept on this computer (or this phone), not on the server: each device has
its own.

**Agent finished** is off by default because a coordinator ends many turns while its
agents work. It skips a chat whose agents are still working, so you hear when the whole
job is done: an agent's report reaches you through its coordinator's finished turn. A chat
that asks you something is told under **Needs you** instead. A turn that ended long ago
(the events the app catches up on after a sleep) isn't told.

## What a notification says

The title says who wants what, and the text gives the project and the detail:

| Inbox item | Title | Text |
|---|---|---|
| A question | "Fix login asks" | "QualiBooth · Which database should I use?" |
| A push | "Fix login wants to push" | "QualiBooth · Push sb/fix-login of portal as main" |
| A pull request | "Fix login wants to open a pull request" | "QualiBooth · "Fix the login form" from sb/fix-login in portal" |
| A command or file edit (ask mode) | "Fix login wants to run a command" (or "…to edit a file") | the command or the file |
| A connected tool call | "Fix login wants to use Jira" | the tool's title |
| A sign-in | "Jira needs you to sign in again" | the reason |
| An automation | "Automation couldn't start: Nightly report" | the error |
| A finished chat | "Search ideas finished" | the chat's last answer, on one line |

A project's main chat is named after the project, so its text doesn't repeat the name.
A connected tool call marked destructive is an urgent notification on the desktop;
everything else is normal.

## When you're told, and when not

- **Five seconds on screen.** A notification leaves the screen by itself after about
  5 seconds, an urgent one and an approval request too. Nothing is lost: what waits for you
  stays in **Needs you**, and on Android the notification stays in the shade.
- **Once per item.** Each item is told once. A reload or a reconnect (after a sleep, or a
  server restart) doesn't tell it again. Whatever was already waiting when the app started
  isn't told: the "needs you" count in the sidebar shows it.
- **One notification for a burst.** Several items that arrive within about a second make
  one notification ("3 things need you") with one chime. A notification still on screen
  takes later items in, and the chime never plays over itself.
- **Answered elsewhere.** When you answer an item (in the app, in another app, with
  `swbctl`), it leaves the notification. The notification goes when nothing in it is still
  waiting.
- **Not about what you're looking at.** Nothing is told about the chat open in front of
  you while the window is focused: its card is right there. Opening a chat takes back what
  was told about it. The Dashboard doesn't count as looking at a chat.
- **Only while the app runs.** Nothing is told while the app is closed. On Android, the phone
  pauses the app soon after you leave it, often within a minute or two, and nothing is told
  from then on; what you missed shows when you come back. Push from the server isn't built
  yet (NOTIF-004).

## Click to go there

Clicking a notification brings Switchboard to the front:

- one question or approval opens **Needs you** on the Dashboard at that item (Esc or Back goes back);
- a sign-in opens Settings → Connections (or the project's settings for a project's own tool);
- an automation's notice opens the automation;
- several items open **Needs you**; notices about machines alone open the machine;
- a finished chat opens that chat.

A minimized window is restored, and a maximized or full-screen one stays as it was.

On Wayland, the app asks the compositor for focus with the activation token the
notification service sends with the click, when it sends one. On Omarchy (Hyprland), the
Omarchy shell's notifications focus the window that answers a click.

## On the desktop

The desktop app sends notifications to the desktop's notification service over D-Bus
(`org.freedesktop.Notifications`): the Omarchy shell, mako, GNOME and KDE all speak it. With
no session bus, or no notification service, **Sound and notification** plays the chime
alone, and **Notification only** shows nothing. Settings then says so. The app notices a service that starts later.

The chime is a short, soft two-note bell that the app makes itself. It plays on your
current sound output, under the system volume; with no sound output, nothing plays.

The app closes its notifications itself after 5 seconds, because desktops differ in how long
they keep one. Some also keep a history of closed notifications.

## On Android

The Android app has the same settings in **Settings → Notifications**. It posts through three
notification channels, "Needs you", "Agent finished" and "Approval requests", so Android's own
settings can change each channel's sound or turn it off. The sound is the phone's notification sound.
**Sound only** plays it without a notification, at the notification volume, and not in
silent mode or Do Not Disturb.

"Needs you" and "Approval requests" pop up at the top of the screen. Android takes the pop-up away
after about 5 seconds (longer if you've set **Time to take action** in its accessibility
settings), and the notification stays in the shade.

**Notification only** pops up the same way, without a sound or a vibration. Android fixes a
channel's sound when it's made, so this mode has channels of its own: "Needs you (no sound)",
"Agent finished (no sound)" and "Approval requests (no sound)". Each appears in Android's
settings the first time it's needed. It starts as important as the one with sound is then, so
what you had turned off stays off; after that, each is set on its own.

On Android 13 or later the app asks for permission to post notifications. It asks when it
starts in a mode that shows notifications, again when you choose one, and on **Test
notification**. While Android blocks them, only the sound plays (nothing at all in
**Notification only**). Settings says so and offers **Open Android settings**.

A few things work differently on Android:

- A top-level chat that stops with an error is told under **Needs you**.
- "N chats finished" opens the Dashboard.
- A notification stays in the shade until it's answered, opened or swiped away, also after the
  app comes back to the front. An approval request goes when it expires.
- Connecting the app to another server removes the last server's notifications.

If you had turned off Switchboard's notifications category in Android's settings before
this version, the two new categories start turned off too: turn them on in Android's
settings (**Open Android settings** in Settings → Notifications shows them).

<!-- source: Sh1d0w/switchboard:src/notifier.cpp (Notifier::describe, inboxChanged, streamEvent, stillDone, flush, seen, chime, raise; DBusNotifications), Sh1d0w/switchboard:src/soundchime.cpp, Sh1d0w/switchboard:src/NotificationsPane.qml, Sh1d0w/switchboard:src/Main.qml (Connections on notifier), Sh1d0w/switchboard:src/InboxPopup.qml (openItem); switchboard-android app/src/main/java/app/switchboard/SwitchboardApp.kt, switchboard-android app/src/main/java/app/switchboard/PhoneNotifications.kt, switchboard-android core/src/main/java/app/switchboard/core/store/Notifier.kt -->
