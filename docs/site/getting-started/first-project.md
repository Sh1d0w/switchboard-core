---
title: Your first project
description: Add a model, then create a project with a repository, a bootstrap script and a network policy.
sidebar_position: 3
tags: [getting-started, projects]
---

# Your first project

A **project** is one piece of work you come back to: its repositories, the image its chats
run in, its secrets, its memory and its chats. Before you create one, give Switchboard a
model to work with.

## 1. Add a model

Open **Settings → Models** (Ctrl+,) and add a provider:

- **Self-hosted**: any server with an OpenAI-compatible API (vLLM, llama.cpp, Ollama's
  OpenAI endpoint…). Enter a name, its address such as `http://box:8000/v1`, and an optional
  key.
- **Anthropic**, **OpenAI** or **Google**: paste an API key (**Get a key** opens the vendor's
  key page).

Then press **Test** next to a model. For a self-hosted model the test checks tool calling,
vision (with a known-answer image, because some endpoints silently drop images) and
reasoning output. Agents need tool calling: a model marked **no tools** can chat but can't
work.

![Settings → Models with a self-hosted provider and Anthropic](../assets/settings-models.png)

From the terminal:

```sh
swbctl provider add box http://box:8000/v1            # [--key KEY]
swbctl provider add claude --kind anthropic --key sk-ant-...
swbctl models --test <model-id>
```

The server makes the calls, so give an address the **server** can reach, not one that only
works from your laptop. More in [Add providers and models](../how-to/providers-and-models.md).

<!-- source: Sh1d0w/switchboard:src/ModelsPane.qml:17-24,47-157; internal/core/providers.go:78-82; internal/cli -->

## 2. Create the project

Press **+** beside *Projects* in the sidebar.

![Project settings: name, repositories, bootstrap script, start hook, variables](../assets/project-settings.png)

<!-- screenshot needed: the New project dialog (sections on the left, General open); project-settings.png shows the old single-column dialog -->

It's a dialog laid out like Settings, with its sections on the left. The first one, **General**, is all
you need to start: only the name is required, and the rest can wait until later (Ctrl+P → Project settings opens
the same dialog for an existing project).

| Section | Field | What it does |
|---|---|---|
| General | **Name** | The project's name. |
| General | **Repositories** | Each chat gets its own copy under `/work/<name>`, on its own branch. Add one by URL, or pick from GitHub or GitLab once you've [connected them](../how-to/connect-git-hosts.md). Leave it empty for a fresh repository named after the project. Put no credentials in URLs: connect the host instead. |
| Image | **Bootstrap script** | Runs once, as root, to build this project's image (for example `apt-get install -y golang-go`). Every chat reuses the image until the script changes. See [Write a bootstrap script](../how-to/bootstrap-script.md). |
| Environment | **Start hook** | Optional quick steps for each chat before the agent starts, such as fetching dependencies. |
| Environment | **Variables** | `KEY=VALUE` lines every chat gets. |
| Environment | **Secrets** | Once the project exists: write-only values, masked in every transcript, with a scope: **Chat** (the agent can read it), **Start** (only the start hook), **Build** (only the bootstrap). |
| Models | **Default model** | The model new chats use, and its reasoning effort. |
| Models | **Agent model** | The model agents start on, and its effort; by default, the model of the chat that starts them. |
| Models | **When rate-limited** | When its provider keeps limiting requests: wait and retry, or switch to another model. |
| Models → Stage agents | **Planner**, **Advisor**, **Tester**, **Reviewer** | A model and an effort for each stage of its agents' work; none by default (see [Stage agents](../concepts/stage-agents.md)). |
| Permissions | **Commands and edits** | **Run freely** (default) or **Ask me first**: every command and file edit waits for your approval. |
| Network & tools | **Network** | **Full internet**, an **Allowlist** with presets, or **No network**. Your LAN and tailnet are always blocked. |
| Network & tools | **Connected tools** | Once the project exists: which [connected tools](../concepts/connected-tools.md) its agents may use. |
| Machines | **Runs on** | Any machine, or only machines with these labels; the machines that fit are listed. |
| Automations | | The project's automations and the next run, with **Open Automations** (see [Automations](../concepts/automations.md)). |

Press **Create project** (or Enter in the name). The project's main chat, its **coordinator**, opens.

<!-- source: Sh1d0w/switchboard:src/ProjectDialog.qml; internal/store/store.go:433-449; internal/core/env.go:242-272 -->

The same from the terminal:

```sh
swbctl project create calc \
  --repo api=https://github.com/you/api.git \
  --bootstrap-file bootstrap.sh \
  --network restricted --allow @go,@github
swbctl project secret <project-id> DATABASE_URL --scope chat   # asks for the value
```

<!-- source: internal/cli -->

## What happens behind the scenes

- Switchboard makes a **mirror** of each repository on the control plane (and a read-only
  **upstream** copy for repositories with a URL). Chats clone from the mirror.
- If you gave a bootstrap script, the control plane builds the project's **image** from the
  base image (Debian 13 with Node 24, Python 3, git, curl, jq, ripgrep, make and g++, plus
  OpenCode). Machines in your pool pull it from there; they don't build it.
  The build log shows in project settings (Image → Show log); **Rebuild** runs the script
  again from scratch.
- The project gets an empty **memory** with two sections, `## Rules` and `## Facts`.

<!-- source: internal/core/env.go:342-393,514; internal/core/images.go; internal/core/imageshare.go; images/base/Dockerfile -->

Next: [your first chat](first-chat.md).
