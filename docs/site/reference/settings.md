---
title: Settings
description: Every setting you can change in Switchboard, its default, where to find it, and the built-in limits that behave like settings.
sidebar_position: 6
tags: [reference, settings]
---

This page lists every setting you can change in Switchboard: for the whole server, for a project, a model, a machine and a single chat, plus the few that live only in the desktop app. For each one you get its default, where to change it in the app, and the API field or `swbctl` flag. The last section lists the built-in values (timeouts, limits, sizes) that you can't change but that shape how Switchboard behaves. The `swbctl serve` command-line flags, such as `-idle-stop`, are on the [environment page](./environment.md).

In the app, **Settings** (Ctrl+,) is a page in the main area, over the view that was open, with its sections listed on the left, in two groups: **Agents** (Models, Connections, Operator, Web search, Chat, Archived chats, Notifications) and **Server** (Server, Security, Machines, Docker & devices, Backups, Usage, Export). The open section is on the right, with its own scroll; Esc goes back to the view underneath (while a pairing code shows, press it twice). **Connections** has three parts, picked at its top: Git hosts, Connected tools and Repositories. **Project settings** opens from the gear in a project chat's header (or Ctrl+P → Project settings), as a dialog over the window laid out the same way; see [Project settings](#project-settings).

<!-- source: Sh1d0w/switchboard:src/Settings.qml (sections, pressEscape), Sh1d0w/switchboard:src/Main.qml (over, cover, uncover), Sh1d0w/switchboard:src/ChatPane.qml (gearBtn), Sh1d0w/switchboard:src/ProjectDialog.qml -->

<!-- screenshot needed: Settings as a main-area page (Models, Connections, Usage, Server, Chat, Web search); settings-*.png and websearch-settings.png show the old dialog -->

## Server-wide settings

These apply to every project on the server. They are stored in the server's database, so every app connected to the server sees the same values.

| Setting | Default | Where in the app | API / CLI |
|---|---|---|---|
| Model providers (name, kind, address, API key) | none | Settings → Models → Add a provider | `POST /api/v1/providers`, `swbctl provider add` |
| Operator (the server's assistant): on, its model, effort and context size, its daily token cap | on, no model (off until one is chosen), the model's own effort, 100,000 tokens of context, 2,000,000 tokens a day | Settings → Operator | `PUT /api/v1/operator/settings` with `enabled`, `model_id`, `effort`, `context`, `daily_cap`. See [Operator](../concepts/operator.md) |
| Docker for agents: new machines set it up | off | Settings → Docker & devices | `PUT /api/v1/settings/resources` with `docker_keep` |
| Docker without a VM (weaker isolation), per machine without KVM | off | Settings → Machines (the machine), Settings → Docker & devices | `PATCH /api/v1/machines/{id}` with `docker_no_vm` ([how-to](../how-to/docker-for-agents.md#docker-without-a-vm)) |
| Docker for agents: how much a machine's image cache keeps | 20 GiB | not in the apps yet (`swbctl`) | `PATCH /api/v1/machines/{id}` with `docker_cache_max` (bytes; 0: the default), `swbctl machine image-cache <id> 50GB` ([how-to](../how-to/docker-for-agents.md#the-image-cache)) |
| Android devices: the versions kept ready on every machine, and the Android SDK licence | none, not accepted | Settings → Docker & devices → Android devices | `PUT /api/v1/settings/resources` with `android_keep`; `POST /api/v1/resources/setup` with `kind: "android", accept_license: true` |
| Android devices: stop an idle device after (while its chat isn't working) | 5 minutes (0: only the 20-minute rule) | Settings → Docker & devices → Android devices | `PUT /api/v1/settings/resources` with `android_idle_quiet_min` (0 to 120) |
| A machine's Android devices at once | 0 (no limit) | Settings → Machines → edit | `PUT /api/v1/machines/{id}/resources/android-limit` |
| Browser for agents (every project's default) | on | Settings → Docker & devices → Browser | `PUT /api/v1/settings/resources` with `browser_on`; per project: `browser` on `PATCH /api/v1/projects/{id}` |
| Browser: memory and disk per browser | 2 GB each (memory 1 to 8, disk 1 to 20) | Settings → Docker & devices → Browser | `PUT /api/v1/settings/resources` with `browser_memory_gb`, `browser_disk_gb` |
| Browser: stop an idle browser after (while its chat isn't working) | 5 minutes (0: only the 20-minute rule) | Settings → Docker & devices → Browser | `PUT /api/v1/settings/resources` with `browser_idle_quiet_min` (0 to 20) |
| A machine's browsers at once | 0 (no limit) | Settings → Machines → edit | `PUT /api/v1/machines/{id}/resources/browser-limit` |
| Memory search embedding model | none (keyword search only) | Settings → Models → Memory search | `PUT /api/v1/memory-search` with `embedding_model` |
| Delete archived chats after (retention) | `0` (never) | Settings → Archived chats → Delete archived chats after | `PUT /api/v1/settings/retention` with `days` |
| Git connections (GitHub, GitLab) | none | Settings → Connections | `POST /api/v1/connections/github`, `POST /api/v1/connections/gitlab` |
| Local repository folders | none (your home folder if existing projects used local repositories there) | Settings → Connections → Repositories | `PUT /api/v1/settings/repositories` with `local_folders` |
| Private git hosts | none | Settings → Connections → Repositories | `PUT /api/v1/settings/repositories` with `private_hosts` |
| Web search (mode, your own instance's address and sign-in, a proxy) | built-in SearXNG | Settings → Web search | `PUT /api/v1/websearch` |
| Connected tool servers (remote MCP servers: name, address, sign-in, timeout) | none | Settings → Connections → Connected tools | `POST`/`PATCH /api/v1/mcp/servers…`, `swbctl mcp add` |

**The server's network is not a setting you can change here.** How other devices reach the
server (Tailscale, Headscale, a mesh listener, local only) is set only from the server's shell:
`setup-host.sh server [network]` or the service's flags (`-public-url`, `-listen-iface`,
`-allow-cidr`, `-network`; see [environment](./environment.md#swbctl-serve)). **Settings →
Server → Network** shows it read-only from `GET /api/v1/whoami` (`network`): the kind, the
addresses (the first is the main one) and each listener with its addresses, the networks it
accepts connections from, and why it's down when it is. See
[Choose the server's network](../how-to/networks.md).

<!-- source: internal/api/api.go:63-75, internal/api/api.go:249-277, internal/api/api.go:512-526, internal/api/api.go:609-649, Sh1d0w/switchboard:src/ModelsPane.qml:47-225, Sh1d0w/switchboard:src/ModelsPane.qml:228-287, Sh1d0w/switchboard:src/ChatSettingsPane.qml:55-99 -->

### Model providers

A provider is one of four kinds: `openai-compatible` (any server with an OpenAI-compatible API; the key is optional), `anthropic`, `openai` or `google`. Keys are stored encrypted and never enter a chat container: containers reach models only through Switchboard's gateway, which adds the key.

```bash
swbctl provider add local http://localhost:8000/v1
swbctl provider add claude --kind anthropic --key sk-ant-...
```

<!-- source: internal/core/kinds.go:34-39, internal/store/vault.go:16-19, Sh1d0w/switchboard:src/ModelsPane.qml:17-24 -->

Per provider (Settings → Models, on its card; `PATCH /api/v1/providers/{id}`):

| Setting | API field | Default | Allowed values |
|---|---|---|---|
| Name | `name` | (required) | 1 to 60 characters, one line, no backticks; unique among providers whatever the case. **Rename** on the card. |
| Service tier (OpenRouter only) | `service_tier` | `""` (OpenRouter's default: nothing sent) | `""`, `default` (Standard), `flex` (cheaper, may be slower or refused when busy), `priority` (faster, costs more). Sent with each of the provider's requests by the gateway; agents can't set it. |
| Key | `api_key` | (vendor kinds: required) | Replaced in place; checked with OpenRouter first for an OpenRouter provider. |

<!-- source: internal/api/api.go (PATCH /providers/{id}), internal/core/providers.go (ProviderName, CheckServiceTier), internal/store/store.go (RenameProvider, SetProviderTier) -->

### Memory search

Agents always search project memory by keywords. Pick an embedding model to also search by meaning. Any provider that serves embeddings works. Switchboard tests the model with one embedding before it saves the choice. When you switch models, the vectors made by the old model are dropped and memory is embedded again in the background. Settings → Models shows how many memory passages are embedded so far.

```bash
curl -X PUT http://127.0.0.1:7777/api/v1/memory-search \
  -H 'Content-Type: application/json' -d '{"embedding_model": "pv_abc/nomic-embed-text"}'
```

Send an empty `embedding_model` to go back to keyword search only.

<!-- source: internal/core/memsearch.go:22-31, internal/core/memsearch.go:530-555 -->

### Retention

Archived chats are deleted on their own this many days after they were archived or last active, whichever is later. A chat goes together with its agents. The setting accepts `0` (never, the default) or 1 to 365 days. The app offers Never, 7, 14, 30 or 90 days, or Custom: type a number and press Enter or **Set**.

Retention never deletes:

- a project's main chat,
- a chat that isn't archived, or one that is working,
- a chat whose workspace hasn't been checked and freed yet,
- a chat holding unsaved work in its workspace,
- a chat (or one of its agents) whose committed work isn't yet in the project's base branch `sb/main`, its parent's branch, or the upstream repository — judged by patch, not commit id, so a squash- or rebase-merged or rebuilt history counts, and a merge's conflict resolution counts by what it leaves in the tree. Accept or merge that work first, or delete the chat yourself.
- a chat whose branch can't be read: the server's copy is missing or damaged, so what it holds can't be told. Delete it yourself if you don't need its work.

When retention keeps a chat for one of the last three reasons, it says why once in the chat ("Not deleted after N days in the archive…").

Retention runs as part of the ten-minute cleanup sweep (see [built-in values](#built-in-values)).

```bash
curl -X PUT http://127.0.0.1:7777/api/v1/settings/retention \
  -H 'Content-Type: application/json' -d '{"days": 30}'
```

<!-- source: internal/core/retention.go:141-345, internal/core/cleanup.go:133, Sh1d0w/switchboard:src/ChatSettingsPane.qml:12-34, Sh1d0w/switchboard:src/ChatSettingsPane.qml:55-99 -->

### Repository policy

What a project's repository address may name (see [Repository addresses](../how-to/secrets-and-network.md#repository-addresses)):

- **Local repository folders**: where local repositories may live. A local path (`/path` or
  `file:///path`) must resolve, symlinks followed and without `..`, to somewhere inside one of
  them. Each entry is a full path to an existing folder, not `/` and not Switchboard's data
  directory. Empty: no local repositories.
- **Private git hosts**: your own git servers, reachable without a connection. Each entry is
  a host name, an IP address or `*.suffix`, with no scheme, port or path. A listed host may
  have any address, and isn't pinned. An `https://` or `ssh://` repository on any other
  host must be on a public host.

Both lists start empty. On the first start of a server with the policy, the local folders
start as the server user's home folder instead when existing projects already used local
repositories there. Removing an entry never changes a project: its repositories that no longer
pass are flagged, and its chats don't start until they pass again. A `PUT` with only one of
the two lists leaves the other as it is.

```bash
curl -X PUT http://127.0.0.1:7777/api/v1/settings/repositories \
  -H 'Content-Type: application/json' -d '{"local_folders": ["/home/you/code"], "private_hosts": ["git.example.lan", "*.corp.example"]}'
```

<!-- source: internal/core/repopolicy.go, internal/api/api.go, Sh1d0w/switchboard:src/RepoPolicy.qml -->

### Web search

| Field | Values | Notes |
|---|---|---|
| `mode` | `builtin` (default), `custom`, `off` | Off: no agent gets `switchboard_web_search`. |
| `url` | an `http(s)` address, no user name, query or fragment | Your own instance (`custom`). |
| `auth_kind` | `none`, `basic`, `header` | Sign-in for your own instance. |
| `auth_user` | user name (basic) or header name (header) | |
| `auth_secret` | password or token | Write-only, encrypted. Empty keeps the stored one, unless the address or sign-in changed: then it must be given again. |
| `proxy` | `http://`, `https://`, `socks5://`, `socks5h://` addresses, comma separated, no password | The built-in instance sends engine requests through them. |

Projects follow their network policy: **No network** gets no web search; **Allowlist** gets
results marked when they're outside the list. The built-in instance's settings come from
`internal/core/searxng/settings.yml`, or your copy at `<data>/searxng/settings.template.yml`.
See [Web search](../how-to/web-search.md).

```bash
curl -X PUT http://127.0.0.1:7777/api/v1/websearch \
  -H 'Content-Type: application/json' -d '{"mode": "custom", "url": "https://search.example.org", "auth_kind": "header", "auth_user": "X-Api-Key", "auth_secret": "…"}'
```

<!-- source: internal/core/websearch.go (WebSearchSettings, SetWebSearch); Sh1d0w/switchboard:src/WebSearchPane.qml -->

### Connected tools

Each server is one entry, with one account; a second account on the same service is a second entry.

| Field | Values | Notes |
|---|---|---|
| `name` | up to 40 characters | Shown in the app; agents use its slug (`jira`). |
| `url` | an `https://` address on the public internet, no user name or password | A change drops the sign-in, the client registration, the tool list and the projects' tool choices. |
| `auth` | `oauth` (in the browser), `header` (a key or token), `none` | Set when the server is added. |
| `header` | `{name, scheme, value}`: `scheme` is `bearer` (default), `basic` (`user:token`) or `raw`; `name` defaults to `Authorization` | Write-only, encrypted. Sent only to the server's address. |
| `client` | `{id, secret?}` | A client id you registered with a service that has no automatic registration (GitHub). Its callback must be `http://127.0.0.1:33418/callback`. The secret is write-only. |
| `timeout_s` | 10 to 300, default 60 | How long one tool call may take. |

See [Connected tools](../concepts/connected-tools.md) and [Connect Jira, Linear, GitHub and other tools](../how-to/connect-tools.md).

<!-- source: internal/core/mcp.go (McpServerReq, McpServerPatch, AddMcpServer, PatchMcpServer); Sh1d0w/switchboard:src/McpConnect.qml -->

## Desktop app settings

These live on your computer, not on the server, so each app keeps its own. They're saved with Qt's settings file, `~/.config/switchboard/switchboard.conf` on Linux (under `$XDG_CONFIG_HOME` if set), next to the app's choice of server. Builds before this one wrote `~/.config/Unknown Organization/switchboard.conf`: on the first start with an empty settings file, the app copies every key from there, once (see [data directory](./data-directory.md#desktop-app-files)).

| Setting | Default | Where in the app | Settings key |
|---|---|---|---|
| Show every tool call and thought (debug view) | off | Settings → Chat | `chat/showDetails` |
| Collapsed projects in the sidebar | none collapsed | Sidebar, the arrow next to a project | `sidebar/collapsed` |
| Notifications: Off, Sound only, Notification only, Sound and notification | Sound and notification | Settings → Notifications | `notifications/mode` (`off`, `sound`, `silent`, `both`) |
| Notify for Needs you (approvals, questions, sign-ins, automations that couldn't start) | on | Settings → Notifications | `notifications/needsYou` |
| Notify when a chat you started finishes its turn | off | Settings → Notifications | `notifications/finished` |
| Which server the app talks to | this computer (`http://127.0.0.1:7777`) | Welcome screen, or Settings → Server → Change server | files in `~/.config/switchboard` (see [data directory](./data-directory.md)); plain `http` only to this computer or a mesh address (see [client contract](./client-contract.md#choosing-the-server)) |

Notifications are told only while the app runs, and never about the chat in front of you while the window is focused. Without a notification service on the desktop, **Sound and notification** plays the chime alone and **Notification only** shows nothing. See [Get notified](../how-to/notifications.md). The Android app keeps the same four choices on the phone.

The debug view is for debugging agents. When it's off, a chat shows what the agent is doing as one live line per run of steps, then a short summary, and agents it started appear as cards with their progress.

The app has no theme or language setting of its own. It follows Omarchy: colours come from `~/.local/state/omarchy/current/theme/colors.toml`, the language from the first line of `~/.config/omarchy/language` (English when there is none), and window corners from Hyprland's rounding.

<!-- source: Sh1d0w/switchboard:src/main.cpp:31-33, Sh1d0w/switchboard:src/prefs.cpp, Sh1d0w/switchboard:src/backend.cpp:49-63, Sh1d0w/switchboard:src/backend.cpp:97-103, Sh1d0w/switchboard:src/backend.cpp:140-148, Sh1d0w/switchboard:src/backend.cpp:807, Sh1d0w/switchboard:src/ChatSettingsPane.qml:37-53, Sh1d0w/switchboard:src/notifier.cpp (Notifier::Notifier, setMode, setNeedsYou, setFinished), Sh1d0w/switchboard:src/NotificationsPane.qml, Sh1d0w/switchboard:src/theme.cpp:14-28, Sh1d0w/switchboard:src/translator.cpp:12-31 -->

## Project settings

Open **Project settings** from the gear in the project chat's header (or Ctrl+P → Project settings); **New project** is the same panel. Its sections are listed on the left: **Project** (General, Image, Environment), **Agents** (Models, Permissions, Network & tools), **Running** (Machines, Automations) and the **Danger zone**. It's one form: what you type in one section stays while you look at another, a dot marks each section with unsaved changes, and **Save** (Ctrl+S; it shows, with Cancel, once something changed) sends them all at once. Esc or Cancel closes it without saving. Secrets, connected tools, **Rebuild** and **Delete project…** don't wait for Save: they act at once, and say so (Delete project… asks first). A new project needs only a name; Enter in the name field creates it. With `swbctl`, use `swbctl project create` or `swbctl project set`. Through the API, send any of the fields below to `PATCH /api/v1/projects/{id}`. Fields you leave out keep their value.

| Setting | API field | Default | Where in the app | `swbctl` flag |
|---|---|---|---|---|
| Name | `name` | (required) | General → Name | `project create <name>` |
| Repositories | `repos` | none (a fresh repository) | General → Repositories | `--repo name=url` |
| A repository's branch | `repos[].branch` | empty (the remote's default branch) | General → Repositories → Branch | `--repo name=url#branch` |
| Bootstrap script | `bootstrap` | empty (the base image) | Image → Bootstrap script | `--bootstrap-file F` |
| Start hook | `start_hook` | empty | Environment → Start hook | `--start-hook-file F` |
| Environment variables | `env` | none | Environment → Variables | `--env K=V` |
| Secrets | separate route | none | Environment → Secrets (once the project exists) | `swbctl project secret` |
| Commands and edits (ask mode) | `permission` | `auto` | Permissions → Commands and edits | none |
| Runs on (machine labels) | `machine_labels` | none (any machine) | Machines → Runs on | `--machine-label L` |
| Network | `network` | `open` | Network & tools → Network | `--network open\|restricted\|none` |
| Allowlist | `allow` | none | Network & tools → Allowlist (presets and other hosts) | `--allow host,*.host,@npm` |
| Default model | `default_model` | the first model that can use tools | Models → Default model | `--model ID` |
| Agent model | `default_agent_model` | empty (the model of the chat that starts them) | Models → Agent model | `--agent-model ID` |
| Agent model's effort | `default_agent_effort` | empty (none of its own) | Models → Agent model, beside the model | `--agent-effort LEVEL` |
| Fallback model | `fallback_model` | empty (wait and retry) | Models → When rate-limited | `--fallback-model ID` |
| Default effort | `default_effort` | empty (the model's default) | Models → Default model, beside the model | none (`PATCH /api/v1/projects/{id}`) |
| [Stage agents](../concepts/stage-agents.md): planner, advisor, tester, reviewer | `stages` (`advisor`: the advisor's model alone) | none, each | Models → Stage agents | `--stage <slot>=<model>[:<effort>]\|none`, `--advisor <model>\|off` |
| Automations | separate routes | none | Automations (Ctrl+A); project settings → Automations lists the project's | `swbctl automation add` |
| Connected tools: which servers, its own servers, and each tool's policy | separate routes (`PUT`/`DELETE /api/v1/projects/{id}/mcp/{server}`, `POST /api/v1/mcp/servers` with `scope`) | the servers on everywhere | Network & tools → Connected tools (applies at once) | `swbctl project mcp on`, `off`, `policy`; `swbctl mcp add --scope` |
| Skills | separate route | the built-in `bootstrap`, `code-review`, `html-artifact`, `plan-format`, `design-canvas`, `record-flows`, `motion-video`, `video-edit`, `graphics`, `documents` and `skill-creator` skills | the chat's Skills pill → Skills view (Ctrl+P → Skills) | `swbctl skill save`, `swbctl skill rm` |
| Memory tidy: how often (`weekly`, `monthly`, `off` = only by hand) and housekeeping model | separate route (`PUT /api/v1/projects/{id}/memory-tidy`: `schedule`, `model`) | `weekly`, the project's model | Memory view → Housekeeping card | none (`swbctl memory tidy` starts one) |

<!-- source: internal/api/api.go:768-848, internal/api/api.go:862-892, internal/store/store.go:434-454, internal/store/store.go:481-495, Sh1d0w/switchboard:src/ProjectDialog.qml, internal/cli -->

### Repositories

Each chat gets its own copy of every repository under `/work/<name>`, on its own branch `sb/<chat id>`. A repository can come from a URL or from a GitHub or GitLab connection. Leave the list empty to start from a fresh repository Switchboard creates.

A URL must pass the server's [repository policy](#repository-policy): `https://` or `ssh://` on a public host or a private git host, or a local path inside a local repository folder. It's cloned without your SSH keys or saved passwords. A repository that doesn't pass (saved before the policy, or since a folder or host was removed) shows *This repository is outside the allowed folders / hosts: add it in Settings or change it* on its row, and the project's chats don't start until it passes.

A repository name may use letters, digits, `.`, `_` and `-`, up to 64 characters, and can't start with a dot (names like `.opencode` or `.claude` would be read as agent configuration). `.attachments` is reserved.

<!-- source: Sh1d0w/switchboard:src/ProjectDialog.qml, internal/store/store.go:427-432, internal/core/runtime.go:348-353, internal/core/env.go:239-240, internal/core/env.go:255-266 -->

### Bootstrap script

Runs once, as root, to build the project's Docker image on top of Switchboard's base image. Every chat reuses the image until the script, the names of its build secrets or the base image change. Saving a new script starts a rebuild in the background, on the server (machines pull the new image). Running chats keep their container until they're next given work while idle; then they're restarted on the new image. A chat in the middle of a turn is never interrupted, and a failed build changes nothing. Project settings → Image shows how the image stands (ready with its hash, building, failed, or not built yet) with the build log behind **Show log** (open by itself while a build runs or after one failed); **Rebuild** (or `swbctl project build <id> --force`) builds it again on request.

For a project with repositories, Project settings → Image also offers **Ask the agent**. It starts a message with `/bootstrap` in the project's chat: the built-in `bootstrap` skill has an agent read the repositories and write a pinned, checked script and propose it: you approve it from a card that shows what changes, and then the image is built from it and the script is saved only if the build succeeds. You can also just ask an agent in any chat to set or fix the script. Agents can read the script, the image's state and the end of the last build log, see the build secrets' names but not their values, and the log they read has secrets masked as a safety net, not a guarantee.

<!-- source: internal/core/images.go:90-150, internal/core/imageshare.go (staleImage), internal/core/runnerrenew.go (renewRunner), internal/api/api.go:928-934, Sh1d0w/switchboard:src/ProjectDialog.qml, internal/core/skills/bootstrap.md, internal/core/bootstrap_tools.go -->

### Start hook

A short script that runs in `/work` each time a chat's container starts, before the agent does. It sees the start-scope secrets as variables and gets a fresh, empty home. Files meant for the agent go in `$SB_HOME`. Programs it runs come only from the image, not from directories the agent can write. A project's main chat (the lean coordinator) has no checkout and runs no start hook.

<!-- source: runner/main.ts:231-264, internal/core/runtime.go:361-364, Sh1d0w/switchboard:src/ProjectDialog.qml -->

### Environment variables

`KEY=VALUE` pairs set in every chat container of the project. A name may use letters, digits and `_`, and can't start with a digit. Values can't contain line breaks. See the [environment page](./environment.md#inside-a-chat-container) for the variables Switchboard sets itself.

<!-- source: internal/api/api.go:797-804, internal/api/api.go:850-860, internal/core/runtime.go:399-403 -->

### Secrets

Secrets are write-only: the API lists their names and scopes, never their values. Values are stored encrypted and masked in every transcript. Each secret has a scope:

| Scope | Who sees it |
|---|---|
| `chat` (default) | The agent, as an environment variable in its container. |
| `start` | Only the start hook. The files are deleted when the hook ends, before the agent runs. |
| `build` | Only the bootstrap script, as a Docker BuildKit secret mount with the secret's name as its id. |

```bash
printenv NPM_TOKEN | swbctl project secret pj_abc NPM_TOKEN --value-stdin --scope start
curl -X PUT http://127.0.0.1:7777/api/v1/projects/pj_abc/secrets/NPM_TOKEN \
  -H 'Content-Type: application/json' -d '{"value": "npm_xxx", "scope": "start"}'
```

<!-- source: internal/api/api.go:939-962, internal/store/store.go:559-563, internal/core/runtime.go:362-379, internal/core/images.go:125-140, runner/main.ts:262-264, Sh1d0w/switchboard:src/ProjectDialog.qml -->

### Commands and edits (ask mode)

- `auto` ("Run freely", the default): agents run commands and edit files without asking. Each chat's container is its sandbox, and a started agent opens a draft pull request for its own work, and keeps it up to date, without asking you. Any other push needs your permission.
- `ask` ("Ask me first"): every command and file edit waits for your approval in the chat and the inbox. Unanswered requests are denied after 30 minutes, and when the chat stops or the server restarts.

Running chats switch modes after their current turn. `swbctl` has no flag for this; use the app or `PATCH /api/v1/projects/{id}` with `{"permission": "ask"}`.

<!-- source: internal/core/permissions.go:12-16, internal/api/api.go:824-829, internal/api/api.go:925-927, Sh1d0w/switchboard:src/ProjectDialog.qml -->

### Runs on (machine labels)

Chats of the project run only on machines that have all of these labels. With no labels, any machine will do. Labels are lowercased and trimmed, with at most 20 labels of up to 40 characters each. If no machine has the labels, chats don't start until one does.

<!-- source: internal/store/store.go:444-445, internal/core/machines.go:387-398, Sh1d0w/switchboard:src/ProjectDialog.qml -->

### Docker for agents

On (the default) or off. On: the project's agents run `docker`, `docker compose` and `docker buildx` in a VM of each chat's own, on machines that can run it. Off: they get none, and its chats' running VMs stop at once (their disks are kept until the chats are done). See [Docker for agents](../how-to/docker-for-agents.md). API: `docker` (`on`/`off`) on `PATCH /api/v1/projects/{id}`.

<!-- source: internal/api/api.go (projectReq.Docker), internal/core/resources.go (DockerSwitched) -->

### Android devices

Off (the default) or on, with the Android version (14, 15 or 16; the server's default, 15, when unset) and the device's shape (Phone, Phone HD, Tablet). On: the project's agents start an Android emulator of each chat's own on machines that can run it, once the Android SDK licence is accepted in Settings. Off: its chats' running devices stop at once (their apps and data are kept until the chats are done). See [Android devices for agents](../how-to/android-devices.md). API: `android` (`on` or `""`), `android_api`, `android_profile` on `PATCH /api/v1/projects/{id}`.

<!-- source: internal/api/api.go (projectReq.Android), internal/core/devices.go (AndroidSwitched) -->

### Browser

On or off, following the server's **Browser for agents** (on) until the project sets its own, with the browsers' shape (Desktop 1280×800, Laptop 1440×900, Tablet 820×1180) and **WebGL** (software WebGL, off by default: slower, for pages that need it). On: each chat's agents get a sandboxed Chrome of their own on machines that can run it, reached over the DevTools protocol at `127.0.0.1:9222`. Off: its chats have no browser, and their running browsers stop at once (their profiles are kept until the chats are done). See [A browser for agents](../how-to/browser-for-agents.md). API: `browser` (`on`, `off` or `""` for the default), `browser_shape`, `browser_webgl` on `PATCH /api/v1/projects/{id}`.

<!-- source: internal/core/projectpatch.go, internal/core/browser.go (BrowserSwitched) -->

### Network

| Mode | In the app | What the container can reach |
|---|---|---|
| `open` (default) | Full internet | Any public host. |
| `restricted` | Allowlist | Only the hosts in `allow`: exact names, `*.example.com` wildcards and `@presets`. |
| `none` | No network | Nothing. The model still works, through its own channel. |

In every mode, private, loopback, link-local, tailnet (CGNAT, `100.64.0.0/10`) and reserved addresses are refused, as are this computer's own addresses and networks and every network the server's mesh listeners have had (with their `-allow-cidr` ranges).

Presets you can put in the allowlist:

| Preset | Hosts |
|---|---|
| `@npm` | `registry.npmjs.org`, `*.npmjs.org`, `registry.yarnpkg.com` |
| `@pypi` | `pypi.org`, `files.pythonhosted.org` |
| `@go` | `proxy.golang.org`, `sum.golang.org`, `storage.googleapis.com` |
| `@crates` | `crates.io`, `static.crates.io`, `index.crates.io` |
| `@pub` | `pub.dev`, `pub.dartlang.org`, `storage.googleapis.com` |
| `@docker` | `registry-1.docker.io`, `auth.docker.io`, `production.cloudflare.docker.com`, `*.docker.io` |
| `@github` | `github.com`, `*.github.com`, `*.githubusercontent.com`, `codeload.github.com` |
| `@gitlab` | `gitlab.com`, `*.gitlab.com` |
| `@debian` | `deb.debian.org`, `security.debian.org` |
| `@unity` | `*.unity.com`, `*.unity3d.com` |

```bash
swbctl project set pj_abc --network restricted --allow @npm,@github,api.example.com
```

[Connected tools](../concepts/connected-tools.md) don't go through this policy: the control plane calls them. With **No network** a project has none; with **Allowlist** or **Full internet**, a server being on for the project is its allowance. The Network section lists them: "Also reachable through Switchboard: mcp.atlassian.com (Jira)".

When the proxy refuses a host in **Allowlist** mode, the chat's agent may ask you for access instead of giving up: you get a card naming the host — taken from the server's own record of the refusal, never from the agent's text — with three fixed answers:

- **Deny** — the chat is told not to retry this host; it may not ask again for 24 hours.
- **Allow for this chat** — this chat alone may reach the host for 24 hours, or until it is archived. Other chats stay blocked.
- **Always allow** — the host joins the project's allowlist: every chat in the project may reach it.

One card per chat at a time; the answer is applied at your click, and the chat is woken with it. Every decision is recorded next to the chat's question and answer events, in the server's `net_grant_log` (what was asked, the host, deny / chat / project, when). See [Open-by-design decisions](../concepts/access-decisions.md) for what the agent can and can't do here.

<!-- source: internal/core/net.go:21-38, internal/core/net.go:40-80, internal/core/netask.go, internal/api/api.go:816-823, Sh1d0w/switchboard:src/ProjectDialog.qml -->

### Default model, agent model and fallback model

New chats use the default model unless you pick another. When you create a project without one, Switchboard picks the first model that can use tools (or whose tool support isn't known yet).

The agent model is the one agents start on: every agent the coordinator (or another agent) starts runs on it, unless the user names a model in their message (in words or with an @-mention). It wins over memory rules that name a model for a kind of work. Leave it empty and agents run on the model of the chat that starts them. A model that has since been removed, or can't use tools, is skipped the same way.

The fallback model is used when a chat's provider keeps limiting requests: a wait of a minute or more, or rate limits in three separate 20-second spells within two minutes. The chat then switches to the fallback model and carries on. With no fallback model, the chat waits and retries.

<!-- source: internal/api/api.go:874-881, internal/core/usage.go:39-70, Sh1d0w/switchboard:src/ProjectDialog.qml -->

### Default effort

The reasoning effort the project's chats use when they set none of their own: one of `minimal`, `low`, `medium`, `high`, `xhigh`, `max`, or empty for the model's own default. It applies only to chats whose model takes that level (a model's `caps.efforts`); others send no effort. A chat's own effort (the model picker's effort row) wins over it. The apps offer the default model's levels.

The agent model has an effort of its own (`default_agent_effort`), one of that model's levels: agents started on it get it as theirs. Empty, an agent on the model of the chat that starts it gets that chat's effort, and any other the default effort above.

<!-- source: internal/core/effort.go (effortFor), internal/api/api.go (projectReq.DefaultEffort) -->

### Automations

Scheduled runs are now [automations](../concepts/automations.md): an agent started with instructions on a timetable (once, hourly, daily, weekdays, weekly, monthly or cron, in a time zone), under the main chat or as a chat of its own, on all of the project's repositories or a subset, with its own notify and after-the-run settings and user-only push and PR toggles. They're managed in the Automations screen (Ctrl+A); project settings → Automations lists the project's (timetable, next run, paused) and opens each one there.

```bash
swbctl automation add pj_abc --name nightly --cron "0 3 * * *" --tz Europe/Berlin "Update dependencies, run the tests and report what broke."
```

Schedules made before keep running as they did (agent, server time, every repository).

Each automation also has a user-only switch, **May use 'Ask' tools without asking** (`allow_mcp_ask`, `swbctl automation set <id> --allow-mcp-ask`), off by default: while a run is going, its connected tools set to Ask run without waiting for approval. See [Connected tools in a run](../concepts/automations.md#connected-tools-in-a-run).

### Connected tools

Project settings → Network & tools → **Connected tools** lists the servers on **Everywhere** (switch one off for this project), **This project's own** (**Add a tool server for this project**, Sign in, Remove) and those **Off everywhere** (switch one on for this project only); every chat, agent and automation run of the project acts with the sign-ins of those on. A line at the top says how many tools they put in its agents' instructions. In Settings → Connections → Connected tools, each server added there has an **Everywhere** switch: on for every project that hasn't chosen otherwise. **Choose tools** sets each tool to **Allow** (runs at once), **Ask** (waits for your approval) or **Off** (hidden from agents). Changes apply at once; there's nothing to save.

| Default policy | When |
|---|---|
| Allow | A catalog server's tool that says it only reads (`readOnlyHint`). |
| Ask | Every other tool of a catalog server; every tool of a server you added yourself; a tool that appears later (marked **new**); an allowed tool whose definition changed (marked **changed**). |
| Off | A tool whose definition is over 16 KB (marked **schema too large**). |

A project with **No network** shows "Turned off: this project has no network access." See [Connect Jira, Linear, GitHub and other tools](../how-to/connect-tools.md).

<!-- source: internal/core/mcp.go (applyMcpDefaults, toolPolicy, SetProjectMcp); Sh1d0w/switchboard:src/McpProjectSection.qml, McpTools.qml -->

<!-- source: internal/core/automations.go, internal/store/automations.go, internal/api/automations.go, internal/cli/automation.go -->

### Skills

Skills are instructions for a kind of task, written once and used by any agent of the project, with any model. Each is a Markdown file with a short frontmatter (`name`, `description`, optional `arguments`) and then the instructions. Agents see an index of the skills in their instructions and load one with their skill tool when a task matches. You run one by starting a message with `/name`.

Switchboard ships eleven system skills, `bootstrap`, `code-review`, `html-artifact`, `plan-format`, `design-canvas`, `record-flows`, `motion-video`, `video-edit`, `graphics`, `documents` and `skill-creator`. A project skill with the same name replaces one, and deleting that project skill brings the system one back. Project skills are kept on the control plane in a git repository (see [data directory](./data-directory.md)), never read from your repositories.

- **In the app:** the Skills view (the dock's pill, Ctrl+P → Skills). Type `/` at the start of a message to pick one.
- **With swbctl:** `swbctl skills <project-id> [name]`, `swbctl skill save <project-id> <name> <file.md>`, `swbctl skill rm <project-id> <name>`.
- **API:** `GET`, `PUT` and `DELETE` on `/api/v1/projects/{id}/skills/{name}`, and `GET /api/v1/projects/{id}/skills` for the list.

An agent can propose a skill, but it is saved only when you approve it. A skill that contains the value of one of the project's secrets is refused.

| Limit | Value |
|---|---|
| Project skills per project | 100 |
| Instructions | 32 KB |
| Description | 200 characters, one line |
| Arguments hint | 100 characters, one line |
| Name | lowercase letters, digits and `-`, up to 40 characters, starting with a letter or digit |
| Skill index in every agent's instructions | 6,000 bytes; the rest is listed by the skill tool |

```bash
swbctl skill save pj_abc release release.md
```

<!-- source: internal/core/skills.go:23-72, internal/core/skills.go:229-232, internal/core/skills.go:427-470, internal/core/skills.go:525-579, internal/core/skills.go:598-623, internal/core/skills.go:658-690, internal/api/skills.go:17-79, internal/cli, Sh1d0w/switchboard:src/Main.qml (skillsDialog), Sh1d0w/switchboard:src/Main.qml:83 -->

## Model settings

Change these per model in Settings → Models: the tag button on a model's row (or its context chip) opens its context size and prices in place. Through the API, use `PATCH /api/v1/models/{id}` (the id is `provider_id/name`).

| Setting | API field | Default | Allowed values |
|---|---|---|---|
| Context size | `context` | `0`: what the endpoint reports | `0`, or 4,096 to 10,000,000 tokens |
| Input price | `price_in` | `0` (free or unknown) | 0 to 10,000 USD per million tokens |
| Cached input price | `price_cached` | `0` (the input price is used) | 0 to 10,000 |
| Output price | `price_out` | `0` | 0 to 10,000 |

A new context size reaches running chats on that provider at once. When neither you nor the endpoint gives a size, agents assume 128,000 tokens.

Prices are only used for the cost column in Settings → Usage. Cache writes are priced as input.

The capability flags (`tools`, `vision`, `reasoning`) and the effort levels (`efforts`, `default_effort`) aren't settings. They come from a vendor's model list or, for a self-hosted endpoint, from the capability test (a self-hosted model that reasons takes `low`, `medium`, `high`). Run it with Test / Re-test next to the model, or `swbctl models --test <model-id>`.

A self-hosted model whose test hasn't run is **untested**. Nothing has said what it can do yet, so its chats are text-only: images reach the agent as file paths only, and its instructions say why. Switchboard tests such models on its own, one at a time per provider, in the background:

- the models a refresh of the provider finds (adding the provider is the first refresh);
- models still untested when the server starts;
- the model of a chat that starts on one.

A test that fails because of a timeout, an overloaded server or an unreachable endpoint saves nothing. The model stays untested, with the reason in its note, and is tried again after 15 minutes, or at once on Refresh or Test. Only an endpoint that refuses the image itself (an HTTP 4xx answer) is recorded as "no vision". A test that changes what the model can do reloads the provider's running chats, so they pick it up without a restart. The apps label untested models: **untested** in Settings → Models and the model pickers, **testing** while the test runs, and **model untested** next to the model in a chat on one (a click runs the test).

```bash
curl -X PATCH http://127.0.0.1:7777/api/v1/models/pv_abc/qwen3-coder \
  -H 'Content-Type: application/json' -d '{"context": 131072, "price_in": 0.3, "price_out": 1.2}'
```

<!-- source: internal/api/api.go:84-132, internal/store/store.go:220-249, internal/core/providers.go:78-180, Sh1d0w/switchboard:src/ModelsPane.qml:99-225 -->

## Machine settings

Change these in Settings → Machines: a machine's pencil button opens its labels, chats at once and price (and **Remove machine**), and the **Runs chats** switch is at the end of its row. With `swbctl`, use `swbctl machine add`, `drain`, `resume` and `rm`. Through the API, use `PATCH /api/v1/machines/{id}`.

| Setting | API field | Default | Notes |
|---|---|---|---|
| Name | `name` | (required) | Up to 60 characters. |
| Labels | `labels` | none | Lowercased, at most 20 of up to 40 characters. Projects ask for them under Runs on. |
| Chats at once (capacity) | `capacity` | `4` | 1 to 256. |
| Runs chats | `state` | `active` | `active` or `draining`. When draining (Runs chats off), no new chats start there. Running ones finish there, then move elsewhere the next time they start. This is the pause: **Remove machine** instead uninstalls Switchboard from the machine ([what it removes](../how-to/add-machines.md#what-removing-a-machine-cleans-up)). |

A new chat goes to the least busy machine that runs chats, is online and has the labels its project asks for, and stays there. The server itself is the machine `local`. Turn its Runs chats off to keep its CPU and memory for the control plane.

```bash
swbctl machine add gpu-box --label gpu --capacity 2
swbctl machine drain mc_abc
```

<!-- source: internal/api/machines.go:29-85, internal/core/machines.go:258-263, internal/core/machines.go:380-415, internal/store/store.go:94-97, Sh1d0w/switchboard:src/MachinesPane.qml:74-77, Sh1d0w/switchboard:src/MachinesPane.qml:92-265 -->

## Chat settings

| Setting | API field | Default | Where in the app | CLI |
|---|---|---|---|---|
| Model | `model_id` | the project's default model | The composer's model chip (or Ctrl+P → Switch model); an @mention in any chat but the project's main chat | `swbctl model <chat-id> <model-id>` |
| Reasoning effort | `effort` | empty (the project's default effort when the model takes it, else the model's) | The model picker's effort row (from the composer's model chip, which shows the level in effect, or Ctrl+P → Switch model) | `swbctl effort <chat-id> <level\|default>` |
| Title | `title` | `New chat` (`Orchestrator` for a main chat); agents get one made from their task | not in the app | `swbctl chat new --title T` |
| Archived | `archived` | `false` | Sidebar → Archive / Restore from archive; an agent's header → Archive | none |

Send these to `PATCH /api/v1/threads/{id}`. Switching models keeps the workspace. The agent session restarts with a handoff brief made from the recent transcript. The effort must be a level of the chat's model (checked against the new model when both come in one request); a switch to a model that doesn't take it clears it. A new effort applies from the next model request and re-reads the conversation once.

<!-- source: internal/api/api.go:404-435, internal/api/api.go:964-998, internal/core/titles.go:57-59, internal/core/runtime.go:1034-1053, internal/cli, Sh1d0w/switchboard:src/backend.cpp:827, Sh1d0w/switchboard:src/backend.cpp:1138-1142, Sh1d0w/switchboard:src/ChatPane.qml:129-139, Sh1d0w/switchboard:src/Sidebar.qml:322 -->

## Built-in values

Apart from the idle stop, which has a `swbctl serve` flag, you can't change these without changing the code. They are listed here because they explain behaviour you'll notice.

### Chats and containers

| What | Value | Source |
|---|---|---|
| Idle chat containers stop after | 30 minutes (the `-idle-stop` flag) | `internal/daemon/serve.go` |
| Lean coordinators kept warm | the 3 most recently used, for 2 hours idle | `internal/core/runtime.go:852-857` |
| A done chat, or one you stopped (not a coordinator), stops after | 2 minutes idle, counted from your Stop or its turn's end | `internal/core/runtime.go` (`overIdleStop`) |
| Server checks containers every | 15 seconds | `internal/core/runtime.go:784` |
| Active agents per project | 4 (idle or finished agents don't count) | `internal/core/engine.go:81-83`, `internal/core/tools.go:502-512` |
| Agent depth | 1: only top-level chats start agents; agents ask their coordinator | `internal/core/engine.go:78-80`, `internal/core/tools.go:497` |
| Container CPU limit | 4 CPUs, or all of a smaller machine's | `internal/core/runtime.go:442` |
| Container memory limit | 8 GB | `internal/core/runtime.go:451` |
| Container process limit | 2,048 | `internal/core/runtime.go:451` |
| Container security | `--network none`, all capabilities dropped, `no-new-privileges`, runs as your user | `internal/core/runtime.go:445-451` |
| Docker for agents: each chat's VM | 20 GB of memory and 6 CPUs at most (three quarters of a smaller machine's memory, never under 4 GB); its disk up to 256 GB, as used | `internal/chatvm/manager.go` |
| Docker for agents: a VM stops after | 10 minutes without a Docker command and with no container running; at once when its chat stops | `internal/chatvm/manager.go` |
| Docker for agents: a first command waits for the VM image's build | 10 minutes, then says to run it again (the build goes on) | `internal/chatvm/manager.go` |
| Android devices: each device | 8 GB of memory (no swap) and 4 CPUs at most; its disk as used. The emulator's own memory grows under heavy use (measured: 4.3 GB after boot, then 30 to 40 MB a minute under a continuous test and UI loop, about 7 GB after 48 minutes; the growth is in the emulator's host process, with or without anyone watching the screen). Past 8 GB the kernel ends the emulator: the device fails with "the emulator ran out of the device's 8 GB of memory", is not started again by itself, keeps its apps and data, and the agent is told it can start it again | `internal/chatdev/manager.go` |
| Android devices: a device stops after | 20 minutes without adb use during a turn; 5 minutes (the setting) while its chat isn't working; at once when the user stops the chat, it's done, archived or deleted, or its container stops | `internal/chatdev/manager.go`, `internal/core/devicequiet.go` |
| Android devices: `switchboard_device_start` waits | 4 minutes, then answers "still preparing" (the preparation goes on) | `internal/core/devices.go` |
| Android devices: viewers of one screen | 4 | `internal/core/screen.go` |
| Browser: each browser | 2 GB of memory (the setting) and 2 CPUs; its profile, downloads and uploads up to 2 GB (the setting). Past its memory Chrome ends and the browser fails with the reason; past its disk it fails until freed or started `fresh` | `internal/chatweb` |
| Browser: a browser stops after | 20 minutes without the agent's use during a turn; 5 minutes (the setting) while its chat isn't working; up to 30 minutes while someone watches it; at once when its chat stops | `internal/core/browser.go` |
| Browser: viewers of one browser | 4 | `internal/core/screen.go` |
| Browser: the live view's action log | 20 lines a second per viewer, the rest counted in one line; addresses 300 characters (no query values), text 200 | `internal/core/browserscreen.go` |
| Push and pull-request permission from your message | the turn it started, and 2 hours at most; a message that waited longer than 2 hours carries none | `internal/store/store.go:1418-1424` |
| Ask mode: unanswered approval denied after | 30 minutes | `internal/core/permissions.go:16` |
| Automations checked every | 20 seconds; a failed start is retried every 5 minutes; at most one run every 15 minutes; 50 runs kept | `internal/core/automations.go`, `internal/core/timetable.go` |
| Model request size | 32 MB at most | `internal/core/net.go:348` |
| Host git operations time out after | 10 minutes | `internal/core/env.go:44-47` |

<!-- source: see the Source column -->

### Cleanup

| What | Value | Source |
|---|---|---|
| Cleanup sweep runs | every 10 minutes (the first 15 seconds after the server starts) | `internal/core/runtime.go:792-802` |
| One sweep works for at most | 3 minutes; the next sweep goes on from where it stopped | `internal/core/cleanup.go:96-130` |
| Base and published branches guarded | every sweep, and before a chat with a checkout starts: a changed `sb/main`, or a chat branch that no longer holds what it last published, is put back | `internal/core/base.go:14-24`, `internal/core/base.go:215-227`, `internal/core/runtime.go:679-695` |
| An archived chat keeps its workspace for | 10 minutes, so a quick follow-up reuses it (no wait when it was marked done) | `internal/core/cleanup.go:50`, `internal/core/cleanup.go:190-192` |
| Retention | runs at the end of each sweep | `internal/core/cleanup.go:133` |
| Unsent uploads are forgotten after | 24 hours | `internal/core/attachments.go:44` |
| Old runner and image versions on disk go | a week after a newer one takes over | `internal/core/assets.go:101-123` |

<!-- source: see the Source column -->

### Attachments

| What | Value | Source |
|---|---|---|
| Size of one file sent in one request | 20 MB (larger ones go in chunks) | `internal/core/attachments.go` (`MaxAttachmentSize`) |
| Size of one file (`uploads.max_file`) | 4 GB; at least 20 MB, at most 1 PB; `swbctl uploads set --max-file` or `PUT /api/v1/settings/uploads` | `internal/core/chunkupload.go` |
| Files per message | 10 | `internal/core/attachments.go` (`MaxAttachments`) |
| Total per message (`uploads.max_message`) | 8 GB; at least the size of one file; `swbctl uploads set --max-message` | `internal/core/chunkupload.go` |
| A chunk | 8 MB from the apps, at most 32 MB a request | `internal/core/chunkupload.go` (`UploadChunk`, `MaxChunkRequest`) |
| Unfinished chunked uploads | 10 a chat; forgotten after 24 hours untouched | `internal/core/chunkupload.go` (`maxOpenUploads`, `pendingUploadAge`) |
| Free disk an upload must leave | 5 GB, after twice the file and what other uploads will still take | `internal/core/blobstream.go` (`claimRoom`) |
| A chunk that sends nothing for | 2 minutes is cut off (`503`) | `internal/core/chunkupload.go` (`uploadIdle`) |
| Files an agent streamed out, not yet named by a call | kept an hour; at most 3 × the file limit a chat, oldest first | `internal/core/blobstream.go` (`heldBlobGrace`) |
| A video's full-quality file | kept for the newest version only; every version keeps its preview copy, poster and captions | `internal/core/video.go` |
| Images shown to a vision model | 4 in each batch of messages the agent receives, each up to 3,500 KB and 8,000 pixels a side; the rest are files to read | `internal/core/attachments.go:37-41`, `internal/core/attachments.go:245-254` |
| File name length | 200 bytes | `internal/core/attachments.go:43` |
| Where agents find attachments | `/work/.attachments` | `internal/core/attachments.go:35` |
| The app's cache of opened attachments | kept two weeks after last use | `Sh1d0w/switchboard:src/backend.cpp:1228-1235` |

<!-- source: see the Source column -->

### Context and compaction

| What | Value | Source |
|---|---|---|
| Context size when unknown | 128,000 tokens | `internal/store/store.go:235-238` |
| Room kept for a reply | a quarter of the context, at most 32,768 tokens; on a Claude subscription it only sets when the conversation is summarised, and Claude Code sets the reply's length | `internal/core/agentcfg.go` (`outputLimit`) |
| Compaction | on: the conversation is summarised as it nears the limit | `internal/core/agentcfg.go` (`compactAt`, `compactReserve`) |
| `RULES.md` given to every agent | whole, up to 16,000 bytes; past that, a note of how many rules are left out | `internal/core/memlayout.go` (`maxRulesPreamble`) |
| Memory recalled with a message | at most 3 passages, 1,800 bytes (700 each), from the first 1,500 bytes of the message | `internal/core/memrecall.go` |
| A report in the work log | about 2,400 bytes | `internal/core/worklog.go` (`workEntryMax`) |
| To-do list | 200 items of up to 500 characters | `internal/core/ctl.go:349` |

<!-- source: see the Source column -->

### Memory search

| What | Value | Source |
|---|---|---|
| Method | keyword search (SQLite FTS5, BM25) always; plus cosine similarity when an embedding model is set | `internal/core/memsearch.go:22-26` |
| Merge | Reciprocal Rank Fusion, k = 60 | `internal/core/memsearch.go:227-249` |
| Candidates from each method | 40 | `internal/core/memsearch.go:176` |
| Results for an agent / the app | 8 / 20 | `internal/core/tools.go:249`, `internal/api/api.go:253` |
| Passage size | up to 1,200 characters, split at headings | `internal/core/memsearch.go:36` |
| Query words used | 32 | `internal/core/memsearch.go:30` |
| Minimum similarity | 0.3 | `internal/core/memsearch.go:31` |
| Embedding retry after an outage | 2 minutes, doubling up to 30 minutes | `internal/core/memsearch.go:351-395` |

<!-- source: see the Source column -->

### Web search

| What | Value | Source |
|---|---|---|
| Searches per chat | 20 a minute, 300 a day | `internal/core/websearch.go` (`webPerMinute`, `webPerDay`) |
| Searches per project | 60 a minute, 1,000 a day | `internal/core/websearch.go` (`webProjectPerMinute`, `webProjectPerDay`) |
| Cache of identical searches | 10 minutes, 512 searches | `internal/core/websearch.go` (`webCacheTTL`, `webCacheMax`) |
| Results | 8 by default, 1 to 20; pages 1 to 10 | `internal/core/websearch.go` (`parseWebQuery`) |
| Snippet / title | about 300 / 200 characters | `internal/core/websearch.go` (`webSnippetMax`) |
| Query | at most 400 characters | `internal/core/websearch.go` (`parseWebQuery`) |
| A search waits for SearXNG | 14 seconds (engines get 3, at most 6) | `internal/core/websearch.go` (`querySearx`), `internal/core/searxng/settings.yml` |
| "Unavailable" notice in a chat | at most every 5 minutes | `internal/core/websearch.go` (`webUnavailable`) |
| Built-in instance | SearXNG 2026.11.20-cd6d28091 (by digest), 512 MB, 1 CPU, 256 processes | `internal/core/searxng.go` |
| Built-in restart after an outage | once for all waiting searches, only when it can't be reached or fails its health check; a failed start is retried after a minute | `internal/core/searxng.go` (`kickSearxng`) |

<!-- source: see the Source column -->

### Connected tools

| What | Value | Source |
|---|---|---|
| Calls per chat | 30 a minute, 1,500 a day | `internal/core/mcp.go` (`mcpLimits`) |
| Calls per project | 90 a minute, 6,000 a day | `internal/core/mcp.go` (`mcpLimits`) |
| Calls at once per server | 4 | `internal/core/mcpclient.go` (`mcpConcurrency`) |
| One call | 60 seconds by default (10 to 300 per server) | `internal/core/mcp.go` |
| Arguments / response | 64 KB / 4 MB | `internal/core/mcpclient.go` (`mcpMaxArgs`, `mcpMaxResponse`) |
| Result an agent reads | 60,000 characters, then "(truncated)" | `internal/core/mcp.go` (`maxMcpResult`) |
| Approvals waiting per chat | 3 | `internal/core/mcp.go` (`maxMcpPending`) |
| A tool's definition | 16 KB, else Off | `internal/core/mcp.go` (`maxMcpSchema`) |
| The agent's index of tools | 40 names per server, 2 KB in all | `internal/core/mcp.go` (`mcpPreamble`) |
| A browser sign-in | 10 minutes, single use; 16 waiting at most | `internal/core/mcpoauth.go` (`mcpAuthTTL`, `maxMcpAuths`) |
| Preferred callback port | 33418 | `internal/core/mcpoauth.go` (`McpPreferredCallbackPort`) |
| A sign-in renews | 60 seconds before it expires, and once after a refusal; weekly for servers some project uses | `internal/core/mcpoauth.go` |

<!-- source: see the Source column -->

### Artifacts and other limits

| What | Value | Source |
|---|---|---|
| Artifacts an agent deletes in one call | 100 | `internal/core/artifacts.go:18` |
| Artifacts deleted from the app at once | 1,000 | `internal/core/artifacts.go:19` |
| Machine capacity | 1 to 256 chats | `internal/core/machines.go:405-407` |
| Project skills | 100 per project, 32 KB each, 6,000-byte index | `internal/core/skills.go:64-70` |
| Server update upload | 512 MB per file | `internal/api/update.go:45` |

<!-- source: see the Source column -->
