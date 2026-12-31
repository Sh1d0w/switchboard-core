---
title: Setup Protocol
description: The machine-readable output of `swbctl setup --json` (schema 1), the answers it reads on stdin, its exit codes, `swbctl version --compare`, and what it does with secrets.
sidebar_position: 12
tags: [reference, swbctl, setup, clients]
---

`swbctl setup` sets up Switchboard on this computer (`setup server --here`), on another computer over SSH (`setup server <ssh-target>`), or adds a machine to a server (`setup machine <ssh-target>`, or `--here` for this computer). People see a terminal UI or plain lines; the apps run it with `--json` and read this protocol. This page is the protocol's contract: every event, every field, the answers on stdin and the exit codes.

<!-- source: internal/ui/jsonui/jsonui.go (write, take, answer); internal/setup/engine.go; internal/setup/prompts.go; internal/core/version.go (SetupSchema) -->

## Running it

```sh
swbctl setup server me@box --network tailscale --yes --json --schema 1
swbctl setup machine pool-1 --network tailscale --yes --json --schema 1 < secrets.ndjson
```

- Pass `--schema 1`. A swbctl that speaks another schema refuses with exit 2: it writes the hello, then one `error` line, and prints the usage on stderr.
- With `--json` nothing is asked on the terminal. A question the stream can't answer is answered "none" at once, and the setup fails with exit 2, naming the flag, or for a secret the stdin line, that answers it (see [Needs](#needs)). So pass everything you know as flags (`--network`, `--login-server`, `--iface`, `--cidr`, `--server`, `--yes`, and for Tailnet Lock `--sign-here`). Only the sudo password, a machine's token and server address, and the "sign it from here" answer come on stdin.
- `--sudo-stdin` and `--token-stdin` don't go with `--json` (exit 2): with `--json`, secrets come as NDJSON lines on stdin.
- SIGTERM stops the setup like Ctrl+C: the SSH child is killed (and the script's process group there is sent SIGTERM over a second connection; a command it runs as root through sudo may not take it), an `error` with `code` 130 says where it stopped, and the exit code is 130. A second SIGTERM exits at once with 130. SIGQUIT stops it the same way but at once, with exit code 131.

## Output: stdout

stdout is NDJSON: one JSON object per line, each with a `type`. stderr is free text for logs and is never parsed.

**Rules for readers.** Ignore unknown types and unknown fields: new events and fields are additive and don't raise the schema. `schema` goes up only when an existing event changes meaning. Key order is stable (the goldens rely on it) but readers shouldn't depend on it.

### hello

Always the first line.

| Field | Type | Meaning |
|---|---|---|
| `schema` | number | The protocol's schema, `1` (`core.SetupSchema`). |
| `swbctl` | string | This swbctl's version. |
| `command` | string | `setup`, `setup server` or `setup machine`. |

### plan

The steps the setup will go through, in order, sent once before any step starts.

| Field | Type | Meaning |
|---|---|---|
| `steps[].id` | string | The step's id: the same ids as `setup-host.sh`, so an app keeps its own translated titles by id. |
| `steps[].title` | string | The title swbctl shows (English): the fallback for an id an app doesn't know. |
| `steps[].network` | string | Only on the `tailscale` step: the chosen network (`tailscale`, `headscale`, `local`, `none` or `mesh`). |

Step ids, over SSH: `connect`, `copy`, `os`, `git`, `docker`, `docker-access`, `tailscale` (the network, whichever it is), `linger`, `install` (server), `publish` (server), `agent` (machine: joining the server, its id kept from before), `kvm` (machine: Docker for agents; it never fails the setup, and is `skip` with the reason where it isn't ready), `tailscale-autoupdate`. On this computer (`setup server --here` with no network, or `--network local`): `install`, `start`, `check`.

### step

| Field | Type | Meaning |
|---|---|---|
| `id` | string | A step from the plan. |
| `state` | string | `run`, `ok`, `skip` or `fail`. A step may send `run` more than once with a new `text`. |
| `text` | string | What it is doing or what came of it, in English (may be empty). |
| `warnings` | string[] | Only when there are some: things to add later that don't stop the setup ("Docker isn't installed: agents' chats need it. Install it: sudo pacman -S docker"). On `install` (over SSH, unless a newer install was kept; on `check` here): no release signature could be found for the server's swbctl, so its release machines won't follow it until its `swbctl.sig` is put beside it (the warning says how). |

### need

The setup needs an answer. Each need has a flag that answers it in advance.

| Field | Type | Meaning |
|---|---|---|
| `what` | string | The need's id (table below). |
| `flag` | string | The flag (or stdin line) that answers it. |
| `kind` | string | `select`, `text`, `secret` or `confirm`. |
| `title` | string | The question, as swbctl asks it. |
| `help` | string | One or two lines under it (may be missing). |
| `options` | object[] | For `select`: `value`, `label`, `help` (help may be missing). |
| `default` | string | The default answer (may be missing). |
| `optional` | bool | `true` when the setup goes on without an answer (only `sign`). |

<a id="needs"></a>

| `what` | `flag` | Kind | Answered with `--json` by |
|---|---|---|---|
| `where` | `server --here, server <ssh-target> or machine <ssh-target>` | select | the command line |
| `target` | `<ssh-target>` | text | the command line |
| `network` | `--network` | select | the command line |
| `login-server` | `--login-server` | text | the command line |
| `iface` | `--iface` | text | the command line |
| `cidr` | `--cidr` | text (optional, asked only in the wizard) | the command line |
| `server` | `--server` | text | `--server`, or `server_url` in the secrets line |
| `token` | `--token-stdin` | secret | `machine_token` in the secrets line |
| `confirm` | `--yes` | confirm | `--yes` |
| `sudo` | `--sudo-stdin` | secret | a `sudo` line on stdin |
| `sign` | `--sign-here` | confirm, optional | `--sign-here`, or a `sign` line on stdin |

`sudo` is asked when the computer's sudo needs a password: the setup script stopped with exit 10, and it runs again with the password as soon as the answer comes.

### auth

| Field | Type | Meaning |
|---|---|---|
| `url` | string | A sign-in link to open: only `https://login.tailscale.com/…`, or the `--login-server` given. Any other link the script prints is dropped. An **empty** `url` means the link is no longer needed (the computer signed in): hide it. |

### sign

Tailnet Lock is on and the new computer waits for a signing device.

| Field | Type | Meaning |
|---|---|---|
| `nodekey` | string | `nodekey:…` (64 hex digits). An **empty** `nodekey` means it's no longer needed (signed): hide it. |
| `tlpub` | string | `tlpub:…`, or empty. |
| `peer` | string | How this computer sees the waiting device ("box-3 (100.64.0.7)"); empty until it sees it. |
| `can_sign_here` | bool | This computer is one of the tailnet's signing devices. |
| `signing` | bool | It is signing now. |
| `error` | string | Why signing from here didn't happen (it checks again just before signing, and refuses if the device behind the key changed). |

The command a signing device runs is `tailscale lock sign <nodekey> [<tlpub>]`.

### notice

What the setup waits for outside it, before its first step. Today: another Owner device approving the machine `--name` adds (up to 10 minutes; `SWB_CONFIRM_SECRET` with the bootstrap secret approves it at once).

| Field | Type | Meaning |
|---|---|---|
| `text` | string | What to do, in English. |

### progress

| Field | Type | Meaning |
|---|---|---|
| `id` | string | `download`: swbctl for the other computer's CPU, during the `copy` step. |
| `done`, `total` | number | Bytes. |

### result

Sent once, before `done`.

| Field | Type | Meaning |
|---|---|---|
| `url` | string | The server's address, as the apps use it (server setups). |
| `network` | string | How it is reached (`tailscale`, `headscale`, `local` or `mesh`). |
| `next` | object[] | What to do next: `title`, and `command` when there is one to run. For example `swbctl provider add <name> --kind anthropic\|openai\|google\|openrouter\|claude-subscription` ("it asks for the key": an API key never goes on a command line). |

### done

The setup finished. It is the last line, and the exit code is 0.

### error

The setup stopped. It is the last line.

| Field | Type | Meaning |
|---|---|---|
| `message` | string | What happened, for people. |
| `step` | string | The step it stopped at (may be missing). |
| `resumable` | bool | Present (`true`) when running the same command again continues: nothing was removed. |
| `command` | string | That command, when `resumable`. |
| `code` | number | The exit code that follows (table below). |

## Input: stdin

stdin is NDJSON too. Unknown types are ignored, and so is a line longer than 64 KiB. The end of stdin answers any waiting need "none". If stdout can't be written to any more (whoever reads it is gone), the setup stops as on SIGTERM: a machine `--name` made is removed again.

| Line | When | Fields |
|---|---|---|
| `{"type":"secrets","machine_token":"sbm_…","server_url":"https://…","plain_ok":false}` | First, for `setup machine` | `machine_token`: the machine token. `server_url`: the server's address, used when `--server` isn't given. `plain_ok`: the server allows plain `http://` to its mesh address (the same as `--plain-ok`; with `--server` on the command line, pass `--plain-ok` instead). |
| `{"type":"sudo","password":"…"}` | After a `need` for `sudo` (or before it: it is kept until asked) | `password`. |
| `{"type":"sign"}` | While a `sign` event shows a `peer` and `can_sign_here` | Sign the waiting device from this computer. |

## Exit codes

The same table for every swbctl command.

| Code | Meaning |
|---|---|
| 0 | Done. |
| 1 | Failed (the `error` line says where; `resumable` says whether running it again continues). |
| 2 | Usage, or a needed answer missing (the message names its flag). |
| 3 | Removed from the pool (`swbctl machine serve`; not used by setup). |
| 10 | The computer needs the sudo password and none was given (`--sudo-stdin`, or a `sudo` line). |
| 130 | Interrupted (Ctrl+C or SIGTERM). |
| 131 | `swbctl setup` stopped by SIGQUIT (at once; the terminal given back). |

## `swbctl version --compare A B`

The setup script uses it to decide whether to keep a swbctl already installed on the other computer.

- It prints one word, comparing version A with version B: `older`, `same` or `newer`. When the two can't be ordered (a `dev` build, `none`, anything that isn't a version), it prints `unknown`. Exit code 0.
- Without exactly two versions it prints its usage on stderr and exits 2.
- Versions are semver (`1.0.0`, `1.0.0-rc.1`, `1.0.1-dev.5+g1a2b3c4`; a leading `v` is allowed; build metadata is ignored). It also understands the builds from before the split (`0.1.0.r142.g1e276b0[.dirty]`): among themselves they are ordered by their commit count, and against semver each counts as `0.1.0`.
- The setup keeps an installed swbctl only when it is `newer` than the one it brings. Otherwise (older, the same, or unknown) it replaces it.

## Security

- On this computer, secrets (the sudo password, a machine token) never go on a command line, in the environment, in a file, or into logs. They reach the other computer only on the SSH session's stdin. There, the setup script hands the machine token to the machine installer your server serves in that command's environment (`SB_TOKEN`, how every version of the installer reads it; never a command line), and unsets it after; an environment is readable only by its user and root. On stdin to swbctl they come as NDJSON lines, which are decoded straight into bytes. Those bytes and the line they came in are overwritten after use, and every secret is zeroed when the setup ends, whether it is done, failed or cancelled. (A machine keeps its own token in `~/.config/switchboard-machine/env`, readable only by its user, as it always has.)
- One exception: a password or token **typed into the terminal UI** passes through its text field as a Go string, which can't be overwritten. Only the bytes handed on to the setup are zeroed.
- Only Tailscale's sign-in links, or the given Headscale server's, are passed on in `auth`. A signature from this computer (`sign`) is made only after checking again that the waiting device is the one shown.
- The SSH target and the network's details are checked before anything runs: a target can't start with `-`, and only the expected characters reach the remote command line.
