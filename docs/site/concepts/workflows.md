---
title: Workflows and the Control Room
description: Graphs of agent blocks, approval gates and joins that Switchboard runs on a task, each pass in a chat of its own, with checked reports and capped loops.
order: 16.5
sidebar_position: 16.5
tags: [concepts, workflows]
---

# Workflows and the Control Room

A **workflow** is a graph you build: **blocks** joined by **edges**. A **run** executes it on one
task. Switchboard moves the run block by block; each agent block's pass is a chat of its own,
so you can open any step and read what it did. The **Control Room** shows every project's runs
live, and the questions they wait on you for.

The contract for the apps is [Workflows (API)](../reference/workflows.md).

## Blocks

| Kind | What it does |
| --- | --- |
| **Start** | Where the run begins; its edges go out on `start`. |
| **Agent** | An agent with its own model and instructions. It reports one of its **outcomes**; the outcome picks the edge the run takes. |
| **Approval gate** | Waits for you. Its outcomes are your choices (the preset's: Approve, Request changes). Only you answer a gate, never an agent. |
| **Join** | Waits for its incoming branches: **all** of them, or **any** (the first; the others are stopped). |
| **End** | Finishes the run: a draft pull request per repository its branch changed, and its report. |

Nothing about a block is fixed by its role: every agent block has its own model, instructions,
outcomes, done checks, declared outputs and workspace rights. Roles (planner, implementer,
tester, reviewer, verifier) only name the preset a block started from.

### What an agent block declares

- **Outcomes**, each optionally guarded: *tests passed* (its last check after its last change
  passed) or *outputs* (every declared output filled).
- **Outputs**: a headline, and named slots (a plan, the changes, test results, findings). Later
  blocks read them in their instructions as `{{from.planner.plan}}`, `{{from.tester.headline}}`
  or `{{from.reviewer.summary}}`.
- **Definition of done**: checks its report must pass before the run takes it: *headline*,
  *outputs*, *tests passed*, *committed*. The checks are Switchboard's own (no model judges them).
- **Workspace**: **write** (it changes and commits code), **read-only**, or **none**. A run has
  one writer at a time: a second write block waits until the first ends.

### Loops

An edge marked **back** sends the work to an earlier block, with the reporting block's issues:
the run starts a new **generation**, the passes after that block are marked outdated, and the
earlier block runs again with the previous pass's report and the issues in its prompt. Each
back edge has a cap (default 3, at most 10); when it's reached, the run asks you: one more
pass, or stop.

## A run

- A run pins the workflow's revision it started on: editing the workflow doesn't change runs
  already going.
- It has one container and one branch (its own chat's), shared by its blocks; their commits
  carry `Sb-Block` and `Sb-Pass` trailers, so you can see which pass wrote what.
- **When a report is refused** (an outcome the block doesn't have, a done check that fails),
  the agent is told what's missing and reports again. After 2 unknown outcomes or 3 failed
  checks, or when a pass's chat ends without a report, the run asks you: run it again (with
  your note) or stop.
- A server restart picks runs up where they were; a pass whose chat was lost asks you.

### Services shared between blocks

Blocks share the run's container, and with it its Docker (images, containers, volumes), browser
and Android device: nothing is torn down between blocks, and while the run works none of them
is stopped for being idle. A block that starts, stops or changes services (a Compose stack, a
dev server, a database) says in its report how it left them: the Compose project and file, the
URLs or ports, where the data lives and how it was seeded, the test credentials, and how to
check it's healthy. Every later block's prompt carries that, with the rule to check it and
reuse a running stack, on its data, before starting one: data stays in named volumes, a stop
keeps them, and a restart doesn't seed again unless the block needs fresh data. While a run
waits on you, the usual idle rules apply; the next block starts the stack again on the same
data.

## Starting one

- In the composer, type `$`, pick a workflow, then write the task and send: the run starts on
  that text. `$` picks it by its name in lower case with dashes, so a name needs a letter a–z
  or a digit, and no two of a project's workflows share one.
- **Feature dev** is the starter: Planner → your approval → Implementer → Tester and Reviewer side
  by side → Verifier → a draft pull request. Tester and your approval can send the work back
  (each at most 3 times). Add it from the Control Room's **New workflow**.

### Drafting one with your coordinator

Ask your coordinator (or any of your chats) to draft or change a workflow: it reads the
project's workflows, checks a graph, and proposes the whole thing. You see an approval with
what it changes — blocks, fields, edges and loop caps — and only your **Approve** saves it,
through the same save as the editor: it then shows in the editor and the Control Room, and `$`
starts it. If the workflow was saved since the agent read it (you edited it meanwhile), the
approval saves nothing and the agent reads it again. It can also start a run when you ask.

## The Control Room

The **Control Room** (desktop: Operator → Control Room, and the sidebar entry under Operator;
Android: its own screen) lists live runs first (those waiting on you on top) with their graphs,
and the runs that ended today. Its **Questions** inbox has every question runs wait on — gates,
loop caps, refused passes — with their options and a note; **All chats** also lists the chats'
own questions.

On Android you change a block's fields (model, instructions, outcomes, checks); the graph
itself is edited on the desktop.
