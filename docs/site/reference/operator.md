---
title: Operator (API and client contract)
---

# Operator: API and client contract

Operator is one assistant built into the server. It runs inside `swbctl serve`, not in a container.
This page is the contract between the server and the apps: routes, the stream, objects, events,
deep links and the rendering rules. The user guide is [Operator](../concepts/operator.md); the
access decisions are rows `operator-*` in [Access decisions](../concepts/access-decisions.md).

<!-- source: internal/core/operator*.go, internal/core/prompts/operator.md, internal/store/operator.go, internal/api/operator.go -->

## Gate

Operator is an additive feature, gated by its key, not by an API level (as `feed` and `log`
are): a client shows the **Operator** entry only when `/whoami` has `"operator": true`. With `"operator": false` (or the field missing, an older server)
the entry is hidden, and no `/operator` route is called. `/whoami` also has `"log": true` when
`GET /log` is served.

Operator data never appears in `GET /threads`, `GET /inbox`, `GET /stream` or any project's
events: it has its own routes and its own stream, below. An older app sees nothing of it, except
the feed items Operator posts, which are ordinary feed items with `"from": "operator"`.

## Objects

### Settings

```json
{
  "enabled": true,
  "model_id": "pv_a8d80dffd4/unsloth/Qwen4-35B-A3B-GGUF",
  "model_ok": true,
  "model_local": true,
  "daily_cap": 2000000,
  "used_today": 183402,
  "proposable": ["set_model_label", "..."]
}
```

- `model_id`: the model Operator runs on; `""` when none is chosen (Operator is then off, whatever `enabled` says).
- `model_ok`: the model exists, is enabled and passed the tool-call test. When false, the page says so and offers Settings.
- `model_local`: the model's provider is an openai-compatible endpoint on a loopback, private, tailnet or mesh address. When false, Settings shows the notice "Operator sends what it reads (masked) to *provider · host*".
- `daily_cap`: total tokens a day, input, cache reads and writes, and output (server's local midnight). `0` means no cap.
- `used_today`: tokens used since midnight.
- `proposable`: the change kinds Operator may propose (read-only; for the Settings list).

### Conversation

```json
{
  "id": "op_3f2a9c1b7e",
  "scope": "pj_7a2a88628a",
  "scope_name": "Harbor Lights",
  "title": "Why is the booking agent stuck?",
  "created": 1797310590000,
  "updated": 1797310620000,
  "chat": "t5f6a7b8c9d",
  "running": false,
  "waiting": 1
}
```

- `scope`: a project id, or `""` for **Server** (settings, machines, models, health; no transcripts).
- `title`: the first user message, clipped to 60 characters (no model call).
- `chat`: the chat the conversation was opened about ("Ask Operator about this chat"), or omitted.
- `running`: a turn is under way.
- `waiting`: the number of its proposals in state `waiting`.

### Proposal

```json
{
  "id": "opp_9c1b7e3f2a",
  "conversation_id": "op_3f2a9c1b7e",
  "kind": "set_project_machines",
  "title": "Change Harbor Lights · machines",
  "target": {"type": "project", "id": "pj_7a2a88628a", "name": "Harbor Lights"},
  "changes": [{"field": "machines", "label": "Machines", "before": "pier", "after": "pier, atlas"}],
  "effects": ["1 waiting agent can start on atlas", "Nothing running is restarted"],
  "warning": "",
  "note": "pier has been offline since 04:12; atlas is at 12% CPU.",
  "state": "waiting",
  "error": "",
  "created": 1797310600000,
  "expires": 1797397000000,
  "resolved": 0
}
```

- `title`, `target`, `changes`, `effects` and `warning` are written by the server from its own templates and the stored change. `note` is the only model-written text: plain text, one line, at most 200 characters. Show it last, dimmed, prefixed "Operator:". One kind's change is the model's text too: a [`send_message`](#send_message) card's `after` is the message itself, shown whole.
- `target.name` is clipped to 60 characters; always show `target.id` beside it (small, monospace).
- `warning`: non-empty when the change sends data somewhere new (a model on another provider or host). Show it as a red line with the alert icon.
- `state`: `waiting` | `applied` | `denied` | `stale` (a value changed since it was proposed; nothing applied) | `expired` (24 h) | `cancelled` (what it changes was deleted; a proposal whose conversation is deleted goes with it, and only the audit keeps it, as cancelled) | `failed` (`error` says why).
- There is no approve-all and no "always". A conversation has at most 2 waiting proposals.
- A project conversation proposes changes to its project only (its settings, automations and chats). The kinds whose target every project shares (a model, a machine, the server) come from a server conversation.
- A value is stored and shown as it is applied: a fraction where the setting takes whole numbers, a credential (or what looks like one) and invisible characters are refused when proposed. The same check runs again when the user approves: a value that holds a secret registered since is not applied (`failed`, `error` names the field, never the value), and a card is read (`GET /operator/proposals`, the answer's reply) masked like its events, so such a secret shows as `•••`.
- A model shows as its display name (else its name at its provider) and its id, `Claude Opus 5.5 (pv_…/claude-opus-5-5)`, the same in `before` and `after`.
- A `set_project_machines` card's first effect names where chats can start after the change: the machines that carry **all** of the labels (`Chats can start only on a machine with all of these labels: atlas, pier (offline)`), or that none does. Labels are all-of: a project that should run on either of two machines needs one label both carry.
- An approval is applied whole once it is given: it doesn't stop when the app that sent it goes away, and a conversation deleted meanwhile is deleted after the change is made (the card's answer is `applied`, as the audit says, never a `404`).
- If the server stops while an approved change is being made, the next start settles that proposal alone: `applied` when the change is in place, `waiting` again when it isn't, `failed` for a chat's stop, restart or retry and for a message (look at the chat). No other waiting proposal is ever applied without its answer.

### Proposal kinds

`proposable` lists them. Each is checked and applied as its own route does (the API's Engine method), and its `changes` name the fields it sets:

| Kind | Target | Changes |
|---|---|---|
| `set_model_label` | model | Display name |
| `set_model_prices` | model | Input, output and cached input price |
| `set_model_context` | model | Context size |
| `set_project_models` | project | Default model, agent model and its effort, fallback model |
| `set_project_effort` | project | Default effort |
| `set_project_stage` | project | Planner, Advisor, Tester or Reviewer (one a proposal): its model and effort |
| `set_project_resources` | project | Docker for agents, Android devices, Browser for agents |
| `set_project_machines` | project | Machines (labels) |
| `tighten_project_permissions` | project | Permission mode, network, allowed domains (only ever stricter) |
| `set_machine_limits` | machine | Capacity, image cache |
| `disable_automation` | automation | On |
| `send_message` | chat | Message: the text, sent to the chat as the user's own message when approved ([below](#send_message)) |
| `stop_chat`, `restart_chat`, `retry_start` | chat | State (a chat in another state than when proposed, or archived or taken out of the archive since, is `stale`). A restart or a retry isn't proposed for an archived chat, and an archived chat makes its card `stale` when approved: either would take it out of the archive. |

There is no server-wide default effort (efforts are per chat and per project), so no kind sets one.
A stop, restart or retry shows in that chat as a `warning` row: "Stopped by Operator, approved by you." (or Restarted, Started again).

### `send_message`

A message for a chat (a project's orchestrator, an agent, a plain chat), which only the user's Approve sends. Operator never messages an agent itself, and no tool sends or answers one.

- **Target:** a chat of the conversation's project (a server conversation: any project's chat). Refused when proposed: an unknown chat, an Operator conversation's id, an archived chat (a message would take it out of the archive), a consult agent's ended chat.
- **Value:** the text, one message of at most 4000 characters, plain text with newlines and tabs. Refused, never rewritten: an empty text; one that starts with `/` (the server would run a skill with it, which the card doesn't say: a draft link is for that); one that holds a project's secret, a credential the server holds or what looks like one; any invisible or control character (a carriage return too). Checked again at Approve: a secret registered after the card was written makes it `failed`, and nothing is sent.
- **The card:** `title` is `Send a message · <chat title> (<project>)`. `changes` has one entry, `{"field": "text", "label": "Message", "before": "", "after": "<the text>"}`: `after` is the whole message as it will be sent, and may hold several lines. It is the model's text, like `note`: render it as plain text, never as markdown, and never shorten it (no single line, no ellipsis). Show no `before` for it. `effects` are the server's: `The agent reads it as your message and acts on it with <project>'s permissions`, then how it reaches the chat as it was when proposed: `It starts the chat's next turn`, `It waits for the agent's current step, then the agent reads it`, or `It waits until the chat's machine is back`. `warning` is empty.
- **Approved:** the text goes through the same path as `POST /threads/{id}/messages` with `{"text": …}` alone: no grant (`push` and `pr` false), no files, no `@model` mentions (an `@` in it is text), queued while the agent works and waking the chat as any message does. Its `user_message` event carries `"via": "operator"` ([client contract](client-contract.md), `user_message`).
- **Stale** (nothing sent): the chat was archived since. A chat deleted since, or whose project was, takes its cards with it (`cancelled`, as every kind). The chat's state is not compared (it moves on its own), and there is no value to compare.
- **Once:** a proposal is answered once (`409` after), so the message is sent at most once. If the server stops while an approved one is being sent, the next start marks it `failed` ("look at the chat to see whether it was") and never sends it again.

A deep link `switchboard:draft/<chat>?text=…` remains for a message the user wants to edit before sending.

### Usage

Operator's requests are recorded with `project_id` `""` and the conversation as the chat: `GET /usage` answers them as rows of their own with `"operator": true`, shown as **Operator** beside the projects.

### Feed post (in a conversation)

Operator's own feed items are ordinary feed items (`GET /feed`) with `"from": "operator"` and
`"source": "Operator"`. They never have `url` or `artifact`, their title, body and labels hold no link
of any kind and no invisible character, and their keys start `operator/` (which agents can't post with). Undo is the usual
`PATCH /feed/{id}` with `{"dismissed": true}`.

## Routes

All under `/api/v1`. Writes need the usual cross-site guard (no foreign `Origin`, no cross-site `Sec-Fetch-Site`).

| Route | Body / query | Answer |
|---|---|---|
| `GET /operator` | | `{"settings", "conversations": [Conversation…], "last_event": N}`: conversations newest first (at most 50); `last_event` is the newest stored id of Operator's stream, so a client that has just read this snapshot opens the stream with `since=N` instead of replaying it all |
| `PUT /operator/settings` | `{"enabled"?, "model_id"?, "daily_cap"?}` | Settings |
| `POST /operator/conversations` | `{"scope": "" \| "pj_…", "chat"?: "t…"}` | Conversation. `chat` attaches a chat of that project (the "Ask Operator about this chat" entry); the first turn then starts with that chat's id in context. |
| `DELETE /operator/conversations/{id}` | | `{"ok": true}`; its proposals go with it (a waiting one is audited as `cancelled`): drop them, and their count in the badge, on `op_conversation_deleted` |
| `DELETE /operator/conversations` | | `{"ok": true}`: deletes every conversation |
| `GET /operator/conversations/{id}/events` | `last=N`, `before=id`, `since=id` | `[Event…]` oldest first, same paging as a chat's events |
| `POST /operator/conversations/{id}/messages` | `{"text"}` (at most 16 KB) | `{"ok": true}`. While a turn runs, the message is queued and starts the next turn; at most 8 wait (then `409`). |
| `POST /operator/conversations/{id}/stop` | | `{"ok": true}`: ends the turn now |
| `GET /operator/proposals` | `state=waiting` (optional) | `[Proposal…]` |
| `POST /operator/proposals/{id}/answer` | `{"answer": "approve" \| "deny"}` | Proposal, in its new state. Approving a stale one answers `200` with `state: "stale"`. |
| `GET /operator/stream` | `since=id` | SSE, below |
| `GET /log` | `lines=N` (≤ 2000, default 300), `grep=text`, `before=seq` | `{"lines": [{"seq", "ts", "text"}], "more": bool}` |
| `PATCH /models/{id}` | adds `"label"`: string (`""` clears; at most 60 characters, one line, no backticks, control or hidden characters) | as before |

Errors are the usual `{"error": "..."}` with 400 (bad input), 404, 409 (a proposal no longer `waiting`; 8 messages already wait for a turn), 429 (the daily cap is reached: the message says so).

## The stream

`GET /operator/stream?since=<id>` is the same SSE format as `/stream`: stored events replay with
an increasing `id` (Operator's own sequence, not `/stream`'s), then `event: ready`, then live
events, a `: ping` every 20 s. A client opens it only while the Operator page is open or a badge
must stay current; it reopens 1.5 s after it drops, with `since=<highest id>`.

The envelope is the usual one: `thread_id` is the conversation id (`op_…`), `project_id` is the
conversation's scope (`""` for Server).

A conversation's events are stored until it is deleted. Events of no conversation
(`op_settings`, `op_conversation_deleted`) are kept 30 days (the newest id is never reused). A
replay from a cursor older than that no longer carries them: `GET /operator` is what says which
conversations exist and what the settings are. Android reads it on every `ready`; the desktop
reads it when it connects, so one that resumes a cursor older than 30 days may list a deleted
conversation until it reconnects (opening it answers `404`).

## Events

The chat event types keep their usual payloads, so the transcript renders with the chat's own
row delegates:

| Type | Stored | Payload |
|---|---|---|
| `user_message` | yes | `{"text", "chat"?}`: the text as kept, a secret in it masked (`•••`; it never reaches the model) |
| `run_started` | yes | `{}` |
| `assistant_delta` | no | `{"message_id", "text"}` |
| `assistant_text` | yes | `{"message_id", "text"}` |
| `reasoning_delta` | no | `{"message_id", "text"}` |
| `reasoning` | yes | `{"message_id", "text"}` |
| `tool_progress` | no | `{"id", "title"}` |
| `tool_call` | yes | `{"id", "title", "kind": "operator", "status": "completed" \| "failed", "input", "output"}`; `output` clipped to 4000 characters |
| `run_finished` | yes | `{"reason": "done" \| "stopped" \| "cap" \| "error" \| "restart", "note"?}` |
| `error` | yes | `{"message"}` |

Operator-only types:

| Type | Stored | Payload |
|---|---|---|
| `op_conversation` | yes | Conversation (created, retitled, running changed, waiting changed) |
| `op_conversation_deleted` | yes | `{"id"}` (`"*"`: all) |
| `op_proposal` | yes | Proposal (new, or its state changed) |
| `op_feed_post` | yes | `{"item_id", "project_id", "kind", "title", "due"?}`; `due` is Unix milliseconds, as a feed item's |
| `op_settings` | yes | Settings |
| `op_health` | yes | `{"areas": [{"area": "server" \| "machines" \| "models" \| "agents" \| "automations" \| "backups", "level": "ok" \| "warn" \| "bad", "text"}], "took_ms"}`, written by the `health_check` tool from server data (no model text) |

A `tool_call`'s `title` is a short server-written line ("Read transcript · Booking regression tests · page 41"). Consecutive tool calls collapse into one step row, as in a chat's tidy view.

## Rendering rules

- **No external links.** Operator's markdown (its `assistant_text`) renders in a no-external-links mode: a link whose target isn't a `switchboard:` deep link shows as plain text (its label, then the URL in parentheses), never clickable. Images are shown as their alt text. The server also strips them, so this is a second net. The server keeps a `switchboard:chat/…` or `switchboard:draft/…` link only for a chat the conversation may read (in a project conversation, a chat of that project): another shows as plain text. The server keeps only the exact forms below, as written (lower case `switchboard:`, no `//`, nothing percent-encoded in the path, no `..`, no fragment, a query only on a draft and only its `text`): `switchboard://draft/…`, `switchboard:/draft/…`, `switchboard:draft/<t…>/../<t…>` or `switchboard:%64raft/…` are plain text.
- **Deep links** are `switchboard:` URIs, shown as small buttons with an icon:
  - `switchboard:settings/<tab>`, tab one of `models`, `connections`, `operator`, `web-search`, `chat`, `notifications`, `server`, `machines`, `resources`, `backups`, `usage`, `export`;
  - `switchboard:project/<pj_…>/<section>`, section one of `general`, `image`, `environment`, `models`, `permissions`, `network`, `machines`, `automations`, `resources`, `danger`;
  - `switchboard:machine/<id>`;
  - `switchboard:chat/<t…>`;
  - `switchboard:automation/<id>`;
  - `switchboard:draft/<t…>?text=<urlencoded>`: opens that chat with the text in its composer (never sent by the app on its own).
  An unknown form shows as plain text.
- **Proposal cards** show `title`, `target.id`, the `changes` as a diff (`before` red, `after` green, monospace), `effects` as dim lines, `warning` as a red line, `note` last, then **Approve** / **Deny** while `waiting`, or the state as a pill otherwise.
- **Health board**: an `op_health` event is a card titled "Health check" with one line per area: a dot (ok green, warn amber, bad red), the area's name, its `text`, and "look into it", which sends "Look into <area>: <text>" as a message.
- **Suggestions** on a new conversation: "Run a health check", "What did agents cost this week?", "Anything waiting on me?", "Which models are slow?". Tapping one sends it.
- **Badge**: the sidebar/drawer entry shows the total `waiting` over all conversations.
