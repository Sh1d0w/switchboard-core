---
title: Dashboard
description: One page over every project: who is working, what needs you, tasks in flight, machines, automations, pull requests and today's numbers.
sidebar_position: 17
tags: [concepts, dashboard, desktop]
---

# Dashboard

The **Dashboard** is one overview across your projects. Open it from the sidebar entry above
Automations, or with **Ctrl+Shift+H**. It shows in place of the chat, and the apps open on it:
the desktop app and the Android app start on the Dashboard, with the last project's chat
ready behind it. Picking any chat, from the Dashboard or the sidebar, leaves it, and so does
**Esc** (Back on Android) or Ctrl+Shift+H again. An Android notification or a shared file
opens its chat instead.

![The Dashboard](../assets/dashboard.png)

<!-- source: Sh1d0w/switchboard:src/DashboardPage.qml; Sh1d0w/switchboard:src/DashboardEntry.qml; Sh1d0w/switchboard:src/Main.qml (dashboardOpen) -->

## What it shows

- **The header** has today's date and a one-line summary ("2 waiting on you, 1 at work").
  **All projects** narrows every widget to one project. The time chip says when the numbers
  were read; click it to reload.
- **Status board:** how many chats are working, need you, are queued or idle, and how many
  finished today. A state with chats in it is lit in its colour, the same colour the sidebar
  uses for it.
- **On it now:** the chats at work, waiting on you or queued, each with its current step and
  task-list progress when it has one. Below them, while there's room, is what **finished
  today**. Click a row to open the chat.
- **Needs you:** the first approvals and questions from the [Needs you inbox](../reference/features.md#notif-001--needs-you-inbox).
  **Answer** opens the inbox (Ctrl+I).
- **Tasks in flight:** each chat with an unfinished task list, with done/total and a bar.
- **Machines:** each machine, online or offline, how many chats it runs, and its CPU,
  memory and disk use (the disk Docker keeps images on, red below 5 GiB free; hover for the
  free space). Settings → Machines → ⓘ → **Storage** shows what Switchboard keeps there.
- **Automations:** the next run, "running now", or "last run failed". Click one to open it.
- **Pull requests:** the open ones first, with draft/open/merged state and checks. Click one
  to open it in the browser.
- **Today:** cost, tokens (input against output), chats started and finished, model
  requests and machines online. These count the whole server, whatever the scope.

## How the numbers are counted

- **Working, need you, queued, idle** count the chats that aren't archived, by the same rule
  as the sidebar's states.
- **Done today** and **finished today** count chats whose status is done and that last
  changed after local midnight, archived ones included: finishing a chat archives it.
- **Chats started** counts chats created since midnight, archived ones included.
- **Cost, tokens and model requests** add up the server's usage records since the server's
  local midnight (`GET /usage?days=1`). Tokens are input plus output; cached input isn't
  counted. Model requests are model calls.
- **Machines online** counts machines the server sees connected now.

The numbers come from what the server already answers: threads, the inbox, automations,
machines, `/usage?days=1`, and each project's pulls. They're read when the page opens, when
the scope changes and when you reload. The task steps stay live from the stream.

The sidebar entry shows a lamp with the number of working chats and a badge with how many
need you.

On Android the Dashboard is the drawer's entry above Automations, the same page in one
column. The time chip reloads it.
