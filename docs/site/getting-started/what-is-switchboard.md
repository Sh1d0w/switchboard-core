---
title: What is Switchboard?
description: The pieces of Switchboard, what each one does, and the ideas behind it.
sidebar_position: 1
tags: [getting-started, overview, architecture]
---

# What is Switchboard?

Switchboard runs AI coding agents for you, on machines you own. You talk to agents in a
desktop app (or from the terminal with `swbctl`). The agents work in isolated containers,
each on its own Git branch, and Switchboard keeps everything that matters: the
conversation, the project's memory, documents the agents write, and what they changed.

## The pieces

| Piece | What it is | Where it runs |
|---|---|---|
| **The control plane** (also "the server"), `swbctl serve` | A Go program that holds your projects, chats, API keys, memory and settings, and starts the agents. Switchboard is one binary, `swbctl`: the server, a pool machine (`swbctl machine serve`) and the command-line client. | An always-on Linux box, or your own computer |
| **Machines** | Linux computers with Docker that run chat containers. The control plane's own computer is the first ("This machine"). | Your tailnet or mesh |
| **Chat containers** | One Docker container per chat, with the agent harness (OpenCode) and Switchboard's runner inside. | On a machine |
| **The desktop app** | A Qt/QML app for Omarchy/Arch. A client only: it shows what the server holds. | Your computer |
| **`swbctl`** | The same binary as a command-line client for the same API. | Anywhere that reaches the server |

<!-- source: internal/daemon/serve.go; README.md "How it fits together"; images/base/Dockerfile -->

```mermaid
flowchart TB
  subgraph you[Your devices]
    app[Desktop app]
    cli[swbctl]
  end
  subgraph cp[Control plane: swbctl serve on 127.0.0.1:7777]
    api[REST API + SSE event stream]
    store[(SQLite: projects, chats, events, mailbox, artifacts)]
    mem[projects/ID/memory: markdown + git]
    gw[Model gateway]
    eg[Egress proxy]
  end
  subgraph m[A machine]
    subgraph ct[Chat container, --network none]
      runner[sb-runner] --- oc[OpenCode]
    end
  end
  app & cli -- "tailscale serve or a mesh listener (mesh only)" --> api
  runner -- gw.sock --> gw
  runner -- ctl.sock --> api
  runner -- egress.sock --> eg
  gw --> llm[Model endpoints]
  eg --> net[Public internet, per policy]
```
<!-- source: README.md "How it fits together"; internal/core/net.go:21-25; internal/core/runtime.go:445-470 -->

A chat container has no network at all. It talks to the outside through three unix sockets
in a per-chat folder:

- `gw.sock`, the model gateway. It forwards only inference and model-list calls for the
  chat's provider, drops any credentials the container sent and adds the real API key. Keys
  never enter a container.
- `ctl.sock`, the runner's control channel: work to do, events back, and Switchboard's tools.
- `egress.sock`, an HTTP(S) proxy that enforces the project's network policy and always
  refuses private, LAN, loopback, tailnet and mesh addresses.

<!-- source: internal/core/net.go:21-25; internal/core/kinds.go:41-91; docs/STATUS.md "Decisions taken during the build" -->

## The ideas behind it

**Own the state, rent the loop.** Switchboard keeps the transcript, memory, artifacts, todos
and approvals. The agent harness inside the container (OpenCode) is an engine you can point
at any model. That's why you can switch a chat's model and keep going.

**One server, thin clients.** All logic lives in the always-on control plane. Apps are views
over one event stream, so work keeps going when your laptop sleeps, and every device shows
the same state.

**The container is the sandbox.** Inside it, agents work freely. What leaves it is guarded:
started agents push only their own work, as a draft pull request, and any other push needs your
permission; the network follows your policy; secrets are scoped.

**No accounts, no tokens.** The server listens on `127.0.0.1` and is reachable from other
devices over your private mesh only: `tailscale serve` on your tailnet, or a listener bound to
your Headscale, WireGuard, NetBird, ZeroTier or Nebula interface (or an SSH tunnel). Anything
that can reach it may use it, so reaching it is the security boundary. See
[Choose the server's network](../how-to/networks.md) and
[Security model](../concepts/security-model.md).

<!-- source: internal/daemon/serve.go; docs/plan.html summary; internal/api (HostGuard) -->

## How work flows

1. You open a project. Its **coordinator** (the project's main chat) starts in a second or
   so: it has no checkout, so it's always quick to answer.
2. You ask for something. The coordinator writes a plan as a todo list and starts
   **agents**, each with its own container and branch `sb/<agent id>`.
3. Agents do the work, commit, and **report** back. You can open any agent's chat and talk
   to it directly.
4. When the work is verified and you want it kept, the coordinator **accepts** it: the
   project's base branch `sb/main` moves to it, and the next agents start from there.
5. If you allowed it in your message, an agent **pushes** and opens a **pull request**.
6. When you confirm the job is finished, the agents are **marked done** and their disk is
   freed. Transcripts and branches stay.

Read [Projects, the coordinator and agents](../concepts/projects-and-agents.md) next, or
jump to [installing](install.md).
