---
title: swbctl Command Line
description: Every swbctl command and flag, the REST endpoint each one calls, and what it prints.
sidebar_position: 2
tags: [reference, cli]
---

`swbctl` is Switchboard's command-line client. It does what the desktop app does, from a terminal:
it adds providers, sets up projects, starts chats, sends messages, follows agents live and answers
the inbox. It is a thin client. Each command makes one or a few calls to the server's REST API
under `/api/v1` and prints the answer as text. This page covers every command the program
accepts, built from `cmd/swbctl/main.go`.

## Connecting to the server

<!-- source: cmd/swbctl/main.go:1-29, cmd/swbctl/main.go:964-992 -->

`swbctl` reads one setting, the `SB_ADDR` environment variable. It is the server's base URL, and
the default is `http://127.0.0.1:7777`, which is a server on this computer. Every request goes to
`$SB_ADDR/api/v1/...`.

```sh
# a server on this computer (the default)
swbctl project list

# another server, for example one on your tailnet
SB_ADDR=https://box.example.ts.net swbctl project list
```

There is no flag for the address, no config file and no token. The server has no accounts. It
trusts anything that can reach it, so it is meant to be reached only from this computer or your
tailnet.
If the server can't be reached, you get `error: cannot reach switchboardd at ...`.

<!-- source: internal/api/api.go:712-726 -->

Each request has a 10-minute timeout. The live views (`watch`, `--wait`, `project build`) stream
from `GET /api/v1/stream` and have no timeout.

## How arguments are parsed

<!-- source: cmd/swbctl/main.go:80-105 -->

- **Flags can go anywhere** on commands that take flags. `swbctl send c1 --wait "hi"` and
  `swbctl send c1 "hi" --wait` do the same thing. Go's `flag` package does the parsing, so `-wait`
  and `--wait` both work, and so do `--model ID` and `--model=ID`.
- **Repeatable flags** (`--repo`, `--env`, `--label`, `--machine-label`) can be given more than
  once.
- **Words are joined.** A message, task or name given as several words is joined with single
  spaces. Quote it anyway, so the shell leaves it alone.
- **Text that starts with a dash** reads as a flag. Put `--` in front of it:
  `swbctl send c1 -- "--force is wrong here"`. `--` protects only the one argument that follows it.
- **Commands without flags** (`chats`, `log`, `watch`, `rm`, `model`, `memory`, `skills`,
  `skill save`, `skill rm`, `skill import`, `skill file`, `artifacts`, `artifact`, `inbox`, `approve`, `deny`, `answer`,
  `provider rm`, `project rm`, `project list`,
  `project show`, `schedule list|run|rm`, `machine list|drain|resume|rm`) read their arguments by
  position. A word like `-h` there is taken as an id.

## Output

<!-- source: cmd/swbctl/main.go:645-808, cmd/swbctl/main.go:994-997 -->

- Most commands print plain text: one line per item, columns separated by spaces. There is no
  `--json` flag.
- `project show` and `models --test` print the server's answer as indented JSON.
- Commands that only change something (`rm`, `stop`, `model`, `project set`... see each command)
  print nothing, or a short confirmation, on success.
- `log`, `watch`, `send --wait`, `chat new --wait` and `project build` color their lines with ANSI
  escape codes. They do this even when the output isn't a terminal. To strip the colors, pipe
  through `sed 's/\x1b\[[0-9;]*m//g'`, as `scripts/smoke.sh` does.

## Exit codes

<!-- source: cmd/swbctl/main.go:69-78 -->

| Code | When |
| --- | --- |
| `0` | The command succeeded. Also for `swbctl`, `swbctl help`, `-h` and `--help`, and for `-h` after a command with flags. That prints Go's flag list, which has no descriptions. |
| `1` | Anything went wrong: a missing argument, an unknown command, an error from the server, or the server couldn't be reached. The message goes to stderr as `error: ...`. |
| `2` | A flag the command doesn't know (Go's `flag` package exits with 2). |

Server errors come through as the server's own `error` text, or as `HTTP <code>: <body>` when the
answer isn't JSON.

:::note
`--wait` and `project build` exit `0` when they finish watching, even if the chat ended in an
error or the image build failed. Check the printed lines, or `project show` for `build_status`.
:::

<!-- source: cmd/swbctl/main.go:851-859, cmd/swbctl/main.go:921-927 -->

## Built-in help

<!-- source: cmd/swbctl/main.go:31-73 -->

`swbctl`, `swbctl help`, `swbctl -h` and `swbctl --help` print this text, exactly:

```text
swbctl — Switchboard from the terminal

  swbctl machine add <name> [--label L]... [--capacity N]   another computer to run chats on
  swbctl machine list | drain <id> | resume <id> | rm <id> [--now]  (rm drains first; --now doesn't wait)
  swbctl automation add <project> --name N (--cron "0 9 * * 1-5" | --once "2026-12-01 09:00") "instructions"
                     [--tz Z] [--repo R]... [--model ID] [--mode helper|chat] [--notify never|attention|always]
                     [--after archive|keep] [--allow-push] [--allow-pr] [--paused]   an agent on a timetable
  swbctl automation list [project] | set <id> [flags] | pause|resume|run|rm|runs <id>
  swbctl automation preview (--cron C | --once T) [--tz Z]       next runs of a timetable
  swbctl schedule add|list|run|rm …                   (older form of automation)
  swbctl provider add <name> <base-url> [--key KEY]   add an OpenAI-compatible endpoint
  swbctl provider add <name> --kind anthropic|openai|google|openrouter --key KEY   add a vendor's API
  swbctl provider enable <id> <model>...               the OpenRouter models to offer (others stay in its catalog)
  swbctl provider list | rm <id>
  swbctl models [--test <model-id>] [--resolve NAME]   list models / run the capability test / resolve a name
  swbctl project create <name> [project flags]
  swbctl project set <id> [project flags]             change only the settings you name
      project flags: [--repo name=url]... [--model ID] [--bootstrap-file F] [--start-hook-file F]
                     [--env K=V]... [--network open|restricted|none] [--allow host,*.host,@npm]
                     [--machine-label L]... [--fallback-model ID] [--advisor ID|off|default]
                     [--agent-model ID|""]
                     (--fallback-model: switch to it when the provider keeps rate limiting;
                      --agent-model: the model agents start on unless one is named; "" the
                      model of the chat that starts them;
                      --advisor: the model its agents and plain chats consult, none, or the server's)
  swbctl project list | show <id>
  swbctl project secret <id> <NAME> <value> [--scope chat|start|build]
  swbctl project build <id> [--force]
  swbctl chat new <project-id> [--orchestrator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]
  swbctl send <chat-id> <message> [--wait] [--allow push,pr] [--mention MODEL-ID]...
                                                     --wait: follow until it and its agents finish
                                                       (chat new: only with a message)
                                                     --allow: your message permits pushing (push),
                                                       opening a PR (pr), or both (push,pr)
                                                     --mention: @mention that model (repeatable): the
                                                       coordinator runs the work on it, any other chat
                                                       asks it as a consult agent; the server adds the @token
  swbctl chats <project-id>                           tree of chats and agents
  swbctl log <chat-id>                                transcript
  swbctl watch <project-id>                           live activity of the whole project
  swbctl stop <chat-id> [--tree]
  swbctl end-consult <chat-id>                        end a consult agent: everything of it freed, its
                                                       chat kept read only
  swbctl compact <chat-id>                            summarise the chat's context now (after its turn)
  swbctl clear <chat-id>                              clear the chat's context: its agent's next turn
                                                       starts afresh (the transcript stays)
  swbctl rm <chat-id>                                 delete a chat and its agents, with all they made
  swbctl project rm <id>                              delete a project with everything in it
  swbctl model <chat-id> <model-id>                   switch a chat to another model
  swbctl effort <chat-id> <level|default>             a chat's reasoning effort (low, medium, high,
                                                       xhigh, max… as its model takes; default: none)
  swbctl memory <project-id> [path]
  swbctl memory tidy <project-id> [--wait]            tidy memory now: merge duplicates, drop stale facts
  swbctl memory revert <project-id> <commit>...       undo memory commits (newest first) with a new one
  swbctl skills <project-id> [name]                   list a project's skills (as /name), or show one
  swbctl skill save <project-id> <name> <file.md>      add or replace a project skill (frontmatter + text)
  swbctl skill rm <project-id> <name>                 (a skill name may start with / or not)
  swbctl skill import <project-id> <github-url> [--yes]  fetch a skill's folder from GitHub, show it, install it
  swbctl skill file <project-id> <name> <path>        print one of a skill's files
  swbctl artifacts <project-id> [words]               list (or search) a project's artifacts
  swbctl artifact <id> | artifact rm <id>...          show one, or delete some for good
  swbctl inbox | answer <inbox-id> <text> | approve <inbox-id> [--always] | deny <inbox-id>
                                                     --always: a connected tool's call, and allow that tool from now on
  swbctl mcp list | catalog | add <name> <url> (--oauth | --key KEY | --none) | connect <id>
  swbctl mcp on <id> | off <id> | disconnect <id> | rm <id> | tools <id>   connected tools (remote MCP servers)
  swbctl project mcp list|on|off|attach|detach|policy|calls <project> …   a project's connected tools
```

### What the help text leaves out

- **`--repo` doesn't need `name=`.** Given a bare URL, the name is the URL's last path part
  without `.git`.
  <!-- source: cmd/swbctl/main.go:590-600 -->
- **`provider add --kind` also accepts `openai-compatible`** (the default). A vendor kind
  (`anthropic`, `openai` or `google`) can take a base URL too; `openrouter` can't.
  <!-- source: cmd/swbctl/main.go:473, internal/core/kinds.go:103-125 -->
- The help text doesn't mention `SB_ADDR` or `help` itself.
- **`automation add` and `automation set` also take `--allow-mcp-ask`** (its runs may use
  connected tools set to Ask without asking). See [Automations](#automations).
- **`mcp add` has more flags** than the help line shows: `--preset`, `--scope`, `--on`,
  `--client-id`, `--client-secret`, `--header`, `--scheme`, and `mcp connect` takes `--port`. See
  [Connected tools](#connected-tools).
- The "usage:" error of `project build` doesn't list `--force`.

## Providers and models

A provider is an LLM endpoint: your own OpenAI-compatible server, or a vendor's API. Its models
become the models your chats can use.

### swbctl provider add

<!-- source: cmd/swbctl/main.go:432-456, internal/api/api.go:739-766, internal/core/kinds.go:30-60, internal/core/kinds.go:103-125 -->

```text
swbctl provider add <name> [<base-url>] [--kind KIND] [--key KEY]
```

This adds a provider and lists its models right away. It calls `POST /api/v1/providers` with
`name`, `kind`, `base_url` and `api_key`.

- `--kind` is `openai-compatible` (the default), `anthropic`, `openai`, `google` or `openrouter`.
  OpenRouter's address is fixed, its key is checked first, and it starts with no models:
  choose them with `provider enable` (or in the app).
- An OpenAI-compatible endpoint needs a base URL. A vendor kind fills in the vendor's own URL when
  you leave it out, and needs `--key`.
- A vendor's base URL must end in `/v1` (`/v1beta` for Google).

It prints `provider ID added`, then one `  model ID` line per model. If the provider was saved
but its models couldn't be listed, it also prints `warning: ...`.

```sh
swbctl provider add rtx5090 http://localhost:8000/v1
swbctl provider add claude --kind anthropic --key "$ANTHROPIC_API_KEY"
```

The key is stored on the server. Chat containers never see it: the server's gateway adds it to
each request.

### swbctl provider enable

<!-- source: cmd/swbctl/main.go:481-492, internal/core/openrouter.go:277-333 -->

```text
swbctl provider enable <provider id> <model>...
```

For OpenRouter: makes exactly these catalog models the provider's models (`PUT
/api/v1/providers/{id}/models`) and prints them. Models without tool calling, batch-only ones,
and ones still in use (to turn off) are refused.

### swbctl models --resolve

<!-- source: cmd/swbctl/main.go:119-128, internal/core/modelres.go:128-345 -->

```text
swbctl models --resolve "opus 5.5"
```

Prints the model id a name resolves to, by the rules `spawn_agent` uses, or the error with
the candidates.

<!-- source: internal/core/net.go:21-25 -->

### swbctl provider list

<!-- source: cmd/swbctl/main.go:457-465 -->

```text
swbctl provider list
```

This calls `GET /api/v1/providers`. It prints one line per provider: the id, name, base URL and
`key=true` or `key=false`, which says whether a key is set. The key itself is never shown.

### swbctl provider rm

<!-- source: cmd/swbctl/main.go:466-470, internal/api/api.go:65-67 -->

```text
swbctl provider rm <id>
```

This deletes a provider with `DELETE /api/v1/providers/{id}`.

```sh
swbctl provider rm "$PROVIDER"
```

### swbctl models

<!-- source: cmd/swbctl/main.go:115-136, internal/api/api.go:76-83, internal/api/api.go:133-145 -->

```text
swbctl models [--test <model-id>]
```

With no flag, this calls `GET /api/v1/models`. It prints each model's id, then its capabilities
as JSON.

With `--test`, it calls `POST /api/v1/models/test` for that model. The test checks tool calling
three times and vision with a known-answer image, then prints the result as JSON. Run it before
you give a model real work, because agents depend on tool calling.

```sh
swbctl models
swbctl models --test "$MODEL"
```

## Projects

A project holds repositories, a bootstrap script that builds its container image, settings,
secrets and chats.

### swbctl project create

<!-- source: cmd/swbctl/main.go:475-592, internal/api/api.go:769-891, internal/core/agentcfg.go:139-143 -->

```text
swbctl project create <name> [--repo name=url]... [--model ID] [--bootstrap-file F]
                     [--start-hook-file F] [--env K=V]... [--network open|restricted|none]
                     [--allow LIST] [--machine-label L]... [--fallback-model ID] [--advisor ID|off|default]
                     [--agent-model ID]
```

This creates a project with `POST /api/v1/projects` and prints its id. If the name is several
words, they're joined.

| Flag | Sends | What it sets |
| --- | --- | --- |
| `--repo name=url` | `repos` | A repository to clone. Repeat it for more. A bare URL takes its name from the URL. |
| `--model ID` | `default_model` | The model new chats use. Without it, the server picks the first model that can call tools. |
| `--bootstrap-file F` | `bootstrap` | A script, read from local file `F`, that builds the project's image. |
| `--start-hook-file F` | `start_hook` | A script, read from local file `F`, that a chat's container runs at start. Lean coordinator chats don't get it. |
| `--env K=V` | `env` | A plain environment variable for chats. Repeat it for more. Names are letters, digits and `_`, and don't start with a digit. |
| `--network M` | `network` | `open` (the default), `restricted` or `none`. See [Network policy](#network-policy). |
| `--allow LIST` | `allow` | The comma-separated allowlist for `restricted`. |
| `--machine-label L` | `machine_labels` | Chats run only on machines that have all these labels. Repeat it for more. |
| `--fallback-model ID` | `fallback_model` | A model to switch to when the provider keeps rate limiting. |
| `--agent-model ID` | `default_agent_model` | The model agents start on unless the user names one. `""` (the default): the model of the chat that starts them. |

When the project has a default model, the server also creates its main chat (the orchestrator).

```sh
swbctl project create myproj --repo api=https://github.com/me/api.git --bootstrap-file bootstrap.sh
swbctl project create smoke-calc --bootstrap-file bootstrap.sh --env SMOKE_VAR=hello-from-env
```

### swbctl project list

<!-- source: cmd/swbctl/main.go:593-601 -->

```text
swbctl project list
```

This calls `GET /api/v1/projects`. It prints one line per project: the id, name,
`model=`, `network=` and `image=`. `image=` shows the image's build status.

### swbctl project show

<!-- source: cmd/swbctl/main.go:602-611, internal/api/api.go:894-902 -->

```text
swbctl project show <id>
```

This calls `GET /api/v1/projects/{id}` and prints the answer as JSON. The answer has two parts:
`project` (all its settings) and `secrets` (each secret's name and scope, never its value).

```sh
swbctl project show "$PROJ" | jq -r .project.image
```

### swbctl project set

<!-- source: cmd/swbctl/main.go:568-592, internal/api/api.go:784-860, internal/api/api.go:904-937 -->

```text
swbctl project set <id> [--bootstrap-file F] [--start-hook-file F] [--env K=V]... [--model ID]
                       [--network M] [--allow LIST] [--repo name=url]... [--machine-label L]...
                       [--fallback-model ID]
```

This changes a project with `PATCH /api/v1/projects/{id}` and prints `updated ID`. The flags are
the same as for `project create`. Only the flags you give are sent.

:::warning
Each list flag replaces the whole list. `--env` replaces all variables, `--repo` all
repositories, `--allow` the whole allowlist and `--machine-label` all labels. To add one
variable, pass all of them again. (`swbctl project show` lists the current ones.)
:::

<!-- source: internal/api/api.go:792, internal/api/api.go:806, internal/api/api.go:831, internal/api/api.go:834 -->

A new bootstrap script starts an image rebuild in the background. Running chats keep their
container.

```sh
swbctl project set "$PROJ" --start-hook-file hook.sh
swbctl project set "$PROJ" --machine-label gpu
swbctl project set "$PROJ" --fallback-model "$OTHER_MODEL"
```

swbctl can't empty a list. `--allow ""` sends `"allow": null`, which the server reads as "not
given", so the old allowlist stays. The same goes
for variables and repositories.

<!-- source: cmd/swbctl/main.go:523-553 -->

### swbctl project build

<!-- source: cmd/swbctl/main.go:620-640, cmd/swbctl/main.go:892-930, internal/api/api.go:180-197 -->

```text
swbctl project build <id> [--force]
```

This builds the project's image with `POST /api/v1/projects/{id}/build` (`?force=1` with
`--force`). If the image already matches the bootstrap script, it prints
`image ready (up to date, nothing to build)` and stops. Otherwise it streams the build log from
`GET /api/v1/stream` until the build is ready or fails. (It first notes the project's latest
event with `GET /api/v1/projects/{id}/last_event`. While the stream is quiet, it checks
`GET /api/v1/projects/{id}` in case the build already finished.) `--force` rebuilds even an
up-to-date image.

```sh
swbctl project build "$PROJ"
```

### swbctl project rm

<!-- source: cmd/swbctl/main.go:563-567, internal/api/api.go:159-168, internal/core/cleanup.go:317-373, internal/store/cleanup.go:89-154 -->

```text
swbctl project rm <id>
```

This deletes a project and everything in it with `DELETE /api/v1/projects/{id}`: its chats,
repositories, memory, secrets, schedules and image. There is no confirmation and no undo. The
command returns at once. The cleanup runs on in the background on the server.

## Secrets and variables

A project has two kinds of settings for its environment:

- **Variables** (`--env K=V` on `project create` or `project set`) are plain values, visible in
  `project show`.
- **Secrets** are stored values that `project show` never prints. Each one has a scope that
  decides where it is used.

### swbctl project secret

<!-- source: cmd/swbctl/main.go:612-619, internal/api/api.go:939-963, internal/core/runtime.go:365-382 -->

```text
swbctl project secret <id> <NAME> <value> [--scope chat|start|build]
```

This sets (adds or replaces) a secret with `PUT /api/v1/projects/{id}/secrets/{name}`. The name
follows the same rule as variable names.

| Scope | Where the value goes |
| --- | --- |
| `chat` (default) | An environment variable in every chat's container. |
| `start` | Only the start hook gets it. |
| `build` | Only the image build (the bootstrap script) gets it. |

Scope keeps a value out of places that don't need it. For example, a deploy key a build needs
doesn't have to be readable by the agent.

```sh
swbctl project secret "$PROJ" NPM_TOKEN "$NPM_TOKEN" --scope build
swbctl project secret "$PROJ" API_KEY s3cr3t --scope chat
```

The value is a command-line argument, so it can land in your shell history. Pass it from a
variable as shown. swbctl has no command to delete a secret. The API has
`DELETE /api/v1/projects/{id}/secrets/{name}`.

<!-- source: internal/api/api.go:199-202 -->

## Network policy

Chat containers have no network of their own. Their only way out is a proxy that applies the
project's policy. You set it with `--network` and `--allow` on `project create` or `project set`.

<!-- source: internal/core/net.go:21-39, internal/core/net.go:105-125, internal/core/net.go:141-156, internal/api/api.go:816-823 -->

| `--network` | What chats can reach |
| --- | --- |
| `open` | Any public internet address. This is the default. |
| `restricted` | Only the hosts in `--allow`. |
| `none` | Nothing. |

In every mode, private, loopback, link-local and tailnet addresses are refused. That keeps
agents away from your LAN and your other machines.

`--allow` is a comma-separated list. Each entry is one of:

- an exact host, like `api.example.com`;
- a wildcard, like `*.example.com`, which matches any name ending in `.example.com`;
- a preset: `@npm`, `@pypi`, `@docker`, `@github`, `@gitlab`, `@go`, `@crates`, `@pub`,
  `@debian` or `@unity`. Each one expands to that registry's hosts.

```sh
swbctl project set "$PROJ" --network restricted --allow @npm,@github,api.example.com
swbctl project set "$PROJ" --network open
```

Don't confuse this `--allow` with the one on `chat new` and `send`, which grants push and PR
permission.

## Chats and messages

A chat runs in its own container on its own branch, `sb/` followed by the chat id. A coordinator
(orchestrator) chat can start agent chats, and agents report back to it.

### swbctl chat new

<!-- source: cmd/swbctl/main.go:173-206, internal/api/api.go:965-1008 -->

```text
swbctl chat new <project-id> [--orchestrator] [--model ID] [--title T] [--allow push,pr] [--wait] [message]
```

This creates a chat with `POST /api/v1/projects/{id}/threads` and prints its id. When you give a
message, it becomes the chat's first message and the chat starts working. Before creating it,
swbctl notes the project's latest event (`GET /api/v1/projects/{id}/last_event`), so `--wait`
shows everything from the new chat on.

| Flag | What it does |
| --- | --- |
| `--orchestrator` | Creates the chat with kind `orchestrator` instead of `chat`. |
| `--model ID` | The model to use. Without it, the project's default model. |
| `--title T` | A title. Without it, `Orchestrator` or `New chat`. |
| `--allow push,pr` | The first message grants permission to push and/or open a pull request. See [send](#swbctl-send). |
| `--wait` | After creating it, follows the chat live until it and all its agents finish. Only works with a message. |

```sh
swbctl chat new "$PROJ" --orchestrator --wait "Add rate limiting to the API, with tests"
CHAT=$(swbctl chat new "$PROJ" "Write a README for calc")
```

### swbctl send

<!-- source: cmd/swbctl/main.go:207-232, cmd/swbctl/main.go:879-959, cmd/swbctl/main.go:999-1006, internal/api/api.go:445-455, internal/core/tools.go:365-375 -->

```text
swbctl send <chat-id> <message> [--wait] [--allow push,pr] [--mention MODEL-ID]...
```

This posts your message with `POST /api/v1/threads/{id}/messages`. First it looks the chat up
with `GET /api/v1/threads/{id}` to find its project, and notes the project's latest event with
`GET /api/v1/projects/{id}/last_event`.

- `--wait` follows the chat live on `GET /api/v1/stream`. It returns when the chat and every
  agent under it are idle with no messages waiting, which it checks with
  `GET /api/v1/projects/{id}/threads`. Then it prints `— done`. `chat new --wait` works the
  same way.
- `--allow push`, `--allow pr` or `--allow push,pr` attaches a grant to this message. `push`
  lets the chat push its own branch. `pr` lets it open a pull request, and push too. Only
  these two words count (any case, comma-separated, or `--allow` given twice); anything else is an error and nothing is
  sent, so a typo can't send your message without the permission you meant.
  <!-- source: cmd/swbctl/main.go:106-120 -->
- `--mention <model-id>` (repeatable) @mentions that model, as picking it with `@` in the
  app does. The server writes the token (`@<label>`, plus ` · <account>` when another account
  has a model with that label) and appends it to your message. In the project's main chat it
  names the exact model and account for the work; in any other chat it asks that model as a
  consult agent (see the concepts' "Consult agents"), and two different models are refused. A model id that's gone is refused
  ("no longer available").

**Why grants:** an agent never pushes or opens a PR just because it decided to. You give that
permission with your message, and it lasts only for the turn that message starts, on the chat's
own branch. A coordinator passes it on to the agents it starts or messages in that turn, and
they too may use it only for their own branch. Without a grant, or for any other branch, the
push waits in your inbox as an approval.

<!-- source: internal/core/ctl.go:163-180, internal/core/base.go:37-46, internal/core/tools.go:142, internal/core/tools.go:371-375, internal/core/tools.go:546-549 -->

```sh
swbctl send "$CHAT" --wait "Run the tests and fix what fails"
swbctl send "$MAIN" --wait --allow push "Push your branch now."
swbctl send "$CHAT" --allow push,pr "Looks good. Push it and open a PR."
swbctl send "$MAIN" "Review the PR with" --mention "$WORK_OPUS"   # "… with @Claude Opus 5.5 · Work"
```

### swbctl chats

<!-- source: cmd/swbctl/main.go:233-242, cmd/swbctl/main.go:1007-1021, internal/api/api.go:203-213 -->

```text
swbctl chats <project-id>
```

This calls `GET /api/v1/projects/{id}/threads` and prints the project's chats as a tree, oldest
first. Agents are indented under the chat that started them. Each line shows the id, the title
(the role, for an agent), the status and the model. Then, when there are any, the pending
spawns (`GET /api/v1/projects/{id}/pending-spawns`): spawns the coordinator asked for that the
agent limit refused, not started yet, each with its id, role, the chat that asked and its task.

```sh
swbctl chats "$PROJ"
```

### swbctl log

<!-- source: cmd/swbctl/main.go:201-212, internal/api/api.go:436-444 -->

```text
swbctl log <chat-id>
```

This prints a chat's transcript from `GET /api/v1/threads/{id}/events`: your messages, the
agent's replies, tool calls with a one-line output, todos, agent activity and approvals.
It returns up to 5000 events.

```sh
swbctl log "$CHAT" | sed 's/\x1b\[[0-9;]*m//g' | less
```

### swbctl watch

<!-- source: cmd/swbctl/main.go:213-217, cmd/swbctl/main.go:810-860 -->

```text
swbctl watch <project-id>
```

This shows a whole project's activity live, from the server's event stream
(`GET /api/v1/stream?project=...&since=...`). It starts after the project's latest event, which it
gets from `GET /api/v1/projects/{id}/last_event`. Replies stream as they're written. It runs
until you press Ctrl+C.

```sh
swbctl watch "$PROJ"
```

### swbctl stop

<!-- source: cmd/swbctl/main.go:223-234, internal/api/api.go:477-479, internal/core/runtime.go:1013-1033 -->

```text
swbctl stop <chat-id> [--tree]
```

This stops a chat with `POST /api/v1/threads/{id}/stop` (`?tree=1` with `--tree`). Stopping
cancels the current turn and drops messages that haven't been delivered yet. It also ends the
turn's push/PR grant and denies any tool approvals that are waiting. `--tree` stops every agent
under the chat too.

```sh
swbctl stop "$ORCH" --tree
```

### swbctl end-consult

<!-- source: cmd/swbctl/main.go (end-consult), internal/api/api.go (end-consult), internal/core/consult.go (EndConsult) -->

```text
swbctl end-consult <chat-id>
```

This ends a [consult agent](../concepts/consult-agents.md) with `POST /api/v1/threads/{id}/end-consult`, as
End does in the apps: its turn is cancelled, its runner, processes and files in the asking chat's
container are freed, and its chat stays as a read-only record. The chat that asked it is told. A
chat that isn't a consult agent is refused; one that has ended already is left as it is.

### swbctl compact and swbctl clear

<!-- source: cmd/swbctl/main.go, internal/api/api.go, internal/core/contextactions.go -->

```text
swbctl compact <chat-id>
swbctl clear <chat-id>
```

These are the composer's `/compact` and `/clear`. `compact` summarises the chat's
conversation now, the same compaction the agent does on its own as its context fills
(`POST /api/v1/threads/{id}/compact`); the chat shows "Context compacted" when it's done.
`clear` frees the chat's context (`POST /api/v1/threads/{id}/clear`): the agent's next turn
starts a fresh session with only its instructions, the project's memory and skills; its todo
list is emptied, and the apps show the chat from the clear on. The transcript (on the server),
branch, workspace and artifacts stay. A chat at work does either when its
turn ends, and swbctl says so. `compact` fails with "Nothing to compact yet" when the agent has
no conversation (or it was just cleared).

```sh
swbctl compact "$ORCH"
```

### swbctl model

<!-- source: cmd/swbctl/main.go:235-239, internal/api/api.go:404-435 -->

```text
swbctl model <chat-id> <model-id>
```

This switches a chat to another model with `PATCH /api/v1/threads/{id}` (`model_id`).

```sh
swbctl model "$CHAT" "$OTHER_MODEL"
```

### swbctl effort

<!-- source: cmd/swbctl/main.go (case "effort"), internal/api/api.go (PATCH /threads/{id}), internal/core/effort.go -->

```text
swbctl effort <chat-id> <level|default>
```

This sets a chat's reasoning effort with `PATCH /api/v1/threads/{id}` (`effort`): a level its
model takes (`swbctl models` shows `caps.efforts`), or `default` to clear it (the project's
default effort then applies, else the model's own). A level the model doesn't take is refused
with the ones it does.

```sh
swbctl effort "$CHAT" high
swbctl effort "$CHAT" default
```

### swbctl rm

<!-- source: cmd/swbctl/main.go:218-222, internal/api/api.go:169-179, internal/core/cleanup.go:196-205, internal/core/cleanup.go:224-298, internal/store/cleanup.go:18-70 -->

```text
swbctl rm <chat-id>
```

This deletes a chat and all its agents with `DELETE /api/v1/threads/{id}`, with everything they
made: branches, transcripts and artifacts. There is no confirmation and no undo. The command
returns at once. The server finishes the cleanup in the background.

You can't delete a project's main chat this way. The server answers
`the project's main chat can't be deleted on its own: delete the project instead`, because the
main chat goes only with its project (`swbctl project rm`).

### Marking a chat done

swbctl has no `done` command. To archive a finished chat and free its disk, use the desktop app or
`POST /api/v1/threads/{id}/done`.

<!-- source: internal/api/api.go:527-539 -->

## Inbox and approvals

Agents ask you questions, and ask permission to push, run a command or call a connected
tool, through the inbox.

### swbctl inbox

<!-- source: cmd/swbctl/main.go:338-363, internal/api/api.go:568-575 -->

```text
swbctl inbox
```

This calls `GET /api/v1/inbox` and lists open items, one line each: the id, the kind in
brackets, the chat id and the body. Under a question with options it lists each option's label,
with `(recommended)` and a description when there is one. For a yes/no question it prints
`- Yes / No`.

A connected tool call (`[approval]` with `"action":"mcp_call"`) shows its body as stored:
the server, the tool, its title and the exact arguments as JSON. A sign-in item
(`[mcp_auth]`, no chat id) says which server needs you to sign in again and why; sign in with
[`swbctl mcp connect`](#swbctl-mcp-connect), or dismiss it with `swbctl answer <inbox-id> dismiss`.

### swbctl answer

<!-- source: cmd/swbctl/main.go:369-373, internal/core/ask.go:96-133 -->

```text
swbctl answer <inbox-id> <text>
```

This answers a question with `POST /api/v1/inbox/{id}/answer`. Each kind of question takes a
different answer:

- **Choice question:** give an option's label exactly.
- **Yes/no question:** give `Yes` or `No`.
- **Several options allowed:** give one label per line.
- **Free-text question:** any text.

The question decides whether other answers are allowed too.

```sh
swbctl answer "$ITEM" Postgres
swbctl answer "$ITEM" "$(printf 'Linux\nmacOS')"
```

### swbctl approve and swbctl deny

<!-- source: cmd/swbctl/main.go:364-368, internal/core/tools.go:563-610, internal/core/skills.go:658-712 -->

```text
swbctl approve <inbox-id> [--always]
swbctl deny <inbox-id>
```

These answer an approval with `POST /api/v1/inbox/{id}/answer`, sending the text `approve` or
`deny`. An approval is one of these:

- a push or pull request the chat had no grant for;
- a command waiting in a project that asks before running tools;
- a skill an agent wants to save. See [Skills](#skills);
- an automation an agent proposes;
- a call to a [connected tool](../concepts/connected-tools.md) set to Ask. `--always` also
  sets that tool to Allow for the project (it sends `"always": true`), so its next calls run
  without asking.

Denying a push throws away the staged commit. A skill is saved only if you approve it. In
`log` and `watch`, the request shows the skill's full text, so you can read it before you decide.

An agent's bootstrap script proposal is approved the same way. In `log` and `watch`, the request
shows what it does (set, change or remove the script), its reason, the names of the build
secrets the script can read, and the diff against the current script, so you can read it before
you decide. Approving builds the image from it first and saves the script only if the build
succeeds; nothing is saved if the script or the build secrets' names changed after the agent
read them.

```sh
APPROVAL=$(swbctl inbox | awk '/approval/ {print $1; exit}')
swbctl approve "$APPROVAL"
```

## Memory

### swbctl memory

<!-- source: cmd/swbctl/main.go:240-257, internal/api/api.go:215-236 -->

```text
swbctl memory <project-id> [path]
```

Memory is the notes agents keep for a project. With only a project id, this lists the memory
files from `GET /api/v1/projects/{id}/memory`, one path per line. With a path, it prints that
file from `GET /api/v1/projects/{id}/memory/{path}`.

```sh
swbctl memory "$PROJ"
swbctl memory "$PROJ" "$FILE"   # a path from the list above
```

### swbctl memory tidy, swbctl memory revert

<!-- source: cmd/swbctl/main.go:1094-1160, internal/api/memtidy.go -->

```text
swbctl memory tidy <project-id> [--wait]
swbctl memory revert <project-id> <commit>...
```

`memory tidy` starts a [memory tidy](../concepts/memory-hygiene.md) now and prints its chat
id. With `--wait` it follows the tidy's work and ends with its summary line and the diff of
what changed; it stops with an error if the tidy fails or is stopped. `memory revert` undoes
memory commits (a tidy's, from its `memory_tidied` event) with one new commit and prints
it.

## Skills

<!-- source: internal/core/skills.go:22-46, internal/core/skills.go:598-623, internal/core/runtime.go:940-948 -->

A skill is a written set of instructions for one kind of task, such as writing the bootstrap
script. Every agent in the project can use it, whatever its model.

- **System skills** ship with Switchboard and are read-only: `bootstrap`, `code-review`, `html-artifact`, `plan-format`, `design-canvas`, `record-flows`, `motion-video` and `skill-creator`.
- **Project skills** are yours. A project skill replaces the system skill of the same name.
- **How agents use them:** agents see a list of names and descriptions, and load a skill's text
  when a task matches it.
- **How you run one:** start a message with a slash and the skill's name, for example
  `swbctl send "$CHAT" "/bootstrap"`. The server adds the skill's instructions to the message, so
  this works from swbctl as well as from the app.
- **What a skill can't do:** it runs nothing and grants nothing. Push and PR permission still
  come only from your own message.

### swbctl skills

<!-- source: cmd/swbctl/main.go:303-330, internal/api/skills.go:17-38, internal/core/skills.go:290-354 -->

```text
swbctl skills <project-id> [name]
```

With only a project id, this lists the project's skills from
`GET /api/v1/projects/{id}/skills`. Each line shows the name after a `/`, then `system` or
`project`, then the description. A system skill that a project skill replaces is marked
`(replaced by the project's)`.

With a name, it shows the skill in effect under that name, using
`GET /api/v1/projects/{id}/skills/{name}`. It prints a heading line, then an `arguments:` line
if the skill has one, a `from:` line for an imported one (its GitHub folder at a commit), its
files (path, size, `(script)` or `(data)`), then the instructions. The name works with or without the `/`, here and
in `skill save` and `skill rm`, so you can paste it as the list shows it.
<!-- source: cmd/swbctl/main.go:122-123 -->

```sh
swbctl skills "$PROJ"
swbctl skills "$PROJ" bootstrap
```

### swbctl skill save

<!-- source: cmd/swbctl/main.go:331-343, internal/api/skills.go:39-71, internal/core/skills.go:38-46, internal/core/skills.go:63-142, internal/core/skills.go:156-203, internal/core/skills.go:454-523 -->

```text
swbctl skill save <project-id> <name> <file.md>
```

This adds a project skill, or replaces its `SKILL.md`, from a local Markdown file. It sends the file as
`content` to `PUT /api/v1/projects/{id}/skills/{name}` and prints nothing on success. The
skill's other files stay.

The file starts with a short front-matter block, then the instructions:

```markdown
---
name: release
description: Tag and publish a new version
arguments: the version number (optional)
---
1. Run the tests.
2. ...
```

The server checks the file before it saves it:

- `name` must match the name you give on the command line. It is 1 to 40 lowercase letters,
  digits and dashes.
- `description` is required, at most 1024 characters.
- `arguments` is optional (`argument-hint` also works). It is one line of at most 100
  characters.
- The instructions can't be empty, can be at most 64 KB, and can't contain control or invisible
  characters.
- A project has at most 100 skills.
- A skill that contains the value of one of the project's secrets is refused. Every agent reads
  skills as plain text, so refer to a secret by its name.

swbctl doesn't send a base version, so a save replaces whatever is there, even if someone changed
it meanwhile. Your own saves don't need approval. When an agent wants to save a skill, you
approve it in the inbox, because agents follow a skill like your own words.

```sh
swbctl skill save "$PROJ" release release.md
```

### swbctl skill rm

<!-- source: cmd/swbctl/main.go:331-334, internal/api/skills.go:73-78, internal/core/skills.go:525-555 -->

```text
swbctl skill rm <project-id> <name>
```

This deletes a project skill with `DELETE /api/v1/projects/{id}/skills/{name}`. If it replaced a
system skill, the system skill comes back. System skills can't be deleted. The project keeps
the skill's history in git.

```sh
swbctl skill rm "$PROJ" release
```

### swbctl skill import

```text
swbctl skill import <project-id> <github-url> [--yes]
```

This fetches a skill's folder from GitHub (`POST /api/v1/projects/{id}/skill-imports`), only
that folder, at the commit its branch or tag points to now. It prints the skill's name and
description, where it comes from, every file with its size (scripts marked), what the
automatic checks found (`  ! <file>:<line> <why>: <text>`, or "automatic checks: nothing
matched"), the hidden files left out, and a warning when it has scripts, then asks
`Install it? [y/N]`. Yes installs it
(replacing the project's skill of that name); anything else drops what was fetched. `--yes`
installs without asking. The link may point at the skill's folder, its `SKILL.md`, or a
repository holding one skill; see [Skills](../concepts/skills.md#importing-a-skill-from-github).

```sh
swbctl skill import "$PROJ" https://github.com/pbakaus/impeccable/tree/main/.agent/skills/impeccable
```

### swbctl skill file

```text
swbctl skill file <project-id> <name> <path>
```

Prints one of a skill's files as it is
(`GET /api/v1/projects/{id}/skills/{name}/files/{path}`), for example a script before you let
agents run it.

```sh
swbctl skill file "$PROJ" impeccable scripts/impeccable
```

## Artifacts

Artifacts are documents agents write for you, like plans, reports and notes, and they're
versioned.

### swbctl artifacts

<!-- source: cmd/swbctl/main.go:299-315, internal/api/artifacts.go:18-30, internal/store/artifacts.go:110-142 -->

```text
swbctl artifacts <project-id> [words]
```

This lists a project's artifacts, newest first, with `GET /api/v1/projects/{id}/artifacts`. Add
words to search (`?q=`). Each line shows the id, `v` with the version number, the kind in
brackets, the title and a snippet: the first line, or the matching text when you search. The
server returns up to 200.

```sh
swbctl artifacts "$PROJ"
swbctl artifacts "$PROJ" rate limiting
```

### swbctl artifact

<!-- source: cmd/swbctl/main.go:316-337, internal/api/api.go:541-549 -->

```text
swbctl artifact <id>
```

This prints one artifact from `GET /api/v1/artifacts/{id}`. First comes a heading line with the
title, version, kind and author, then the content.

### swbctl artifact rm

<!-- source: cmd/swbctl/main.go:320-331, internal/api/artifacts.go:31-43 -->

```text
swbctl artifact rm <id>...
```

This deletes artifacts for good, one `DELETE /api/v1/artifacts/{id}` at a time, and prints
`deleted ID` for each. It stops at the first one that fails, so the ones before it are already
gone.

```sh
swbctl artifact rm "$AR1" "$AR2"
```

## Automations

An automation starts an agent with instructions on a timetable; see [Automations](../concepts/automations.md).

### swbctl automation add

```
swbctl automation add <project> --name N (--cron "0 9 * * 1-5" | --once "2026-12-01 09:00") [options] "instructions"
```

Options: `--tz Europe/Berlin` (default this computer's zone), `--repo NAME` (repeat; default all), `--model ID`, `--mode helper|chat`, `--notify never|attention|always`, `--after archive|keep`, `--allow-push`, `--allow-pr`, `--allow-mcp-ask` (its runs may use connected tools set to Ask without asking, only while running), `--paused`. `--cron` is read in the time zone; `--once` is a local date and time there. Prints `automation ID added: <timetable in words>`.

### swbctl automation set

```
swbctl automation set <id> [--name N] [--cron C | --once T] [--task "instructions"] [options]
```

Changes only the flags given, and prints the timetable and the new revision. Switch a flag
such as `--allow-mcp-ask` off with `--allow-mcp-ask=false`.

### swbctl automation list, runs, preview

`list [project]` prints one line per automation (id, on or paused, name, timetable, next run) and its last run. `runs <id>` prints its run history. `preview (--cron C | --once T) [--tz Z]` prints a timetable in words and its next three runs, or what's wrong with it.

### swbctl automation pause, resume, run, rm

Switch it off or on, start a run now (prints the run's chat), or delete it with its history.

### swbctl schedule (older form)


A schedule starts an agent under the project's main chat at set times. The agent does the task,
reports back and is archived like any agent.

<!-- source: internal/core/schedules.go:13-75 -->

### swbctl schedule add

<!-- source: cmd/swbctl/main.go:384-397, internal/api/api.go:293-304 -->

```text
swbctl schedule add <project> --name N --cron "0 3 * * *" "task"
```

This adds a schedule, turned on, with `POST /api/v1/projects/{id}/schedules`, and prints
`schedule ID added`. `--cron` takes the usual five fields: minute, hour, day of month, month,
day of week. Both a name and a task are required, and the server refuses a cron line that never
comes round.

```sh
swbctl schedule add "$PROJ" --name nightly-deps --cron "0 3 * * *" "Update dependencies and run the tests"
```

### swbctl schedule list

<!-- source: cmd/swbctl/main.go:398-413, internal/api/api.go:285-292 -->

```text
swbctl schedule list <project>
```

This calls `GET /api/v1/projects/{id}/schedules`. It prints one line per schedule: the id, name,
cron line and the next run (`next YYYY-MM-DD HH:MM`), or `off`. If the last run failed, a second
line gives the reason.

### swbctl schedule run

<!-- source: cmd/swbctl/main.go:414-420, internal/api/api.go:320-327 -->

```text
swbctl schedule run <id>
```

This runs a schedule now with `POST /api/v1/schedules/{id}/run` and prints
`started agent ID`.

### swbctl schedule rm

<!-- source: cmd/swbctl/main.go:421-422, internal/api/api.go:317-319 -->

```text
swbctl schedule rm <id>
```

This deletes a schedule with `DELETE /api/v1/schedules/{id}`. swbctl can't turn a schedule off
without deleting it. The API's `PUT /api/v1/schedules/{id}` takes `enabled`.

## Connected tools

<!-- source: cmd/swbctl/mcp.go, cmd/swbctl/main.go (approve --always) -->

[Connected tools](../concepts/connected-tools.md) are remote MCP servers (Jira, Linear,
GitHub…) that agents use through the control plane. Add and sign in to a server once, for
every project (switched on everywhere, or only in the projects that switch it on) or as one
project's own. See
[Connect Jira, Linear, GitHub and other tools](../how-to/connect-tools.md).

### swbctl mcp list, catalog

```text
swbctl mcp list
swbctl mcp catalog
```

`list` prints one line per server: its id, slug (the name agents use), host, where it's used
(`global, on`, `global, off` or `project pj_…`), status (`new`, `connected`, `needs_auth`,
`error`), tool count, how many projects use it, and the status detail. `catalog` prints the built-in presets (`atlassian`, `linear`, `github`) with their
address and notes.

### swbctl mcp add

```text
swbctl mcp add <name> <url> [--preset ID] [--scope global|project:<id>] [--on] --oauth [--client-id ID [--client-secret S]]
swbctl mcp add <name> <url> [--preset ID] [--scope …] [--on] --key KEY [--header H] [--scheme bearer|basic|raw]
swbctl mcp add <name> <url> [--preset ID] [--scope …] [--on] --none
```

Adds a server with `POST /api/v1/mcp/servers` and prints its id, slug and status.
`--scope project:<id>` makes it that project's own (only its agents get it; it's deleted with
the project); the default, `global`, is for every project. `--on` switches a global one on for
every project at once; without it, no project gets it until one switches it on
(`swbctl project mcp on`). Choose one way to sign in:

- `--oauth`: in the browser, afterwards with `swbctl mcp connect`. `--client-id` (and
  `--client-secret`) give a client you registered with the service, for one without automatic
  registration such as GitHub; register the callback `http://127.0.0.1:33418/callback` there.
- `--key KEY`: a key or token, sent in `--header` (default `Authorization`) as a Bearer
  token (default), `basic` (write the key as `user:token`) or `raw`. It's tested at once: a
  refused key isn't saved.
- `--none`: the server needs no sign-in.

```sh
swbctl mcp add Linear https://mcp.linear.app/mcp --preset linear --key "$LINEAR_API_KEY"
swbctl mcp add Jira https://mcp.atlassian.com/v1/mcp/authv2 --preset atlassian --oauth --scope project:pj_…
```

### swbctl mcp on, off

```text
swbctl mcp on <id>
swbctl mcp off <id>
```

Switches a global server on or off for every project (`PATCH /api/v1/mcp/servers/{id}`
`{global_on}`). A project that switched it on or off for itself keeps its choice. A project's
own server has no such switch: use `swbctl project mcp on|off`.

A key given on the command line can end up in your shell history: read it from a variable
or a file, as above.

### swbctl mcp connect

```text
swbctl mcp connect <id> [--port 33418]
```

Signs in to a server in the browser, from any computer. It prints the scopes the service
will ask for and an address: open it in a browser and sign in. The browser then goes to
`http://127.0.0.1:33418/callback?…`, which may not load (nothing listens there, and that's
fine). Copy the whole address from the browser's address bar and paste it at the prompt.
`swbctl` sends it with `POST /api/v1/mcp/auth/complete` and prints the server's status and
tool count. Ending the input (Ctrl+D) without an address cancels the sign-in. The sign-in is good for 10 minutes.

`--port` changes the port in the callback address; a server with a client id you registered
needs the default, 33418.

### swbctl mcp disconnect, rm, tools

`disconnect <id>` signs out (the service is asked to revoke the sign-in) and keeps the
server. `rm <id>` removes it, with every project's switch and tool choices for it (the call
log stays). `tools <id>` reads its tool list again and prints what was added, removed
and changed.

### swbctl project mcp

```text
swbctl project mcp list <project>
swbctl project mcp on <project> <server-id>
swbctl project mcp off <project> <server-id>
swbctl project mcp attach <project> <server-id> [--off]
swbctl project mcp detach <project> <server-id>
swbctl project mcp policy <project> <server-id> <tool>=allow|ask|off...
swbctl project mcp calls <project> [--limit N]
```

- `list` first says how many tool names the servers put in its agents' instructions, then
  prints each server the project sees (every global one and its own): on or off, why
  (`this project's own`, `global, on everywhere`, `global, off everywhere`, or `global, on
  here` / `off here` when the project chose), status, and how many tools are allowed, ask or
  off; under it each tool: its policy, name, title and the marks `new`, `changed`,
  `destructive` and `too_large`. A project with no network says so first.
- `on` and `off` switch a server on or off for the project. The first time the project gets
  it, its tools get the default policies (for a catalog server, read-only tools Allow and the
  rest Ask; for others, every tool Ask). `attach` is the same as `on` (`--off`: `off`).
- `detach` forgets the project's switch and tool choices for a global server: it follows the
  server's switch for every project again. A project's own server is removed with
  `swbctl mcp rm` instead.
- `policy` sets tools' policies (the server's switch stays as it is):
  `swbctl project mcp policy pj_… ms_… getJiraIssue=allow createJiraIssue=ask`.
- `calls` prints the call log, newest first (50 by default): time, chat, server, tool, how it
  was let through, outcome and duration.

## Machines

Machines are the computers that run chats. The server's own computer is one, and you can add
more Linux machines with Docker.

### swbctl machine add

<!-- source: cmd/swbctl/main.go:1006-1027, internal/api/machines.go:29-50 -->

```text
swbctl machine add <name> [--label L]... [--capacity N]
```

This registers a machine with `POST /api/v1/machines`. `--label` gives it labels projects can ask
for (repeatable). `--capacity` is how many chats it runs at once; the default is 4.

It prints an install command to run on the new machine, and a one-time token. **The token is
shown only this once**, and the server keeps only its hash. If the install command has
`127.0.0.1` or `localhost` in it, swbctl warns you, because another machine can't reach that
address. Put `tailscale serve` in front of the server and restart it with `PUBLIC_URL` set to
your tailnet name.

```sh
swbctl machine add gpu-box --label gpu --capacity 8
```

<!-- source: internal/core/machines.go:380-385 -->

### swbctl machine list

<!-- source: cmd/swbctl/main.go:1028-1046, internal/api/machines.go:21-28 -->

```text
swbctl machine list
```

This calls `GET /api/v1/machines`. It prints one line per machine: the id, name, `online` or
`offline`, its state (`active` or `draining`), running chats out of its capacity, and its labels.

### swbctl machine drain and swbctl machine resume

<!-- source: cmd/swbctl/main.go:1047-1052, internal/api/machines.go:51-85 -->

```text
swbctl machine drain <id>
swbctl machine resume <id>
```

These set a machine's state with `PATCH /api/v1/machines/{id}`. `drain` sets it to `draining`, so
it takes no new chats. `resume` sets it back to `active`, which also cancels a pending removal.

### swbctl machine rm

<!-- source: cmd/swbctl/main.go:1120-1148, internal/api/machines.go:99-108, internal/core/machines.go:418-425 -->

```text
swbctl machine rm <id> [--now]
```

This removes a machine with `DELETE /api/v1/machines/{id}`. Without `--now`, the machine drains
first: it takes no new chats and leaves once its running ones finish. Its chats carry on
elsewhere with their next message, from their branches. With `--now` (`?force=1`), its chats
stop at once and its token stops working right away. `--now` can go before or after the id.

```sh
swbctl machine rm "$MACHINE"
swbctl machine rm "$MACHINE" --now
```

## Usage

swbctl has no usage command. Token usage and cost are in the desktop app and at
`GET /api/v1/usage?days=N` (30 days by default, up to 366).

<!-- source: internal/api/api.go:345-356 -->

## Server

swbctl has no server commands. The server's health, version, updates and restart are in the
desktop app and at these endpoints:

- `GET /api/v1/health`
- `GET /api/v1/whoami`
- `POST /api/v1/server/update`
- `POST /api/v1/server/restart`

```sh
curl -s "${SB_ADDR:-http://127.0.0.1:7777}/api/v1/health"
```

<!-- source: internal/api/api.go:51-61, internal/api/update.go:217-240 -->

## What the live views show

<!-- source: cmd/swbctl/main.go:669-786, cmd/swbctl/main.go:796-806 -->

`log`, `watch`, `--wait` and `project build` print each event as one line, starting with the chat
id. `warning` and `build` lines start with `project` instead, and build output lines have no
prefix. Events not listed here aren't printed.

| Event | Printed as |
| --- | --- |
| `user_message` | `you:` and your text, plus `(skill NAME)` when the message ran a skill |
| `skill_saved` | `✎ skill NAME created by ...` (or `updated`) |
| `assistant_text` | The finished reply. Only `log` prints it. |
| `assistant_delta` | The reply as it's written, in bold. Only the live views print it. |
| `reasoning` | `…` and the first 140 characters, dimmed |
| `tool_call` | `✓` or `✗` and the tool's title (`log` adds a line of output) |
| `todo_update` | `todos:` with ☐ to do, ▶ in progress, ☑ done |
| `agent_message` | `⇄ from → to [kind]:` and the text |
| `subagent_started`, `subagent_finished` | `+ spawned ID (role) on model`, `✓ agent ID (role) reported` (no role shown when it's the default, `agent`) |
| `status` | `status →` and the new status |
| `memory_write` | `✎ memory` with the path and reason |
| `artifact`, `artifacts_deleted` | `▤ artifact ...`, `▤ deleted N artifact(s) ...` |
| `media` | `▣ attached` with name, type and size; an agent's file in the main chat adds `by <agent id> (<role>)` |
| `approval` | `? wants to push REPO — swbctl approve ID (or deny)` (or `open a PR for`, or `run:` a command). For a skill: `? wants to save the skill /NAME (description) — read it, then swbctl approve ID (or deny)`, then the skill's text, each line after `│`. For a bootstrap script: `? wants to set|change|remove the bootstrap script (REASON) — read it, then swbctl approve ID (or deny)`, the names of the build secrets it can read, then the diff, each line after `│`. `approval_resolved` for it shows how the build went: `… building the image`, then `saved`, or why it wasn't saved. Invisible and control characters are removed first, so what you read is what's there. For a connected tool's call: `? wants to call SERVER TOOL with ARGS — swbctl approve ID [--always] (or deny)`, the arguments as one line of JSON, at most 300 characters. |
| `approval_resolved` | `✓ approved` or `✗ declined`; a connected tool's call adds how it ended (`· done`, `· failed`, `· stale`) |
| `mcp_call` | `⌁ SERVER · TOOL · N ms`, plus the outcome when it isn't `ok`, and "ran without asking: this automation may" when an automation's switch let it run |
| `pushed`, `pull_request` | `⇡ pushed BRANCH to REPO URL`, `⇡ pull request #N: URL` (or `merge request` on GitLab) |
| `question` | `? asks you (ID):` and the question |
| `warning`, `error` | `warning:` or `error:` and the message |
| `egress_blocked` | `network blocked:` with the host and reason |
| `build`, `build_log` | `image build:` with status, and the build's output lines |
| `run_finished` | `turn finished (stop reason)` |
| `start_hook` | `start hook ok=true` or `ok=false` |
| `handoff` | `⇆ model A → B` (a switch to another model) |

## Command index

<!-- source: cmd/swbctl/main.go:107-376, cmd/swbctl/main.go:378-643, cmd/swbctl/main.go:1001-1078 -->

Every command the program dispatches, with the REST call it makes:

| Command | REST call |
| --- | --- |
| `help`, `-h`, `--help` | none |
| `provider add` | `POST /api/v1/providers` |
| `provider list` | `GET /api/v1/providers` |
| `provider rm` | `DELETE /api/v1/providers/{id}` |
| `models` | `GET /api/v1/models`, or `POST /api/v1/models/test` with `--test` |
| `project create` | `POST /api/v1/projects` |
| `project list` | `GET /api/v1/projects` |
| `project show` | `GET /api/v1/projects/{id}` |
| `project set` | `PATCH /api/v1/projects/{id}` |
| `project secret` | `PUT /api/v1/projects/{id}/secrets/{name}` |
| `project build` | `GET /api/v1/projects/{id}/last_event`, `POST /api/v1/projects/{id}/build`, then `GET /api/v1/stream` (and `GET /api/v1/projects/{id}` while it's quiet) |
| `project rm` | `DELETE /api/v1/projects/{id}` |
| `chat new` | `GET /api/v1/projects/{id}/last_event`, `POST /api/v1/projects/{id}/threads` (with `--wait`: `GET /api/v1/stream`, `GET /api/v1/projects/{id}/threads`) |
| `send` | `GET /api/v1/threads/{id}`, `GET /api/v1/projects/{id}/last_event`, `POST /api/v1/threads/{id}/messages` (with `--wait`: `GET /api/v1/stream`, `GET /api/v1/projects/{id}/threads`) |
| `chats` | `GET /api/v1/projects/{id}/threads` |
| `log` | `GET /api/v1/threads/{id}/events` |
| `watch` | `GET /api/v1/projects/{id}/last_event`, `GET /api/v1/stream` |
| `stop` | `POST /api/v1/threads/{id}/stop` |
| `model` | `PATCH /api/v1/threads/{id}` |
| `rm` | `DELETE /api/v1/threads/{id}` |
| `inbox` | `GET /api/v1/inbox` |
| `answer`, `approve`, `deny` | `POST /api/v1/inbox/{id}/answer` |
| `memory` | `GET /api/v1/projects/{id}/memory`, `GET /api/v1/projects/{id}/memory/{path}` |
| `skills` | `GET /api/v1/projects/{id}/skills`, or `GET /api/v1/projects/{id}/skills/{name}` with a name |
| `skill save` | `PUT /api/v1/projects/{id}/skills/{name}` |
| `skill rm` | `DELETE /api/v1/projects/{id}/skills/{name}` |
| `artifacts` | `GET /api/v1/projects/{id}/artifacts` |
| `artifact` | `GET /api/v1/artifacts/{id}` |
| `artifact rm` | `DELETE /api/v1/artifacts/{id}` |
| `automation list` | `GET /api/v1/automations[?project=]` |
| `automation add` | `POST /api/v1/automations` |
| `automation set`, `pause`, `resume` | `PATCH /api/v1/automations/{id}` |
| `automation run` | `POST /api/v1/automations/{id}/run` |
| `automation runs` | `GET /api/v1/automations/{id}/runs` |
| `automation rm` | `DELETE /api/v1/automations/{id}` |
| `automation preview` | `POST /api/v1/automations/preview` |
| `schedule add` | `POST /api/v1/projects/{id}/schedules` |
| `schedule list` | `GET /api/v1/projects/{id}/schedules` |
| `schedule run` | `POST /api/v1/schedules/{id}/run` |
| `schedule rm` | `DELETE /api/v1/schedules/{id}` |
| `mcp list` | `GET /api/v1/mcp/servers` |
| `mcp catalog` | `GET /api/v1/mcp/catalog` |
| `mcp add` | `POST /api/v1/mcp/servers` |
| `mcp connect` | `POST /api/v1/mcp/servers/{id}/auth`, then `POST /api/v1/mcp/auth/complete` (or `DELETE /api/v1/mcp/auth/{state}` when cancelled) |
| `mcp disconnect` | `POST /api/v1/mcp/servers/{id}/disconnect` |
| `mcp rm` | `DELETE /api/v1/mcp/servers/{id}` |
| `mcp tools` | `POST /api/v1/mcp/servers/{id}/refresh-tools` |
| `project mcp list` | `GET /api/v1/projects/{id}/mcp` |
| `project mcp attach`, `project mcp policy` | `PUT /api/v1/projects/{id}/mcp/{server}` |
| `project mcp detach` | `DELETE /api/v1/projects/{id}/mcp/{server}` |
| `project mcp calls` | `GET /api/v1/projects/{id}/mcp/calls` |
| `machine add` | `POST /api/v1/machines` |
| `machine list` | `GET /api/v1/machines` |
| `machine drain`, `machine resume` | `PATCH /api/v1/machines/{id}` |
| `machine rm` | `DELETE /api/v1/machines/{id}` |

## `swbctl advisor`

```sh
swbctl advisor                 # the server's default advisor
swbctl advisor set <model-id>  # choose it
swbctl advisor off             # none (projects can still choose their own)
```

A project chooses its own with `swbctl project set <id> --advisor <model-id>|off|default`. See [The advisor](../concepts/advisor.md).

<!-- source: cmd/swbctl/main.go (advisorCmd, projectBody) -->
