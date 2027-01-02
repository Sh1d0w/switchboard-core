---
title: swbctl Command Line
description: Every swbctl command and flag, the REST endpoint each one calls, and what it prints.
sidebar_position: 2
tags: [reference, cli]
---

`swbctl` is Switchboard in one binary. It is the server (`swbctl serve`), a machine of a
server's pool (`swbctl machine serve`), the server's own maintenance (`restore`, `backup-reset`,
`network check`), and the command-line client for all of it. As a client it does what the desktop
app does, from a terminal: it adds providers, sets up projects, starts chats, sends messages,
follows agents live and answers the inbox. Each client command makes one or a few calls to the
server's REST API under `/api/v1` and prints the answer as text. This page covers every command
the program accepts, built from `internal/cli` (one file per noun, one registry) and
`internal/daemon` (the serving and on-this-computer verbs).

## Connecting to the server

<!-- source: internal/cli -->

`swbctl` reads one setting, the `SB_ADDR` environment variable. It is the server's base URL, and
the default is `http://127.0.0.1:7777`, which is a server on this computer. Every request goes to
`$SB_ADDR/api/v1/...`.

Provider keys, project secrets and machine tokens travel this way, so `swbctl` sends them only
where they can't be read on the way, as the machines do: `https://…` (for example through
`tailscale serve`), or plain `http://` to this computer (`127.0.0.1`, `::1`, `localhost`, or
an SSH tunnel there) or to the server's mesh address, an IP address in a private, CGNAT or
unique-local range (`http://100.101.102.103:7777`, `http://10.8.0.1:7777`), which it reaches
only out of a mesh interface (WireGuard, `tailscale0`, NetBird, ZeroTier, Nebula) that passes
the same checks as the server's listener, or, for this computer's own address (`swbctl` on the
server), sent from that very address, which never leaves the computer. Plain `http://` to
a name (`http://box:7777`) is refused before anything is sent: use `https://`. It never goes
through a proxy (`HTTP_PROXY`, `HTTPS_PROXY` are ignored), and doesn't follow a redirect to
another address. Every address `swbctl setup server` prints (`export SB_ADDR=…`) is one of
these.

```sh
# a server on this computer (the default)
swbctl project list

# another server, for example one on your tailnet
SB_ADDR=https://box.example.ts.net swbctl project list
```

There is no flag for the address and no config file. The server answers paired devices only:
`swbctl auth claim` or `swbctl auth pair` makes this computer one, and every request then carries
its token.
If the server can't be reached, you get `error: cannot reach the Switchboard server at ...`.

### Versions

<!-- source: internal/cli/client.go; internal/api/compat.go -->

Every request says which client API level this swbctl speaks (`Switchboard-Client-Api`, its
build's `api`). swbctl reads the server's levels from the first answer's `Switchboard-Api`
header (from `/health` for a server older than the header). Before a first request that
changes something, it asks `/health` first, so nothing changes on a server it can't work with.

- **swbctl too old for the server**: the server answers 426. swbctl prints the server's text,
  then `run: swbctl self-update` (see [Releases and updates](#releases-and-updates)), and exits 1.
- **The server too old for swbctl**: `this server (1.0.0, level 2) is older than swbctl needs (3):
  swbctl server update`, exit 1.
- **Both fit, but the levels differ**: nothing is said on success. On a 404 or 400 swbctl adds one
  stderr line, `(the server is newer than this swbctl: it speaks level 3, this swbctl 2; swbctl self-update
  brings them together)` (or older, naming `swbctl server update`), since the command may be one
  the other side doesn't know. If the server couldn't be asked for its levels (it was away),
  the next request asks again.

See [Versions and compatibility](versions.md).

<!-- source: internal/api/api.go:712-726 -->

Each request has a 10-minute timeout. The live views (`watch`, `--wait`, `project build`) stream
from `GET /api/v1/stream` and have no timeout.

## How arguments are parsed

<!-- source: internal/cli (flags.go parse, noFlags; root.go Main); internal/daemon/usage.go parseFlags; internal/cli/helpflags_test.go -->

- **Flags can go anywhere** on commands that take flags. `swbctl send c1 --wait "hi"` and
  `swbctl send c1 "hi" --wait` do the same thing. Go's `flag` package does the parsing, so `-wait`
  and `--wait` both work, and so do `--model ID` and `--model=ID`.
- **Repeatable flags** (`--repo`, `--env`, `--label`, `--machine-label`) can be given more than
  once.
- **Words are joined.** A message, task or name given as several words is joined with single
  spaces. Quote it anyway, so the shell leaves it alone.
- **Text that starts with a dash** reads as a flag. Put `--` in front of it:
  `swbctl send c1 -- "--force is wrong here"`. `--` protects only the one argument that follows it;
  the usage error for text with spaces that starts with a dash says so.
- **A flag a command doesn't take** is a usage error (exit 2), and the command does nothing:
  commands without flags (`chats`, `log`, `rm`, `model`, `inbox`, `provider rm`, …) refuse any
  word that starts with a dash too, so `swbctl rm --tree` never deletes a chat called
  `--tree`. An id or text that starts with a dash goes after `--`.
- **`-h` or `--help`** after a command's words (`swbctl rm -h`, `swbctl project mcp -h`) prints
  that command's lines of the help and exits 0, without doing anything; after an id or other
  words too, unless those words are an unknown subcommand (exit 2). `setup`, `serve`,
  `restore`, `backup-reset`, `network check` and `machine serve|check|uninstall` print their
  own help, with every flag.

## Output

<!-- source: internal/cli -->

- Most commands print plain text: one line per item, columns separated by spaces. Only
  `version` has a `--json` flag.
- `project show` and `models --test` print the server's answer as indented JSON.
- Commands that only change something (`rm`, `stop`, `model`, `project set`... see each command)
  print nothing, or a short confirmation, on success.
- `log`, `watch`, `send --wait`, `chat new --wait` and `project build` color their lines with ANSI
  escape codes. They do this even when the output isn't a terminal. To strip the colors, pipe
  through `sed 's/\x1b\[[0-9;]*m//g'`, as `scripts/smoke.sh` does.

## Exit codes

<!-- source: internal/cli -->

One table for every command:

| Code | When |
| --- | --- |
| `0` | The command succeeded. Also for `swbctl help`, `-h` and `--help` (and `swbctl` alone without a terminal), and for `-h` after a command with flags. That prints Go's flag list, which has no descriptions. |
| `1` | Something failed: an error from the server, the server couldn't be reached, or a server or swbctl too old for the other. The message goes to stderr as `error: ...`. |
| `2` | Usage: an unknown command, a missing or extra argument, or a flag the command doesn't know. The message (usually `usage: swbctl ...`) goes to stderr. Also a missing answer: `swbctl setup` with no terminal to ask on, naming the flag that answers it. |
| `3` | `swbctl machine serve` only: the server removed this machine from its pool. Its service doesn't restart on it. |
| `10` | `swbctl setup` only: the computer being set up needs the sudo password and none was given (pass `--sudo-stdin`). |
| `130` | Interrupted: Ctrl+C or SIGTERM (`swbctl setup` says where it stopped; the same command continues), or nothing chosen on the home menu. |
| `131` | Stopped by SIGQUIT (`swbctl setup` leaves at once, the terminal given back; also while a secret is typed). |

Server errors come through as the server's own `error` text, or as `HTTP <code>: <body>` when the
answer isn't JSON.

:::note
`--wait` exits `0` when it finishes watching, even if the chat ended in an error: check the
printed lines. `project build` exits `0` only when the image is ready.
:::

<!-- source: internal/cli -->

## Built-in help

<!-- source: internal/cli -->

`swbctl help`, `swbctl -h` and `swbctl --help` print this text, exactly, and so does `swbctl`
alone without a terminal (on a terminal it opens [the setup wizard or the home menu](#swbctl-alone)).
It is generated from the registry of commands, so a command can't be missing from it.

```text
swbctl — Switchboard from the terminal: the server, its machines and the client

Chats and agents
  swbctl chat new <project-id> [--coordinator] [--model ID] [--title T] [--wait] [--allow push,pr] [message]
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
  swbctl audit <chat-id> [--network] [--failed] [--find TEXT] [--json]
                                                     the commands its agent ran; --network: the hosts
                                                     it reached; --json: JSON Lines
  swbctl mail <chat-id> [<mail-id>] [--limit N] [--offset N]
                                                     stored messages and reports of a chat (ids, kinds,
                                                     sizes; default 50 newest, at most 200); with
                                                     <mail-id>: print one whole — a long message stays
                                                     stored after its sender ends or is archived
  swbctl watch <project-id>                           live activity of the whole project
  swbctl stop <chat-id> [--tree]
  swbctl end-consult <chat-id>                        end a consult agent: everything of it freed, its
                                                       chat kept read only
  swbctl compact <chat-id>                            summarise the chat's context now (after its turn)
  swbctl clear <chat-id>                              clear the chat's context: its agent's next turn
                                                       starts afresh (the transcript stays)
  swbctl rm <chat-id>                                 delete a chat and its agents, with all they made
  swbctl model <chat-id> <model-id>                   switch a chat to another model
  swbctl effort <chat-id> <level|default>             a chat's reasoning effort (low, medium, high,
                                                       xhigh, max… as its model takes; default: none)
  swbctl inbox                                        what waits for you, across all projects
  swbctl answer <inbox-id> <text>
  swbctl approve <inbox-id> [--always] | deny <inbox-id>
                                                     --always: a connected tool's call, and allow that tool from now on

Projects
  swbctl project create <name> [project flags]
  swbctl project set <id> [project flags]             change only the settings you name
      project flags: [--repo [name=]url[#branch]]... [--model ID] [--bootstrap-file F] [--start-hook-file F]
                     [--env K=V]... [--network open|restricted|none] [--allow host,*.host,@npm]
                     [--machine-label L]... [--fallback-model ID] [--agent-model ID|""] [--agent-effort LEVEL|""]
                     [--stage SLOT=MODEL[:EFFORT]|SLOT=none]... [--advisor ID|off]
                     (--fallback-model: switch to it when the provider keeps rate limiting;
                      --agent-model: the model agents start on unless one is named; "" the
                      model of the chat that starts them; --agent-effort: that model's reasoning effort;
                      --stage: a stage agent, SLOT planner, advisor, tester or reviewer: its model and
                      reasoning effort (none set unless you do); --advisor: the advisor's model alone)
  swbctl project list | show <id>
  swbctl project secret <id> <NAME> [--value-stdin] [--scope chat|start|build]
                                                       the value: asked for without echo on a terminal,
                                                       or all of stdin with --value-stdin
  swbctl project registry-login <id> <host> --username U [--password-stdin]
                                                       the project's login for a registry (gcr.io, ghcr.io,
                                                       docker.io…): the image cache pulls its private images
                                                       with it, for this project's chats. Use a pull-only
                                                       token or account. The password: asked for without echo
                                                       on a terminal, or all of stdin with --password-stdin
                                                       (a key file: --username _json_key)
  swbctl project registry-login <id> [rm <host>]       list the project's registry logins, or remove one
  swbctl project build <id> [--force]
  swbctl project resync <id> [<repository>]           check the server's shared copy of a repository (or of all) thoroughly and repair it
  swbctl project cache-clear <id>                     empty the project's shared package caches on this server (Go, npm, pip…)
  swbctl project rm <id>                              delete a project with everything in it
  swbctl project mcp list|on|off|attach|detach|policy|calls <project> …   a project's connected tools

Models and providers
  swbctl provider add <name> <base-url> [--key-stdin]   add an OpenAI-compatible endpoint
  swbctl provider add <name> --kind anthropic|openai|google|openrouter|claude-subscription [--key-stdin]   add a vendor's API
                                                       the key: asked for without echo on a terminal, or
                                                       one line on stdin with --key-stdin (--key KEY
                                                       still works, but lands in your shell history)
  swbctl provider enable <id> <model>...              the OpenRouter models to offer (others stay in its catalog)
  swbctl provider list | rm <id>
  swbctl models [--test <model-id>] [--resolve NAME]   list models / run the capability test / resolve a name

Memory, skills and artifacts
  swbctl memory <project-id> [path]
  swbctl memory tidy <project-id> [--wait]            tidy memory now: merge duplicates, drop stale facts
  swbctl memory revert <project-id> <commit>...       undo memory commits (newest first) with a new one
  swbctl skills <project-id> [name]                   list a project's skills (as /name), or show one
  swbctl skill save <project-id> <name> <file.md>     add or replace a project skill (frontmatter + text)
  swbctl skill rm <project-id> <name>                 (a skill name may start with / or not)
  swbctl skill import <project-id> <github-url> [--yes]  fetch a skill's folder from GitHub, show it, install it
  swbctl skill file <project-id> <name> <path>        print one of a skill's files
  swbctl artifacts <project-id> [words]               list (or search) a project's artifacts
  swbctl artifact <id> | artifact rm <id>...          show one, or delete some for good

Automations
  swbctl automation add <project> --name N (--cron "0 9 * * 1-5" | --once "2026-12-01 09:00") "instructions"
                     [--tz Z] [--repo R]... [--model ID] [--mode agent|chat] [--notify never|attention|always]
                     [--after archive|keep] [--allow-push] [--allow-pr] [--allow-mcp-ask] [--paused]
                                                     an agent on a timetable
  swbctl automation list [project] | set <id> [--task "instructions"] [flags] | pause|resume|run|rm|runs <id>
  swbctl automation preview (--cron C | --once T) [--tz Z]       next runs of a timetable
  swbctl schedule add|list|run|rm …                   (older form of automation)

Connected tools
  swbctl mcp list | catalog | connect <id> [--port N] | disconnect <id> | rm <id> | tools <id>
                                                     connected tools (remote MCP servers)
  swbctl mcp add <name> <url> [--preset ID] [--scope global|project:<id>] [--on]
               (--oauth [--client-id ID [--client-secret-stdin]] | --key-stdin [--header H]
                [--scheme bearer|basic|raw] | --none)
                                                       (no choice on a terminal: the key is asked for
                                                       without echo; --key KEY still works, but lands
                                                       in your shell history)
  swbctl mcp on <id> | off <id>                       a global server's switch for every project

Setting up
  swbctl setup                                        the wizard (on a terminal): this computer, another
                                                       over SSH, or a machine for your server
  swbctl setup server <ssh-target> [--network tailscale|headscale|mesh|local] [--login-server URL]
                      [--iface IF] [--cidr CIDR] [--binary PATH]   a server on another computer, over SSH
  swbctl setup server --here [--network local|tailscale|headscale|mesh]   a server on this computer
  swbctl setup machine <ssh-target> [--network tailscale|none] [--server URL] [--name N | --token-stdin]
                       [--plain-ok]                    a machine for the server at SB_ADDR (or --server)
  swbctl setup machine --here [--server URL] [--token-stdin] [--plain-ok]   this computer, for that server
      answers: --yes --sudo-stdin --token-stdin --sign-here --no-open   (a missing one: exit 2, naming it)
      output:  --json [--schema 1] | --plain | --no-input | --no-color   (swbctl setup -h)

Machines
  the pool, through the server's API:
  swbctl machine add <name> [--label L]... [--capacity N]   another computer to run chats on
  swbctl machine list | drain <id> | resume <id> | rm <id> [--now]  (drain pauses it; rm drains, then uninstalls it from the machine; --now doesn't wait)
  swbctl machine docker-no-vm <id> on|off            Docker for agents without a VM where it has no KVM
                                                       (weaker isolation; off by default)
  swbctl machine image-cache <id> SIZE|default       how much its image cache keeps (20GB by default)
  this computer, as one of a server's machines:
  swbctl machine serve [-data DIR] [-run DIR]         the machine service (SB_SERVER, SB_TOKEN, SB_PLAIN_OK
                                                       from the environment; exit 3: removed from the pool)
  swbctl machine check                                can this computer reach SB_SERVER as the service would
  swbctl machine uninstall [-data DIR] [-run DIR]     remove what Switchboard put here as a machine
                                                       (for a machine whose server is gone)
sudo swbctl machine setup --kvm [--user U]          what Docker for agents needs here: QEMU, virtiofsd,
                                                       the vsock module, U in the kvm group
sudo swbctl machine setup --limits [--memory SIZE]  the most memory all chats here may use together
                                                       (24G, 75%; left out: what suits this computer)

The server (on its own computer)
  swbctl serve [-addr 127.0.0.1:7777] [-public-url URL]... [-listen-iface IF]... [-allow-cidr CIDR]...
               [-allow-tap] [-network KIND] [-data DIR] [-run DIR] [-repo DIR] [-idle-stop 30m]
                                                     the control plane (swbctl serve -h: every flag)
  swbctl restore [-data DIR] [-force] [-backup NAME|latest | -file F.sbbk] [-config FILE] [-key-file FILE]
  swbctl restore -list [-config FILE]
                                                     bring a server back from a backup (swbctl restore -h)
  swbctl backup-reset [-data DIR]                     turn backups off and forget their key (a lost key)
  swbctl network                                      how the server at SB_ADDR is reached
  swbctl network check [serve's network flags]        whether serve would start with them (url=, sources= lines)
  swbctl uploads [set [--max-file SIZE] [--max-message SIZE]]
                                                     the largest file, and message, the server at SB_ADDR
                                                       takes (default 4GB and 8GB; SIZE: bytes, 500MB, 4GB)
  swbctl docker-config live-restore [<daemon.json>]   Docker's settings (default /etc/docker/daemon.json)
                                                       with live-restore on, on stdout, the rest kept
                                                       (how the setup turns it on)
  swbctl docker-config dns [<daemon.json>]            the same with dns set to 8.8.8.8 and 8.8.4.4
                                                       (where image builds have no DNS server they can reach)
  swbctl docker-config update [--move-docker-anyway]   as root: the setup's Docker step on this computer
                                                       (Docker CE, kept up to date, live-restore on;
                                                       --move-docker-anyway: though containers that
                                                       aren't Switchboard's run: the restart may stop them)

Releases and updates
  swbctl server update [--to VERSION|latest] [--from DIR | --binary FILE] [--json]
                                                     put a signed release on the server at SB_ADDR
                                                       (default: this swbctl's version) and restart it;
                                                       --binary: a build of your own (development
                                                       servers started with -allow-unsigned-updates)
  swbctl self-update [--to VERSION|latest] [--from DIR] [--restart] [--force]
                                                     replace this swbctl with a signed release (default:
                                                       the latest), keeping the old one as <file>.old;
                                                       --restart: also restart the server on this
                                                       computer that runs this file; --force: replace
                                                       it even when it can't tell whether a server or
                                                       machine runs this file
  swbctl install-self <file> [--sig F]               put this swbctl at <file>, the one there kept as
                                                       <file>.old, with its release signature F beside
                                                       it (how the setup installs a server's swbctl)
  swbctl release fetch [--arch A] [--version V|latest] [--from DIR] [--json]
                                                     download a signed release's swbctl into the cache
                                                       (~/.cache/switchboard/releases) and check it
  swbctl release verify <manifest.json | file> [--all] [--manifest PATH]
                                                     check a release's signature and files
  swbctl release verify --update-sig SWBCTL.SIG <swbctl>
                                                     check a swbctl against its swbctl.sig (as a
                                                       server keeps it)
  swbctl release sign <manifest.json>                 the release job's signing step (key in SB_RELEASE_KEY)

swbctl
  swbctl version [--json | --compare A B]             this build; its levels (--json); or how version A
                                                       compares with B: older, same, newer or unknown
  swbctl help                                         this text (SB_ADDR: the server, default http://127.0.0.1:7777)

With no command, on a terminal: the setup wizard, or a menu once a server is known.
Exit codes: 0 done, 1 failed, 2 usage or a missing answer, 3 removed from the pool (machine serve),
10 needs sudo and none was given (setup), 130 interrupted.
```

### What the help text leaves out

- **`--repo` doesn't need `name=`.** Given a bare URL, the name is the URL's last path part
  without `.git` (the help shows it as `[name=]url`).
  <!-- source: internal/cli -->
- **`provider add --kind` also accepts `openai-compatible`** (the default). A vendor kind
  (`anthropic`, `openai` or `google`) can take a base URL too; `openrouter` can't.
  <!-- source: internal/cli, internal/core/kinds.go:103-125 -->
- An unknown command prints `swbctl: unknown command "X" (swbctl help lists them)` and exits 2.
- `swbctl --version` is `swbctl version`.
- `swbctl chat new --orchestrator` is the older name of `--coordinator`, and still works.
- The flags behind `project mcp …` (`attach --off`, `calls --limit N`) are in `swbctl project mcp`'s
  own usage. See [Connected tools](#connected-tools).

## Providers and models

A provider is an LLM endpoint: your own OpenAI-compatible server, or a vendor's API. Its models
become the models your chats can use.

### swbctl provider add

<!-- source: internal/cli, internal/api/api.go:739-766, internal/core/kinds.go:30-60, internal/core/kinds.go:103-125 -->

```text
swbctl provider add <name> [<base-url>] [--kind KIND] [--key-stdin]
```

This adds a provider and lists its models right away. It calls `POST /api/v1/providers` with
`name`, `kind`, `base_url` and `api_key`.

- `--kind` is `openai-compatible` (the default), `anthropic`, `openai`, `google`, `openrouter`
  or `claude-subscription`. OpenRouter's address is fixed, its key is checked first, and it
  starts with no models: choose them with `provider enable` (or in the app). A
  `claude-subscription`'s address is fixed too, and its key is the token `claude setup-token`
  prints. Read [its warning](../how-to/claude-subscription.md) first: Anthropic's terms may
  not allow a plan's token to be stored and used this way.
- An OpenAI-compatible endpoint needs a base URL. A vendor kind fills in the vendor's own URL when
  you leave it out, and needs a key.
- **The key never needs to be on the command line.** On a terminal, swbctl asks for it without
  echo (`API key for NAME (empty: none):`; press Enter for none, as a self-hosted endpoint may
  need). `--key-stdin` reads it as one line from stdin instead (typed without echo when stdin is
  a terminal); an empty line is an error, since a provider without a key needs no flag. `--key
  KEY` still works, for scripts, but prints `warning: --key puts the secret in your shell
  history and the process list; …` to stderr. With stdin not a terminal and no flag, no key is
  sent (as before). swbctl asks only when stdin and stderr are both terminals: with stderr
  redirected or captured (`$(swbctl …)`) the question wouldn't show, so it stops with exit 2
  and names `--key-stdin` (give stdin from `/dev/null` for no key).
- A vendor's base URL must end in `/v1` (`/v1beta` for Google).

It prints `provider ID added`, then one `  model ID` line per model. If the provider was saved
but its models couldn't be listed, it also prints `warning: ...`.

```sh
swbctl provider add rtx5090 http://localhost:8000/v1                 # asks for a key: Enter for none
swbctl provider add claude --kind anthropic                         # asks for the key
printenv ANTHROPIC_API_KEY | swbctl provider add claude --kind anthropic --key-stdin
swbctl provider add "Claude plan" --kind claude-subscription        # asks for the setup-token
```

The key is stored on the server. Chat containers never see it: the server's gateway adds it to
each request.

### swbctl provider enable

<!-- source: internal/cli, internal/core/openrouter.go:277-333 -->

```text
swbctl provider enable <provider id> <model>...
```

For OpenRouter: makes exactly these catalog models the provider's models (`PUT
/api/v1/providers/{id}/models`) and prints them. Models without tool calling, batch-only ones,
and ones still in use (to turn off) are refused.

### swbctl models --resolve

<!-- source: internal/cli, internal/core/modelres.go:128-345 -->

```text
swbctl models --resolve "opus 5.5"
```

Prints the model id a name resolves to, by the rules `spawn_agent` uses, or the error with
the candidates.

<!-- source: internal/core/net.go:21-25 -->

### swbctl provider list

<!-- source: internal/cli -->

```text
swbctl provider list
```

This calls `GET /api/v1/providers`. It prints one line per provider: the id, name, base URL and
`key=true` or `key=false`, which says whether a key is set, and for a key that runs out (a
Claude subscription's token) `expires=YYYY-MM-DD`. The key itself is never shown.

### swbctl provider rm

<!-- source: internal/cli, internal/api/api.go:65-67 -->

```text
swbctl provider rm <id>
```

This deletes a provider with `DELETE /api/v1/providers/{id}`.

```sh
swbctl provider rm "$PROVIDER"
```

### swbctl models

<!-- source: internal/cli, internal/api/api.go:76-83, internal/api/api.go:133-145 -->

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

<!-- source: internal/cli, internal/api/api.go:769-891, internal/core/agentcfg.go:139-143 -->

```text
swbctl project create <name> [--repo name=url[#branch]]... [--model ID] [--bootstrap-file F]
                     [--start-hook-file F] [--env K=V]... [--network open|restricted|none]
                     [--allow LIST] [--machine-label L]... [--fallback-model ID] [--agent-model ID]
                     [--stage SLOT=MODEL[:EFFORT]|SLOT=none]... [--advisor ID|off]
```

This creates a project with `POST /api/v1/projects` and prints its id. If the name is several
words, they're joined.

| Flag | Sends | What it sets |
| --- | --- | --- |
| `--repo name=url[#branch]` | `repos` | A repository to clone. Repeat it for more. A bare URL takes its name from the URL. `#branch` sets the branch the project works on instead of the default branch (`#` alone: the default branch). |
| `--model ID` | `default_model` | The model new chats use. Without it, the server picks the first model that can call tools. |
| `--bootstrap-file F` | `bootstrap` | A script, read from local file `F`, that builds the project's image. |
| `--start-hook-file F` | `start_hook` | A script, read from local file `F`, that a chat's container runs at start. Lean coordinator chats don't get it. |
| `--env K=V` | `env` | A plain environment variable for chats. Repeat it for more. Names are letters, digits and `_`, and don't start with a digit. |
| `--network M` | `network` | `open` (the default), `restricted` or `none`. See [Network policy](#network-policy). |
| `--allow LIST` | `allow` | The comma-separated allowlist for `restricted`. |
| `--machine-label L` | `machine_labels` | Chats run only on machines that have all these labels. Repeat it for more. |
| `--fallback-model ID` | `fallback_model` | A model to switch to when the provider keeps rate limiting. |
| `--agent-model ID` | `default_agent_model` | The model agents start on unless the user names one. `""` (the default): the model of the chat that starts them. |
| `--agent-effort LEVEL` | `default_agent_effort` | The agent model's reasoning effort, a level it takes. `""` (the default): none of its own. Needs a server of API level 4. |
| `--stage SLOT=MODEL[:EFFORT]` | `stages` | A [stage agent](../concepts/stage-agents.md): `SLOT` is `planner`, `advisor`, `tester` or `reviewer`. Repeat it for more; `SLOT=none` clears one, and stages you don't name stay. Without `:EFFORT` the effort is the default. A model whose id itself ends in `:something` is taken whole. |
| `--advisor ID\|off` | `advisor` | The advisor stage's model alone; its effort stays when the model takes it. |

When the project has a default model, the server also creates its main chat (the orchestrator).

```sh
swbctl project create myproj --repo api=https://github.com/me/api.git --bootstrap-file bootstrap.sh
swbctl project create smoke-calc --bootstrap-file bootstrap.sh --env SMOKE_VAR=hello-from-env
```

### swbctl project list

<!-- source: internal/cli -->

```text
swbctl project list
```

This calls `GET /api/v1/projects`. It prints one line per project: the id, name,
`model=`, `network=` and `image=`. `image=` shows the image's build status.

### swbctl project show

<!-- source: internal/cli, internal/api/api.go:894-902 -->

```text
swbctl project show <id>
```

This calls `GET /api/v1/projects/{id}` and prints the answer as JSON. Its parts include
`project` (all its settings), `secrets` (each secret's name and scope, never its value) and
`registry_logins` (each registry login's host and username, never its password).

```sh
swbctl project show "$PROJ" | jq -r .project.image
```

### swbctl project set

<!-- source: internal/cli, internal/api/api.go:784-860, internal/api/api.go:904-937 -->

```text
swbctl project set <id> [--bootstrap-file F] [--start-hook-file F] [--env K=V]... [--model ID]
                       [--network M] [--allow LIST] [--repo name=url[#branch]]... [--machine-label L]...
                       [--fallback-model ID]
```

This changes a project with `PATCH /api/v1/projects/{id}` and prints `updated ID`. The flags are
the same as for `project create`. Only the flags you give are sent.

:::warning
Each list flag replaces the whole list. `--env` replaces all variables, `--repo` all
repositories, `--allow` the whole allowlist and `--machine-label` all labels. To add one
variable, pass all of them again. (`swbctl project show` lists the current ones.)
:::

A repository given again with the same name and URL keeps its GitHub or GitLab connection, and
its branch unless `#branch` gives one (`url#` goes back to the default branch).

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

<!-- source: internal/cli -->

### swbctl project build

<!-- source: internal/cli, internal/api/api.go:180-197 -->

```text
swbctl project build <id> [--force]
```

This builds the project's image with `POST /api/v1/projects/{id}/build` (`?force=1` with
`--force`). If the image already matches the bootstrap script, it prints
`image ready (up to date, nothing to build)` and stops. Otherwise it streams the build log from
`GET /api/v1/stream` until the build is ready or fails. (It first notes the project's latest
event with `GET /api/v1/projects/{id}/last_event`. While the stream is quiet, it checks
`GET /api/v1/projects/{id}` in case the build already finished. When a build fails, it checks there
that it was the saved script's: a replaced script's failure doesn't end it, unless no machine is
online for the next build.) `--force` rebuilds even an
up-to-date image.

It exits `0` once the image is ready, and `1` with the reason on stderr when the build fails, or
when the event stream ends first (the server stopped, say): `project show` then has the
`build_status`.

```sh
swbctl project build "$PROJ"
```

### swbctl project rm

<!-- source: internal/cli, internal/api/api.go:159-168, internal/core/cleanup.go:317-373, internal/store/cleanup.go:89-154 -->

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

<!-- source: internal/cli/project.go, internal/cli/secret.go, internal/api/api.go:939-963, internal/core/runtime.go:365-382 -->

```text
swbctl project secret <id> <NAME> [--value-stdin] [--scope chat|start|build]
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

The value never needs to be on the command line. On a terminal, swbctl asks for it without echo
(`Value of NAME:`). `--value-stdin` reads all of stdin, so a value of several lines (a licence
file, a key) goes through it: `swbctl project secret "$PROJ" UNITY_LICENSE --value-stdin < Unity_lic.ulf`
(up to 1 MB: more is an error, never cut short; on a terminal it reads one line without echo).
One trailing newline is dropped. A value given as a third argument still works, for scripts, with
a warning on stderr (it lands in your shell history and the process list). With no value, no terminal and no `--value-stdin`, it stops with a usage error
(exit 2).

```sh
swbctl project secret "$PROJ" API_KEY --scope chat                        # asks for the value
printenv NPM_TOKEN | swbctl project secret "$PROJ" NPM_TOKEN --value-stdin --scope build
```

swbctl has no command to delete a secret. The API has
`DELETE /api/v1/projects/{id}/secrets/{name}`.

<!-- source: internal/api/api.go:199-202 -->

### swbctl project registry-login

<!-- source: internal/cli/project.go (projectRegistryLogin), internal/core/registrylogins.go -->

```text
swbctl project registry-login <id> <host> --username U [--password-stdin]
swbctl project registry-login <id>
swbctl project registry-login <id> rm <host>
```

Sets, lists or removes the project's logins to container registries. The machines' image cache
pulls the registry's private images with them, once per machine, for the project's chats; agents
never see them ([Docker for agents](../how-to/docker-for-agents.md#registry-logins)). One login
per registry host: setting it again replaces it. The host is kept as the cache names registries:
lower case, without `:443`, Docker Hub as `docker.io`.

The password or token is asked for without echo on a terminal, or read from all of stdin with
`--password-stdin` (a key file's lines are kept; the last newline isn't). It's never shown again:
the list prints each login's host and username. **Use pull-only credentials**: the cache only
pulls.

```sh
swbctl project registry-login "$PROJ" gcr.io --username _json_key --password-stdin < key.json
swbctl project registry-login "$PROJ" ghcr.io --username my-bot --password-stdin < ghcr-token.txt
swbctl project registry-login "$PROJ"                 # gcr.io  _json_key, ghcr.io  my-bot
swbctl project registry-login "$PROJ" rm ghcr.io
```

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

<!-- source: internal/cli, internal/api/api.go:965-1008 -->

```text
swbctl chat new <project-id> [--coordinator] [--model ID] [--title T] [--allow push,pr] [--wait] [message]
```

This creates a chat with `POST /api/v1/projects/{id}/threads` and prints its id. When you give a
message, it becomes the chat's first message and the chat starts working. Before creating it,
swbctl notes the project's latest event (`GET /api/v1/projects/{id}/last_event`), so `--wait`
shows everything from the new chat on.

| Flag | What it does |
| --- | --- |
| `--coordinator` | Creates a coordinator: the chat has kind `orchestrator` instead of `chat`. `--orchestrator`, the older name, still works. |
| `--model ID` | The model to use. Without it, the project's default model. |
| `--title T` | A title. Without it, `Orchestrator` or `New chat`. |
| `--allow push,pr` | The first message grants permission to push and/or open a pull request. See [send](#swbctl-send). |
| `--wait` | After creating it, follows the chat live until it and all its agents finish. Only works with a message. |

```sh
swbctl chat new "$PROJ" --coordinator --wait "Add rate limiting to the API, with tests"
CHAT=$(swbctl chat new "$PROJ" "Write a README for calc")
```

### swbctl send

<!-- source: internal/cli, internal/api/api.go:445-455, internal/core/tools.go:365-375 -->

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
  <!-- source: internal/cli -->
- `--mention <model-id>` (repeatable) @mentions that model, as picking it with `@` in the
  app does. The server writes the token (`@<label>`, plus ` · <account>` when another account
  has a model with that label) and appends it to your message. In the project's main chat it
  names the exact model and account for the work; in any other chat it asks that model as a
  consult agent (see the concepts' "Consult agents"), and two different models are refused. A model id that's gone is refused
  ("no longer available").

**Why grants:** a started agent opens a draft PR of its own branch by itself; any other push or PR
doesn't happen just because an agent decided to. You give that permission with your message, and
it lasts only for the turn that message starts, on the chat's own branch. A coordinator passes it on to the agents
it starts or messages in that turn, and they too may use it only for their own branch. Without a
grant, or for any other branch, such a push waits in your inbox as an approval.

<!-- source: internal/core/ctl.go:163-180, internal/core/base.go:37-46, internal/core/tools.go:142, internal/core/tools.go:371-375, internal/core/tools.go:546-549 -->

```sh
swbctl send "$CHAT" --wait "Run the tests and fix what fails"
swbctl send "$MAIN" --wait --allow push "Push your branch now."
swbctl send "$CHAT" --allow push,pr "Looks good. Push it and open a PR."
swbctl send "$MAIN" "Review the PR with" --mention "$WORK_OPUS"   # "… with @Claude Opus 5.5 · Work"
```

### swbctl chats

<!-- source: internal/cli, internal/api/api.go:203-213 -->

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

<!-- source: internal/cli, internal/api/api.go:436-444 -->

```text
swbctl log <chat-id>
```

This prints a chat's transcript from `GET /api/v1/threads/{id}/events`: your messages, the
agent's replies, tool calls with a one-line output, todos, agent activity and approvals.
It returns up to 5000 events.

```sh
swbctl log "$CHAT" | sed 's/\x1b\[[0-9;]*m//g' | less
```

### swbctl audit

<!-- source: internal/cli/audit.go, internal/api/audit.go -->

```text
swbctl audit <chat-id> [--network] [--failed] [--find TEXT] [--json]
```

This prints a chat's [activity log](rest-api.md#a-chats-activity-log), newest first: the shell
commands its agent ran (when, how long, how each ended) or, with `--network`, the hosts it
reached or was refused (where from, connections, bytes). `--failed` keeps what didn't end well,
`--find` what holds a text, and `--json` prints JSON Lines.

```sh
swbctl audit "$CHAT" --network --failed
```

### swbctl mail

<!-- source: internal/cli/mail.go, internal/api/mail.go -->

```text
swbctl mail <chat-id> [<mail-id>] [--limit N] [--offset N]
```

Without a mail id, lists the chat's stored messages and reports, received and sent, newest
first, from `GET /api/v1/threads/{id}/mail` (`#id`, kind, sender, stored size in bytes, time). `--limit`
(default 50, at most 200) and `--offset` page through older mail; a full page prints the next
`--offset` to use. With a mail id, prints that message whole from
`GET /api/v1/threads/{id}/mail/{mail_id}`, run line included, secret values masked (as in events):
the recovery path for a report too
long for a tool result, or one whose sender has ended and been archived (its disk freed; the
stored mail stays). `--limit`/`--offset` are for listing; the single-message form refuses them.

```sh
swbctl mail "$CHAT"
swbctl mail "$CHAT" --limit 50 --offset 50
swbctl mail "$CHAT" 42
```

### swbctl watch

<!-- source: internal/cli -->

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

<!-- source: internal/cli, internal/api/api.go:477-479, internal/core/runtime.go:1013-1033 -->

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

<!-- source: internal/cli (end-consult), internal/api/api.go (end-consult), internal/core/consult.go (EndConsult) -->

```text
swbctl end-consult <chat-id>
```

This ends a [consult agent](../concepts/consult-agents.md) with `POST /api/v1/threads/{id}/end-consult`, as
End does in the apps: its turn is cancelled, its runner, processes and files in the asking chat's
container are freed, and its chat stays as a read-only record. The chat that asked it is told. A
chat that isn't a consult agent is refused; one that has ended already is left as it is.

### swbctl compact and swbctl clear

<!-- source: internal/cli, internal/api/api.go, internal/core/contextactions.go -->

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

<!-- source: internal/cli, internal/api/api.go:404-435 -->

```text
swbctl model <chat-id> <model-id>
```

This switches a chat to another model with `PATCH /api/v1/threads/{id}` (`model_id`).

```sh
swbctl model "$CHAT" "$OTHER_MODEL"
```

### swbctl effort

<!-- source: internal/cli (case "effort"), internal/api/api.go (PATCH /threads/{id}), internal/core/effort.go -->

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

<!-- source: internal/cli, internal/api/api.go:169-179, internal/core/cleanup.go:196-205, internal/core/cleanup.go:224-298, internal/store/cleanup.go:18-70 -->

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

<!-- source: internal/cli, internal/api/api.go:568-575 -->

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

<!-- source: internal/cli, internal/core/ask.go:96-133 -->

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

<!-- source: internal/cli, internal/core/tools.go:563-610, internal/core/skills.go:658-712 -->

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

<!-- source: internal/cli, internal/api/api.go:215-236 -->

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

<!-- source: internal/cli, internal/api/memtidy.go -->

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

- **System skills** ship with Switchboard and are read-only: `bootstrap`, `code-review`, `html-artifact`, `plan-format`, `design-canvas`, `record-flows`, `motion-video`, `video-edit`, `graphics`, `documents` and `skill-creator`.
- **Project skills** are yours. A project skill replaces the system skill of the same name.
- **How agents use them:** agents see a list of names and descriptions, and load a skill's text
  when a task matches it.
- **How you run one:** start a message with a slash and the skill's name, for example
  `swbctl send "$CHAT" "/bootstrap"`. The server adds the skill's instructions to the message, so
  this works from swbctl as well as from the app.
- **What a skill can't do:** it runs nothing and grants nothing. Push and PR permission still
  come only from your own message.

### swbctl skills

<!-- source: internal/cli, internal/api/skills.go:17-38, internal/core/skills.go:290-354 -->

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
<!-- source: internal/cli -->

```sh
swbctl skills "$PROJ"
swbctl skills "$PROJ" bootstrap
```

### swbctl skill save

<!-- source: internal/cli, internal/api/skills.go:39-71, internal/core/skills.go:38-46, internal/core/skills.go:63-142, internal/core/skills.go:156-203, internal/core/skills.go:454-523 -->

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

<!-- source: internal/cli, internal/api/skills.go:73-78, internal/core/skills.go:525-555 -->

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

<!-- source: internal/cli, internal/api/artifacts.go:18-30, internal/store/artifacts.go:110-142 -->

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

<!-- source: internal/cli, internal/api/api.go:541-549 -->

```text
swbctl artifact <id>
```

This prints one artifact from `GET /api/v1/artifacts/{id}`. First comes a heading line with the
title, version, kind and author, then the content.

### swbctl artifact rm

<!-- source: internal/cli, internal/api/artifacts.go:31-43 -->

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

Options: `--tz Europe/Berlin` (default this computer's zone), `--repo NAME` (repeat; default all), `--model ID`, `--mode agent|chat` (`helper`, the older name, is still accepted), `--notify never|attention|always`, `--after archive|keep`, `--allow-push`, `--allow-pr`, `--allow-mcp-ask` (its runs may use connected tools set to Ask without asking, only while running), `--paused`. `--cron` is read in the time zone; `--once` is a local date and time there. Prints `automation ID added: <timetable in words>`.

### swbctl automation set

```
swbctl automation set <id> [--name N] [--cron C | --once T] [--task "instructions"] [options]
```

Changes only the flags given, and prints the timetable and the new revision. Switch a flag
such as `--allow-mcp-ask` off with `--allow-mcp-ask=false`. `--paused` is refused here: pause
or resume one with `swbctl automation pause|resume <id>`. (`add` refuses `--task` the same
way: its instructions come after the project. And `deny` refuses `--always`, which is
`approve`'s.)

### swbctl automation list, runs, preview

`list [project]` prints one line per automation (id, on or paused, name, timetable, next run) and its last run. `runs <id>` prints its run history. `preview (--cron C | --once T) [--tz Z]` prints a timetable in words and its next three runs, or what's wrong with it.

### swbctl automation pause, resume, run, rm

Switch it off or on, start a run now (prints the run's chat), or delete it with its history.

### swbctl schedule (older form)


A schedule starts an agent under the project's main chat at set times. The agent does the task,
reports back and is archived like any agent.

<!-- source: internal/core/automations.go, internal/core/cron.go -->

### swbctl schedule add

<!-- source: internal/cli, internal/api/api.go:293-304 -->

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

<!-- source: internal/cli, internal/api/api.go:285-292 -->

```text
swbctl schedule list <project>
```

This calls `GET /api/v1/projects/{id}/schedules`. It prints one line per schedule: the id, name,
cron line and the next run (`next YYYY-MM-DD HH:MM`), or `off`. If the last run failed, a second
line gives the reason.

### swbctl schedule run

<!-- source: internal/cli, internal/api/api.go:320-327 -->

```text
swbctl schedule run <id>
```

This runs a schedule now with `POST /api/v1/schedules/{id}/run` and prints
`started agent ID`.

### swbctl schedule rm

<!-- source: internal/cli, internal/api/api.go:317-319 -->

```text
swbctl schedule rm <id>
```

This deletes a schedule with `DELETE /api/v1/schedules/{id}`. swbctl can't turn a schedule off
without deleting it. The API's `PUT /api/v1/schedules/{id}` takes `enabled`.

## Connected tools

<!-- source: internal/cli/mcp.go, internal/cli (approve --always) -->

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
swbctl mcp add <name> <url> [--preset ID] [--scope global|project:<id>] [--on] --oauth [--client-id ID [--client-secret-stdin]]
swbctl mcp add <name> <url> [--preset ID] [--scope …] [--on] [--key-stdin] [--header H] [--scheme bearer|basic|raw]
swbctl mcp add <name> <url> [--preset ID] [--scope …] [--on] --none
```

Adds a server with `POST /api/v1/mcp/servers` and prints its id, slug and status.
`--scope project:<id>` makes it that project's own (only its agents get it; it's deleted with
the project); the default, `global`, is for every project. `--on` switches a global one on for
every project at once; without it, no project gets it until one switches it on
(`swbctl project mcp on`). Choose one way to sign in:

- `--oauth`: in the browser, afterwards with `swbctl mcp connect`. `--client-id` gives a client
  you registered with the service, for one without automatic registration such as GitHub;
  register the callback `http://127.0.0.1:33418/callback` there. Its secret, if it has one, is
  asked for without echo on a terminal (`Client secret for ID (empty: none):`), or read as one
  line from stdin with `--client-secret-stdin` (not with `--key-stdin`).
- A key or token, sent in `--header` (default `Authorization`) as a Bearer token (default),
  `basic` (write the key as `user:token`) or `raw`. It's tested at once: a refused key isn't
  saved. With none of `--oauth`, `--none` or `--client-id` on a terminal, swbctl asks for it
  without echo (empty cancels). `--key-stdin` reads it as one line from stdin. `--key KEY` still
  works, for scripts, with a warning on stderr; so does `--client-secret S`. With no choice and
  no terminal, it stops with `choose --oauth, --key-stdin or --none` (exit 2); with stdin a
  terminal but stderr not, it stops naming `--key-stdin` (exit 2) rather than ask unseen.
- `--none`: the server needs no sign-in.

```sh
printenv LINEAR_API_KEY | swbctl mcp add Linear https://mcp.linear.app/mcp --preset linear --key-stdin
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

## Setting up

<!-- source: internal/cli/setupcmd.go, internal/cli/home.go, internal/setup, internal/ui -->

```text
swbctl setup
swbctl setup server <ssh-target> [--network tailscale|headscale|mesh|local] [--login-server URL]
                    [--iface IF] [--cidr CIDR] [--binary PATH]
swbctl setup server --here [--network local|tailscale|headscale|mesh]
swbctl setup machine <ssh-target> [--network tailscale|none] [--server URL] [--name N | --token-stdin] [--plain-ok]
swbctl setup machine --here [--server URL] [--network tailscale|none] [--token-stdin] [--plain-ok]
answers:  --yes --sudo-stdin --token-stdin --sign-here --no-open
docker:   --move-docker-anyway
output:   --json [--schema 1] | --plain | --no-input | --no-color
```

`--move-docker-anyway`: the move from a distribution's Docker to Docker CE, or a Docker CE
update that restarts Docker without keeping containers, goes ahead though containers that
aren't Switchboard's run on it (the restart may stop them; the step names those it did). Without it, the Docker step waits and
names them. Chats running still make it wait.

Sets Switchboard up: a server on this computer, a server on another computer over SSH, or a
machine for your server. It replaces running `setup-host.sh` by hand (the script is still what
runs on the other computer: swbctl copies it there with itself and shows its progress).

- **`setup server <ssh-target>`** connects with the system `ssh` (your `~/.ssh/config`, keys,
  agent and `known_hosts`), copies the script and swbctl, and runs the script: git, Docker,
  Docker access, the network, staying up after logout, then `switchboard.service`. The
  computer's CPU decides which swbctl goes: this one when it matches; else this very version
  from the release cache (`~/.cache/switchboard/releases`), checked again against its signed
  manifest, or downloaded and checked; a development build has none to download, so pass
  `--binary` with a swbctl built for that CPU. A computer seen for the first time has its host
  key remembered (`StrictHostKeyChecking=accept-new`), and the connect step says so, with
  `ssh-keygen -F <target>` to check it. An older server there (`switchboardd.service`, running
  or only enabled) stops the setup at its first step, before anything is installed.
- **The release's signature goes with it.** A release swbctl installed as the server gets that
  release's `swbctl.sig` (its manifest and signature) beside it, `~/.local/bin/swbctl.sig`: the
  server serves it to its machines, and a machine that isn't a development build follows only a
  signed release. It comes from a `swbctl.sig` already beside this swbctl (or beside
  `~/.local/bin/swbctl` here), the release cache, or a download of the release's manifest,
  and is checked against the binary's SHA-256 before it goes; with `--binary PATH`, only
  `PATH.sig` is taken, checked the same way. When none is found for a build that may be a
  release (say a local build stamped with a release version), the server is installed anyway
  with a warning that its release machines won't follow it, and what to run: `swbctl release
  fetch --version V`, then copy `~/.cache/switchboard/releases/V/swbctl.sig` to
  `~/.local/bin/swbctl.sig` on the server (no restart needed). A development build needs none
  (a stale one beside the binary is removed); a newer install that is kept keeps its own.
- **It is installed as an update is.** Over SSH, the copied swbctl installs itself (`swbctl
  install-self ~/.local/bin/swbctl [--sig F]`), as `setup server --here` does: copied beside the
  installed one while hashed, renamed over it with its signature, the build there before kept as
  `swbctl.old` (with its `swbctl.old.sig`; this very build there already is left alone, its
  signature put beside it), and refused while another update of that file runs
  (its lock, `swbctl.lock`). A swbctl from before `install-self` (an old `--binary`) is refused:
  "too old to install itself".
- **`setup server --here`** (no network, or `--network local`) installs swbctl in
  `~/.local/bin`, writes `~/.config/systemd/user/switchboard.service`, runs `systemctl --user
  enable --now` and waits for `/health` to report the version installed (it restarts the unit
  when another build still runs, or one started before the binary there was put in place:
  development builds all say `dev`), and for the unit to be active; then it warns, with the
  command to run, when Docker or git is missing. No sudo, no installs. With another network it runs the script here instead.
  An older server set up before the single binary (`switchboardd.service`, running or only
  enabled) stops it: "stop it first (`systemctl --user disable --now switchboardd`), then run
  this again. Its data stays."
- **`setup machine <ssh-target>`** prepares the computer the same way and runs the server's
  machine installer on it. The machine token comes from `--name N` (swbctl adds the machine on
  the server at `SB_ADDR` and takes its one-time token), or one line on stdin
  (`--token-stdin`), or a masked question. With `--name`, the summary shows the server's own
  address for its machines, and the machine is added only once the summary is confirmed; if the
  setup then fails or is stopped before the machine joined, it is removed again (or the error
  names the machine left over and the `swbctl machine rm <id> --now` that removes it); one that
  joined stays. Running the same command again adds
  a new one.
- **`setup machine --here`** does the same on this computer, without a summary first: it is what the
  install command in Settings → Machines runs. The network is Tailscale for a `*.ts.net` server,
  else one this computer is on already. The token is kept in
  `~/.config/switchboard-machine/token.setup` until the machine has joined, so a run after one that
  stopped doesn't ask for it; a machine that joined before keeps its own token, and one the server
  refuses is asked for again.
- **Missing answers** are asked for on a terminal (the wizard: what to set up, the computer, the
  network, a summary with the equivalent command line). Without one, a missing answer is exit 2
  naming its flag, never a wait.
- **Secrets** (the sudo password, a machine token) are never flags: a masked question, or one
  line each on stdin with `--sudo-stdin` then `--token-stdin` (read without echo when stdin is
  a terminal). They never reach a command line, the environment, the output or a log. With
  line questions (`--plain`), a secret's question drops what was typed before it was shown
  (a line begun for an earlier question isn't the password; type it after the question).
- **The approval link** (Tailscale or Headscale) is shown with a QR code; `o` opens it, `c` copies
  it (`--no-open`: never opened by itself). **Tailnet Lock**: the sign command, and "sign it from
  this computer" when this computer is a signing device (`--sign-here` answers yes up front).
- **Ctrl+C** stops it and says where: the SSH child is killed, and the script there (its own
  process group, under `setsid -w` where it has `-w`) is sent SIGTERM over a second
  connection, with what it started, so it doesn't run on after the connection is gone (its
  process id is saved before the script's first line runs, so a stop at any point finds it; a
  run whose connection was still on its way when the stop came finds the stop's mark and ends
  before it starts; the script's own trap also passes the signal on to its group, and the pid
  saved is only used when it is a plain number other than 0 or 1). (A
  command it runs as root through sudo, a package install say, may not take a signal from
  your user: it ends on its own.) Running the same command again
  continues, because every step checks before it acts. A second Ctrl+C leaves at once. Exit 130.
- **The view:** `--json` gives the [setup protocol](setup-protocol.md) (what the apps read);
  without a terminal, or with `--no-input`, `--yes`, `CI` or `TERM=dumb`, plain lines; with
  `--plain` or `SWBCTL_ACCESSIBLE=1`, plain lines with line questions (numbered choices); else
  the terminal UI, which falls back to line questions under 40×10. `NO_COLOR` or `--no-color`:
  no colour anywhere.

### swbctl alone

On a terminal, `swbctl` with no command opens:

- **the setup wizard** when no server is known here: `SB_ADDR` isn't set and nothing answers on
  `127.0.0.1:7777`;
- **the home menu** otherwise, under a line about the server (its address, version and machines
  online): *Chats* (your projects, then `swbctl chats <project-id>`), *Set up a server*, *Add a
  machine*, *Update the server* (`swbctl server update`), *Help*. Ctrl+C leaves (exit 130).

Without a terminal (or with `CI` or `TERM=dumb`) it prints the [built-in help](#built-in-help).
swbctl keeps no saved address: the server is `SB_ADDR`, or the one on `127.0.0.1:7777`. There
is no `swbctl doctor`.

## Machines

Machines are the computers that run chats. The server's own computer is one, and you can add
more Linux machines with Docker. The `machine` noun has two sets of verbs that don't overlap:
`add`, `list`, `drain`, `resume` and `rm` manage the pool through the server's API; `serve`,
`check` and `uninstall` run on a machine itself ([below](#this-computer-as-a-machine)).

### swbctl machine add

<!-- source: internal/cli, internal/api/machines.go:29-50 -->

```text
swbctl machine add <name> [--label L]... [--capacity N]
```

This registers a machine with `POST /api/v1/machines`. `--label` gives it labels projects can ask
for (repeatable). `--capacity` is how many chats it runs at once; the default is 4.

It prints an install command to run on the new machine, and a one-time token. **The token is
shown only this once**, and the server keeps only its hash. The server asks for a confirmation
first: approve it on another Owner device, or set `SWB_CONFIRM_SECRET` to the bootstrap secret. If the install command has
`127.0.0.1` or `localhost` in it, swbctl warns you, because another machine can't reach that
address. Put `tailscale serve` in front of the server and restart it with `PUBLIC_URL` set to
your tailnet name.

```sh
swbctl machine add gpu-box --label gpu --capacity 8
```

<!-- source: internal/core/machines.go:380-385 -->

### swbctl machine list

<!-- source: internal/cli, internal/api/machines.go:21-28 -->

```text
swbctl machine list
```

This calls `GET /api/v1/machines`. It prints one line per machine: the id, name, `online`,
`offline` or `outdated`, its state (`active` or `draining`), running chats out of its capacity
(and the orchestrators there, which take none of it), its labels and `build VERSION` (the build it runs).

A machine is `outdated` when it runs another build or runner than the server's and was told to
update itself. Instead of the build, the line then says either `runs VERSION: updating itself to
the server's` (it downloads the swbctl the server serves for its CPU and restarts), followed by the
reason in brackets when its last try, or the server's download for its CPU, failed, or `runs VERSION on ARCH:
update it by hand (REASON)` (another CPU than the server's, and the server runs a development build:
put a swbctl built from its commit in the machine's `~/.local/bin`; or the machine runs a newer
release than the server, and never goes back on its own: update the server).

### swbctl machine drain and swbctl machine resume

<!-- source: internal/cli, internal/api/machines.go:51-85 -->

```text
swbctl machine drain <id>
swbctl machine resume <id>
```

These set a machine's state with `PATCH /api/v1/machines/{id}`. `drain` sets it to `draining`, so
it takes no new chats. `resume` sets it back to `active`, which also cancels a pending removal.

### swbctl machine docker-no-vm

<!-- source: internal/cli/machine.go, internal/api/machines.go, internal/core/machines.go (applyNoVM) -->

```text
swbctl machine docker-no-vm <id> on|off
```

This turns [Docker without a VM](../how-to/docker-for-agents.md#docker-without-a-vm) on or off for a
machine (`local`: the server's own computer) with `PATCH /api/v1/machines/{id}` `{"docker_no_vm"}`.
On a machine without KVM, each chat's Docker then runs as a rootless engine of its own, with weaker
isolation than a VM; it's off by default. Off stops the machine's engines at once.

### swbctl machine image-cache

<!-- source: internal/cli/machine.go, internal/api/machines.go, internal/core/machines.go (applyCacheMax) -->

```text
swbctl machine image-cache <id> SIZE|default
```

This sets how much a machine's [image cache](../how-to/docker-for-agents.md#the-image-cache) keeps
(`local`: the server's own computer), with `PATCH /api/v1/machines/{id}` `{"docker_cache_max"}`:
a size such as `50GB` or `50GiB` (the same: sizes are binary, 1 GB = 1024 MB; 1 GB to 64 TB), or
`default` (20 GB). A smaller size takes effect at once: the least recently used images go, down
to 90% of it.

### swbctl machine rm

<!-- source: internal/cli, internal/api/machines.go:99-108, internal/core/machines.go:418-425 -->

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

### This computer as a machine

<!-- source: internal/daemon/machine.go, internal/machine/agent.go, internal/machine/route.go, internal/machine/uninstall.go, internal/chatvm/setup.go -->

```text
swbctl machine serve [-data DIR] [-run DIR]
swbctl machine check
swbctl machine uninstall [-data DIR] [-run DIR]
sudo swbctl machine setup --kvm [--user U]
swbctl machine setup --kvm --check
sudo swbctl machine setup --limits [--memory SIZE]
```

These run on a pool machine, not through the API. The machine's installer writes a user unit,
`switchboard-machine.service`, that runs `~/.local/bin/swbctl machine serve` with `SB_SERVER`
(the server's address), `SB_TOKEN` (the machine's token) and `SB_PLAIN_OK=1` (plain http over a
mesh is fine) from `~/.config/switchboard-machine/env`.

- `machine serve` is the machine service. `-data` defaults to `~/.local/share/switchboard-machine`
  (`$XDG_DATA_HOME/switchboard-machine`), `-run` to `$XDG_RUNTIME_DIR/sbm` (`/tmp/sbm-<uid>`). When
  the server runs another build it downloads the server's swbctl (`GET /machine/v1/binary`),
  checks it runs, renames it over its own and restarts with the same command line, so the CLI on
  that computer moves with it. It exits 3 when the server removed it from the pool (the unit
  doesn't restart on 3), after uninstalling itself.
- `machine check` says whether this computer can reach `SB_SERVER` the way the service would.
- `machine uninstall` stops the service and removes what Switchboard put here as a machine: its
  containers, images, data, token, unit and binary (the binary stays when this computer's own
  server, `switchboard.service`, runs it too). Docker and the network stay, and so does the
  `sb-chat` user an agent that ran as root made. It's for a machine
  whose server is gone; removing a machine in the app does the same by itself. Run with
  `sudo` for an install that ran as another user (`-data` that user's folder), it acts for that
  user: its service and Android device units through that user's manager, its files in that
  user's home.
- `machine helper` and `machine clear` are the parts of [a Mac's agent](#a-mac-as-a-machine) that run in
  its Docker VM. They aren't for use by hand.
- `machine setup --kvm` (as root) sets this computer up for
  [Docker for agents](../how-to/docker-for-agents.md#machines-that-cant-run-it): it installs
  QEMU, virtiofsd and the subordinate id tools (apt, dnf or pacman), loads `vhost_vsock` now and
  at every boot (`/etc/modules-load.d/switchboard-vm.conf`), adds `--user` to the `kvm`
  group, makes it the owner of `/dev/kvm` and `/dev/vhost-vsock` until the next boot (a udev rule
  in `/run`; the group counts from then on) and turns on
  lingering for it (its own systemd, which runs the VMs, without a login). The apps show it, with this computer's path to swbctl, where a machine can't run
  Docker for agents for a cause it fixes. It changes nothing else, and does nothing on a
  computer without `/dev/kvm`. With `--check` (as the user the machine service runs as) it changes
  nothing and prints one line: `ready`, `fix <why>` (the command above fixes it) or `none <why>`.
- `machine setup --limits` (as root) sets [the memory all chats here share](../how-to/add-machines.md#the-memory-chats-share),
  now and at every boot: limits on `switchboard.slice` (`systemctl set-property`), nothing else.
  `--memory` takes `24G`, `2048M`, `75%` or `auto` (what suits this computer); left out, a ceiling
  set before is kept, else it's `auto`. A size that leaves the computer under
  1 GB is refused. It needs systemd with cgroup v2, and can be given together with `--kvm`.

### A Mac as a machine

<!-- source: internal/daemon/mac.go, internal/daemon/helper.go, internal/machine/macagent -->

```text
swbctl machine install --server URL [--plain-ok] [--token-stdin] [--update-sig FILE] [--accept-isolation]
swbctl machine uninstall
```

`swbctl` runs on macOS (Apple Silicon) only as a machine's agent and as the CLI. `machine install` makes this Mac
[a machine](../how-to/mac-machines.md), or repairs it. The command in Settings → Machines runs it.

- It asks the server whether it takes the token, and waits for Docker Desktop. At the first install it
  shows how chats are isolated and wants a typed `yes`; `--accept-isolation` gives it ahead.
- `--token-stdin` reads the token from stdin. A Mac that is a machine of that server already keeps
  its own.
- `--update-sig` is the file with this program's release signature, kept beside the program.
- It puts itself in `~/.local/bin/swbctl`, writes the LaunchAgent `dev.switchboard.machine`, which runs
  `swbctl machine serve`, and waits until the server has taken the machine.

`machine uninstall` removes all of it, with the chats' containers, images and volumes in Docker
Desktop. It needs Docker Desktop to answer, and changes nothing otherwise. `machine setup` (KVM and limits) is for Linux.

## Usage

swbctl has no usage command. Token usage and cost are in the desktop app and at
`GET /api/v1/usage?days=N` (30 days by default, up to 366); over time, at
[`GET /api/v1/usage/report`](rest-api.md#usage).

<!-- source: internal/api/api.go:345-356 -->

## Server

The server is swbctl too. These run on the server's own computer.

### swbctl serve

<!-- source: internal/daemon/serve.go, internal/daemon/network.go -->

```text
swbctl serve [-addr 127.0.0.1:7777] [-public-url URL]... [-listen-iface IF]... [-allow-cidr CIDR]...
             [-allow-tap] [-network KIND] [-data DIR] [-run DIR] [-repo DIR] [-idle-stop 30m]
```

The control plane, which also runs chats on this computer. A server set up over SSH runs it from
the user unit `switchboard.service` (`ExecStart=%h/.local/bin/swbctl serve -addr 127.0.0.1:7777
…`); `make start` runs `bin/swbctl serve -allow-unsigned-updates` in the background (so builds of
your own can be installed with `swbctl server update --binary`). Every flag is in
[Environment and flags](environment.md#swbctl-serve). It takes flags only: anything else is a
usage error (exit 2). An update restarts it with the same command line.

### swbctl restore and swbctl backup-reset

<!-- source: internal/daemon/restore.go -->

```text
swbctl restore [-data DIR] [-backup NAME|latest] [-force] | -list | -file F.sbbk
swbctl backup-reset [-data DIR]
```

`restore` brings a server back from a backup, into an empty data directory (`-force` moves what's
there aside). Stop the server first (`systemctl --user stop switchboard`). `backup-reset` turns
backups off and forgets their settings and key, for a lost key. See
[Back up and restore](../how-to/backup-restore.md).

### swbctl network

<!-- source: internal/cli/server.go, internal/daemon/network.go -->

```text
swbctl network
swbctl network check [serve's network flags]
```

`network` asks the server at `SB_ADDR` (`GET /api/v1/whoami`) how it's reached and prints its
address and version, the kind of network, each public address and each listener (up or down,
with the reason), and whether machines can join on that address.

`network check` runs on the server's computer and reaches no server: it says whether `swbctl
serve` would start with these network flags, and, for each mesh listener, prints `url=…` and
`sources=…` lines (the setup script reads them). Anything wrong exits 1 with the reason.

### swbctl uploads

<!-- source: internal/cli/provider.go (uploadsCmd), internal/core/chunkupload.go -->

```text
swbctl uploads
swbctl uploads set [--max-file SIZE] [--max-message SIZE]
```

The largest file the server at `SB_ADDR` takes from the apps (and from an agent's container),
and the most one message's files may weigh together: 4 GB and 8 GB by default. `SIZE` is bytes,
or a number with `MB` or `GB` (`500MB`, `4GB`; 1 GB is 1024 MB). Each is at least 20 MB, and a
message takes at least one file of the largest size. Both print the limits as they are now:

```text
a file: at most 4 GB
a message: at most 10 files, 8 GB together
```

See [Edit videos with an agent](../how-to/edit-videos.md#send-your-footage).

### swbctl version

<!-- source: internal/cli/version.go, internal/release/semver.go -->

```text
swbctl version
swbctl version --json
swbctl version --compare A B
```

- `version` prints this build's version alone on one line, and asks no server. The server's
  updater, a machine's self-update and the setup script compare that line.
- `--json` prints the build, the levels it speaks and the release keys it trusts:
  `{"version":"1.0.0","api":2,"api_min":1,"protocol":3,"setup_schema":1,"go":"…","os":"linux","arch":"amd64","keys":[{"id":"1a2b3c4d5e6f7a8b","status":"current"},…]}`.
  A key's `id` is the first 16 hex characters of the SHA-256 of its raw public key; its
  `status` is `current`, `next`, `retired`, or `test` (a dry-run build). `keys` is `[]` in a
  build that holds only the placeholder, which verifies nothing.
- `--compare A B` prints `older`, `same` or `newer` (A against B), or `unknown` when either can't
  be ordered (`dev`, `none`, anything else), and exits 0. Anything but two versions exits 2.

See [Versions and compatibility](versions.md).

### Releases and updates

<!-- source: internal/cli/release.go, internal/cli/update.go, internal/cli/events.go, internal/ui/jsonui, internal/release -->

```text
swbctl release fetch [--arch amd64|arm64] [--version V|latest] [--from DIR] [--json [--schema 1]]
swbctl release verify <manifest.json | file> [--all] [--manifest PATH]
swbctl release verify --update-sig SWBCTL.SIG <swbctl>
swbctl release sign <manifest.json>
swbctl self-update [--to V|latest] [--from DIR] [--restart] [--force]
swbctl install-self <file> [--sig SWBCTL.SIG]
swbctl server update [--to V|latest] [--from DIR] [--binary FILE] [--json [--schema 1]]
```

A release is `swbctl-linux-amd64`, `swbctl-linux-arm64`, `contract-fixtures.tar.gz`, and
`manifest.json` (the version, the commit, the levels, every file's SHA-256 and size) signed by
`manifest.json.sig` (Ed25519). swbctl trusts the release keys built into it (`version --json`
lists them) and checks every download against the signed manifest; nothing it downloads is
used otherwise.

- **`release fetch`** puts release `V` (default: this swbctl's own version; `latest`: the
  newest) for `--arch` (default: this computer's) into the cache,
  `~/.cache/switchboard/releases/<V>/linux-<arch>/swbctl`, with `manifest.json`,
  `manifest.json.sig` and `swbctl.sig` (the two in one file, what a server update uploads) in
  `<V>/`. It prints those paths. A file already in the cache is checked again, not trusted; this
  very build is copied rather than downloaded when it is the release asked for. `--from DIR`
  reads the release's files from a folder (a download you made yourself).
- **`install-self <file>`** puts this swbctl at `<file>` the way an update does (what `swbctl
  setup server` runs on the server): copied beside it while hashed, renamed over it, the build
  there kept as `<file>.old` with its `swbctl.sig` as `<file>.old.sig`, one update of the file at
  a time (refused while another runs). When `<file>` is this very build already, only the
  signature is put beside it (`<file>.old` stays the build before). `--sig F` puts the release's
  `swbctl.sig` beside it, only when it vouches for this very binary; without it a stale one is
  removed.
- **`release verify`** checks `manifest.json`'s signature (`manifest.json.sig` beside it) and
  every file it lists that lies beside it (`--all`: each must be there). Given any other file,
  it says which file of which release it is, by its hash (the manifest beside it, or one folder
  up, or `--manifest`). With `--update-sig`, it checks a swbctl against a `swbctl.sig` (the
  release's manifest and signature in one file, as a server keeps and serves it): the signature
  must verify and the file must be that release's binary for this computer's CPU. The machine
  installer runs it on its first download.
- **`release sign`** is the release workflow's step: it reads the private key from
  `SB_RELEASE_KEY` only (PEM, or the base64 of the raw seed), refuses a key this build doesn't
  trust, and prints one line, the signature in base64. It never prints the key.
- **`self-update`** and **`server update`**: see [Update the server and app](../how-to/update.md).

**Downloads** come from GitHub's releases of `Sh1d0w/switchboard-core`, which is public: each
file from its public address (`https://github.com/Sh1d0w/switchboard-core/releases/download/v<V>/<file>`,
or `…/releases/latest/download/<file>`), with no token, sign-in or other credential; swbctl
reads no GitHub token and runs no `gh`. Redirects must stay on https, and a download that sends nothing for 60
seconds is given up. A download is kept private (`0600`) until it matches the signed manifest;
what an interrupted one leaves in the cache is removed after an hour.

**`--json`** prints NDJSON on stdout, one event a line, in the shapes of the setup protocol
(schema 1): `{"type":"hello","schema":1,"swbctl":"1.0.0","command":"release fetch"}`, then
`{"type":"progress","id":"download"|"upload","done":…,"total":…}`, one `result`
(`release fetch`: `version`, `arch`, `binary`, `manifest`, `signature`, `update_sig`, `sha256`,
`size`, `key`, `from`, `levels`; `server update`: `version`, `previous`, `server`, `changed`),
then `{"type":"done"}`, or `{"type":"error","message":…,"code":1}`. Messages for people go to
stderr. `--schema N` other than 1 exits 2.

| Error | Meaning |
|---|---|
| `this swbctl has no release key built in …` | a build from before the release keys exist (the placeholder): it can't verify anything, so it refuses |
| `release 9.9.9 of Sh1d0w/switchboard-core has no manifest.json (HTTP 404: no such release, or no such file in it; the releases are at https://github.com/Sh1d0w/switchboard-core/releases): name another version, or download the release's files yourself and pass --from DIR` | there is no such release (or no such file in it, such as a binary for another CPU): pick a version from the releases page, or use `--from DIR`. For `latest` it reads `the latest release of … has no manifest.json (…): name a version ("latest" skips pre-releases), or …`: while there are only release candidates, name one (`--version 1.0.0-rc.2`, `--to 1.0.0-rc.2`) |
| `the release's signature doesn't verify …` | changed files, or another key |
| `… doesn't match the signed manifest …` | a download that isn't the release's file: not kept |
| `this swbctl is a development build (…), which has no release` | pass `--version`/`--to` |

### The server's health and updates

Updates and restarts are in the desktop app and at these endpoints:

- `GET /api/v1/health`
- `GET /api/v1/whoami`
- `PUT /api/v1/server/update/swbctl` (and `/swbctl.sig`), then `POST /api/v1/server/update`
- `POST /api/v1/server/restart`

```sh
curl -s "${SB_ADDR:-http://127.0.0.1:7777}/api/v1/health"
```

<!-- source: internal/api/api.go:51-61, internal/api/update.go -->

## What the live views show

<!-- source: internal/cli -->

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
| `approval_resolved` | `✓ approved` or `✗ declined`; a connected tool's call shows it again as it ends, with how (`· done`, `· failed`), or once with `· stale` |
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

<!-- source: internal/cli -->

Every command the program dispatches, with the REST call it makes:

| Command | REST call |
| --- | --- |
| `help`, `-h`, `--help` | none |
| `swbctl` alone, on a terminal | `GET /api/v1/health` (and `GET /api/v1/machines` for the menu's status line), then what the chosen entry runs |
| `setup server`, `setup server --here` | none (SSH to the target; `--here`: this computer's `/api/v1/health` until it answers) |
| `setup machine` | none; with `--name N`, on `SB_ADDR`: `GET /api/v1/whoami` (the address for the review), `POST /api/v1/machines` once confirmed, `DELETE /api/v1/machines/{id}?force=1` if the setup then fails |
| `version` | none |
| `serve` | none (it is the server) |
| `machine serve` | the machine protocol under `/machine/v1/` |
| `machine check` | `GET /api/v1/health` on `SB_SERVER`, the way the machine service connects |
| `machine uninstall` | none |
| `machine setup` | none |
| `restore` | none (the backup storage) |
| `backup-reset` | none |
| `network` | `GET /api/v1/whoami` |
| `network check` | none |
| `uploads` | `GET /api/v1/settings/uploads` |
| `uploads set` | `PUT /api/v1/settings/uploads` |
| `provider add` | `POST /api/v1/providers` |
| `provider list` | `GET /api/v1/providers` |
| `provider rm` | `DELETE /api/v1/providers/{id}` |
| `models` | `GET /api/v1/models`, or `POST /api/v1/models/test` with `--test` |
| `project create` | `POST /api/v1/projects` |
| `project list` | `GET /api/v1/projects` |
| `project show` | `GET /api/v1/projects/{id}` |
| `project set` | `PATCH /api/v1/projects/{id}` |
| `project secret` | `PUT /api/v1/projects/{id}/secrets/{name}` |
| `project registry-login` | `GET /api/v1/projects/{id}/registry-logins`, `PUT`/`DELETE /api/v1/projects/{id}/registry-logins/{host}` |
| `project build` | `GET /api/v1/projects/{id}/last_event`, `POST /api/v1/projects/{id}/build`, then `GET /api/v1/stream` (and `GET /api/v1/projects/{id}` while it's quiet or when a build failed) |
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
| `machine drain`, `machine resume`, `machine docker-no-vm`, `machine image-cache` | `PATCH /api/v1/machines/{id}` |
| `machine rm` | `DELETE /api/v1/machines/{id}` |
