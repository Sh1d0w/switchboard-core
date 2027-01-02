---
title: Versions and Compatibility
description: The numbers Switchboard's programs compare (build versions, the client API range, the machine protocol, the setup schema), what each side does when they don't fit, and the rules for raising them.
sidebar_position: 11
tags: [reference, api, operations]
---

Switchboard is one server binary (`swbctl`) and several clients: the desktop app, the Android app, and `swbctl` itself as a command-line client. They are built and released on their own schedules, so each pair must be able to tell whether it can talk to the other. This page is the contract for that. Its machine-readable half is [`compat.json`](./compat.json), beside this page; a test keeps the two and the code equal.

<!-- source: internal/core/version.go; internal/core/assets.go (ProtocolVersion, Version); internal/api/compat.go; internal/cli/client.go; internal/cli/version.go; internal/api/contract_test.go -->

## Three kinds of number

Each kind has one job.

| Kind | Example | Says | Compared by |
|---|---|---|---|
| **Build version** (`core.Build`) | `1.0.0`, `1.0.1-dev.5+g1a2b3c4`; before 1.0.0, `0.1.0.r976.g97a78e4` | which build this is, and orders builds of **one** repository | the server and its machines (equality), the desktop's update offer, `setup-host.sh` ("a newer install is kept") |
| **Levels** | `api` 6, `api_min` 1, `protocol` 9, `setup_schema` 1 | what two programs can say to each other | every client and server, machines |
| **Hashes** | `core.Version`, `RunnerVersion` | exactly these embedded files (runner, base image, protocol) | the server and its machines, chat containers |

No program decides compatibility from another repository's build version. The Android app never reads it.

A build that isn't stamped says `dev`: it can't be ordered, and only a development control plane (`dev`, or a version with a `dev` pre-release identifier) lets it match any build in the machine check (`core.SameBuild`); any other control plane wants exactly its own build. Use it only for throwaway test binaries.

Only those two shapes count as development builds: a development machine takes its control plane's build signed or not, and a development server takes unsigned updates when it was started with `-allow-unsigned-updates` (`make start` passes it). A server or machine of any other version, a stamp such as `1.0.0+local` or one that can't be read included, takes only signed releases, and so does a development server without the flag ([Update the server and app](../how-to/update.md)). Each logs which it is at startup (`updates: …`).

## The levels

| Level | In the code | Where it travels | Goes up when |
|---|---|---|---|
| `api` | `core.APIVersion` | `/health`, `/whoami`, the `Switchboard-Api` header; swbctl's `Switchboard-Client-Api` | a client could need to know: a new endpoint, field or event a client gates a feature on, and every breaking change (see [raising](#rules-for-raising-a-level)) |
| `api_min` | `core.APIMin` | `/health`, `/whoami`, the `Switchboard-Api` header | the server stops serving clients below it: only to a level that removed, renamed or changed the meaning of something, and only once released versions of both apps speak that level |
| `protocol` | `core.ProtocolVersion` | inside `core.Version`, which a machine sends on hello | the control plane and its machines stop understanding each other |
| `setup_schema` | `core.SetupSchema` | the `hello` line of `swbctl setup … --json` | an existing event of that stream changes meaning |

Today: `api` 6, `api_min` 1, `protocol` 9, `setup_schema` 1.

`swbctl version --json` prints them for a binary:

```json
{"version":"1.0.0","api":2,"api_min":1,"protocol":3,"setup_schema":1,"go":"go1.27.5","os":"linux","arch":"amd64"}
```

`swbctl version` alone prints the build version on one line (the server's updater, a machine's self-update and `setup-host.sh` read it). `swbctl version --compare A B` prints `older`, `same`, `newer` (A against B) or `unknown` (either can't be ordered: `dev`, `none`, anything else) and exits 0; anything but two versions exits 2.

### The API levels so far

| `api` | Since | What a client must handle |
|---|---|---|
| 1 | 0.1.0 | (the first level) |
| 2 | 0.1.0.r976 | `@model` in a chat other than the coordinator asks a consult agent instead of switching the chat's model: threads' `consult`, the consult events, `POST /threads/{id}/end-consult` |
| 3 | 1.19.0 | A project's [stage agents](../concepts/stage-agents.md): `stages` on projects and `PATCH /projects/{id}` (a client shows its Stage agents section from this level on). `advisor` stays as the advisor stage's model: `"off"` for none, and `""` now sets none. The server's default advisor is gone: `GET /settings/advisor` answers none, `PUT` refuses a model, and the `advisor` event isn't sent |
| 4 | 1.20.0 | The agent model's effort: `default_agent_effort` on projects, `POST /projects` and `PATCH /projects/{id}`, a level the project's `default_agent_model` takes (a client shows it from this level on; an older server ignores the field). A `PATCH` of `default_agent_model` alone keeps the effort when the new model takes it, else clears it, so older apps need no change |
| 5 | 1.23.0 | A plan page's [answer buttons](../concepts/artifacts.md#plans): the page writes `sb-plan {"t":"answer","q":0,"a":1}` to the console and the app sends it with `POST /artifacts/{id}/answer`. The page has buttons only for a client that declares 5 or more; an older app shows the answers as text |
| 6 | 1.26.0 | The user's [ChatGPT plan](../how-to/chatgpt-plan.md): the provider kind `chatgpt-plan` with its `chatgpt_plan` object, `POST /chatgpt-plan/auth` and `/connect`, `DELETE /chatgpt-plan/auth/{state}`, `PUT /chatgpt-plan/consent`, the error kinds `plan_limit`, `plan_reconnect`, `plan_consent` and `plan_refused`, and `chatgpt_plan` in the usage report. An app from before this level can't connect a plan and shows its errors as plain ones |
| 7 | 1.32.0 | The user's [Grok plan](../how-to/grok-plan.md): the provider kind `grok-plan` with its `grok_plan` object, `POST /grok-plan/connect`, `PUT /grok-plan/consent`, and `grok_plan` in the usage report; a plan's error events name it in `plan_kind`. An app from before this level can't connect one |

Version 1.0.0 adds `api_min` and the two headers below. They are additive, so they raise nothing.

## The server advertises a range

`/health` and `/whoami` carry `api_min` beside `api`: the oldest client level this server still serves.

```json
GET /api/v1/health
{"ok": true, "mode": "local", "version": "1.1.0", "api": 2, "api_min": 1, "time": "2026-12-13T18:00:00Z"}
```

`/whoami` answers `version`, `api`, `api_min`, `arch`, `updatable`, `restartable`, `url` and `network`, and the additive feature keys `feed`, `work`, `work_all`, `archived`, `log`, `operator`, `operator_global` and `operator_files`. An app from before `operator_files` leaves a message's files out, so one sent with files alone is an empty bubble there. `compat.json`'s `keys` lists both answers' keys, and the contract test checks them exactly.

**Every API response** carries the range in a header:

```
Switchboard-Api: 1-2
```

**A client says which level it speaks** in a request header. `swbctl` and the desktop app send it (the desktop on every request and its event stream); so does the Android app, since it compares ranges (1.0.0, its `range_since` in compat.json). A request without it is served as before:

```
Switchboard-Client-Api: 2
```

A request whose level is below `api_min` is refused with **426 Upgrade Required**:

```json
{"error": "this app is too old for this server (it speaks level 1; the server needs 2 or newer): update the app"}
```

- No `Switchboard-Client-Api` header is allowed. Apps from before the range, browsers and scripts send none.
- A value that isn't a whole number is ignored, as if absent.
- `GET` (or `HEAD`) `/api/v1/health` and `/api/v1/whoami` answer even a too-old client (with the header), so it can say which versions are involved.
- Machines' routes (`/machine/…`) never answer 426: a machine is matched by `protocol` and the build, not by this level.
- The header is on every answer, including the 421 a request to an unknown host gets.

## What a client does with it

This is the rule every client follows once it compares ranges: `swbctl`, the desktop and Android (since 1.0.0) all do. A client declares two numbers: `C`, the level it speaks, and `C_min`, the oldest server level it can work with. Against the server's `api_min`..`api`:

| Check | Result | What the user sees |
|---|---|---|
| `C < api_min` | `app-too-old` | blocking: "This app is too old for this server", fix: update the app |
| `api < C_min` | `server-too-old` | blocking: update the server |
| `C < api` (otherwise fine) | `app-older` | works; a quiet "an update is available" |
| `api < C` (otherwise fine) | `server-older` | works; features above `api` are hidden; offer the server update |
| the server sends no `api_min` | treat `api_min = api` | (servers from before 1.0.0) |
| the server sends `api_min`, 0 included | taken as given: only a missing one means `api_min = api` | |
| the server sends no `api`, or `api` ≤ 0 | no comparison | nothing: no level is 0 or below |

While the result is `app-too-old` or `server-too-old`, an app (the desktop, and Android once it compares ranges) asks `/whoami` before anything else, sends nothing but `/whoami`, `/health` and `/server/…` and opens no event stream, asks `/whoami` again every 30 s and when it comes back to the front, and loads everything again once a changed answer fits; an event stream refused with 426 while `/whoami` says the two fit waits for that answer to change ([client contract](client-contract.md#health-whoami-and-versions)).

### swbctl

`swbctl` speaks `C = core.APIVersion` and needs `C_min = core.APIMin` of the server it was built with. It sends `Switchboard-Client-Api: C` on every request, the event streams included. It reads the levels from the first answer's `Switchboard-Api` header. Against a server without the header, it uses `/health`'s `api`, with `api_min = api` (a present `api_min` as given; an `api` of 0 or below, in either, is no level: nothing is compared). Before a first request that changes something, it asks `/health` first, so nothing is changed on a server it can't work with.

| Case | What swbctl does |
|---|---|
| too old (426) | prints the server's text and `run: swbctl self-update`; exit 1 |
| the server is too old | `this server (1.0.0, level 2) is older than swbctl needs (3): swbctl server update`; exit 1 |
| inside the range, another level | silent on success; on a 404 or 400, one stderr line: `(the server is newer than this swbctl: it speaks level 3, this swbctl 2; swbctl self-update brings them together)` (or older, naming `swbctl server update`) |

`swbctl self-update` and `swbctl server update` put a signed release in place of swbctl or of the server ([Update the server and app](../how-to/update.md)).

## Every pair

| Pair | Compared | Checked where | Mismatch, each way, and the fix |
|---|---|---|---|
| **Desktop ↔ server** | the `api` range (`Backend::compareApi`: the app speaks `C = 5`, works with servers from `C_min = 1`; it sends `Switchboard-Client-Api: 5` on every request and the stream, and a 426 makes it ask `/whoami` again; `/whoami` goes first, and while blocked only `/whoami`, `/health` and the server's update (`/server/…`) are sent, `/whoami` every 30 s and on focus, and a changed answer reloads everything); for the update offer only, the server's build version against the release of swbctl the app pins (`swbctl.lock`), by SemVer order | the app, on loading the server | `app-too-old`: blocking (the window covered), update the app. `server-too-old`: blocking, with **Update server** only when the app could offer the update anyway (`canUpdateServer`: the server runs a release below the pin and is `updatable`, neither the server's version nor the pin is a development build, the server's version can be ordered (not `0.1.0.r…`), and the pin has hashes); else "update it on its computer". A server release below the pin: **Update server** in Settings → Server and the sidebar's banner ("installed there by a package" when not `updatable`). A server from before the releases (`0.1.0.r…`): "update it once on its computer" (no button: the app can't upload to it). `app-older`: a muted line in Settings → Server. A server at or above the pin with fitting levels: nothing (no downgrade is offered). A `dev` version on either side, an unorderable one, or a pin without hashes: no offer. |
| **swbctl ↔ server** | the `api` range | `internal/cli/client.go`, and the server's 426 | the table above |
| **Android ↔ server** | the `api` range (`SERVER_API`, `SERVER_API_MIN`), since 1.0.0 | on connect, from `/whoami` | the same four results and wording as the desktop, and the same rules while blocked (only `/whoami`, `/health` and `/server/…`); fix: update from Play, or update the server from the desktop or swbctl. Android never reads build versions. |
| **Server ↔ machines** | `core.Version` (runner, images, `protocol`) and the build, both by **equality** | the machine's hello (`internal/core/machineapi.go`) | any difference, older or newer: 409, and the machine downloads the control plane's `swbctl` (`GET /machine/v1/binary`), checks it runs, renames it over its own and re-execs `swbctl machine serve` (the control plane is the truth, so this may be a downgrade). A machine on another CPU is served the control plane's own release for that CPU, which the control plane downloads from GitHub and verifies (`internal/core/machinerelease.go`); until that is there, one with the same `core.Version` and an older build is accepted, then told to say hello again (its poll gets 409). A control plane that isn't a release has none to serve: there only `core.Version` must match, and when it doesn't, `GET /api/v1/machines` marks the machine `outdated` with `self_update: false` and a `reason`: show "outdated: update it by hand". |
| **Server ↔ runner and images** | none needed: they're embedded; `core.Version` names `<data>/assets/<Version>` | `core.WriteAssets`; an older runner is restarted | can't mismatch in a release; `-repo` (development) is the only way to diverge |
| **swbctl ↔ the server it sets up** | the same build, by construction | `setup-host.sh`: `swbctl version --compare` | a newer server already there is kept, and the step says so |
| **An uploaded update ↔ server** | the version asked for = the version uploaded; on a release server, also a release manifest signed by a built-in key that lists the upload's SHA-256 for its CPU (a development server takes any) | the server's updater (`release.CheckUpdate`, before the upload is run) | refused with the reason; the old server keeps running. An upload named `switchboardd` or `sbctl` (an app from before the single binary): "this app is older than the server: update the app" |

## Rules for raising a level

- **`api` +1** whenever a client could need to know: a breaking change, and a feature a client must know about before it can ask (an endpoint it can't discover). A feature the server advertises in an answer every client already reads (a field such as `/whoami`'s `feed`, machines' `capability`) is additive: the client gates on that field and the level stays. Additive raises are free once every client compares ranges, because old clients stay inside the range.
- **Only once every client compares ranges:** `api` may not exceed a client's `released_api` in `compat.json` until that client has a `range_since` (an app comparing by equality would say "This app is older than the server"). Both apps have one (1.0.0); a new client starts without. The contract test enforces it.
- **`api_min`** rises to the level that removed, renamed or changed the meaning of something, and only once released versions of both apps speak that level (the Play rollout included). The contract test refuses an `api_min` above any client's `released_api`.
- **`protocol`**: when the control plane and its machines stop understanding each other. An additive field raises nothing: the machine poll's `busy` (the chats whose turn is in progress, which a machine reports so the server can restore a chat's state when it re-reports after a drop-out) is one — a machine that doesn't send it is read as "unknown" and the server falls back, so old and new machines and the control plane still understand each other and `protocol` stays. **Protocol 6** (machine token rotation) is the exception that does raise: a machine token now has a life (90 days) and a rotate-only grace, `hello` carries `rotate_required`, and `POST /machine/v1/token/rotate` exists. A machine on 5 doesn't send `rotate_required` and can't rotate, so the control plane stops understanding it once its token's life runs out — the two understand each other only while the token is fresh, which the bump's self-update (every machine follows its control plane's build) closes at once. **Protocol 7** (Claude Code for a Claude subscription) raises as well: a start carries `claude` and `claude_model` and its answer `image_id`. A machine on 6 would read the start and drop the two fields, so it would start the chat without Claude Code and a subscription model's chat would fail inside the container instead of being refused; a machine on another CPU, which can't update itself, would pass a check by `core.Version` alone. Raising it makes such a machine `outdated` instead. **Protocol 8** (the `device` command's `or_api`, `or_profile` and `keep`) raises for the same reason: a machine on 7 would drop them, start a device in the server's default version and shape instead of the project's, and make a stopped one afresh, its apps and data gone.
- **`setup_schema`**: when an existing event of `swbctl setup --json` changes meaning. New events and fields are additive: a reader ignores what it doesn't know.
- The update endpoints (`/server/update*`) are operator endpoints, used by the desktop and swbctl only. Renaming them changes neither `api` nor `api_min`.
- **A level changes only with its `compat.json` row, in the same change**, together with the clients' own constants where they move with it (Android's `SERVER_API`, in a matching Android change).
- After each app release, `clients.<app>.released_api` in `compat.json` is set to the level it speaks, and `range_since` to its first version that compares ranges.

## compat.json

```json
{"api": 7, "api_min": 1, "protocol": 9, "setup_schema": 1,
 "levels": [{"api": 1, "since": "0.1.0", "what": "…"}, {"api": 2, "since": "0.1.0.r976", "what": "…"}, {"api": 3, "since": "1.19.0", "what": "…"}, {"api": 4, "since": "1.20.0", "what": "…"}, {"api": 5, "since": "1.23.0", "what": "…"}, {"api": 6, "since": "1.26.0", "what": "…"}, {"api": 7, "since": "1.32.0", "what": "…"}],
 "clients": {"desktop": {"released_api": 5, "range_since": "1.0.0"},
             "android": {"released_api": 5, "range_since": "1.0.0"}},
 "keys": {"health": ["api", "api_min", "mode", "ok", "time", "version"],
          "whoami": ["api", "api_min", "arch", "archived", "chat_usage", "chatgpt_plan", "export_training", "feed", "grok_plan", "log", "network", "operator", "operator_files", "operator_global", "pull_preview", "pull_review", "restartable", "security", "updatable", "update_one_confirm", "url", "usage_report", "version", "work", "work_all"]}}
```

| Field | Means |
|---|---|
| `api`, `api_min`, `protocol`, `setup_schema` | the levels; equal to the code's constants |
| `levels` | one row per `api` level, from 1: when it came (`since`, a build version) and what a client must handle (`what`); the last row is `api` |
| `clients.<app>.released_api` | the level the app's latest released version speaks |
| `clients.<app>.range_since` | the app's first version that compares ranges (`null`: not released yet) |
| `keys` | the exact keys of `/health` and `/whoami` |

`internal/api/contract_test.go` checks:

- the code's `APIVersion`, `APIMin`, `ProtocolVersion` and `SetupSchema` equal `compat.json`;
- the last `levels` row is `api`;
- `/health` and `/whoami` answer exactly the documented keys, with the header;
- every response carries `Switchboard-Api`;
- `api_min` ≤ every client's `released_api`, and `api` above a client's `released_api` only once that client has a `range_since` (these two stop a premature raise);
- a request with `Switchboard-Client-Api` below `api_min` gets the 426 and its text.
