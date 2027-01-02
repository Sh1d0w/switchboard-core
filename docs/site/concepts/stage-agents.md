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
server-wide default, and one stage never does another's work: with an advisor but no reviewer,
nobody but the agent itself reviews its work.

Each stage call is a chat of its own, shown under the agent's and counted in **Usage**, so every
stage you set adds time and cost to the tasks it applies to.

## Choosing them

| Where | What |
|---|---|
| **Project settings → Models → Stage agents** | A model (or **None**) and an effort for each stage. The effort list has the picked model's own levels and is off when it has none; **Default** is the project's default effort when the model takes it, else the model's own. Picking another model keeps the effort only when that model takes it. |
| `swbctl project set <id> --stage tester=<model>[:<effort>]` | One stage; repeat it for more. `--stage tester=none` clears it. |
| `PATCH /api/v1/projects/{id}` with `stages` | `{"stages": {"tester": {"model": "…", "effort": "high"}}}`. A stage left out stays as it is; one you send is replaced whole; `"model": ""` or `null` clears it. |

A model that can't run agents is refused for the planner, tester and reviewer, and so is an effort
the model doesn't take. Running chats learn of a change after their current turn. A model a stage
uses can't be switched off in its provider's model list; if its provider is removed, the stage has
no model until you pick another, and the setting shows it as not available.

## How the stages are used

The agent doing the work starts a stage itself, with `switchboard_request_consult` and its `stage`.
It runs as a [consult agent](consult-agents.md) in that agent's container and workspace, on the
model and effort you set, with the stage's own instructions. A tester and a reviewer end with a
**verdict**, pass or fail.

1. **Planner:** for big or unclear work, after the research and before the first change. It's a
   reminder, once, at the agent's first todo list or first code change; never a block. Not called,
   it's recorded as skipped. The agent hands over under eight headings (goal, constraints, findings,
   files, decisions, open questions, remaining work, what's verified), and the planner also gets
   [Switchboard's record](consult-agents.md#what-the-record-holds) of the agent's work. It builds on
   those findings, and its report names what the handover lacked.
2. **Tester:** once the code is committed and the agent's own checks pass. It runs and exercises the
   change. A pass that rests on a build or linter alone is refused, and so is one where the tester
   itself left the product's code changed. Its scratch files, its todo list and what the agent
   edits meanwhile don't count.
3. **Reviewer:** after the tester's pass. It must load the `code-review` skill, and covers the whole
   codebase, not only the diff.

## What holds an agent's handover

For an agent the coordinator (or a chat) started, `report`, marking its request ready for review and
opening one that isn't a draft are refused until every tester and reviewer you set has passed its
code change. The refusal names the stage and what to do. The request's gates in the apps read the
same check:

| State | What it means | Holds the handover |
|---|---|---|
| Passed | Its verdict was a pass, and the agent acknowledged the report. | no |
| Not needed | No code changed (documentation alone, or nothing). | no |
| Hasn't passed (`missing`) | It hasn't run, or its latest run ended without a verdict. | yes |
| Running | It's at work. | yes |
| Passed, not taken in yet (`unread`) | Its report isn't acknowledged. | yes |
| Failed | Its verdict was a fail. | yes |
| Out of date (`stale`) | Code changed after the tester began and before a review began, or in a file the reviewer didn't see. | yes |
| Waits for the tester (`waiting`) | The reviewer, before the tester's pass. | yes |
| Can't run (`blocked`) | See below. | yes |

- **Fixes to the review's findings don't need another test run.** After a failed review the agent
  fixes and starts the reviewer again; after a pass, it fixes what's left and hands over.
- **That holds for the files the reviewer saw.** Code changed in any other file is tested (when
  there's a tester) and reviewed again, whatever the review's verdict was.
- **When a stage can't run, the work waits.** Two runs in a row without a verdict (its model is down
  or rate-limited, or was removed), three runs since its last pass without settling the work, or a run you ended: the
  stage is blocked, and the agent tells its coordinator. Nothing goes out with the stage left out.
  A message from the coordinator lets it try once more; a message from you, or another model for the
  stage, starts the count afresh. Clearing the stage lifts it. A run cut off by a restart doesn't count.
- **Switchboard decides what isn't needed,** from what the agent's branch holds against where it
  started, whoever or whatever put it there (an installer, a script, a merged branch); where git
  can't tell, from the agent's steps. An agent can't declare a stage unnecessary.
- **A stage you set applies to tasks given after it;** one you clear stops applying at once.
- **Code changed after a report** is tested and reviewed again: more work you or the coordinator ask for,
  a review's comments on the request, or what the agent adds by itself. A fix for a failing check or a
  merge conflict on the request isn't, as long as the request still fails or conflicts and nothing else was
  asked since the agent last stood idle. Nor is merging the base branch in without conflicts, unless the
  base changed lines right beside the agent's, or renamed a file it changed.
- **The passes outlive the report.** A question the agent answers, a merge of the base or work
  it leaves uncommitted doesn't undo them, unless it reported with uncommitted edits to code files it had
  committed. They go when the branch's committed code changes, or when it starts a stage on new changes. Switchboard learns what is committed when the agent's turn ends, and when it
  pushes or hands over: an edit counts as a change until then.
- **Plain chats** get the instructions and the reminder, never a refusal. **The coordinator** has no
  stages: it delegates. An agent too deep to start another (three levels) isn't held to them: the
  agent that started it runs them on what it takes over.

The agent's report carries a line on how each stage stands ("Stages: planner skipped (the agent
didn't call it), tester passed, reviewer passed.").

## Updating from a server with a default advisor

Before client API level 3, a project without an advisor of its own used the server's default one
(Settings → Models). That setting is gone: such a project now has **no advisor** until you choose
one. A project's own advisor moves to its advisor stage as it is.

<!-- source: internal/store/stages.go, internal/core/projectpatch.go (StagePatch), internal/core/stages.go (stageStates, stageGate, requestStage, stageVerdict), internal/core/prompts/stage-*.md, internal/core/advisor.go (advisorFor, stageEffort), internal/core/openrouter.go (modelInUse), internal/cli/project.go (stageValue), Sh1d0w/switchboard:src/ProjectDialog.qml, switchboard-android feature/project AgentsSections.kt -->
