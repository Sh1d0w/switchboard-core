---
title: Containers and the lean coordinator
description: What runs in a chat's container, what it can reach, how long it lives, and why the coordinator's is different.
sidebar_position: 3
tags: [concepts, containers, security]
---

# Containers and the lean coordinator

Every chat runs in its own Docker container. Inside it, the agent works freely: it can
install packages, run builds and tests, and break things. The container is the sandbox;
what leaves it is guarded.

## Images

- **The base image** `switchboard/base:<hash>` is built from `images/base/Dockerfile`:
  `node:24.22.3-trixie-slim` (Debian 13, Node 24.22.3), pinned by digest, with git,
  ca-certificates, curl, ripgrep, procps, less, jq, unzip, xz-utils, Python 3, make and g++,
  Switchboard's renderer (Chrome for Testing's `chrome-headless-shell`, off `PATH`, for graphics,
  motion videos and HTML to PDF, offline; web pages open in the chat's browser, beside the
  container), media and X tools for screenshots, fonts, the document tools (LibreOffice without
  its UI, poppler, qpdf, python-docx, python-pptx, pypdf), plus a pinned OpenCode (2.6.7, from its GitHub release, checked against
  its SHA256SUMS; only its binary: the x64 "baseline" build on x86-64, which runs on every x86-64 CPU, and arm64 on
  arm64) and a pinned GitHub CLI (gh 2.107.0, from its GitHub release, checked against the release's checksums file;
  only its binary). The apt packages are in four layers: media, X and the renderer's libraries first, the everyday
  tools second, the fonts third, the document tools last (396 MB of the size below, and python-pptx's 3 MB in a layer after them). It's
  about 3.1 GB unpacked and about 1.6 GB compressed (measured 2026-12-15). Its tag is a hash of the Dockerfile, so
  changing it makes a new base. The server builds it in the background when it starts.
- **A project image** `switchboard/p-<project>:<hash>` is the base plus the project's
  bootstrap script, run once as root. Its tag is a hash of the base image, the script, the
  names of the build secrets and the image's mark (below), so an unchanged project reuses its
  image. Older images of the same project are removed after a newer build.

The runner (Switchboard's code inside the container) is mounted read-only, not baked in, so
it updates without rebuilding images.

<!-- source: images/base/Dockerfile; internal/core/images.go:15-159; internal/core/env.go:97-123; internal/daemon/serve.go -->

### Built on the machine that runs it

The **base image** is built once, on the control plane, and shared: the control plane puts
it in its own **image registry**, and a machine pulls it from there by digest (Docker fetches
only the layers it lacks; the base comes once per Switchboard version). A **project's image**
is built on each machine from that base, with the project's bootstrap script, so a slow
`apt-get` or a large toolchain never runs on the control plane for chats that live elsewhere.

- A machine that already has the project's current image starts its chats at once. A second
  chat of the same project on the same machine starts in seconds.
- **Saving a script builds it once, on one machine**, to check it: one that ran the project
  before, else the pool machine with the most room. Its log streams to the project's settings as it
  runs, and the settings then say where and how long it took ("Built on GMKtec M3 · 2 min").
  **Rebuild** and a changed build secret do the same.
- **Machines that ran the project before build its new image ahead** (once it changed), one
  build at a time on a machine, so their next chat doesn't wait for it. A machine that's
  offline builds it when it's back, or at its next chat's start.
- **No machine online:** the script is saved, and the settings say it isn't built yet because
  no machine is online; it's built as soon as one is.
- While a chat starts, it shows where it is: the header's pill says the state, and its tooltip
  (desktop) or tap (Android) names the step ("Downloading image 3/7", "Building image"…), and
  once the start lasts, a card under the transcript lists
  each step with its time: the start sent to the machine, the repositories, the base image's
  download (layer by layer), the project image's build, the workspace, the agent. The first
  start after a Switchboard update or a new bootstrap script on a machine that hasn't built
  it ahead builds the project's image there, so it can take a few minutes; the card says so.
- A machine keeps only the project images it uses: after a build, its older images of that
  project go.
- **Build secrets go to the machine that builds**, only for the build (BuildKit secrets,
  never in a layer or the build log; the log is masked as well). Start and Chat secrets go to
  the machine that runs the chat, as before.
- Whether an image is current is told by a mark the control plane makes from the build
  secrets' values and the Rebuild count (an HMAC with a key only the server has, never a
  plain hash of a value): a changed value or Rebuild makes a new image everywhere.
- **Exception:** a machine with another kind of CPU than the server (say, an arm64 server and
  an x86-64 machine) can't use the server's base image. It builds its base and project images
  itself, at a chat's start.

The registry is part of the server (`swbctl serve`) itself; its data is in `<data>/registry`.
Machines read it with their machine token, the base image only. Only the control plane pushes
to it. A chat on the control plane itself (this computer) uses an image built here, as
before. See [Security model → Pool machines](security-model.md#pool-machines).

<!-- source: internal/core/workerbuilds.go (BuildProjectImage, buildMachine, prewarm, imageMarkOf); internal/core/imageshare.go (publishBase, shareBase, buildMark, currentImage); internal/machine/images.go (projectImage, build); internal/core/registry.go -->

### When a project's image changes

Every chat container is labelled with the image it runs (`switchboard.image`). When a
project's image is built again (a new bootstrap script, **Rebuild**, a new base image after
an update):

- chats already running keep running;
- an idle chat on the older image is restarted on the new one when it's next given work (a
  message), before the message is handed over, as for an older runner. The agent's session
  carries on;
- a chat in the middle of a turn is never interrupted;
- a build that fails changes nothing: the project keeps its last good image and no chat
  restarts.

Containers from before this label existed are restarted once, on their next message.
After the update that moved project builds to the machines, a chat on a pool machine (with
the server's kind of CPU) is restarted once the same way, on an image its machine built.

<!-- source: internal/core/imageshare.go (shareBase, currentImage, machineSharesImages, staleImage); internal/core/registry.go; internal/core/runnerrenew.go (renewRunner); internal/machine/images.go (chatImage, projectImage, pullImage) -->

## Inside a chat's container

| Mount | What | Access |
|---|---|---|
| `/work` | The workspace: one clone per repository, `/work/<repo>`, plus `/work/.attachments` for files you send and `/work/.scratch` for the agent's throwaway output | read-write |
| `/home/sb` | The chat's home (`HOME`): tool caches, the agent session | read-write |
| `/home/sb/.config/opencode` | The agent's config and role prompt with memory, written by the host (the chat's host-only `cfg` folder) | read-only |
| `/sb/cfg` | Host-written config, including the start hook | read-only |
| `/sb/sock` | The three sockets: `gw.sock`, `ctl.sock`, `egress.sock` | read-only (sockets still connect) |
| `/sb/runner` | The runner | read-only |
| `/sb/memory` | The project's memory files | read-only |
| `/sb/repos/<repo>.git` | Each of the chat's repositories' mirror (`origin`), mounted one by one | read-write |
| `/sb/upstream/<repo>.git` | Each of the chat's repositories' upstream copy (`upstream`), mounted one by one — never the directory: a repository that left the project has its copy deleted with the removal, and a whole-directory mount would keep showing it. A chat started after the removal has no mount for it; one that was already running loses the files under its mount | read-only |
| `/sb/secrets` | Start-only secrets, removed by the host once the start hook has read them, before the agent runs | read-only |
| `/etc/machine-id` | One id per machine, shared by its chats (so per-machine licences such as Unity's see one machine) | read-only |
| `/work/opencode.json(c)`, `/work/.opencode`, `/work/AGENTS.md`, `/work/CLAUDE.md`, `/work/CONTEXT.md`, `~/.opencode`, `~/.claude/skills`, `~/.claude/CLAUDE.md`, `~/.agents/skills` | Empty read-only **stand-ins** over every place OpenCode would read config, commands, skills or instructions from | read-only |

Why the stand-ins: OpenCode reads configuration from the workspace and the home, which the
agent can write. A planted `opencode.json` could turn ask mode into allow or add commands and
skills from the agent's next start. Covering those paths read-only means only Switchboard's
configuration counts. (Your repositories' own `AGENTS.md` files are untouched: they're the
project's convention.)

The directories holding them (`~/.config`, `~/.claude`, `~/.agents`) are mount points too
(the same folders of the chat's home, still writable), so the agent can't move one away and
put a config of its own in its place. And before every start of OpenCode the runner checks
that each config path is still the very file or folder Switchboard mounted there (by device
and inode, from a list in `/sb/cfg/mounts.json`); if one isn't, OpenCode isn't started and
the chat shows why. Stop the chat and send it a message to start it in a fresh container.

A mount's source is a folder on the host, and Docker follows a link there when it mounts it.
The sources a chat's container mounts read-write from places agents write (the home's
`~/.config`, `~/.claude` and `~/.agents`, and each mirror) are made real folders by the host
just before the start, with the chat's previous container already removed, and no container
ever mounts the mirrors' parent folder read-write (so no agent can put a link in place of a
mirror for the next chat to mount). Right after the start, the host checks that the container
sees those very folders there (device and inode); if not, the container is removed and the
chat shows why.

<!-- source: internal/core/runtime.go:892-907 (containerArgs: the per-repository mirror and upstream mounts); internal/core/shadow.go (shadowMounts, homeParents, shadowArgs, configMounts); runner/mounts.ts (checkConfigMounts); internal/core/runtime.go:408-438 (HostIdentity) -->

The container runs with:

- `--network none`: no network interface at all. Models are reached through `gw.sock`, the
  internet (per your policy) through `egress.sock`, and Switchboard through `ctl.sock`.
- not root: your user's uid and gid, or, where the server or machine agent runs as root,
  the `sb-chat` system user's (no login, no home, no sudo, its own group), which it makes at
  start with `useradd` when it isn't there (tried three times: the account files may be
  locked); plus `--cap-drop ALL`, `no-new-privileges`, and `--init`. The one exception is
  below: a root install where that user can't be made. The chat's workspace and home, and the project's repository copies and package
  caches, belong to that user; what it only reads (config, memory, upstream copies) is
  opened to it, inside Switchboard's own private (0700) data folder. Each container is
  labelled with its user (`switchboard.user`).

  After the update, a root install's older chats keep running as root until they stop: a
  project's files are handed to `sb-chat` (once; a `.owner` marker beside each folder
  records it) at the first start of one of its chats when none of the project's older
  containers runs any more, and until then its new chats run as root too, so a busy older
  chat never finds its files taken away (nor a git container of Switchboard's that is
  writing them: the hand-over waits for it). A chat's own workspace and home are handed over
  when it next starts; a chat that starts again while its older container is still up (an
  older runner's, replaced at its next message) has that container removed before the
  project's files change hands. A hand-over cut short is done again at the next start: the
  marker beside the repository copies is written last. Where `sb-chat` can't be made (no
  `useradd`, or it fails), chats run as root, still without capabilities, and the log says
  why; the next start of the server or agent tries again.

  The upstream copies stay the server's own (host git fetches them with your credentials)
  and are only read by chats and by the git containers, which run as the chats' user: git
  there is told it may read a repository of another user's (`safe.directory`), for those
  read-only copies alone.

  As a plain user, an agent can't `apt-get install` in the chat: packages belong in the
  bootstrap script, which runs as root when the image is built (a chat that runs as root
  still has the base image's `APT::Sandbox::User "root"`, so ordinary installs work there);
- limits: 8 GB of memory and 2 GB of swap, 2048 processes, and 4 CPUs (or all of a smaller machine's);
- a place among all chats' work, in `switchboard.slice`, which has
  [one memory ceiling below the computer's memory](../how-to/add-machines.md#the-memory-chats-share),
  and an OOM score of 500: when memory runs out, the kernel ends a chat's process, not the server, the
  machine agent or Docker;
- core dumps off (`--ulimit core=0:-1`): a crash leaves no `core.<pid>` file in `/work`
  to hold the workspace when the chat is done; an agent that wants one runs `ulimit -c unlimited`;
- environment: your project's variables, **Chat** secrets, `HOME=/home/sb`, `SB_THREAD`,
  `SB_KIND`, `SB_BRANCH`, `SB_REPOS`, `OPENCODE_DISABLE_CLAUDE_CODE_SKILLS=1`,
  `OPENCODE_DISABLE_EXTERNAL_SKILLS=1`, and proxy variables pointing at the egress proxy
  (unless the network is off).

<!-- source: internal/core/runtime.go (containerArgs, writeChatFiles); internal/core/chatuser.go (ResolveChatUser, EnsureChatUser, ClaimProject, gitRuns, threadOwner); internal/core/containers.go (projectRunsOther); internal/core/machinesync.go (gitSafeFetchAny) -->

Config files are written by the host into a host-only folder and mounted read-only. Why:
the agent can write its home, and a link it left there must not lead the host to write
somewhere else.

<!-- source: internal/core/runtime.go:490-497; docs/STATUS.md "Agent config files are written to a host-only cfg/ directory" -->

## The start hook

If the project has a start hook, the runner runs it with `bash` in `/work` before the agent
starts, and shows its result in the chat. It's built to be safe even though the workspace
is agent-written:

- it sees the **Start** secrets as variables; they're deleted before the agent runs, whether
  or not there is a hook;
- its `PATH` leaves out directories the agent can write (`/home`, `/work`, `/tmp`, `/sb`), so
  a planted shim can't capture those secrets;
- it gets a fresh, empty `HOME`, so tools don't read settings the agent left (`~/.npmrc`,
  `~/.gitconfig`). `$SB_HOME` is the chat's home, for files the agent should have.

Keep hooks to what they need: a hook that runs tools in `/work` still reads config files an
agent could have left there.

<!-- source: runner/main.ts:231-266; docs/STATUS.md "Worth knowing" -->

## The lean coordinator

A project's coordinator runs **lean**:

- the plain base image (no project build, no start hook, no Start or Build secrets);
- no repositories mounted, no checkout, no branch, nothing fetched before it starts or
  before its turns;
- `/work` is just a scratch folder (files it attaches must be there).

Its container is up in under a second; OpenCode then takes about 9 seconds to be ready, so
Switchboard starts it when an app opens the project, ahead of your first message.

<!-- source: internal/core/runtime.go:341-362,670-685; internal/core/prompts/workspace-lean.md; internal/core/tools.go:448-465 -->

Why lean? A coordinator with its own checkout used to be slow to start (5–20 seconds for the
image and clone) and tempted to do the work itself. Without one, it stays quick and
delegates, and the project's progress lives in `sb/main`, not in one chat's branch.

<!-- source: docs/STATUS.md "The orchestrator is lean" -->

## Docker for agents

A chat's container has no Docker of the machine's: the agent's `docker` commands go to a
small VM of the chat's own, started by the first one, which shares `/work` and reaches the
network only through the chat's egress proxy. It stops 10 minutes after the last command
(with no container running) or when the chat stops, and its disk (images, volumes) is kept
until the chat is done. See [Docker for agents](../how-to/docker-for-agents.md).

<!-- source: internal/chatvm; internal/core/runtime.go (containerArgs: /sb/docker, DOCKER_HOST) -->

## How long containers live

```mermaid
stateDiagram-v2
  [*] --> starting: first message (or project opened, for the coordinator)
  starting --> running: runner connected
  running --> idle: turn ends
  idle --> running: next message
  idle --> stopped: idle too long
  stopped --> starting: next message (session resumed)
  idle --> freed: archived 10 min, or marked done
  stopped --> freed: archived 10 min, or marked done
  freed --> starting: a message brings it back (fresh workspace from its branch)
```

| Rule | Value |
|---|---|
| A chat container stops after being idle | 30 minutes (`swbctl serve -idle-stop`) |
| An agent that has reported stops after being idle | 2 minutes |
| A chat you stopped (not a coordinator) stops, unless you write to it first | 2 minutes after your Stop, or after its turn ended |
| Lean coordinators kept warm | the 3 most recently used, for up to 2 hours idle (on a machine that takes chats) |
| An idle coordinator holds about | 600 MB |

Stopping a container ends what still runs in it and drops what isn't in the workspace or home
(packages installed in the chat, `/tmp`). It keeps its workspace and home, and the agent session resumes when the
chat starts again. Freeing (after Done or when archived) removes them; see
[Done, archive, retention and deletion](done-archive-retention.md).

Chat containers keep running when the control plane stops or restarts (for example during
an update) and reconnect when it's back. Each is labelled with the runner and the image it
was started with; one adopted after an update that runs an older runner, or an older image,
is restarted with the new one when its chat is next given work while idle, before the message
is handed over.

## Whose container is whose

Several servers and machine agents can share one Docker (a test restore of a backup, a pool
machine on the server's computer). Each labels its containers `switchboard.host` with its
own instance (`local@<instance>`, `machine:<id>@<instance>`) and stops, removes, counts or
reuses only its own. A container labelled the older way (`local`, none, or `machine:<id>`)
is a host's only when its `/work` is that host's workspace of the chat; only then does it
count as running there, or go when its chat was deleted. A machine agent's instance is tied
to its data directory's path, so a copy of the directory elsewhere (a twin agent with the
same machine id) gets its own.

Limitation: two hosts whose data directories have the same path on one Docker (for example
in different mount namespaces) can't tell their older-labelled containers apart. Give each
its own data directory path.

<!-- source: internal/core/containers.go (owns, legacyHost, hostChats); internal/core/cleanup.go (removeStrayContainers); internal/machine/agent.go (hostLabel, pairingInstance) -->

<!-- source: internal/daemon/serve.go; internal/core/runtime.go:781-922 (Reconcile, warmChats, reconcileOne) -->
