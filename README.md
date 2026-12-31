<div align="center">

<img src="docs/images/logo.svg" width="72" alt="Switchboard">

# Switchboard: the server and `swbctl`

**Frontier work, at a local price.**

A team of coding agents that runs on hardware you own and models you chose — the local ones you
run yourself, or the hosted ones you already pay for. You approve what merges. Nothing leaves
your mesh.

[![Self-hosted](https://img.shields.io/badge/self--hosted-your_machines-7aa2f7?style=flat-square)](docs/site/getting-started/what-is-switchboard.md)
[![Models](https://img.shields.io/badge/models-local_+_cloud-bb9af7?style=flat-square)](docs/site/how-to/providers-and-models.md)
[![Go](https://img.shields.io/badge/Go-1.26+-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Signed releases](https://img.shields.io/badge/releases-signed_Ed25519-9ece6a?style=flat-square)](docs/RELEASING.md)
[![License: MIT](https://img.shields.io/badge/license-MIT-9a9aa6?style=flat-square)](LICENSE)
[![Sponsor](https://img.shields.io/github/sponsors/Sh1d0w?style=flat-square&logo=githubsponsors&logoColor=white&label=sponsor&color=ea4aaa)](https://github.com/sponsors/Sh1d0w)

[How it fits together](#how-it-fits-together) · [Install](#install) · [Quick start](#quick-start) · [Networks](#networks) · [Machines](#machines) · [Updates](#updates-and-signing) · [API](#the-api-and-the-client-contract) · [Build](#build-and-test) · [Docs](docs/site/index.md)

**If Switchboard saves you a few hours, a star helps others find it, and [sponsoring](https://github.com/sponsors/Sh1d0w) keeps it going. 🫶**

</div>

<br>

You tell a project's **coordinator** what you want; it plans the work and starts **agents**, each
in its own container, on its own git branch and on the model you picked, from Claude, GPT and
Gemini to an open model on your own GPU. They report back, ask you when a decision is yours, and
open draft pull requests for you to review.

**This repository is switchboard-core**, and all of it is one Go binary, `swbctl`:

- `swbctl serve` is the server (the control plane);
- `swbctl machine serve` makes another computer one of its machines;
- `swbctl setup` sets both up, on this computer or on another one over SSH;
- every other command is a client of the server's API.

The documentation for every part of Switchboard lives here too, in [docs/site](docs/site/index.md).
The desktop app has [its own repository](#clients).

<img src="docs/images/chat.webp" width="100%" alt="A Storefront project's chat: the coordinator started three agents in parallel, one reported and opened a pull request, one needs a decision and one is working; beside it the project's work, with an approval and a question to answer, a pull request ready to merge and what is being worked on.">

## How it fits together

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/readme/architecture-dark.svg">
  <img src="docs/images/readme/architecture-light.svg" width="100%" alt="Switchboard's architecture. Inside your private mesh (Tailscale, Headscale, WireGuard, NetBird, ZeroTier or Nebula, or this computer only through an SSH tunnel), the desktop app, the Android app and swbctl talk REST and live events to swbctl serve, the control plane. Its parts are the API, the engine, the SQLite store with the secrets vault, the model gateway, the image registry, signed updates, web search and connected tools, and backups. Below it, this machine runs chats in the same process and more machines dial in with swbctl machine serve; each chat, the coordinator or an agent, runs in its own container with no network, with OpenCode and the runner. The server reaches GitHub and GitLab, the model providers (Anthropic, OpenAI, Google, OpenRouter and self-hosted OpenAI-compatible servers, wherever your GPUs are) and S3-compatible storage for backups, and the egress proxy the public internet; containers reach them only through the server and the proxy.">
</picture>

- **The control plane, `swbctl serve`**, holds your projects, chats, memory, skills, artifacts and API keys, in SQLite with an encrypted vault. It decides where each chat runs, builds the images and serves them from its own registry, and it's the only thing your devices talk to. It listens on `127.0.0.1`, and on a mesh interface if you choose one.
- **Your private mesh, and only your devices.** Only your tailnet or mesh can reach the server, or this computer alone over an SSH tunnel, never the LAN or the internet; and it serves only the devices you paired with it. There are no accounts or passwords.
- **Machines** are Linux computers with Docker: the server's own (*This machine*), and any others you add with `swbctl machine serve`. They dial the server; nothing dials them. They pull images from its registry and follow its build.
- **Every chat is a container** started with `--network none`, on its own branch `sb/<agent id>`, running [OpenCode](https://opencode.ai) under Switchboard's runner ([`runner/`](runner)). Its only ways out are three sockets: the model gateway, which adds the API key on the server so no key ever enters a container; the control channel; and an egress proxy that applies the project's network policy. A project's policy is **Full internet**, an **allowlist** of the hosts its chats may reach (presets like `@npm`, `@github`, `@go` included), or **no network**; in every mode the proxy refuses loopback, private, LAN, tailnet and reserved addresses, and an agent that needs a host the allowlist refused asks you with a card naming the host.
- **Models** come from Anthropic, OpenAI, Google, OpenRouter, or your own OpenAI-compatible server (vLLM, llama.cpp, Ollama, LM Studio), each chat on the model you picked.

The [security model](docs/site/concepts/security-model.md) has the details: who can reach what, how an agent is contained, and where keys and secrets go.

### The coordinator and its agents

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/images/readme/coordinator-dark.svg">
  <img src="docs/images/readme/coordinator-light.svg" width="100%" alt="You ask the coordinator, the project's lean main chat with no checkout. It plans with a todo list (a planner agent writes the plan for bigger work), starts agents, each with its own model, container and branch, up to 4 working at once, accepts verified work by moving the base branch sb/main, and reports to you. Agents report back, open draft pull requests on GitHub or GitLab (any other push needs your OK), and ask you directly through Needs you. @model in an agent's chat asks a consult agent that works in the same container, reports back and ends.">
</picture>

Each project has one **coordinator**, its main chat. It never reads code or runs commands itself: it checks the project's memory, plans, and starts agents to do the work, each on the model that suits the job (name one with `@` in your message). Agents work in their own checkouts, verify what they did, and report back. The coordinator has an agent integrate the work, **accepts** it into the project's base branch `sb/main`, and tells you what changed. An agent that needs a decision asks you directly: the question lands in **Needs you**, on the desktop and as a phone notification. Agents open draft pull requests of their own branch by themselves; any other push or pull request needs your permission, given on your message or by approving the exact commit.

In an agent's own chat, `@` and a model asks a **consult agent** instead: a second opinion that works in the same container and workspace, reports back to the agent that asked, and ends. And when an agent gets stuck, it can ask the [advisor](docs/site/concepts/advisor.md), a stronger model of your choice, for a few lines of advice; the advice arrives in the chat as a card whose open state every client keeps for itself.

More: [Projects, the coordinator and agents](docs/site/concepts/projects-and-agents.md) · [Consult agents](docs/site/concepts/consult-agents.md) · [Grants and approvals](docs/site/concepts/grants-and-approvals.md) · [Containers](docs/site/concepts/containers.md) · [Placement](docs/site/concepts/placement.md)

## Operator, the server's own assistant

[Operator](docs/site/concepts/operator.md) isn't an agent: it doesn't work on your code, it helps
you run Switchboard itself. It is one chat for every project. Ask it why an agent is stuck, what
the week cost, which models are slow; it reads the server's records and log, your models,
machines, automations, usage and backups, and Switchboard's own user guide, and proposes changes,
or a message to an agent, as cards you approve.

It can also fix the project's build: [bootstrap tools](docs/site/reference/agent-tools.md) let a
chat or Operator read the project's bootstrap script and its build log
(`project_bootstrap`, `chat_build_log`) and propose a new one (`project_bootstrap_save`); the
image rebuilds only after you approve the script, and a failed build answers with the end of the
log. The server's own setup can be maintained the same way: the
[bootstrap script](docs/site/how-to/bootstrap-script.md) is the project's image layer, reviewed
as a diff before anything is built.

## What agents learn stays

Each project keeps its [memory](docs/site/concepts/memory.md) in plain markdown: rules every
agent follows, and notes that surface when a message is about them. The memory tools are
hardened: every write is verified after it's written and rolled back if it didn't take, and a
memory tidy can't touch the user's rules. [Skills](docs/site/concepts/skills.md) are written-down ways of
working, built-in or your project's own, loaded when a task matches or started with a slash
command.

[Automations](docs/site/concepts/automations.md) run on their own model and schedule: "every night
at 2, update the dependencies and open a draft PR if the tests pass". What your agents and
automations post — an alert, a pinned checklist, a digest — lands in the
[feed](docs/site/concepts/dashboard.md#the-feed) beside the Dashboard's project cards; an urgent
alert is a row on its project's card.

## What's in this repository

| Path | What's there |
|---|---|
| `cmd/swbctl` | `main`: the one binary |
| `internal/cli` | every client command, the home menu, and the `setup` command's front end |
| `internal/daemon` | `swbctl serve`, `swbctl machine serve`, `restore` and `backup-reset`: starting the server, its network flags and listeners |
| `internal/api` | the HTTP API: `/api/v1` (REST and the live event stream) and `/machine/v1`, the host and cross-site guards, the contract test |
| `internal/core` | the engine: chats and their containers, the coordinator and agents, placement, the model gateway and egress proxy, the image registry, memory, skills, automations, web search, connected tools, backups |
| `internal/core/prompts/` | the instructions every coordinator and agent gets |
| `internal/store` | the SQLite store and the encrypted vault |
| `internal/machine` | a pool machine: it runs the chats its control plane places on it and follows its build |
| `internal/listen` | whether the server may listen on a mesh interface, and those listeners |
| `internal/setup` | `swbctl setup`'s engine, over SSH or here; `setup-host.sh` runs on the computer being set up |
| `internal/ui` | the terminal, plain and JSON views of the setup and the home menu |
| `internal/release` | versions, signed manifests, downloads, self-update and the server's update |
| `internal/backup` | encrypted snapshots of the server's data, and the S3 client that stores them |
| `internal/hostsvc` | where Switchboard lives on a computer: the binary's path and its systemd user units |
| `internal/tzname` | this computer's IANA time zone name, for automations' schedules |
| `internal/osutil` | small file and shell helpers: atomic writes, XDG directories, shell quoting |
| `runner/` | what runs inside every chat container beside OpenCode (no npm dependencies) |
| `images/base/` | the base image; each project adds its own bootstrap layer |
| `scripts/` | the build version (`version.sh`), the next release (`next-version.sh`), end-to-end smoke tests |
| `.github/workflows/` | CI and the release workflow |
| `docs/site/` | the documentation: concepts, how-tos, the API, the client contract and the [feature inventory](docs/site/reference/features.md) for every client |

## Install

**You need** a Linux computer with systemd for the server (x86-64 or arm64; the setup installs Docker, git and the rest), and a model: your own OpenAI-compatible endpoint, or an Anthropic, OpenAI, Google or OpenRouter key.

**With the desktop app** there is nothing to do here: on first launch it downloads the `swbctl` release it pins and sets the server up for you, on this computer or on another one over SSH. The rest of this section, and the [quick start](#quick-start), do the same from a terminal.

### 1. Download swbctl

Releases are published on the repository's [Releases page](https://github.com/Sh1d0w/switchboard-core/releases), signed with the project's release key. Each release has `swbctl-linux-amd64` and `swbctl-linux-arm64` (static binaries), and a `manifest.json` signed with the project's release key (`manifest.json.sig`).

Download them from the release's public URLs, no account needed — the latest release:

```sh
for f in swbctl-linux-amd64 manifest.json manifest.json.sig; do
  curl -fLO "https://github.com/Sh1d0w/switchboard-core/releases/latest/download/$f"
done
```

### 2. Check its signature

`manifest.json` lists the release's version, commit, client API levels and every file's SHA-256 and size; `manifest.json.sig` is its Ed25519 signature. `swbctl` carries the release public keys (`swbctl version --json` lists them) and checks everything it downloads against them, `self-update` and `server update` included.

```sh
chmod +x swbctl-linux-amd64
./swbctl-linux-amd64 release verify swbctl-linux-amd64   # the manifest's signature, then the file's SHA-256 in it
```

With every file of the release downloaded beside it, `release verify manifest.json --all` checks them all. To check without trusting the binary you're checking, use openssl and [`docs/release.pub`](docs/release.pub) from a checkout you trust ([Verifying a release by hand](docs/RELEASING.md#verifying-a-release-by-hand)):

```sh
base64 -d manifest.json.sig > sig.bin
openssl pkeyutl -verify -pubin -inkey docs/release.pub -rawin -in manifest.json -sigfile sig.bin
sha256sum swbctl-linux-amd64; jq -r '.assets["swbctl-linux-amd64"].sha256' manifest.json   # the same hash twice
```

### 3. Put it on your PATH

```sh
install -Dm755 swbctl-linux-amd64 ~/.local/bin/swbctl
```

From then on, `swbctl self-update` keeps it current ([Updates and signing](#updates-and-signing)).

## Quick start

On any computer with `swbctl`, run the wizard and answer a few questions:

```sh
swbctl setup
```

<img src="docs/images/readme/setup-checklist.png" width="100%" alt="swbctl setup in a terminal, part way through setting up a server on the computer atlas: Connecting over SSH, Copying the setup, Checking the system (Linux, x86_64), Docker, Docker access, Tailscale (on the tailnet as atlas) and Staying up after logout are ticked, Installing Switchboard is running, and two steps are still to go">

It asks what to set up, on which computer and who should reach it, then shows the same thing as one command line for next time. Then it does the work and ticks each step off: git, Docker, Docker access, your private network, staying up after logout, and the `switchboard` service. It asks for your sudo password only when it needs one and never keeps it. If it stops, the same command picks up where it left off.

<details>
<summary><b>The whole wizard, screen by screen</b></summary>

<br>

<table>
<tr>
<td width="50%"><img src="docs/images/readme/setup-network.png" alt="The wizard's Network step: who should be able to reach it? Tailscale, Headscale, a mesh you run, or this computer only"></td>
<td width="50%"><img src="docs/images/readme/setup-review.png" alt="The wizard's Review step: set up Switchboard on another computer, atlas, over Tailscale, with the command line for next time: swbctl setup server atlas --network tailscale"></td>
</tr>
<tr>
<td><img src="docs/images/readme/setup-approve.png" alt="The setup waiting for the new computer to be approved on the tailnet, with the sign-in link and a QR code to scan with a phone"></td>
<td><img src="docs/images/readme/setup-ready.png" alt="Switchboard is ready at https://atlas.tail1234.ts.net, reachable by your own devices on your tailnet, with the next steps: export SB_ADDR, add an AI provider, add a machine, or open it in the app"></td>
</tr>
</table>

</details>

The same without questions, on the computer that should be the server:

```sh
swbctl setup server --here                          # this computer only (127.0.0.1:7777)
swbctl setup server --here --network tailscale      # or on your tailnet
```

Or from your own computer, over SSH with your own keys (`user@host`, or a name from your SSH config):

```sh
swbctl setup server atlas --network tailscale
```

The setup installs what's missing, puts `swbctl` in `~/.local/bin`, runs `swbctl serve` as the systemd user service `switchboard`, and makes it reachable on the network you chose and nothing else. When the server must join your tailnet, it shows the sign-in link and a QR code. Details: [Install](docs/site/getting-started/install.md) · [`swbctl setup`](docs/site/reference/swbctl.md#setting-up).

**A first project** from the terminal:

```sh
export SB_ADDR=https://atlas.your-tailnet.ts.net             # the address the setup printed
swbctl provider add myserver http://localhost:8000/v1        # or: provider add <name> --kind anthropic|openai|google|openrouter|claude-subscription
swbctl models --test <model-id>                              # checks tool calling and vision
swbctl project create myproj --repo api=https://github.com/me/api.git
swbctl send <main-chat-id> --wait "Add rate limiting to the API, with tests"
swbctl watch <project-id>                                    # live activity
```

A key is asked for without echo on a terminal, or read from stdin with `--key-stdin`, so it stays out of your shell history. Then open the same server in the app: [First project](docs/site/getting-started/first-project.md) · [First chat](docs/site/getting-started/first-chat.md).

### In the terminal

<img src="docs/images/readme/home-menu.png" width="100%" alt="swbctl on its own: Switchboard at http://127.0.0.1:7777, its machines online and offline, and a menu: Chats, Set up a server, Add a machine, Update the server, Help">

Run `swbctl` on its own and it opens the setup wizard on a new computer, or this menu once a server answers. Every other command prints plain text, so it pipes and greps:

<img src="docs/images/readme/cli.png" width="100%" alt="A terminal: swbctl machine list shows this machine online and orion, registered but not yet dialling in, with its chat slots and its gpu label; swbctl automation preview shows the next three weekday 09:00 runs in Europe/Lisbon">

For scripts and the apps, `--json` on `setup`, `server update` and `release fetch` prints one event per line ([setup protocol](docs/site/reference/setup-protocol.md)), and `version --json` prints the build, its API levels and the release keys it trusts:

```console
$ swbctl version --json
{"version":"1.9.0","api":2,"api_min":1,"protocol":5,"setup_schema":1,"go":"go1.27.5","os":"linux","arch":"amd64","keys":[{"id":"c738f503108f64c7","status":"current"},{"id":"3ecb92167769dfe8","status":"next"}]}
$ swbctl setup server atlas --network tailscale --json --yes
{"type":"hello","schema":1,"swbctl":"1.9.0","command":"setup server"}
{"type":"plan","steps":[{"id":"connect","title":"Connecting over SSH"},{"id":"copy","title":"Copying the setup"},…]}
{"type":"step","id":"docker","state":"ok","text":"Installed Docker"}
{"type":"auth","url":"https://login.tailscale.com/a/…"}
{"type":"step","id":"publish","state":"ok","text":"https://atlas.tail1234.ts.net (tailnet only)"}
{"type":"result","network":"tailscale","url":"https://atlas.tail1234.ts.net","next":[…]}
{"type":"done"}
```

## Networks

The server refuses to listen anywhere but loopback and a private mesh interface. Pick the network with `--network`, or in the wizard:

| Network | `--network` | You connect to |
|---|---|---|
| **Tailscale** | `tailscale` | `https://<server>.<tailnet>.ts.net`, through `tailscale serve` |
| **Headscale** | `headscale --login-server https://headscale.example.com` | `https://<server>.<your domain>`, or `http://<mesh address>:7777` |
| **Another mesh**: WireGuard, NetBird, ZeroTier, Nebula | `mesh --iface wg0` (`wt0`, `zt…`, `nebula1`) | `http://<mesh address>:7777` |
| **This computer only** | `local` | `http://127.0.0.1:7777`, or from elsewhere through `ssh -L` |

A mesh listener is allowed only on an interface that can carry nothing but the mesh (a WireGuard or tun/tap device with no public address and no internet routes), and it's checked again every 30 seconds. The setup refuses a Tailscale Funnel. A plain LAN without a VPN, and a proxy facing the LAN or the internet, are not supported, on purpose. Details: [Choose the server's network](docs/site/how-to/networks.md).

## Machines

Any other Linux computer (x86-64 or arm64) can run chats for the server. Paste the command that **Settings → Machines → Add a machine** shows into its terminal, or set it up over SSH:

```sh
swbctl setup machine orion --name orion     # adds it on the server at SB_ADDR, then sets it up over SSH
swbctl machine list                         # every machine, online or not, with its chats and build
```

New chats go to the machine with the most room, and a chat then stays on its home machine. Labels send the work that needs a GPU to the GPU box, and a machine you drain finishes its chats first. A machine that loses its connection reads offline after 45 seconds, but for **five minutes** nothing is taken of its chats: a flaky link doesn't lose running work, and a message to a chat whose home it is waits the rest of the grace instead of failing. Images are built once, on the server; machines pull them from its registry by digest, so only the layers they lack travel. Details: [Add machines](docs/site/how-to/add-machines.md) · [Placement](docs/site/concepts/placement.md).

## Updates and signing

Releases are built and signed only by the release workflow. `swbctl` checks every release it downloads against the release's signed manifest, with the public keys built into it:

```sh
swbctl self-update                     # this swbctl to the latest signed release, the old one kept as swbctl.old
swbctl self-update --to 1.0.0-rc.2     # or a release candidate, by its version
swbctl server update                   # put this swbctl's release on the running server and restart it
```

The server checks the signature again before it swaps the new build in, and keeps the build before it to go back to. **Machines follow on their own:** a machine whose build differs from the server's downloads the server's binary, checks its signature and restarts into it. `self-update`, `server update` and `release fetch` download from the release's public URLs, with no token or sign-in (`--from DIR` takes the files from a folder instead). Details: [Update the server and app](docs/site/how-to/update.md) · [Releasing, signing and rotating the key](docs/RELEASING.md).

## The API and the client contract

Every client uses the same API: REST under `/api/v1`, plus one live event stream (server-sent events) that carries everything that happens, so a chat started on one device is on all of them. Machines have their own, `/machine/v1`.

- [REST API](docs/site/reference/rest-api.md) and [events](docs/site/reference/events.md): every route and every event type.
- [Client contract](docs/site/reference/client-contract.md): what every client may rely on, and what it must do.
- [Versions and compatibility](docs/site/reference/versions.md) and [`compat.json`](docs/site/reference/compat.json): the client API range (`api_min`..`api`, in `/health` and `/whoami`), and how a client and a server tell whether they can talk. A test keeps the code, `compat.json` and the documented keys equal.

## Clients

- **[The desktop app](https://github.com/Sh1d0w/switchboard)**, Qt 6, for Arch Linux and [Omarchy](https://omarchy.org): the Dashboard with what needs you first, each project's work and chat, reviews, canvases, memory, skills and settings. On first launch it sets the server up for you, with the `swbctl` release it pins.
- **The Android app**, [on Google Play](https://play.google.com/store/apps/details?id=com.beyondrealitystudio.switchboard), with the same Dashboard, projects, chats and settings, and a notification when an agent needs you. On a phone on your tailnet or mesh, enter the server's address.
- **`swbctl`**, from this repository.

The apps pair with a server by its client API level, not by its version.

## Commands

`swbctl` talks to the server at `SB_ADDR` (default `http://127.0.0.1:7777`). `swbctl help` lists every command with its main flags, and `swbctl <command> -h` prints that command's part; the [swbctl reference](docs/site/reference/swbctl.md) explains them all.

| | |
|---|---|
| **Setting up** | `setup` · `setup server <ssh-target>` · `setup server --here` · `setup machine <ssh-target>` · `setup machine --here` |
| **Chats and agents** | `chat new` · `send` · `chats` · `log` · `watch` · `stop` · `compact` · `clear` · `model` · `effort` · `rm` · `end-consult` · `inbox` · `answer` · `approve` · `deny` |
| **Projects** | `project create` · `set` · `list` · `show` · `secret` · `build` · `cache-clear` · `rm` · `mcp` |
| **Models** | `provider add` · `enable` · `list` · `rm` · `models` |
| **Memory, skills, artifacts** | `memory` · `memory tidy` · `memory revert` · `skills` · `skill save` · `rm` · `import` · `file` · `artifacts` · `artifact` |
| **Automations** | `automation add` · `list` · `set` · `pause` · `resume` · `run` · `rm` · `runs` · `preview` |
| **Connected tools** | `mcp list` · `catalog` · `add` · `connect` · `disconnect` · `rm` · `tools` |
| **Machines** | `machine add` · `list` · `drain` · `resume` · `rm`; on the machine itself: `machine serve` · `check` · `uninstall` |
| **The server** | `serve` · `restore` · `backup-reset` · `network` · `network check` |
| **Releases and updates** | `server update` · `self-update` · `release fetch` · `release verify` · `release sign` |
| **swbctl** | `version` · `version --json` · `version --compare A B` · `help` |

Exit codes: 0 done, 1 failed, 2 a usage error or a missing answer, 3 removed from the pool (`machine serve`), 10 needs sudo (setup), 130 interrupted.

## Build and test

You need Go 1.26 or newer (`go.mod` names the toolchain `go1.27.5`, which `go` fetches and builds with unless `GOTOOLCHAIN=local`), git with the full history and tags (the version comes from them), and Docker with buildx to run the server.

```sh
git clone https://github.com/Sh1d0w/switchboard-core && cd switchboard-core
make build       # bin/swbctl, stamped with its version (make version prints it)
make start       # run swbctl serve in the background on 127.0.0.1:7777; make stop, status, logs
make test-fast   # the Go tests under a second, without Docker
make test        # go vet (also -tags notui), every Go test and the scripts' tests
make dist ARCH=arm64                                       # dist/swbctl-linux-arm64, static, as a release builds it
swbctl setup server box --binary dist/swbctl-linux-arm64   # a development build sets up another CPU with it
```

`make help` lists everything. CI runs the fast tests on a draft pull request; once it is ready for review, the same checks as `make test`, plus shellcheck and the setup tests under dash, busybox ash and bash. `scripts/smoke.sh [endpoint]` checks a whole install end to end against a real model, and [docs/TESTING.md](docs/TESTING.md) walks through it by hand. To reach a development server from your other devices: `tailscale serve --bg 7777`, then `make restart PUBLIC_URL=https://<machine>.<tailnet>.ts.net`.

## Releases

Releases are cut only by the Release workflow (**Actions → Release**), never by tagging by hand. It picks the next SemVer version from the conventional-commit subjects (`feat:`, `fix:`, `feat!:`…), builds both CPUs, writes and signs the manifest, and publishes the release with its notes. A build between releases has a development version, such as `1.9.1-dev.5+g1a2b3c4`. How releases are cut and signed, and how the key is rotated: [docs/RELEASING.md](docs/RELEASING.md).

## Documentation

| | |
|---|---|
| **Start here** | [What is Switchboard?](docs/site/getting-started/what-is-switchboard.md) · [Install](docs/site/getting-started/install.md) · [First project](docs/site/getting-started/first-project.md) · [First chat](docs/site/getting-started/first-chat.md) |
| **Concepts** | [Projects and agents](docs/site/concepts/projects-and-agents.md) · [Containers](docs/site/concepts/containers.md) · [Security model](docs/site/concepts/security-model.md) · [Memory](docs/site/concepts/memory.md) · [Done, archive and retention](docs/site/concepts/done-archive-retention.md) |
| **Reference** | [swbctl](docs/site/reference/swbctl.md) · [REST API](docs/site/reference/rest-api.md) · [Client contract](docs/site/reference/client-contract.md) · [Versions and compatibility](docs/site/reference/versions.md) · [Setup protocol](docs/site/reference/setup-protocol.md) · [Feature inventory](docs/site/reference/features.md) · [Agent tools](docs/site/reference/agent-tools.md) |
| **Operations** | [Networks](docs/site/how-to/networks.md) · [Machines](docs/site/how-to/add-machines.md) · [Update](docs/site/how-to/update.md) · [Backups and restore](docs/site/how-to/backup-restore.md) · [Disaster recovery](docs/disaster-recovery.md) · [Testing by hand](docs/TESTING.md) · [Build notes and known gaps](docs/STATUS.md) |
| **Contributing** | [Agent and contributor rules](AGENTS.md) · [Keeping the docs current](docs/site/contributing/docs.md) · [Dependencies](docs/site/contributing/dependencies.md) · [Releasing](docs/RELEASING.md) |

## License

Switchboard is released under the [MIT License](LICENSE).