---
title: Dashboard
description: One page over every project: what needs you, what's moving, machines, pull requests and today's numbers.
sidebar_position: 17
tags: [concepts, dashboard, desktop]
---

# Dashboard

The **Dashboard** is one overview across your projects. Open it from the sidebar entry above
Automations, or with **Ctrl+D**. It shows in place of the chat, and the apps open on it:
the desktop app and the Android app start on the Dashboard, with the last project's chat
ready behind it. Picking any chat, from the Dashboard or the sidebar, leaves it, and so does
**Esc** (Back on Android) or Ctrl+D again. An Android notification or a shared file
opens its chat instead.

![The Dashboard](../assets/dashboard.png)

<!-- source: Sh1d0w/switchboard:src/DashboardPage.qml; Sh1d0w/switchboard:src/DashboardEntry.qml; Sh1d0w/switchboard:src/Main.qml (dashboardOpen) -->

## What it shows

- **The header** has today's date and a one-line summary ("2 waiting on you, 1 at work").
  **All projects** narrows every widget to one project. The time chip says when the numbers
  were read; click it to reload.
- **Three tiles:** **Need you** (with what waits, by kind: "1 approval, 1 question"), **At
  work** (working and queued chats, "1 queued for a slot") and **Done today** (with the
  scope's cost and tokens). A tile with chats in it is lit in its state's colour, the same
  colour the sidebar uses for it.
- **Feed:** what the project's agents and automations posted for you to read, beside *Moving
  now*: unread first, a *Needs a look* band for unread alerts, *Pinned*, then a group per day.
  Both cards have the same fixed height and scroll inside themselves, so a long feed never
  moves the widgets below. Read items collapse to one line; **All**/**Unread**, **Mark all
  read**, and on hover pin, mark read and dismiss (with **Undo**). See [the feed](#the-feed).
  A server too old for the feed gets no card, only one line at the page's foot: "The feed
  needs a newer server. Update in Settings › Server", which opens that page.
- **Moving now:** the chats at work, then the queued ones, then any other chat with a task
  list under way (newest first in each group), each with its current step and the list's
  progress; then the automations whose last run failed, marked so, with **Open**. Chats
  waiting on you are in *Needs you*, not here. Below them, up to eight rows in all, is what
  **finished today**. Click a row to open the chat.
- **Needs you:** the first approvals and questions from the [Needs you inbox](../reference/features.md#notif-001--needs-you-inbox).
  **Answer** opens the inbox.
- **Server:** what waits on the server itself, not in a project, so it shows whatever the
  scope, and only while something waits: changes another Owner device asks you to approve, with
  the time left, then connected tools that need a sign-in (one row a tool) and machine notices.
  **Review** opens the approval; **Sign in** and **Open** the settings where it's settled.
- **Machines:** "2 of 3 online", then one row each: how many chats it runs and its CPU,
  memory and disk use in a line ("CPU 34% · RAM 50% · disk 62%"), only a reading in trouble
  in red (CPU or memory at 90% and up; the disk Docker keeps images on below the server's
  floor, 15% of the disk within 5–100 GiB free); an offline one says since when ("offline
  3d"). Settings → Machines → ⓘ → **Storage** shows what Switchboard keeps there.
- **Pull requests:** the open ones first, with draft/open/merged state and checks. Click one
  to open its preview in the app (the browser, when the server or your device can't show it). The card loads until the first answer — a skeleton, never an
  empty list over real pull requests: when every read fails it says so with a retry, and a
  partial answer shows what answered; only then can the empty state mean no pull requests.
- **Today:** cost, tokens (input against output), chats started and finished, model
  requests and machines online. These count the whole server, whatever the scope.

## How the numbers are counted

- **Need you** counts the scope's inbox items and everything in the *Server* card; **At work**
  counts the chats working or queued that aren't archived, by the same rule as the sidebar's
  states.
- **Done today** and **finished today** count chats whose status is done and that last
  changed after local midnight, archived ones included: finishing a chat archives it.
- **Chats started** counts chats created since midnight, archived ones included.
- **Cost, tokens and model requests** add up the server's usage records since the server's
  local midnight (`GET /usage?days=1`). Tokens are every token the models read and wrote:
  input, cache reads and writes, and output (the rows' `tokens`), as Settings → Usage counts
  them; the bar splits input (cache reads with it) from output, and the line under it says
  input, cached and output as Settings → Usage does. Model requests are model calls. The
  *Done today* tile takes the scope's rows only; the *Today* card all of them.
- **Machines online** counts machines the server sees connected now.

The numbers come from what the server already answers: threads, the inbox, automations,
machines, `/usage?days=1`, each project's pulls, and the feed. They're read when the page
opens, when the scope changes and when you reload. The task steps, the feed and the other
live widgets stay live from the stream. The server sends no event when it records a model
request, so while the page shows (not while the app is minimized or in the background), the
apps also read `/usage?days=1` again 1.5 s after a chat changes (its `updated` moves on; the
changes during the wait share that read) and every 30 s, which also crosses the server's
midnight: cost, tokens and requests move with the chat counts beside them. An older answer
never replaces a newer one.

## The feed

The feed is where the project's **agents and automations** post short things you should read: a
morning digest of what changed in the repositories, a table of promo products from a connected
tool, a reminder with a due time, an alert when a deploy fails, a one-line note. A chat posts
with its `feed_post` tool; there is deliberately no tool that reads the feed back, so an item
never becomes an instruction to an agent.

- **Five kinds** pick the icon and the colour: digest, list, alert, reminder, note. An alert
  also has a severity, and every unread alert sits in the *Needs a look* band above the day
  groups (its severity shown in the item), so a 02:14 deploy failure is never buried.
- **A title and a short markdown body** (120 characters and 8 KB), up to six labels, and at
  most one link: an artifact (the full report) or a web address. Opening it is your click.
- **The same key replaces.** An automation that posts its morning digest with the same key
  every day replaces yesterday's item and marks it unread again, instead of stacking up.
- **Reading is quiet:** nothing auto-opens, read items shrink to one line, and on hover an item
  offers three things: the **bookmark** pins it — it keeps a place in *Pinned* and is never
  pruned — the **check mark** reads or unreads it, and the **cross** dismisses it, with **Undo**
  in the toast putting it back. Each acts at once on the item and on the page.
- **Kept and capped:** read or dismissed items go after 30 days, unread ones after 90, pinned
  ones stay; a project holds 200 items and a chat may post 30 an hour, refused with what to do
  over that, never silently dropped.

On Android the feed is a card of the same Dashboard, above *Moving now*, with the same five
kinds, groups and actions.

The sidebar entry shows a lamp with the number of working chats and a badge with how many
need you, the *Server* card's items included.

On Android the Dashboard is the drawer's entry above Automations, the same page in one
column, with *Needs you* first, above the tiles, and gone while nothing waits. The time chip
reloads it.
