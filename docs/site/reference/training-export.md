---
title: Training Export
description: The format of the trajectories in a chat export, what each field means, what stored chats can't give, how rows are redacted, grouped and split, and how to render them for a model.
sidebar_position: 13
tags: [reference, api, training]
---

A [chat export](rest-api.md#export) holds, beside every chat's raw events, the same chats as **trajectories**: what the model was given, said and called, in order. There is one file for every model. Turning a trajectory into one model's own text is a separate step, done by a renderer (Muse Glimmer 1.5 has one, [below](#render-for-a-model)).

<!-- source: internal/trajectory, internal/core/training.go, internal/api/export.go, scripts/trajectories -->

## Files

| File | Holds |
| --- | --- |
| `training/trajectories.jsonl` | One trajectory per line |
| `training/manifest.json` | `schema`, `version`, `server`, the rows file (`path`, `rows`, `bytes`, `sha256`), `split` and how many rows have each fidelity level |
| `training/stats.json` | What was read, which turns were skipped and which rows were dropped, each by reason, and what stayed: gaps, tool calls with a name and arguments, models, projects, lengths, the options used |

## A trajectory

`schema` is `switchboard.trajectory` and `version` is `1`. The version rises when a field changes its meaning or goes, or when a reader must know a new one; the checker refuses versions and fields it doesn't know.

| Field | Meaning |
| --- | --- |
| `task_id` | The same in every export: made from the chat and the first prompt |
| `attempt_id` | The same, with the run that answered. Chats don't record retries, so a stored task has one attempt |
| `family_id`, `split` | Related tasks share a family; `train`, `validation` or `unassigned` ([below](#families-and-the-split)) |
| `model`, `effort` | The model's name, and the effort the row began with |
| `tools` | The functions the model could call (`name`, `description`, `parameters`). Stored chats don't have them |
| `messages` | In order: `role` (`system`, `user`, `assistant`, `tool`), `content`, and by role: `origin` of a user message (`user` or `agent`), `reasoning`, `tool_calls`, `tool_call_id`, `is_error` |
| `messages[].tool_calls[]` | `id`, `name`, `kind`, `arguments`: an object with its keys in the order written, never a string. Each call's result is the `tool` message with its id |
| `turns` | One per run: its messages (`first` up to, not including, `end`), `stop_reason` and its own `gaps` |
| `fidelity` | `level`, and every gap of the row and its turns |
| `provenance` | `source`, hashed `conversation`, `parent` and `project`, `day` (UTC), `context_start`; `harness` only for records made elsewhere |
| `outcome` | Labels, for choosing and grading rows: `completed`, `stop_reason`, `errors` by kind, `tool_failures`, `command_failures`, `command_timeouts`, `stages` (planner, tester and reviewer, with their verdicts), `pull_requests` (last state, checks, conflicts, changes requested) |

`outcome` is never part of a model's input. It holds only fixed words, counts and hashes, so no text can leak through it. Hashed ids aren't anonymous: someone who knows a chat's id can find its row.

## Which turns make a row

A row is a stretch of turns in one context of the model. It ends where the context does (another model, a compaction, a refreshed or new session), at a turn that didn't complete (that turn is in the row) and at a turn that was skipped. The next row then has the gap `history_missing`; the first row of a chat, and one after a cleared context, doesn't.

A turn is skipped when its stored input can't be placed: a message waited or arrived while it ran (`message_mid_turn`: whether it reached that turn isn't stored), such a message may have started it (`prompt_unplaced`), a prompt isn't stored or is empty (`input_not_stored`, `no_stored_prompt`, `empty_prompt`), it had files (`attachments`) or code review comments (`review_comments`), another agent wrote it and `include_internal` is off (`internal_excluded`), the context changed inside it (`compacted`, `model_changed`, …), it has no output (`no_output`) or no end (`run_unfinished`), or its answer is a tool call written as text (`tool_call_as_text`).

## Fidelity

Nothing missing is guessed: it's a gap with a name.

| Level | Meaning |
| --- | --- |
| `full` | No gap. No stored chat reaches it |
| `partial` | What the model wrote is whole; some of what it was given isn't there |
| `degraded` | Some of what the model wrote is missing or redacted |

| Gap | In | Meaning |
| --- | --- | --- |
| `system_prompt_missing`, `tool_schemas_missing`, `injected_context_missing` | input | Never stored: every row of a chat has them |
| `history_missing` | input | The model had earlier context |
| `reasoning_omitted` | input | There was reasoning, and `include_reasoning` is off |
| `tool_output_incomplete` | input | A result was stored shortened, or an edit's as its diff only |
| `call_grouping_unknown` | input | Calls with no text between: made together or one after the other isn't stored |
| `effort_changed` | input | The effort changed within the row |
| `tool_name_unknown` | the model's | The event has the title the apps show (a command, a file), not the tool's name |
| `arguments_unavailable` | the model's | The arguments were stored cut: `arguments` is null |
| `target_redacted` | the model's | Something it wrote was redacted |
| `final_answer_missing` | the model's | The turn completed without an answer |

Most calls of built-in tools (commands, file reads and edits) have `tool_name_unknown`. `tool_calls` in `training/stats.json` counts the calls with a name, with arguments and with both.

## Redaction

Each row is redacted before it is compared or written: secrets, home paths and internal ids become `<SECRET>`, `<PATH>` and `<ID>`, in text, tool results and arguments alike. Escaped text is searched too: JSON kept as a string, HTML and URLs, up to five times over.

**Never in a row.** Every string is checked again after redaction, and a row that still has one of these is left out (`secret_survived`):

- the project's secrets, in any of those escapings
- known shapes: private keys, JSON Web Tokens, vendors' key prefixes
- a tool argument under a secret's name (`password`, `api_key`, `Authorization`)

**Best effort: a secret nobody registered, in free text.** It is found by the name beside it: `name: value`, `name=value` and the same in JSON, YAML (also a block or a list's `--token`), environment lines and common code; `name`/`value` pairs; `--token value`; cookies; URL passwords; XML tags; `setenv("NAME", "value")`. This is a net, not a guarantee: a secret in plain words, in SQL, in a table or under a name that says nothing stays. Look before you share an export.

The raw `events.jsonl` files have only what was masked when the chat was recorded: the secrets the server knew then.

## Families and the split

Exact repeats are dropped, and so are rows with at least 0.9 of their word sequences in common (estimated from a sketch); a row that completed is never dropped for one that didn't. Rows are in one family when they share a chat or its tree of agents, an issue or pull request of the same project, or a prompt of 12 words or more that is at least 0.7 alike; a dropped repeat still joins its chat to the other one.

Whole families go to `validation` in an order `seed` decides, while they fit in `eval_frac` of the rows. Both splits always have rows. With one family that can't be done: every row is `unassigned` and `split.error` in the manifest says so. The same chats, options and seed give the same file.

## Options

Query parameters of `GET /api/v1/export`. A bad value is a `400`.

| Parameter | Default | Meaning |
| --- | --- | --- |
| `training_dataset` | `1` | `0` leaves `training/` out (as does `no_training_dataset=1`) |
| `eval_frac` | `0.1` | The share of rows for validation, in `[0, 1)`; `0`: every row is `train` |
| `seed` | `42` | Decides which families go to validation |
| `include_internal` | `0` | Take turns other agents' messages started. Agents' chats begin with one, so most of their work is left out without it |
| `include_reasoning` | `0` | Keep the reasoning that was stored |
| `include_models`, `exclude_models` | | Repeatable: by the row's model, as its name or full id; exclude wins |

`min_length`, `max_length` and the token bounds of the older single-turn dataset are refused.

## Render for a model

```sh
go run ./scripts/trajectories validate export.zip
go run ./scripts/trajectories render -split train -o train.jsonl export.zip
```

`validate` checks every row's shape, that calls and results pair up, that no secret's shape is there, that no family is in two splits, and the manifest's counts and checksums. `render` does the same, then writes the text Muse Glimmer 1.5's own chat template makes, one JSON object per line:

| Field | Meaning |
| --- | --- |
| `format` | The template and its revision |
| `text` | What the model reads, special tokens included: tokenize it without adding any |
| `train_spans` | The parts to train on, as `[from, to)` in characters (Unicode code points) of `text`: reasoning, tool calls and answers, as the template marks them |
| `turns`, `of_turns` | How many of the row's turns were rendered |
| `input_gaps` | What the model saw that `text` doesn't have |
| `attempt_id`, `family_id`, `split` | The row's |

It renders a row's turns up to the first that didn't complete or has a gap in what the model wrote, so nothing damaged is trained on. A row with no turn before that is left out, as is one with an effort the template doesn't have (unless `-effort` gives one). Each rendered row is read back and compared with its trajectory before it's written. It needs no GPU and no Python.
