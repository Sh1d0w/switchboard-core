---
title: REST API
description: Every HTTP endpoint the Switchboard control plane serves, with request bodies, responses, errors and the live event stream.
sidebar_position: 3
tags: [reference, api]
---

The control plane (`swbctl serve`) serves one HTTP API that the desktop app and `swbctl` both use: plain JSON over REST for commands, and one Server-Sent Events (SSE) stream for everything that happens. You can call it yourself with `curl` or any HTTP client. This page lists every route the server registers, grouped by area, with the fields exactly as the code encodes them. In the API a chat is called a "thread", so paths and fields say `thread` where this page says chat.

## Basics

### Base URL

The server listens on `127.0.0.1:7777` by default and refuses any other listen address: other devices reach it through `tailscale serve`, a listener bound to a mesh interface (`-listen-iface`), or an SSH tunnel (see [Choose the server's network](../how-to/networks.md)). All client routes live under `/api/v1/`. The examples below use:

```sh
SB=http://127.0.0.1:7777
```

The server's own idea of its address (the first `-public-url` flag, or `http://` plus the listen address) is what it returns in `whoami`, uses in GitHub redirects and machines' install command; every `-public-url` is an accepted `Origin`.

### API levels

<!-- source: internal/api/compat.go, internal/core/version.go -->

Every response carries `Switchboard-Api: <api_min>-<api>` (today `1-5`): the client API levels this server serves. A client says which level it speaks with `Switchboard-Client-Api: <level>` on its requests. A level below `api_min` is refused with `426 Upgrade Required` and `{"error": "this app is too old for this server (it speaks level N; the server needs M or newer): update the app"}`. `GET` or `HEAD` on `/api/v1/health` and `/api/v1/whoami` still answer such a client, so it can say which versions are involved, and the machines' routes (`/machine/…`) never answer 426 (machines are matched by protocol and build). The header is on every answer, the host check's 421 included. A request without the header is served (older apps, browsers, scripts); a value that isn't a whole number is ignored, as if absent. See [Versions and compatibility](versions.md).

<!-- source: internal/daemon/network.go; internal/api/network.go -->

### Device tokens, and the two guards

Since 2026-12-16 every `/api/v1/` caller is checked against the server's paired devices
(device auth): a caller presents its device token — `Authorization: Bearer sbd_…` — and the
routes that hand over the server or its secrets need an **Owner**-scope token, the most
sensitive a **confirm token** on top (`X-Switchboard-Confirm`; see
[Device auth](#device-auth)). Unpaired callers (no token) are refused with
`401 {"error": "pair_required"}`, a revoked device's token with
`401 {"error": "device_revoked"}`. There are still no accounts: a device is the whole identity. The server is reachable
from this computer or your tailnet or mesh alone, and agents can't reach it (their containers
have no network, and their proxy refuses local, tailnet and mesh addresses).

A web page open in your browser could still try to send the server requests. Two checks stop that:

| Check | Applies to | Refuses | Answer |
| --- | --- | --- | --- |
| Host check (`HostGuard`) | Every request, on every path | A `Host` header that isn't `localhost` or a public URL's host name; with today's flags only, also any IP address or a name ending in `.ts.net` pass; with the newer network flags only loopback addresses and the mesh listeners' current addresses do. `X-Forwarded-Host` and the like never count | `421 Misdirected Request`, plain text `unknown host` |
| Web page check (`guard`) | Requests under `/api/v1/` that change something (any method but `GET` and `HEAD`) | An `Origin` header that isn't one of the server's own public URLs (with the newer flags, or a mesh listener's `http://` address; `null` never is), or `Sec-Fetch-Site: cross-site` / `same-site` | `403`, JSON `{"error": "requests from web pages aren't accepted"}` |

Why both:

- **DNS rebinding.** A malicious site can point its own domain name at `127.0.0.1` (or the server's mesh address) and then talk to your server "as itself". The host check answers nothing to a name it doesn't know. IP addresses pass because a name can't be rebound to one.
- **Cross-site requests.** A page on another site can send a `POST` (it just can't read the answer). Browsers mark such requests with `Origin` or `Sec-Fetch-Site`, so the server refuses changes that carry those marks. Reads (`GET`) stay open, so a browser can follow a redirect back to the server, for example after connecting GitHub.

Tools like `curl` and `swbctl` send neither header, so they pass. The GitHub connect pages (`/connect/github/...`) and the machine routes (`/machine/...`) sit outside the web page check but inside the host check.

<!-- source: internal/api/api.go:659-664, internal/api/api.go:709-726, internal/api/machines.go:138-160 -->

### Device auth

The routes a device pairs, signs out and is managed with. The rules (scopes, the confirm
credential, the canonical target, the error codes) are the
[client contract's](client-contract.md#device-tokens-and-pairing); why they are what they are,
the [access decisions](../concepts/access-decisions.md#device-auth).

| Method | Path | Scope | What it does |
| --- | --- | --- | --- |
| `POST` | `/api/v1/auth/claim` | public | The first Owner device, with the bootstrap secret: `{secret, name, kind}` → `201 {device, token}` |
| `POST` | `/api/v1/auth/pair` | public | A device, with a pairing code: `{code, name, kind}` → `201 {device, token}` |
| `POST` | `/api/v1/auth/pair/code` | Owner (an Owner-scope code: + confirm) | A pairing code: `{scope, caps, minutes}` → `201 {code, scope, caps, expires_at}` |
| `GET` | `/api/v1/auth/devices` | Owner | The devices not revoked, newest first: `[{id, name, kind, scope, caps, created, last_seen, revoked_at}]` |
| `PATCH` | `/api/v1/auth/devices/{id}` | Owner (promoting, or demoting another Owner: + confirm) | `{name?, scope?, caps?}` → the device; `409 last_owner` for the last Owner's scope |
| `POST` | `/api/v1/auth/devices/{id}/revoke` | Device for its own id (signing out), Owner for another's (another Owner: + confirm) | → `{ok: true}`; `409 last_owner` for the last Owner |
| `POST` | `/api/v1/auth/confirm` | public (an Owner device, or `secret`) | A confirm token: `{purpose, method, path, body_sha256, secret?}` → `201 {confirmation_id, token, expires_at}` |
| `GET` | `/api/v1/auth/confirmations` | Owner | The cards, newest first (at most 100) |
| `POST` | `/api/v1/auth/confirmations` | Owner | Raise a card for a guarded request: `{purpose, method, path, body_sha256}` → `201 {confirmation_id}` |
| `GET` | `/api/v1/auth/confirmations/{id}` | Owner | One card, to poll while it waits: `{id, device_id, purpose, method, path, body_sha256, status, expires_at, answered_by, answered_at, created}` |
| `POST` | `/api/v1/auth/confirmations/{id}/answer` | Owner (another device than the one that raised it) | `{approve}` → `{ok: true}` |
| `DELETE` | `/api/v1/auth/confirmations/{id}` | Owner (the device that raised or issued it) | Cancel a `pending` or `issued` card (an issued card's token dies with it) |
| `POST` | `/api/v1/auth/enforce` | Owner | Kept for older apps: the server is `enforced` (it is already, once claimed) |
| `GET` | `/api/v1/auth/audit` | Owner | The last 200 auth events |

A card's `status` is `pending` (waiting for another Owner device), `issued` (a confirm token's
record: nothing to answer), `approved`, `denied`, `expired`, `cancelled` or `used` (its request
ran). Errors with a fixed `error` string a client acts on: `pair_required` (401),
`device_revoked` (401), `confirm_required` (409), `confirm_pending` (409, with
`confirmation_id`) and `last_owner` (409); each comes with a `detail` to show.

<!-- source: internal/api/auth.go (deviceAuth, authorize, deviceAdminRoutes, confirmRoutes); internal/api/scope.go -->

### Requests and errors

- Request bodies are JSON, read up to 4 MB. An empty body counts as `{}`. A body that isn't valid JSON gets `400` with `invalid JSON: ...`.
- Responses are JSON (`Content-Type: application/json`), except blobs, the stream, and the GitHub connect pages.
- JSON responses under `/api/v1/` are gzip-compressed (`Content-Encoding: gzip`, `Vary: Accept-Encoding`) when the request's `Accept-Encoding` allows gzip. The stream, blobs and pages never are. `curl --compressed`, Go's and Qt's HTTP clients unpack it themselves.
- Lists come back as `[]` rather than `null` for most routes.
- Routes that just do something answer `{"ok": true}`.
- Times are Unix milliseconds unless a field says otherwise.

Every error is a JSON object with one `error` string:

```json
{"error": "kind must be chat or orchestrator"}
```

The status code is:

| Status | When |
| --- | --- |
| `404` | The thing named in the path doesn't exist |
| `409` | A version conflict (an artifact edited from an older version, an inbox item or an Operator proposal already answered) |
| `429` | Operator has used its daily tokens (a message to it; the error says so) |
| `400` | Any other error, including validation failures and errors from Docker, git or a provider |

A few routes use other codes; they're listed with the route. A path that doesn't exist, or a method a path doesn't take, gets Go's standard plain-text `404` or `405`.

<!-- source: internal/api/api.go:37-50, internal/api/api.go:1082-1109, internal/store/store.go:22-23 -->

## Server and health

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/whoami` | The server's build, whether it can update itself, and its network (read-only) |
| `GET` | `/api/v1/health` | A liveness check |
| `GET` | `/api/v1/log?lines=&grep=&before=` | The server's own recent log, masked and scrubbed: `{lines, more}` |

`GET /api/v1/whoami` answers:

```json
{"version": "<build>", "api": 6, "api_min": 1, "arch": "amd64", "updatable": true, "restartable": true, "feed": true, "work": true, "log": true, "operator": true, "operator_global": true, "operator_files": true, "url": "http://127.0.0.1:7777",
 "security": {"mode": "enforced", "claimed": true, "grace_until": 0, "grace_expired": false, "claim_available": false},
 "network": {"kind": "local", "primary": "http://127.0.0.1:7777", "urls": ["http://127.0.0.1:7777"], "machines": false, "machine_os": ["linux", "darwin"],
             "listeners": [{"kind": "loopback", "addresses": ["127.0.0.1:7777"], "up": true}]}}
```

`security` says the server's device auth state: `mode` (`none` — a server that doesn't check
devices — `locked`: no Owner yet, or `enforced`), `claimed` (an Owner device exists),
`grace_until` and `grace_expired` (always `0` and `false`: kept for older apps) and
`claim_available` (a server with no Owner yet can be claimed with its bootstrap secret).
For a paired caller it also names the caller's own device: `device` (`{id, name, scope, caps}`,
as the server has it now; absent for an unpaired caller).
**`network` is trimmed for unpaired callers**: a client that isn't paired yet sees `security`
and little else until it pairs.

`network` says how the server is reached: its kind (the `-network` label, or inferred), its public URLs (the main one first), whether other computers can join as machines, the systems those may have (`machine_os`), and each listener (a mesh one with `interface`, `port`, `addresses`, the `sources` it accepts, `up` and an `error` when it's down). It's read-only: the network changes only from the server's shell. See the [client contract](client-contract.md#health-whoami-and-versions).

`updatable` is true when the server can restart itself and may write the folder its binary is in. A server installed by a package can't replace its own binary, so it reports `false`. `restartable` is true when it can restart itself at all.

`GET /api/v1/health` answers `{"ok": true, "mode": "local", "version": "...", "api": 6, "api_min": 1, "time": "<RFC 3339 time, UTC>"}`.

`api` is the client API level this server speaks, `api_min` the oldest it still serves (the same two numbers as the `Switchboard-Api` header).

`feed`, `work` and `log` say the server has [the feed](#the-feed), [Work cards](#work-cards) and its own log (below): all are additive, so no API level marks them, and a server that doesn't say one hasn't it.

### The server's log

`GET /api/v1/log` answers the last lines `swbctl serve` logged (the journal's lines, kept in memory: about 2 MB, so the last few thousand), oldest first:

```json
{"lines": [{"seq": 4180, "ts": 1765790805123, "text": "project pj_…: image built on box"}], "more": true}
```

- `seq` goes up by one a line, across the server's life (it starts again at 1 on a restart); `ts` is when the line was logged (Unix ms). A message of several lines is that many lines, each with its own `seq`; a line over 8 KB is cut, with `…`.
- `lines` is how many to answer: 300 when left out, at most 2000 (more is taken as 2000); 0, a negative number or not a number is a `400`.
- `grep` keeps the lines that contain it, in any case (plain text, not a pattern).
- `before` answers the lines older than that `seq`: pass the first line's `seq` back for the page before it. `more` is true while older lines (that match `grep`) are kept.

Every line is cleaned before it is kept, never as it is read: every project's secrets and every credential the server holds (provider keys, connection tokens, connected tools' sign-ins, the backup's keys) are masked as `•••`, and what looks like a secret nobody registered (a private key, a token with a vendor's prefix, a password in a URL or an assignment, a long random string) is scrubbed the same way (core's `ScrubSecrets`). Lines logged while the server starts wait until it has read its credentials, and are cleaned the same way. A secret that is removed or replaced stays masked here for ten more minutes (a line logged just before is cleaned just after). While the credentials can't be read (the database fails), lines are masked with the ones read last, or withheld when none were. A message over 512 KB is cut at a line's end, and says so. The log is in memory only: a restart starts it empty (the journal keeps it: `journalctl --user -u switchboard`). Like every other read it is open to whatever can reach the API ([access decisions](../concepts/access-decisions.md)).

```sh
curl -s "$SB/api/v1/log?lines=100&grep=image"
```

<!-- source: internal/api/api.go (whoami, health), internal/api/network.go (Summary), internal/api/update.go (info), internal/api/log.go, internal/logring/logring.go, internal/core/scrub.go -->

## Providers and models

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/providers` | List providers |
| `POST` | `/api/v1/providers` | Add a provider and list its models |
| `DELETE` | `/api/v1/providers/{id}` | Remove a provider |
| `POST` | `/api/v1/providers/{id}/refresh` | List the provider's models again; answers the models |
| `PATCH` | `/api/v1/providers/{id}` | Rename it, set its service tier (OpenRouter) or replace its key (a key: + confirm): any of `{"name", "service_tier", "api_key"}` |
| `GET` | `/api/v1/providers/{id}/catalog` | OpenRouter: its whole catalog (`?fresh=1` reloads it) |
| `PUT` | `/api/v1/providers/{id}/models` | OpenRouter: the catalog models to use, `{"enabled": [ids]}` |
| `GET` | `/api/v1/providers/{id}/account` | OpenRouter: the key's label, spend and limit |
| `POST` | `/api/v1/openrouter/auth` | Start connecting an OpenRouter account |
| `DELETE` | `/api/v1/openrouter/auth/{state}` | Forget a sign-in the user gave up on |
| `POST` | `/api/v1/openrouter/connect` | Finish it: exchange the code for the key |
| `POST` | `/api/v1/chatgpt-plan/auth` | Start signing in with ChatGPT |
| `DELETE` | `/api/v1/chatgpt-plan/auth/{state}` | Forget a sign-in the user gave up on; `?declined=true` when OpenAI's page answered `access_denied` |
| `POST` | `/api/v1/chatgpt-plan/connect` | Finish it (+ confirm) |
| `PUT` | `/api/v1/chatgpt-plan/consent` | What the plan may be used for |
| `GET` | `/api/v1/models/resolve` | What a model name resolves to (`?q=`, optional `prefer=` provider id) |
| `GET` | `/api/v1/models` | All known models (`?fresh=1` also asks the vendors for new ones) |
| `PATCH` | `/api/v1/models/{id...}` | Set a model's prices, context size and display name |
| `POST` | `/api/v1/models/test` | Check that a model answers |

A **provider** is `{id, name, kind, base_url, has_key, created, service_tier, key_set, expires}`. The API key is never returned; `has_key` says whether one is set, `key_set` when it was saved (ms: made or replaced), and `expires` (left out for kinds whose keys don't run out) when it runs out: a `claude-subscription` token a year after it was saved. `name` is unique among providers, whatever the case (a server that had two with the same name renamed the later ones "Name (2)", "Name (3)"… once, by creation order). `service_tier` is OpenRouter's tier sent with every request of the provider (`""` for the others, and for OpenRouter's own default).

`POST /api/v1/providers` takes `{"name", "kind", "base_url", "api_key"}`:

- `name` is required: 1 to 60 characters after trimming, one line, no backticks, and not the name of another provider in any case (`409` "a connection named "X" already exists").
- `kind` is `openai-compatible` (the default), `anthropic`, `openai`, `google`, `openrouter` or `claude-subscription` (servers before 1.10 answer `400` "unknown provider kind" for it).
- `base_url` must be `http` or `https`. You can leave it out for the vendor kinds, which then use the vendor's own URL. For those kinds it must end in `/v1` (`/v1beta` for Google), and `api_key` is required. OpenRouter's address is fixed: any other `base_url` is refused, and its key is checked with OpenRouter (`GET /key`) before it's saved. An OpenRouter provider starts with no models: choose them with `PUT …/models`. A `claude-subscription`'s address is fixed too (`https://api.anthropic.com/v1`), and its `api_key` is the token `claude setup-token` prints (`sk-ant-oat01-…`, checked by its form only: no call is made with it); its models are those of the pinned Claude Code, and adding one starts the server's download of Claude Code. See [Use your Claude subscription](../how-to/claude-subscription.md).

It answers `201` with `{"provider": {...}, "models": [...]}`. If the provider was saved but its models couldn't be listed, the answer also has a `warning`.

A **model** is `{id, provider_id, name, caps, tested, untested, testing}` (the last two only when true). Its `id` is `<provider id>/<model name>`, which contains a slash: that's why the `PATCH` path ends in `{id...}`. `caps` may hold `tools`, `vision`, `context`, `reasoning`, `note`, `price_in`, `price_out`, `price_cached`, `context_user`, `label`, `label_user`, `priced` and `efforts` (each left out when unset), and always has `default_effort` (`""` when unknown). `efforts` are the reasoning effort levels the model takes, low to high (a subset of `minimal`, `low`, `medium`, `high`, `xhigh`, `max`; absent: no effort choice), from Anthropic's model list (`capabilities.effort`) and OpenRouter's catalog (`reasoning.supported_efforts`), and `low`, `medium`, `high` for a self-hosted (`openai-compatible`) model whose capability test saw reasoning (`reasoning` true); `default_effort` is the vendor's default (OpenRouter says it; Anthropic's list doesn't, so it's `""` there).

`PATCH /api/v1/models/{id...}` takes any of `price_in`, `price_out`, `price_cached` (USD per million tokens, 0 to 10000), `context` (4096 to 10,000,000 tokens, or 0 to use what the endpoint reports) and `label`. Everything is checked before anything is saved. Changing the context size reloads running chats on that provider. A change sends the transient `models` event, `{provider_id}`; the answer is `{"ok": true}` (list the models again for the model as it is now).

`label` is the model's display name, the user's own: at most 60 characters after trimming, one line of plain text (no line breaks, tabs, backticks, control or invisible characters: `400` "a display name is one line of plain text, without backticks, control or invisible characters", or "a display name is at most 60 characters (this one has N)"); `""` clears it. It is kept as `caps.label_user` and survives every refresh of the provider's models, and `caps.label` is the name to show: the user's when there is one, else the vendor's (OpenRouter's catalog, Anthropic's list; a Claude subscription's models get the same names from the server). `@` mentions and the coordinator's list of models name a model by it; the pickers and a chat's model chip shorten it (see [Model picker](client-contract.md#model-picker)).

`POST /api/v1/models/test` takes `{"id": "<model id>"}` and answers the updated model, with the result in `caps.note` (a Claude subscription's models can't be tested: `400`, as they answer agents only). A test of the model already running (the server's own) is joined, not run twice. A failed call (a timeout, a 5xx, an unreachable endpoint) is an error that saves nothing. When the result changes what chats are told, the provider's running chats reload.

`GET /api/v1/models?fresh=1` answers the stored models at once, like the plain route, and has the server ask each provider for its list again in the background, at most once in 10 minutes each (a listing that failed counts). New models are added and what the vendor says of known ones is updated; one the vendor left out stays until `POST …/refresh`. A `models` event follows when something changed. OpenRouter (you choose its models) and a Claude subscription (its models are the pinned Claude Code's) aren't asked. From a paired device that isn't an Owner it is the plain route. Older servers ignore `fresh`.

A model also carries `untested` (`true` for a self-hosted model whose capability test hasn't run: its chats are text-only until it has; left out otherwise) and `testing` (`true` while its test runs; left out otherwise). The server tests untested models in the background. A test beginning or ending sends the transient `models` event, `{provider_id}`.

`PATCH /api/v1/providers/{id}` takes any of `{"name", "service_tier", "api_key"}`, at least one; all are checked before any is applied:

- `name`: as for a new provider (`400` for an empty, too long or multi-line name, `409` for a taken one).
- `service_tier`: OpenRouter providers only (`400` for any other kind): `""` (OpenRouter's own or the workspace's default: nothing is sent), `"default"`, `"flex"` (cheaper, may be slower or refused when OpenRouter is busy) or `"priority"` (faster, costs more; falls back to the default endpoints). Anything else is `400`. The gateway adds it to each of the provider's chat completions; agents can't choose it (a request that names `service_tier` itself is refused). A request OpenRouter refuses with `403` while a tier was sent puts a `warning` in the chat (naming the tier as the cause only when OpenRouter's error mentions it). Anthropic requests that name `service_tier` or `speed` are refused too: those are not the agent's to set.
- `api_key`: for a vendor kind the provider must be at the vendor's own address (the key goes nowhere else); an OpenRouter key is checked first, a Claude subscription's must be a setup-token (`key_set` and `expires` start again); the models are listed again.

It answers `{"provider", "models"}` and sends the transient `provider` event.

**OpenRouter.** `GET …/catalog` answers `[{id, name, description, context, price_in, price_out, price_cached, variable_price, tools, vision, reasoning, efforts, default_effort, created, usable, reason, enabled}]` (`efforts` low to high, `[]` when OpenRouter lists none; `default_effort` left out when unknown) (prices in USD per million tokens; `usable` is false, with a `reason`, for models without tool calling, batch-only ones and ones that don't write text). `PUT …/models` refuses unknown or unusable ids and turning off a model still in use (a project's default or fallback, a chat that isn't archived), and answers the provider's models; `caps.label` is OpenRouter's name and `caps.priced` marks prices that follow OpenRouter. `GET …/account` answers `{label, usage, limit, limit_remaining, free_tier}`.

Connecting an account (OAuth with PKCE): the client listens on `http://localhost:<port>` (loopback only) and calls `POST /api/v1/openrouter/auth` with `{"callback_url": "http://localhost:<port>/callback"}` (or `127.0.0.1`, port 1024 or above). The server keeps a verifier under a one-time nonce (10 minutes; the oldest of 16 is dropped) and answers `{"url", "state", "callback_url"}`: `state` is the nonce and `callback_url` is `…/callback/<nonce>`. The client opens `url` (only if it's on `openrouter.ai`) and waits for a `GET` on that exact path; its `code` goes to `POST /api/v1/openrouter/connect` with `{"state", "code", "provider_id"?, "name"?}`, which answers `201 {"provider", "models"}` (with `provider_id`, it replaces that OpenRouter provider's key). A sign-in the user gives up on is dropped with `DELETE /api/v1/openrouter/auth/{state}`.

**ChatGPT plan** (`/whoami` says `"chatgpt_plan": true`). The client listens on `http://127.0.0.1:<port>/callback` (not `localhost`; port 1024 or above) and calls `POST /api/v1/chatgpt-plan/auth` with `{"callback", "other_account"?}` (`other_account`: sign in with another account than the last). It answers `{"url", "state"}`: open `url` only on `auth.openai.com` (or on loopback, a development stand-in) and match the browser's return by its `state` parameter, within 10 minutes. Pass every parameter it brought to `POST /api/v1/chatgpt-plan/connect`: `{"state", "code", "client_id", "iss", "error"}`, or `{"state", "redirect"}` with the whole address (for `error=access_denied`, `DELETE /api/v1/chatgpt-plan/auth/{state}?declined=true` does without a confirmation; the next sign-in then shows OpenAI's consent page again). It answers `201 {"provider", "models", "warning"?}`; the server exchanges the code and never sends a token. A `202 {"url", "state"}` means OpenAI refused the code: send the browser to that `url` (OpenAI's page then says what is wrong) and wait for it again, at the same callback, with the new `state`. This happens once at most, so say "connected" only on the `201`. Signing in again reconnects the same provider, also after disconnecting: its id stays the same.

The provider has `chatgpt_plan`: `{account, state, state_detail, last_limit_at, consent, automations, usage_url}`; `state` is `ok`, `limit` (OpenAI refused the last request for one) or `reconnect` (sign in again; `state_detail` says why). `PUT /api/v1/chatgpt-plan/consent` takes `{"use": true}`, before which no chat may use the plan, and `{"automations": true|false}`, and answers the provider. `use` can't be taken back but by disconnecting: `DELETE /providers/{id}`, which ends the sign-in at OpenAI and answers a `warning` when OpenAI didn't confirm it. `POST /providers` and a new `api_key` are refused for this kind.

`GET /api/v1/models/resolve?q=opus%205.5` answers the model a name resolves to by the rules of `spawn_agent` (see [Choose a model for an agent](../how-to/agent-model.md)), or `400` with the candidates.

```sh
curl -s -X POST $SB/api/v1/providers \
  -d '{"name": "Anthropic", "kind": "anthropic", "api_key": "sk-ant-..."}'
```

<!-- source: internal/api/api.go:62-260, internal/api/api.go:855-890, internal/core/openrouter.go:245-600, internal/core/modelres.go:128-345, internal/core/kinds.go:35-58, internal/core/kinds.go:102-125, internal/store/store.go:210-256 -->

## Projects

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/projects` | List projects |
| `POST` | `/api/v1/projects` | Create a project (and its main chat) |
| `GET` | `/api/v1/projects/{id}` | A project, the names of its secrets and its registry logins' hosts |
| `PATCH` | `/api/v1/projects/{id}` | Change a project's settings (+ confirm, unless only its models, efforts or stage agents change) |
| `DELETE` | `/api/v1/projects/{id}` | Delete a project and everything it made |
| `POST` | `/api/v1/projects/{id}/build` | Build the project's container image |
| `POST` | `/api/v1/projects/{id}/main` | The project's main chat (its coordinator), created if missing |

A **project** has these fields:

| Field | Meaning |
| --- | --- |
| `id`, `name`, `created` | Identity. `name` is required. |
| `repos` | A list of `{name, url, branch, conn}`. `conn` is the git connection that grants access. |
| `bootstrap` | Script that builds the project's image |
| `start_hook` | Script run when a chat's container starts |
| `env` | Plain environment variables (names: letters, digits and `_`, not starting with a digit) |
| `default_model` | Model id for new chats |
| `default_agent_model` | Model agents start on unless one is named (`""`: the model of the chat that starts them); a model that can't use tools is refused |
| `default_agent_effort` | The reasoning effort of agents on `default_agent_model`, a level it takes (`""`: none of their own). Refused: a level it doesn't take, or an effort without an agent model. Setting `default_agent_model` alone keeps it when the new model takes it, else clears it (API level 4) |
| `fallback_model` | Model chats switch to when their provider keeps limiting requests (`""`: wait) |
| `stages` | Its [stage agents](../concepts/stage-agents.md): `{"planner": {"model", "effort"}, "advisor": {…}, "tester": {…}, "reviewer": {…}}`, always all four (`"model": ""`: none; `"effort": ""`: the default). A write may name some of them: one left out stays, one given is replaced whole (`model` required), `null` clears it. Refused: an unknown stage or model, an effort the model doesn't take, and for any but the advisor a model that can't run agents (API level 3) |
| `advisor` | The advisor stage's model alone, for clients before level 3: a model id, or `"off"` for none (`""` clears it too). Setting it keeps the stage's effort when the new model takes it; ignored when `stages` has `advisor` |
| `default_effort` | The reasoning effort its chats use when they set none, for models that take that level (`""`: the model's default). Any of `minimal`, `low`, `medium`, `high`, `xhigh`, `max` |
| `network` | `open`, `restricted` or `none` |
| `allow` | For `restricted`: domains, `*.` wildcards or `@presets` |
| `permission` | `auto` (the container is the sandbox) or `ask` (commands and edits wait for you) |
| `machine_labels` | Chats run only on machines with all of these labels |
| `image`, `image_hash`, `build_status`, `build_log` | The built image (read only). `build_status`: `ready`, `building`, `failed` or `none` (not built) |
| `build_machine`, `build_machine_name`, `build_seconds` | Where the last build ran and how long it took (read only; absent before the first build that records them). `build_machine` is `local` for the server itself |
| `build_reason` | Why there's no build (read only): `no_machine` (with `build_status` `none`) when no machine was online to build the image; it's built when one comes back. `interrupted` (with `none`) when the server stopped during the build; it's built when a machine comes online, at the project's next chat start, or with Rebuild. Absent otherwise |

`POST /api/v1/projects` takes any of the settable fields above and answers `201` with the project. `network` defaults to `open`. Without `default_model`, the first model that can use tools is picked. Once there is a default model, the project's main chat is created too.

`PATCH /api/v1/projects/{id}` takes the same fields; only the ones you send change. It answers the updated project. Changing `bootstrap` rebuilds the image in the background (running chats keep their container; an idle one is restarted on the new image when it's next given work). Changing `permission` makes running chats switch after their current turn. Removing a repository from `repos` cleans its data on the save: its mirror is moved to the project's `removed/` folder (kept — a mirror may hold branches agents published but never pushed — and never mounted by a container; a mirror a running chat still holds waits for that chat), its upstream copy and push staging are deleted, and its recorded tips go with it. A chat that was already started keeps its own `/work` checkout until it is deleted or moved — but its `upstream` remote for the removed repository stops working as soon as the copy is deleted. Renaming a repository (the same URL under a new name) is a removal and a fresh add: the new name starts from the remote, without the old name's mirror history.

Both refuse repository URLs that carry credentials (connect GitHub or GitLab instead), invalid or duplicate repository names, unknown models, and repository URLs the [repository policy](#repository-policy) doesn't allow. `PATCH` checks only repositories that are new or whose URL changed, so a project with a flagged repository can still change its other settings.

`GET /api/v1/projects/{id}` answers `{"project": {...}, "secrets": [{"name", "scope"}], "registry_logins": [{"host", "username"}], "repo_problems": {"<repo name>": "<message>"}, "repo_mirrors": {"<repo name>": {"state", "message", "checked"}}, "mcp_hosts": [...], "mcp_reach": [{"host", "name"}]}`. Secret values are never returned. `repo_problems` lists the repositories the repository policy doesn't allow (empty `{}` when all pass); the project's chats won't start until each passes or changes. `repo_mirrors` is the server's shared copy of each repository as last checked: `state` is `ok`, `missing` or `damaged`, `message` what's wrong or what a repair did, `checked` when (Unix ms); a repository no agent has needed yet isn't listed. `POST /api/v1/projects/{id}/repos/{repo}/resync` checks one thoroughly, repairs it and answers with its new state when that's done, with `problems` (a list of messages, absent when there are none) for what went wrong beside it: the remote didn't answer, a machine's copy couldn't be repaired; which takes minutes for a large repository ([how](../concepts/branches-and-base.md#when-a-mirror-is-missing-or-damaged)). `mcp_hosts` and `mcp_reach` are the hosts of the [connected tool servers](#connected-tools-mcp-servers) the project's agents get (its own, those it switched on, and those on everywhere it didn't switch off; none for a project with no network), `mcp_reach` with each server's name, for the Network section's line "Also reachable through Switchboard: mcp.atlassian.com (Jira)".

### Repository policy

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/settings/repositories` | `{"local_folders": [...], "private_hosts": [...]}` |
| `PUT` | `/api/v1/settings/repositories` | Replace the lists given (one left out stays); answers both as saved |

`local_folders` are full paths to existing folders (not `/`, not the server's data directory); `private_hosts` are host names, IP addresses or `*.suffix` entries, lower-cased, with no scheme, port or path. `PUT` answers `400` with `error` for an entry that isn't, and saves nothing.

A repository URL passes when it is:

- a local path (`/path` or `file:///path`, no `..`) that resolves, symlinks followed, to inside a local folder;
- `https://host/...`, `ssh://[user@]host[:port]/...` or `[user@]host:path`, without `#`, `?`, `%` or `\`, where `host` is in `private_hosts`, or is a public host: not a loopback, private, link-local, CGNAT/tailnet or reserved address, nor `localhost`, a single-label name, a name whose last label is a number (`127.1`, `0x7f.0.0.1`) or a name under `.local`, `.localhost`, `.localdomain`, `.internal`, `.lan`, `.home`, `.home.arpa`, `.intranet`, `.corp` or `.private`, and every address it resolves to is public.

Errors read `repository <name>: <reason>`; when allowing a folder or host would let it in, they end with `This repository is outside the allowed folders / hosts: add it in Settings or change it.` A name that can't be resolved is accepted when saving (the clone checks it again and fails then).

<!-- source: internal/core/repopolicy.go, internal/api/api.go -->

`DELETE /api/v1/projects/{id}` answers `{"ok": true}` at once and deletes in the background: all chats, containers, repositories, memory, secrets, schedules and the image, here and on every machine. Apps hear of it through the `project_deleted` event.

`POST /api/v1/projects/{id}/build` answers `200` `{"status": "ready"}` when the image is already up to date, `202` `{"status": "building"}` when a build started, or `202` `{"status": "none", "reason": "no_machine"}` when no machine is online to build it (it's built when one comes back). Add `?force=1` to rebuild anyway (a new image: the project's Rebuild count goes up, so every machine builds it again). The build runs on one machine: one that ran the project before (the server itself counts when the project's chats ran there), else the pool machine with the most room, else the server itself when it is the only active machine. Build output arrives as `build_log` events, and the `build` events name the machine.

`POST /api/v1/projects/{id}/main` answers the main chat (a thread object) and warms it up, so the next message doesn't wait for a container. It fails if the project has no default model.

```sh
curl -s -X POST $SB/api/v1/projects -d '{
  "name": "website",
  "repos": [{"name": "site", "url": "https://github.com/you/site.git", "conn": "<connection id>"}],
  "network": "restricted",
  "allow": ["@npm", "@github"]
}'
```

<!-- source: internal/api/api.go:147-197, internal/api/api.go:649-658, internal/api/api.go:769-937, internal/store/store.go:427-455, internal/core/env.go:252-272 -->

## Secrets

| Method | Path | What it does |
| --- | --- | --- |
| `PUT` | `/api/v1/projects/{id}/secrets/{name}` | Set a secret |
| `DELETE` | `/api/v1/projects/{id}/secrets/{name}` | Remove a secret |

`PUT` takes `{"value": "...", "scope": "chat"}`. `scope` is `chat` (the default), `start` or `build`. The name follows the same rules as environment variable names. Both answer `{"ok": true}`.

```sh
curl -s -X PUT $SB/api/v1/projects/<project id>/secrets/NPM_TOKEN \
  -d '{"value": "npm_...", "scope": "build"}'
```

### Registry logins

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/projects/{id}/registry-logins` | The project's registry logins: `[{"host", "username"}]`, by host |
| `PUT` | `/api/v1/projects/{id}/registry-logins/{host}` | Set the login for a registry |
| `DELETE` | `/api/v1/projects/{id}/registry-logins/{host}` | Remove it (`{"ok": true}`; none is no error) |

A project's logins to container registries, for the machines' image cache
([Docker for agents](../how-to/docker-for-agents.md#registry-logins)). They're project secrets of
the scope `registry` that never reach a chat, and aren't in `secrets` (the secrets' routes refuse
them). `PUT` takes `{"username": "...", "password": "..."}` and answers `{"host", "username"}`,
the host as kept: lower case, without `:443`, Docker Hub's other names as `docker.io`. It's 400
for a host that isn't a registry's, an empty username (or one with a colon, a line break or
another control character, or over 256 characters), an empty password, one over 64 KiB, or a 65th
login; 404 for a project that isn't there. The username is kept without the spaces around it. The
password is never returned. Machines whose agent takes them say so in
`capability.docker.registry_logins`; only those that run their chats' Docker in VMs are sent any.

```sh
curl -s -X PUT $SB/api/v1/projects/<project id>/registry-logins/ghcr.io \
  -d '{"username": "my-bot", "password": "<a token with read:packages>"}'
```

<!-- source: internal/api/api.go:198-202, internal/api/api.go:939-963, internal/store/store.go:559-563 -->

## Chats and messages

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/threads` | All chats of all projects, with their undelivered-message counts |
| `GET` | `/api/v1/projects/{id}/threads` | One project's chats |
| `POST` | `/api/v1/projects/{id}/threads` | Start a chat, optionally with a first message |
| `GET` | `/api/v1/threads/{id}` | A chat, its to-do list and its live stats; `placement` (why it runs where it does) and, while it starts, `start` (the start's step, as the `start_phase` event) |
| `PATCH` | `/api/v1/threads/{id}` | Rename, switch model, set the reasoning effort, archive or bring back |
| `DELETE` | `/api/v1/threads/{id}` | Delete a chat and everything it made |
| `POST` | `/api/v1/threads/{id}/messages` | Send a message |
| `POST` | `/api/v1/threads/{id}/stop` | Stop a chat (`?tree=1`: and all its agents) |
| `POST` | `/api/v1/threads/{id}/end-consult` | End a consult agent: its runner and everything of it freed, its chat kept read-only ([Consult agents](../concepts/consult-agents.md)) |
| `POST` | `/api/v1/threads/{id}/compact` | Compact the agent's context now (the composer's `/compact`) |
| `POST` | `/api/v1/threads/{id}/clear` | Clear the agent's context: its next turn starts afresh (the composer's `/clear`) |
| `GET` | `/api/v1/threads/{id}/changes` | What the chat committed on its branch (review comments: see [Code review](#code-review)) |
| `GET` | `/api/v1/threads/{id}/mail` | The chat's stored messages and reports, received and sent, newest first, bodies left out (`?limit=` default 50 max 200, `?offset=` at most 100000): `[{id, thread_id, from_thread, kind, created, bytes, delivered, attachments?}]` (`bytes`: the stored body's size; `delivered`: 0 waiting, -2 in flight, -1 dropped, >0 delivered at ms) |
| `GET` | `/api/v1/threads/{id}/mail/{mail_id}` | One stored message in full: `{id, thread_id, from_thread, kind, created, bytes, lines, body, run_line?, attachments?}`, secret values masked (as in events); `?offset=&limit=` pages it like `switchboard_read_mail` (`offset`, `end`, `next_offset`; at most 32000 bytes and 1,500 lines a page). `bytes`, `lines` and the offsets refer to the masked text. Works for either side of the exchange and after the sender ended, was archived or its disk was freed |

A **thread** (chat) object:

| Field | Meaning |
| --- | --- |
| `id`, `project_id`, `parent_id` | `parent_id` is set for agents |
| `kind` | `orchestrator` (the main chat), `sub` (an agent) or `chat` |
| `role`, `title`, `model_id` | |
| `status` | `idle`, `starting`, `running`, `done`, `stopped` or `error` |
| `branch` | The chat's git branch |
| `session_id` | The agent's session |
| `created`, `updated` | |
| `archived` | Filed away |
| `machine_id` | Where its container runs (or last ran) |
| `done_by` | Who marked it done: `user` or an agent's chat id; empty when not done |
| `disk` | For an archived chat: `""`, `done:...`/`discard:...` (waiting for a turn to end), `kept` or `freed` |
| `pending` | Messages waiting to start the chat's turn, or in flight (filled in by the API); mail that waits for a turn something else starts (an agent's held mid-turn message, notes, relayed words) isn't counted |
| `effort` | The chat's reasoning effort, `""` when none is set (the project's `default_effort` then applies to models that take it, else the model's own default) |

`POST /api/v1/projects/{id}/threads` takes `{"title", "model_id", "kind", "text", "grant", "mentions"}`. `kind` is `chat` (the default) or `orchestrator`; agents (`sub`) are started by other chats, not through this route. `model_id` defaults to the project's default model. With `text`, the first message is sent at once, with `grant` and `mentions` (as for a message, below; checked before the chat is made, so a refused mention makes no chat; a plain chat whose first message mentions a model starts on it). It answers `201` with the thread.

`GET /api/v1/threads/{id}/mail` and `GET /api/v1/threads/{id}/mail/{mail_id}` are the user's recovery of stored mail (additive; no API level change): every agent message and report is kept whole in the mailbox. The agent's own recovery is `switchboard_read_mail`. See [Long messages and reports](agent-tools.md#switchboard_read_mail).

`GET /api/v1/threads/{id}` answers `{"thread": {...}, "todos": [...], "stats": {...}}`. `stats` is there only while the server has live numbers for the chat: `{model, context, limit, known, output, tps, ttft_ms, compactions, breakdown, compact_at, compact_kind}`. `breakdown` (omitted when the vendor reported no input) is where the context went, `{system, instructions, agent_tools, mcp_tools, conversation, tool_results, cached, new}`: the six categories are estimates scaled to add up to the step's input exactly (`context - output`), `cached` and `new` the vendor's exact cache split of that input. `compact_at` is the context at which the conversation restarts, and `compact_kind` how: `summary` (the agent summarises it) or `refresh` (the project's coordinator starts a fresh session, at `min(150,000, 60% of limit)`); both omitted when unknown. See the [client contract](client-contract.md#context-gauge).

`PATCH /api/v1/threads/{id}` takes any of `{"title": "...", "model_id": "...", "effort": "...", "archived": true}` and answers the updated thread. Switching model keeps the workspace; the agent restarts with a short handoff from the recent transcript. The chat's effort stays when the new model takes it and is cleared otherwise (the rate-limit fallback too). `effort` is a level of the chat's model's `caps.efforts`, or `""` to clear it; with `model_id` in the same request it's checked against the new model, before either changes, and applied after the switch. A change emits `effort` and `thread`, and takes effect with the next model request (it re-reads the conversation once: the vendor's prompt cache doesn't carry over). The gateway sets it on the agent's own steps (requests with tools: Anthropic `output_config.effort`, OpenRouter `reasoning.effort`, a self-hosted endpoint's chat completions the top-level `reasoning_effort`); with none chosen it takes out an effort the agent sent, so the model's default holds. Requests without tools (titles, summaries) are left as they are. Existing installs list Anthropic and OpenRouter models once at the first start with this version, so stored models get their `efforts`; stored self-hosted models that reason get theirs at the next start, from what is stored. Bringing a chat back (`"archived": false`) also clears its done mark.

`POST /api/v1/threads/{id}/messages` takes:

```json
{
  "text": "Fix the login bug and open a PR",
  "grant": {"push": true, "pr": true},
  "attachments": [{"sha": "<sha from the upload>", "name": "screenshot.png"}],
  "mentions": [{"model_id": "pv_1a2b/claude-opus-5-5", "text": "@Claude Opus 5.5 · Work"}],
  "client_id": "cv-lq2x9a-7f3k"
}
```

- `grant` gives the agent permission to push its branch (`push`) and open a pull request (`pr`). It lasts for the turn your message starts, and two hours at most; a message that waited longer than two hours before a turn took it carries no grant. A message sent to the main chat passes its grant on to agents the main chat starts or messages during that turn.
- `attachments` are files you uploaded to this chat first (see [Attachments](#attachments)).
- `mentions` are models picked with `@` in the composer: `model_id` and `text`, the token exactly as it is in `text`, starting with `@`. At most 10, `text` at most 120 characters; a model that's gone (or can't run an agent) is `400` "the mentioned model … is no longer available"; the same `text` for two models is `400`; a mention whose `text` isn't in the message any more is dropped. A mention without `text` (swbctl) has the server write the token, `@<label>` plus ` · <account>` when another account has a model with that label (the label cut to keep the token within 120 characters), and append it to the message. A token counts only where it ends as a word: not followed by a letter, digit or `_`, nor by `.`, `-`, `/` or `:` joined to one (`@Opus 5` isn't found in `@Opus 5.5`). Model ids must look like ids (`400` otherwise). In the **coordinator** (the project's main chat) each mention names the exact model and account to run that work on: the agent reads each token as `[model "<label>" on account "<account>", id "<model id>"]` and is told to pass the id as `spawn_agent`'s `model`. In **any other chat** a mention asks that model as a **consult agent** ([Consult agents](../concepts/consult-agents.md)): the chat keeps its model, a consult chat is made under it (`consult` event), and the agent reads `[consult agent on model "<label>", account "<account>"]` with Switchboard's note to hand it over; the chat's own model is only named (`[model "<label>" on account "<account>"]`); more than one model is `400` "mention one model: outside the coordinator, @ asks one model at a time"; in a consult that is already the third level (coordinator, agent, consult) it is `400` "… at most 3 levels …"; a chat on an offline machine is `400`. A message to an ended consult is `400`. (A new chat whose first message mentions a model still starts on it.) The transcript keeps the text as typed: `user_message` carries a `mentions` snapshot (see [Events](events.md)).
- Artifact links in `text`, `[Title](artifact:<id>)` (what the apps' `#` puts in), are noted for the agent: under your message it reads which of this project's artifacts you linked (id, kind, version) and that it reads them with `artifact_read`. Another project's artifacts and deleted ones aren't named; the transcript keeps the text as typed.
- A message with no text and no attachments is refused.
- `client_id` (optional, at most 64 characters, else `400`) is your own id for the message, so a retry after an answer that never came isn't posted twice: the same `client_id` in the same chat within 10 minutes of the first, with the same `text`, answers `{"ok": true, "duplicate": true}` and posts nothing; with another text it is `409` ("client_id was already used for another message") and posts nothing: an id names one message. A send with it still under way is waited for (as long as your request lasts); one that failed is forgotten, so its retry is posted. The server keeps these in memory, at most 4,096 (the oldest dropped first): after a restart the same id is posted again.
- Text that starts with `/name` runs the project's skill of that name (see [Skills](#skills)): the agent gets your message plus the skill's instructions, while the transcript keeps what you typed, and the `user_message` event carries `"skill": "name"`. A `/word` that names no skill is sent as typed.
- Sending a message brings an archived chat back and wakes a stopped one. If the chat is an agent, the main chat also gets a copy of your words (never the grant).

It answers `{"ok": true}`. The agent's reply arrives on the event stream.

`POST /api/v1/threads/{id}/stop` interrupts the chat, drops its queued messages, ends its grant and denies its waiting permission requests. With `?tree=1` it stops all its agents too.

`POST /api/v1/threads/{id}/compact` summarises the conversation now, the same compaction the agent does on its own as its context fills: the runner sends the agent (OpenCode) its built-in `/compact` command. It runs as a turn of its own: `run_started` and `run_finished` carry `"compact": true`, the chat is `running` meanwhile and goes back to the status it had (one Stop marks the chat `stopped` and drops waiting messages but doesn't cut it short, since OpenCode would finish a cancelled compaction at the start of the next turn, in place of the answer to that turn's message; a model switch waits for it too), and nothing else a turn does happens (no messages taken, no grant). A compaction that takes more than 10 minutes, or a **second Stop**, gives it up: `run_finished` has `stop_reason: "cancelled"`, an `error` says so, and the agent continues in a fresh session from a summary of the chat (as when a session can't be restored). The summary arrives as `assistant_text` and as `context_compacted`. A chat whose agent isn't running is started for it. It answers `202 {"after_turn": false}`, or `{"after_turn": true}` when the chat is at work: it compacts when the turn ends; asked twice, it compacts once. `409` when there's nothing to compact: the agent has no conversation yet, its context was just cleared or is being cleared, or the chat is done or archived.

`POST /api/v1/threads/{id}/clear` frees the agent's context: its next turn starts a fresh session with only its system prompt (role, project memory, skills index). The stored session and any handoff brief still waiting are dropped; the transcript stays, with a `context_cleared` event where the agent's context begins again (the apps show the chat from it on), and a later handoff brief (a model switch, a session that can't be restored) starts there. The chat's to-do list is emptied when the line is written: a `todo_update` with `items: []` comes just before `context_cleared` (none when the list was empty already), `GET /threads/{id}` then has `todos: []`, and the agent's instructions stop listing them. The branch, workspace, artifacts and memory don't change. The line is written when the agent's session was actually started afresh: when its runner says so (a chat at work clears when its turn ends: `after_turn`, as above), when a runner starts with no session to resume, or at once for a chat with no runtime at all. Until then the clear is pending, kept across a restart of the server: handoff briefs are empty (a model switch meanwhile hands nothing of the old conversation over), `/compact` is refused, and an adopted runner gets the clear again. A clear drops a `/compact` not run yet (it would summarise what's thrown away); asked twice, it clears once and writes one line. It answers `202 {"after_turn": ...}`. Neither is a message: nothing is sent to the agent, and a skill can't be named `compact` or `clear`.

`GET /api/v1/threads/{id}/changes` answers one entry per repository, compared with where the branch left the default branch: `{repo, branch, head, base, commits, files, truncated, error}`. Each file is `{path, added, removed, patch}` (`added` and `removed` are `-1` for binary files). A chat without a checkout answers `[]`.

`DELETE /api/v1/threads/{id}` answers `{"ok": true}` at once and deletes in the background: the chat and its agents, containers, workspaces, branches, transcripts, the artifacts they made and the attachments nothing else uses. Apps hear `thread_deleted`. The project's main chat can't be deleted on its own (`400`); it goes with its project.

```sh
# Send a message that may push and open a pull request
curl -s -X POST $SB/api/v1/threads/<thread id>/messages \
  -d '{"text": "Ship the fix: push your branch and open a PR.", "grant": {"push": true, "pr": true}}'
```

<!-- source: internal/api/api.go:169-179, internal/api/api.go:203-214, internal/api/api.go:329-344, internal/api/api.go:382-455, internal/api/api.go:477-479, internal/api/api.go:965-1007, internal/store/store.go:602-620, internal/store/store.go:1406-1430, internal/core/runtime.go:928-1030, internal/core/skills.go:598-625, internal/core/cleanup.go:194-205, internal/core/changes.go:13-30, internal/core/stats.go:13-21, internal/core/titles.go:101-118 -->

## Code review

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/threads/{id}/review` | The chat's review comments, drafts too, oldest first, each with its replies; `?limit=` (default and max 1000), `?offset=` |
| `POST` | `/api/v1/threads/{id}/review/comments` | Save a draft comment; answers `201` with it |
| `PATCH` | `/api/v1/threads/{id}/review/comments/{cid}` | `{body}`: edit a draft; or `{state}`: `resolved` / `open` a sent comment (one or the other) |
| `DELETE` | `/api/v1/threads/{id}/review/comments/{cid}` | Delete a draft (a sent comment can't be) |
| `DELETE` | `/api/v1/threads/{id}/review/comments` | Discard every draft; answers `{deleted}` |
| `POST` | `/api/v1/threads/{id}/review/comments/{cid}/replies` | Reply in a sent comment's thread, `{body, grant}`; sent to the agent; answers `201` with the reply |
| `POST` | `/api/v1/threads/{id}/review` | Send a review: `{body, grant, comments, drafts}`; answers `201` `{review_id, comments}` |

A **comment** is `{id, thread_id, review_id, repo, path, side, line_start, line_end, commit, snippet, body, state, outdated, created, updated, replies}`. `side` is `new` (the branch's lines) or `old` (the base's, for removed lines); lines are numbered in that side's file. `commit` is the branch tip the lines are numbered at (`head` in `GET …/changes`), `snippet` the code on those lines. `state` is `draft`, `open`, `replied` or `resolved`; `outdated` is set, for good, when the code changed or left the diff. A **reply** is `{id, comment_id, author, body, created}` with `author` `user` or `agent`. `GET` answers `{comments, total}`.

A new comment (`POST …/comments`, or each of `comments` in `POST …/review`) is `{repo, path, side, line_start, line_end, commit, snippet, body}`:

- `repo` must be one of the project's; `path` at most 512 bytes, no control characters, no leading `/`;
- `1 ≤ line_start ≤ line_end`, fewer than 500 lines; `commit` a full SHA;
- `snippet` at most 8 KB and required unless the comment is on one (blank) line; `body` required, at most 16 KB.

`POST …/review` sends the `comments` given at once, and with `drafts: true` every draft too, as one user message with `grant` (`{push, pr}`). `body` is the optional overall message (16 KB). At most 50 comments per review; at least one. Drafts are capped at 50 per chat, the agent's replies at 20 per comment. A chat without a branch of its own (no checkout yet, or a coordinator) answers `400` "this chat has no branch to review". A comment id from another chat is `404`.

`GET /api/v1/threads/{id}/changes` also gives each repository's `head` (the branch tip's full SHA), and re-anchors the chat's comments to it as it reads the diff (see [Review an agent's changes](../how-to/code-review.md)).

<!-- source: internal/api/review.go; internal/core/review.go:24-33, 61-305; internal/store/review.go; internal/core/changes.go:13-35 -->

## Attachments

| Method | Path | What it does |
| --- | --- | --- |
| `POST` | `/api/v1/threads/{id}/attachments` | Upload a file to send with a message |
| `DELETE` | `/api/v1/threads/{id}/attachments/{sha}` | Remove an uploaded file you didn't send |
| `GET` | `/api/v1/uploads/limits` | What the server takes: `{max_file, max_message, max_files, chunk}` in bytes (404 on a server older than chunked uploads) |
| `POST` | `/api/v1/threads/{id}/uploads` | Start a chunked upload: `{"name", "size"}` → `201 {id, name, size, offset, chunk}` |
| `PATCH` | `/api/v1/uploads/{id}?offset=` | Send the next bytes (raw body, at most 32 MB) → `{offset}` |
| `GET` | `/api/v1/uploads/{id}` | Where an upload stands, to resume it: `{id, name, size, offset}` |
| `POST` | `/api/v1/uploads/{id}/complete` | Finish it: `201` with the same answer as the single upload |
| `DELETE` | `/api/v1/uploads/{id}` | Cancel it (`204`, also for an unknown id) |
| `GET`, `PUT` | `/api/v1/settings/uploads` | The upload limits; `PUT {"max_file", "max_message"}` in bytes, each at least 20 MB and at most 1 PB, `max_message` at least `max_file` |

Upload the raw bytes as the request body, with the file's name in `?name=`. The type is sniffed from the bytes. It answers `201` with `{sha, name, mime, size}`: put that in the message's `attachments`. A PDF, Word or PowerPoint file also has `preview` (its preview is made from now on; see the `attachment_preview` event). Then send the message.

Limits: 20 MB per file in one request (a bigger one gets `413`), 10 files per message, and the server's `max_message` for all of them together (8 GB by default). Files uploaded and never sent are removed later on their own.

A larger file, up to the server's `max_file` (4 GB by default), goes in chunks: start the upload, `PATCH` it piece by piece at the offset the server gives, and complete it; after a dropped connection or a restart, `GET` it and go on from its `offset`. Every status and what a client does on it: [client contract, "Large files: chunked, resumable uploads"](client-contract.md#large-files-chunked-resumable-uploads). An upload untouched for 24 hours is forgotten.

```sh
id=$(curl -s -X POST "$SB/api/v1/threads/<thread id>/uploads" -d '{"name":"raw.mp4","size":1288490188}' | jq -r .id)
curl -s -X PATCH "$SB/api/v1/uploads/$id?offset=0" --data-binary @part-0   # 8 MB pieces, then the next offset
curl -s -X POST "$SB/api/v1/uploads/$id/complete"
```

```sh
curl -s -X POST "$SB/api/v1/threads/<thread id>/attachments?name=error.png" \
  --data-binary @error.png
```

<!-- source: internal/api/api.go:456-476, internal/core/attachments.go:25-35, internal/core/attachments.go:79-155 -->

## Done, archive and retention

| Method | Path | What it does |
| --- | --- | --- |
| `POST` | `/api/v1/threads/{id}/done` | Mark a chat done: archive it and its agents, free their disk |
| `POST` | `/api/v1/projects/{id}/archive/delete` | Delete archived chats |
| `GET` | `/api/v1/archived?project=<id>` | Archived chats (of every project without `project`) and what each still holds |
| `GET` | `/api/v1/settings/advisor` | For clients before level 3: always `{"model": ""}`. The server has no default advisor (see `stages` on a project) |
| `PUT` | `/api/v1/settings/advisor` | For clients before level 3: a model is refused (`400`), `""` accepted |
| `GET` | `/api/v1/settings/retention` | How long archived chats are kept |
| `PUT` | `/api/v1/settings/retention` | Change it |

`POST /api/v1/threads/{id}/done` answers `{"done": [...], "later": [...]}`: chat ids freed now, and ids freed once their current turn ends. It answers `409` when it can't be done now, for example while an agent is still working, or when a workspace holds unsaved work:

```json
{"error": "...", "uncommitted": [{"chat": "<id>", "repo": "app", "files": ["M app.go", "?? notes.txt"]}]}
```

Add `?discard=1` to free workspaces with unsaved work anyway (that work is lost). The main chat can't be marked done.

`POST /api/v1/projects/{id}/archive/delete` takes `{"ids": [...]}` or `{"older_than_days": 30}` (`0`: every archived chat; at most 36500). It answers at once with what goes and what stays (with the reason, such as an agent that is working or isn't archived), then deletes in the background:

```json
{"deleted": ["<id>"], "skipped": [{"id": "<id>", "reason": "...", "code": "unsaved"}]}
```

A chat stays when it, or an agent of it, holds work nothing else has. `"discard_work": true` deletes
such chats too. `code` is one of:

| `code` | The chat stays because | With `discard_work` |
| --- | --- | --- |
| `main` | it's the project's main chat | stays |
| `not_archived`, `working` | it, or an agent of it, isn't archived or is working | stays |
| `unsaved` | its workspace holds unsaved work | goes |
| `unmerged` | it committed work that isn't in the project base, its parent's branch or upstream | goes |
| `unknown` | its workspace wasn't checked yet, or its branch couldn't be read or compared (no Docker, say) | goes |
| `changed`, `gone`, `failed` | it changed since it was looked at, it's gone, or deleting it failed | |

Comparing branches takes git a few seconds a chat, so `unmerged`, `changed` and `failed` come only with
the `archive_deleted` event, never in the answer; `gone` only in the answer (an id that isn't a chat of
the project). `unknown` comes in either: the event has it when the branch couldn't be compared. A chat
another delete took meanwhile isn't in the event.

`GET /api/v1/archived` (`?project=<id>` for one project) lists the archived chats, the longest archived
first, each with the agents that are deleted along with it (never a project's main chat):

```json
{
  "chats": [
    {
      "id": "t5510aa93f1", "project_id": "pj_8c1e2a9b40", "parent_id": "t3f9a1c2b7d", "kind": "sub",
      "title": "Move orders to Postgres 17", "updated": 1787000000000, "agents": 1, "artifacts": 0,
      "pulls": [{"repo": "infra", "number": 142, "url": "https://github.com/acme/infra/pull/142", "state": "merged"}],
      "holds": {"state": "holds", "unsaved": false, "unmerged": ["infra"]}
    }
  ],
  "checking": 12,
  "now": 1798000000000
}
```

- `updated`: archived or last active, whichever is later. `role`, `consult` (as `GET /threads` has it) and `automation` (the id of the one whose run it was) are there when it has them.
- `agents`, `artifacts` and `pulls` count the whole tree's.
- `holds.state`: `clear` (nothing to lose), `holds` (`unsaved`: files or commits only its workspace has; `unmerged`: the repositories with work that's nowhere else), `checking` (its branch is being compared) or `unknown` (can't tell; `reason` says why).
- The list never waits for git. `checking` counts the chats still being compared; what's found goes out as `archived_holds` events. After a server restart the branches are compared again.

`/whoami` says `"archived": true` on a server with this list, `discard_work` and `code`.

Each chat is checked once more just before it's deleted. When the background work ends, an `archive_deleted` event reports how many chats went and which planned ones didn't, and why: `{"deleted": 3, "skipped": [{"id": "<id>", "reason": "..."}]}`.

The retention setting is `{"days": 30}`: archived chats are deleted this many days after they were archived or last active. `0` means never (the default); otherwise 1 to 365. Retention never deletes a chat whose workspace holds unsaved work, or whose committed work (or an agent's) isn't yet in the project's base, its parent's branch or upstream. It keeps such a chat and says why once, as an `error` event in the chat.

<!-- source: internal/api/api.go:480-539, internal/core/done.go:37-60, internal/core/retention.go:25-37, internal/core/retention.go:117-157 -->

## Memory and memory search

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/projects/{id}/memory` | List the project's memory files |
| `GET` | `/api/v1/projects/{id}/memory/{path...}` | Read one |
| `PUT` | `/api/v1/projects/{id}/memory/{path...}` | Write one |
| `DELETE` | `/api/v1/projects/{id}/memory/{path...}` | Delete one |
| `GET` | `/api/v1/projects/{id}/memory-search` | Search the project's memory (`?q=`) |
| `GET` | `/api/v1/memory-search` | How memory is searched |
| `PUT` | `/api/v1/memory-search` | Choose the embedding model |
| `GET` | `/api/v1/projects/{id}/memory-tidy` | The memory tidy's settings and state |
| `PUT` | `/api/v1/projects/{id}/memory-tidy` | Set its timetable and model |
| `POST` | `/api/v1/projects/{id}/memory-tidy` | Start a memory tidy now |
| `POST` | `/api/v1/projects/{id}/memory/revert` | Undo memory commits (a tidy's) |

Memory files are Markdown: paths must end in `.md`. The list is an array of paths. Reading answers `{"path", "content"}`; writing takes `{"content": "..."}`.

`GET /api/v1/projects/{id}/memory-search?q=...` answers up to 20 hits, each `{path, line, heading, text}`. An empty `q` answers `[]`.

Search always uses keywords, plus an embedding model if you choose one. `GET /api/v1/memory-search` answers `{"embedding_model", "chunks", "embedded"}`. `PUT /api/v1/memory-search` takes `{"embedding_model": "<model id>"}` (or `""` for keywords only). The model is checked with a test call before it's saved; every project's memory is then embedded in the background.

<!-- source: internal/api/api.go:215-283, internal/core/memsearch.go:160-171, internal/core/memsearch.go:514-560, internal/core/env.go:485-491 -->

The memory tidy ([Memory hygiene](../concepts/memory-hygiene.md)): `GET .../memory-tidy`
answers `{"schedule", "model", "last_run", "next_run", "running"}`: `schedule` is `weekly`
(the default), `monthly` or `off`; `model` is `""` for the project's model; times are Unix
milliseconds; `running` is the tidy's chat id while one works. `PUT` takes `{"schedule"}`,
`{"model"}` or both (a field left out stays). `POST` starts one and answers `201` with its
chat; it answers `400` when one is already running or the project has no usable model.

`POST .../memory/revert` takes `{"commit": "<sha>"}` or `{"commits": ["<sha>", ...]}`
(full ids, in any order). It undoes them with one new commit by the user, keeps later
changes, and answers `{"commit": "<the new one>"}`. It answers `400` when a later change
touched the same lines (nothing is reverted), when a commit isn't in the memory's history,
or when memory has changes that aren't committed.

<!-- source: internal/api/memtidy.go, internal/core/memtidy.go:280-327, internal/core/memtidy.go:353-415, internal/core/memtidy.go:722-810 -->

## Skills

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/projects/{id}/skills` | The project's skills and the system ones, without instructions |
| `GET` | `/api/v1/projects/{id}/skills/{name}` | One skill with its instructions |
| `PUT` | `/api/v1/projects/{id}/skills/{name}` | Create or replace one of the project's skills |
| `DELETE` | `/api/v1/projects/{id}/skills/{name}` | Delete one of the project's skills |

A skill is reusable instructions for a kind of task. Any agent of the project can load it, and you can run one by starting a message with `/name`. A skill is text only: it runs nothing and grants nothing. System skills ship with Switchboard and are read-only. A project skill with the same name replaces the system one.

A **skill** is `{name, description, arguments, body, source, overrides, shadowed, updated_by, updated, version}`:

| Field | Meaning |
| --- | --- |
| `name` | 1 to 40 lowercase letters, digits and dashes, starting with a letter or digit |
| `description` | One line, up to 200 characters (required) |
| `arguments` | Optional one-line hint for what may follow `/name`, up to 100 characters |
| `body` | The instructions, up to 32 KB (left out of the list) |
| `source` | `system` or `project` |
| `overrides` | A project skill that replaces a system one |
| `shadowed` | A system skill that a project skill replaces |
| `updated_by`, `updated` | Who changed a project skill last (`user` or an agent's chat id) and when |
| `version` | A project skill's content hash, to send back as `base_version` |

The list is sorted by name, the skill in effect first when two share a name. `GET .../skills/{name}` answers the skill in effect; `?source=system` or `?source=project` asks for that one only.

`PUT .../skills/{name}` takes either the fields or a whole skill file:

```json
{"description": "Cut a release", "arguments": "version number", "body": "1. Update CHANGELOG.md ...", "base_version": "<version you loaded>"}
```

```json
{"content": "---\nname: release\ndescription: Cut a release\n---\nThe instructions..."}
```

With `content`, the file's `name` must match the path. With `base_version` (`""` for a new skill), the save is refused with `409` if the skill changed since you loaded it; without it, the save replaces whatever is there. It answers `{"ok": true, "created": true}` (`created` is false when an existing skill was replaced). A skill that contains the value of one of the project's secrets is refused, as are tabs, control or invisible characters in the one-line fields. A project has at most 100 skills.

`DELETE .../skills/{name}` deletes a project skill; a system skill it replaced comes back. Deleting a system skill is refused. Project skills are kept in git, so their history stays. Saves and deletes emit `skill_saved` and `skill_deleted` events.

```sh
curl -s -X PUT $SB/api/v1/projects/<project id>/skills/release \
  -d '{"description": "Cut a release", "body": "Bump the version, update CHANGELOG.md, tag and push."}'
```

<!-- source: internal/api/skills.go:10-79, internal/core/skills.go:23-75, internal/core/skills.go:96-156, internal/core/skills.go:286-356, internal/core/skills.go:446-557 -->

## Artifacts

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/projects/{id}/artifacts` | List and search a project's artifacts |
| `GET` | `/api/v1/artifacts/{id}` | One artifact with its content (`?version=` for an older one) |
| `POST` | `/api/v1/artifacts/{id}/answer` | Answer a question on a plan's page |
| `PUT` | `/api/v1/artifacts/{id}` | Save a new version |
| `DELETE` | `/api/v1/artifacts/{id}` | Delete one, for good |
| `POST` | `/api/v1/projects/{id}/artifacts/delete` | Delete several, all or nothing |

An **artifact** is `{id, project_id, thread_id, kind, title, version, content, author, canvas, created, updated}`. `kind` is `markdown`, `plan`, `mermaid`, `html`, `code` or `video`; `author` is a chat id or `user`. `canvas` is `2` when the server built this version's page as a design canvas and can serve it with its own start (the policy first) and script, and `0` otherwise: the apps host the canvas's comments only for a `2` (see [the client contract](client-contract.md)). The list carries it too.

The list answers a bare array, newest first, without `content`. Each item has `size` (bytes), `versions` and a `snippet` (where the search matched, or the first line) instead. The total number matching, before paging, is in the `X-Total-Count` header. Query parameters:

| Parameter | Meaning |
| --- | --- |
| `q` | Words that must all appear in the title or content (any case) |
| `kind` | One or more kinds; repeat it or separate with commas |
| `chat` | Made by this chat |
| `updated_after`, `updated_before` | Unix milliseconds, exclusive |
| `sort` | `updated` (default), `created`, `title` or `size` |
| `order` | `asc` or `desc` (default `desc`, `asc` for `title`) |
| `limit`, `offset` | Paging. `limit` defaults to 200, at most 1000. |

`POST /api/v1/artifacts/{id}/answer` takes `{"version", "q", "a", "thread_id"}`: answer `a` of question `q`, both counted from 0, on the plan's version you showed, and the chat of its project to tell. The server posts "Decision on [Title](artifact:id) vN: question", a blank line and the answer to that chat as the user's message (with no grant), writes `= answer` under the question as a new version by `user`, and answers it as `GET` does. `409`, with nothing sent, when the plan changed since or the question has an answer: read it again. `400` for a question, answer or chat that is missing or isn't there.

`PUT /api/v1/artifacts/{id}` takes `{"content", "base_version", "title"}`. `base_version` must be the version you edited: if someone saved a newer one meanwhile, you get `409`. `title` is optional. It answers the new version (a `plan` with its `page`, as `GET` gives it). Content is limited to 2 MB. A `video` artifact can't be saved this way (`409` `a video is changed with switchboard_video deliver`): its versions come only from its agent, and its `content` is a manifest (see [Videos and review notes](client-contract.md#videos-and-review-notes)).

Saving an `html` artifact that is a design canvas (its source, or a canvas page read back and edited) builds the page again, as an agent's save does, and gives `canvas: 2`; anything else, or a canvas whose artboards the check refuses (a script, an `on…` handler, an `iframe`, `object`, `embed`, `meta` or `base`, a `javascript:` link), is stored as it is with `canvas: 0`, and the answer then also carries `canvas_refused`: why the check refused it ("artboard A has an onerror= handler"; the apps say "Saved as a plain page: …"). Versions saved before the field existed got it once, from the marks the server's build leaves in the page; on the first start after that, each of them is checked once as a save is now, and one the check refuses as active (a script, a handler, a frame, object or embed, a `javascript:` link: the refusals above, not its later style rules) is set to `canvas: 0` (logged, one line each), and so is one with any of them outside its artboards, in what the server serves as stored (its head, its design, the wrappers around the artboards), and one the server can't serve with its own start and script (a page written by hand with the marks, or with more after its end). A single read never says `canvas: 2` for such a page, whatever is stored. If a demotion can't be written, the check runs again at the next start.

A design canvas (an `html` artifact the server built from a canvas source, `canvas: 2`) is read with this server's canvas chrome: its bar, styles and script are this build's, whatever build saved it, so a fix to the canvas reaches the canvases already saved. The artboards and the design are as stored, and nothing stored changes. The page starts with its own Content-Security-Policy (`<meta http-equiv>`, first in its head): only the canvas's own script runs (by its hash), with no plug-ins, frames, forms, base or network (images, fonts and media from `data:` only, inline styles allowed), so markup the check missed in an artboard does nothing; whatever a stored page has before its `<head>` isn't served (the server writes the page's start itself, the policy next).

Both deletes answer `{"deleted": ["<id>", ...]}`. Deleting is permanent and also removes attachments only those artifacts used. The bulk delete takes `{"ids": [...]}` (at most 1000); an id from another project deletes nothing. Apps hear `artifacts_deleted`.

```sh
curl -s "$SB/api/v1/projects/<project id>/artifacts?q=release&kind=plan,markdown&limit=20" -D -
```

<!-- source: internal/api/artifacts.go:12-104, internal/api/api.go:540-566, internal/store/store.go:1275-1292, internal/store/store.go:1318-1376, internal/store/artifacts.go:15-35, internal/core/artifacts.go:17-53 -->

## The feed

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/feed?project=&limit=&before=&unread=&kinds=` | One page of the feed, newest content first, with its counts: `{items, next, unread, open_alerts}` |
| `PATCH` | `/api/v1/feed/{id}` | Change what you own on one item: `{read?, pinned?, dismissed?}`; answers the item |
| `POST` | `/api/v1/feed/read-all` | Mark every unread item read (`{"project": "<id>"}` for one project): `{"changed": n}` |

The **feed** is where the project's agents and automations post short things you should read (a
digest, a list, an alert, a reminder, a note); the Dashboard shows it beside its cards. An
item is:

```json
{"id": "fi_…", "project_id": "pj_…", "thread_id": "t…", "source": "Morning repo digest",
 "kind": "digest", "severity": "info", "title": "Weekend digest · 12–13 Dec",
 "body": "markdown", "labels": ["storefront"], "key": "digest/storefront",
 "due": 0, "tz": "", "artifact": "ar_…", "url": "",
 "read": false, "pinned": false, "dismissed": false, "rev": 1,
 "created": 1764300000000, "updated": 1764300000000}
```

`kind` is `digest`, `list`, `alert`, `reminder` or `note`; `severity` (`info`, `attention`,
`urgent`) is `alert`'s alone. `source` is filled by the server from the chat that posted it (its
automation's name, or its title). `from` is `"operator"` on an item [Operator](operator.md)
posted (its `source` is "Operator", its `thread_id` empty), and left out on an agent's: Operator's
items carry no `artifact` or `url`, and their title and body hold no link of any kind (no URL,
markdown link or image, HTML tag, email address or domain name, written plainly or with
escapes, character references or emphasis marks that render as one) and no control or invisible
character, so an app shows them as they are. Their keys start `operator/`, which an agent's post can't use. `key` is the poster's dedupe key: an item posted again with the
same key replaces this one and goes unread again. `due` is Unix ms (reminders). `updated` moves
only when the content changes, so reading, pinning or dismissing an item never reorders the
page; `rev` goes up on every change.

`GET` answers live items only (dismissed ones are gone), ordered by `updated` (newest first),
then `id`. `limit` is 50 by default, at most 100. `next` is an opaque cursor: pass it back as
`before` for the following page ("" when there is no more). `unread=1` leaves out read items;
`kinds=digest,alert` keeps those kinds. `unread` and `open_alerts` count the scope's live items
(every project without `project`), whatever the page.

`PATCH` bumps `rev`, leaves `updated` alone, and answers the item; `{"dismissed": false}` brings
one back (the app's Undo). A body with none of the three is a `400`. Every change goes out on the
stream as an ephemeral `feed` event (see [Events](events.md#work-the-agents-produce)), so open
Dashboards patch in place rather than poll.

The feed is additive: no API level was raised for it, and `/whoami` advertises it with
`"feed": true`, which the apps gate their Dashboard card on (a server that doesn't say it gets
no card and no request). Items are written by a chat's `feed_post` tool, never through the
API: a page can't post on a chat's behalf. Deleting a project removes its items; deleting a chat keeps them (its items show
no chat). Items are pruned by the server: read or dismissed ones 30 days after they were read or
dismissed, unread ones 90 days after they were posted, pinned ones never (unpinning starts that
window); a project holds 200 live unpinned items, and a post over that is refused.

```sh
curl -s "$SB/api/v1/feed?project=<project id>&limit=20"
curl -s -X PATCH "$SB/api/v1/feed/fi_0a1b2c3d4e" -H 'Content-Type: application/json' -d '{"read": true}'
```

<!-- source: internal/api/feed.go, internal/store/feed.go, internal/core/feed.go -->

## Work cards

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/projects/{id}/work?chat=<coordinator>` | A coordinator's work, one card a piece: `{chat, seen_at, counts, cards}` |
| `POST` | `/api/v1/projects/{id}/work/seen` | Mark cards seen: `{"chat": "t…", "cards": [{"id": "t…", "through": 812}]}`; answers `{"changed": n}` |

A card is an agent the coordinator started, with every chat under it, and the reviewers, testers and
planners the coordinator started whose task names exactly that agent (its chat's id, its branch or
its request's URL; a bare `#12` doesn't count, nor does work archived over 30 days ago named beside
current work, or a plain chat named beside an agent). The project's main coordinator (its oldest) also has a card for each plain chat, one
with no coordinator over it (Operator's `start_chat`, the API, an automation in `chat` mode), with
every chat under it, until the chat is archived: also of kind `agent`. The coordinator's own waiting
question is a card of kind `coordinator`. `chat` must be a project's coordinator (`400` otherwise; `404` for a chat of
another project).

`counts` is `{needs, ready, new, working}`: `ready` counts requests, the others cards. The cards come
in the order the apps show them: by `group` (`needs`, `ready`, `new`, `working`, `earlier`), the
latest news first. A card with an open request (a draft too) is never in `earlier`: when nothing else
puts it in another group it is in `new`, with `new` false once it was seen, until the request is merged
or closed.

| Field | What it is |
| --- | --- |
| `id`, `kind`, `title`, `role`, `status`, `model_id`, `started`, `updated` | The agent's chat (`kind` `agent` or `coordinator`); `updated` is its latest news |
| `group`, `new`, `new_kind` | Its group; whether something happened since it was seen, and the most important kind of it |
| `outcome`, `report`, `report_cut`, `report_at` | The result in one line of plain text (the report's `outcome`, else its first line that says something), and the latest report (markdown, cut at 6,000 characters). A plain chat reports to nobody: its report is the last thing it said in its latest turn that ended well and said something |
| `error` | Why it stopped, when its status is `error` |
| `steps` | Its todo list: `{done, total, now}` |
| `proof`, `proof_total` | The latest 12 files its chats attached, as `media` events have them, and how many there are |
| `artifacts`, `pulls`, `asks` | Its artifacts (no content), its requests (as `GET /projects/{id}/pulls`, with `ready`) and its waiting inbox items (as `GET /inbox`) |
| `checked_by` | The testers and reviewers: `{stage, state, detail, thread_id}`. One the coordinator started is `running`, `waiting`, `passed` or `failed` by its report's verdict, `reported` without one, `skipped` when it was called off or `blocked` by an error |
| `news` | The latest 20 things that happened, newest first: `{id, ts, kind, text, state, marks}`; `marks` says it makes the card new |
| `seen`, `seen_at`, `through` | The event the card is seen up to, when that was, and what to send back to mark it seen |

`ready` on a request means nothing Switchboard has stored stands in the way of a merge: open, not a
draft, no conflict, no changes requested, checks passing (or none), the project's stages passed,
and no reviewer or tester the coordinator started for this work still at it or failing it (until it reports
again, or another of its kind started after that fail does, with or without a verdict). A check
archived for 30 days, or with 500 agents started after it, no longer counts.
The preview holds a merge for the same stages, reviewers and testers; it also reads the host again, and
has the last word.

A mark only moves forward, and `through` is what the client had before it, so news that came after it
read the list stays new. Marks are the server's, shared by every device. Work done before a server
first had Work cards isn't new. An archived agent's card stays 30 days, and longer while a check of it
is unarchived or was archived in the last 30 days, or while a request of it is open. One in Earlier goes 7 days after it was archived (and
only the latest 20 stay), unless an unarchived check of it hasn't come good. There are at most 60
cards of work that is unarchived or has an unarchived check, and 60 of the rest, by the latest change of
the work or a check of it, and one more for each further one that asks something or has an open request.

A change to any card goes out as one ephemeral `work` event per project and burst (see
[Events](events.md#work-the-agents-produce)): read the list again. Work cards are additive: no API
level was raised, and `/whoami` says `"work": true`.

### Every project at once

`GET /api/v1/work` answers the Dashboard in one call; `?project=<id>` answers one project's entry.

```json
{
  "projects": [{"project_id": "...", "chat": "...", "counts": {"needs": 1, "ready": 0, "new": 0, "working": 2}, "rows": [], "more": 1, "updated": 1798000000000}],
  "server": {"items": [], "approvals": []},
  "now": 1798000000000
}
```

- `projects`: sorted by whether they need the user (`counts.needs`), then whether they are being worked on (`counts.working`), then the latest `updated`, then `project_id`. `chat` is the coordinator (`""` when there is none). One that couldn't be read has `error` and no rows.
- `rows`: at most 3, never Earlier, nor a seen card that is listed only for its open request: `needs`, then `working`, then `ready` and `new` together; the latest `updated` first in each, then by `kind` and `id`. A `working` row's `updated` is its chats' last activity, if that is later than its news; a project's is the last activity of any of its open chats, or its rows' latest. Activity is a message, an answer, an approval that is decided or expires, or a turn that starts or ends; a new name or model, or a container that starts or stops, is none. `more` is how many are left out. A row has `kind`, `id`, `group`, `title`, `role`, `status`, `outcome` and `error` (300 characters at most), `new`, `new_kind`, `updated`, `steps`, `asks` (the first 2, whole inbox items), `asks_total` and `pulls` (2 at most, what can be merged first).
- `counts` are the cards' counts plus the rows that are no card.
- `server.items`: open inbox items that are no project's (`resource`), and tools that need a new sign-in (`mcp_auth`, one a tool however many projects use it).
- `server.approvals`: what other devices wait for an Owner to approve: `{id, device_id, device_name, purpose, method, path, expires_at, created}`, the soonest to expire first. Empty unless an Owner's device asks, and never its own.
- `now`: the server's clock, to count down to `expires_at`.

| Row `kind` | `id` | When |
| --- | --- | --- |
| `agent`, `coordinator` | the chat's | a Work card |
| `chat` | the chat's | a plain chat on no card (its project has no coordinator, say) that asks something, or works (its agents included) |
| `pull` | `repo#number` | a request ready to merge that is on no card |
| `automation` | the automation's | it's on, and its last run failed or couldn't start |
| `alert` | the feed item's | an unread `urgent` alert |

`/whoami` says `"work_all": true` on a server with it.

<!-- source: internal/api/work.go, internal/core/work.go, internal/core/worksummary.go, internal/store/work.go -->

## Automations

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/automations?project=<id>` | Automations of one project (or all, without `project`): `{automations, server_tz}` |
| `GET` | `/api/v1/automations/{id}` | One automation |
| `POST` | `/api/v1/automations` | Create one (`201`) |
| `PATCH` | `/api/v1/automations/{id}` | Change the fields given; optional `if_rev` (`409` when it changed since) |
| `DELETE` | `/api/v1/automations/{id}` | Delete it and its run history |
| `POST` | `/api/v1/automations/{id}/run` | Start a run now: `{thread, run}` |
| `GET` | `/api/v1/automations/{id}/runs?limit=50` | Its runs, newest first (50 kept) |
| `POST` | `/api/v1/automations/preview` | `{cron` or `once_at, tz}` → `{next: [ms…], describe}` or `{error}` (always `200`) |
| `POST` | `/api/v1/automations/restore` | `{definition}` → the automation again, paused, without history (`201`) |

An **automation** is `{id, project_id, name, task, cron, once_at, tz, repos, model, mode, notify, after, allow_push, allow_pr, allow_mcp_ask, enabled, created_by, approved_at, rev, created, updated, legacy, describe, next, running_thread, last, failing}`:

- `cron` (five fields, read in `tz`) or `once_at` (ms) says when; `tz` is an IANA zone, `""` the server's time (rows from before).
- `repos`: the only repositories its runs check out; empty for all (including ones added later).
- `model` (`""` the project's default), `mode` (`helper`: an agent under the coordinator, or `chat`; requests may send `agent` for `helper`, and the server stores and answers `helper`), `notify` (`never`, `attention`, `always`), `after` (`archive`, `keep`).
- `allow_push`, `allow_pr`: its runs may push their own branch / open a PR.
- `allow_mcp_ask`: its runs may call [connected tools](#connected-tools-mcp-servers) set to Ask without waiting for approval, only while a run is going. Only a client sets it: an agent's proposal never does.
- `created_by`: `user`, or the agent's chat whose proposal you approved (`approved_at`). `rev` goes up with every change: what it does, when, and switching it on or off. `legacy`: made as a schedule.
- Filled in by the server: `describe` (in words), `next` (up to three, when on), `running_thread`, `last` (its newest run) and `failing` (that run failed, couldn't start or was stopped).

A **run** is `{id, automation_id, project_id, thread_id, trigger, started, ended, status, error, attempts, answered, repeats, thread_gone}`: `trigger` is `schedule` or `manual`; `status` is `starting`, `running`, `done`, `needs_you`, `error`, `stopped`, `skipped` or `start_failed`; `attempts` counts tries to start; `repeats` is how many skips in a row a `skipped` row stands for; `answered` marks a run that needed you and then finished.

A `PATCH` with only `enabled` is the switch: it's never refused because of the rest of the automation (a broken one can always be paused). Restoring gives the automation a newer `rev` and makes it the user's (`created_by` is `user`).

`POST` and `PATCH` also take `resolves`: the inbox id of an agent's `automation_save` proposal this replaces (it's answered as declined and the agent told). The server refuses timetables more often than every 15 minutes, unknown zones, a one-off in the past, and repositories or models the project doesn't have.

```sh
curl -s -X POST $SB/api/v1/automations -d '{"project_id": "<project id>", "name": "Nightly deps",
  "task": "Update dependencies and run the tests.", "cron": "0 3 * * *", "tz": "Europe/Berlin", "enabled": true}'
```

The routes from before, `GET`/`POST /api/v1/projects/{id}/schedules`, `PUT`/`DELETE /api/v1/schedules/{id}` and `POST /api/v1/schedules/{id}/run`, still work on the same automations, in the old shape (`{id, project_id, name, cron, task, enabled, last_run, last_thread, last_error, created, next}`).

<!-- source: internal/api/automations.go, internal/core/automations.go, internal/core/timetable.go, internal/store/automations.go -->

## Inbox: questions and approvals

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/inbox` | Unanswered questions and approvals (`?all=1`: answered ones too) |
| `GET` | `/api/v1/inbox/{id}/diff` | A push or pull request approval's staged commit as approving publishes it: one `changes` entry (`repo`, `branch`, `head`, `base`, `commits`, `files`, `truncated`, `error`), read on the server from its stage copy; `error` once the approval was answered; 400 for any other item |
| `POST` | `/api/v1/inbox/{id}/answer` | Answer one |

An **inbox item** is `{id, project_id, thread_id, kind, body, ask, answer, created, answered}`. `kind` is `question`, `approval`, `automation` (a notice about an automation) or `mcp_auth` (a connected tool server needs you to sign in again; `thread_id` is empty). The list is newest first, at most 200.

Answer with `{"text": "..."}`:

- For an **approval** (a push, a pull request, a command or edit in `ask` mode, an agent saving a skill, or a connected tool call), `approve` approves; anything else denies.
- For a **connected tool call** (`body.action` is `mcp_call`), add `"always": true` to an approval to also set that tool to Allow in the project: `{"text": "approve", "always": true}`.
- An **`mcp_auth`** item is answered `dismiss`. It also closes by itself when the server is signed in again.
- For a **question** with an `ask` (`{kind, options, allow_other}`), the answer must fit it: `Yes` or `No` for `confirm`, an option's label for `choice`, one label per line for `multi`, unless `allow_other` is true. A question without `ask` takes free text.

An item that was already answered gets `409`.

<!-- source: internal/api/api.go:567-584, internal/store/store.go:1519-1585, internal/core/tools.go:562-600, internal/core/ask.go:22-26, internal/core/ask.go:96-130 -->

## Usage

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/usage` | Tokens and cost per project and model |
| `GET` | `/api/v1/usage/report` | The same over time, with the period before and the Claude plans' limits |

`?days=` is the number of days, counted from local midnight (1 is today). The default is 30, at most 366. `GET /usage` answers rows of `{project_id, provider_id, model_id, input, output, cached, cache_write, cost, requests, tokens}`, the most tokens first. `input` excludes the cache: `cached` is input read from cache, `cache_write` input written to it. `tokens` is every token of the row, `input + cache_write + cached + output`. `cost` is in USD, from the prices you set on the model. Operator's own requests are rows of their own with `"operator": true` and `project_id` `""` (shown as **Operator**, apart from the projects).

`GET /usage/report` (`/whoami` says `"usage_report": true`) takes `?days=` too, and:

- `bucket`: `hour` (at most 31 days), `day` or `month`; without it, hours for one day, days up to 92, months beyond. Another value is a `400`. Months are whole: `days=365` is this month and the 11 before, so its sum isn't that of `GET /usage?days=365`.
- `provider`, `model`: count only these account and model ids. Either may be given more than once.

```json
{"days": 7, "bucket": "day", "since": 1797458400000, "now": 1798029120000,
 "buckets": [{"start": 1797458400000, "local": "2026-12-17T00:00"}],
 "rows": [{"bucket": 0, "project_id": "pj_1", "provider_id": "pv_1", "model_id": "pv_1/claude-opus-5-6",
           "input": 720, "output": 86400, "cached": 6960000, "cache_write": 216000, "cost": 0, "requests": 120, "tokens": 7263120}],
 "today": [], "previous": {"since": 1796853600000, "until": 1797424320000, "complete": true, "rows": []},
 "plans": [{"provider_id": "pv_1", "name": "Claude Personal", "read_at": 1798029000000,
            "windows": [{"key": "5h", "used_percent": 42, "resets_at": 1798038000000, "length": 18000000},
                        {"key": "7d", "used_percent": 63, "resets_at": 1798182000000, "length": 604800000}],
            "tokens_5h": 29900000, "tokens_7d": 267600000}]}
```

- Times are unix milliseconds. Buckets follow the server's clock and calendar, and `local` is a bucket's start on it: label by that, not by the client's time zone. A bucket that is still to come has no rows.
- `rows` are those of `GET /usage`, one per bucket (its index in `buckets`), project and model. `today` is since midnight.
- `previous` is the same stretch just before, up to the same time of its last day. When `complete` is false the server has no usage from its start: don't compare with it. For a year it never is, as totals are kept for one.
- `plans` has every Claude subscription (of the `provider`s asked for; `model` doesn't matter, as a plan's limits count them all). `windows` are what Anthropic's last reply to one of its chats reported, at `read_at`; a window it didn't name isn't there (some plans have no 5-hour one). `limited` is true on the window that made it refuse the last request. A refusal may name only the window that is used up: the other keeps its figures, and `read_at` is then the older reading's. `read_at` 0: nothing reported yet, or not since the token was replaced. `tokens_5h` and `tokens_7d` are what Switchboard counted, never a share of the limit. The percentages are Anthropic's: nothing here is an estimate.
- `chatgpt_plan` (left out when none is connected, or `provider` names others) is `{provider_id, name, account, state, state_detail, last_limit_at, consent, automations, usage_url, requests, tokens}`. OpenAI reports no share used, window or reset time to an app, so there is none. `requests` and `tokens` are what this server counted over the report's days; `model` doesn't narrow them.

**What is kept.** Requests are kept one by one for 30 days, then as one total per day, project and model for a year; older totals are deleted. So past 30 days there are no hours, and a chat's requests (`GET /threads/{id}/usage`, an export) are gone; what it used of each model, summed, is kept with the chat until it's deleted. A sweep does this in the background.

### A chat's use per model

`GET /threads/{id}/usage/summary` (`/whoami` says `"chat_usage": true`) answers

```json
{"created": 1796600000000, "now": 1796612245000, "partial": false, "agents": 2,
 "models": [{"model_id": "pv_1/claude-opus-5-6", "input": 48200, "cached": 5120000, "cache_write": 212000, "output": 61800,
             "cost": 6.4183, "requests": 96, "tokens": 5442000, "agents_tokens": 1864000}]}
```

- It sums the chat and every chat under it at any depth: its agents, their consults and stage agents. `agents` is how many there are. A model's `agents_tokens` is the part of its `tokens` they used; the rest is the chat's own, OpenCode's own subagents and side requests (titles) included.
- `models` has the most tokens first. The fields are those of `GET /usage`. A `model_id` of `""` is requests recorded without one.
- `now - created` is the chat's age by the server's clock (unix ms). It goes on for an archived chat: a chat's `updated` moves with its title and status too, so it isn't when the chat ended.
- `partial` is true when requests of these chats were folded before the server kept their sums: `models` leaves those out. Requests without a model, folded back then, left no trace to tell it by.
- Deleting an agent's chat takes its part out of the sums. `GET /usage` keeps counting it.

Per-chat stats (context used, tokens per second, time to first token) are in `GET /api/v1/threads/{id}` and the `chat_stats` event.

<!-- source: internal/api/api.go (GET /api/v1/usage, /usage/report, /threads/{id}/usage/summary), internal/store/store.go (ChatUsage, FoldUsage), internal/core/usage.go, internal/core/usagereport.go, internal/core/planlimits.go, internal/store/planlimits.go -->

## Operator

The assistant built into the server ([guide](../concepts/operator.md)). Its objects, events and rendering rules are in [its contract](operator.md); `/whoami` says `"operator": true` when these are served.

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/operator` | `{"settings", "conversations", "last_event"}`: the newest 50 conversations, and the newest id of Operator's stream |
| `PUT` | `/api/v1/operator/settings` | Any of `{"enabled", "model_id", "effort", "context", "daily_cap"}`; answers the settings |
| `POST` | `/api/v1/operator/conversations` | `{"scope"?, "chat"?}`; answers the conversation, over every project (`scope`: only the project it was opened from) |
| `DELETE` | `/api/v1/operator/conversations/{id}` | Delete one (its turn ends, its proposals go with it) |
| `DELETE` | `/api/v1/operator/conversations` | Delete every conversation |
| `GET` | `/api/v1/operator/conversations/{id}/events` | Its events, `last=N`, `before=id`, `since=id` as a chat's |
| `POST` | `/api/v1/operator/conversations/{id}/messages` | `{"text"}` (at most 16 KB); during a turn it waits for the next. `429` at the daily cap |
| `POST` | `/api/v1/operator/conversations/{id}/stop` | End the turn now, dropping the messages it hadn't read |
| `DELETE` | `/api/v1/operator/conversations/{id}/following/{chat}` | Stop following a chat; answers the conversation |
| `GET` | `/api/v1/operator/proposals` | Proposals, newest first; `state=waiting` for those waiting |
| `POST` | `/api/v1/operator/proposals/{id}/answer` | `{"answer": "approve" \| "deny"}`; answers the proposal in its new state (`stale` or `expired` when nothing was applied). `409` when it was answered already, and `409` `confirm_required` when approving it needs a second Owner device |
| `GET` | `/api/v1/operator/stream` | SSE, as `/stream`, with Operator's own ids (`since=`) |

<!-- source: internal/api/operator.go, internal/core/operator.go, internal/core/operatorproposals.go -->

## Export

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/export/preview` | What an export with these filters holds, and what there is to filter by |
| `GET` | `/api/v1/export` | The chats as a zip of JSON Lines files (one per chat), streamed |

Both take `?from=` and `?to=` (unix milliseconds, both required; `400` when `from` is after `to`), and the repeatable `?project=` (project ids) and `?model=` (model ids). With none of a kind, all count. A chat is in the export when it was made before `to` and was last active (its newest event, or its own last change) after `from`. A model matches when it's the chat's model now or the chat made a request with it.

The preview answers `{chats, events, requests, projects: [{id, chats}], models: [{id, chats}]}`. `chats`, `events` and `requests` (metered model requests) count what the export holds. `projects` and `models` list everything active in the range, whatever the filters, so a client can offer them as choices.

The export answers `application/zip` (`Content-Disposition: attachment; filename="switchboard-export-<from>-<to>.zip"`):

```
manifest.json                                         # format (2), server build, filter, chats (id, project, title, models, created, last_active, events, requests, path), training (the dataset's paths, when on)
chats/<project>/<yyyy-mm-dd>-<title>-<chat-id>/events.jsonl
training/train.jsonl                                  # the training dataset (on by default; see below)
training/eval.jsonl
training/stats.json
```

`events.jsonl` is [JSON Lines](https://jsonlines.org/): one JSON object per line, whose `record` says what it is.

| `record` | Fields |
| --- | --- |
| `chat` | The first line: `id`, `project_id`, `project`, `parent_id`, `kind`, `role`, `title`, `model_id`, `models` (every model it used), `effort`, `status`, `archived`, `created`, `last_active`, `events`, `requests` (of the last 30 days) |
| `event` | One stored event, as [`GET /threads/{id}/events`](#events-and-the-stream) gives it: `id`, `ts`, `type`, `payload`. Every type the chat has, in id order: messages, assistant text, `reasoning`, `tool_call` (input, output, status), `agent_message`, `handoff` (model changes), `context_compacted` (with its summary), `context_cleared`, `run_started` / `run_finished` (stop reason, usage), `error`, `warning`, `rate_limited`, `egress_blocked`, `advice`, todos, status changes and the rest. A payload that isn't valid JSON is given as a string in `payload_raw` instead |
| `usage` | One model request of the last 30 days (older ones aren't [kept one by one](#usage)), as the gateway metered it: `id`, `ts`, `model_id`, `input`, `output`, `cached`, `cache_write`, `cost` (as in [usage](#usage)) |
| `net` | One stretch of connections to a host ([the activity log](#a-chats-activity-log)): `id`, `ts`, `last`, `via`, `host`, `port`, `outcome`, `reason`, `n` (connections), `up`, `down` (bytes). After all the other lines |

Lines are in time order: the `usage` lines are merged into the events by `ts`, after the events of the same millisecond. Times are unix milliseconds. Only stored events are there (streaming deltas the server never stores aren't). The events are written as stored: secret values were masked when they were recorded, and nothing else is removed. Chat titles (in the `chat` line, the manifest and paths) are masked with the project's current secrets. If the export fails after the answer has begun, the connection is cut, so a client never takes a short zip for a whole one. Tool input and output are as clipped as the chat shows them.

**Training dataset.** Alongside the raw export, the zip holds a single-turn chat dataset for SFT (TRL `SFTTrainer`): one JSON object per line, `{"messages":[{"role":"user","content":"…"},{"role":"assistant","content":"…"}], "source":{"conversation_id":"…","model":"…","source_kind":"user_chat"}}` (`model` is the model name, without the internal `pv_…` provider prefix). It is built from the same stored events, in id order: a `user_message` opens a prompt, following `assistant_text` events (streaming deltas are never stored, so each is already whole) join into one response, and only a `run_finished` with `stop_reason` `"end_turn"` completes it (an `error` event alone does not taint a turn: the server emits them for recoverable tool outcomes too). Runs are tracked independently of prompts: a prompt arriving while a run is in progress (queued or interjected) is dropped rather than paired with that run's output, and turns with tool calls (or prompts/responses that are tool-call JSON written as text) are dropped — their text is narration around calls, not a single-turn answer. Tool output, reasoning, status, usage, runner/container events and everything else never contribute text; no system prompt is invented (no event type stores one). Internal agent-to-agent messages (`agent_message`) are excluded unless `include_internal=1`, then tagged `source_kind: "agent_message"` (only the recipient's copy counts). Turns are dropped when interrupted, stopped, without a following response, carrying attachments/files, or empty; prompts are kept at 20–4000 and responses at 20–8000 estimated tokens (estimate: `ceil(runes/4)`), exact duplicates (normalised) and near-duplicates (prompt word-5-gram Jaccard ≥ 0.9) are removed keeping the first. Secrets, home paths and internal ids/hashes are redacted to `<SECRET>` / `<PATH>` / `<ID>` before writing, and an example whose secret pattern survives is dropped. The split is 90/10 (by conversation, stratified by source kind and project) with `seed` (default 42): same seed and input, same split. `training/stats.json` reports the input conversations/events and event-type census, the drop count at each filter stage, surviving counts by model, source kind and project, length histograms and the options used. There is no CLI for this export (it is a download), so the options are query parameters, mirroring `--no-training-dataset` and friends: `training_dataset=0` (or `no_training_dataset=1`) omits the dataset; `eval_frac` (default `0.1`, in `[0, 1)`), `seed` (default `42`), `include_internal=1`; repeatable `include_models` / `exclude_models` (example-level, by the model answering the turn, matched by model name or full model id; exclude wins); `min_prompt_tokens` / `max_prompt_tokens` (default `20` / `4000`) and `min_response_tokens` / `max_response_tokens` (default `20` / `8000`), with `min_length` / `max_length` setting both bounds. The existing `?model=` filter still selects chats. Bad values are a `400`.

<!-- source: internal/api/export.go, internal/core/export.go, internal/core/training.go, internal/store/export.go -->

## Events and the stream

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/stream` | The live event stream (SSE) |
| `GET` | `/api/v1/last_event` | The newest stored event's id, across all projects |
| `GET` | `/api/v1/projects/{id}/last_event` | The newest stored event's id in one project |
| `GET` | `/api/v1/projects/{id}/events` | Stored events of a project after `?since=` |
| `GET` | `/api/v1/projects/{id}/pending-spawns` | The coordinator's spawns refused at the agent limit and still pending, oldest first: `id`, `project_id`, `thread_id` (the chat that asked), `role`, `model`, `effort`, `task`, `refusals`, `created`, `updated` (Unix ms). The coordinator starts or drops them; the user may drop one (below) |
| `GET` | `/api/v1/pending-spawns` | The same, for every project, oldest first (the apps' sidebars read this on connecting and on each `pending_spawn` event) |
| `DELETE` | `/api/v1/pending-spawns/{id}` | The user drops a pending spawn: it's deleted, a `pending_spawn` event (`action` `dropped`, `by` `user`) goes to the coordinator's chat, and its next state note no longer lists it. Optional `?reason=` (kept in the event, 500 characters at most). `{"ok":true}`; 404 when it was started or dropped already. Refused (403) when a web page sends it, like every request that changes something |
| `GET` | `/api/v1/threads/{id}/timers` | The chat's timers (its agent set them to be woken later), the next due first: `[{id, project_id, thread_id, note, due, every_s, fires, max_fires, expires, created}]` (Unix ms; `every_s` 0 for once); `[]` with none, 404 for no such chat |
| `DELETE` | `/api/v1/threads/{id}/timers/{tid}` | The user cancels one of the chat's timers: it's deleted, a `timer` event (`action` `cancelled`, `by` `user`) goes to the chat, and its agent hears of it with its next turn (when it was the chat's last timer, that news starts the turn). 404 when the chat has no such timer |
| `GET` | `/api/v1/projects/{id}/pulls` | The pull/merge requests its chats opened and how they stand, newest first: every open one and the 20 closed or merged ones that changed last within 7 days (`?chat=`: every one of a chat's) |
| `GET` | `/api/v1/projects/{id}/pulls/{repo}/{n}/preview` | One of its chats' requests as the host has it now, for the Ready to merge lane: `repo`, `number`, `kind`, `url`, `title`, `state` (open, merged, closed), `draft`, `branch`, `base`, `head_sha`, `author`, `updated`, `additions`, `deletions`, `changed_files`, `description_html` (the host's rendering, sanitised; its images and videos point at the `media` route below), `commits[] {sha, title, author, at}` (oldest first), `files[] {path, old_path, status, additions, deletions}` (at most 300, `files_truncated`; `files_note` when they couldn't be read), `checks {state, note, runs[] {name, status, seconds, url, annotations[] {path, line, level, message}, log_tail}}`, `reviews[] {author, state, at, body}`, `reviews_note` (set when they couldn't all be read: the changes gate then fails), `threads[] {path, line, resolved, comments[] {author, body, at}}`, `unresolved`, `threads_note` (set when they couldn't all be read: the threads gate then fails), `comments[] {author, body, at}` (the conversation outside review threads, oldest first), `comments_note` (set when they couldn't all be read), `comment_as` (the account a comment from the apps is posted by), `agent {thread_id, title, status, role, model_id, advisor, stages[] {stage, state, detail, thread_id}}` (`advisor`: reviewed or running when a consult on the advisor's model reviews it, else none: nothing waits for it. `stages`: how the project's [stage agents](../concepts/stage-agents.md#what-holds-an-agents-handover) stand on its work, left out when it's held to none; `stage`: planner, tester or reviewer; `state`: passed, not_needed, missing, running, unread, failed, stale, waiting, blocked, and skipped (the planner's); `thread_id`: its latest run's chat), `related[] {repo, number, title, state, checks, url, head_sha, order, current}` (the chat's other open requests, in merge order; empty for one), `gates[] {key, ok, label, detail, state}` (`key`: open, checks (`ok` when they passed or none ran), conflict, draft, advisor (always ok, for older apps), tester and reviewer (when the agent is held to it, with `state` as in `agent.stages`; and one more for each the coordinator started for this work, by the rule of [Work cards](#work-cards), so a key can come more than once: `state` is running, waiting, passed, failed or blocked, missing when they couldn't be read, and left out for a report without a verdict), changes, threads, and host when the host itself blocks it: branch rules, behind its base, still computing), `mergeable`, `blocked` (the first failing gate), `fetched` (Unix ms). Cached a minute while the head and update time stay the same; `?refresh=1` reads it again. 404 for a request no chat of the project opened; 502 when the host refuses |
| `GET` | `/api/v1/projects/{id}/pulls/{repo}/{n}/diff` | The request's changed files with their patches, from the same read (and cache) as the preview: `head_sha`, `files[] {path, old_path, status, additions, deletions, patch, omitted}` (`patch` from the first hunk; `omitted` says why it's empty: `large` (the host left it out, or it's over 512 KB, or 4 MB for the request together), `renamed` (nothing but the name changed), `binary` (a binary or empty file, or a mode change)), `files_truncated`, `files_note` (set when the files couldn't be read). `?refresh=1` reads it again |
| `POST` | `/api/v1/projects/{id}/pulls/{repo}/{n}/comments` | The user comments on the request's conversation: `{"body": "<Markdown, at most 60000 characters>"}`, posted by the project's connection (the preview's `comment_as`). 201: `{author, body, at}`; 502 with the host's words when it refuses |
| `GET` | `/api/v1/projects/{id}/pulls/{repo}/{n}/media` | An image or video the preview's description shows, fetched by the server with the connection's token where the host needs it (`?u=` the absolute URL). Only the host's attachment origins (github.com `/user-attachments/assets/` and the request's own repository's `/assets/`, GitHub's signed image hosts; the GitLab instance's `/uploads/`, read through the API's upload route with the token, falling back to the web route on instances without it), each redirect checked the same way (github.com's attachments redirect to GitHub's asset store on S3, which is followed without the token); only bytes that are an image or a video (sniffed), at most 50 MB; `Range` passes through. A GitHub signed image (`private-user-images.githubusercontent.com`, its signature valid 5 minutes and new on every read) is named in the description without its `jwt`, so the description stays the same between reads; the server signs it with the newest signature it read, and reads the request again when that is about to expire or the host refuses it (the link GitHub puts around such an image is dropped). 403 for another origin, 415 for anything else |
| `POST` | `/api/v1/projects/{id}/pulls/{repo}/{n}/merge` | The user merges the request from the app: `{"sha": "<head the user saw>", "method": "merge"\|"squash"\|"rebase"}` (rebase is GitHub's only: 400 on GitLab). The server reads the request from the host again and merges, pinned to `sha`, only when the head is still `sha` and every gate holds; otherwise `409 {"error", "preview"}` (the preview it judged by) and nothing merges; the host's own refusal of the merge is a 409 the same way. 200: the preview, `state` merged |
| `GET` | `/api/v1/threads/{id}/events` | Stored events of a chat after `?since=` (its transcript), or its newest `?last=N` (before `&before=<id>`), oldest first; `&lean=1` leaves out `tool_call` output and `reasoning` text |
| `GET` | `/api/v1/threads/{id}/usage` | The chat's model requests one by one, oldest first, for the last 30 days: `ts`, `model_id`, `input` (uncached), `cached`, `cache_write`, `output`, `cost` (`?limit=`, default 500, at most 5000) |
| `GET` | `/api/v1/threads/{id}/usage/summary` | What the chat and its agents used per model since it was created, and its age ([below](#a-chats-use-per-model)). `/whoami` says `"chat_usage": true` |
| `GET` | `/api/v1/threads/{id}/audit/commands` | The shell commands the chat's agent ran, newest first ([the activity log](#a-chats-activity-log); API level 7) |
| `GET` | `/api/v1/threads/{id}/audit/network` | The hosts the chat reached or was refused, the latest active first (the same) |

#### A chat's activity log

Both routes take `?q=` (commands, or hosts, holding this text, any case), `failed=1` (only what didn't end well), `limit=` (100, at most 500) and `tz=` (the time zone the days are counted in, `Europe/Berlin` or `GMT+02:00`; the server's without it; 400 for an unknown one). Filters, totals and grouping are the server's. Times are Unix ms. 404 for no such chat.

`audit/commands` answers `{commands, more, total, first, last, days}`. They are the chat's stored shell `tool_call` events, as its agent's harness reported them from inside the container: a script's own child commands aren't listed, and a hostile container could hide or fake entries.

- `commands[]`: `id` (the event's), `started`, `ms` (absent when its runner didn't say; `started` is then when the event was stored), `command` (up to about 16,000 characters, `cut: true` when the record holds only its start; 2,000 from older runners), `cwd` (when the call named one), `result` (`ok`, `failed`, `timed_out`, `stopped`), `exit`, `output` (as in the `tool_call`).
- `?before=<the last one's id>` reads the next page while `more`. `total`, `first`, `last` (starts) and `days` (`[{day, commands}]`, newest first) cover everything the filters keep, and are on the first page only.

`audit/network` answers `{hosts, more, total, connections, sent, received, days, logged_with, logged_with_title}`, recorded by the chat's egress proxies outside its container. A row is a host: no method, path, query, header or content is recorded, for plain HTTP either. Model requests, connected tools, web search and pushes run on the server and aren't listed.

- `hosts[]`: `host` (`""`: more hosts than the log keeps apart, past 50,000 rows), `port`, `via` (`container`, `browser`, `device`, `docker`), `first`, `last`, `connections`, `failed` (of them, refused or failed), `sent`, `received` (bytes), `open_ms`, `outcome` (`ok`, `refused`, `failed`, or `mixed`: some failed), `reason` (`allowlist`, `off`, `private`; `timeout`, `dns`, `closed`, `error`) with `why` in words, `stretches` (the newest 50) and `stretch_count`.
- A stretch joins connections to the host less than a minute apart that ended the same way: `first` (the first one's start), `last` (the last one's end), `connections`, `sent`, `received`, `outcome`, `reason`, `why`. `open_ms` adds up the stretches' lengths, so connections open side by side count once; for a host nothing got through to, it is the time waited.
- `?offset=` pages. While the chat works a host can move up between two reads, so a client drops repeats, and one that moved past the offset shows on the next read from the start. `total`, `connections`, `sent`, `received` and `days` (`[{day, hosts, connections}]`, by a host's latest activity) are on every page and cover everything the filters keep.
- A host with 0 connections was answered from the machine's image cache. A project secret in a host name is masked.
- `logged_with`: the chat is a consult agent, whose connections are logged with the chat it works in (this id and title).

With `format=jsonl` they answer JSON Lines instead: every command, or every stretch with its `host`, `port` and `via`, that the filters keep, newest first. With `failed=1` the stretches are the failed ones alone, where `hosts[]` has all of a host some of whose connections failed. `max_bytes=` stops after the last whole line that fits, and the last line is then `{"more":true}`.

The log stays when the chat is archived or done, and goes when it's deleted, by hand or by retention.

<!-- source: internal/api/audit.go, internal/core/audit.go, internal/core/netlog.go, internal/store/netlog.go -->

An **event** is:

```json
{"id": 1234, "project_id": "...", "thread_id": "...", "type": "assistant_text", "payload": {}, "ts": 1764300000000}
```

Most events are stored and have an increasing `id`. Some are **ephemeral**: sent live only, never stored, with `"ephemeral": true` and no `id` (for example `assistant_delta`, `reasoning_delta`, `tool_progress`, `chat_stats`, `build_log`, `feed` and `archive_deleted`).

The two `events` routes answer up to 5000 stored events with an id above `since` (default 0), oldest first. `last_event` answers `{"id": 1234}`.

### Connecting to the stream

`GET /api/v1/stream` takes:

- `?project=<id>`: only that project's events. Events that belong to no project (connections, machines, deleted projects) still come through. This is the only filter.
- `?since=<id>`: replay stored events after this id first.
- A `Last-Event-ID` header, which overrides `since`. Browsers' `EventSource` sends it on reconnect.

:::warning
Without `since` or `Last-Event-ID`, the stream first replays every stored event from the beginning. To follow only what's new, read `GET /api/v1/last_event` first and pass its id as `since`.
:::

The stream works like this:

1. Stored events after `since` are sent, in pages, oldest first.
2. One `ready` event marks the end of the replay. Its data is the last id sent: `{"last": 1234}`.
3. Live events follow, stored and ephemeral.
4. A `: ping` comment comes every 20 seconds, to keep connections open.

Each event is one SSE frame. Stored events carry an `id:` line; the event's `type` is inside the JSON, not in an `event:` line:

```text
id: 1234
data: {"id":1234,"project_id":"p1","thread_id":"t1","type":"assistant_text","payload":{"message_id":"m1","text":"Done."},"ts":1764300000000}

event: ready
data: {"last":1234}

data: {"id":0,"project_id":"p1","thread_id":"t1","type":"assistant_delta","payload":{"message_id":"m2","text":"Look"},"ts":0,"ephemeral":true}

: ping
```

If a client reads too slowly and falls behind, the server replays the stored events it missed; ephemeral ones in between are dropped. Reconnecting with the last `id` you saw never loses a stored event.

```sh
LAST=$(curl -s $SB/api/v1/last_event | jq .id)
curl -N "$SB/api/v1/stream?since=$LAST&project=<project id>"
```

### Event types

From the agent's runner inside the container: `run_started`, `run_finished`, `assistant_delta`, `assistant_text`, `reasoning_delta`, `reasoning`, `tool_call`, `tool_progress`, `todo_update`, `start_hook`, `runner`, `error`.

From the server: `agent_message`, `answer`, `approval`, `approval_resolved`, `archive_deleted`, `artifact`, `artifacts_deleted`, `backup`, `backup_config`, `build`, `build_log`, `chat_done`, `chat_stats`, `connection`, `container`, `context_cleared`, `context_compacted`, `egress_blocked`, `error`, `handoff`, `inbox_resolved`, `interjected`, `machines`, `mcp_auth`, `mcp_call`, `mcp_servers`, `media`, `memory_write`, `permission`, `project`, `project_mcp`, `project_deleted`, `pull_request`, `pushed`, `question`, `question_closed`, `rate_limited`, `relayed` (older servers only), `schedule_ran`, `skill_deleted`, `skill_saved`, `status`, `subagent_finished`, `subagent_started`, `thread`, `thread_deleted`, `tool_call`, `user_message`, `warning`.

Payloads vary by type and aren't a stable contract yet; read them from the stream.

<!-- source: internal/api/api.go:357-381, internal/api/api.go:436-444, internal/api/api.go:1009-1078, internal/store/store.go:910-918, internal/store/store.go:965-1009, internal/core/engine.go:137-162, internal/core/engine.go:264-303, internal/core/ctl.go:137-208, internal/core/ctl.go:297-301, internal/core/retention.go:117-142, runner/main.ts:173-440 -->

## Git connections and connecting GitHub

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/connections` | Connected GitHub and GitLab accounts |
| `POST` | `/api/v1/connections/gitlab` | Connect GitLab with a personal access token |
| `POST` | `/api/v1/connections/github` | Start connecting GitHub with a new GitHub App (`{name}`); answers a URL to open in a browser |
| `POST` | `/api/v1/connections/github/token` | Connect a GitHub account with a personal access token (`{name, token}`) |
| `PATCH` | `/api/v1/connections/{id}` | Rename a connection (`{name}`) and/or replace its token (`{token}`: + confirm) |
| `GET` | `/api/v1/connections/{id}/repos` | Repositories a connection can reach (`?q=` filters) |
| `DELETE` | `/api/v1/connections/{id}` | Forget a connection |
| `GET` | `/connect/github/start` | Browser page: sends you to GitHub to create the app |
| `GET` | `/connect/github/callback` | Browser page: GitHub returns here; the app is saved |
| `GET` | `/connect/github/installed` | Browser page: GitHub returns here after you install the app; offers to give the app Switchboard's icon |
| `GET` | `/connect/github/icon` | Browser page: how to give the GitHub App Switchboard's icon, with a link to each app's settings on GitHub (`?connection=<id>`: that connection's app only) |
| `GET` | `/connect/github/logo.png` | Switchboard's icon for the app's logo (PNG, 512 × 512) |

A **connection** is `{id, kind, name, base_url, account, created, ready, detail, settings, auth, expires, expiry, error}`. `kind` is `github` or `gitlab`. Tokens and keys are never returned.

- `name` is unique among connections (case-insensitive, at most 60 characters); a taken one is refused with `409`. Several GitHub accounts can be connected, each by its name.
- `auth` (GitHub): `app` (a GitHub App: `detail` links to choosing its repositories, `settings` to the app's page) or `pat` (a personal access token: `detail` links to GitHub's token settings).
- `expires` (a token): unix seconds when it expires; absent when it never does. `expiry`: `soon` (within 7 days), `expired`, or absent.
- `ready` is false, with `error` saying why, when a GitHub App isn't installed anywhere, or when GitHub rejects a token (revoked, expired, or a classic token without the `repo` scope). A token is checked with GitHub at most once a minute (at most 5 seconds each; a rate limit or an unreachable GitHub doesn't count against it).

`POST /api/v1/connections/github/token` takes `{"name": "Work", "token": "github_pat_..."}`. The token is checked with GitHub (its account and expiry; a classic token needs the `repo` scope) and answers `201` with the connection. A fine-grained token needs, on the repositories it's for: Contents read and write, Pull requests read and write, Issues read and write, Commit statuses read; and Workflows read and write to push changes to GitHub Actions workflows.

`PATCH /api/v1/connections/{id}` takes `{"name": "Personal"}`, `{"token": "..."}` or both, and answers `200` with the connection. A new token is checked first and must be the same account's (GitHub or GitLab); a GitHub App connection has no token to replace. The name and the token change together or not at all.

`POST /api/v1/connections/gitlab` takes `{"base_url": "https://gitlab.com", "token": "glpat-..."}`. `base_url` defaults to `https://gitlab.com` and must be `https`. The token is checked against GitLab before it's saved. It answers `201` with the connection.

`GET /api/v1/connections/{id}/repos` answers `{name, full_name, url, private, description}` for each repository. `url` is the HTTPS clone URL to put in a project's `repos`.

### The GitHub flow

GitHub connects through a private GitHub App created in your account. The browser does the GitHub part, so those pages can't carry anything secret; each step is authorised by a random, single-use `state` instead, valid for 20 minutes.

1. Your client calls `POST /api/v1/connections/github` and gets `{"url": "<server>/connect/github/start?state=..."}`.
2. It opens that URL in your browser. The page posts the app's manifest to GitHub, which asks you to confirm.
3. GitHub sends the browser to `/connect/github/callback`. The server saves the app, emits a `connection` event, and sends you on to install the app on your repositories.
4. After you install it (or change its repositories later), GitHub sends the browser to `/connect/github/installed`, which refreshes the connection and emits `connection` again.
5. That page also offers an optional step: download `/connect/github/logo.png` and upload it as the app's logo on its settings page on GitHub, which it links to (`https://github.com/settings/apps/<slug>`, or `https://github.com/organizations/<org>/settings/apps/<slug>` for an organization's app). GitHub has no API for an app's logo. `/connect/github/icon` shows the same step for apps connected earlier.

`/connect/github/installed`, `/connect/github/icon` and `/connect/github/logo.png` take no `state`: they only show what `GET /api/v1/connections` already does.

An expired or reused `state` shows "Link expired".

<!-- source: internal/api/api.go:608-648, internal/api/api.go:667-707, internal/core/connections.go:46-52, internal/core/connections.go:118-151, internal/core/connections.go:351-368, internal/core/connections.go:548-553, internal/store/store.go:1450-1458 -->

## Machines

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/machines` | The machine pool |
| `POST` | `/api/v1/machines` | Add a machine (+ confirm); answers its token and install command |
| `PATCH` | `/api/v1/machines/{id}` | Change name, labels, capacity or state |
| `GET` | `/api/v1/machines/{id}/usage` | A live snapshot: CPU, memory, disks, Docker |
| `GET` | `/api/v1/machines/{id}/storage` | What Switchboard keeps on the machine's disk, item by item, with the clean-ups each allows |
| `POST` | `/api/v1/machines/{id}/storage/clean` | Run one of those clean-ups |
| `DELETE` | `/api/v1/machines/{id}` | Remove a machine |
| `GET` | `/machine/install.sh` | The installer script a new machine runs (public) |

A **machine** in the list is `{id, name, labels, capacity, state, info, created, last_seen, online, running, orchestrators, removing}`. `state` is `active` or `draining`; `running` counts the chats live there that take its capacity: idle ones too, but not stopped or done ones whose container is still up (the machine's usage counts every chat container), nor the projects' orchestrators, which take none and are counted in `orchestrators` (an older server has no such field and counts them in `running`); `disk` (absent until there is one) is `{free, total, low}` in bytes from a reading in the last half hour, of the disk its images and chats go on, `low` below 5 GiB free; `info` is what the machine reported (`hostname`, `os`, `arch`, `cpus`, `memory_mb`, `version`, `build`, `tailscale_version` — the Tailscale installed there, empty when there is none or it can't be read). This computer is always in the pool, as `local`: it never says hello, so the server fills its `tailscale_version` in when it answers (reading this computer's own Tailscale); that value is not stored.

Three fields of `info` tell a [Mac](../how-to/mac-machines.md) from a Linux machine: `os` is `darwin`, `provider` is the Docker
app whose VM runs its chats (`docker-desktop`), and `cant` is what that kind of machine can never run, by
[resource kind](client-contract.md#chat-resources-docker-for-agents), with the reason to show (`{"android": "…"}`). `provider` and `cant` are absent on Linux.
The other figures (`cpus`, `memory_mb`) are the VM's.

`pressure` (absent offline, before the first sample, and from an older server) is how hard the machine is pressed, from its last sample (every 30 s):

```json
{"level": "busy", "reason": "5.1 of 32.0 GB memory available", "taken": 1798700000000,
 "cpu_percent": 71.5, "load": 9.2, "cores": 8, "memory_available": 5476083302, "memory_total": 34359738368,
 "cpu": {"some": 12.4, "full": 0}, "memory": {"some": 3.1, "full": 1.2}, "io": {"some": 3, "full": 0.4},
 "chats": {"memory": 19327352832, "memory_max": 30064771072}}
```

`level` is `ok`, `busy` or `high` and `reason` says why, to show as is (`""` when `ok`). `cpu_percent` is smoothed. `cpu`, `memory` and `io` are the kernel's pressure figures: the percent of the last 10 seconds in which some task, or all of them (`full`), stood still for want of it (absent where the kernel has none, and from an older machine). `chats` is the memory all chats' work takes there and [its ceiling](../how-to/add-machines.md#the-memory-chats-share), `0` for none (absent where it can't be read); where an install that isn't root's has two slices, the one nearest to its ceiling. It changes no placement. A `machines` event says when a level changes.

`outdated` (absent while the machine fits) is `{build, arch, self_update, reason, since}`: the machine said hello with another build or runner than the server's, and was refused and told to update itself. `build` is what it runs, `arch` its CPU, `since` the Unix time of the first refused hello. `self_update` is `false` for a machine on another CPU than the server's when the server has no release to download for it (a development build), or the machine runs a newer release than the server (it never goes back on its own): it must be updated by hand. `reason` (absent when there is nothing to say) is why, in a sentence to show; with `self_update` `true` it is why the machine's last try to update failed, or why the server couldn't download that CPU's release (both are tried again every 5 minutes). The next hello that fits clears it.

<!-- source: internal/core/machines.go (MachineOutdated, MachineView) -->

`POST /api/v1/machines` takes `{"name", "labels", "capacity"}`. `name` is required, up to 60 characters; `capacity` defaults to 4. It answers `201`:

```json
{"machine": {...}, "token": "sbm_...", "install": "<command>", "server": "<server>", "plain_ok": false}
```

The token is shown this once; the server keeps only its hash. Run the install command on the new machine and give it the token. On a release server it starts from that release's `scripts/add-machine.sh` on GitHub (`… | sh -s -- <version> <server>`), so it works before the machine is on the server's network; a development server's fetches its own `/machine/install.sh`. `plain_ok` is `true` when the server's main address is one of its mesh listeners' IP addresses: the install command then carries `--plain-ok` (a development server's: `SB_PLAIN_OK=1`), which lets the machine reach it over plain http on the mesh; a client that sets a machine up itself passes it on.

`PATCH /api/v1/machines/{id}` takes any of `{"name", "labels", "capacity", "state", "price", "docker_no_vm", "docker_cache_max"}`. `capacity` is 1 to 256; labels are lower-cased and de-duplicated. Setting `state` back to `active` cancels a pending removal. `docker_no_vm` (bool, off by default) turns on [Docker without a VM](../how-to/docker-for-agents.md#docker-without-a-vm) where the machine has no KVM; turning it off stops the machine's compose engines. It does nothing on a Mac, where Docker never has a VM of its own. `docker_cache_max` is how much the machine's [image cache](../how-to/docker-for-agents.md#the-image-cache) keeps, in bytes: `0` (the default, 20 GiB) or 1 GiB to 64 TiB.

`GET /api/v1/machines/{id}/usage` answers `{taken, hostname, os, kernel, arch, uptime_s, cpu, memory, disks, docker, pressure}` (`pressure` as on a machine in the list, read now). It answers `503` when the machine can't be read now (offline, restarting, out of date, or not Linux).

### A machine's storage

`GET /api/v1/machines/{id}/storage` answers what Switchboard keeps on that machine's disk. The machine measures it (a walk of its data directory, Docker's image and build cache figures; up to two minutes on a big machine); the server keeps the answer a minute, adds the chats' and projects' states and decides which clean-ups each item allows. `?refresh=1` measures again now. Every size is in bytes.

```json
{
  "taken": "2026-12-08T08:35:32Z",
  "partial": false,
  "disk": {"path": "/var/lib/docker", "total": 509943480320, "used": 346139385856, "free": 145273102336},
  "totals": {"images": 4261820914, "build_cache": 0, "projects": 16781312, "chats": 6291456, "other": 450560, "reclaimable": 99977040, "tidy": 6291456},
  "images": [{"id": "sha256:…", "names": ["127.0.0.1:45497/sb/p-pj_e5ff009473:0123456789ab", "127.0.0.1:45497/sb/p-pj_e5ff009473@sha256:…"],
              "project": "pj_e5ff009473", "project_name": "Harbor Lights", "kind": "project", "current": false, "in_use": false,
              "size": 4100000000, "unique": 30020000, "created": "2026-12-08T08:30:11Z",
              "clean": {"ok": true, "note": "an earlier build: no chat starts from it now"}}],
  "build_cache": {"size": 0, "reclaimable": 0, "clean": {"ok": false, "why_not": "nothing to clear"}},
  "projects": [{"id": "pj_807ab23ae8", "name": "Inactive", "size": 13635584,
                "parts": {"repos": 5242880, "upstream": 0, "cache": 8388608, "build": 4096, "other": 0},
                "chats_here": {"running": 0, "held": 0, "freed": 2}, "last_active": "2026-12-01T10:00:00Z",
                "clean": {"ok": true, "note": "its copy and image here go; …"}, "clean_cache": {"ok": true, "note": "…"}}],
  "chats": [{"id": "t_mach1", "title": "", "project": "", "state": "deleted", "size": 6291456,
             "parts": {"work": 0, "scratch_cache": 6291456, "renders": 0, "home": 0},
             "clean_cache": {"ok": true, "note": "motion and recording caches and stills: …"}}],
  "other": [{"name": "assets", "size": 450560}, {"name": "tmp", "size": 0}],
  "foreign_images": [{"names": ["moby/buildkit:buildx-stable-1"], "size": 220000000}]
}
```

- `disk` is the filesystem Docker keeps its images on. `partial` is true when part of the walk ran out of time or couldn't read a folder (it then measures it as root in a throwaway container); a project or chat with `"partial": true` is at least that big.
- `images` are Switchboard's: labelled `switchboard=1` and named as Switchboard names them (`switchboard/base:<hash>`, `switchboard/p-<project>:<hash>`, or a pull's registry name), or untagged leftovers of its builds (`names` empty). One per image id with all its names. `unique` is what removing it frees (the layers no other image shares), `size` the whole image. `kind` is `base` or `project`; `current` means chats starting here use it; `current_unknown` (only when true) means that can't be told now (the server can't read its base image: no clean-up then); `pulled` means it came from the server's registry rather than being built there; `in_use` means a container uses it. `totals.images` counts each shared layer once, so it is about, not exactly, the sum.
- An image is offered for clean-up only when it is this server's or machine's own: every name of it is one its pulls gave (under its own registry proxy) or its builds gave, labelled with its host (`switchboard.host`). On the server itself an earlier base image is never offered: another Switchboard on the same Docker (a test server, another version) may build on it.
- `projects[].parts`: `repos` (mirrors), `upstream`, `cache` (package caches), `build` (image build files), `other` (memory, skills). `chats_here` counts the project's chats on this machine: `running`, `held` (finished or not, still holding a workspace) and `freed`; `last_active` is the newest of them (empty when none).
- `chats[].state` is `running`, `idle`, `done`, `archived`, `deleted` (a folder whose chat is gone: the next sweep removes it), or `unknown`. `parts`: `work`, `scratch_cache` (motion and recording caches and stills: made again when needed), `renders` (videos and recordings in `/work/.scratch`: listed, never cleaned), `home`.
- Each `clean`, `clean_cache` is `{ok, note}` (what the clean-up costs later) or `{ok: false, why_not}`.
- `totals.reclaimable` is what the offered clean-ups would free together, but for what chats start from (the current images of projects used there, package caches: offered item by item, not counted), plus every chat's stopped disk (each offered: **Free disk**).
- `build_cache.stale` (additive, omitted when 0) is the part of the build cache unused for a day: what `tidy` prunes of it.
- `totals.tidy` (additive) is about what `tidy` frees now: earlier images and the images of projects no chat needs there, the build cache unused for a day, copies no chat needs (on machines), chat folders whose chat is gone, and the stopped Docker, browser and device disks of done and archived chats and of idle chats stopped for a day. Clients show it, when present, as what Tidy frees.

It answers `503` `{"error"}` when the machine can't be measured now (offline, restarting), and `409` `{"error": "update this machine …"}` when the machine runs a Switchboard from before storage reports.

`POST /api/v1/machines/{id}/storage/clean` takes `{"kind", "id"}` and answers `{"freed": <bytes>, "done": "<what it did>"}`:

| `kind` | `id` | What goes |
|---|---|---|
| `image` | the image's `id` | that image, all its names (never forced: a container using it keeps it) |
| `project` | project id | the project's copy, package cache, image build files and images on that machine; refused on the server itself (`local`: it holds the project's repositories and memory) and while one of its chats runs or keeps its workspace there |
| `project_cache` | project id | the project's package cache there |
| `chat_cache` | chat id | the chat's motion and recording caches and stills (videos, recordings and compositions stay); refused while it runs |
| `build_cache` | — | Switchboard's own Docker build cache there |
| `tidy` | — | the regular tidy-up, now: chats and projects the machine no longer needs, earlier images, oversized package caches, the build cache, the stopped disks of done and archived chats and of idle chats stopped for a day, chat folders whose chat is gone; never the current images of projects used there, the shared registry or package caches under their cap |
| `resource_disk` | `<chat>/<kind>` | a chat's Docker VM disk (its images, containers, volumes); refused while it runs |
| `resource_shared` | the item's `id` | the machine's VM image; refused while a VM uses it (built again on next use) |

A clean-up the current report doesn't offer is refused with `409` `{"error": "<why_not>"}`; the machine checks again when it runs it (a chat that started meanwhile refuses it). `build_cache` and `tidy` need no report: they work while measuring is slow or failing. An unknown `kind` answers `400`. A clean-up measures again on the next `GET`. `freed` for images is the size the report gave of the images it did remove (Docker frees them lazily); for files, what was removed. When a machine's clean-up outlasts the server's wait (3 minutes; a tidy 10), it goes on there: the answer is `200` with `freed` `0` and a `done` saying so; measure again later to see what it freed.

`DELETE /api/v1/machines/{id}` drains the machine: it takes no new chats, and leaves the pool once its chats are done. With `?force=1` it goes now: its chats stop and its token stops working at once. It answers `{"removed": true}` when the machine is already gone, `false` while it drains. This computer (`local`) can be drained but not removed.

<!-- source: internal/api/machines.go:18-140, internal/core/machines.go:249-276, internal/core/machines.go:380-460, internal/store/machines.go:18-38, internal/core/hostusage.go:27-77, internal/core/storage.go, internal/core/storagereport.go, internal/machine/storage.go -->

## Chat resources (Docker for agents)

What runs beside the chats (today: each chat's Docker VM), per chat, project and machine. The objects and the rules for clients are in the [client contract](client-contract.md), "Chat resources"; the feature is [Docker for agents](../how-to/docker-for-agents.md).

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/threads/{id}/resources` | A chat's resources (`?tree=1`: its agents' too) |
| `POST` | `/api/v1/threads/{id}/resources/{kind}/stop` | Stop one, its disk kept; the agent is told |
| `DELETE` | `/api/v1/threads/{id}/resources/{kind}/disk` | Free its disk (`409` unless stopped or failed) |
| `GET` | `/api/v1/projects/{id}/resources` | The project's resources, the shared items, totals, and its machines' readiness |
| `POST` | `/api/v1/projects/{id}/resources/{kind}/prepare` | Prepare now, on the project's machines (`{machines?}`) |
| `POST` | `/api/v1/projects/{id}/resources/stop` | Stop all of the project's |
| `GET` | `/api/v1/machines/{id}/resources` | A machine's resources, shared items, totals and capability |
| `POST` | `/api/v1/machines/{id}/resources/stop` | Stop all on the machine |
| `POST` | `/api/v1/machines/{id}/resources/setup` | Check again and set up again (`{kind}`) |
| `DELETE` | `/api/v1/machines/{id}/resources/shared/{item}` | Remove a shared item (the VM image) |
| `GET` | `/api/v1/resources` | Everything, every machine |
| `GET` | `/api/v1/resources/setup` | Each machine's set-up state, per kind |
| `POST` | `/api/v1/resources/setup` | Set up on every machine that can (`{kind, machines?}`) |
| `GET`, `PUT` | `/api/v1/settings/resources` | `{docker_keep, android_keep, android_idle_quiet_min, browser_on, browser_memory_gb, browser_disk_gb, browser_idle_quiet_min}`: new machines set them up; the browser's server-wide settings |
| `GET` | `/api/v1/threads/{id}/resources/android/screen` | The live screen of a chat's Android device (records; the `Switchboard-Client-Api` header required) |
| `PUT` | `/api/v1/machines/{id}/resources/android-limit` | `{limit}`: the machine's Android devices at once (0: no limit) |
| `POST` | `/api/v1/threads/{id}/resources/browser/start` | Start a live chat's browser with the project's options; ends the hold of the user's own Stop (`409`: the project's browser is off, or the chat isn't running) |
| `GET` | `/api/v1/threads/{id}/resources/browser/screen` | The live view of a chat's browser (records, with the action log; the `Switchboard-Client-Api` header required) |
| `POST` | `/api/v1/threads/{id}/resources/browser/control` | Take control of the chat's browser or hand it back (`{action:"take", viewer[, control]}` / `{action:"release", control}`), one viewer at a time: `409` held by another viewer or not running, `400` no client header or not watched ([contract](client-contract.md#take-control)) |
| `POST` | `/api/v1/threads/{id}/resources/browser/input` | The controlling viewer's input (`{control, seq, m, events}`): `204`; `409` not in control, `429` too fast or too much text, `400` not an input message ([contract](client-contract.md#take-control)) |
| `PUT` | `/api/v1/machines/{id}/resources/browser-limit` | `{limit}`: the machine's browsers at once (0: no limit) |

A project's `docker` (`on` or `off`), `android` (`on` or `""`), `android_api`, `android_profile`, `browser` (`on`, `off` or `""`: the server's default), `browser_shape` and `browser_webgl` are set with `PATCH /api/v1/projects/{id}`. Android's set-up (`{kind: "android", accept_license, apis}`) and the screen's records are in the [client contract](client-contract.md), "Android devices"; the browser's in "Agents' browser" and "The live screen". The machine storage report has the resources' disks (`resources`), with the clean-up kinds `resource_disk` (`id` `<chat>/<kind>`, refused while it runs) and `resource_shared` (the VM image, refused while a VM uses it).

<!-- source: internal/api/resources.go, internal/core/resources.go -->

## Backups and restoring

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/backup` | The backup settings, what happened last, the job under way and a warning |
| `PUT` | `/api/v1/backup/destination` | Test and save where backups go; the first time, answers the new backup key |
| `PUT` | `/api/v1/backup/schedule` | Change when backups run and how many are kept |
| `POST` | `/api/v1/backup/enable` | Turn backups on (finishing the setup, or resuming after a restore) or off |
| `POST` | `/api/v1/backup/forget` | Forget the backup settings and key |
| `POST` | `/api/v1/backup/test` | Test a destination without saving it |
| `POST` | `/api/v1/backup/run` | Back up now (in the background) |
| `GET` | `/api/v1/backup/list` | The backups at the saved destination |
| `POST` | `/api/v1/backup/verify` | Check a stored backup (in the background): download, decrypt and check every file, restoring nothing |
| `POST` | `/api/v1/restore/list` | The backups at a destination, for a server not set up yet |
| `POST` | `/api/v1/restore` | Restore a backup into this server (only an empty one) and restart into it |
| `GET` | `/api/v1/restore` | The backup, check or restore under way (or the last one) |

Backups go to S3-compatible storage, encrypted with a key the server makes ([Back up and restore](../how-to/backup-restore.md)). A destination is `{endpoint, region, bucket, prefix, access_key, secret_key, path_style}` (`region` defaults to `us-east-1`, `"auto"` for R2; `path_style` for MinIO and most self-hosted storage). The storage credentials and the key are sent once and stay on the server: no answer carries `secret_key` or the key, except the new key, once, when backups are set up.

**`GET /api/v1/backup`** answers `{settings, status, job, next, warning, empty, schema, build}`:

- `settings`: `configured` (a destination is saved), `enabled`, `endpoint`, `region`, `bucket`, `prefix`, `access_key`, `path_style`, `daily`, `hour` (0–23, the server's time), `keep` (the newest N), `paused` (after a restore, until resumed), `key_id` (a fingerprint of the key, to tell keys apart) and `key_saved` (the setup was finished). Before any setup: `daily: true`, `hour: 3`, `keep: 14`, `region: "us-east-1"`.
- `status`: `last_success` and `last_failure` (`{at, name, size, files, seconds, error, skipped}`, `skipped` listing shared repositories that couldn't be copied), and `last_attempt` (ms).
- `job`: as `GET /api/v1/restore` below. `next`: the next scheduled backup (ms), when backups are on, daily and not paused. `warning`: something to show ("The last backup failed: …", "The last backup is 3 days old.", paused after a restore), or missing.
- `empty`: nothing is set up on this server, so a backup can be restored into it. `schema` and `build`: this server's database schema and build.

**Setting up.** `PUT /api/v1/backup/destination` takes a destination plus `daily`, `hour`, `keep` (each optional), and `key` (a key of the user's own; otherwise one is made). It tests the storage first (`the storage didn't pass the test: …`) and answers `{ok, key, key_id}`. Until the setup is finished, each call makes a new key and answers it (the only time it is shown); backups stay off. Then `POST /api/v1/backup/enable` `{on: true, key_id}` with the `key_id` the user saw finishes it (`the backup settings changed since this key was shown: set backups up again` if another setup came between). After that, `key` is empty, and moving backups to another destination needs `current_key` (`changing where backups go needs the current backup key`): an Owner device alone mustn't be able to send its backups, all its secrets, somewhere else. An unchanged destination may leave `secret_key` empty to keep the saved one (in `/backup/test` too).

**Running them.** `PUT /api/v1/backup/schedule` `{daily, hour, keep}` (`keep` is held to 1–1000; an `hour` outside 0–23 is ignored) needs no key. `POST /api/v1/backup/enable` `{on: false}` turns them off and keeps the destination; `{on: true}` also resumes backups paused by a restore. `POST /api/v1/backup/forget` `{current_key}` removes the settings (the key is needed once the setup was finished). `POST /api/v1/backup/run` starts a backup and answers `{ok: true}` at once (`backups are off: …`, `backups are paused since this server was restored: …`, or `a backup is already under way`); its end is the `backup` event `{ok, name}` or `{ok: false, error}`. Settings changes send `backup_config` `{change: "destination" | "on" | "off" | "forgotten", where}`. `GET /api/v1/backup/list` answers `[{name, created, schema, build, size}]`, newest first. `POST /api/v1/backup/verify` `{name}` starts a check; follow it in `job`.

**Restoring** works only into a server with nothing set up yet (no projects, chats, models or machines); a server in use answers `this server is already in use …` (replace one with `swbctl restore -force` on it). `POST /api/v1/restore/list` takes a destination and answers its backups as above. `POST /api/v1/restore` `{…destination, key, name}` checks the backup (one made by a newer Switchboard is refused: update this server first), downloads it, and restarts the server into it; a server that can't restart itself answers ``this server can't restart itself: restore with `swbctl restore` instead``. Restored backups stay paused until resumed. `GET /api/v1/restore` answers `{job}`: `{kind: "backup" | "verify" | "restore", phase: "preparing" | "uploading" | "downloading" | "checking" | "finishing" | "restarting" | "done" | "failed", name, done, total, started, finished, error, result}`, or `{job: null}`. One job runs at a time (`a backup is already under way`, `a check …`, `a restore …`).

<!-- source: internal/api/backup.go, internal/core/backup.go, internal/core/restore.go, internal/backup/s3.go, internal/backup/names.go -->

### The vault key

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/vault` | The vault key's metadata (Owner): never a key's text |
| `POST` | `/api/v1/vault/export` | The `.sbvk` file: the key in use and the retired keys (Owner + confirm) |
| `POST` | `/api/v1/vault/export/ack` | The client kept that file: the export counts (Owner) |
| `POST` | `/api/v1/vault/rotate` | A new key: everything sealed is re-sealed under it (Owner + confirm) |
| `POST` | `/api/v1/vault/retired-keys/forget` | Forget retired keys (Owner + confirm) |

The vault key seals every stored credential and is kept out of the backups, so a restore asks for it ([security model](../concepts/security-model.md)). These are the hardening's admin routes: an unpaired caller gets `401 pair_required`.

**`GET /api/v1/vault`** answers `{key_id, rotating, exported_at, exported_stale, old_keys, retired_keys, format}`: `key_id` is the fingerprint of the key in use; `rotating` says a rotation is under way or didn't finish (the server's next start adopts or discards it); `exported_at` (ms, `0`: never) is when a client last **acknowledged** an export as kept, and `exported_stale` says that export was under a key rotated away since (it can't restore later backups); `retired_keys` is `[{key_id, created}]`, the keys rotations left behind, oldest first (`[]` when none; `created` is when the rotation kept it), and `old_keys` their count; `format` is `"sbvk1"`.

**Exporting.** `POST /api/v1/vault/export` (body `{}`) answers the file, `Cache-Control: no-store`, as an attachment: `{format: "sbvk1", instance, key_id, created, keys: [{key_id, key, created}]}`, the key in use first. It is audited, but it doesn't count as an export yet: the server records it as the export it prepared last. Once the file is written and synced to disk, the client sends `POST /api/v1/vault/export/ack` `{key_id, created}` — the file's own — and gets the `GET /api/v1/vault` object, with `exported_at` now set. The acknowledgement needs no confirm; it counts only for the last export prepared under the key still in use: anything else (a rotation since, another export since, or none) is `409 {"error": "export_stale", "detail": …}` and records nothing — export again. A body without `key_id` or `created`, or one that isn't JSON, is a 400. A download that never landed therefore never reads as a kept key.

**Rotating.** `POST /api/v1/vault/rotate` (body `{}`) answers `{ok: true, key_id}` with the new key's fingerprint. It runs in the backup job's slot (`a backup is already under way`, …), and is refused while a previous rotation is unresolved (`a previous rotation didn't finish: … restart the server first`). The old key is kept, sealed under the new one, for the archives it still opens; export again afterwards.

**Forgetting retired keys.** `POST /api/v1/vault/retired-keys/forget` takes exactly one of `{"key_ids": ["…"]}` and `{"all": true}` and answers `{ok: true, forgotten: n, retired_keys: [{key_id, created}]}` (what is left). An archive sealed under a forgotten key can't be restored with this server's exports any more (only with an older `.sbvk` that still holds it). The key in use can't be forgotten (400); an id that isn't a retired key is a 404 and nothing is forgotten; a body with both, neither, or an empty id is a 400. While a rotation is under way or unresolved it answers `409 {"error": "rotation in progress", "detail": …}`, and no rotation starts while it runs. Audited.

<!-- source: internal/api/vault.go, internal/core/vault.go (VaultStatus, VaultExport, VaultExportAck, ForgetRetiredVaultKeys), internal/store/vault.go -->

## Server update and restart

| Method | Path | What it does |
| --- | --- | --- |
| `PUT` | `/api/v1/server/update/swbctl` | Upload the new binary (Owner) |
| `PUT` | `/api/v1/server/update/swbctl.sig` | Upload its release's signed manifest (every server but a development build requires it; Owner) |
| `POST` | `/api/v1/server/update` | Install the uploaded server and restart into it (Owner + confirm) |
| `POST` | `/api/v1/server/restart` | Restart into what's installed now |

This is how a client updates a server to a newer release it has (the desktop: the swbctl it pins, from `swbctl release fetch`). An update is one file, `swbctl` (the server, the machines' binary and the CLI). Upload the raw binary as the body of `PUT /api/v1/server/update/swbctl`, at most 512 MB, built for the server's CPU (`arch` in `whoami`). Then `POST /api/v1/server/update` with `{"version": "<the build you uploaded>", "binary_sha256": "<its SHA-256, hex>", "sig_sha256": "<swbctl.sig's>"}`. The uploads are an Owner's staging and need no confirmation; the POST is the one confirmed request of an update (`whoami` says `"update_one_confirm": true`; an older server confirms each upload too), and the hashes bind that confirmation to the staged bytes: a POST whose hashes aren't what is staged is refused (`staged_changed`), and one without them (an older client) installs only what its own device staged; add `"prerelease": true` to move a server that runs a release (`1.0.0`) to a pre-release (`1.1.0-rc.1`) on purpose: without it that is refused (`prerelease`). A server that is a pre-release itself (an rc, or a development build) needs no flag.

**Signed releases.** A server installs only a signed release unless it is a development build (its `version` is `dev` or has a `dev` pre-release identifier, like `1.0.1-dev.5+g1a2b3c4`) started with `swbctl serve -allow-unsigned-updates` (a release such as `1.0.0`, any other stamp such as `1.0.0+local`, and a development build without the flag all require it). Such a server installs only a release, and never one older than itself (`release … is older than this server (…): a server never goes back to an older release through the API …`; or, when its own version can't be ordered, it refuses every update): upload, as `PUT /api/v1/server/update/swbctl.sig`, the release's `manifest.json` and `manifest.json.sig` in one JSON body, at most 1 MB:

```json
{"manifest": "<base64 of manifest.json's exact bytes>", "signature": "<the line of manifest.json.sig>"}
```

`swbctl release fetch` writes this file for you (`update_sig` in its result). The server checks, before it runs the upload at all, that the signature verifies with a release key built into the server, that the manifest is the `version` you named, and that the uploaded binary's SHA-256 and size are the manifest's for the server's CPU. Otherwise the update is refused with the reason (`this server (1.0.0) isn't a development build, so it installs only a signed release: …`, `the release's signature doesn't verify …`, `the uploaded swbctl isn't release 1.0.0's for linux/amd64 …`). A signed release older than the server is refused (`older_than_server`). A development server started with `-allow-unsigned-updates` takes any upload and ignores `swbctl.sig`. See the [access decisions](../concepts/access-decisions.md).

Any other file name is refused with `an update carries swbctl (and its release's swbctl.sig) only`. The names an app from before the single binary uploads, `switchboardd` and `sbctl`, are refused with `this app is older than the server: update the app`. A `POST` with nothing uploaded answers `upload swbctl first`.

The server then runs the upload's `version` command to check that it runs on this CPU and is the version you named. It then keeps the running binary beside itself as `swbctl.prev` (and its `swbctl.sig` as `swbctl.prev.sig`) until the new build answers its own `/health`, when they become `swbctl.old` and `swbctl.old.sig` (the last known-good build, to go back to by hand), puts the upload in its place atomically with the uploaded `swbctl.sig` beside it as `swbctl.sig` (served to machines as `GET /machine/v1/binary.sig`), and restarts into it (`swbctl serve` with the same arguments). It answers `202` `{"version": "..."}` just before restarting. Running chats keep running; machines take the new build when they reconnect. A server installed by a package refuses: update the package, then call `POST /api/v1/server/restart` (which answers `202` `{}`).

**One upload at a time.** While one upload is being received, another (`swbctl` or `swbctl.sig`) is refused with `409` and the code `upload_busy`; an upload that sends nothing for 60 seconds, or takes more than 30 minutes in all, is cut off. An install removes its own upload, installed or refused, and the server clears what an earlier run left in its upload folder (`<data>/update`) when it starts. Uploading the very build the server runs (the same SHA-256 and size) is refused with `already_running`: installing it again would push the last known-good build out of `swbctl.old`.

**Refusal codes.** Every refusal above answers `400` (`upload_busy`: `409`) with `{"error": "<the reason, in words>", "code": "<a code>"}`. The words may change between releases; a code never changes its meaning, and new ones may be added, so a client maps the codes it knows to its own words and shows something general for one it doesn't (and, for a server from before the codes, falls back to the words). Other failures (bad JSON, a disk error) answer `{"error"}` without a code, as before.

| `code` | Meaning |
| --- | --- |
| `app_older` | The upload is `switchboardd` or `sbctl`: an app from before the single binary. Update the app. |
| `unknown_file` | Any other upload name. |
| `too_big` | The upload is over 512 MB, or `swbctl.sig` over 1 MB. |
| `no_upload` | `POST` before `swbctl` was uploaded. |
| `unsigned` | No `swbctl.sig`, and the server takes no unsigned update (a release, or a development build started without `-allow-unsigned-updates`). |
| `bad_sig` | `swbctl.sig` isn't a manifest and an Ed25519 signature. |
| `untrusted_key` | The signature isn't by a release key this server trusts, or the key may not vouch for that version (a retired key). |
| `bad_manifest` | The signed manifest doesn't read. |
| `manifest_mismatch` | The upload isn't the manifest's binary for the server's CPU (its SHA-256 or size differs, or the release has none for it). |
| `version_mismatch` | The signed manifest is another release than the `version` asked for. |
| `older_than_server` | A downgrade: a server never goes back through the API. |
| `prerelease` | A pre-release for a server that runs a release, without `"prerelease": true`. |
| `unordered_version` | The server's own version can't be ordered, so it takes no update through the API. |
| `trial_open` | The last update hasn't answered its own `/health` yet. |
| `doesnt_run` | The upload doesn't run on this CPU, or says another version. |
| `already_running` | The upload is the very build the server runs now: nothing to install. |
| `staged_changed` | The staged `swbctl` or `swbctl.sig` isn't the one the POST's `binary_sha256` or `sig_sha256` names (or a POST without them: another device staged it): upload it again. |
| `upload_busy` | Another upload is being received (`409`): try again once it's done. |
| `not_restartable` | This server can't restart itself. |
| `package` | A package installed this server: update the package. |

<!-- source: internal/api/update.go -->

## Web search

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/websearch` | The web search settings and the backend's status |
| `PUT` | `/api/v1/websearch` | Change the settings |
| `POST` | `/api/v1/websearch/test` | Run a search (no chat: no rate limit, no cache) |
| `POST` | `/api/v1/websearch/restart` | Recreate the built-in SearXNG; `{"update": true}` downloads the pinned image again first |

`GET` answers `{mode, url, auth_kind, auth_user, proxy, has_secret, state, healthy, version,
pinned_version, image, up_to_date, container, engines, last_error, last_error_at}`. `state`
is `off`, `not_started` (it starts with the first search), `starting`, `running`,
`unhealthy`, `stopped`, `error` or `external` (your own instance). The password or token is
never returned, only `has_secret`.

`PUT` takes `{mode, url, auth_kind, auth_user, auth_secret, proxy}` (see
[Settings → Web search](settings.md#web-search)) and answers the new status. Switching to
`builtin` starts the instance in the background; switching away removes it.

`POST /websearch/test` takes the tool's parameters (`query`, and optionally `category`,
`time_range`, `site`, `limit`, `page`) and answers `{results: [{title, url, snippet, engines,
published}], unresponsive, took_ms, text}`, where `text` is what an agent would read. A
first search can take a minute while the image downloads.

`POST /websearch/restart` waits until the instance answers (or fails) and answers the status.

<!-- source: internal/api/websearch.go; internal/core/websearch.go (WebSearchStatus, SetWebSearch, TryWebSearch, RestartWebSearch) -->

## Connected tools (MCP servers)

[Connected tools](../concepts/connected-tools.md) are remote MCP servers the control plane calls for agents. A server is **global** (`project_id` empty: for every project when its `global_on` switch is on, else only for projects that switch it on) or **one project's own** (`project_id`: that project only, deleted with it). Each project can switch a global server on or off for itself and sets a policy per tool. The rule is in [Which projects get a server](../concepts/connected-tools.md#which-projects-get-a-server).

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/mcp/catalog` | The built-in presets and the preferred callback port |
| `GET` | `/api/v1/mcp/servers` | Every server (global, and each project's own), with its status and who uses it |
| `POST` | `/api/v1/mcp/servers` | Add a server, global or a project's own (`201`) |
| `PATCH` | `/api/v1/mcp/servers/{id}` | Switch a global one on or off for every project; rename it, replace its key or client id, change its address or timeout |
| `DELETE` | `/api/v1/mcp/servers/{id}` | Sign out (best effort) and remove it, with every project's choices and tool policies for it |
| `POST` | `/api/v1/mcp/servers/{id}/auth` | Start a browser sign-in |
| `DELETE` | `/api/v1/mcp/auth/{state}` | Cancel a sign-in |
| `POST` | `/api/v1/mcp/auth/complete` | Finish a sign-in |
| `POST` | `/api/v1/mcp/servers/{id}/disconnect` | Sign out and drop the sign-in; the server stays (status `new`) |
| `POST` | `/api/v1/mcp/servers/{id}/refresh-tools` | Read its tool list again: `{added, removed, changed}` |
| `GET` | `/api/v1/projects/{id}/mcp` | The servers a project sees (every global one, and its own), whether each is on for it, each tool's policy, and what they cost its agents' instructions |
| `PUT` | `/api/v1/projects/{id}/mcp/{server}` | Switch a server on or off for the project, set tools' policies |
| `DELETE` | `/api/v1/projects/{id}/mcp/{server}` | Forget the project's choices for a global server: its switch (it follows `global_on` again) and its tool policies |
| `GET` | `/api/v1/projects/{id}/mcp/calls?limit=&before=` | The project's call log, newest first |

**The catalog.** `GET /mcp/catalog` answers `{presets: [{id, name, url, auth, notes, alternatives?, header?, scheme?, key_help?}], callback_port: 33418}`. `auth` lists the ways to sign in, the preferred first (`oauth`, `header`). The presets are `atlassian` ("Jira and Confluence", `https://mcp.atlassian.com/v1/mcp/authv2`, with `https://mcp.atlassian.com/v2/mcp` as an alternative: Atlassian's own documents disagree on the endpoint), `linear` (`https://mcp.linear.app/mcp`, browser or key) and `github` (`https://api.githubcopilot.com/mcp/`, a key first, or a client id you registered).

**A server** is `{id, name, slug, url, preset, auth, status, status_detail, account, era, issuer, scope, project_id, global_on, tools_fetched, last_refresh, timeout_s, created, updated, tool_count, listed, projects, off_in, host, has_key, header?, scheme?, client_id?, client_how?}`:

- `slug` is the name agents type (`jira`), made from `name`, unique among all servers (a second project's own "Jira" is `jira-2`).
- `project_id` is empty for a global server and the owning project's id for a project's own; `global_on` is a global server's switch for every project (always `false` for a project's own).
- `auth` is `oauth` (a browser sign-in), `header` (a key or token) or `none`.
- `status` is `new` (not signed in), `connected`, `needs_auth` (sign in again; `status_detail` says why) or `error`.
- `era` is the protocol generation the server speaks (`modern`, `legacy`, or `""` before the first call); `issuer` and `scope` are the sign-in's authorization server and granted scopes.
- `projects` lists the ids of the projects whose agents get it (with network access); `off_in`, for a global server, the projects that switched it off for themselves; `listed` is how many of its tool names agents' instructions list at most (40).
- `scope` is the OAuth scopes the sign-in was granted, not where the server is used.
- `has_key`, `header` and `scheme` describe a key (never its value); `client_id` and `client_how` describe the client Switchboard signs in as (never a client secret).

No token, key or client secret is ever returned.

**Add.** `POST /mcp/servers` takes `{name, url, preset?, auth, header?: {name, scheme, value}, client?: {id, secret?}, scope?, global_on?}`:

- `scope` is `global` (the default) or `project:<id>`, that project's own (`no project "…"` when it doesn't exist; checked before the address). `global_on` switches a global server on for every project at once; it defaults to `false`, so a client that doesn't send it adds a server no project gets until one switches it on, as before scopes existed. A project's own server starts on in its project.
- `url` must be `https://`, carry no user name or password, and resolve to a public address (checked when saved and again at every connection). Otherwise: `this address isn't public: connected tool servers must be on the public internet`.
- With `auth: "header"`, `header.scheme` is `bearer`, `basic` (the value as `user:token`) or `raw`, and `header.name` defaults to `Authorization` (letters, digits and `-`, at most 64; not `Host`, `Cookie`, `Accept`, `Content-*`, `Mcp-*`, `Connection`, `Transfer-Encoding` or `User-Agent`). The key is tested at once by listing the server's tools; a refused key means nothing is saved (`the server refused the key: check it and try again`).
- With `auth: "oauth"`, `client` is a client id (and secret, if the service gave one) you registered with the service: needed when it offers no automatic registration, such as GitHub.

**Change.** `PATCH /mcp/servers/{id}` takes any of `{global_on, name, url, header, client, timeout_s}`. `global_on` is refused for a project's own server ("this server is one project's own: switch it on or off in that project"). `timeout_s` is 10 to 300. Changing `url` drops the sign-in, the client registration, the tool list and every project's tool choices for it (they were made for the old server's tools): the server goes back to `new`, or for a key to `needs_auth` with "Enter the key again for the new address". `client` can be set only on a server that signs in in the browser; a new client id means signing in again.

**Sign in.**

1. `POST /mcp/servers/{id}/auth` with `{callback_url}` answers `{url, state, callback_url, scopes, issuer}`. `callback_url` must be exactly `http://127.0.0.1:<port>/callback` or `http://localhost:<port>/callback`, with a port of 1024 or more. The server finds out how the service signs in, registers Switchboard with it if needed, and prepares the request (PKCE). Show `scopes` before you open `url` in a browser.
2. The browser comes back to the callback with `code`, `state` and maybe `iss` or `error`. Send them all: `POST /mcp/auth/complete` with `{state, code, iss?, error?}`. Pass `iss` only when the browser got one: an absent `iss` and an empty one aren't the same. Or, when the browser can't come back (another device, `swbctl`), send the address it ended on: `{redirect: "http://127.0.0.1:33418/callback?code=…&state=…"}`.
3. It answers the server, now `connected`, with its tools read.

A `state` works once, for 10 minutes; at most 16 sign-ins wait at a time. `DELETE /mcp/auth/{state}` cancels one. A client id you entered — and Switchboard's own client ID metadata document, for services that accept one instead of registration (ElevenLabs) — works only with the callback port 33418.

**Projects.** `GET /projects/{id}/mcp` answers `{servers, network, permission, context}`. `servers` are every global server and the project's own (never another project's), each the server above plus `{enabled, choice, tools, allowed, asked, off}`: `enabled` is whether the project's agents get it (network aside), `choice` the project's own switch (`on`, `off`, or `""` when it made none and follows `global_on`; a project's own server without a choice is on). `context` is `{servers, tools, chars}`: how many servers and tool names the index in its agents' instructions lists, and its length (all `0` with no network). Each tool is `{name, title, description, read_only, destructive, too_large, policy, new, changed}`. `policy` is `allow`, `ask` or `off`; `new` marks a tool that appeared after you chose, `changed` one whose definition changed since you chose (an Allow falls back to Ask until you choose again), `too_large` one whose schema is over 16 KB (it stays Off).

`PUT /projects/{id}/mcp/{server}` takes `{enabled?, tools?: {"<tool>": "allow" | "ask" | "off"}}`. `enabled` switches the server on or off for the project; left out, the switch stays as it is (so setting a tool's policy never switches a server on). Switching it to what the project would get anyway (on for its own server, `global_on` for a global one) forgets the project's choice; anything else is kept as the project's choice, which the global switch doesn't change. The first time the project gets the server, its tools get the default policies (for a catalog server, read-only tools Allow and the rest Ask; for any other server, every tool Ask), stored then; the tools you name are applied after. Another project's own server answers `404`. It answers `{"ok": true}`; chats see the change at their next call.

`DELETE /projects/{id}/mcp/{server}` forgets the project's switch and tool policies for a global server; for the project's own server it's refused (`… is this project's own: remove it instead`: `DELETE /mcp/servers/{id}`).

**The call log.** `GET /projects/{id}/mcp/calls` answers `[{id, ts, project_id, thread_id, server_id, tool, policy, approval_id, outcome, ms, req_bytes, resp_bytes, args_sha}]`, newest first. `limit` is 100 by default (at most 500); `before` is an `id` to page back from. `policy` is how the call was let through (`allow`, `ask`, `automation`, `off`); `outcome` is `ok`, `tool_error`, `refused`, `declined`, `failed`, `unknown` (timed out: whether it ran is unknown) or `stale` (approved, but the tool changed, or the server was switched off for the project, since). Rows hold a hash of the arguments, never the arguments or the result, and go when their chat is deleted.

Approving a call goes through the [inbox](#inbox-questions-and-approvals).

```sh
# add Linear with a personal API key for every project, then switch it off in one
curl -s -X POST $SB/api/v1/mcp/servers -d '{"name": "Linear", "url": "https://mcp.linear.app/mcp",
  "preset": "linear", "auth": "header", "header": {"scheme": "bearer", "value": "lin_api_…"}, "global_on": true}'
curl -s -X PUT $SB/api/v1/projects/<project id>/mcp/<server id> -d '{"enabled": false}'
# a project's own Sentry
curl -s -X POST $SB/api/v1/mcp/servers -d '{"name": "Sentry", "url": "https://mcp.sentry.dev/mcp",
  "auth": "oauth", "scope": "project:<project id>"}'
```

<!-- source: internal/api/mcp.go; internal/core/mcp.go (McpCatalog, McpServerView, mcpUses, AddMcpServer, PatchMcpServer, ProjectMcp, SetProjectMcpChoice, DetachProjectMcp, McpContext, applyMcpDefaults); internal/core/mcpoauth.go (StartMcpAuth, CompleteMcpAuth); internal/store/mcp.go (McpCalls) -->

## Blobs and presets

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/api/v1/blobs/{sha}` | A stored file (an attachment, image or media) by its SHA |
| `GET` | `/api/v1/presets` | The `@preset` names for restricted networks and the domains each allows |

Blobs come back with their own `Content-Type`, `Content-Security-Policy: default-src 'none'; sandbox` and `X-Content-Type-Options: nosniff`, so a stored HTML or SVG file can't run as a page. They support `Range` requests (to resume a download, or to seek in a video) and are sent with `Cache-Control: private, no-store`: a blob can be a private attachment, so nothing between the server and the client may keep it. A blob's bytes never change for its SHA, so a client may keep copies in a cache of its own.

`GET /api/v1/presets` answers an object from preset name to domain list, for example `"@npm": ["registry.npmjs.org", "*.npmjs.org", "registry.yarnpkg.com"]`. The presets are `@npm`, `@pypi`, `@docker`, `@github`, `@gitlab`, `@go`, `@crates`, `@pub`, `@debian` and `@unity`.

<!-- source: internal/api/api.go (GET /api/v1/blobs/{sha}, GET /api/v1/presets); internal/core/net.go:27-39 -->

## Machine agent API (internal)

:::note
These routes are for the machine service (`swbctl machine serve`) running on pool machines. They aren't meant for your own clients and may change between builds. They're listed here so you know what's exposed.
:::

### How `sbm_` tokens work

Each machine gets one token when you add it (`POST /api/v1/machines`): `sbm_` plus 64 hex characters. The server stores only a hash. The machine sends it as `Authorization: Bearer sbm_...` on every request.

- A token works only under `/machine/v1/`, never on `/api/v1/`.
- A token not starting with `sbm_`, or one that matches no machine (for example, a removed one), gets `401`.
- Routes under `/machine/v1/t/<chat id>/` answer only for chats currently placed on that machine, and `/machine/v1/p/<project id>/` only for projects with a chat there; anything else gets `403`.
- Errors here are plain text, not JSON, except under `/machine/v1/registry/`, which answers registry errors as JSON (`{"errors": [{"code", "message"}]}`), as Docker expects.
- On `hello`, a machine running a different build gets `409`; it then downloads this server's binary (`swbctl`) and restarts into it. A machine on another CPU gets this server's release for its own CPU from the same route, which the server downloads first; until it is there, a machine with the same runner and protocol (`core.Version`) and an older build is accepted, and its next `poll` with no command on its way and no chat mid-turn (for at most 30 minutes) then gets `409` ("say hello again"). With no release to download (a development build) only the runner and protocol must match; when they don't, the machine stays `outdated` in `GET /api/v1/machines` until someone updates it by hand. The machine protocol is version 8 (`core.ProtocolVersion`; 2: images come from the control plane's registry, 3: consult agents, 4: machines build their projects' images, 5: agents' browser, 6: machine token rotation, 7: Claude Code for a Claude subscription, 8: a device start that names no version or shape, and a consult's); it's part of the build, so a machine and its control plane always match.
- `POST /machine/v1/bye` `{boot}` → `204`: the agent is stopping (its service stopped or restarting). The machine reads `online: false` at once and nothing new is placed there until its next `hello`; its chats still count as running meanwhile. Only the `boot` of the agent's last `hello` counts (an older process's late goodbye changes nothing). It's best effort: the agent waits 3 s for the answer, sends none when this process never said `hello`, and one that is killed or can't reach the server reads offline after 45 s without a poll, as before. A project image no machine was online to build is built at that `hello`, and a chat's start, its workspace's check (Done) and a consult in its container wait up to 10 s for a machine that said goodbye a moment ago (a restart). A `poll` from another agent process than the one that said goodbye (two running with one token) ends the goodbye.
- `/machine/v1/registry/` serves the base image (`sb/base`) to every machine, and a project's image (`sb/p-<project id>`) only to a machine where a chat of that project lives; another project's image gets `403` (`no chat of this project runs on this machine`). It's read-only: nothing can be pushed through it. The control plane pushes through its own loopback listener, which isn't under `/machine/v1/`.

| Method | Path | What it does |
| --- | --- | --- |
| `GET` | `/machine/v1/binary` | Download the control plane's own binary: the program it runs (`/proc/self/exe`), even if the file at its path was replaced since. A machine whose `hello` was refused and named another system or CPU gets the server's release for that platform instead (`<os>-<arch>`, from `<data>/releases`): the answer waits up to 2 minutes for its download, then `503` with the reason (ask again); `409` when there is no such release (a development build). `?os=linux\|darwin&arch=amd64\|arm64` names the platform instead, for a new machine that hasn't said `hello` yet: the server's own answers as without it. Without `os` it is Linux; `os` without `arch` is a `409` |
| `GET` | `/machine/v1/binary.sig` | The release's manifest and signature for that binary (the `swbctl.sig` form: `{"manifest": "<base64>", "signature": "<line>"}`), found among the `swbctl.sig`, `swbctl.prev.sig` and `swbctl.old.sig` kept beside the server's binary by the one that matches the running build; `404` when none does (a development build, or the signature wasn't kept; for a machine on another platform, or another `?os=` and `?arch=`, the downloaded release's is served then). Its manifest names every platform's binary. A machine that isn't a development build runs the binary only when it checks out, and the machine installer checks its first download against it |
| `POST` | `/machine/v1/hello` | Register on connect: report host facts and build (`info`), the agent process (`boot`) and, after a failed update, why it failed (`update_error`: shown as the machine's `outdated.reason`) |
| `POST` | `/machine/v1/bye` | The agent is stopping (`{boot}` → `204`): offline at once, until its next `hello` |
| `POST` | `/machine/v1/poll` | Long poll (`boot`: the agent process, as in `hello`): report running chats (`running`; `busy`: the ones of them whose runner is mid-turn — a newer machine's answer, its absence saying the machine doesn't report its turns' state; `old_runner`: those whose container runs an older runner; `images`: chat id → its container's image label, `switchboard.image`; `registry_logins`: project id → the generation of its registry logins the machine's image cache holds, `null` without Docker for agents), receive commands (`start`, which answers the image it started from and whether it built it; `build`: build a project's image ahead or to check a script, `{build_id, project_id, image, base}`, answering `{tag, hash, built, seconds}`; `registry_logins`: `{sets: {<project id>: {gen, logins: [{host, username, password}]}}}`, the whole set the image cache should hold, replacing what it held, kept in memory only; sent when what the poll reports differs, and only to a machine whose capability says `registry_logins` and tier `vm`) |
| `POST` | `/machine/v1/results/{id}` | Return a command's result |
| `POST` | `/machine/v1/start-progress` | A start's progress on the machine, for the apps: `thread_id`, `phase` (`pulling` with `done`/`total` layers, `building`, or `workspace`). Counted only for a start under way on that machine, and not after its container is up; `204` |
| `GET` | `/machine/v1/base` | The base image to pull (`repo`, `digest`, `id`, `tag`) for the machine's git work and clean-ups; `204` for a machine that builds its own (another kind of CPU than the server); `202` while the control plane builds or pushes it: ask again |
| `GET`, `HEAD` | `/machine/v1/registry/v2/…` | The image registry, read-only, the base image only (the machine's loopback proxy forwards its Docker's pulls here) |
| `POST` | `/machine/v1/t/{tid}/call` | Forward a chat runner's control call |
| `PUT` | `/machine/v1/t/{tid}/blobs?name=` | Stream a file out of the chat's container (an `attach` or a video delivery), up to the server's file limit |
| `POST` | `/machine/v1/t/{tid}/netlog` | The chat's connections since the last batch, for its [activity log](#a-chats-activity-log): `{id, sent_at, lines}`, every 5 seconds while there are any. `204`; a batch sent again (the same `id`) isn't added twice, and a clock more than 2 seconds off is corrected by `sent_at`. Taken also after the chat stopped; `410` when it isn't on this machine any more |
| `GET` | `/machine/v1/t/{tid}/blobs/{sha}` | Stream a file of one of the chat's project's videos back to the chat |
| `GET` | `/machine/v1/t/{tid}/attachments/{sha}` | Stream a file the user sent the chat |
| any | `/machine/v1/t/{tid}/gw/` | The chat's model gateway, streamed through |
| `POST` | `/machine/v1/t/{tid}/egress` | Report a blocked network request |
| `POST` | `/machine/v1/t/{tid}/repos/{repo}/branch` | Send the chat's branch back after a turn |
| `GET` | `/machine/v1/p/{pid}/repos/{repo}/bundle` | Fetch project branches the machine lacks |
| `GET` | `/machine/v1/p/{pid}/repos/{repo}/upstream` | Fetch the upstream copy's branches |
| `GET` | `/machine/v1/p/{pid}/memory` | Read the project's memory files |
| `POST` | `/machine/v1/p/{pid}/log` | Send image build log lines `{lines, build_id}`: a build the control plane asked of this machine (`build_id`, its `build` command's), or a chat's start of that project there (no `build_id`); `403` otherwise. The control plane masks the project's secrets in them |

`GET /machine/install.sh` (listed under [Machines](#machines)) needs no token: the script asks for one.

<!-- source: internal/api/machines.go:110-129, internal/core/machineapi.go:21-225 (poll, /machine/v1/registry/, /machine/v1/base), internal/core/registry.go (Handler, regFail), internal/core/imageshare.go (SharedBase), internal/core/assets.go (ProtocolVersion), internal/store/machines.go:55-80 -->
