---
title: Data Directory
description: Where the control plane, machine agents, the Makefile and the desktop app keep their files, what each path holds, and what to back up.
sidebar_position: 7
tags: [reference, operations]
---

This page maps every file and folder Switchboard keeps on disk. For each path you'll see what it holds, who writes it, whether agents inside chat containers can write it, and whether you need to back it up. The control plane keeps durable state in its **data directory** and short-lived sockets and secrets in its **runtime directory**. Pool machines have their own pair, and the desktop app keeps a few files of its own.

## Where the directories are

| Directory | Default | Fallback | Flag |
|---|---|---|---|
| Control plane data | `$XDG_DATA_HOME/switchboard` | `~/.local/share/switchboard` | `-data` |
| Control plane runtime | `$XDG_RUNTIME_DIR/switchboard` | `/tmp/switchboard-<uid>` (from Go's `os.TempDir`, so `$TMPDIR` if set) | `-run` |
| Machine agent data | `$XDG_DATA_HOME/switchboard-machine` | `~/.local/share/switchboard-machine` | `swbctl machine serve -data` |
| Machine agent runtime | `$XDG_RUNTIME_DIR/sbm` | `/tmp/sbm-<uid>` | `swbctl machine serve -run` |

The runtime directory must be short: a socket path like `<run>/t/<chat id>/egress.sock` has to fit in 100 characters, or the server refuses to start ("pass a shorter --run"). Keep it on a tmpfs such as `/run/user/<uid>`, so start secrets never reach a disk.

On start, both directories must be real directories owned by the user running Switchboard. Switchboard refuses one that is a symlink or belongs to someone else (for example a folder another user made in `/tmp` first), and sets both to mode `0700`.

<!-- source: internal/daemon/serve.go, internal/core/engine.go:66-76, internal/core/engine.go:97-110 -->

## Control plane data directory

```text
~/.local/share/switchboard/            -data
├── switchboard.db                     SQLite database (WAL mode)
├── switchboard.db-wal                 its write-ahead log
├── switchboard.db-shm                 its shared-memory index
├── vault.key                          32-byte key that encrypts credentials in the database
├── instance                           this control plane's id (labels its containers)
├── machine-id                         machine id shared by every chat container here
├── assets/
│   └── <version>/                     runner and image sources of one build
│       ├── runner/                    mounted read-only at /sb/runner
│       ├── images/                    the base image's Dockerfile
│       ├── .complete
│       └── .superseded                set once a newer version takes over
├── blobs/
│   └── <sha256>                       attachments and images, named by content hash
├── projects/
│   └── <project id>/
│       ├── memory/                    project memory: RULES.md, MEMORY.md, notes/, work/, archive/; a git repository
│       ├── skills/                    project skills: one <name>.md each, a git repository
│       ├── repos/
│       │   ├── <name>.git             bare mirror every chat clones and publishes to
│       │   └── <name>.git.damaged-<t> a mirror an earlier version found damaged and set aside
│       ├── upstream/
│       │   └── <name>.git             host-only copy of the real remote
│       ├── stage/
│       │   └── <name>.git             host-only staging repository pushes go from
│       └── removed/
│           └── <name>.git[.damaged-<t>] a removed or replaced mirror, kept out of
│                                      every container's reach until you delete the project
├── threads/
│   └── <chat id>/
│       ├── work/                      the chat's workspace, mounted at /work
│       ├── work-before-lean/          old checkouts of a coordinator that went lean
│       ├── work.lean                  marker: set aside; lists the ones with unsaved work
│       ├── home/                      the agent's home, mounted at /home/sb
│       └── cfg/                       opencode.json, AGENTS.md, start.sh, set-aside,
│                                      .gitignore, shadow/ (read-only stand-ins)
├── build/
│   └── <project id>/                  bootstrap.sh and Dockerfile of the last image build
├── registry/                          the image registry machines pull from
│   ├── blobs/sha256/<hex>             layers, configs and manifests, by digest
│   ├── uploads/<id>                   pushes under way
│   └── repos/sb/base, sb/p-<project>/ each repository's links, manifests and tags
├── releases/<version>/                this release's swbctl for machines on another kind of CPU
├── git-home/                          empty home for git reaching repositories (none of yours)
├── known_hosts                        SSH host keys of repository hosts, trusted on first use
├── tmp/                               scratch space for git bundles, emptied on start
│   └── uploads/                       chunked uploads under way, kept across a restart
└── update/                            the uploaded swbctl during a server update
```

<!-- source: internal/core/engine.go:66-93, internal/core/engine.go:244-252, internal/core/env.go:334-339, internal/core/skills.go:229-232, internal/core/shadow.go:25-31, internal/core/upstream.go:29-34, internal/core/upstream.go:145-147, internal/core/agentcfg.go:29, internal/core/runtime.go:417-439, internal/core/runtime.go:545, internal/core/assets.go:46-123, internal/core/machinesync.go:93, internal/api/api.go:35, internal/daemon/serve.go -->

### What each path holds

"Agents" means the AI agents inside chat containers. Containers mount only the paths marked as such. Everything else is out of their reach.

| Path | Holds | Written by | Agents | Back up |
|---|---|---|---|---|
| `switchboard.db` | Providers and models, projects, secrets, chats, every event (transcripts), the mailbox, to-dos, artifacts and their versions, blob and upload records, Git connections, the inbox, usage, schedules (automations), connected tool servers with their project attachments, tool policies and call log, server settings, the recorded tips of `sb/main` and of each chat's published branch, the memory search index and vectors, machines. Mode `0600`. | Control plane | No | **Yes** |
| `switchboard.db-wal`, `switchboard.db-shm` | SQLite's log and index for the database. Recent writes may still be in the log. | Control plane | No | **Yes**, with the database |
| `vault.key` | The AES-256 key for provider keys, project secrets and Git connection secrets. Created on first start, mode `0600`. | Control plane, once | No | **Yes**, with the database (see below) |
| `instance` | A 16-character id. Containers (`switchboard.host=local@<instance>`) and project images are labelled with it, so a server only stops, removes, reuses or prunes its own on a shared Docker. A restored server gets a new one. | Control plane, once | No | Yes |
| `machine-id` | One machine id for every chat container on this computer, mounted read-only at `/etc/machine-id`. Tools that license per machine (such as Unity) see one machine instead of one per chat. | Control plane, once | No (read-only) | Yes, if you use per-machine licences |
| `assets/` | This build's runner and base image sources, one folder per version. A version is never changed once written, and old ones go a week after a newer one takes over. | Control plane | No (read-only mount) | No, written again on start |
| `blobs/` | Attachments you send, images agents make, and other files in messages, media and artifacts. | Control plane | No | **Yes** |
| `projects/<id>/memory/` | The project's memory: Markdown files under git, so it has a history. Agents change it only through their memory tools, which the control plane carries out. | Control plane | No (read-only mount at `/sb/memory`) | **Yes** (it isn't in the database) |
| `projects/<id>/skills/` | The project's skills: one Markdown file per skill under git, which records who changed each one. Read by the control plane only and served to agents through their skill tool. | Control plane (your edits, and agents' proposals once you approve them) | No (never mounted) | **Yes** (it isn't in the database) |
| `projects/<id>/repos/` | One bare mirror per repository, shared by all the project's chats. Each chat's committed branch `sb/<chat id>` is published here after every turn, and `sb/main` is the coordinator's base. Host git never runs inside it. | Containers (agents and throwaway git containers) | **Yes** — each mirror at `/sb/repos/<name>.git`, mounted one by one, never the directory | Yes, for work not pushed yet |
| `projects/<id>/repos/<name>.git.damaged-<t>` | A mirror an earlier version found damaged and moved aside. Now a damaged mirror is repaired in place, what was damaged kept in its `sb-damaged/`. | Control plane | Yes (it was a mirror) | Optional |
| `projects/<id>/upstream/` | A host-only bare clone of each repository that has a URL, made with your credentials. | Control plane | No — each copy at `/sb/upstream/<name>.git`, mounted one by one, read-only, never the directory | No, cloned again |
| `projects/<id>/stage/` | A host-only staging repository per repository. A chat's branch is imported here, with object checks, and pushed from here. | Control plane | No (never mounted) | No |
| `projects/<id>/removed/` | The mirror of a repository that left the project, or one beyond repair that was made again, moved out of `repos/` (and of its damaged copies): kept because it may hold branches agents published but never pushed, and no container mounts it. Of one repository's replaced mirrors (`<name>.git.damaged-<t>`) the first and the latest are kept. Gone when the project is deleted. | Control plane | No (never mounted) | No (backups leave it out, like `upstream/` and `stage/`) |
| `threads/<id>/work/` | The chat's workspace: one checkout per repository plus `.attachments/` and the agent's `.scratch/`. Uncommitted work lives here. | Agent | **Yes** (`/work`) | Yes, for uncommitted work |
| `threads/<id>/work-before-lean/` | Checkouts a project's main chat had before it became a lean coordinator. Nothing is deleted. `work.lean` next to it marks the move as done and lists the checkouts that had work not committed or not published. | Control plane (moved once) | No | Optional |
| `threads/<id>/home/` | The agent's home directory, including its OpenCode session. Places where OpenCode would read configuration (`.opencode`, `.claude/skills`, `.claude/CLAUDE.md`, `.agents/skills`, `.config/opencode`) are covered by read-only mounts. | Agent | **Yes** (`/home/sb`) | Optional |
| `threads/<id>/cfg/` | The agent's config (`opencode.json`, `AGENTS.md`), the start hook (`start.sh`), a one-off notice (`set-aside`), `mounts.json` (the config paths the runner checks before it starts OpenCode), and `shadow/`: an empty config folder, an empty `{}` JSON file and an empty file. | Control plane | No: mounted read-only at `/sb/cfg` and `/home/sb/.config/opencode`; the `shadow/` stand-ins are mounted read-only over `/work/opencode.json`, `/work/opencode.jsonc`, `/work/.opencode`, `/work/AGENTS.md`, `/work/CLAUDE.md`, `/work/CONTEXT.md` and the home paths above | No, written on every start |
| `build/<id>/` | The generated `bootstrap.sh` and `Dockerfile` of the project's last image build here (a project whose chats run on the server itself). | Control plane | No | No |
| `claude-code/<version>/claude` | The pinned Claude Code, for chats while a Claude subscription is set up: downloaded from npm when the subscription is added (on a machine, at its first such chat), checked against its pinned size and SHA-256, and nothing else of the package kept. The previous version stays after a new pin until the next one. A download under way works in its own `claude-code/.install-*` folder (private to Switchboard's user), removed when it ends; a crashed one's is removed by the next install. It stays when the last subscription is removed (delete the folder by hand to reclaim the space; it's downloaded again if one is added). About 400 MB. | Control plane, and each machine in its own data directory | No (read-only mount at `/sb/claude`) | No, downloaded again |
| `registry/` | The image registry: the base image (`sb/base`), compressed, which machines pull and build the projects' images on. It keeps the current base, and the previous one for an hour after it's replaced; the hourly sweep removes the rest (earlier bases, and the projects' images servers before 2026-12-12 put there). About 0.7 GB. | Control plane (pushed from its own Docker) | No (never mounted) | No, pushed again when a machine next needs the base |
| `releases/<version>/` | The server's own release for another kind of CPU (`linux-<arch>/swbctl`, with the release's manifest and signature): downloaded from GitHub when a machine with that CPU needs it, checked, and served to it. An earlier version's goes when a newer one is downloaded. About 50 MB a CPU. | Control plane | No | No, downloaded again |
| `tmp/` | Bundles and staging folders while repositories are synced, imported or mirrored. Emptied when the server starts, except `tmp/uploads/`. | Control plane | No | No |
| `tmp/uploads/` | Chunked uploads under way, one `up_<32 hex>.part` each, which resume after a restart (one untouched for 24 hours goes with its record; a part file without a record goes at start-up and on the sweep), and files streaming in before they become blobs (`in-…`, `out-…` from agents' containers; gone at start-up, or after an hour without a write). | Control plane | No | No |
| `update/` | The `swbctl` (and `swbctl.sig`) a client uploads for a server update, one upload at a time. Removed when the update finishes, installed or not, and cleared when the server starts. | Control plane | No | No |
| `searxng/settings.yml` | The built-in SearXNG's settings, rendered from the template (with its secret key) when the container starts. Mode `0600`. | Control plane | No (read-only mount in the SearXNG container, never in chats) | No, written again |
| `searxng/settings.template.yml` | Optional: your copy of `internal/core/searxng/settings.yml`, used instead of the built-in template. | You | No | Yes, if you made one |

A `token` file left by older versions is deleted when the server starts.

A chat's `threads/<id>/` folder goes when its disk is freed: when the chat is archived and checked, or deleted; one whose chat is gone (a delete cut short) goes at the next sweep once it is an hour old. A project's `projects/<id>/` and `build/<id>/` go when you delete the project. A repository's data goes when it leaves the project: its mirror is moved to `projects/<id>/removed/` (kept until the project is deleted, because it may hold branches agents published but never pushed), its upstream copy and staging are deleted, and its recorded tips go with it — a mirror a running chat still mounts waits for that chat. Renaming a repository (the same URL under a new name) is a removal and a fresh add: the new name's mirror starts from the remote, without the old name's history; the old name's mirror goes to `removed/` like any other.

<!-- source: internal/store/store.go:20-97, internal/store/store.go:134-146, internal/store/vault.go:16-60, internal/core/engine.go:112-123, internal/core/runtime.go:411-440, internal/core/runtime.go:445-466, internal/core/env.go:341-390, internal/core/env.go:460-478, internal/core/upstream.go:1-35, internal/core/upstream.go:145-160, internal/core/runtime.go:538-561, internal/core/repocleanup.go (removed/, the cleanup on a repository's leaving), internal/core/agentcfg.go:26-60, internal/core/shadow.go:11-86, internal/core/skills.go:229-260, internal/core/skills.go:356-420, internal/core/base.go:19-24, internal/core/cleanup.go:69-76, internal/core/cleanup.go:352-362, internal/api/update.go:45-150, internal/daemon/serve.go -->

### Keep vault.key with the database

Provider keys, project secrets, Git connection secrets and connected tool sign-ins are stored encrypted with the key in `vault.key`. The key lives in its own file so that a copy of the database alone (a backup, a synced folder) reveals none of them.

For [connected tools](../concepts/connected-tools.md) (remote MCP servers), `switchboard.db` has four tables:

| Table | Holds |
|---|---|
| `mcp_servers` | Each server: name, slug, address, how it signs in, status, the sign-in's issuer and scopes, its tool list, timeout. Two columns are encrypted: `client` (the client id and any client secret Switchboard signs in with) and `credential` (the tokens, or the key and the header it goes in). |
| `mcp_project_servers` | Which servers each project uses, and whether each is switched on. |
| `mcp_tool_policy` | Each project's choice per tool (allow, ask, off), with a hash of the tool's definition the choice was made against. |
| `mcp_calls` | The call log: time, project, chat, server, tool, how it was let through, outcome, duration, sizes and a hash of the arguments (never the arguments or the result). A chat's rows go when the chat is deleted, by hand or by retention, and a project's with the project. |

The `net_log` table holds the hosts each chat reached or was refused, for its activity log: time, where from, host, port, outcome, connections and bytes (never a path, a header or content), connections less than a minute apart in one row. A chat's rows stay when it's archived and go when it's deleted; a project's go with it. `net_batch` holds the id of the last batch of them a pool machine sent for a chat, so one sent twice counts once.

Automations live in the `schedules` table; its `allow_mcp_ask` column is the **May use 'Ask' tools without asking** switch. Backups include all of these. A restored backup holds sign-ins that may have been renewed (and so used up) since, so after a restore every server signed in through the browser shows **Sign in again** ("Restored from a backup: sign in again").

<!-- source: internal/store/mcp.go; internal/store/store.go (migrations); internal/store/vault.go (sealedColumns); internal/store/backup.go (PrepareRestored, stopRestored) -->

That also means **a database without its key is no use for those credentials**. If `vault.key` is missing, Switchboard makes a new one, then sees that it can't open the stored credentials and refuses to start:

```text
vault.key doesn't open the stored credentials (was it replaced or lost? restore it from a backup)
```

So back up `vault.key` every time you back up `switchboard.db`, and store the two copies apart if you can: anyone who has both can read your keys. Switchboard's own [backups](../how-to/backup-restore.md) include both, inside their own encryption. By hand, stop the server (`make stop`, or `systemctl --user stop switchboard`) and copy the whole data directory.

### Beside the data directory

| Path | What |
|---|---|
| `<data>.lock` | Held while a server or `swbctl restore` uses the directory: a restore never swaps out a running server's data. |
| `<data>.restoring/` | A restore being prepared: it's checked, then swapped in. An unfinished one is removed when the server next starts. |
| `<data>.before-restore-<time>/` | What was there before a restore. It's never deleted: remove it when you're sure. |

<!-- source: internal/store/vault.go:16-60, internal/store/vault.go:62-91, internal/daemon/serve.go -->

### What agents can write

Chat containers run with no network, as your user, with all capabilities dropped. They can write only these host paths:

- `threads/<id>/work` and `threads/<id>/home`: the chat's own workspace and home,
- `projects/<id>/repos`: the project's shared mirrors,
- the chat's folders in the runtime directory (`t/<id>` and `s/<id>`, below).

The host treats all of these as untrusted. Host git never runs in or under a mirror. A damaged mirror is repaired in a throwaway container with no network that sees that mirror only. Pushes go through a host-only staging repository. Config files are written to the host-only `cfg/` folder and mounted read-only, never into the agent's home. Every place in the workspace or home where OpenCode would pick up configuration, commands, skills or instructions is covered by a read-only stand-in, so a file an agent plants there has no effect. The tips of `sb/main` and of each chat's published branch are recorded in the database; a mirror branch changed outside Switchboard is put back. Files the agent leaves in its home are opened through a guarded root, so a symlink can't send host writes elsewhere.

<!-- source: internal/core/runtime.go:445-466, internal/core/runtime.go:493-511, internal/core/shadow.go:11-59, internal/core/base.go:19-24, internal/core/env.go:341-346, internal/core/upstream.go:1-20, internal/core/agentcfg.go:26-28 -->

## Control plane runtime directory

```text
$XDG_RUNTIME_DIR/switchboard/          -run
├── t/
│   └── <chat id>/                     mounted at /sb/sock in the chat's container
│       ├── gw.sock                    LLM gateway (adds the provider's API key)
│       ├── ctl.sock                   runner control: work, events, Switchboard tools
│       └── egress.sock                HTTP(S) proxy enforcing the network policy
├── s/
│   ├── <chat id>/                     start-scope secrets, mounted at /sb/secrets
│   └── <chat id>.env                  the container's environment, during docker run only
├── b/
│   └── <project id>/                  build-scope secrets, during an image build only
├── docker/config.json                 the Docker config for pushes to the image registry
└── bundle/                            branch bundles while a chat's work is pushed
```

| Path | Holds | Agents | Lifetime |
|---|---|---|---|
| `t/<chat id>/` | The chat's three Unix sockets, mode `0600`. They are the container's only ways out: inside, the runner forwards `127.0.0.1:4000` to `gw.sock` and `127.0.0.1:3128` to `egress.sock`. | Can reach and write (mounted) | While the chat runs |
| `s/<chat id>/` | One file per start-scope secret. The runner deletes them when the start hook ends, before the agent runs. | Mounted | Written on each start, removed when the chat stops |
| `s/<chat id>.env` | The `--env-file` for `docker run`: project variables, chat-scope secrets and Switchboard's own variables. | No | Deleted right after `docker run` |
| `b/<project id>/` | Build-scope secrets, handed to `docker build` as BuildKit secrets. | No | Deleted when the build ends |
| `docker/config.json` | A private Docker config with the image registry's push password (created at each start). Only the control plane's own `docker` commands use it (`DOCKER_CONFIG`). | No | Written on each start |
| `bundle/` | Git bundles a throwaway container exports when a branch is pushed. | No | Temporary |
| `sx/searxng.sock` | The built-in SearXNG's only listener, mode `0600`: the control plane searches through it. | No (mounted only in the SearXNG container) | While it runs |

Nothing here needs a backup. Chats that keep running while the server is stopped reconnect when it starts again.

<!-- source: internal/core/net.go:21-25, internal/core/runtime.go:140-180, internal/core/runtime.go:383-397, internal/core/runtime.go:644-654, internal/core/runtime.go:708, internal/core/runtime.go:740-742, internal/core/images.go:125-140, internal/core/upstream.go:185-195, runner/main.ts:15-28, runner/main.ts:231-264 -->

## Machine agent directories

A pool machine (`swbctl machine serve`) keeps the same kind of layout for the chats it runs. Repositories, upstream copies and memory are copies the control plane syncs to it.

```text
~/.local/share/switchboard-machine/    machine -data
├── id                                 this machine's id, from the control plane
├── instance                           this directory's own id and path (labels the containers)
├── machine-id                         shared by the chat containers here
├── assets/<version>/                  runner and images (as on the control plane)
├── build/<project id>/                last image build of each project here
├── registry-port                      the port of the loopback proxy Docker pulls through
├── registry-port.old                  its earlier ports, when one was taken (their images are tidied too)
├── pulled.json                        the base image last pulled
├── tmp/                               scratch space for syncs, emptied on start
├── projects/<project id>/
│   ├── cache/                         the project's package caches (/sb/cache)
│   ├── memory/                        copy of the project's memory (read-only mount)
│   ├── repos/<name>.git               mirror (agent-writable)
│   └── upstream/<name>.git            copy of the host-only upstream
├── threads/<chat id>/
│   ├── work/                          /work (agent-writable)
│   ├── home/                          /home/sb (agent-writable)
│   └── cfg/                           agent config (read-only mount)
├── android/                           Android devices (when used)
│   ├── shared/                        the emulator, adb, system images, fresh devices; dl/ downloads
│   ├── pub/bin/                       adb for the chats (/sb/android, read-only)
│   ├── chats/<chat id>/               a chat's device: its disks (apps and data) and sockets
│   └── state/<chat id>.json           what a running device needs to be adopted after a restart
└── browser/                           agents' browser (when used)
    ├── shared/                        images/<id>/root (the browsers' read-only root, Chrome in it), downloads/, specs/
    ├── chats/<chat id>/               a chat's browser: profile/ (cookies, unencrypted), cache/, share/ (/sb/browser), run/, net/
    └── state/<chat id>.json           what a running browser needs to be adopted after a restart

$XDG_RUNTIME_DIR/sbm/                  machine -run
├── t/<chat id>/                       gw.sock, ctl.sock, egress.sock
├── s/<chat id>/  s/<chat id>.env      start secrets and the env file
├── b/<project id>/                    build secrets during a build (another kind of CPU only)
├── docker/config.json                 the Docker config for pulls through the proxy
└── specs/<chat id>.json               what a running chat needs to get its sockets back
```

`specs/<chat id>.json` holds the chat and project ids, the branch, the repository names and the network policy. It holds no secrets. When the machine connects, and on every cleanup sweep, the control plane tells it which chats and projects it should still hold: the chats that run or keep their workspace there (or are about to start there) and their projects, and a project whose last chat there was active in the last 3 days. The machine agent removes the rest (chats' folders, projects' copies, their `build/<project id>/` and pulled images), but never what is running there, and never a chat or project a command reached it about after that list did (the list can't know of it: a chat placed, run and stopped while a long clean-up held the list back stays until the next one). Only the newest waiting list is used. It also empties a kept project's package cache (`projects/<project id>/cache`) past 20 GB, at most hourly. Settings → Machines → **ⓘ** → **Storage** shows each of these folders' sizes and can remove them one by one.

A machine pulls the base image from the control plane's registry and builds the projects' images on it (see [Containers → Built on the machine that runs it](../concepts/containers.md#built-on-the-machine-that-runs-it)); the build secrets are written to the runtime directory's `b/` for a build only. The machine agent runs a read-only proxy for the pull on `127.0.0.1`. `registry-port` keeps its port, so the images Docker already has keep their names (`127.0.0.1:<port>/sb/…`) across restarts. Each pulled image also gets a tag, the first 12 characters of its digest (`127.0.0.1:<port>/sb/base:<digest>`): Docker counts an image known only by its digest as dangling, and any image prune would remove it, so the next chat would fetch it again. If that port is taken at a start, it gets another, and the old one goes to `registry-port.old` so the images pulled under it are still tidied away. Its password is made anew at each start and written only to `docker/config.json` in the runtime directory, which only the machine agent's own `docker pull` uses. `pulled.json` records the digest pulled last for each repository: the images the clean-up keeps (a machine that ran an older server also has a project's pulled image there until it builds its own). A machine with another kind of CPU than the server builds its base image too.

`android/` (the server keeps the same folder in its data directory for its own chats) holds [Android devices](../how-to/android-devices.md): `shared/` what each machine downloads once (the emulator and adb in `emulator/` and `platform-tools/`, the system images in `images/`, a fresh device per version and shape in `bases/`, the SDK layout the emulator reads in `sdk/`, the units' launch files in `specs/`; partial downloads in `dl/`), readable by the chats' user; `chats/<chat id>/` a device's own copy-on-write disks and its sockets (`adb.sock`, `ctl.sock`, `egress.sock`), mode `0700` and owned by the chats' user on a root install; `state/` one file per device (`<chat>.json`, and `<chat>.stopped` once it stopped: when, for the day-stopped rule across restarts). A chat's folder goes when its disk is freed, its chat is done or deleted, an archived chat is finished, it sat stopped a day while its chat is idle, at **Tidy now** or a low disk for a done or archived chat, or the sweep finds its chat gone; Settings → Docker & devices → **Remove** frees a version from `shared/`.

`browser/` (the server keeps the same folder for its own chats) holds [agents' browsers](../how-to/browser-for-agents.md): `shared/` the root every browser runs from, built once per machine and Chrome version from Switchboard's image (about 1 GB; Settings → Docker & devices → **Remove**), Chrome's download and the units' launch files; `chats/<chat id>/` a browser's profile, cache, its shared folder (mounted at `/sb/browser` in the chat: `downloads/`, `uploads/`) and the unit's sockets (`net/`: `egress.sock`, `loop.sock`; the chat's own `cdp.sock` and `web.sock` are in its socket folder), the profile kept while the chat lives (until it sits stopped a day while the chat is idle) and stored unencrypted; `state/` one file per browser (`<chat>.stopped` too once it stopped). **Free disk** empties a chat's folder but its shared folder itself (a running container has it mounted); the folder goes when the chat is done or deleted, or the sweep finds its chat gone.

The machine's installer also writes:

| Path | Holds |
|---|---|
| `~/.local/bin/swbctl` | The machine's binary (the machine service and the CLI), downloaded from the control plane. Updates are written beside it as `swbctl.new`, then renamed over it. |
| `~/.config/switchboard-machine/env` | `SB_SERVER` and `SB_TOKEN`, mode `0600`, in a `0700` folder. **Keep it private**: the token lets this machine take chats. |
| `~/.config/systemd/user/switchboard-machine.service` | The user service (see the [environment page](./environment.md#systemd-services)). |

### On a Mac

[A Mac's machine](../how-to/mac-machines.md) has two places. On macOS, for the agent:

| Path | Holds |
|---|---|
| `~/Library/Application Support/Switchboard Machine/` | `token` (mode `0600`), `env` (the server and the token it was first given), and the helper's Linux `swbctl`. **Keep it private.** |
| `~/Library/LaunchAgents/dev.switchboard.machine.plist` | The service. It holds no token. |
| `~/Library/Logs/switchboard-machine.log` | Its log, emptied at a start once past 10 MB. |
| `~/.local/bin/swbctl`, `swbctl.sig` | The program and its release signature. |

In Docker Desktop, for the chats: the volume `switchboard-data` is the machine's data directory above,
`switchboard-run` its runtime directory, and `switchboard-secrets` (a tmpfs) the start secrets, env
files and Docker config. The container `switchboard-helper` has all three.

Back up nothing on a machine: what matters is on the control plane, which syncs it again. Work a chat committed there is published back to the control plane's mirror.

<!-- source: internal/machine/images.go (startRegistryProxy, notePulled, tidyPulled), internal/machine/agent.go:36-46, internal/machine/agent.go:100-130, internal/machine/agent.go:170-174, internal/machine/agent.go:295-335, internal/core/machineapi.go:99, internal/core/runtime.go:792-802, internal/machine/agent.go:490, internal/machine/chats.go:27-55, internal/machine/chats.go:105-152, internal/machine/sync.go:60-120, internal/machine/sync.go:270-300, internal/machine/update.go:19-70, internal/api/assets/install-machine.sh:27-57 -->

## The Makefile's state directory

`make start` runs the server in the background and keeps two files in `$XDG_STATE_HOME/switchboard` (by default `~/.local/state/switchboard`):

| File | Holds |
|---|---|
| `switchboard.pid` | The running server's process id. `make stop` and `make status` read it. |
| `switchboard.log` | The server's output. `make logs` follows it. |

<!-- source: Makefile:3-5, Makefile:24-55 -->

## Desktop app files

| Path | Holds | Notes |
|---|---|---|
| `~/.config/switchboard/server` | The address of the server the app connects to. | Written by Settings → Server → Change server, or the welcome screen's **On a server**. `$XDG_CONFIG_HOME` replaces `~/.config` when set. |
| `~/.config/switchboard/local` | An empty marker: the app uses the server on this computer (`http://127.0.0.1:7777`). | Written by **On this computer**. |
| `~/.config/switchboard/switchboard.conf` | The app's own settings: the debug view, collapsed projects, the to-do panel, notifications. | Qt's settings file (organization and application both `switchboard`). It sits beside `server` and `local`, which have other names, so nothing collides. |
| `~/.config/Unknown Organization/switchboard.conf` | The same settings, from builds that set no organization name. | Read once: when `switchboard.conf` above has no settings yet, the app copies every key from this file and records `prefs/migratedFrom`. Later starts never copy again, so newer values aren't overwritten. The old file is left in place for now (to be removed one release later). |
| `~/.local/share/switchboard-desktop/bin/swbctl-<version>` | The `swbctl` the app runs: the release pinned in its `swbctl.lock`, downloaded once (or copied from the package's seed, or a file you chose), and checked against the pinned SHA-256. Beside it: `swbctl-<version>.sig`, its release's `manifest.json` and `manifest.json.sig` in the form `swbctl release fetch` writes as `swbctl.sig`, which `swbctl setup server --here` installs beside the server's binary (so it downloads nothing itself). The app downloads it with the binary, through the same way, and keeps it only when the manifest is the pinned version and names the pinned file's SHA-256 and size (swbctl checks the signature); it copies the package's or a chosen file's `.sig` the same way, or downloads one for it when it can. | `$XDG_DATA_HOME` replaces `~/.local/share`. Named in full, not `switchboard`: that folder is the server's data directory, which backups and restores own. A download in progress is `swbctl-<version>.XXXXXX.part` (one of its own; one untouched for an hour is removed); once the pinned one runs, other versions are removed except the previous pin and newer ones (another instance of the app may run them). A changed copy is never run: it is removed and fetched again. |
| `/usr/lib/switchboard/swbctl` | The package's seed: the pinned `swbctl`, and `swbctl.sig` beside it, when the app's `make install` could download them (`Sh1d0w/switchboard:bin/seed-swbctl`). | Copied into the folder above only when its SHA-256 is the pinned one. |
| `~/.cache/switchboard/switchboard/chime.wav` | The notification chime, which the app makes itself. | Written when the app starts, and again when a newer build's chime differs; through a temporary file renamed into place. |
| `~/.cache/switchboard/switchboard/switchboard.svg` | A copy of the app's icon, for notifications when the icon isn't installed (a build run in place). | Written when the app starts with a session bus and the icon isn't installed, and again when a newer build's icon differs. |
| `~/.cache/switchboard/switchboard/attachments/` | Attachments you opened and images you pasted, mode `0700`. | Files not used for two weeks are removed when the app starts. The server keeps the originals. Builds without an organization name used `~/.cache/switchboard/attachments/`; the app removes that folder when it starts (it only held copies). |

With neither `server` nor `local` (and no `SB_ADDR`), the app shows the welcome screen and asks where the control plane runs. A `server-token` file from older versions is removed.

When the app sets up a server or machine over SSH, it runs `swbctl setup … --json`, which copies `swbctl` and its setup script to `~/.cache/switchboard-setup` on that computer; the setup script removes the folder when it's done. **Update server** fetches the release for the server's CPU with `swbctl release fetch`, into `~/.cache/switchboard/releases/<version>/` (`$XDG_CACHE_HOME`).

Setting up a server over SSH installs one binary, `~/.local/bin/swbctl`, there. Beside it: `swbctl.sig` (the release's signed manifest, served to machines), and after an update the previous build as `swbctl.prev` until the new one answers its `/health`, then as `swbctl.old` (each with its `.sig`; `swbctl.trial` marks an update on trial; `swbctl.lock` is held while an update of it runs, so two can't run at once), so you can go back by hand. The desktop package installs no server binary: the package from before the single binary installed `/usr/bin/switchboardd` and `/usr/bin/swbctl`, and installing the current one removes them.

<!-- source: Sh1d0w/switchboard:src/main.cpp:31-33, Sh1d0w/switchboard:src/prefs.cpp, Sh1d0w/switchboard:src/backend.cpp:49-63, Sh1d0w/switchboard:src/backend.cpp:97-103, Sh1d0w/switchboard:src/backend.cpp:140-155, Sh1d0w/switchboard:src/backend.cpp:217-300, Sh1d0w/switchboard:src/backend.cpp:1069-1072, Sh1d0w/switchboard:src/backend.cpp:1228-1250, Sh1d0w/switchboard:src/swbctl.cpp (managedDir, target, installCopy, place, cleanOld), Sh1d0w/switchboard:src/soundchime.cpp, Sh1d0w/switchboard:src/notifier.cpp (DBusNotifications), Sh1d0w/switchboard:bin/seed-swbctl, internal/setup/setup-host.sh, Sh1d0w/switchboard:pkgbuild/PKGBUILD (package), internal/release (DefaultCacheDir), internal/api/update.go (apply) -->

## Outside the file system: Docker

Docker keeps a few things of Switchboard's in its own storage. None of them need a backup:

- the base image `switchboard/base:<hash>` and each project's image `switchboard/p-<project id>:<hash>`, rebuilt from the bootstrap script when missing. The base image is built on the control plane and pulled by the machines from its registry (it gets its usual tag); each machine builds the projects' images on it. Every 10 minutes a machine removes the images it no longer needs (a project's older ones, deleted projects', the images pulled from servers before 2026-12-12 once it built its own), keeping each project's newest, and removes earlier versions' base images (`switchboard/base:<other hash>`) that no container uses. The control plane keeps a project's image only while that project's chats run on it. A machine with another kind of CPU than the server builds its base image too. A project image is labelled `switchboard.host` with the server (or machine) that built it, and older ones that server built are removed after a newer build. Project images built before images carried that label are never pruned automatically; once no chat uses them, remove them with `docker rmi` (`docker images 'switchboard/p-*' --filter dangling=false` lists them; the label column is in `docker inspect`).
- one container per running chat, named `sb-<chat id>` and labelled `switchboard=1`, `switchboard.thread`, `switchboard.project`, `switchboard.runner` (the runner's version: an older one is restarted when its chat next gets work), `switchboard.image` (the image it runs: one on an older image is restarted the same way; a container without the label is restarted once) and `switchboard.host` (`local@<instance>`, or `machine:<id>@<instance>` with the instance from the machine's `instance` file, which a copy of its data directory elsewhere makes anew). When another server's (or machine's) container on the same Docker already has that name, the new one is `sb-<chat id>-<8 hex>`. A server or machine stops, removes, counts or reuses only containers with its own `switchboard.host`; one labelled as before instances (`local` or none, or `machine:<id>`) is its own only when it mounts its workspace of that chat (`<data dir>/threads/<chat>/work`), and is then also removed when its chat was deleted. **Limitation:** two servers (or machines) whose data directories have the same path on one Docker (say, in different mount namespaces) can't tell their containers from before apart; give each its own data directory path.
- build cache from Switchboard's own build steps (the bootstrap script, the base image's steps). A project build's is removed right after the build, built or failed (builds run without the cache, and on the containerd image store it is a full copy of the layer the build made); the rest once unused for a day, every hour, on the server and on machines. Docker's build cache has no owner labels, so Switchboard's is told apart by its steps' descriptions (its images' Dockerfiles mark every step, so a later version still knows an earlier one's); other build cache on the same Docker is left alone.

On Docker 29 fresh installs (the containerd image store), Docker keeps both an image's compressed layers and its unpacked ones, so an image takes about its compressed size more on disk than its unpacked size (the base image: about 950 MB plus 2.5 GB).

<!-- source: internal/core/images.go:35-65, internal/core/images.go:104-106, internal/core/env.go:96-120, internal/core/env.go (PruneBuildCache), internal/core/runtime.go:121, internal/core/runtime.go:445-449, internal/core/containers.go (switchboard.image), internal/core/imageshare.go (staleImage), internal/machine/images.go (pullImage, tidyPulled, pruneBuildCache) -->
