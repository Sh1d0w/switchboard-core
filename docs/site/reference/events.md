---
title: Events
description: Every event type Switchboard emits, its payload, whether it is stored, and how clients read them.
sidebar_position: 5
tags: [reference, events, api]
---

Everything that happens in Switchboard is an event: a message you send, a chunk of the agent's answer, a tool it ran, an agent it started, a push, a build line. The control plane writes most events to its SQLite database and sends all of them, live, to every connected client. The desktop app and `swbctl` are views over this stream. This page explains the event envelope, how to read events over the HTTP API, and every event type with its payload.

## The event envelope

Every event has the same JSON shape:

```json
{
  "id": 4821,
  "project_id": "pj_8c1e2a9b40",
  "thread_id": "t3f9a1c2b7d",
  "type": "tool_call",
  "payload": { "id": "call_1", "title": "bash", "kind": "execute", "status": "completed", "input": "...", "output": "..." },
  "ts": 1764331200000
}
```

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | Increasing event id, assigned when the event is stored. `0` for a transient event. |
| `project_id` | string | The project. Empty for events that aren't about one project (`machines`, `connection`, `project_deleted`). |
| `thread_id` | string | The chat (the API calls a chat a thread). Empty for project-level events such as `build` or `project`. |
| `type` | string | The event type (see below). |
| `payload` | object | Type-specific data. For `machines` it is `null`. |
| `ts` | integer | Time, in Unix milliseconds. `0` for a transient event. |
| `ephemeral` | boolean | `true` for a transient event. Left out otherwise. |

<!-- source: internal/store/store.go:910-935 -->

### Stored and transient events

Most events are **stored**. They are written to the database first, get an `id` and `ts`, and can be fetched again later. Chat history is just the stored events of a chat.

A few are **transient** (`ephemeral: true`): they are only sent to clients connected at that moment. These are things that are useless later or would flood the database, like streamed text chunks, in-progress tool steps and build log lines. A transient event has `id` 0 and `ts` 0. It never appears in the REST endpoints or in a stream replay, and a client that falls behind may miss it. Each final result also arrives as a stored event: `assistant_text` after the `assistant_delta` chunks, and `tool_call` after `tool_progress`.

Events are kept until their chat or project is deleted. Deleting removes them.

<!-- source: internal/core/engine.go:137-163, internal/store/cleanup.go:58-60, internal/store/cleanup.go:131-134 -->

### Secrets are masked

Before a project's event is stored or sent, every string in its payload is checked against the project's secret values. Each value 6 characters or longer is replaced with `•••`. Shorter values aren't masked, because they would match ordinary words.

<!-- source: internal/core/engine.go:151, internal/core/engine.go:172-235 -->

## Reading events

The API listens on `http://127.0.0.1:7777` by default. It has no accounts: it answers [paired devices](client-contract.md) only, and only this computer (or your tailnet, through `tailscale serve`) can reach it, and agents' containers can't.

<!-- source: internal/daemon/serve.go, internal/api/api.go:709-715 -->

### Fetch stored events

| Endpoint | Returns |
|---|---|
| `GET /api/v1/threads/{id}/events?since=N` | Stored events of one chat with an `id` greater than `N`, oldest first, at most 5000. |
| `GET /api/v1/threads/{id}/events?last=N&before=M` | The chat's newest `N` stored events (at most 5000) with an `id` below `M` (`before` optional), oldest first: a transcript read from its end, page by page. |
| `GET /api/v1/projects/{id}/events?since=N` | The same for a whole project. |
| `GET /api/v1/last_event` | `{"id": N}`: the newest stored event id overall. |
| `GET /api/v1/projects/{id}/last_event` | `{"id": N}`: the newest stored event id in a project. |

`since` defaults to 0. If a chat has more than 5000 events, ask again with `since` set to the last `id` you got.

```bash
curl -s 'http://127.0.0.1:7777/api/v1/threads/t3f9a1c2b7d/events?since=0' | jq -r '.[] | "\(.id) \(.type)"'
```

`swbctl log` prints a chat's history the same way:

```bash
swbctl log t3f9a1c2b7d
```

<!-- source: internal/api/api.go:357-381, internal/api/api.go:436-444, internal/store/store.go:976-1008, internal/cli -->

### Follow the live stream (SSE)

`GET /api/v1/stream` is a Server-Sent Events stream of every event, stored and transient.

| Query or header | Meaning |
|---|---|
| `project` | Only this project's events, plus events that belong to no project (`machines`, `connection`, `project_deleted`). Leave it out to get everything. |
| `since` | Replay stored events with an `id` greater than this first. |
| `Last-Event-ID` header | Overrides `since`. Browsers send it on reconnect. |

The stream works like this:

1. **Replay.** Stored events after `since` are sent, in pages of 1000, until there are none left.
2. **Ready.** A named event marks the switch to live events. `last` is the newest id replayed:

   ```text
   event: ready
   data: {"last":4821}
   ```

3. **Live.** New events follow as they happen. A stored event carries an `id:` line, so the browser's `EventSource` can resume from it. A transient event has only a `data:` line.
4. **Keep-alive.** A `: ping` comment comes every 20 seconds. The desktop app treats 45 silent seconds as a dead connection and reconnects.

If a client reads too slowly and its buffer of 2048 events fills up, the server replays the stored events it missed before going on. Transient events lost that way are gone.

:::tip
Don't start with `since=0` unless you really want all history. First read `GET /api/v1/last_event` (or the project's), load the current state, then stream from that id. The desktop app and `swbctl watch` both work this way.
:::

```bash
last=$(curl -s http://127.0.0.1:7777/api/v1/projects/pj_8c1e2a9b40/last_event | jq .id)
curl -N "http://127.0.0.1:7777/api/v1/stream?project=pj_8c1e2a9b40&since=$last"
```

```text
id: 4822
data: {"id":4822,"project_id":"pj_8c1e2a9b40","thread_id":"t3f9a1c2b7d","type":"status","payload":{"status":"running"},"ts":1764331201234}

data: {"id":0,"project_id":"pj_8c1e2a9b40","thread_id":"t3f9a1c2b7d","type":"assistant_delta","payload":{"message_id":"m1","text":"Looking"},"ts":0,"ephemeral":true}
```

`swbctl watch` follows a project and prints events as they come. `swbctl send --wait` does the same for one chat and its agents until they are all at rest:

```bash
swbctl watch pj_8c1e2a9b40
```

<!-- source: internal/api/api.go:607, internal/api/api.go:1009-1078, internal/core/engine.go:258-302, Sh1d0w/switchboard:src/backend.cpp:515-530, Sh1d0w/switchboard:src/backend.cpp:1346-1372, internal/cli -->

## Where events come from

Events have two sources:

- **The control plane** emits most of them itself: when you send a message, an agent calls a Switchboard tool, a container starts, a build runs, and so on.
- **The runner** inside each chat's container turns OpenCode's updates (over ACP) into events. It batches them about every 60 ms and posts them over the chat's control socket (`POST /events`). The control plane accepts only 13 types from a runner and drops anything else. The runner decides whether each one is transient. Some also change state: `run_started` confirms the messages that started the turn and sets the chat to `running` (and, for an archived chat, forgets an earlier unsaved-work finding, with a `thread` event), `run_finished` sets it back to `idle`, `todo_update` is capped and saved as the chat's todo list, and `session` only records the agent's session id and is never passed on to clients.

If posting fails, the runner keeps stored events and retries every second. Transient ones are dropped.

<!-- source: runner/main.ts:29-59, internal/core/ctl.go:137-211, internal/core/ctl.go:297-301 -->

## Event types

There are 85 event types. Clients see 84 of them, because `session` stays inside the control plane. The **Clients** column says what uses each one:

- **chat**: the desktop app's chat transcript (`chatmodel.cpp`).
- **app**: the rest of the desktop app: sidebar, inbox, artifacts, todos, build log, status (`backend.cpp`).
- **swbctl**: `swbctl log` and `swbctl watch`.

**Stored** is "yes" when the event is written to the database, and "no" for a transient event.

### The agent's turn (from the runner)

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `run_started` | A turn begins: the runner hands the agent its waiting messages, or starts a compaction you asked for (`/compact`). | `mail_ids` (array of integers): the messages that started it; `compact: true` on a compaction's turn (no messages: the chat is `running` until it ends, and nothing else a turn does happens); `tree` and `head`: the work tree's fingerprint and the repositories' `HEAD` at the start, or `tree_skipped` (see `tool_call`). | yes | chat, app |
| `run_finished` | A turn ends. | `stop_reason` (for example `end_turn`, or `error`), `usage` (the agent's token usage, as OpenCode reports it); `compact: true` after a compaction's turn (the chat goes back to the status it had; `stop_reason: "cancelled"` when it was given up: a second Stop, or its 10-minute deadline). A turn that ended in `error` leaves the chat's status `error` (older servers: `idle`), unless its model couldn't be reached: then it waits for the model (`error` with `kind` `model_unreachable`, below). | yes | chat, app, swbctl |
| `assistant_delta` | A chunk of the agent's answer while it streams. | `message_id`, `text` (the chunk). | no | chat, app, swbctl (`watch`) |
| `assistant_text` | The agent finished a block of text. | `message_id`, `text` (the whole block). | yes | chat, app (unread mark), swbctl |
| `reasoning_delta` | A chunk of the model's reasoning. | `message_id`, `text`. | no | chat ("Thinking", or the text with details shown), app |
| `reasoning` | A block of reasoning finished. | `message_id`, `text`. | yes | chat (by default only that it is thinking; with details shown, the text), swbctl |
| `tool_progress` | A tool call started or changed while running. | `id`, `title`, `kind` (OpenCode's tool kind, for example `read`, `edit`, `search`, `execute`, `fetch`, `other`), `status`, `input` (JSON, cut to 2000 characters). A running shell command (`kind` `execute`, `status` `in_progress`) also has `since` (Unix ms: when it started). No output comes before the `tool_call`. | no | chat, app (what an agent is doing) |
| `tool_call` | A tool call finished. | Same as `tool_progress`, with `status` `completed` or `failed`, plus `output` (cut to about 4000 characters: its start and its end, with `…(N more chars)…` between, then Switchboard's note to the agent, if any, up to 2000 characters; runners from before keep only the start, followed by `…(N more chars)`). A shell command (`kind` `execute`) also has `exit` (its exit code; `null` when it was stopped), `timed_out: true` when it ran past its timeout, and `stopped: true` when it was stopped otherwise (aborted); a non-zero exit still has `status` `completed`; its finished `input` is cut to 16,000 characters, other calls' to 2,000. `started` (Unix ms, the runner's clock) and `ms` say when a call began to run and how long it took. A call that may touch files (every kind but `read`, `search`, `fetch`, `think`; not Switchboard's own tools) has `tree`, a fingerprint of the repositories' work trees after it (tracked and untracked files git doesn't ignore, submodules' and nested repositories' too; a commit doesn't change it), `head` (their `HEAD` commits, hashed), and, when the tree differs from the one before, `tree_changed` (the files, as `repo/path`; past 100, grouped by directory as `repo/dir/`) and `tree_more` (how many more, when even that doesn't fit, or a repository whose changes can't be told: it started afresh since the last fingerprint); or `tree_skipped` (why there's none: the fingerprint took over a second, git failed, too many nested repositories), still with `head`. The run line and the progress watchdog read changes from them. Runners from before don't send these fields. A `tool_call` with an `id` the chat has had already (OpenCode sends its history again after a resumed session, and now and then mid-session) is dropped: it's never stored or passed on. | yes | chat, swbctl |
| `todo_update` | The agent wrote its todo list (OpenCode's todo tool, or an ACP plan). | `items`: array of `content`, `status` (as the todo tool writes it, for example `pending`, `in_progress`, `completed`), `priority`. At most 200 items of 500 bytes. From the runner, `call` names the todo tool's call; a list from a call the chat has had already (history sent again) is dropped, so an old list never comes back. `call` isn't stored. Switchboard sends it too when it ticks an item (a merge, a report), and a transient one when only what its records say of an item changed. Live, an item the records say something of has `check` (`state` `waiting`, `paused` or `outdated`; `why`); stored and replayed events don't have it. | yes (transient when only `check` changed) | app (todo panel, agent progress), swbctl |
| `start_hook` | The project's start hook ran when the container started. | `ok` (boolean), `code` (exit code), `output` (the hook's output, cut to 4000 characters). | yes | chat (only when it failed), swbctl |
| `runner` | The agent process changed state. | `state`: `agent_exited` (it crashed), `resumed` (an earlier session was restored), `fresh_session` (it couldn't be, so the agent continues from a summary), `ready` (the container started and the agent is up: `repos`, `repos_ok` (how many of them are checked out: all, or the chat doesn't start), and in milliseconds `workspace_ms` (the checkout), `hook_ms` (the start script, when there is one), `agent_ms`, `runner_ms` (the container's part, from Node's start); the server adds `server_ms` (its own part until the container ran) and `prepare_ms` (refreshing the repositories, within it) to the first `ready` after a start of its own, and drops the `ready` of a warm start, ahead of any message), or `cleared` (it started a fresh session for `/clear`: the server records `context_cleared` instead, and this one is not passed on). | yes (`cleared`: no) | chat (`fresh_session`, `ready`) |
| `session` | The agent's session started. | `id`: OpenCode's session id. | not passed on: saved on the chat, never sent to clients | none |

The runner also sends `error` events (see [Problems and notices](#problems-and-notices)): when the agent fails, a branch couldn't be published after a turn, the workspace couldn't be set up, or the runner itself crashed. When a turn lost OpenCode or its server, the `message` says how OpenCode exited ("opencode exited (1)"; the runner waits about a second for it, else "opencode is still running") and its last line (why), if it wrote one, and, on lines of their own, the container's state then: processes and threads against the limit, processes killed for memory, memory and swap, how long work waited for the disk, memory and CPU, and the biggest processes.

<!-- source: runner/lost.ts, runner/main.ts (Acp), runner/main.ts:164-229, runner/main.ts:233-266, runner/main.ts:275-312, runner/main.ts:329-383, internal/core/ctl.go:156-208, internal/core/ctl.go:343-368, Sh1d0w/switchboard:src/chatmodel.cpp:270-405, Sh1d0w/switchboard:src/backend.cpp:48-65, Sh1d0w/switchboard:src/chatmodel.cpp:578-588, Sh1d0w/switchboard:src/backend.cpp:1549-1600, internal/cli -->

### Chats

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `thread` | A chat was created or changed: title, model, archive, Done state, disk state, machine, reasoning effort (also when a model switch cleared it). | The whole chat record: `id`, `project_id`, `parent_id`, `kind` (`orchestrator`, `sub`, `chat`), `role`, `title`, `model_id`, `status`, `branch`, `session_id`, `created`, `updated`, `archived`, `machine_id`, `done_by`, `disk`, `pending`, `effort` (`""`: none set on the chat). | yes | app (sidebar), swbctl (`send --wait` follows a chat's new agents with it) |
| `status` | A chat's status changed (or its wait for its model began or ended). | `status`: `starting`, `idle`, `running`, `stopped`, `done` or `error`; `model_wait` `{since, error}` on `error` while the chat waits for its model. | yes | chat, app (sidebar, activity), swbctl |
| `container` | A chat's container started, exited, or was paused because it was idle. | `state` (`started`, `exited`, `paused`), and `image` (started here), `machine` (started on a machine) or `reason` (`idle`). | yes | none |
| `start_phase` | A chat's start moved to its next step, or a step's details changed (a download's layers). Sent while the chat is `starting`; an empty `phase` ends it. | `phase`: `machine` (waiting for its machine to come online), `image` (checked, or built: `built`), `sending` (into the registry, for its machine), `repos`, `pulling` (its machine downloads the image: `done` and `total` layers) or `building` (a machine with another kind of CPU builds it), `workspace`, `agent`, or empty; `since`, `began`, `now` (the server's clock when sent; Unix ms), `remote`, `machine` (name), `image_built`, `took` (ms of each finished step, by step). | no | app (the header's pill and the start's card; also `start` in `GET /threads/{id}`) |
| `chat_stats` | After each step of the agent's model. | `model`, `context` (tokens in the conversation), `limit` (the model's context size), `known` (false if `limit` is a default), `output` (tokens the step wrote), `tps` (decode speed), `ttft_ms` (time to first token), `compactions`, `breakdown` (object, omitted when unavailable: `system`, `instructions`, `agent_tools`, `mcp_tools`, `conversation`, `tool_results` — ≈ per-category tokens — plus `cached`, `new`, the vendor's exact cache split of the input), `compact_at` (the context at which the conversation restarts) and `compact_kind` (`summary`: the agent summarises it there; `refresh`: the coordinator starts a fresh session there), both omitted when unknown. | no | app (context gauge and its hover panel for the open chat) |
| `context_refreshed` | The project's coordinator started a fresh session at the start of a turn, because its context had grown past the refresh threshold; that turn's prompt begins with a brief of the project's state and the recent conversation (see [the coordinator](../concepts/projects-and-agents.md#the-coordinator)). A `chat_stats` with `context: 0` follows. | `from` (tokens before), `limit`. | yes | chat (a line: "Context refreshed at Nk tokens: the coordinator continues from the project's current state and your recent messages") |
| `context_compacted` | The agent summarised its conversation to free context: on its own as the context filled, or because you asked (`/compact`, `POST /threads/{id}/compact`). | `from` (tokens before), `limit`, `summary`. | yes | chat |
| `context_cleared` | The agent's context was cleared (`/clear`, `POST /threads/{id}/clear`): its next turn starts a fresh session. Sent when it happened (after the turn, for a chat that was at work), right after a `todo_update` with no items when the chat had a todo list (the list goes with the context). A `chat_stats` with `context: 0` follows when the server had stats for the chat. Handoff briefs start after the last one. | none (`{}`). | yes | chat (a line: "Context cleared: the agent starts afresh from here"; the apps show nothing before the newest one) |
| `rate_limited` | The model's provider is limiting requests. | `provider`, `retry_after` (seconds, from the provider's `Retry-After` header; 0 when it sent none). | yes | chat |
| `handoff` | The chat switched models: you changed it (the model picker, or a message that @mentions a model in any chat but the coordinator), or it moved to the project's fallback model after repeated rate limits. When the new model doesn't take the chat's effort, a `thread` event with `effort: ""` follows. | `from`, `to` (model ids), `reason` (empty, or `rate_limited`). | yes | chat, app, swbctl |
| `effort` | You changed the chat's reasoning effort (`PATCH /threads/{id}` `effort`). A `thread` event with the new `effort` follows. One line: "Effort set to high" (`to` empty: "Effort set to the default"). | `from`, `to` (levels; `""`: none, the project's or the model's default), `model_id` (the chat's model then). | yes | chat, app |
| `chat_done` | A chat was marked done and its container and files were freed. Sent on the chat and on its parent. | `chat`, `by` (`user` or the id of the agent's chat). | yes | chat |
| `thread_deleted` | A chat was deleted. | `id`. | yes (older servers: no) | app |
| `interrupt_deferred` | Your Send now (from an app that asks for it with `defer`) came while the agent ran a shell command: the command goes on, and your messages reach the agent as soon as it ends (a Send now without `defer` ends it at once). | `events` (your `user_message` events waiting), `command` (`id`, `title`, `since`). | yes | chat |
| `interjected` | Messages reached a busy chat in the middle of its turn, with a tool result. | `mail_ids`, and `kinds`: each message's kind (`user` for yours, `agent`, `report`, `answer`, `relay`, `system`, `task`), in the same order. | no | chat (only yours: a "Reached the agent mid-task" mark under your message) |

<!-- source: internal/core/runtime.go:209-215, internal/core/runtime.go:655-665, internal/core/runtime.go:892-919, internal/core/machines.go:498-507, internal/core/stats.go:13-23, internal/core/stats.go:78-113, internal/core/usage.go:60-74, internal/core/runtime.go:1041-1070, internal/core/done.go:322-335, internal/core/cleanup.go:293-296, internal/core/ctl.go:170-177, internal/core/ctl.go:228-239, internal/store/store.go:602-620, Sh1d0w/switchboard:src/backend.cpp:1418-1486, Sh1d0w/switchboard:src/chatmodel.cpp:438-555 -->

### Messages and agents

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `user_message` | You sent a message to a chat. | `text` (as you typed it), `grant` (`push`, `pr`: the permission your message gives for this turn), `attachments` (array of `sha`, `name`, `mime`, `size`, and for a PDF, Word or PowerPoint file its `preview` as it was when the message went: see `attachment_preview`) when you attached files, and `skill` (its name) when the message started with `/name` and ran a skill, and `mentions` when it @mentioned models: an array of `{model_id, text, label, provider_id, provider}` (`text` is the token as it is in `text`; `label` and `provider` are the model's label and its account's name when it was sent, so the token renders after the model or account is gone). A code review adds `review`: `{id, comments: [{id, repo, path, side, line_start, line_end, body, snippet}]}` (`text` is its overall message); a reply in a review thread adds `reply_to`: `{comment, repo, path, side, line_start, line_end}`. | yes | chat, app (waiting count, review reload), swbctl |
| `review_reply` | The agent answered a review comment (`switchboard_review_reply`). | `comment`, `reply` (ids), `repo`, `path`, `side`, `line_start`, `line_end`, `text`, `resolved`, `about` (the comment's first lines). | yes | chat, app (review reload), swbctl |
| `review_changed` | A chat's review comments changed: a draft added, edited or deleted, drafts discarded, a comment resolved or reopened, or comments re-anchored when the branch moved. | Any of `comment`, `state`, `deleted`, `discarded`, `reanchored`. | no | app (review reload) |
| `agent_message` | One agent messaged another or an agent reported back (sent on both chats), or an agent got its task (sent on the agent's chat only). | `from`, `to` (chat ids), `text`, `kind` (`agent` or `report`; missing on an agent's task); a report on changed files also has `run_line`, Switchboard's line on what the agent ran after its last file change (never part of `text`), and `run_brief`, the same in short, verdict first ("ran 3 checks after the last change: 1 exit 1 (`go test ./...`), 2 exit 0"), for the coordinator's state note. `starts_turn: false` (newer servers; absent otherwise): the message starts no turn of `to`, but waits for its next one (an agent's mid-turn message to its coordinator, held unless `urgent`, or one to a coordinator the user stopped), so the apps don't count it as waiting ("Queued"). `outcome`: a report's own one-line outcome, when the agent gave one. `verdict`: a tester's or reviewer's, `pass` or `fail`, when it gave one. `files`: the names of the user's files Switchboard passed on with it (the task or message named them), when any went. | yes | chat, app (waiting count), swbctl |
| `relayed` | No longer emitted: older servers sent it when your words in an agent's chat were also passed to the project's main chat. Apps show nothing for it. | `to`: the main chat's id. | yes | nothing |
| `subagent_started` | A chat started an agent (on the parent's chat). | `child`, `role` (`agent` when none was given; `helper` in older chats), `title`, `model`, `task`, `grant` (`push`, `pr`: the permission passed on to the agent with its task), `price` (the model's price, "$4/$20 per M tokens", or empty when unknown), `effort` (the agent's reasoning effort, `""` for its model's default). | yes | chat (agent card), app, swbctl |
| `subagent_finished` | An agent reported back (on the parent's chat). | `child`, `role`, `title`. | yes | chat, app (unread mark), swbctl |
| `consult` | A consult agent this chat asked — with `@model`, or for itself with `request_consult` ([Consult agents](../concepts/consult-agents.md)) — changed state (on the asking chat; one card per consult, updated in place). | `child` (the consult's chat id), `model`, `label`, `title`, `stage` (`planner`, `tester` or `reviewer` for a [stage agent](../concepts/stage-agents.md), else left out), `verdict` (`pass` or `fail`, once its tester or reviewer reported), `state`: `handover` (asked; waiting for this chat's `switchboard_hand_over` — never sent for one asked itself, which starts at once), `working` (its runner started; `handover`: `agent` — the asker handed over, its summary or, for one it asked itself, its instructions — or `record` with `why` when it started on Switchboard's record of the chat), `reported` (its report came; `edited`, `ran`: the files it edited and the files its commands changed), `ended` (`outcome`: `finished`, `failed` or `cancelled`; `why`; `edited`, `ran`; `left`: -1 while its end isn't confirmed; a later `ended` with `left` alone confirms it). | yes | chat (consult card), app, swbctl |
| `consult_ack` | The asking chat acted on its consult's report (`switchboard_ack_consult`). | `child`, `outcome` (`adopted`, `partly`, `declined`), `note`. | yes | chat (the card) |
| `consult_changes` | A consult ended without its report (or before it): what it changed, so the asking chat's verify check takes them as its own changes. On the asking chat. | `consult`, `edited`, `ran`. | yes | nothing (the `ended` card has them) |
| `consult_freed` | A consult ended and its runner, processes, config and files were removed (on the consult's own chat, which is read-only from then on). | `outcome`, `why`, `left` (processes the sweep had to kill after its runner; -1 when that couldn't be confirmed: Switchboard keeps trying, and sends `consult_freed` again with `confirmed: true` and the count when it can). | yes | chat |
| `pending_spawn` | The coordinator's spawn refused at the agent limit is tracked (`added`), or no longer pending: it started an agent for it (`started`), or it or the user dropped it (`dropped`). On the coordinator's chat. | `action`, `id` (`ps_…`), `role`; `added`: `model`, `task`; `started`: `child`; `dropped`: `reason` (may be empty when the user dropped it), `by` (`user`, or the coordinator's chat id). | yes | app (the sidebar's pending rows: it reads `GET /api/v1/pending-spawns` again), swbctl (`log`, `watch`) |
| `timer` | A chat's timer (its agent asked to be woken later: [Timers](../concepts/timers.md)) was set, fired, cancelled, moved (it came due while its last fire still waited for the chat: not fired again, its next time moved on), or ended (fired its last, or its chat finished or was archived). On the chat. | `action` (`set`, `fired`, `cancelled`, `moved`, `ended`), `timer`: `{id, project_id, thread_id, note, due, every_s, fires, max_fires, expires, created}` (times Unix ms; `every_s` 0 for once); `cancelled` also `by` (`agent`, `user`, `stop`). | yes | chat, app (timers chip) |
| `schedule_ran` | (Older transcripts.) A schedule started its run as an agent of the main chat. | `schedule` (its name), `child`. | yes | chat |
| `automation_ran` | An automation started a run as an agent of the main chat (on the main chat). | `automation` (id), `name`, `child`, `run` (run id). | yes | chat |
| `automation` | An automation was created, changed, switched on or off, deleted, restored, or one of its runs changed. On an agent's chat when an agent paused or deleted it; otherwise with no chat. | `action` (`created`, `updated`, `enabled`, `paused`, `deleted`, `restored`, `run`), `automation` (the automation; for `deleted`, its definition as it was), `by` (`user` or the agent's chat), `reason` (an agent's), `run` (for `run`), `notify` (`true` when the user should be told). | yes | app (Automations, toast, sidebar badge), chat (pause/delete rows) |
| `automation_notice` | An automation's run couldn't start; an inbox item was made (once per failure streak). | `id` (inbox item), `automation`, `name`, `error`. | yes | app (inbox) |

<!-- source: internal/core/runtime.go:925-1000, internal/core/tools.go:211-223, internal/core/tools.go:521-559, internal/core/automations.go, internal/core/cron.go, Sh1d0w/switchboard:src/chatmodel.cpp:406-452, Sh1d0w/switchboard:src/backend.cpp:1487-1493, internal/cli -->

### Questions and approvals

These also update the inbox.

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `question` | An agent asked you something (`ask_user`). On a network access request (NOTIF-006) `ask` also carries `network: {host}` — the exact host the project's allowlist refused, from the server's own record; the options are the server's fixed three. | `id` (inbox item), `text`, `ask`: `kind` (`choice`, `multi`, `confirm`, `text`), `options` (each `label`, `description`, `recommended`), `allow_other`, `network?` (`{host}`). | yes | chat, app (inbox, unread mark), swbctl |
| `answer` | You answered a question. | `id`, `question`, `text` (your answer; several picks joined with `; `). | yes | chat, app |
| `question_closed` | A question was closed without an answer: its card says who closed it and why. | `id`, `by` (`agent` (the agent that asked withdrew it), `coordinator`, `stopped` (its chat was stopped), `done` (its chat was marked done), `ended` (its consult agent ended)), `reason` (the agent's words, one line, when it gave any). | yes | chat, swbctl |
| `approval` | Something waits for your approval: a push or pull request, an agent's skill change (`skill_save`, `skill_import`, `skill_delete`), an agent's bootstrap script (`bootstrap_save`: `op` (`create`, `edit`, `clear`), `project_id`, `project_name`, `script`, `diff` (a unified diff with 3 lines of context), `reason`, `notes`, `build_secrets` (their names)), an agent's automation (`automation_save`: `op`, `automation_id`, `rev`, `project_id`, `project_name`, `proposal`, `before`, `changed`, `describe`, `next`, `tz`, `reason`), a connected tool call (`mcp_call`), or (in a project in ask mode) a command or edit. | `id` (inbox item), `action`. For `push_branch` and `open_pull_request`: `repo`, `branch`, `title`, `chat_branch`, `commit` (the staged commit). For `skill_save`: `name`, `description`, `arguments`, `body`, `exists` (it changes a project skill), `overrides` (it would replace a system skill), `files` (`{path, size, exec, text, removed}`), `scripts`, `reason`, `findings` (the automatic checks on it). For `skill_import`: the import as proposed (`name`, `description`, `arguments`, `body`, `raw`, `import_id`, `origin`, `url`, `files`, `size`, `scripts`, `exists`, `overrides`, `skipped`, `findings` (`{file, line, kind, text, why}`), `review` (the agent's), `changed` and `removed` (paths it changed or left out)) and `reason`. For `skill_delete`: `name`, `description`, `files` (a count), `restores` (a built-in comes back), `reason`. For `tool`: `title`, `kind` (`execute`, `edit`, ...), `detail` (the command, file or address). For `mcp_call`: `server_id`, `server_name`, `server` (the slug agents use), `tool`, `title`, `args` (the exact arguments, an object), `destructive` (boolean), `automation` (`{id, name, allow_mcp_ask}` when the chat is an automation run's, else `null`). | yes | chat, app (inbox), swbctl |
| `approval_resolved` | You approved or declined an approval. A command or edit approval (`action` `tool`) also resolves as declined when nobody answers within 30 minutes or the chat stops; a connected tool call (`mcp_call`) resolves as declined when the chat stops. | `id`, `approved` (boolean), `action`; for `bootstrap_save` also `outcome` and `message`: it is emitted twice for an approval, first `building` (the image is being built from the proposed script), then `saved`, `build_failed` (`message` is the error), `stale`, `failed` or `interrupted` (the server stopped mid-build; nothing saved); with no machine online to build it, only `saved_unbuilt` (saved, built when a machine comes back); a decline is `declined` and a newer proposal from the same chat `replaced`; for `automation_save` also `automation_id`, `outcome` (`saved`, `stale`, `failed`, `declined`, `replaced`) and `message`; for `mcp_call` also `server_name`, `tool` and `outcome` (`done`, `failed`, `stale`, `declined`): an approved call that runs is emitted twice, first without `outcome` as it starts, then with `done` or `failed` as it ends. | yes | chat, app, swbctl |
| `mcp_auth` | A connected tool server needs you to sign in again (its sign-in couldn't be renewed, or its key was refused); an inbox item of kind `mcp_auth` was made. One per project whose agents get the server (its own, switched on there, or on everywhere and not switched off), not repeated while one is open, and closed when the server is signed in again. Project-level, no chat. | `id` (inbox item), `server_id`, `server_name`, `reason`. | yes | app (inbox) |
| `auth_confirmation` | A confirmation card changed: raised (`pending`), `approved`, `denied` (a revoked or demoted device's waiting cards too), `cancelled` or `used`. Sent only to Owner devices' streams (a device promoted to Owner gets them on its open stream). | `id`, `status`. | no | app (approval modal) |
| `inbox_resolved` | The server closed an inbox item by itself (sign-in items when their server signs in again; a question that was closed: `question_closed` says why). | `id`. | no | app (inbox) |
| `permission` | The agent asked for permission in a project in auto mode, and Switchboard allowed it (kept as a record). | `request` (what the agent asked), `decision` (`allow`), `mode` (`auto`). | yes | none |

<!-- source: internal/core/tools.go:332-343, internal/core/tools.go:348-393, internal/core/tools.go:561-639, internal/core/permissions.go:15-90, internal/core/skills.go:660-712, internal/core/ask.go:16-26, internal/core/mcp.go (askMcp, resolveMcpApproval, declineMcpApprovals, mcpConnected), internal/core/mcpoauth.go (mcpNeedsAuth), Sh1d0w/switchboard:src/chatmodel.cpp:500-566, Sh1d0w/switchboard:src/backend.cpp:1531-1532 -->

### Connected tools

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `mcp_call` | An agent's call to a [connected tool](../concepts/connected-tools.md) ran, was refused, declined or approved (on the calling chat). It holds neither the arguments nor the result: the arguments are in the chat's `tool_progress` event. | `server` (slug), `server_id`, `server_name`, `tool`, `policy` (`allow`, `ask`, `automation`, `off`), `outcome` (`ok`, `tool_error`, `refused`, `declined`, `failed`, `unknown`, `stale`), `ms`, and `approval_id` when it was approved or declined. | yes | chat (debug view; the tidy view only for `policy` `automation`) |
| `mcp_servers` | A connected tool server was added, changed or removed (a project's own too, also when its project is deleted), its `global_on` switch changed, or its status or the projects using it changed. | `null`. | no | app (reloads `GET /mcp/servers`; an open project's Connected tools reloads too) |
| `project_mcp` | A project's switch or tool policies for a server changed, or one of its own servers was added, changed or removed (project-level, no chat). | `server_id`. | no | app (reloads `GET /projects/{id}/mcp`) |

<!-- source: internal/core/mcp.go (emitMcpServers, emitMcpChanged, SetProjectMcpChoice, DetachProjectMcp, mcpAudit); internal/core/cleanup.go (DeleteProject) -->

### Work the agents produce

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `artifact` | An artifact was created or updated, by an agent or by you in the app. | `id`, `title`, `kind`, `version`, `action` (`created`, `updated`), `by` (chat id, or `user`). | yes | chat (one card per artifact), app (artifact list and open panel), swbctl |
| `artifacts_deleted` | Artifacts were deleted. | `ids`, `titles`, `count`, `reason`, `by` (chat id, or `user`). | yes when an agent deleted them (shown in its chat); no when you deleted them in the app | chat, app, swbctl |
| `media` | An agent showed you a file (`attach`). An agent's file is emitted twice: in its own chat, and in the top-level chat it belongs to with `from`, `role` and `title` (the agent). | `sha`, `mime`, `name`, `size`, `caption`; in the main chat also `from` (the agent's chat id), `role`, `title`. A PDF, Word or PowerPoint file also has `preview` (see `attachment_preview`) and `path`, the absolute path under `/work` the agent attached it from (left out when it isn't one line of at most 1024 bytes under `/work/`). | yes | chat (an agent's: "Screenshots from …" in the main chat), swbctl |
| `attachment_preview` | A document's preview was made or failed. Sent to every chat whose transcript shows the file (a message of yours with it, an agent's `media`), after the message or media row; it may come twice. | `sha` (the document), `preview`: `{state, sha, pages, unit, size, error}`. `state` is `pending`, `ready` or `failed`; `sha` (ready) is the PDF to draw the pages from, a blob of its own (a PDF's is itself); `pages` (ready; left out for a PDF you sent: count them from the file); `unit` is `page`, or `slide` for `.pptx`, `.ppt`, `.odp`; `size` the PDF's bytes; `error` (failed) one line for you, such as "it took LibreOffice longer than 2 minutes". | yes | chat (the document's card), app |
| `memory_write` | A memory file was saved or deleted. | `path`, `reason` (`deleted` for a delete), `by` (`user`, `switchboard` for the work log and the layout's move, or `agent ` followed by the chat id). | yes | chat, app (memory view), swbctl |
| `memory_tidied` | A memory tidy finished (on the project's main chat). Counts are worked out from the memory's history between `before` and `after`. | `child` (the tidy's chat), `added`, `removed` (entry lines in `MEMORY.md`), `notes_added`, `notes_removed`, `notes_changed`, `rules_changed`, `questions`, `changes`, `commits` (the tidy's, newest first), `before`, `after`, `diff` (git diff, cut at 12 KB), `summary` (its report). | yes | chat (one line with Revert), app (memory view), swbctl |
| `memory_reverted` | Memory commits were undone (a tidy's Revert). | `commits`, `commit` (the new one). | yes | chat (marks the tidy's line), swbctl |
| `skill_saved` | A project skill was added or changed: by you in the app or API (no chat), or by an agent's `skill_save` after you approved it (on that agent's chat). | `name`, `description`, `by` (`user`, or `agent ` followed by the chat id), `action` (`created`, `updated`), `overrides` (true if it replaces a system skill). | yes | chat, app (skills list), swbctl |
| `skill_deleted` | A project skill was deleted: by you (project-level, no chat), or by an agent's `skill_delete` after you approved it (on that agent's chat). | `name`, `by` (`user`, or `agent ` followed by the chat id). | yes | chat, app (skills list) |
| `pushed` | A branch was pushed to the real remote. | `repo`, `branch`, `commit`, `url` (the branch on the web, if known). | yes | chat, swbctl |
| `pull_request` | A pull request or merge request was opened, or an open one got new commits (in the chat that opened it, and its coordinator's). | `repo`, `number`, `title`, `url`, `kind` (`pull_request` or `merge_request`), `base`, `branch`, `exists` (true if it was already open), `draft`; in the coordinator's chat also `from` (the agent). | yes | chat, swbctl |
| `pr_status` | Switchboard's watcher saw an open request change (in the agent's chat and its coordinator's). | The request: `thread_id`, `repo`, `number`, `url`, `title`, `kind`, `branch`, `base`, `state` (`open`, `merged`, `closed`), `draft`, `checks` (`passing`, `failing`, `pending`, `none`, `unknown`), `conflict`, `reviews`, `changes_requested`, `head_sha`, `checked`. | yes | chat, app (pull requests panel) |
| `pulls` | A project's list of requests changed: read `GET /projects/{id}/pulls`. | `project`. | no | app |
| `work` | A project's [Work cards](rest-api.md#work-cards) changed, or some were marked seen (one event for a burst of changes): read `GET /projects/{id}/work`. Also when one of its automations or feed items changed, a message was sent, or a turn started or ended (rows of `GET /work`, and their order). | `project`. | no | app |
| `feed` | An item of the project's feed was posted or replaced (by a chat's `feed_post`), or you changed one (read, pinned, dismissed) or marked all read. | `item` (the item as `GET /feed` gives it), or `read_all: true` with `project` (`""` for every project). | no | app (the Dashboard's feed patches the item by id, or reloads a page on `read_all`) |

<!-- source: internal/core/tools.go:269-320, internal/api/api.go:553-565, internal/core/artifacts.go:31-53, internal/api/artifacts.go:36-51, internal/core/env.go:560-614, internal/core/skills.go:445-525, internal/core/skills.go:527-555, internal/api/skills.go:39-79, internal/core/upstream.go:138-143, internal/core/upstream.go:310-313, internal/core/upstream.go:365-374, internal/core/upstream.go:427-430, Sh1d0w/switchboard:src/chatmodel.cpp:453-500, Sh1d0w/switchboard:src/chatmodel.cpp:567-577, Sh1d0w/switchboard:src/backend.cpp:1533-1544, internal/cli -->

### Projects, builds and machines

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `project` | A project was created or its settings changed. | The whole project record: `id`, `name`, `repos`, `bootstrap`, `start_hook`, `env`, `default_model`, `network`, `permission`, `machine_labels`, `fallback_model`, `stages`, `advisor`, `default_effort`, `default_agent_model`, `default_agent_effort`, `allow`, `image`, `image_hash`, `build_status`, `build_log`, `build_machine`, `build_machine_name`, `build_seconds`, `build_reason`, `created`. | yes | app |
| `project_deleted` | A project was deleted. | `id`. | yes (older servers: no) | app |
| `archive_deleted` | A bulk delete of archived chats (`POST /api/v1/projects/{id}/archive/delete`) finished. Each deleted chat also sends `thread_deleted`. | `deleted` (how many chats went, agents included), `skipped` (array of `id`, `reason`, `code`: chats that hold work, changed meanwhile, or failed). | no | app (a notice when some weren't deleted) |
| `archived_holds` | The background check of what archived chats hold found something (at most one a second), or ended (`checking` 0). For every project at once. | `items` (array of `id` and `holds`, as [`GET /archived`](rest-api.md) has it), `checking` (how many are left). | no | app (the archived chats page) |
| `build` | The project's image build started, failed or finished, or couldn't start. | `status`: `building`; `failed` with `error`; `ready` with `hash`, `image`, `seconds` (how long it took), `built` (false: it was there already); or `none` with `reason` `no_machine` (no machine online to build it). `building`, `failed` and `ready` carry `machine` and `machine_name` (where it runs: `local` for the server itself). | yes | app, swbctl |
| `build_log` | One line of build output, from this computer or from a machine. | `text`. | no | app (build log), swbctl |
| `machines` | A machine was added, changed or removed, came online, its load changed (a chat's container started or stopped on it), or its pressure level did. | `null`. | no | app (reloads the machine list) |
| `resource` | A chat resource (its Docker VM or Android device) appeared or changed: its state, progress, memory, disk; every 10 seconds while one runs. | The resource object ([client contract](client-contract.md), "Chat resources"). | no | app (the chat's, project's and machine's resource lists) |
| `resource_gone` | A chat resource's disk went (freed; the chat done, deleted or moved; its machine removed). | `id`, `kind`, `thread_id`, `machine_id`. | no | app |
| `resource_shared` | A machine-wide item (the VM image) appeared, changed (a preparation's progress) or was removed. | The shared item; `state` `removed` when it went. | no | app (set-up and readiness lists) |
| `resource_note` | A line for the chat's transcript about its Docker or Android device: it stopped not by the agent's doing (idle, the user, the project's switch turned off, a crash), or couldn't start. | `kind`, `text`. | yes | chat (a system line) |
| `connection` | A GitHub connection was set up or its installation changed. | `kind` (`github`), and `id` once a connection was made. | no | app (reloads connections) |

<!-- source: internal/api/api.go:878-886, internal/api/api.go:913-924, internal/core/cleanup.go:371, internal/api/api.go:480-511, internal/core/retention.go:33-36, internal/core/retention.go:119-139, Sh1d0w/switchboard:src/backend.cpp:1422-1429, internal/core/env.go:160-195, internal/core/machineapi.go:214-222, internal/core/machineapi.go:100, internal/core/machineapi.go:239-241, internal/core/machineapi.go:264, internal/core/runtime.go:145, internal/core/runtime.go:177, internal/core/runtime.go:194, internal/api/machines.go:82, internal/api/machines.go:105, internal/api/api.go:687-705, internal/store/store.go:434-455, Sh1d0w/switchboard:src/backend.cpp:1418-1548 -->

### Problems and notices

| Type | When | Payload | Stored | Clients |
|---|---|---|---|---|
| `error` | Something went wrong in a chat: the agent failed, its container couldn't start, a branch couldn't be published, an approved push failed, an approved skill couldn't be saved, or Done found unsaved work. Also: an archived chat wasn't deleted by retention, because it holds unsaved work or its work isn't in the project base or upstream yet, or the server's copy of its branch can't be read; and, on the main chat, a branch in the project's mirror was changed outside Switchboard (put back, naming the chat that ran last). Some are also sent on the parent chat, prefixed with the agent's name. | `message`; `repositories` when a chat didn't start because repositories couldn't be checked out: `[{name, source, message, code, signal, timed_out, stderr}]` (`code` null when git was killed); and `kind` (`retention-unsaved`, `retention-unaccepted` or `retention-unclear`) for the retention notices; `model_unreachable` (with `provider`) when a turn failed because the chat's model couldn't be reached: the chat waits for it and carries on by itself when it answers (once per outage: a chat that fails again right after it was woken waits again without another; the runner's own error for it isn't stored); `plan_limit` (with `usage_url`), `plan_reconnect`, `plan_consent` or `plan_refused` (with `code`, OpenAI's own, where there is one) when the ChatGPT plan stopped the chat: once per turn, in place of the runner's own error, and nothing is tried again until the next message. | yes | chat, swbctl |
| `resource_notice` | Docker for agents can't run, or couldn't be prepared three times, on a machine, for a cause only you can fix — or a rotation of a machine's token was refused (`kind` `machine`, `cause` `token`: someone else may hold it; the Owner's rotate settles it); an inbox item of kind `resource` was made (once per machine and cause; `inbox_resolved` when the cause goes). | `id` (inbox item), `machine_id`, `kind`, `cause` (`capability`, `prepare`, `token`), `title`, `text`. | yes | app (inbox) |
| `egress_blocked` | The network policy refused a host the agent (or its Android device, or its browser) tried to reach. | `host`, `reason`, `via` (`device` for the Android device's, `browser` for the browser's, coalesced to one per host in 10 minutes, at most 10 hosts a minute). | yes | chat, swbctl |
| `advice` | A chat consulted the advisor. | `situation` (`plan`, `stuck`, `asked`), `question`, `advice` (markdown), `model`, `ms`. | yes | chat (advisor card), swbctl |
| `models` | A provider or its models changed: added, removed, listed again, tested, or a model's prices, context size or name set. Not sent per project. | `provider_id`. | no | app (lists providers and models again) |
| `provider` | A provider (model account) was changed with `PATCH /providers/{id}`: renamed, its service tier or key changed. Not sent per project. | The provider record: `id`, `name`, `kind`, `base_url`, `has_key`, `created`, `service_tier`. | no | app (model lists, mention picker and settings show the new name) |
| `warning` | A notice on a chat: a repository couldn't be updated from its remote when the chat started or began a turn, so it may work from older commits (once per chat until the remote answers again; the main chat has no checkout, so it's an agent's or another chat's); or a repository left the project — said once per removal to the project's coordinator, with what the cleanup did, and again as a follow-up when a shared copy a running chat held could finally move (the removal is not repeated); or OpenRouter refused a request for lack of credits (at most once a minute); or OpenRouter refused (HTTP 403) a request sent with the provider's service tier (at most once a minute): when OpenRouter's error mentions the tier, the notice says the workspace doesn't allow it; otherwise it quotes OpenRouter's error and names the tier only as a possible cause. | `message`. | yes | chat, swbctl |

<!-- source: internal/core/runtime.go:311-318, internal/core/done.go:146-165, internal/core/done.go:300-310, internal/core/tools.go:626-635, internal/core/skills.go:697-706, internal/core/retention.go:205-247, internal/core/retention.go:333-348, internal/core/base.go:194-213, internal/core/net.go:237-243, internal/core/upstream.go:76-83, internal/core/repocleanup.go (sweepRemovedRepos: the notice and when it is said), runner/main.ts:372-378, runner/main.ts:397-410, runner/main.ts:427-441, Sh1d0w/switchboard:src/chatmodel.cpp:517-522, internal/cli -->
