---
title: Glossary
description: The words Switchboard uses, in one place.
sidebar_position: 8
tags: [reference, glossary]
---

# Glossary

- **Accept**: The coordinator's `switchboard_accept(chat)`: fast-forward the project base `sb/main` to
  the commits an agent's report was made at. See [Branches](concepts/branches-and-base.md).

- **ACP**: Agent Client Protocol, how the runner drives OpenCode inside the container.

- **Agent**: A chat another agent started with `switchboard_spawn_agent` (API kind `sub`), with its own
  container and branch.

- **Approval**: A card asking you to allow one action: a push or pull request of an exact commit, a
  command or edit (ask mode), an agent saving a skill or proposing an automation, or a call to
  a connected tool set to Ask. Shown in the chat and under **Needs you**.

- **Archive**: Where finished chats go. Archived chats can be brought back with a message; their disk is
  freed after 10 minutes.

- **Artifact**: A versioned document (markdown, plan, mermaid, HTML, code) that agents and you edit, shown
  in the Artifacts view (the list beside the one picked). See [Artifacts](concepts/artifacts.md).

- **Ask mode**: A project setting (**Commands and edits → Ask me first**) that puts every command and file
  edit behind your approval.

- **Attachment**: A file you send with a message, or a file an agent shows you with `switchboard_attach`.

- **Base image**: `switchboard/base`, the Debian image every chat image is built from.

- **Blob**: A stored file (attachment, image), addressed by its SHA-256 hash: `/api/v1/blobs/{sha}`.

- **Bootstrap script**: A project's install script, run once as root to build the project image.

- **Chat**: One conversation with one agent, in its own container. Called a **thread** in the API.

- **Connected tool**: A tool on an outside service (Jira, Linear, GitHub…) that agents call
  through a remote **MCP server**: one for every project (added in Settings, on everywhere or
  only where a project switches it on) or one project's own (added in its settings). Each tool
  is Allow, Ask or Off per project. See [Connected tools](concepts/connected-tools.md).

- **Control plane**: `swbctl serve`, the server that holds all state and runs the agents. Also "the server".

- **Coordinator**: A project's main chat (API kind `orchestrator`). It plans and delegates and has no
  checkout of its own. Also "orchestrator" or "lead".

- **Compaction**: The agent summarising its conversation as it nears the model's context limit.

- **Dock**: The row of pills under a chat's header: Changes (not in the coordinator), Pull
  request(s), Artifacts, Memory, Skills and Tools (the project's connected tools), each with
  its state. On the desktop a pill opens its view large over the window (not in a side panel);
  Tools lists the connected tools under itself. Narrow, beside the plan's pill, the project's
  pills leave it for the header's **•••** menu (desktop).

- **Overview panel**: The static column at the right of a project's coordinator chat: what
  needs you, its agents, their open pull requests and the project's latest artifacts. Only the
  coordinator has it. See [The Overview panel](concepts/projects-and-agents.md#the-overview-panel).

- **Done (mark done)**: Saying a job is finished: the chat and its finished agents are archived and their disk is
  freed at once.

- **Egress proxy**: The HTTP(S) proxy (`egress.sock`) through which a container reaches the internet,
  enforcing the network policy.

- **Gateway**: The model gateway (`gw.sock`): forwards a chat's model calls and adds the API key on the
  host.

- **Grant**: Permission to push or open a PR, carried by your own message (the **Allow** chips or
  `--allow`). It lasts one turn, two hours at most.

- **Hand-off brief**: The recent conversation given to an agent when its chat switches model or machine.

- **Image registry**: The store of the base image that the server serves itself (in `<data>/registry`). The base is
  built once, on the control plane, and machines pull it from there by digest; only the layers a machine lacks travel.
  Each machine builds the projects' images on it. See
  [Containers](concepts/containers.md#built-on-the-machine-that-runs-it).

- **Integrator**: An agent that merges other agents' branches, runs the tests, and (with permission) pushes
  or opens the PR.

- **Lean**: How the coordinator runs: the plain base image, no repositories, no checkout, no start
  hook.

- **Machine**: A Linux computer with Docker in the pool that runs chats. **This machine** is the control
  plane's own.

- **Machine token**: The `sbm_…` token a pool machine uses on `/machine/v1/`.

- **MCP server**: A server that offers tools to AI agents over the Model Context Protocol. In
  Switchboard, "MCP server" means a **remote** one you add in Settings → Connections →
  Connected tools; the control plane is its client and keeps the sign-in. (Each agent also
  reaches Switchboard's own tools through a local MCP server called `switchboard`.)

- **Memory**: The project's markdown files (`RULES.md`, `MEMORY.md`, `notes/`, `work/`, `archive/`) on the control plane, shared by all
  chats and models. See [Project memory](concepts/memory.md).

- **Mirror**: The project's shared copy of a repository (`origin` in chats), where chats publish their
  branches.

- **Needs you**: The inbox of approvals and questions waiting for you (Ctrl+I).

- **OpenCode**: The open-source agent harness inside every chat container.

- **Plain chat**: A chat you start yourself (API kind `chat`) that works in its own checkout.

- **Project base (`sb/main`)**: The branch in each mirror holding the work accepted so far; the coordinator's agents
  start from it.

- **Publish**: The runner pushing a chat's committed branch to the mirror after every turn.

- **Relay**: A copy of what you tell an agent, given to the coordinator with its next turn (never with a grant, and it doesn't wake it).

- **Report**: An agent's final `switchboard_report` to its parent.

- **Retention**: The setting that deletes archived chats after a number of days (off by default).

- **Runner**: Switchboard's code inside each container (`sb-runner`): drives OpenCode, serves
  Switchboard's tools, publishes branches.

- **Skill**: Ready-made instructions for a kind of task, run with `/name` or loaded by agents. See
  [Skills](concepts/skills.md).

- **Start hook**: A script run in each chat's container before the agent starts, with Start secrets.

- **Sweep**: The background job (every 10 minutes) that frees finished chats' disk, applies retention
  and guards the project bases.

- **Tidy transcript**: The default chat view, folding the agent's steps into one line; the opposite of the
  **debug view**.

- **Todo list / plan**: The agent's live checklist, shown in the plan ribbon above the composer.

- **Upstream**: The read-only host copy of a repository's real remote (GitHub/GitLab), the `upstream`
  remote in chats.

- **Workspace**: A chat's `/work` directory, with its own clone of each repository.
