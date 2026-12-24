---
title: Stage agents
description: The models that plan, advise, test and review a project's work, one per stage, each with its own reasoning effort; how to choose them, and what an unset one means.
sidebar_position: 7.4
tags: [concepts, agents, models]
---

# Stage agents

A project can give four stages of its agents' work a model of their own:

| Stage | What it does | Models it can use |
|---|---|---|
| **Planner** | Plans a feature or fix once the agent has researched it, before it implements. | Any that can run agents |
| **Advisor** | Gives a second opinion when an agent is stuck or unsure. See [The advisor](advisor.md). | Any |
| **Tester** | Builds, runs and exercises the finished work, and passes or fails it. | Any that can run agents |
| **Reviewer** | Code-reviews the work once the tester passes. | Any that can run agents |

**Every stage is none until you set it, and nothing stands in for an unset one.** There is no
server-wide default.

Each stage call is a chat of its own, shown under the agent's and counted in **Usage**, so every
stage you set adds time and cost to the tasks it applies to.

## Choosing them

| Where | What |
|---|---|
| **Project settings → Stage agents** | A model (or **None**) and an effort for each stage. The effort list has the picked model's own levels and is off when it has none; **Default** is the project's default effort when the model takes it, else the model's own. Picking another model keeps the effort only when that model takes it. |
| `swbctl project set <id> --stage tester=<model>[:<effort>]` | One stage; repeat it for more. `--stage tester=none` clears it. |
| `PATCH /api/v1/projects/{id}` with `stages` | `{"stages": {"tester": {"model": "…", "effort": "high"}}}`. A stage left out stays as it is; one you send is replaced whole; `"model": ""` or `null` clears it. |

A model that can't run agents is refused for the planner, tester and reviewer, and so is an effort
the model doesn't take. Running chats learn of a change after their current turn. A model a stage
uses can't be switched off in its provider's model list; if its provider is removed, the stage has
no model until you pick another, and the setting shows it as not available.

## Updating from a server with a default advisor

Before client API level 3, a project without an advisor of its own used the server's default one
(Settings → Models). That setting is gone: such a project now has **no advisor** until you choose
one. A project's own advisor moves to its advisor stage as it is.

<!-- source: internal/store/stages.go, internal/core/projectpatch.go (StagePatch), internal/core/advisor.go (advisorFor, stageEffort), internal/core/openrouter.go (modelInUse), internal/cli/project.go (stageValue), Sh1d0w/switchboard:src/ProjectDialog.qml, switchboard-android feature/project AgentsSections.kt -->
