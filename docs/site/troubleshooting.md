---
title: Troubleshooting
description: Fixes for common problems with the server, the app, models, chats, Git and machines.
sidebar_position: 6
tags: [troubleshooting]
---

# Troubleshooting

Start with the server's log. It says what went wrong in plain words.

```sh
journalctl --user -u switchboard -f        # a server set up from the app, here or over SSH
journalctl --user -u switchboardd -f       # a server set up before the single binary (switchboardd.service)
make logs                                  # a development server started with make start
make status                                # running? which chat containers are up?
```

<!-- source: internal/setup/setup-host.sh; Makefile logs/status -->

## The server

- **`the server listens on loopback only`**: You passed `-addr` with a non-loopback address. That's refused on purpose. Keep
  `127.0.0.1:7777`, and for other devices put `tailscale serve --bg 7777` in front or add a mesh listener
  (`-listen-iface wg0`). See [Choose the server's network](how-to/networks.md).

- **`… isn't a mesh (VPN) interface`**, **`… is a bridge or a container network`**, **`… is the loopback interface`**: `-listen-iface`
  (or `setup-host.sh server mesh <if>`) named a LAN card, Docker's bridge, a veth or loopback. Name the mesh's own interface
  (`wg0`, `wt0`, `zt…`, `nebula1`, `tailscale0`): `ip -br link` lists them.

- **`… has a public address`**: The interface has an address outside the private, CGNAT and unique-local ranges, so it's reachable
  from outside the mesh. Remove that address, or use another interface.

- **`… carries the default route`** / **`… routes internet addresses`**: The interface is a way to the internet (a full-tunnel VPN, an
  exit node, `AllowedIPs = 0.0.0.0/0`), in some routing table (`ip route show table all dev <if>`). A mesh listener is refused there,
  and closed if it happens while running (Settings → Server shows why); it comes back by itself once the route is gone.

- **`waiting for the interface`** (Settings → Server, a mesh listener): The interface isn't there or has no address yet (the mesh
  isn't up). The server keeps serving on loopback and binds it as soon as it appears.

- **Peers can't connect to a mesh listener, but the server is up**: The listener takes connections only from the interface's own
  network. An interface with a `/32` address (common with WireGuard and Tailscale) covers only itself: add the peers' network with
  `-allow-cidr 10.8.0.0/24` (a private, CGNAT or unique-local range). The log says `refused a connection on <if> from <address>`.

- **`-allow-cidr … overlaps … which isn't a mesh interface`**: The range covers a LAN or Docker network too; narrow it to the mesh's.

- **Setup stops at "Unknown network"**: `setup-host.sh` takes `tailscale`, `headscale https://<host>`, `mesh <interface> [<cidr>]` or
  `local` after `server` (`tailscale` or `none` after `machine`).

- **`runtime dir "…" is too long for unix sockets`**: The socket path must stay under about 100 characters. Pass a shorter `-run` directory.

- **`-public-url "…" must be a base URL like https://box.tailnet.ts.net`**: Give only the scheme and host (and port), no path, user, query or fragment.

- **Setup stops at "Tailscale Funnel is on here"**: Funnel would put Switchboard on the internet. Run `tailscale funnel reset` on the server,
  then **Try again**.

- **Setup stops at "tailscale serve didn't work"**: HTTPS certificates must be on for your tailnet (Tailscale admin console → DNS → HTTPS
  Certificates), and MagicDNS must be on so the machine has a tailnet name. With Headscale, the setup uses a listener on
  `tailscale0` instead when the server has no certificates.

- **Headscale: the setup waits at "Sign this computer into …"**: Approve the node on your Headscale server
  (`headscale nodes register --user <user> --key <key>` from the page it opened), then it carries on.

- **`Docker doesn't answer`**: `sudo systemctl status docker`. After the setup adds you to the `docker` group, a new
  login may be needed; the setup works around it for the service.

<!-- source: internal/daemon/network.go; internal/listen/check.go; internal/listen/mesh.go; internal/setup/setup-host.sh -->

## The app

- **The app can't connect**: Check the address in **Settings → Server**. From another computer, the server must be on
  your tailnet or mesh (`https://<server>.<tailnet>.ts.net`, or its mesh address like `http://10.8.0.1:7777`). On the server
  itself: `curl -s http://127.0.0.1:7777/api/v1/health`.

- **`Use https for …: plain http goes only to this computer or a mesh`**: The address is plain `http` to a public address, or to a
  name with a public address. Use the server's mesh address (or `https`). An address typed without `http://` gets `https://` when it's a
  name with a dot.

- **`… is reached over plain http … Connect anyway?`**: Shown once for an `http://` name whose addresses are all on your mesh.
  Press **Connect anyway** if it's your mesh's name for the server.

- **`unknown host` (HTTP 421)**: The request named the server by a name it doesn't know (DNS rebinding protection). Use one of its
  addresses from Settings → Server (on a server with mesh flags, `*.ts.net` names other than its own aren't accepted).

- **The sidebar says "Update the server to Switchboard 0.x.y"**: The server runs an older release than the one the app pins. Press it; chats keep running. See
  [Update the server and app](how-to/update.md).

- **"This app is too old for this server"** (covers the window): the server no longer serves the app's API level. Update the desktop app: `git pull` in its checkout and install it again ([Sh1d0w/switchboard](https://github.com/Sh1d0w/switchboard), its README). "The server is newer than this app" as a muted line in Settings → Server needs nothing.

- **"Getting Switchboard's tools" fails**: the app downloads the pinned `swbctl` from the release's public address on GitHub, with no token or sign-in, so the error is about reaching it: check this computer's internet connection (and its proxy, if any), then **Try again**; or download `swbctl-linux-amd64` from the [releases page](https://github.com/Sh1d0w/switchboard-core/releases) yourself and **Choose a file…**. See [Install](getting-started/install.md#1-install-the-app).

- **"Start it here" stops with "An older Switchboard server (switchboardd.service) is set up here"**: the package from before the single binary left its service enabled. `systemctl --user disable --now switchboardd`, then start it again; your data stays.

- **An image in an agent's answer shows as a link**: On purpose: the app only loads images from the Switchboard server, so agent text can't
  make it fetch anything else.

- **A file from an agent was saved instead of opened**: On purpose: only inert files (images, PDF, text) open directly.

<!-- source: Sh1d0w/switchboard:src/ServerPane.qml; Sh1d0w/switchboard:src/VersionBlock.qml; Sh1d0w/switchboard:src/swbctl.cpp (download); internal/setup/setup-host.sh (the switchboardd guard); docs/STATUS.md "The desktop app" -->

## Models

- **`an API key is required for anthropic`** (or openai, google): Vendor providers need a key. Self-hosted ones don't.

- **`a … base URL ends in /v1`**: A custom vendor URL must keep the vendor's path (`/v1`, or `/v1beta` for Google).

- **A model shows "no tools" or "chat only"**: The test found it doesn't call tools reliably. Agents need tool calling: pick another
  model, or check your server's tool-calling options (for vLLM, the tool parser flags).

- **The agent says it can't see an image**: The model has no vision (the test shows "no vision"). The file is still in
  `/work/.attachments/` for the agent to read with tools.

- **"Rate limited" lines in the chat**: Your provider is limiting requests; OpenCode retries by itself. Set a fallback model in
  **Project settings → Models → When rate-limited**.

- **`pick a model (add a provider first)`**: The project has no default model, or it was removed. Set **Default model** in project
  settings.

<!-- source: internal/core/kinds.go:102-126; internal/api/api.go:986-991; internal/core/usage.go -->

## Chats and agents

- **A chat says its machine is offline**: The chat stays on the machine that holds its work. Bring the machine back, or drain it
  in **Settings → Machines** to move the chat (its uncommitted work stays behind).

- **`no online machine has the labels this project needs`**: Add a machine with those labels, or change the project's **Runs on**.

- **`N agents are already active in this project (limit 4)`**: A project runs at most 4 working agents. The agent waits for one to report. The coordinator's refused spawn becomes a *pending spawn*: it's listed at the start of each of its turns (and in `swbctl chats`) until it starts it or drops it with a reason; nothing starts it by itself.

- **`agents at this depth cannot start more agents`**: Only the coordinator (or a plain chat) starts agents. An agent that needs another agent asks its coordinator, which starts it and relays between them.

- **The bootstrap build failed**: Open **Project settings → Image** for the build log. The script runs with `set -euo pipefail` as
  root; a typo or a failed download stops it. Fix it and **Rebuild**.

- **A connection from a chat was blocked**: The project's network policy refused it (the chat shows the host and why). Add the host
  or a preset to the allowlist, or switch to **Full internet**. Private, LAN and tailnet
  addresses are always refused.

- **A build or test in a chat ends with "Killed" or exit code 137**: memory ran out and the kernel ended it: the chat passed its own
  8 GB, or all chats together passed [the ceiling they share](how-to/add-machines.md#the-memory-chats-share). `journalctl -k` on
  the machine names the group that ran out (`docker-….scope` or `switchboard.slice`). Run fewer workers, fewer
  heavy chats on that machine, or raise the shared ceiling.

- **`OpenCode server is unavailable`** or **`agent exited (…)`**: the agent lost OpenCode during the turn. Send a message to carry on in the
  same session. The error says how OpenCode ended and how the container stood:
  - `limit hit N times this turn`: the container was at its 2,048 processes and threads; **Most threads** names what filled it.
  - `N processes killed for memory this turn`: the chat passed its own memory limit or, with `by a limit outside the container`, all chats
    together (or the machine) ran out.
  - neither, with `signal SIGKILL`: something else killed it, such as a command the agent ran.
  - `opencode is still running`: nothing ended, but OpenCode's server was silent for too long. A high share under **time some work waited**
    means the machine stalled; OpenCode's log has the rest (`~/.local/share/opencode/log/opencode.log` in the chat's container).

- **The agent is stuck asking to run a command**: The project is in **Ask me first** mode: answer the card in the chat or under **Needs you**
 . Unanswered requests are denied after 30 minutes.

<!-- source: internal/core/machines.go:340-365; internal/core/tools.go:493-510; internal/core/images.go:121-155; internal/core/net.go:230-245; internal/core/permissions.go:16; runner/lost.ts -->

## Done, archive and deletion

- **Mark done refuses with a list of files**: The workspace holds unsaved work. Choose **Keep it** and ask the agent to commit and
  publish, or **Discard and mark done**.

- **`… is still working: wait for it to finish (or stop it) first`**: An agent in the tree is busy. Stop it (Ctrl+P → Stop) or wait.

- **`the project's main chat can't be marked done`** / **can't be deleted on its own**: The coordinator runs the project. Mark its agents done instead; it goes only with the
  project.

- **An archived chat wasn't deleted by retention**: Retention never deletes a chat with unsaved work or with commits that aren't yet in
  `sb/main`, its parent's branch or upstream. The chat says which. Bring it back to save the
  work, or delete it yourself.

- **The disk is still filling up**: Freed chats keep their branch and transcript. Switchboard removes only its own build
  cache: a project build's right after the build, the base image's once unused for a day; other build cache on the same Docker is left alone (`docker builder prune` clears all of
  it). Check `du -sh ~/.local/share/switchboard/threads` and `du -sh ~/.local/share/switchboard/registry`. On Docker 29
  fresh installs an image takes about its compressed size more on disk than its unpacked size (see
  [Data directory → Docker](reference/data-directory.md#outside-the-file-system-docker)).

<!-- source: internal/core/done.go:37-38,190-200; internal/core/cleanup.go (ErrDeleteMain); internal/core/retention.go; internal/core/env.go (PruneBuildCache) -->

## Git

- **`the chat didn't start: 1 of N repositories couldn't be checked out`**: The message names the
  repository, the server's copy it was cloned from, and what git said. `stopped after … s (its
  time limit)` means the disk was too busy or too slow for the clone: send the message again
  when less is running. Anything else (`exit code 128: fatal: …`) was already repaired and tried
  once more: check the server's free disk space, then **Resync** the repository in Project
  settings → General.

- **`the shared copy of … is damaged (or: missing) and can't be made whole again without losing work that isn't on its remote`**:
  The named branches' commits are gone from the server's copy and aren't on the remote. The
  branches were left as they are. Restore the repository from a backup. If somebody still has those commits, push
  them to the remote and **Resync**. To go on without them, remove the repository from the
  project, save, and add it again.

- **`it can't be replaced while running chats of the project use it`**: Stop the project's
  running chats, then **Resync** the repository.

- **`you have no checkout or branch to push`**: The coordinator can't push. Ask it to have an agent do the push or PR.

- **`remove the credentials from the URL and connect GitHub/GitLab in Settings → Git instead`**: Don't put tokens in repository URLs. Connect the host.

- **`the GitLab address must start with https://`**: GitLab connections need HTTPS.

- **`This repository is outside the allowed folders / hosts: add it in Settings or change it`**: The repository is a local path outside every local repository folder, or an address on a host that isn't public (a private, loopback or tailnet address, or a name such as `git.local`). If it's yours, add its folder or host in **Settings → Connections → Repositories**; otherwise change the address in project settings. A project saved before the policy shows this on the repository's row, and its chats don't start until it passes. See [Repository addresses](how-to/secrets-and-network.md#repository-addresses).

- **`http:// isn't allowed`, `git:// isn't allowed` or `a relative path`**: Use the `https://` address, or the full path starting with `/` (not `~`).

- **`could not clone …: SSH addresses are reached without this computer's SSH keys or agent`**: The server never lends your SSH keys to a typed-in address. Use the repository's `https://` address if it's public, or connect GitHub or GitLab and pick the repository from the connection.

- **A repository that clones in a terminal fails in Switchboard**: Switchboard's git has no credential helpers, `.netrc`, `url.insteadOf` rewrites or SSH config of yours, and doesn't follow redirects: give the address the host serves the repository at now, or use a connection.

- **`couldn't look up <host>`**: The server couldn't resolve the repository's host when it tried to clone or fetch. Check the address and the server's network.

- **Accept was refused: "doesn't contain the current base"**: The agent started before other work was accepted. Have an integrator agent merge its
  branch on top of `sb/main`, verify, and accept the integrator.

- **A warning says a branch "was changed outside Switchboard"**: An agent rewound `sb/main` or a published branch inside its container. Switchboard put it
  back; the warning names the chat that ran last.

<!-- source: internal/core/repopolicy.go; internal/core/upstream.go:39-70; internal/core/tools.go:353-356; internal/core/env.go:250-259; internal/core/connections.go:356-358; internal/core/base.go:194-214,320-322 -->

## Connected tools

See [Connect Jira, Linear, GitHub and other tools](how-to/connect-tools.md).

- **The dialog stays on "Waiting for the browser…"**: The browser couldn't come back to `http://127.0.0.1:33418/callback` on this computer (you signed in on another device, or something blocked the address). Press **Paste the address instead**, copy the whole address the browser ended on (it starts with `http://127.0.0.1:33418/callback?code=`) and paste it. The page itself may not load; that's fine.

- **`Port 33418 is in use: close what uses it and try again`**: A server signing in with a client ID registered for a fixed address — one you registered, or Switchboard's own for services like ElevenLabs — must sign in through port 33418, and another program has it. Close that program (or a sign-in still waiting in another Switchboard window) and try again. Servers that register on their own (Jira, Linear) fall back to another port.

- **`that address answered like a webpage, not an MCP server: …`**: The address is a page of the service's website — often its docs page — not the MCP endpoint. Use the endpoint address the service documents: ElevenLabs', for example, is `https://api.elevenlabs.io/v1/mcp`, not `https://elevenlabs.io/mcp`.

- **`this address isn't public: connected tool servers must be on the public internet`**: The address points at your LAN, your tailnet or this computer (or its name resolves to one). Only servers on the public internet can be added for now.

- **`the address must start with https://`**: Plain `http` isn't accepted. Use the server's `https://` address.

- **`The service doesn't offer a way to register: enter a client ID`**: The service (GitHub, for one) doesn't let apps register themselves. Register an OAuth app with it, with the callback `http://127.0.0.1:33418/callback`, and enter its client ID in the dialog. For GitHub, a personal access token is simpler. (Services that accept client ID metadata documents instead — ElevenLabs — don't ask for one.)

- **`the service refused to register Switchboard (…): enter a client ID instead`**: The service has a registration endpoint but turned Switchboard away. Register an app by hand, as above.

- **`the service's sign-in server changed (now …): enter the client ID again for it`**: The server now sends you to a different sign-in service, and a client ID belongs to the service it was registered with. Register the client there and enter its ID again.

- **"Jira needs you to sign in again" in Needs you, or Sign in again on the row**: The service stopped accepting the sign-in (revoked, expired, or a password change). Press **Sign in** and go through the browser again; the items close by themselves. After a backup restore every browser sign-in shows this, with "Restored from a backup: sign in again".

- **`the sign-in came back from an unexpected server and was refused; sign in again`** or **`…came back without its issuer…`**: The answer the browser brought back didn't name the sign-in service Switchboard started with (a protection against one service's answer being passed off as another's). Nothing from it was used. Start the sign-in again; if it keeps happening, check you're signing in on the service's real page.

- **`this sign-in expired or was already used; sign in again`**: A sign-in has to finish within 10 minutes, and its address works once. Start again.

- **`that doesn't look like the address the browser ended on (it has ?code=… in it)`**: Paste the whole address from the browser's address bar after you approved, not the sign-in page's address.

- **Key refused**, or **`the server refused the key: check it and try again`**: The key or token is wrong, expired or lacks access, or it's sent the wrong way (check **Sent as** and **Header**; some services want the raw value, not "Bearer"). In Settings → Connections, **Replace key** on its row takes a new one (the old one is never shown).

- **"Needs more access: …" on the row, or an agent says the sign-in "doesn't allow this (it needs the scope …)"**: The service refused a call because your sign-in lacks that permission. Sign in again and grant it (on Atlassian, the `v2` endpoint asks for more scopes), or use a token with more access.

- **`couldn't reach the sign-in service; try again shortly`**: Renewing the sign-in failed for a network reason. Switchboard keeps the sign-in and retries; nothing to do unless it lasts.

- **Can't be reached on the row**: The server didn't answer. Press the retry button; check the address and that the service is up.

- **Agents say `connected tools are unavailable: this project has no network access`**: The project's network policy is **No network**. Choose Allowlist or Full internet to use connected tools.

- **An agent doesn't seem to know a tool exists**: The tool may be **Off** (agents don't see Off tools), or the server is switched off for the project. Check Project settings → Network & tools → Connected tools → Choose tools. If the service added tools, press **Read its tools again** on the server's row in Settings.

- **`this tool needs interactive input, which Switchboard doesn't support`**: The tool wants to ask you something mid-call. Switchboard doesn't support that; use another tool or do that step yourself.

- **`… didn't answer within …: whether the call ran is unknown (it was not sent again)`**: The call timed out. Check on the service whether it happened before asking the agent to try again. A slow server can get a longer timeout (up to 300 seconds) with `PATCH /api/v1/mcp/servers/{id}` and `timeout_s`.

<!-- source: internal/core/mcp.go; internal/core/mcpoauth.go; internal/core/mcpclient.go; Sh1d0w/switchboard:src/McpConnect.qml, McpConnections.qml -->

## Machines

- **The setup waits at "Tailnet Lock is on: waiting for one of your signing devices to sign this computer"**: the computer
  signed in, but your tailnet holds new devices back until they're signed. Run the command the app shows on a signing
  device (`tailscale lock status` lists the trusted keys; one marked `(self)` is that device). Tailscale's admin console
  gives the command too: **Machines**, the locked-out device, **Sign machine**. The setup continues on its own; after 30
  minutes it gives up and **Try again** starts over. "Waiting for an admin to approve this computer" is device approval:
  approve it under **Machines**. **Sign from this computer** stays greyed with "Waiting until this computer sees it on the
  tailnet…" until this computer's Tailscale lists the new device as held back (seconds, usually). "This computer no longer
  sees … waiting to be signed" means another device answered to that key by the time of the click: nothing was signed;
  check which device it is before signing.

- **A machine stays offline**: On the machine: `systemctl --user status` for the agent's service and its log. It needs to
  reach the control plane's public URL over HTTPS, or over plain http to its mesh address (with `SB_PLAIN_OK=1` in its env file).

- **`tailscale status` says "/etc/resolv.conf overwritten", or a machine can't resolve the server's `*.ts.net` name**
  (Debian with `dhcpcd`): set the machine up again, or run only the DNS part on it:
  `curl -fsSLO https://raw.githubusercontent.com/Sh1d0w/switchboard-core/main/internal/setup/setup-host.sh && sh setup-host.sh dns`.
  It moves DNS to `systemd-resolved` ([why](how-to/networks.md#dns-on-debian)); the file from before stays as
  `/etc/resolv.conf.before-switchboard`.

- **`the route to 10.8.0.1 goes through eth0, not a mesh this computer can trust`** / **`The route to … isn't through a mesh
  interface`** (a machine, its installer or the install command): plain http to the server's mesh address would leave
  through the LAN (the mesh is down, or the LAN uses the same range). Bring the mesh up on the machine (`ip route get <address>`
  must show the mesh's interface) and try again. `swbctl machine check` shows what the machine service sees.

- **`Not sending anything to … over plain http: … Is the mesh up on this computer?`** (the app): the same, on this computer.
  The app reconnects by itself once the route goes through the mesh again. With a Tailscale or Headscale **exit node** on,
  `tailscale0` routes the internet and plain http to `100.x` is refused: turn the exit node off or use https.

- **`… is a tap device`**: ZeroTier's interfaces (and VMs') are taps. For a private ZeroTier network of your own devices,
  `setup-host.sh server mesh zt…` adds `-allow-tap`; by hand, add it to the service's flags.

- **`… isn't on a private ZeroTier network`**: The setup refuses a public ZeroTier network, which anyone may join. Make the
  network private in ZeroTier Central (or your controller).

- **`SB_SERVER must be https …, or http to a mesh address`**: The machine was given a plain-http address the agent won't send
  its token to: a name, a public address, or a mesh address without `SB_PLAIN_OK=1`. Use the install command from **Add a
  machine** as shown (it includes `--plain-ok` when the server's main address is a mesh listener's).

- **Settings → Machines says this server is reachable on its own computer only**: It's a Local only or SSH-tunnel server. See
  [Add machines](how-to/add-machines.md#before-you-start).

- **A Mac's machine is offline**: see [Use a Mac as a machine](how-to/mac-machines.md#when-something-is-wrong).

- **`Machines in the pool are x86-64 for now`** (or `Switchboard machines are Linux x86-64 for now`): the server is older
  than the setup for arm64. Update it, then add the machine again.

- **`Failed to connect to user scope bus via local transport: Operation not permitted`**: an older installer, started from
  another user's session (`su` without `-`) or before your user's own systemd ran. Update the server and run the install
  command it shows again.

- **`<user>'s own systemd doesn't answer`**: restart the computer and run the setup again.

- **Names stop resolving on a Debian machine a few minutes after its setup** (`Could not resolve host`): an older setup
  lost the router's DNS servers when an IPv6 router advert without any came. `sudo dhcpcd -n <its interface>`
  brings them back for a while: run the install command from Settings → Machines right after it, and they stay.

- **`The server refuses this machine token`**: the machine was removed from the pool, or its token was replaced. Add it
  again and give the setup the new token.

- **`<server> didn't take this machine within 2 minutes`**: the service runs but isn't in the pool. The message ends
  with the last line of its log; more with `journalctl --user -u switchboard-machine`.

- **Docker for agents: `Not here: no KVM: no /dev/kvm (…)`** at the end of the setup: the machine is in the pool, and only
  Docker inside its chats is missing. In the brackets is what to change: a setting of the VM on the computer it runs on, or
  of the computer's firmware. Run the setup again after that.

- **A machine doesn't finish its update**: when it couldn't put the server's version in place (its folder isn't writable,
  the signature doesn't check out), it tries again every 5 minutes, and Settings → Machines says why from
  the next try. A machine on 1.26.0 or older gives the reason only in its log: `journalctl --user -u switchboard-machine` on the machine.

- **A machine shows "updating itself", then "offline"**: on 1.26.0 or older, a download that stalls on an open connection is
  waited on for ever. The last line in its log is then `this machine runs a different Switchboard (…)`. Restart its service:
  `systemctl --user restart switchboard-machine`. Newer ones give up after a minute without
  data (3 minutes without any answer) and try again.

- **`pulling the image from the control plane: …`** (a chat on a machine doesn't start): the machine pulls each chat's
  image from the server's image registry. Check that the machine reaches the server (it's online in **Settings →
  Machines**), that the server has disk space left (the registry is in `~/.local/share/switchboard/registry`), and that
  the chat is placed on that machine: a machine may read a project's image only while a chat of that project lives there
  (otherwise the registry answers `no chat of this project runs on this machine`). A `connection refused` to
  `127.0.0.1:<port>` means Docker can't reach the machine agent's loopback proxy: Docker must be the machine's own system
  daemon, not rootless Docker, Docker Desktop or a remote Docker host (the same goes for `pushing … to the image
  registry` on the server). The machine agent's log names what failed.

- **A chat on a machine is slow to start after a new image**: The machine pulls the new layers from the server once. Only
  what changed travels (a new bootstrap script moves just the project's layer; the base image comes once per Switchboard
  version), and the next chat of the project there starts with no transfer.

<!-- source: internal/setup/setup-host.sh; internal/core/machines.go:29-32; internal/machine/images.go (pullImage); internal/core/machineapi.go (/machine/v1/registry/) -->

Still stuck? Check the [FAQ](faq.md), or the server log with `journalctl --user -u switchboard`.
