<div align="center">

<img src="docs/images/logo.svg" width="72" alt="Switchboard">

# Switchboard

## Your local models. Your machines. Everywhere.

A team of coding agents that runs on hardware you own.<br>
Put open models on your own GPUs next to Claude, GPT and Gemini, keep every project's memory and skills in one place,<br>
and carry on from your desktop, your laptop or your phone.

[![Self-hosted](https://img.shields.io/badge/self--hosted-your_machines-7aa2f7?style=flat-square)](docs/site/getting-started/what-is-switchboard.md)
[![Models](https://img.shields.io/badge/models-local_+_cloud-bb9af7?style=flat-square)](docs/site/how-to/providers-and-models.md)
[![Go](https://img.shields.io/badge/Go-1.27-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Qt 6](https://img.shields.io/badge/desktop-Qt_6-41CD52?style=flat-square&logo=qt&logoColor=white)](https://github.com/Sh1d0w/switchboard)
[![Android](https://img.shields.io/badge/Android-app-3DDC84?style=flat-square&logo=android&logoColor=white)](https://github.com/Sh1d0w/switchboard-android)
[![License: MIT](https://img.shields.io/badge/license-MIT-9a9aa6?style=flat-square)](LICENSE)
[![Sponsor](https://img.shields.io/github/sponsors/Sh1d0w?style=flat-square&logo=githubsponsors&logoColor=white&label=sponsor&color=ea4aaa)](https://github.com/sponsors/Sh1d0w)

[Install](#install) · [Quick start](#quick-start) · [Features](#features) · [Clients](#clients) · [Commands](#commands) · [How it works](#how-it-works) · [Docs](docs/site/index.md)

<br>

<img src="docs/images/hero.webp" width="100%" alt="The Switchboard desktop app with a coordinator chat: the user asks to fix slow checkout and a Safari bug, and three agents start, one on Claude Opus, one on a local Qwen and one on Claude Haiku; two report back with draft pull requests. In front, the Android app's Dashboard shows three agents working and one waiting on the user.">

</div>

<br>

> *"Checkout feels slow on mobile, and the coupon field throws on Safari. Fix both, add regression tests, and open PRs for me to review."*
>
> The coordinator starts three agents, each in its own container and on its own branch. One of them runs on a local Qwen. A few minutes later there are two draft PRs (checkout p95 down from 1.8 s to 240 ms, and Safari fixed), a reviewer checking one of them, and one question waiting for you on your phone.

Switchboard runs AI coding agents on your own computers. It has three parts:

- **The server** (the control plane) runs on a Linux box you own. It holds your projects, chats, memory, skills and API keys, and decides where each agent runs.
- **Machines** are any Linux boxes with Docker: the server itself, a GPU box, an old laptop. Every chat runs in its own container on one of them.
- **Clients** talk to the server over your private network: the [desktop app](https://github.com/Sh1d0w/switchboard), the [Android app](https://github.com/Sh1d0w/switchboard-android) and `swbctl` on the command line.

**This repository is switchboard-core: the server and `swbctl`, in one Go binary.** `swbctl serve` is the server, `swbctl machine serve` a pool machine, `swbctl setup` sets both up over SSH, and every other command is a client. The [documentation](docs/site/index.md) for all the parts lives here too.

## Why Switchboard

<table>
<tr>
<td width="50%" valign="top">

### Your local models, doing real work
Point Switchboard at vLLM, llama.cpp, Ollama or anything else that speaks the OpenAI API. Add Anthropic, OpenAI, Google or OpenRouter next to them, and give each agent the model that suits the job. When a local model gets stuck, it asks a stronger one for help ([the advisor](#small-models-big-help)).

</td>
<td width="50%" valign="top">

### Your machines, your rules
The server runs on a box you own. Add more boxes and the work spreads across them. Your devices reach it over your own private network, so there are no accounts, no cloud and no telemetry. API keys never leave the server.

</td>
</tr>
<tr>
<td valign="top">

### Everywhere you are
Projects, chats, memory and skills live on your server, not on any one device. Start a task at your desk, answer an agent from your phone on the bus, and finish on your laptop at home. Everything is where you left it.

</td>
<td valign="top">

### You stay in charge
Agents work on their own branches and open draft pull requests. You review, comment and merge. Nothing gets pushed without your say-so.

</td>
</tr>
</table>

## Features

Everything below lives on the server. The first two parts are `swbctl`, from this repository; the rest is shown in the apps.

### Set up from your terminal

<img src="docs/images/readme/setup-checklist.png" width="100%" alt="swbctl setup in a terminal, part way through setting up a server on the computer atlas: Connecting over SSH, Copying the setup, Checking the system (Linux, x86_64), Docker, Docker access, Tailscale (on the tailnet as atlas) and Staying up after logout are ticked, Installing Switchboard is running, and two steps are still to go">

`swbctl setup` sets a server up on this computer, or on another one over SSH with your own keys. A short wizard asks what to set up, which computer and who should reach it, then shows the same thing as one command line for next time. Then it does the work and ticks each step off: git, Docker, Docker access, your private network, staying up after logout, the `switchboard` service. It asks for your sudo password only when it needs one and never keeps it. If it stops, the same command picks up where it left off.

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

### A home menu, and plain output for scripts

<img src="docs/images/readme/home-menu.png" width="100%" alt="swbctl on its own: Switchboard at http://127.0.0.1:7777, running 1.0.0-rc.1, 2 of 3 machines online, and a menu: Chats, Set up a server, Add a machine, Update the server, Help">

Run `swbctl` on its own and it opens the setup wizard on a new computer, or this menu once a server answers. Every other command is plain text, so it pipes and greps:

<img src="docs/images/readme/cli.png" width="100%" alt="A terminal: swbctl machine list shows this machine and atlas online and orion offline, with their chat slots, atlas's gpu label and its build; swbctl chats lists the Harbor Lights project's chats; swbctl automation preview shows the next three weekday 09:00 runs in Europe/Lisbon">

For scripts and the apps, `--json` on the setup, `server update` and `release fetch` prints one event per line ([setup protocol](docs/site/reference/setup-protocol.md)), and `version --json` the build, its API levels and the release keys it trusts:

```console
$ swbctl version --json
{"version":"1.0.0-rc.1","api":2,"api_min":1,"protocol":3,"setup_schema":1,"go":"go1.27.4","os":"linux","arch":"amd64","keys":[{"id":"c738f503108f64c7","status":"current"},{"id":"3ecb92167769dfe8","status":"next"}]}
$ swbctl setup server atlas --network tailscale --json --yes
{"type":"hello","schema":1,"swbctl":"1.0.0-rc.1","command":"setup server"}
{"type":"plan","steps":[{"id":"connect","title":"Connecting over SSH"},{"id":"copy","title":"Copying the setup"},…]}
{"type":"step","id":"docker","state":"ok","text":"Installed Docker"}
{"type":"auth","url":"https://login.tailscale.com/a/…"}
{"type":"step","id":"publish","state":"ok","text":"https://atlas.tail1234.ts.net (tailnet only)"}
{"type":"result","network":"tailscale","url":"https://atlas.tail1234.ts.net","next":[…]}
{"type":"done"}
```

### Small models, big help

<img src="docs/images/advisor.webp" width="100%" alt="An agent running qwen3-coder-30b on a gpu-box vLLM: two failed WebKit test runs, then a card 'Consulted the advisor: stuck' with Claude Opus's answer about Safari autofill, then the fix and a passing test run">

Local models handle most coding work well. Where they struggle is getting unstuck. That's what the **advisor** is for: when an agent writes a plan, fails the same way twice or starts going in circles, it asks a stronger model of your choice for a second opinion.

The advisor doesn't just take the agent's word for what went wrong. Switchboard writes up what actually happened, with the commands, the errors and the changes so far, and the advisor answers in a few lines. The answer shows up in the chat as a card.

In the picture, a 30B Qwen on a home GPU can't work out why a coupon field breaks only in Safari. One question to Claude Opus, six seconds later it has the answer, and it fixes the bug, adds a test and opens the PR. You pay frontier prices for a few short questions, and your own hardware does the rest.

<table>
<tr>
<td width="55%"><img src="docs/images/chat.webp" alt="A coordinator chat with three agent cards on different models, two reported back, and two draft pull request cards"></td>
<td valign="middle">

### One message, a whole team
Tell the coordinator what you want. It checks the project's memory, writes a plan and starts agents to do the work, each on the model you picked for that kind of job. Their reports come back to the same chat, and you can open any agent to talk to it directly.

</td>
</tr>
<tr>
<td valign="middle">

### Everything at a glance
See who's working, who needs you and what finished today. Task progress, machines with live CPU and memory, automations, pull requests with their checks, and what today cost. For all your projects, or just one.

</td>
<td width="55%"><img src="docs/images/dashboard.webp" alt="The Dashboard: status tiles, agents at work, needs you, tasks in flight, machines, automations, pull requests and today's usage"></td>
</tr>
</table>

### Your team in your pocket

<img src="docs/images/android.webp" width="100%" alt="Three Android screens: the project drawer with agents and their states, a coordinator chat with agent cards, and draft pull request cards with the coordinator's summary">

The [Android app](https://github.com/Sh1d0w/switchboard-android) has the same chats, Dashboard, inbox, memory and settings as the desktop app. It talks to the same server, so there's nothing to sync. You get a notification when an agent needs you, and you can answer by voice.

### Design together on a canvas

<img src="docs/images/canvas.webp" width="100%" alt="A design canvas open in the app: a coffee shop's landing page, product page and mobile checkout side by side with numbered regions; the comment tool is on, and a comment pop-up sits right above the hero buttons with the comment being written, while a numbered pin marks a part commented on before">

Ask for a landing page or an app screen, and an agent lays out a few directions side by side at real size. Pick the comment tool, click the part you want changed, and write your comment in the pop-up right above it: Enter sends it to the agent's chat at once, and a numbered pin marks the spot. Comment on as many parts as you like, one message each. The agent updates the same canvas, so every round of feedback stays in one place, with every version kept.

<table>
<tr>
<td width="50%" valign="top">
<img src="docs/images/machines.webp" alt="Settings, Machines: this machine, a GPU box, a laptop being removed once idle, and an offline NAS, each with capacity bars">

#### All your machines, one pool
Add any Linux box with Docker. New chats go to the machine with the most room. Labels send GPU work to the GPU box, and a machine you take out finishes its chats first.

</td>
<td width="50%" valign="top">
<img src="docs/images/models.webp" alt="Settings, Models: providers with their models, capability tags, context and prices, the advisor and memory search">

#### Every model you have
Add a provider once. Switchboard tests each model for tool calling and vision and keeps track of what it costs. If one hits a rate limit, a fallback model takes over.

</td>
</tr>
<tr>
<td valign="top">
<img src="docs/images/review.webp" alt="The Changes panel: a diff with an inline review comment being written, and a resolved thread">

#### Review like on GitHub
Every chat's branch has a Changes view with the diff. Comment on lines, send the review, and the agent answers each comment.

</td>
<td valign="top">
<img src="docs/images/skills.webp" alt="The skills list: bootstrap, code-review and design-canvas">

#### Skills the whole team shares
Write down once how something is done (`/code-review`, `/release`) and every agent can use it, on any model. Agents suggest new skills from what they learn, and you approve them.

</td>
</tr>
</table>

### And the rest

<table>
<tr>
<td width="33%" valign="top">

**🧠 Project memory**<br>
Rules you write in `RULES.md` reach every agent. Facts and a work log come back when your message is about them. It's all plain markdown, with git history.

</td>
<td width="33%" valign="top">

**⏰ Automations**<br>
“Every weekday at 9, triage new issues.” Scheduled runs you approve, each with its own container, the project's memory and its skills.

</td>
<td width="33%" valign="top">

**🧰 Connected tools**<br>
Jira, Linear, Sentry or any MCP server, with OAuth sign-in. Turn one on for every project or just one. Sign-ins stay on the server.

</td>
</tr>
<tr>
<td valign="top">

**🔎 Web search**<br>
A built-in SearXNG, or your own. Each project's network rules apply.

</td>
<td valign="top">

**🛡️ Sandboxed by default**<br>
Containers have no network of their own. Model calls, tools and the web all go through the server, which adds the keys and applies the project's rules.

</td>
<td valign="top">

**📥 Needs you**<br>
Questions, push approvals and skill suggestions land in one inbox, on the desktop and as phone notifications.

</td>
</tr>
<tr>
<td valign="top">

**🧹 Cleans up after itself**<br>
Finished chats free their containers and disk. Work that wasn't saved is kept and flagged, never quietly deleted.

</td>
<td valign="top">

**💾 Backups and export**<br>
Encrypted backups to any S3 store, and restore. Export any chat as JSON Lines, with secrets masked.

</td>
<td valign="top">

**⌨️ Keyboard first**<br>
Ctrl+K picks a model, Ctrl+Shift+H opens the Dashboard, `/` runs a skill, and F1 shows the rest. The app follows your Omarchy theme as it changes.

</td>
</tr>
</table>

## Install

**You need:** a Linux box with systemd for the server (x86-64 or arm64; the setup installs Docker, git and the rest) · a model: your own OpenAI-compatible endpoint, or an Anthropic, OpenAI, Google or OpenRouter key.

**With the desktop app** (Arch Linux or [Omarchy](https://omarchy.org)), there is nothing to do here: install the [app](https://github.com/Sh1d0w/switchboard), and on first launch it gets the `swbctl` release it pins and sets the server up for you, on this computer or on another one over SSH. The rest of this section, and the [Quick start](#quick-start), are the same from a terminal.

### 1. Download swbctl

Every [release](https://github.com/Sh1d0w/switchboard-core/releases) has `swbctl-linux-amd64` and `swbctl-linux-arm64`, static binaries, and a `manifest.json` signed with the project's release key (`manifest.json.sig`). The first release is **v1.0.0**, and the release candidate **v1.0.0-rc.1** comes before it (v0.1.0 is only the tag the versions count from: no release is built for it).

While this repository is private, download with the [GitHub CLI](https://cli.github.com) signed in to an account that can read it:

```sh
gh release download -R Sh1d0w/switchboard-core -p 'swbctl-linux-amd64' -p 'manifest.json*'   # the latest release
gh release download v1.0.0-rc.1 -R Sh1d0w/switchboard-core -p 'swbctl-linux-amd64' -p 'manifest.json*'   # a release candidate, by its tag
```

"Latest" skips pre-releases, so until v1.0.0 is out, name the release candidate's tag. Once the repository is public, `curl` works too:

```sh
curl -fLO https://github.com/Sh1d0w/switchboard-core/releases/latest/download/swbctl-linux-amd64
curl -fLO https://github.com/Sh1d0w/switchboard-core/releases/latest/download/manifest.json
curl -fLO https://github.com/Sh1d0w/switchboard-core/releases/latest/download/manifest.json.sig
```

### 2. Check its signature

`manifest.json` lists the release's version, commit, client API levels and every file's SHA-256 and size; `manifest.json.sig` is its Ed25519 signature. swbctl carries the release public keys (`swbctl version --json` lists them) and checks everything it downloads against them, `self-update` and `server update` included.

```sh
chmod +x swbctl-linux-amd64
./swbctl-linux-amd64 release verify swbctl-linux-amd64   # the manifest's signature, then the file's SHA-256 in it
```

With every file of the release downloaded beside it, `release verify manifest.json --all` checks them all.

To check without trusting the binary you're checking, use openssl and the public key in a checkout you trust, [`docs/release.pub`](docs/RELEASING.md#verifying-a-release-by-hand):

```sh
base64 -d manifest.json.sig > sig.bin
openssl pkeyutl -verify -pubin -inkey docs/release.pub -rawin -in manifest.json -sigfile sig.bin
sha256sum swbctl-linux-amd64; jq -r '.assets["swbctl-linux-amd64"].sha256' manifest.json   # the same hash twice
```

### 3. Put it on your PATH, and keep it current

```sh
install -Dm755 swbctl-linux-amd64 ~/.local/bin/swbctl
swbctl self-update                     # later: the latest signed release, the old one kept as swbctl.old
swbctl self-update --to 1.0.0-rc.2     # or a release candidate, by its version
```

`swbctl self-update` and `swbctl release fetch` download with a token while the repository is private: `SB_GITHUB_TOKEN`, then `GH_TOKEN`, then `gh auth token` (sent to GitHub's API only). `swbctl server update` puts this swbctl's release on a running server and restarts it ([Update the server and app](docs/site/how-to/update.md)).

## Quick start

On any computer with `swbctl`, run the wizard and answer a few questions:

```sh
swbctl setup
```

It shows the command line for what you chose, so next time (or in a script) you can skip the questions. On the computer that should be the server:

```sh
swbctl setup server --here                          # this computer only (127.0.0.1:7777)
swbctl setup server --here --network tailscale      # or on your tailnet
```

Or from your own computer, over SSH with your own keys (`user@host`, or a name from your SSH config):

```sh
swbctl setup server atlas --network tailscale
```

The setup installs what's missing, puts `swbctl` in `~/.local/bin`, runs `swbctl serve` as the systemd user service `switchboard`, and makes it reachable on the network you chose, and on nothing else. The server has no accounts or passwords: **being on your private mesh is what lets you in**, so it's never exposed to your LAN or the internet.

| Network | `--network` | You connect to |
|---|---|---|
| **Tailscale** | `tailscale` | `https://<server>.<tailnet>.ts.net` |
| **Headscale** | `headscale --login-server https://headscale.example.com` | `https://<server>.<your domain>` |
| **Other mesh**: WireGuard, NetBird, ZeroTier, Nebula | `mesh --iface wg0` (`wt0`, `zt…`, `nebula1`) | `http://<mesh address>:7777` |
| **SSH tunnel** | `local` | `http://127.0.0.1:7778` through `ssh -L` |

It asks for your sudo password only if it needs one (never kept, and never a flag: `--sudo-stdin` reads it from stdin), and shows a link and a QR code when the server must join your tailnet. It refuses a Tailscale Funnel and any interface that isn't a private mesh. Details: [Install](docs/site/getting-started/install.md) · [Choose the server's network](docs/site/how-to/networks.md) · [`swbctl setup`](docs/site/reference/swbctl.md#setting-up).

**Add machines.** Any other Linux box with Docker can run chats for the server:

```sh
export SB_ADDR=https://atlas.your-tailnet.ts.net
swbctl setup machine orion --name orion     # adds it on the server, then sets it up over SSH
```

Chats then spread to whichever machine has room. Check the server from anywhere on the mesh with `curl https://<server>.<tailnet>.ts.net/api/v1/health`.

**A first project** from the terminal:

```sh
swbctl provider add myserver http://localhost:8000/v1        # or: provider add <name> --kind anthropic|openai|google|openrouter
swbctl models --test <model-id>                              # checks tool calling and vision
swbctl project create myproj --repo api=https://github.com/me/api.git
swbctl send <main-chat-id> --wait "Add rate limiting to the API, with tests"
swbctl watch <project-id>                                    # live activity
```

A key is asked for without echo on a terminal, or read from stdin with `--key-stdin`, so it stays out of your shell history. Then open the same server in the apps: [First project](docs/site/getting-started/first-project.md) · [First chat](docs/site/getting-started/first-chat.md).

## Clients

All clients use the same REST + live-events API, so a chat started on one is on all of them. Point each at the server's address from the network table (on the phone, with your mesh's VPN app on).

| | |
|---|---|
| **[Desktop app](https://github.com/Sh1d0w/switchboard)** | Qt 6, for Arch Linux and [Omarchy](https://omarchy.org). Chats, the Dashboard, reviews, canvases, memory, skills and settings. On first launch it sets the server up for you, on this computer or over SSH, with the `swbctl` release it pins. |
| **[Android app](https://github.com/Sh1d0w/switchboard-android)** | The same chats, Dashboard, inbox, memory and settings, with notifications when an agent needs you and answers by voice. |
| **`swbctl`** | This repository: the setup, the server, pool machines, and every command above. |

What every client may rely on is the [client contract](docs/site/reference/client-contract.md); [versions and compatibility](docs/site/reference/versions.md) say how a client and a server tell whether they can talk.

## Commands

`swbctl` talks to the server at `SB_ADDR` (default `http://127.0.0.1:7777`). With no command, on a terminal, it opens the setup wizard, or the home menu once a server is known. `swbctl help` lists every command with its main flags, and `swbctl <command> -h` prints that command's part of it (`setup`, `serve`, `restore`, `backup-reset`, `network check` and `machine serve|check|uninstall` print all of their flags); the [swbctl reference](docs/site/reference/swbctl.md) explains them.

| | |
|---|---|
| **Setting up** | `setup` · `setup server <ssh-target>` · `setup server --here` · `setup machine <ssh-target>` |
| **Chats and agents** | `chat new` · `send` · `chats` · `log` · `watch` · `stop` · `compact` · `clear` · `model` · `effort` · `rm` · `end-consult` · `inbox` · `answer` · `approve` · `deny` |
| **Projects** | `project create` · `set` · `list` · `show` · `secret` · `build` · `cache-clear` · `rm` · `mcp` |
| **Models** | `provider add` · `enable` · `list` · `rm` · `models` · `advisor` |
| **Memory, skills, artifacts** | `memory` · `memory tidy` · `memory revert` · `skills` · `skill save` · `rm` · `import` · `file` · `artifacts` · `artifact` |
| **Automations** | `automation add` · `list` · `set` · `pause` · `resume` · `run` · `rm` · `runs` · `preview` |
| **Connected tools** | `mcp list` · `catalog` · `add` · `connect` · `disconnect` · `rm` · `tools` |
| **Machines** | `machine add` · `list` · `drain` · `resume` · `rm`; on the machine itself: `machine serve` · `check` · `uninstall` |
| **The server** | `serve` · `restore` · `backup-reset` · `network` · `network check` |
| **Releases and updates** | `server update` · `self-update` · `release fetch` · `release verify` · `release sign` |
| **swbctl** | `version` · `version --json` · `version --compare A B` · `help` |

Exit codes: 0 done, 1 failed, 2 a usage error or a missing answer, 3 removed from the pool (`machine serve`), 10 needs sudo (setup), 130 interrupted.

## How it works

```mermaid
flowchart LR
    subgraph you["Your devices"]
        D["Desktop app"]
        A["Android app"]
        C["swbctl"]
    end
    subgraph server["swbctl serve · your server"]
        API["REST + live events"]
        GW["Model gateway<br/>(adds the keys)"]
        EG["Egress proxy<br/>(network policy)"]
        DB[("SQLite<br/>projects, chats,<br/>memory, artifacts")]
    end
    subgraph pool["Machines"]
        K1["Chat container<br/>coordinator"]
        K2["Chat container<br/>agent · branch A"]
        K3["Chat container<br/>agent · branch B"]
    end
    M["Models<br/>local or hosted"]
    you -- "private mesh" --> API
    API --- DB
    K1 & K2 & K3 -- "unix sockets only" --> GW & EG
    GW --> M
```

- **The server, `swbctl serve`** (Go), holds projects, chats, memory, keys and the image registry. It's the only thing your devices talk to.
- **Every chat is a container** started with `--network none`, on its own git branch, running [OpenCode](https://opencode.ai) under Switchboard's runner. It reaches the model, the web and its tools only through the server's sockets.
- **Machines** pull the project's image from the server and run chats. The server decides where each chat runs and keeps it there.
- **Clients** use one REST + SSE API: the Qt 6 [desktop app](https://github.com/Sh1d0w/switchboard), the [Android app](https://github.com/Sh1d0w/switchboard-android) and `swbctl`.

<details>
<summary><b>Repository layout</b></summary>

<br>

| Path | What's there |
|---|---|
| `cmd/swbctl`, `internal/cli`, `internal/daemon` | the one binary: the server (`swbctl serve`), a pool machine (`swbctl machine serve`) and the CLI |
| `internal/core`, `internal/store`, `internal/api` | the Go control plane |
| `internal/core/prompts/` | the instructions every coordinator and agent gets |
| `internal/machine` | a pool machine: it runs chats for its control plane and follows its build |
| `internal/setup`, `internal/ui` | `swbctl setup` (the engine, and its terminal, plain and JSON views); `setup-host.sh` runs on the computer being set up |
| `internal/release` | versions, signed manifests, downloads and self-replacement |
| `runner/` | what runs inside every chat container (no npm dependencies) |
| `images/base/` | the base image; each project adds its own bootstrap layer |
| `scripts/` | the build version (`version.sh`), the next release (`next-version.sh`), end-to-end smoke tests |
| `.github/workflows/` | CI and the release (by hand: Actions → Release) |
| `docs/site/` | the documentation: concepts, how-tos, the API, the client contract and the [feature inventory](docs/site/reference/features.md) for every client |

</details>

## Build from source

Requirements: Go (the version in [`go.mod`](go.mod)), git with the full history and tags (the version comes from them), Docker with buildx to run the server.

```sh
git clone https://github.com/Sh1d0w/switchboard-core && cd switchboard-core
make build       # bin/swbctl, stamped with its version (make version prints it)
make start       # run `swbctl serve` in the background on 127.0.0.1:7777; make stop, status, logs
make dist ARCH=arm64                                       # dist/swbctl-linux-arm64, static, as a release builds it
swbctl setup server box --binary dist/swbctl-linux-arm64   # a development build sets up another CPU with it
```

`make help` lists everything. To reach a development server from other devices: `tailscale serve --bg 7777`, then `make restart PUBLIC_URL=https://<machine>.<tailnet>.ts.net`.

**Tests.** `make test` runs `go vet` (also with `-tags notui`), `go test ./...` and the scripts' tests; CI runs them too, with shellcheck and the setup tests under dash, busybox ash and bash. `scripts/smoke.sh [endpoint]` checks a whole install end to end against a real model, and [docs/TESTING.md](docs/TESTING.md) walks through it by hand.

**Releases** are cut only by the Release workflow (Actions → Release), which picks the version from the conventional-commit subjects, builds both CPUs, signs the manifest and publishes it. How releases are cut, signed and rotated: [docs/RELEASING.md](docs/RELEASING.md).

## Documentation

| | |
|---|---|
| **Start here** | [What is Switchboard?](docs/site/getting-started/what-is-switchboard.md) · [Install](docs/site/getting-started/install.md) · [First project](docs/site/getting-started/first-project.md) · [First chat](docs/site/getting-started/first-chat.md) |
| **Concepts** | [Projects and agents](docs/site/concepts/projects-and-agents.md) · [Memory](docs/site/concepts/memory.md) · [Dashboard](docs/site/concepts/dashboard.md) · [Done, archive and retention](docs/site/concepts/done-archive-retention.md) |
| **Reference** | [swbctl](docs/site/reference/swbctl.md) · [REST API](docs/site/reference/rest-api.md) · [Client contract](docs/site/reference/client-contract.md) · [Versions and compatibility](docs/site/reference/versions.md) · [Setup protocol](docs/site/reference/setup-protocol.md) · [Feature inventory](docs/site/reference/features.md) · [Agent tools](docs/site/reference/agent-tools.md) |
| **Operations** | [Networks](docs/site/how-to/networks.md) · [Update](docs/site/how-to/update.md) · [Backups and recovery](docs/disaster-recovery.md) · [Testing by hand](docs/TESTING.md) · [Build notes and known gaps](docs/STATUS.md) |
| **Contributing** | [Agent and contributor rules](AGENTS.md) · [Keeping the docs current](docs/site/contributing/docs.md) · [Dependencies](docs/site/contributing/dependencies.md) · [Releasing](docs/RELEASING.md) |

## License

Switchboard is released under the [MIT License](LICENSE).

<div align="center">

<br>

**If Switchboard saves you a few hours, a ⭐ helps others find it,<br>and [sponsoring](https://github.com/sponsors/Sh1d0w) keeps it going.**

</div>
