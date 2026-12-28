---
title: Operator (API and client contract)
---

# Operator: API and client contract

Operator is one assistant built into the server. It runs inside `swbctl serve`, not in a container.
This page is the contract between the server and the apps: routes, the stream, objects, events,
deep links and the rendering rules. The user guide is [Operator](../concepts/operator.md); the
access decisions are rows `operator-*` in [Access decisions](../concepts/access-decisions.md).

<!-- source: internal/core/operator*.go, internal/core/attachments.go, internal/core/prompts/operator.md, internal/store/operator*.go, internal/api/operator.go -->

## Gate

Operator is an additive feature, gated by its key, not by an API level (as `feed` and `log`
are): a client shows the **Operator** entry only when `/whoami` has `"operator": true`. With `"operator": false` (or the field missing, an older server)
the entry is hidden, and no `/operator` route is called. `/whoami` also has `"log": true` when
`GET /log` is served.

Operator data never appears in `GET /threads`, `GET /inbox`, `GET /stream` or any project's
events: it has its own routes and its own stream, below. An older app sees nothing of it, except
the feed items Operator posts, which are ordinary feed items with `"from": "operator"`.

`"operator_global": true` says that every conversation is over **every project**: an
app then shows no scope to pick, the **Following** line, and effort and context size in the
settings. Without it (an older server) a conversation belongs to the `scope` it was started with.

`"operator_files": true` says that its messages take [files](#files): an app shows the attach button,
drop and paste in Operator's message box only then.

## Objects

### Settings

```json
{
  "enabled": true,
  "model_id": "pv_a8d80dffd4/unsloth/Qwen4-35B-A3B-GGUF",
  "model_ok": true,
  "model_local": true,
  "effort": "high",
  "efforts": ["low", "medium", "high"],
  "context": 0,
  "context_default": 100000,
  "context_model": 262144,
  "daily_cap": 2000000,
  "used_today": 183402,
  "proposable": ["set_model_label", "..."]
}
```

- `model_id`: the model Operator runs on; `""` when none is chosen (Operator is then off, whatever `enabled` says).
- `model_ok`: the model exists, is enabled and passed the tool-call test. When false, the page says so and offers Settings.
- `model_local`: the model's provider is an openai-compatible endpoint on a loopback, private, tailnet or mesh address. When false, Settings shows the notice "Operator sends what it reads (masked) to *provider · host*".
- Beside the model, the apps always say that its provider sees text from every project.
- `effort`: the reasoning effort sent with each request, one of `efforts` (the model's levels; empty when it takes none), `""` for the model's default. Choosing a model that doesn't take the effort clears it.
- `context`: the most tokens of context a step sends, 32,000 to 1,000,000; `0` is the default (`context_default`). Never more than the model takes (`context_model`, `0` when that isn't known). A longer conversation is summarised to fit.
- `daily_cap`: total tokens a day, input, cache reads and writes, and output (server's local midnight). `0` means no cap.
- `used_today`: tokens used since midnight.
- `proposable`: the change kinds Operator may propose (read-only; for the Settings list).

### Conversation

```json
{
  "id": "op_3f2a9c1b7e",
  "scope": "",
  "scope_name": "Server",
  "title": "Why is the booking agent stuck?",
  "created": 1797310590000,
  "updated": 1797310620000,
  "chat": "t5f6a7b8c9d",
  "running": false,
  "waiting": 1,
  "origin": "pj_7a2a88628a",
  "origin_name": "Harbor Lights",
  "read_only": false,
  "following": [{"chat": "t5f6a7b8c9d", "project": "pj_7a2a88628a", "title": "Booking flow", "project_name": "Harbor Lights", "state": "working", "since": 1797310610000}],
  "following_paused": false
}
```

- `scope`: `""`, every project. A project's id only on a conversation from before that key: it is `read_only`, so it can be read and deleted, its waiting cards answered, and a message to it is a `409`.
- `origin`, `origin_name`: the project an app opened it from (the `scope` of `POST`), or omitted. Operator is told, in its first turn, that what the user asks is most likely about it; it limits nothing.
- `title`: the first user message, clipped to 60 characters (no model call).
- `chat`: the chat the conversation was opened about ("Ask Operator about this chat"), or omitted.
- `running`: a turn is under way.
- `waiting`: the number of its proposals in state `waiting`.
- `following`: the chats it [hears back from](#following), oldest first. `state`: `working` | `asks` (it asks the user something) | `finished` | `failed` | `stopped`; `since`: when it came to that.
- `following_paused`: the chats have started as many turns by themselves as they may: their news waits for the user's next message or answer.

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
  "confirm": true,
  "chat": "",
  "error": "",
  "created": 1797310600000,
  "expires": 1797397000000,
  "resolved": 0
}
```

- `title`, `target`, `changes`, `effects` and `warning` are written by the server from its own templates and the stored change. `note` is the only model-written text: plain text, one line, at most 200 characters. Show it last, dimmed, prefixed "Operator:". Some changes are the model's text too, marked `"text": true` (a message, a new chat's first message, an answer, an automation's task, a memory line): show those whole.
- `changes[].text`: a text the user reads whole, as plain text (never markdown), with its line breaks, never shortened. Show no `before` when it is empty: there was none.
- `confirm`: approving it needs a second Owner device, exactly when the same change in Settings does (machine labels, network, permission mode, allowed domains, Docker, Android or the browser for agents). `POST …/answer` with `approve` then answers `409` `confirm_required` until it carries a [confirmation](client-contract.md) for that request. Models, effort and stage agents need none, and `deny` never does.
- `chat`: the chat its approval started or gave work to, or omitted.
- `target.name` is clipped to 60 characters; always show `target.id` beside it (small, monospace).
- `warning`: non-empty when the change sends data somewhere new (a model on another provider or host). Show it as a red line with the alert icon.
- `state`: `waiting` | `applied` | `denied` | `stale` (a value changed since it was proposed; nothing applied) | `expired` (24 h) | `cancelled` (what it changes was deleted; a proposal whose conversation is deleted goes with it, and only the audit keeps it, as cancelled) | `failed` (`error` says why).
- There is no approve-all and no "always". A conversation has at most 10 waiting proposals.
- `title` ends with the project's name in parentheses for what isn't a project but belongs to one (a chat, an automation).
- A value is stored and shown as it is applied: a fraction where the setting takes whole numbers, a credential (or what looks like one) and invisible characters are refused when proposed. The same check runs again when the user approves: a value that holds a secret registered since is not applied (`failed`, `error` names the field, never the value), and a card is read (`GET /operator/proposals`, the answer's reply) masked like its events, so such a secret shows as `•••`.
- A model shows as its display name (else its name at its provider) and its id, `Claude Opus 5.5 (pv_…/claude-opus-5-5)`, the same in `before` and `after`.
- A `set_project_machines` card's first effect names where chats can start after the change: the machines that carry **all** of the labels (`Chats can start only on a machine with all of these labels: atlas, pier (offline)`), or that none does. Labels are all-of: a project that should run on either of two machines needs one label both carry.
- An approval is applied whole once it is given: it doesn't stop when the app that sent it goes away, and a conversation deleted meanwhile is deleted after the change is made (the card's answer is `applied`, as the audit says, never a `404`).
- If the server stops while an approved change is being made, the next start settles that proposal alone: `applied` when the change is in place, `waiting` again when it isn't, `failed` for what is done once and can't be read back (a chat's stop, a message, a new chat, an automation's change or run): look whether it was done. No other waiting proposal is ever applied without its answer.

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
| `send_message` | chat | Message, and when given: May push its branch, May open a pull request ([below](#send_message)) |
| `start_chat` | project | Chat (its title), Kind (`chat` or `orchestrator`), First message (at most 8000 characters), and the same two permissions. It runs on the project's default model |
| `answer_question` | question | Answer: to an agent's plain question. One that asks for a permission (a pull request, a network host), a change of the user's rules, or an approval, is answered on its own card only |
| `mark_done` | chat | State. Never discards work: refused while the chat or an agent of it works or has work that isn't committed |
| `create_automation` | project | Name, Task, Timetable (cron) or Once at, Time zone, Repositories, Model, Runs as, Tells you, Finished chats, May push its branches, May open pull requests. A timetable or a time, not both |
| `edit_automation` | automation | Any of those, and On. A new timetable takes a time's place, and a time a timetable's: both show. One edited since is `stale` |
| `run_automation` | automation | Run (once, now). One edited since is `stale` |
| `edit_memory` | project | File, Removed, Added: one exact edit of `RULES.md`, `MEMORY.md` or a `notes/…` file. Never the work log or the archive |
| `stop_chat`, `restart_chat`, `retry_start` | chat | State (a chat in another state than when proposed, or archived or taken out of the archive since, is `stale`). A restart or a retry isn't proposed for an archived chat, and an archived chat makes its card `stale` when approved: either would take it out of the archive. |

There is no server-wide default effort (efforts are per chat and per project), so no kind sets one.
The kinds that give agents work (`send_message` to `run_automation`) are done once. A `warning` names it when one lets work leave the server (a push, a pull request), by a permission it gives or one its automation already has.
A stop, restart or retry shows in that chat as a `warning` row: "Stopped by Operator, approved by you." (or Restarted, Started again).

### `send_message`

A message for a chat (a project's orchestrator, an agent, a plain chat), which only the user's Approve sends. No tool sends or answers one.

- **Target:** any project's chat. Refused when proposed: an unknown chat, an Operator conversation's id, an archived chat (a message would take it out of the archive), a consult agent's ended chat.
- **Value:** the text, or `{"text", "push", "pr", "files"}`: one message of at most 4000 characters, plain text with newlines and tabs. Refused, never rewritten: an empty text; one that starts with `/` (the server would run a skill with it, which the card doesn't say: a draft link is for that); one that holds a project's secret, a credential the server holds or what looks like one; any invisible or control character (a carriage return too). Checked again at Approve: a secret registered after the card was written makes it `failed`, and nothing is sent.
- **The card:** `title` is `Send a message · <chat title> (<project>)`. `changes` has the text, `{"field": "text", "label": "Message", "before": "", "after": "<the text>", "text": true}`, then `push` and `pr` only when the card gives them. `effects` are the server's: `The agent acts on it with <project>'s permissions, and reads it as Operator's, approved by you`, how it reaches the chat as it was when proposed (`It starts the chat's next turn`, `It waits for the agent's current step, then the agent reads it`, or `It waits until the chat's machine is back`), and that Operator hears back.
- **Approved:** the agent gets it as **Operator's** message, not the user's: in a frame of its own, under a `[Switchboard]` line that says the user approved the text and which permission it carries. It can't change the user's rules or automations, and gives no permission to push or open a pull request unless the card showed one. It is queued while the agent works and wakes the chat as any message does; only the files the card lists, no `@model` mentions (an `@` in it is text). Its `user_message` event carries `"via": "operator"` ([client contract](client-contract.md), `user_message`).
- **Stale** (nothing sent): the chat was archived since. A chat deleted since, or whose project was, takes its cards with it (`cancelled`, as every kind). The chat's state is not compared (it moves on its own), and there is no value to compare.
- **Once:** a proposal is answered once (`409` after), so the message is sent at most once. If the server stops while an approved one is being sent, the next start marks it `failed` ("look at the chat to see whether it was") and never sends it again.

A deep link `switchboard:draft/<chat>?text=…` remains for a message the user wants to edit before sending.

**Files.** The value of `send_message` and `start_chat` may have `"files"`: ids (`f_…`) or names of files sent in the conversation, at most 10. The card shows their names as a change, `{"field": "files", "label": "Files", "after": "shot.png, logs.zip"}`. Approved, they go with the message as the user's own files do: in its `user_message` event's `attachments`, and into the chat's workspace (`/work/.attachments/…`), images shown to a model that can see. The chat holds them from then on, whatever happens to the conversation.

### Following

A conversation follows a chat from the moment one of its cards gave it work (a message, an answer, a new chat, an automation's run), at most 20 chats at a time: `effects` says when one past that is not followed. A `read_only` conversation follows none and starts no turn.

- **News:** the chat finished its turn with nothing of it still working (its agents included), failed, was stopped, or asks the user something. News is gathered for 30 seconds and told together: an `op_news` event for each chat, then one turn. Operator is given the chats' ids and states in the server's words, and reads the chats itself.
- **Until:** a chat that finished, failed or was stopped isn't followed any more; one that asks stays followed. The user stops it with `DELETE /operator/conversations/{id}/following/{chat}`. A deleted chat goes with its follow.
- **Limits:** 8 such turns until the user writes or answers a card in the conversation. Past that, while Operator is off, or once the daily cap is reached, news is **held** (`"held": true`) and goes with the turn the user's next message starts. A turn started by news counts toward the daily cap as any other. **Stop** holds what was queued.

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
| `PUT /operator/settings` | `{"enabled"?, "model_id"?, "effort"?, "context"?, "daily_cap"?}` | Settings |
| `POST /operator/conversations` | `{"scope": "" \| "pj_…", "chat"?: "t…"}` | Conversation, over every project. `scope` (optional) is only the project the user came from (`origin`). `chat` attaches a chat of that project (the "Ask Operator about this chat" entry); the first turn then starts with that chat's id in context. |
| `DELETE /operator/conversations/{id}` | | `{"ok": true}`; its proposals go with it (a waiting one is audited as `cancelled`): drop them, and their count in the badge, on `op_conversation_deleted` |
| `DELETE /operator/conversations` | | `{"ok": true}`: deletes every conversation |
| `GET /operator/conversations/{id}/events` | `last=N`, `before=id`, `since=id` | `[Event…]` oldest first, same paging as a chat's events |
| `POST /operator/conversations/{id}/messages` | `{"text", "attachments"?: [{"sha", "name"}]}` (text at most 16 KB, empty only with attachments) | `{"ok": true}`. While a turn runs, the message is queued and starts the next turn; at most 8 wait (then `409`). |
| `POST /operator/conversations/{id}/attachments` | the raw bytes, `?name=` (at most 20 MB) | `201` `{"sha", "name", "mime", "size", "w"?, "h"?, "preview"?, "note"?}`, below |
| `POST /operator/conversations/{id}/uploads` | `{"name", "size"}` | `201`, a chunked upload: go on with `/uploads/{id}` as for a chat |
| `DELETE /operator/conversations/{id}/attachments/{sha}` | | `{"ok": true}`: an unsent file is gone from the server at once (a sent one stays) |
| `POST /operator/conversations/{id}/stop` | | `{"ok": true}`: ends the turn now |
| `DELETE /operator/conversations/{id}/following/{chat}` | | Conversation: stops following that chat (it works on) |
| `GET /operator/proposals` | `state=waiting` (optional) | `[Proposal…]` |
| `POST /operator/proposals/{id}/answer` | `{"answer": "approve" \| "deny"}` | Proposal, in its new state. Approving a stale one answers `200` with `state: "stale"`; one with `confirm` needs a confirmation (`409` `confirm_required`). |
| `GET /operator/stream` | `since=id` | SSE, below |
| `GET /log` | `lines=N` (≤ 2000, default 300), `grep=text`, `before=seq` | `{"lines": [{"seq", "ts", "text"}], "more": bool}` |
| `PATCH /models/{id}` | adds `"label"`: string (`""` clears; at most 60 characters, one line, no backticks, control or hidden characters) | as before |

Errors are the usual `{"error": "..."}` with 400 (bad input), 404, 409 (a proposal no longer `waiting`; a `read_only` conversation; 8 messages already wait for a turn), 429 (the daily cap is reached: the message says so).

### Files

Files work as in a chat ([client contract](client-contract.md)): the same routes under the conversation, the same limits (`GET /uploads/limits`, 10 a message), the same safe names, and `GET /blobs/{sha}` to show or download one. A message takes only files uploaded to its own conversation. An app makes the conversation before the first upload, and deletes an empty one it made when its files are removed or the page is left without sending; the server deletes one that stayed empty for 24 hours. The same file sent again keeps the name it was first sent under.

- **`note`** (an upload's answer, also a chunked one's): one line for the file's card when Operator can't open it, or only in part ("Operator can't open this file. It can pass it on to an agent.").
- **What Operator opens** (tool `read_file`): text files, and the text of PDF, Word and PowerPoint documents (read in the previews' container: no network, nothing written to disk; the server keeps the last few documents' text in memory), up to 2 MB of text; images (PNG, JPEG, GIF, WebP, at most 3.5 MB and 8000 pixels a side) when its model can see, the newest 4 at each step. Nothing is run, and nothing is written to a workspace unless a card passes it on.
- **What leaves the server:** the text it reads, masked and scrubbed whole before it is cut into pages, and the images **as they are** (a secret in a picture can't be masked) go to the model's provider. When `model_local` is false, an app says so while files wait to be sent.
- **How long they stay:** an unsent file 24 hours at most, a sent one until its conversation is deleted, also when older turns are summarised (Operator is then given the list of the files, and can still read them). A delete removes the stored bytes at once, unless another conversation or a chat has the same file.

**Deletes.** A deleted chat or project leaves every conversation: the results that read it, what Operator wrote in those turns (its answers, reasoning and the texts of its cards) and the conversation's summary are removed or replaced by "Removed" stubs. A later turn that repeats a fact in its own words keeps those words.

## The stream

`GET /operator/stream?since=<id>` is the same SSE format as `/stream`: stored events replay with
an increasing `id` (Operator's own sequence, not `/stream`'s), then `event: ready`, then live
events, a `: ping` every 20 s. A client opens it only while the Operator page is open or a badge
must stay current; it reopens 1.5 s after it drops, with `since=<highest id>`.

The envelope is the usual one: `thread_id` is the conversation id (`op_…`), `project_id` is
`""` (an old conversation's: its `scope`).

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
| `user_message` | yes | `{"text", "chat"?, "attachments"?}` (`attachments` as in a chat's `user_message`): the text as kept, a secret in it masked (`•••`; it never reaches the model) |
| `attachment_preview` | yes | `{"sha", "preview"}`, as in a chat |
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
| `op_conversation` | yes | Conversation (created, retitled, running, waiting or following changed) |
| `op_conversation_deleted` | yes | `{"id"}` (`"*"`: all) |
| `op_proposal` | yes | Proposal (new, or its state changed) |
| `op_news` | yes | `{"chat", "title", "project", "project_name", "news", "held"}`: what a followed chat came to (`news`: `finished` \| `failed` \| `stopped` \| `asks`). Show it as a dim line that opens the chat; with `held`, that Operator looks at it with the user's next message |
| `op_feed_post` | yes | `{"item_id", "project_id", "kind", "title", "due"?}`; `due` is Unix milliseconds, as a feed item's |
| `op_settings` | yes | Settings |
| `op_health` | yes | `{"areas": [{"area": "server" \| "machines" \| "models" \| "agents" \| "automations" \| "backups", "level": "ok" \| "warn" \| "bad", "text"}], "took_ms"}`, written by the `health_check` tool from server data (no model text) |

A `tool_call`'s `title` is a short server-written line ("Read transcript · Booking regression tests · page 41"). Consecutive tool calls collapse into one step row, as in a chat's tidy view.

## Rendering rules

- **No external links.** Operator's markdown (its `assistant_text`) renders in a no-external-links mode: a link whose target isn't a `switchboard:` deep link shows as plain text (its label, then the URL in parentheses), never clickable. Images are shown as their alt text. The server also strips them, so this is a second net. The server keeps a `switchboard:chat/…` or `switchboard:draft/…` link only for a chat that exists: another shows as plain text. The server keeps only the exact forms below, as written (lower case `switchboard:`, no `//`, nothing percent-encoded in the path, no `..`, no fragment, a query only on a draft and only its `text`): `switchboard://draft/…`, `switchboard:/draft/…`, `switchboard:draft/<t…>/../<t…>` or `switchboard:%64raft/…` are plain text.
- **Deep links** are `switchboard:` URIs, shown as small buttons with an icon:
  - `switchboard:settings/<tab>`, tab one of `models`, `connections`, `operator`, `web-search`, `chat`, `notifications`, `server`, `machines`, `resources`, `backups`, `usage`, `export`;
  - `switchboard:project/<pj_…>/<section>`, section one of `general`, `image`, `environment`, `models`, `permissions`, `network`, `machines`, `automations`, `resources`, `danger`;
  - `switchboard:machine/<id>`;
  - `switchboard:chat/<t…>`;
  - `switchboard:automation/<id>`;
  - `switchboard:draft/<t…>?text=<urlencoded>`: opens that chat with the text in its composer (never sent by the app on its own).
  An unknown form shows as plain text.
- **Proposal cards** show `title`, `target.id`, the `changes` as a diff (`before` red, `after` green, monospace), `effects` as dim lines, `warning` as a red line, `note` last, then **Approve** / **Deny** while `waiting`, or the state as a pill otherwise.
- **Following** is one line above the message box while `following` isn't empty: "Following N chats", the chats with their states when opened, each with a way to stop following it. With `following_paused`: that their news waits for the user's next message.
- **A card with `confirm`** says before the click that approving it asks for a second device; Approve then runs the app's confirmation, as Settings does. Deny is one tap.
- **An old project conversation** (`read_only`) shows no message box, and says why.
- **Health board**: an `op_health` event is a card titled "Health check" with one line per area: a dot (ok green, warn amber, bad red), the area's name, its `text`, and "look into it", which sends "Look into <area>: <text>" as a message.
- **Suggestions** on a new conversation: "Run a health check", "What did agents cost this week?", "Anything waiting on me?", "Which models are slow?". Tapping one sends it.
- **Badge**: the sidebar/drawer entry shows the total `waiting` over all conversations.
