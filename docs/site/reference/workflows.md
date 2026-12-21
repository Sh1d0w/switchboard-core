---
title: Workflows (API and client contract)
---

# Workflows: API and client contract

A workflow is a graph of blocks the user builds; a run executes it on a task. This page is the
contract between the server and the apps: the gate, routes, objects, events and rendering
rules. The user guide is [Workflows](../concepts/workflows.md); the access decision is row
`workflows` in [Access decisions](../concepts/access-decisions.md#workflows).

<!-- source: internal/core/workflowgraph.go, internal/core/workflows.go, internal/core/workflowapi.go, internal/store/workflows.go, internal/api/workflows.go -->

## Gate

Additive, gated by its key and not by an API level: a client shows the **Control Room** and the
`$` picker only when `/whoami` has `"workflows": true`, and calls no route below otherwise.

## Routes

Every route is Device scope (any paired device, as the chats are).

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/workflows` | `{"workflows": [Workflow]}`, every project's, or `?project=` one's, by name |
| `GET` | `/api/v1/workflows/{id}` | One `Workflow` |
| `POST` | `/api/v1/workflows` | `{"project_id", "name", "description", "graph"}`, or `{"project_id", "preset": "feature-dev"}` (the starter, on the project's default model, named "Feature dev", else "Feature dev 2"…); answers the `Workflow`. `400` when another of the project's workflows has its `slug`, or when the name has no a–z or 0–9 (no `slug`, so `$` couldn't start it) |
| `PUT` | `/api/v1/workflows/{id}` | `{"name", "description", "graph", "rev"}`: a new rev. `rev` is the one it was read at: `409` when it moved. A graph with problems is saved (drafts). `400` when a new name's `slug` is another workflow's of the project (an edit that keeps its slug is always saved), or when the name has no a–z or 0–9 |
| `DELETE` | `/api/v1/workflows/{id}` | Delete it and its revs (its runs stay); `400` while a run of it is going |
| `POST` | `/api/v1/workflows/validate` | `{"graph"}` → `{"problems": [Problem]}`, nothing saved |
| `POST` | `/api/v1/workflows/{id}/runs` | `{"task"}`: start a run of its current rev; answers the `Run`. `400` with the first problem when it can't run |
| `GET` | `/api/v1/workflow-runs` | `{"runs": [Run]}` (without `graph`), newest first; `?project=`, `?limit=` (≤ 200, default 50) |
| `GET` | `/api/v1/workflow-runs/{id}` | One `Run`, with its pinned graph |
| `POST` | `/api/v1/workflow-runs/{id}/cancel` | Stop it: every running pass ends, the run is `cancelled` |
| `POST` | `/api/v1/workflow-questions/{id}/answer` | `{"answer", "note"}`: `answer` is one of the question's option ids; `note` goes to the next pass. `400` for another answer, `409` when it was answered or outdated, or the run ended |
| `GET` | `/api/v1/control-room` | `ControlRoom`: every project's live runs, their open questions, the runs that ended in the last 24 h |

## Objects

**Workflow**: `id` (`wf_…`), `project_id`, `name`, `slug` (what `$` matches: lower case, dashes),
`description`, `rev`, `graph`, `created_by`, `created`, `updated` (ms), `problems` (`[]`: it can run).

**Problem**: `message`, and `block` / `edge` when it is about one.

**Graph**: `{"blocks": [Block], "edges": [Edge]}`.

**Block**: `id`, `kind` (`start`, `agent`, `gate`, `join`, `end`), `title`, `x`, `y` (the
editor's), and by kind:

- agent: `role` (the preset it came from: a label only), `model`, `instructions` (may hold
  `{{from.<block>.<slot>}}`, `{{from.<block>.headline}}` or `{{from.<block>.summary}}`, filled in
  from that block's latest pass), `outcomes` (`[{id, label, guard}]`; `guard` `tests_passed` or
  `outputs`), `dod` (any of `headline`, `outputs`, `tests_passed`, `committed`), `outputs`
  (`{headline, slots: [{id, label, kind, required}]}`), `workspace` (`write`, `read-only`,
  `none`), `tools` (Switchboard tool names it keeps; empty: the block default), `satisfies`
  (labels shown on the block).
- gate: `prompt`, `outcomes` (the user's choices).
- join: `join` (`all`: every incoming branch; `any`: the first, the others are cancelled).
- end: `actions` (`pr`: a draft pull request per repository the run's branch changed; `report`).

**Edge**: `id`, `from`, `outcome` (the outcome of `from` that takes it; `start` from the start,
`done` from a join), `to`, `back` (a loop back: a new generation), `max` (how often a back edge
may be taken, 1–10, default 3).

**Run**: `id` (`wr_…`), `workflow_id`, `rev`, `project_id`, `project` (its name), `name`,
`host_thread` (the run's own chat), `task`, `status` (`running`, `needs_you`, `done`, `failed`,
`cancelled`), `error`, `gen` (the generation: one up per loop back), `loops` (`{edge id: times
taken}`), `steps` (`[Step]`, oldest first), `questions` (its open `[Question]`), `graph` (the
pinned rev's; not in lists), `created`, `updated`, `ended`.

**Step** (one pass of a block): `id`, `run_id`, `block_id`, `generation`, `pass` (1, 2… per
block), `thread_id` (the pass's own chat, an agent block's), `status` (`waiting` — for the run's
one writer —, `running`, `done`, `needs_you`, `failed`, `cancelled`), `stale_by` (a pass a loop
back made outdated: the step that sent it back), `outcome`, `headline`, `summary` (its full
report), `outputs` (`{slot: text}`), `issues` (`[text]`), `refusals`, `note`, `started`, `ended`.

**Question**: `id`, `run_id`, `step_id`, `block_id`, `kind` (`gate`, or `needs_you`: a loop
reached its cap, a pass was refused too often or its chat ended without a report), `prompt`,
`options` (`[{id, label}]`), `answer`, `note`, `answered_by`, `answered_at`, `outdated`, `created`.

**ControlRoom**: `live` (`[Run]` with graphs), `recent` (`[Run]` ended in the last 24 h),
`questions` (`[Question]` plus `project`, `run_name`, `run_task`, `block` (its title) and
`thread_id` (the pass's chat, else the run's)), `counts` (`{status: n}`). A run is in one of
`live` and `recent` only: one that ends while the view is read is in `recent`, its questions gone.

## Events

On `/stream`, with the project's id (see [Events](events.md)):

| Type | Chat | Payload | What the apps do |
|---|---|---|---|
| `workflow` | none | `id`, `rev`, `name`; `deleted: true` when deleted | Reload the definitions list (and the `$` picker's). |
| `workflow_run` | the run's | `run`, `workflow`, `status`, `gen`, `error` | Reload the Control Room (or the open run). |
| `workflow_step` | the run's | the `Step` | Update the step on the open run's graph. |
| `workflow_question` | the run's | the `Question` | Reload the Control Room's questions and the badge. |

Each question is also an inbox question on the run's chat (`GET /inbox`, a `question` event),
so it notifies and waits under "Needs you" like an agent's: `ask` is `{kind: "choice", options:
[{label}], allow_other: false, workflow_question: "wq_…"}`, its `body` the question's `prompt`.
Its answer (`POST /inbox/{id}/answer`) is an option's label, which the server turns into the
option's id and gives the run, without a note (`400` for another label, `409` as above; a `409`
closes the card too). The run closes the card itself: with the label (an `answer` event) when the
question is answered either way, with no answer (`inbox_resolved`) when it goes out of date or
the run ends or stops. No agent waits on it: `close_question` refuses it.

## Rendering

- **Control Room**: an Operator tab and a sidebar entry under Operator (desktop), a screen of its
  own (Android). Live runs first (`needs_you` before `running`), each with its graph: a block's
  latest step colours it (running, done, needs you, failed, outdated greyed), a back edge taken
  shows `n/max`. A step opens its chat (`thread_id`).
- **Questions inbox**: `questions`, newest first, with the run and block; the options as buttons
  and a note field. A filter **All chats** also lists the chats' own questions (`GET /inbox`),
  without the cards that stand for run questions (`ask.workflow_question` set): those are here once.
- **`$` picker**: in the composer, `$` lists the project's workflows that have no `problems`;
  choosing one and sending starts a run with the message as its `task` (`POST
  /workflows/{id}/runs`), the message is not sent to the chat.
- Text from runs (headlines, reports, questions) is the agents': plain text or markdown, never HTML.
