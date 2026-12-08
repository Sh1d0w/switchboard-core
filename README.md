<div align="center">

<img src="docs/images/logo.svg" width="72" alt="Switchboard">

# Switchboard

## Your local models. Your machines. Everywhere.

A team of coding agents that runs on hardware you own.<br>
Put open models on your own GPUs next to Claude, GPT and Gemini, keep every project's memory and skills in one place,<br>
and carry on from your desktop, your laptop or your phone.

[![Self-hosted](https://img.shields.io/badge/self--hosted-your_machines-7aa2f7?style=flat-square)](docs/site/getting-started/what-is-switchboard.md)
[![Models](https://img.shields.io/badge/models-local_+_cloud-bb9af7?style=flat-square)](docs/site/how-to/providers-and-models.md)
[![Go](https://img.shields.io/badge/Go-1.26-00ADD8?style=flat-square&logo=go&logoColor=white)](go.mod)
[![Qt 6](https://img.shields.io/badge/desktop-Qt_6-41CD52?style=flat-square&logo=qt&logoColor=white)](clients/desktop)
[![Android](https://img.shields.io/badge/Android-app-3DDC84?style=flat-square&logo=android&logoColor=white)](https://github.com/Sh1d0w/switchboard-android)
[![Sponsor](https://img.shields.io/github/sponsors/Sh1d0w?style=flat-square&logo=githubsponsors&logoColor=white&label=sponsor&color=ea4aaa)](https://github.com/sponsors/Sh1d0w)

[Install](#install) · [Features](#what-you-get) · [The advisor](#small-models-big-help) · [How it works](#how-it-works) · [Docs](docs/site/index.md) · [Android app](https://github.com/Sh1d0w/switchboard-android)

<br>

<img src="docs/images/hero.webp" width="100%" alt="The Switchboard desktop app with a coordinator chat: the user asks to fix slow checkout and a Safari bug, and three agents start, one on Claude Opus, one on a local Qwen and one on Claude Haiku; two report back with draft pull requests. In front, the Android app's Dashboard shows three agents working and one waiting on the user.">

</div>

<br>

> *"Checkout feels slow on mobile, and the coupon field throws on Safari. Fix both, add regression tests, and open PRs for me to review."*
>
> The coordinator starts three agents, each in its own container and on its own branch. One of them runs on a local Qwen. A few minutes later there are two draft PRs (checkout p95 down from 1.8 s to 240 ms, and Safari fixed), a reviewer checking one of them, and one question waiting for you on your phone.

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

## Small models, big help

<img src="docs/images/advisor.webp" width="100%" alt="An agent running qwen3-coder-30b on a gpu-box vLLM: two failed WebKit test runs, then a card 'Consulted the advisor: stuck' with Claude Opus's answer about Safari autofill, then the fix and a passing test run">

Local models handle most coding work well. Where they struggle is getting unstuck. That's what the **advisor** is for: when an agent writes a plan, fails the same way twice or starts going in circles, it asks a stronger model of your choice for a second opinion.

The advisor doesn't just take the agent's word for what went wrong. Switchboard writes up what actually happened, with the commands, the errors and the changes so far, and the advisor answers in a few lines. The answer shows up in the chat as a card.

In the picture, a 30B Qwen on a home GPU can't work out why a coupon field breaks only in Safari. One question to Claude Opus, six seconds later it has the answer, and it fixes the bug, adds a test and opens the PR. You pay frontier prices for a few short questions, and your own hardware does the rest.

## What you get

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

Switchboard has two parts: the **desktop app** on your computer, and the **server** (`swbctl serve`) wherever your projects should live. The app can set the server up for you.

**You need:** Arch Linux or [Omarchy](https://omarchy.org) for the app · a Linux box with systemd for the server (x86-64 or arm64; the setup installs Docker and the rest) · a model: your own OpenAI-compatible endpoint, or an Anthropic, OpenAI, Google or OpenRouter key.

### 1. Install the app

```sh
git clone https://github.com/Sh1d0w/switchboard && cd switchboard
make install     # builds and installs the package: the app, the server and the swbctl CLI
```

Switchboard is now in your app launcher. On first launch it asks **where it should run**: pick one of the two below.

### 2a. On this computer (local)

The quickest way to try it. Your projects live on this machine; only this machine can use it.

1. Install Docker if you don't have it: `sudo pacman -S docker && sudo systemctl enable --now docker`, and add yourself to the `docker` group.
2. In the app choose **On this computer → Start it here**. It runs the packaged server (still `switchboardd` in the desktop package) as a systemd user service on `127.0.0.1:7777`, starting with every login.
3. Add a model, create a project from your repositories, and send your first message.

Want your phone in later? Put the same machine on a mesh (below) and tell the server its address:

```sh
tailscale serve --bg 7777
systemctl --user edit switchboardd    # add: -public-url https://<this-machine>.<tailnet>.ts.net
```

### 2b. On a server, over your mesh (recommended)

An always-on box, so agents keep working while your laptop sleeps, reachable from all your devices and from nothing else. The server has no accounts or passwords: **being on your private mesh is what lets you in**, so it's never exposed to your LAN or the internet.

1. In the app choose **On a server**, pick the **network**, and enter the server's SSH address (`user@host` or a name from your SSH config):

   | Network | What you enter | You connect to |
   |---|---|---|
   | **Tailscale** (default) | nothing more | `https://<server>.<tailnet>.ts.net` |
   | **Headscale** | your Headscale server's `https://` address | `https://<server>.<your domain>` |
   | **Other mesh**: WireGuard, NetBird, ZeroTier, Nebula | the mesh interface on the server (`wg0`, `wt0`, `zt…`, `nebula1`) | `http://<mesh address>:7777` |
   | **SSH tunnel** | nothing more | `http://127.0.0.1:7778` through `ssh -L` |

2. Press **Set it up**. Over SSH, with your own keys, the app installs what's missing (Docker, Tailscale), installs `swbctl` and runs `swbctl serve` as the systemd user service `switchboard`, and makes it reachable on that network only. It asks for your sudo password if it needs one (not kept), and opens the browser if the server must join your tailnet.
3. When it says **All set**, the app connects. Add a model and a project, and you're running.

<details>
<summary><b>Set up the server by hand</b></summary>

<br>

```sh
make server-bundle ARCH=amd64          # or ARCH=arm64
scp dist/switchboard-server-linux-amd64.tar.gz box:
ssh box 'tar xzf switchboard-server-linux-amd64.tar.gz && cd linux-amd64 && ./setup-host.sh server'
#   ./setup-host.sh server headscale https://headscale.example.com
#   ./setup-host.sh server mesh wg0
#   ./setup-host.sh server local                      (SSH tunnel only)
```

Then in the app: **On a server → I already have one running**, and enter its address. The setup refuses a Tailscale Funnel (that would make the server public) and any interface that isn't a private mesh. Details: [Install](docs/site/getting-started/install.md) · [Choose the server's network](docs/site/how-to/networks.md).

</details>

### 3. Add your phone and more machines

- **Phone:** install the [Android app](https://github.com/Sh1d0w/switchboard-android), turn on your mesh's VPN app (Tailscale, WireGuard, …), and enter the server's address from the table above.
- **More machines:** in **Settings → Machines → Add a machine**, give a Linux box with Docker on your mesh. The app sets it up over SSH. Chats then spread to whichever machine has room.

Check the server from anywhere on the mesh with `curl https://<server>.<tailnet>.ts.net/api/v1/health`.

<details>
<summary><b>Run from a checkout, with the CLI</b> (development)</summary>

<br>

Requirements: Go 1.26+, Docker with buildx, and a model endpoint.

```sh
make start      # build bin/swbctl and run `swbctl serve` in the background (127.0.0.1:7777)
make app        # run the desktop app
make stop       # stop the daemon (chat containers keep running and reconnect)
```

Then give it a model, a project and a task:

```sh
./bin/swbctl provider add myserver http://localhost:8000/v1      # or: --kind anthropic|openai|google|openrouter --key KEY
./bin/swbctl models --test <model-id>                            # checks tool calling and vision
./bin/swbctl project create myproj --repo api=https://github.com/me/api.git
./bin/swbctl send <main-chat-id> --wait "Add rate limiting to the API, with tests"
./bin/swbctl watch <project-id>                                  # live activity
```

`make help` lists everything else. `scripts/smoke.sh [endpoint]` checks a whole install end to end against a real model. To reach a development server from other devices: `tailscale serve --bg 7777`, then `make restart PUBLIC_URL=https://<machine>.<tailnet>.ts.net`.

</details>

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
- **Clients** use one REST + SSE API: the Qt 6 desktop app, the [Android app](https://github.com/Sh1d0w/switchboard-android) and `swbctl`.

<details>
<summary><b>Repository layout</b></summary>

<br>

| Path | What's there |
|---|---|
| `cmd/swbctl`, `internal/cli`, `internal/daemon` | the one binary: the server (`swbctl serve`), a pool machine (`swbctl machine serve`) and the CLI |
| `internal/core`, `internal/store`, `internal/api` | the Go control plane |
| `internal/core/prompts/` | the instructions every coordinator and agent gets |
| `runner/` | what runs inside every chat container (no npm dependencies) |
| `images/base/` | the base image; each project adds its own bootstrap layer |
| `clients/desktop/` | the Qt Quick desktop app |
| `docs/site/` | the documentation: concepts, how-tos, API and the [feature inventory](docs/site/reference/features.md) |

</details>

## Documentation

| | |
|---|---|
| **Start here** | [What is Switchboard?](docs/site/getting-started/what-is-switchboard.md) · [Install](docs/site/getting-started/install.md) · [First project](docs/site/getting-started/first-project.md) · [First chat](docs/site/getting-started/first-chat.md) |
| **Concepts** | [Projects and agents](docs/site/concepts/projects-and-agents.md) · [Memory](docs/site/concepts/memory.md) · [Dashboard](docs/site/concepts/dashboard.md) · [Done, archive and retention](docs/site/concepts/done-archive-retention.md) |
| **Reference** | [Feature inventory](docs/site/reference/features.md) · [Agent tools](docs/site/reference/agent-tools.md) · [Client contract](docs/site/reference/client-contract.md) |
| **Operations** | [Networks](docs/site/how-to/networks.md) · [Backups and recovery](docs/disaster-recovery.md) · [Testing by hand](docs/TESTING.md) · [Build notes and known gaps](docs/STATUS.md) |

<div align="center">

<br>

**If Switchboard saves you a few hours, a ⭐ helps others find it,<br>and [sponsoring](https://github.com/Sponsors/Sh1d0w) keeps it going.**

</div>
