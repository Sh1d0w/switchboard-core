---
title: Where a chat runs (placement)
description: How Switchboard picks the machine a new chat starts on, and why a chat stays there.
sidebar_position: 14
tags: [concepts, machines]
---

# Where a chat runs

Chats run in Docker containers on the machines in your pool: the server itself ("This
machine") and any others you added in **Settings → Machines**. When a chat starts and has
nowhere to run yet, Switchboard picks the machine with the most room for it. Once a chat
has started somewhere, that machine is its *home*.

<!-- source: internal/core/placement.go; internal/core/imageshare.go (machineSharesImages); internal/core/machines.go (placeChat, pickMachine, machineGrace); Sh1d0w/switchboard:src/ChatPane.qml (on <machine> tooltip); Sh1d0w/switchboard:src/MachinesPane.qml (price) -->

## A chat stays on its home machine

A chat's workspace, its uncommitted work and the agent's session live on its home machine,
so it always starts there again. It moves only when its machine is drained (**Runs chats**
off), removed, or loses a label the project needs. It then starts on another machine from
its branch, with a hand-off brief, and the uncommitted work stays behind. If the home
machine is offline, the chat waits for it: up to a minute, or for the rest of the machine's
**five-minute grace** when it has stopped polling but is within it (a flaky link keeps the
machine's containers running — see
[Adding machines → How the pool works](../how-to/add-machines.md#how-the-pool-works)): a
start or a message waits rather than fails, and the machine's chats are taken as gone only
past the grace. A machine whose service is stopping or restarting
reads offline from that moment (its agent says so as it goes), so a new chat isn't placed
on it then. An agent that is killed, or can't reach the server as it stops, can't say so: that
machine reads offline after 45 seconds without a sign of life.

Running chats are never moved to even out the load. Only the start of a new chat, or of
one whose home machine is gone, is a placement.

## The candidates

A machine can take a new chat when it:

- runs chats (it isn't draining or being removed),
- is online,
- has every label the project asks for, and
- can run what the project has turned on. Only [Android devices](../how-to/android-devices.md) count here: a
  [Mac](../how-to/mac-machines.md) can never run them, so it is passed over. If no other machine is left, the chat
  doesn't start and says why. A machine that could run them after some setup isn't passed over.

If only one machine qualifies, the chat goes there, and nothing is measured.

## How the best machine is chosen

With more than one candidate, each gets a score from its latest usage sample. The server
reads every online machine's CPU, load, memory and disks every 30 seconds. It never reads them at the moment of placement, so a placement takes no
extra time.

| Part | Weight | What counts |
|---|---|---|
| CPU | 0.35 | how idle it is: the mean of busy time (smoothed over samples) and the 1-minute load per core |
| Memory | 0.25 | available ÷ total |
| Disk | 0.10 | free ÷ total, on the disk Docker keeps images and containers on |
| Chats | 0.30 | 1 − (chats there ÷ its capacity); [orchestrators](#orchestrators) don't count |
| Image | +0.10 | the project's current image (for its current bootstrap) is already there: no pull needed |
| Browser | +0.15 | the machine hasn't said it can't run [agents' browser](../how-to/browser-for-agents.md) (it runs it, or hasn't reported since it connected), or the project's browser is off |
| Repositories | +0.03 | the project's repositories are already there (always true on the server) |
| Price | up to +0.03 | cheaper machines score more; a machine without a price counts as free |

The highest score wins. A tie goes to the server, then to the machine added first.

**Locality** saves a pull. Images are built once, on the server; a machine that hasn't got
the project's current image pulls it before the first chat starts there (only the layers it
lacks), which takes longer than starting from an image it has. It doesn't build it. The
bonus is worth about a third of a machine's CPU, so a busy machine with the image still
loses to an idle one without it. A new bootstrap script, or a new base image, means no
machine has the current image until it pulls the new one. (A machine with another kind of
CPU than the server builds its own images; for it, the bonus means it has built the current
one.)

**The browser** is a preference, not a rule. New chats of a project with the browser on lean to
machines that can run it (a chat on one that can't has no browser): the bonus is a little more
than the image's, so a much busier machine that can run it still loses to an idle one that
can't, and a project whose machines can't run it still gets one of them. The placement's
reason says "it can run the project's browser" when that decided it.

**Price** is a tie-breaker. Set a machine's cost per hour in **Settings → Machines** (the machine's pencil button),
in any currency (use the same one for every machine). It decides between machines with
about as much room. It never sends a chat to a crowded machine because it's cheap.

## Floors and full machines

Some machines are passed over while others are better:

1. A machine with less than **15% of Docker's disk free** (at least 5 GiB, at most 100 GiB), or less than **1 GiB of
   memory available**, is skipped.
2. A machine running as many chats as its **capacity** comes after the ones with room.
   Stopped and done chats don't count, even while their container is still up (unless a consult
   agent works in it).
   Capacity is a preference, not a limit: when every machine is full, the chat still starts
   on the least full one.

If every candidate is below a floor, the chat starts on the least short one (the most free
disk, then the most memory), and the chat shows a warning saying so.

A machine found below the disk floor is also tidied at once (at most every 10 minutes): the
server sweeps its own images and package caches, another machine runs its tidy-up (what it no
longer needs, earlier images, oversized caches, the build cache), and the stopped Docker,
browser and device disks of done and archived chats there are freed. A lone server is checked
as often, though placement has nothing to choose. See a machine's storage item by item
in [Add machines](../how-to/add-machines.md#see-and-free-a-machines-storage).

The same samples give each machine's **pressure** (ok, busy or high, with the reason): the apps show it
on the Machines page and an agent can ask for its own machine's with `machine_status`. It changes
no placement and holds no chat back.

A machine without a recent sample counts as half free: an older agent, a machine that
isn't Linux, or one that just connected. It is never skipped for its floors.

## Orchestrators

A project's orchestrator (its main chat) is light: about 600 MB, on the plain base image, with no
repositories, builds, Docker, Android device or browser. So it takes none of a machine's capacity:

- It doesn't count as one of the chats there, running or just placed, so workers have the whole capacity.
- A full machine isn't passed over for it. It goes where CPU, memory and disk have the most room, and
  the image and repositories bonuses don't apply. The floors above do.

Settings → Machines and `swbctl machine list` count the other chats against capacity;
`swbctl machine list` shows the orchestrators beside them.

## Many chats at once

When a coordinator starts several agents at once, they would otherwise all pick the machine
that looked idle a moment ago. Each placement (but an orchestrator's) therefore counts against its machine right
away:

- as a chat, for 90 seconds, and for as long as the chat is still starting (an image build or pull),
  until it runs there or its start fails;
- as one busy core and 1 GiB of memory, until a usage sample includes it.

Six chats started together on equal machines split evenly.

## Seeing why

Every placement records its reason: the strongest few factors that set the winner apart.
For example, "best of 3 machines: CPU 12% busy, its image is already there, 1 of 4 chats".

- **Desktop and Android:** open the chat header's **•••** menu (Android: **•••** sheet) and look at
  **on `<machine>`** under **Where it runs** (it reads **on the server** when the chat runs on the server and there
  was a choice; hover it on the desktop for why it started there; Android says so under it). A yellow warning icon appears there when the chat had to start on a
  machine short of disk or memory, and the chat shows a line with the warning.
- **API:** `GET /api/v1/threads/{id}` returns `placement` (`machine`, `reason`, `warning`).
  Each placement is also a `placed` event on the chat, with every candidate's scores.

The feature inventory lists each rule with its acceptance criteria as `PLACE-001` to
`PLACE-008`, in the [feature inventory](../reference/features.md).

## Related

- [Add machines](../how-to/add-machines.md)
