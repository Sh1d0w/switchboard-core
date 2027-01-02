---
title: Flags and Environment
description: The swbctl serve and machine serve flags, every environment variable Switchboard reads or sets, the Makefile variables and the systemd services.
sidebar_position: 8
tags: [reference, operations]
---

This page lists how you configure Switchboard from outside: the `swbctl serve` and `swbctl machine serve` command-line flags, the environment variables each program reads, the variables Switchboard sets inside chat containers, the Makefile's variables, and the systemd services the installers write. For settings you change in the app or the API, see [Settings](./settings.md). For where files go, see [Data directory](./data-directory.md).

## swbctl serve

`swbctl serve` is the control plane. It also runs chats on its own computer. Switchboard is one
binary, `swbctl`: the same file is the server, a pool machine (`swbctl machine serve`) and the
command-line client.

```bash
swbctl serve -addr 127.0.0.1:7777 -public-url https://box.your-tailnet.ts.net
```

| Flag | Default | What it does |
|---|---|---|
| `-addr` | `127.0.0.1:7777` | Address to listen on. Must be loopback (`127.0.0.1`, `localhost` or `::1`): the server refuses to start on any other address (`0.0.0.0`, `::`, a LAN address). Other devices come through `tailscale serve`, a mesh listener (`-listen-iface`) or an SSH tunnel. |
| `-public-url` | `http://` plus `-addr` | A base URL other devices and machines use, such as `https://box.your-tailnet.ts.net` or `http://10.8.0.1:7777`. Must be `http` or `https` with no path, user, query or fragment. **Repeatable**: the first is the main one (the install command for new machines, the GitHub App, `whoami`); every one's host is accepted in `Host` and as an `Origin`. |
| `-listen-iface` | none | `<interface>[:port]`: also listen on a mesh interface's own addresses (WireGuard, NetBird `wt0`, ZeroTier `zt…`, Nebula, `tailscale0` under Headscale), on `-addr`'s port unless given. Repeatable. Linux only. Refused unless it's a WireGuard or tun/tap device with no public address and no route to the internet (in any routing table), never loopback, a bridge, a container network or hardware; checked again every 30 seconds. Connections are taken only on that device and only from its own networks. See [Choose the server's network](../how-to/networks.md). |
| `-allow-tap` | off | With `-listen-iface`: accept a tap device (ZeroTier's interfaces are taps; so is a VM's). Only for a private ZeroTier network of your own devices; the setup passes it only when `zerotier-cli listnetworks` shows the network as `PRIVATE`. |
| `-allow-cidr` | none | With `-listen-iface`: also accept connections from this network (repeatable), for an interface with a `/32` address (`-allow-cidr 10.8.0.0/24`; Headscale: `100.64.0.0/10` and `fd7a:115c:a1e0::/48`). Only private, CGNAT or unique-local ranges, never overlapping a non-mesh interface's network. |
| `-network` | empty | A label for the kind of network, shown in Settings → Server (`local`, `tailscale`, `headscale`, `wireguard`, `netbird`, `zerotier`, `nebula`…). Without it, the kind is inferred: a `*.ts.net` public URL is Tailscale, none is Local, a mesh listener is Mesh, anything else Reverse proxy. |
| `-data` | `$XDG_DATA_HOME/switchboard`, else `~/.local/share/switchboard` | The [data directory](./data-directory.md): database, vault key, memory, workspaces, blobs. |
| `-run` | `$XDG_RUNTIME_DIR/switchboard`, else `/tmp/switchboard-<uid>` | The runtime directory for sockets and start secrets. Keep it short and on a tmpfs. |
| `-repo` | empty | Development: use `runner/` and `images/` from this Switchboard checkout instead of the ones built into the binary. It must contain `runner/main.ts`. |
| `-idle-stop` | `30m` | Stop a chat's container after it has been idle this long (a Go duration such as `45m` or `2h`). The 3 most recently used lean coordinators stay up for at least 2 hours. |
| `-allow-unsigned-updates` | off | Development: a development build (`dev`, or a version with a `dev` pre-release identifier such as `1.0.1-dev.5+g…`) installs any uploaded update, unsigned too (`swbctl server update --binary ./bin/swbctl`). Without it, a development build installs only signed releases, as a release does. A release build ignores it, with a log line (`updates: -allow-unsigned-updates ignored: …`), so a development server updated to a release still starts with the same command line. `make start` passes it. See [the access decisions](../concepts/access-decisions.md). |

An `XDG_…` variable counts only when it is an absolute path; a relative one is ignored, as the XDG Base Directory spec says, here and everywhere swbctl reads one (the release cache's `XDG_CACHE_HOME`, the setup's `XDG_CONFIG_HOME`).

The flag package accepts both `-flag` and `--flag`. `swbctl serve` takes flags only: anything else is a usage error (exit 2).

| Variable | Default | What it does |
|---|---|---|
| `SB_CHATGPT_PLAN_API` | unset | Development: a stand-in for OpenAI (`http://127.0.0.1:4555`, no path), used for the ChatGPT plan's sign-in, models and chats. `https` anywhere, plain `http` only on a loopback host. The server logs a loud line at start when it's set. |
| `SB_GROK_PLAN_API` | unset | Development: a stand-in for xAI (`http://127.0.0.1:4556`, no path), used for the Grok plan's key, models and chats, with the same rules. |
| `SB_OPENROUTER_API` | unset | Development: a stand-in for OpenRouter's API (`…/api/v1`), used for its key exchange, its catalog and new OpenRouter providers, which can then only point there. `https` anywhere, plain `http` only on a loopback host. The server logs a loud line at start when it's set. |
| `SB_MCP_LOOPBACK` | unset | Development only: `1` allows [connected tool servers](../concepts/connected-tools.md) (and their sign-in servers) on this computer's loopback addresses (`127.0.0.1`, `::1`, `localhost`), over plain `http` too. Every other private or local address is still refused. The server logs a loud line at start when it's set. It can't be set through the API or the app. Never set it on a server you use. |
| `SB_MCP_CLIENT_METADATA_URL` | unset | Where [connected tool servers](../concepts/connected-tools.md) fetch Switchboard's client ID metadata document for sign-ins with services that accept one (ElevenLabs). Default: Switchboard's copy, served from the Switchboard website (`switchboard-website` repo, `oauth/client-metadata.json`). Set it to serve your own copy: its `client_id` must be this address, exactly, and its `redirect_uris` must list `http://127.0.0.1:33418/callback`. An override that is not a usable address — not `https`, without a path, or carrying a query or fragment — is announced with a loud line in the server log and the default document is used instead. |

<!-- source: internal/core/openrouter.go:42-75; internal/core/mcpclient.go (mcpLoopback, mcpAddrOK); internal/core/mcpoauth.go (mcpClientMetadataURL) -->

The server answers only requests addressed to it by name or address. With today's flags only (`-addr` and at most one `-public-url`): a loopback name, any IP address, the host of `-public-url`, or a `*.ts.net` name, as before. With any of the newer flags (`-listen-iface`, `-allow-cidr`, `-network`, a second `-public-url`) the list is strict: `localhost`, loopback addresses, the public URLs' hosts and the mesh listeners' current addresses, and nothing else (no `*.ts.net`, no other IP). Any other `Host` gets `421 unknown host`, which blocks DNS-rebinding pages. `X-Forwarded-Host` and the like are never used for it (`X-Forwarded-For` only names the client in the audit, from a loopback proxy: its last entry). Changes (anything but GET/HEAD) whose `Origin` isn't one of the public URLs (or, with the newer flags, a mesh listener's `http://` address) get `403`.

<!-- source: internal/daemon/network.go (netFlags), internal/api/network.go (Network.HostGuard, hostAllowed, ownOrigin), internal/api/api.go (API.guard), internal/core/runtime.go:852-857 -->

### Subcommands

The other commands that run on the server's or a machine's own computer (the client commands are in [swbctl](./swbctl.md)):

| Command | What it does |
|---|---|
| `swbctl version [--json \| --compare A B]` | Prints the build's version and exits (`--version` works too); `--json` adds the levels it speaks; `--compare` orders two versions. See [Versions and compatibility](./versions.md). |
| `swbctl machine serve` | Runs this computer as a machine in a control plane's pool. |
| `swbctl machine check` | With `SB_SERVER` (and `SB_PLAIN_OK`): reaches the control plane's `/api/v1/health` exactly as the machine service would (the plain-http route check and interface binding included) and says through which interface. |
| `swbctl machine uninstall` | Stops the machine service and removes what Switchboard put on this computer as a machine (for a machine whose server is gone). |
| `swbctl network check <flags>` | Checks the network flags (`-addr`, `-public-url`, `-listen-iface`, `-allow-cidr`, `-network`) as a start would, without starting anything, and prints `url=` and `sources=` for each mesh listener. The setup script uses it to check an interface before installing. |
| `swbctl restore`, `swbctl backup-reset` | Restore a backup into an empty data directory; turn backups off and forget their key. See [Back up and restore](../how-to/backup-restore.md). |

`swbctl machine serve` takes two flags and two environment variables:

| Flag or variable | Default | What it does |
|---|---|---|
| `-data` | `$XDG_DATA_HOME/switchboard-machine`, else `~/.local/share/switchboard-machine` | Repositories and chat workspaces. |
| `-run` | `$XDG_RUNTIME_DIR/sbm`, else `/tmp/sbm-<uid>` | Sockets and secrets (tmpfs, short path). |
| `SB_SERVER` | none | The control plane's address. |
| `SB_TOKEN` | none | This machine's token (`sbm_…`), shown once when you add the machine. |
| `SB_PLAIN_OK` | unset | `1`: also accept `SB_SERVER` over plain `http` to a private or unique-local **IP address** (a mesh listener; never a name). The server's install command sets it only when its main address is one of its mesh listeners. Without it: `https`, or `http` to loopback or a Tailscale/Headscale address. Plain http to anything but loopback is sent only while the route to the server goes out of a mesh interface that passes the listener's checks (WireGuard or tun/tap, no public address, no route to the internet), checked before every connection, with the socket bound to that interface. |

The installer writes both variables to a private env file, so the token never appears on a command line. When the machine is removed from the pool, `swbctl machine serve` exits with code `3`, and the service doesn't restart on that code.

```bash
SB_SERVER=https://box.your-tailnet.ts.net SB_TOKEN=sbm_... swbctl machine serve
```

<!-- source: internal/daemon/machine.go, internal/api/assets/install-machine.sh -->

## Environment variables the Go programs read

| Variable | Read by | Effect |
|---|---|---|
| `XDG_DATA_HOME` | `swbctl serve` and `swbctl machine serve` | Base of the default data directory. |
| `XDG_RUNTIME_DIR` | `swbctl serve` and `swbctl machine serve` | Base of the default runtime directory. |
| `HOME` | `swbctl serve` and `swbctl machine serve` (through Go's `os.UserHomeDir`) | Used for `~/.local/share/...` when `XDG_DATA_HOME` is unset. |
| `TMPDIR` | `swbctl serve` and `swbctl machine serve` (through Go's `os.TempDir`) | Used for the runtime directory when `XDG_RUNTIME_DIR` is unset (`/tmp` when empty). |
| `SB_SERVER` | `swbctl machine serve`, `swbctl machine check` | The control plane's address. |
| `SB_TOKEN` | `swbctl machine serve` | The machine's token. |
| `SB_ADDR` | `swbctl`'s client commands | The server `swbctl` talks to. Default `http://127.0.0.1:7777`. `https://`, or plain `http://` only to this computer or the server's mesh IP address (reached only through a mesh interface); never through a proxy. See [swbctl](./swbctl.md). |
| `XDG_CACHE_HOME` | `swbctl release fetch`, `self-update`, `server update` | Base of the release cache, `$XDG_CACHE_HOME/switchboard/releases` (`~/.cache/…` when unset). |
| `SB_RELEASE_KEY` | `swbctl release sign` | The release's private key (PEM, or raw base64). The release workflow's secret; nothing else reads it. |
| `SB_RELEASE_TEST_URL` | `swbctl release fetch`, `self-update`, `server update`; `swbctl serve` (its release for machines on another CPU) | **Tests and dry runs only**: download releases from this local server (GitHub's public release paths) instead of GitHub. Only a loopback address (`127.0.0.1`, `::1`, `localhost`) is accepted. Signatures are checked as always. |
| `SB_VERSION` | `scripts/version.sh` | The version to stamp when there's no git history (must be SemVer). |
| `GIT_SSH_COMMAND` | `swbctl serve` | If set, Switchboard keeps your SSH command for host git. The same goes for a global `core.sshCommand`. With neither, it uses `ssh -o BatchMode=yes -o StrictHostKeyChecking=accept-new`: no password prompts, and a new host key is trusted on first use while a changed one is still refused. |

`swbctl serve` runs `git` and `docker` with its own environment, so those tools' own variables and config apply. On top of that it sets these for them:

| Variable | Value | For |
|---|---|---|
| `GIT_TERMINAL_PROMPT` | `0` | host git: never prompt |
| `SSH_ASKPASS`, `GIT_ASKPASS` | empty | host git: never prompt |
| `GIT_AUTHOR_NAME`, `GIT_COMMITTER_NAME` | `Switchboard` | host git commits (memory, seeded repositories) |
| `GIT_AUTHOR_EMAIL`, `GIT_COMMITTER_EMAIL` | `switchboard@localhost` | the same |
| `GIT_SSH_COMMAND` | the default above, when you have none | host git |
| `DOCKER_BUILDKIT` | `1` | `docker build` of the base and project images |

When the app updates the server, `swbctl serve` restarts itself in place with the same arguments (`swbctl serve …`) and environment.

<!-- source: internal/daemon/serve.go, internal/cli, internal/release/source.go, internal/release/fetch.go, internal/core/env.go:24-80, internal/core/images.go:58-59, internal/core/images.go:146-148 -->

## Inside a chat container

Every chat container gets, in this order:

1. the project's environment variables,
2. the project's `chat`-scope secrets,
3. the variables below, which Switchboard sets.

<!-- source: internal/core/runtime.go:357-405 -->

| Variable | Value |
|---|---|
| `HOME` | `/home/sb`, the chat's own home folder |
| `SB_THREAD` | The chat's id. |
| `SB_KIND` | The chat's kind: `orchestrator` (a project's main chat), `chat`, or `sub` (an agent). |
| `SB_BRANCH` | The chat's branch, `sb/<chat id>`. |
| `SB_REPOS` | A JSON array with one object per repository: `name`, `base` (the branch an agent starts from) and `upstream` (`true` when a read-only upstream copy is mounted). Empty for a lean coordinator. |
| `HTTP_PROXY`, `HTTPS_PROXY`, `http_proxy`, `https_proxy` | `http://127.0.0.1:3128`, the egress proxy. Not set when the project's network is `none`. |
| `NO_PROXY`, `no_proxy` | `127.0.0.1,localhost`. Not set when the network is `none`. |
| `PLAYWRIGHT_SKIP_BROWSER_DOWNLOAD`, `PUPPETEER_SKIP_DOWNLOAD` | `1`, in every chat (set before the project's variables, which may override them): Playwright and Puppeteer don't download a browser. Agents use [their browser](../how-to/browser-for-agents.md) at `127.0.0.1:9222`. |
| `SB_BROWSER_NONE` | In a chat without a browser (its project's is off, or a chat without a shell): why, in words. The runner's web tools (`/sb/runner/browser.ts`, `switchboard_record`'s web flows) say it, and the proof gates don't ask such a chat for web screenshots or recordings. |
| `OPENCODE_DISABLE_CLAUDE_CODE_SKILLS`, `OPENCODE_DISABLE_EXTERNAL_SKILLS` | `1`. Passed with `-e` on `docker run`: OpenCode doesn't load skills from places the agent can write. The project's skills come from Switchboard's skill tool instead. |
| `TMPDIR` | A writable scratch the chat: the image's `$TMPDIR`, or `/tmp`, when writable — and OpenCode's `<tmp>/opencode` folder with it — else `/work/.scratch/tmp`. The runner guarantees this before anything else runs: it creates `/work/.scratch`, checks the tmp (including that folder, which a base image can ship unwritable), and points `TMPDIR` at the fallback when the image's doesn't work. |

The base image adds `NODE_USE_ENV_PROXY=1` (Node's fetch honours `HTTP_PROXY`/`HTTPS_PROXY` with it; without it, a download behind the egress proxy fails `EAI_AGAIN`), `OPENCODE_DISABLE_AUTOUPDATE=1`, `OPENCODE_DISABLE_MODELS_FETCH=1` (the daemon doesn't fetch the models.dev catalog at session start) and `NPM_CONFIG_UPDATE_NOTIFIER=false`. Switchboard doesn't set `PATH`: it comes from the image.

No value may contain a line break: a chat with such a variable or secret doesn't start. Provider API keys are never in a container. The agent's model calls go to `127.0.0.1:4000`, which the runner forwards to the gateway socket, and the gateway adds the key on the host.

```bash
docker exec sb-t0123456789 printenv SB_BRANCH SB_KIND
```

(The container is `sb-<chat id>`, or `sb-<chat id>-<8 hex>` when another server on the same Docker has that name: `docker ps --filter label=switchboard.thread=<chat id>` finds it.)

<!-- source: internal/core/runtime.go:383-405, internal/core/shadow.go:50-59, images/base/Dockerfile:18-19, runner/main.ts:1-27, runner/scratch.ts, internal/core/agentcfg.go:115-122, internal/core/runtime.go:121 -->

### In the start hook

The start hook runs with the container's environment, changed like this:

| Variable | Value |
|---|---|
| each `start`-scope secret | its value, under the secret's name |
| `SB_HOME` | the chat's home (`/home/sb`): put files for the agent here |
| `HOME` | a fresh, empty folder under `TMPDIR`, so programs don't read settings the agent left in its home |
| `PATH` | the container's `PATH` without relative entries and without anything under `/home`, `/work`, `/tmp` or `/sb` |
| `BASH_ENV`, `ENV` | removed |

<!-- source: runner/main.ts:300-346 -->

## Desktop app

| Variable | Effect |
|---|---|
| `SB_ADDR` | Development: connect to this server instead of the saved choice, and skip the welcome screen. |
| `XDG_CONFIG_HOME` | Where the app saves which server it uses (`$XDG_CONFIG_HOME/switchboard`, else `~/.config/switchboard`). |
| `SB_SWBCTL` | Development and tests: the `swbctl` the app runs, as it is (a full path; any SemVer or `dev` version that speaks setup protocol 1). It skips the pinned release, its hash check and the download. Settings → Server shows a notice naming it while it is set. |
| `SB_SWBCTL_LOCK` | Development: a `swbctl.lock` file to use instead of the one built into the app (the pinned version and each CPU's SHA-256). Settings → Server shows a notice naming it while it is set. |
| `SB_RELEASE_TEST_URL` | Tests: download Switchboard's tools from this server instead of GitHub (its `/<repo>/releases/download/v<V>/<asset>`). Only an `http(s)` address on this computer (`127.0.0.1`, `::1`, `localhost`) is taken; plain `http` is allowed there. Any other address is refused (as `swbctl` refuses it): the app then downloads nothing and says why. Settings → Server names it while it is in use. |
| `XDG_DATA_HOME` | Where the app keeps the `swbctl` it downloaded: `$XDG_DATA_HOME/switchboard-desktop/bin/swbctl-<version>` (else `~/.local/share/…`). |
| `OMARCHY_PATH` | Where Omarchy is installed. The app reads `default/i18n/locales.json` there to format numbers and dates like the desktop. |
| `HYPRLAND_INSTANCE_SIGNATURE` | When set, the app asks `hyprctl` every second whether Hyprland blurs what's behind windows: the sidebar is see-through only while it does. Without it the sidebar is solid. |
| `QTWEBENGINE_CHROMIUM_FLAGS` | Kept, and the app adds its own: previews of HTML and diagrams get a proxy that goes nowhere, so nothing a preview does leaves the app. |

Qt also follows `XDG_CONFIG_HOME` and `XDG_CACHE_HOME` for the app's settings file and attachment cache.

```bash
SB_ADDR=http://127.0.0.1:7788 build/switchboard   # in the app's checkout (Sh1d0w/switchboard)
```

<!-- source: Sh1d0w/switchboard:src/main.cpp:44-47, Sh1d0w/switchboard:src/backend.cpp:140-148, Sh1d0w/switchboard:src/swbctl.cpp (the constructor, compiledLock, defaultSource, userToken, managedDir), Sh1d0w/switchboard:src/translator.cpp:68-79, Sh1d0w/switchboard:src/theme.cpp:23-28, Sh1d0w/switchboard:src/theme.cpp:43-45, Sh1d0w/switchboard:src/previewsandbox.cpp:56-68 -->

## Makefile variables

Run `make help` to list the targets.

| Variable | Default | Used by | Notes |
|---|---|---|---|
| `ADDR` | `127.0.0.1:7777` | `start`, `status` | The server's `-addr`. Set with `:=`, so change it on the command line (`make start ADDR=127.0.0.1:7788`), not from the environment. |
| `PUBLIC_URL` | empty | `start` | Passed as `-public-url` when set: `make start PUBLIC_URL=https://box.your-tailnet.ts.net`. Can come from the environment. |
| `ENDPOINT` | empty | `smoke` | The model endpoint for `scripts/smoke.sh`, which then uses `http://localhost:8000/v1`. |
| `ARCH` | `amd64` | `dist` | `amd64` or `arm64`: `make dist ARCH=arm64` builds `dist/swbctl-linux-arm64`. |
| `XDG_STATE_HOME` | `~/.local/state` | `start`, `stop`, `status`, `logs` | Where the PID file and log go (`$XDG_STATE_HOME/switchboard`). |

If you run the server on another address, start the desktop app with `SB_ADDR`.

Every binary gets its version from `scripts/version.sh`, SemVer from the nearest release tag `vX.Y.Z`: `1.0.0` on a clean checkout of that tag, otherwise `1.0.1-dev.<commits since the tag>+g<commit>` (the commit's first 7 characters, and `.dirty` with uncommitted changes or untracked files that git doesn't ignore). The Makefile stamps it into `<module>/internal/core.Build`, the module read from `go.mod`. It fails without the full git history or a tag (a shallow clone, a tarball, a clone without tags); `SB_VERSION` set in the environment is used as the version instead, for builds without git; it must be one line of lower-case SemVer (like `1.0.1-dev.5+g1e276b0`).

<!-- source: Makefile (STATE, ADDR, PUBLIC_URL, STAMP, start, status, smoke, dist); scripts/version.sh -->

### scripts/smoke.sh

`make smoke` runs an end-to-end check against a real model. The script runs its own server on `127.0.0.1:7788` with its own data and runtime folders, so it never touches your normal state.

| Variable or argument | Effect |
|---|---|
| first argument | The model endpoint. Default `http://localhost:8000/v1`. |
| `SMOKE_MACHINE=1` | Also runs a machine agent on this computer, with its own data and runtime, and runs every chat there. |
| `TMPDIR` | Where the work folder goes (default `/tmp`). It's kept when a check fails. |
| `XDG_RUNTIME_DIR` | Base of the runtime folders (default `/tmp`). |

The script sets `XDG_DATA_HOME` and `SB_ADDR` for itself.

```bash
make smoke ENDPOINT=http://gpu-box:8000/v1
SMOKE_MACHINE=1 scripts/smoke.sh http://gpu-box:8000/v1
```

<!-- source: scripts/smoke.sh:1-20, scripts/smoke.sh:55-70 -->

### scripts/mesh-smoke.sh

Checks mesh interface listeners (`-listen-iface`) for real, without root and without touching
this computer's network: it builds `swbctl` (and a fake `docker`), then runs in a private
user, network and mount namespace (`unshare -rnm`) with a WireGuard mesh to a peer namespace, a
Docker-like bridge with a container namespace, a LAN neighbour and unsafe interfaces. It checks
that unsafe starts are refused, who can connect (IPv4 and IPv6), the `Host` and `Origin` checks
and the install command, and fails if any of it doesn't hold. `FULL=1` also turns the interface
unsafe, safe again and re-creates it (about 95 s more). Needs `ip`, `wg`, `unshare`,
`nsenter`, `curl`, `ss`, `python3` and the WireGuard kernel module. Keep `TMPDIR` short (the
default `/tmp` is fine): the server's runtime folder goes under it, and unix socket paths are
limited to about 100 characters.

```bash
scripts/mesh-smoke.sh
FULL=1 scripts/mesh-smoke.sh
```

<!-- source: scripts/mesh-smoke.sh -->

## Systemd services

Switchboard runs as **user** services (`systemctl --user`), never as root. There are two ways one gets installed.

| Unit | Installed by | Where | Runs |
|---|---|---|---|
| `switchboard.service` | `swbctl setup server` (`--here` or over SSH; the desktop app's **On this computer** and **On a server** run it; or by hand on the server, `swbctl setup server --here`) | `$XDG_CONFIG_HOME/systemd/user/` (default `~/.config/systemd/user/`) | `~/.local/bin/swbctl serve -addr 127.0.0.1:7777` plus the network's flags (below) |
| `switchboard-machine.service` | the machine installer (`/machine/install.sh`, run by the setup) | `$XDG_CONFIG_HOME/systemd/user/` | `~/.local/bin/swbctl machine serve` |

<!-- source: internal/setup/setup-host.sh, Sh1d0w/switchboard:src/backend.cpp (startLocalThen), Sh1d0w/switchboard:src/hostsetup.cpp, internal/api/assets/install-machine.sh:27-57 -->

The desktop package from before the single binary shipped `switchboardd.service` (`/usr/bin/switchboardd`). The current package ships no unit; an old one still enabled makes `swbctl setup server --here` stop with `systemctl --user disable --now switchboardd` (both would want port 7777).

### The server (setup-host.sh server)

The desktop app runs `swbctl setup server <target> --network … --yes --json --schema 1` when you choose **On a server**, and swbctl runs `setup-host.sh` over SSH. You can also run it on the server by hand: `swbctl setup server --here [--network …]` ([Install](../getting-started/install.md#by-hand-on-the-server)). It installs git, curl, Docker (and Tailscale, for the Tailscale and Headscale networks) when they're missing, moves DNS to `systemd-resolved` where `dhcpcd` overwrites Tailscale's ([DNS on Debian](../how-to/networks.md#dns-on-debian); `setup-host.sh dns` does only that), gives your user Docker access, turns on lingering so the service keeps running after you log out, then:

- installs `swbctl` in `~/.local/bin`, keeping an installed version that is newer (`swbctl version --compare`),
- writes `switchboard.service` (`swbctl serve` with the flags on its `ExecStart` line). No environment file is written. While your user's own systemd doesn't have the `docker` group yet (it keeps the groups it started with), the command runs through `sg docker`,
- restarts the service, with `Restart=on-failure` and `RestartSec=3`,
- makes it reachable on the network chosen. It refuses to install while Tailscale Funnel is on, because Funnel would put Switchboard on the internet.

| Network argument | Service flags (after `-addr 127.0.0.1:7777`) | Reachable at |
|---|---|---|
| `tailscale` (default) | `-public-url https://<name>.ts.net` (exactly as before) | `tailscale serve --bg 7777` |
| `headscale <https://login.server>` | with certificates: `-public-url https://<name> -network headscale`; without: `-listen-iface tailscale0 -allow-cidr 100.64.0.0/10 -allow-cidr fd7a:115c:a1e0::/48 -public-url http://<100.x>:7777 -network headscale` | `tailscale serve`, or the listener |
| `mesh <interface> [<cidr>]` | `-listen-iface <interface> [-allow-cidr <cidr>] -public-url http://<its address>:7777 -network <wireguard\|netbird\|zerotier\|nebula\|mesh>` | the listener |
| `local` | `-network local` | `127.0.0.1:7777` only (SSH tunnel) |

Network arguments are checked before anything runs (an `https://` host for Headscale, an interface name, no shell characters), and a sign-in link is passed on to the app only from `login.tailscale.com` or the Headscale server given. Its last lines report `@result url=<address>` and `@result network=<argument>`.

The script reads `XDG_RUNTIME_DIR` (used only when it is this user's own, else `/run/user/<uid>`, so `systemctl --user` works over SSH and after `su`) and `XDG_CONFIG_HOME`. When stdin isn't a terminal, its first line may carry the sudo password.

```bash
journalctl --user -u switchboard -f
systemctl --user restart switchboard
```

<!-- source: internal/setup/setup-host.sh (valid_net, auth_url, the control plane) -->

### The server on this computer (the desktop's On this computer)

Choosing **On this computer** in the app first asks `http://127.0.0.1:7777/api/v1/health`; when nothing answers, it runs `swbctl setup server --here --yes --json --schema 1` (the `swbctl` the app pins, [Install](../getting-started/install.md#1-install-the-app)): `swbctl` in `~/.local/bin`, `switchboard.service` with the `local` network (no public URL), enabled and started, then the app polls `/health` every 0.5 s, 20 times. What is missing (Docker, git) comes back as a warning before the choice is saved. To give other devices an address, change the unit's command with an override:

```bash
systemctl --user edit switchboard
# then add:
#   [Service]
#   ExecStart=
#   ExecStart=%h/.local/bin/swbctl serve -addr 127.0.0.1:7777 -public-url https://box.your-tailnet.ts.net
```

<!-- source: Sh1d0w/switchboard:src/backend.cpp (runHere, startLocalThen, waitForLocal); internal/setup/setup-host.sh (--here) -->

### A machine (setup-host.sh machine, or install.sh)

`setup-host.sh machine [tailscale|none]` prepares the computer the same way (Tailscale only with `tailscale`, the default; `none` when it's on the server's mesh already; the DNS move wherever Tailscale runs), then runs the control plane's `/machine/install.sh` with `SB_TOKEN` (and `SB_SG`, the path of `sg` when Docker access is new, and `SB_PLAIN_OK=1` when the app passed the server's `plain_ok`) in its environment. Its stdin carries the sudo password, the server's address, the token and `1` or nothing for plain http, one per line; without a token the installer uses the one this computer keeps. Then it sets up [Docker for agents](../how-to/docker-for-agents.md) where there is `/dev/kvm` (`setup-host.sh kvm`, as the machine's user, does only that). It ends with `@result docker=ready|restart|none` (`restart`: only the `kvm` group helps, where making the user the devices' owner didn't work).

By hand, run the command Settings → Machines → Add a machine shows. It downloads `scripts/add-machine.sh` of the server's release from GitHub, which checks and runs that release's `swbctl setup machine --here`. While it runs, the token is kept in `$XDG_CONFIG_HOME/switchboard-machine/token.setup` (mode `0600`), for a run that has to continue; it goes once the machine has joined. In a script, `SB_TOKEN` carries it.

The installer:

- refuses an address with a newline or a leading `-`, then accepts the server only over `https`, or `http` to loopback or a Tailscale/Headscale address, or, with `SB_PLAIN_OK=1`, `http` to a private or unique-local IP address (a mesh listener), so the token doesn't travel in the clear,
- for plain `http` to anything but loopback, runs `sbmesh`, the server's interface check in shell: `ip route get <address>` must leave through a WireGuard or tun/tap device (not hardware, a bridge or a bridge port; a plain name, not one of Docker's, Podman's, libvirt's or Kubernetes' interfaces) that has an address other than link-local, no address and no route in any table (`ip -o route show table all`, IPv4 and IPv6) outside the private, CGNAT and unique-local ranges; the route dump must succeed and list the device, every unicast route in it must name its device (an `ip` that hides multipath nexthops, like busybox's, refuses), and no nexthop-object routes may exist; it then downloads with `curl --noproxy '*' --interface 'if!<it>'` (curl 7.24 or newer); otherwise it stops before sending the token. On macOS the interface must be a `utun`, its routes are read with `route` and `netstat`, and those bound to an interface's own scope don't count. The same `sbmesh` line is in `setup-host.sh` and opens the server's install command,
- keeps the token of a machine that is set up for this server already (the machine may have rotated it), else reads it from `SB_TOKEN`, or asks for it; exits 4 when the server refuses it and there is no terminal to ask on,
- downloads the server's `swbctl` for this CPU (`?arch=`) into `~/.local/bin` (the token goes to `curl` on its stdin, never on a command line),
- writes `SB_SERVER` and `SB_TOKEN` (and `SB_PLAIN_OK=1` when it was used) to `$XDG_CONFIG_HOME/switchboard-machine/env` (mode `0600`),
- writes `switchboard-machine.service` running `~/.local/bin/swbctl machine serve`, with `EnvironmentFile=` pointing at that file, `Restart=always`, `RestartSec=5` and `RestartPreventExitStatus=3`, so a machine removed from the pool stays stopped,
- starts it and waits up to 2 minutes for `$XDG_RUNTIME_DIR/sbm/online`, which the machine service writes once the server took it.

On a Mac, `swbctl machine install` does the rest from the download on: see [swbctl](swbctl.md#a-mac-as-a-machine).

To take a machine out for good, remove it in Settings → Machines, then run:

```bash
systemctl --user disable --now switchboard-machine
```

<!-- source: internal/setup/setup-host.sh, internal/api/assets/install-machine.sh:1-60 -->
