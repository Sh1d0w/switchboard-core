---
title: Dashboard
description: One page over every project, what needs you first; Needs you in full; the sidebar.
sidebar_position: 17
tags: [concepts, dashboard, desktop, android]
---

# Dashboard

The **Dashboard** is one page over your projects, those that need you first. Of those that need
you, and of the others, the ones being worked on come first, then the latest activity. Open it from the
sidebar, or with **Ctrl+D**. The apps open on it, with the last project ready behind it.
**Esc** (Back on Android) or Ctrl+D again goes back to where you were.

![The Dashboard](../assets/dashboard.png)

<!-- source: Sh1d0w/switchboard:src/DashboardPage.qml, src/DashProject.qml, src/WorkRow.qml, src/Main.qml (openNeeds, leavePage); switchboard-android app/src/main/java/app/switchboard/dashboard/DashboardScreen.kt -->

## A card for each project

A card has at most three rows, then "4 more", which opens the project. A row says the work's
title, what came of it and one fact: how far it is, how many requests wait, or when it last
moved. In this order:

- **What needs you.** A question is answered right there. An approval opens first, so you see the
  exact commit or change. An alert marked urgent is a row too, and not a second time in the feed.
- **What is being worked on**, the latest activity first: agents, and chats without a coordinator.
  A coordinator at work alone has no row, and its project isn't placed among those being worked on.
- **What is ready to merge and new results**, the latest first. **Review and merge** opens the
  request with its checks. Nothing merges from the Dashboard.

An automation whose last run failed, a request no agent has and a chat without a coordinator have
rows as well. The order stays the same until something happens: reading the page again, opening
the app or a routine check of a request that finds nothing new moves nothing.

Click a row for [that piece of work](projects-and-agents.md#work): it opens over the Dashboard,
and Back (Esc on the desktop) returns to where you were. Click the card's title for the project. A project with nothing going on is one line: "Quiet since 11:03". A blue dot marks what
is new since you opened it.

Today's cost is at the top; click it for Settings → Usage.

**Server** is a card of its own, only while something waits on the server itself: a change another
Owner device asks you to approve, with the time left, a connected tool to sign in to, or the alarm that someone else may hold a
machine's token. A machine that can't run Docker, Android devices or browsers says so in **Settings → Machines**, not here.

## Needs you

**Needs you**, at the top of the page, shows everything that waits, in full: each question with
its choices, each approval with its commit open. A click on a notification opens it at that item.
See [Grants and approvals](grants-and-approvals.md#other-things-that-need-you).

![Needs you: everything waiting for you, across projects](../assets/needs-you.png)

## The sidebar

The sidebar has the Dashboard (with how many things need you), **Operator**, **Automations** and
your projects; the arrow beside a project opens its agents, and the **+** beside *Projects* makes a new
one. Above **Settings**, a line shows only while it's true: the server can't be reached or has an
update, backups fail or are paused, a machine is offline, full, overloaded or low on disk. Click it to
get to the settings where it's settled.

<!-- source: Sh1d0w/switchboard:src/Sidebar.qml, src/SidebarLine.qml; switchboard-android app/src/main/java/app/switchboard/ui/Sidebar.kt, SidebarLines.kt -->

## Where the numbers come from

- **Needs you** counts what waits in every project and in the *Server* card.
- **The cards** are one answer of the server (`GET /work`), kept live by its events. An older server
  doesn't have it: the apps then put the same cards together themselves, without the outcomes.
- **Today's cost** adds up the server's usage records since its local midnight
  (`GET /usage?days=1`), for every project. It's read again 1.5 s after a chat changes and every 30 s
  while the page shows.

## The feed

The feed is where the project's **agents and automations** post short things you should read: a
morning digest of what changed in the repositories, a table of promo products from a connected
tool, a reminder with a due time, an alert when a deploy fails, a one-line note. A chat posts
with its `feed_post` tool; there is deliberately no tool that reads the feed back, so an item
never becomes an instruction to an agent.

- **Five kinds** pick the icon and the colour: digest, list, alert, reminder, note. An alert
  also has a severity: an unread urgent one is a row of its project's card, any other sits in the
  *Needs a look* band above the day groups, so a 02:14 deploy failure is never buried.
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

The feed is a column beside the cards, under them on Android and in a narrow window, and goes when
it's empty. A server too old for it gets one line instead: "The feed needs a newer server. Update
in Settings › Server".
