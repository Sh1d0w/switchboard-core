---
title: Switchboard
description: A self-hosted platform for AI coding agents that run in containers on your own machines, with any model.
sidebar_position: 1
tags: [overview]
---

# Switchboard

Switchboard is a self-hosted platform for AI coding agents. You chat with agents on any
model, local or hosted. Every chat runs in its own Docker container with its own Git branch.
Each project has a coordinator that hands work to agents running in parallel, and
projects keep memory, artifacts and todos that survive switching models.

Everything runs on machines you own, reachable only on your private mesh (Tailscale, Headscale, WireGuard and friends) or this computer.

```mermaid
flowchart LR
  subgraph clients[Your devices]
    app[Desktop app]
    cli[swbctl]
  end
  subgraph plane[swbctl serve: the control plane]
    db[(SQLite: projects, chats, events, artifacts)]
    mem[Project memory: markdown + git]
    gw[Model gateway: adds API keys]
  end
  subgraph pool[Machines]
    c1[Chat container]
    c2[Agent container]
    c3[Agent container]
  end
  app -- REST + SSE --> plane
  cli -- REST + SSE --> plane
  plane --> c1 & c2 & c3
  gw --> models[Your model server / Anthropic / OpenAI / Google]
```
<!-- source: README.md "How it fits together"; internal/daemon/serve.go; internal/core/runtime.go -->

## What you get

- **Any model.** Your own OpenAI-compatible server, or Anthropic, OpenAI and Google with an
  API key. Switch a chat's model mid-conversation.
- **A coordinator and agents.** Each project's main chat plans and delegates. Agents do the
  code work, each in its own container and branch, and report back.
- **Isolation by default.** Containers have no network of their own. They reach models only
  through a gateway that adds the key, and the internet only through a proxy that enforces
  your policy and always blocks your LAN and mesh.
- **You stay in charge of what leaves.** Started agents open draft pull requests of their own
  branch. Any other push or pull request needs your own message to allow it, or your approval of
  the exact commit.
- **Memory that lasts.** Project rules and facts live on the server as markdown with git
  history, shared by every chat and model.
- **Your machines.** Add Linux machines to a pool; chats spread across them.

## Where to go next

| You want to… | Read |
|---|---|
| Understand what Switchboard is | [What is Switchboard?](getting-started/what-is-switchboard.md) |
| Install it | [Install the server and app](getting-started/install.md) |
| Try it | [Your first project](getting-started/first-project.md), then [your first chat](getting-started/first-chat.md) |
| Learn how it works | [Concepts](concepts/projects-and-agents.md) |
| Do a specific task | [How-to guides](how-to/providers-and-models.md) |
| Look something up | [Reference](reference/keyboard-shortcuts.md) |
| Fix a problem | [Troubleshooting](troubleshooting.md) and the [FAQ](faq.md) |
| Build another client | [Feature inventory](reference/features.md) and [client contract](reference/client-contract.md) |
