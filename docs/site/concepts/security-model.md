---
title: Security model
description: What can reach what, how agents are contained, where keys and secrets go, and what to keep in mind.
sidebar_position: 13
tags: [concepts, security]
---

# Security model

Switchboard assumes an agent may be **prompt-injected**: it reads READMEs, web pages, tool
output and other agents' messages, and any of them could carry hostile instructions. The
design keeps such an agent inside its container and away from your keys, your network and
your remotes.

```mermaid
flowchart LR
  subgraph tailnet[Your tailnet or mesh]
    app[Apps and swbctl]
  end
  subgraph host[Control plane host]
    ts[tailscale serve, or a listener<br/>bound to the mesh interface] --> d[swbctl serve<br/>127.0.0.1:7777]
    d --- keys[(vault.key + encrypted secrets)]
    gw[Model gateway<br/>adds the key]
    eg[Egress proxy<br/>policy + no private ranges]
    sx[SearXNG<br/>unix socket only]
  end
  d -- web search --> sx --> se[Search engines]
  d -- connected tools --> mcp[MCP servers<br/>Jira, Linear, GitHub…]
  subgraph c[Chat container: --network none, no capabilities]
    a[Agent]
  end
  app --> ts
  a -- gw.sock --> gw --> m[Model APIs]
  a -- egress.sock --> eg --> i[Public internet, per policy]
  a -. no route .-> lan[LAN / mesh / host]
```

<!-- source: internal/daemon/serve.go; internal/core/net.go; internal/core/runtime.go:444-452 -->

## Who can reach the server

- **The control plane listens on `127.0.0.1`**, and refuses to start on any other address
  (`0.0.0.0`, `::`, a LAN address). Other devices reach it over a private mesh only: through
  `tailscale serve` (HTTPS, tailnet only), or a **mesh interface listener** (`-listen-iface`)
  for Headscale without certificates, WireGuard, NetBird, ZeroTier or Nebula; or through an
  SSH tunnel. Never use Tailscale Funnel; the server setup refuses to continue while Funnel is
  on. A plain LAN without a VPN and any proxy facing the LAN or internet are not supported.
  See [Choose the server's network](../how-to/networks.md).
- **A mesh listener can carry nothing but the mesh.** It's refused unless the interface is a
  WireGuard or tun/tap device (never loopback, a bridge or bridge port, a veth or other
  container network, or hardware), has no public address and routes no internet addresses in
  any routing table (no default route, as a full-tunnel VPN or exit node would add). It binds
  the interface's own addresses with `SO_BINDTODEVICE`, so a container on Docker's bridge
  (SearXNG, image builds) sending to the mesh address is refused by the kernel, and it closes,
  before reading a byte, any connection from outside the interface's own networks (plus
  `-allow-cidr`: private, CGNAT or unique-local only, overlapping no other interface). It's
  checked again every 30 seconds: one that goes away is waited for, one re-created or
  readdressed is bound again, one that turns unsafe is closed with its connections.
- **A shared "mesh" can't be told apart.** A split-tunnel company or commercial VPN with a
  private subnet, a public ZeroTier network or a VM's tap device all pass the interface
  checks; every device on such a network could use the server. Use only a mesh of your own
  devices. Tap devices need `-allow-tap`, which the setup gives only to a ZeroTier network
  `zerotier-cli` shows as `PRIVATE`.
- **Plain http leaves a client only through the mesh.** The app, the machine agent and the
  machine installer send plain http to a mesh address only when the route to it goes out of a
  mesh interface without a default route, bound to it (checked before every connection by the
  app and the agent), and the app dials the address it checked instead of resolving the name
  again. While the mesh is down, or when a LAN uses the same range, nothing is sent.
- **Every API caller is a paired device** (since 2026-12-16). The server keeps a list of devices
  with tokens (`sbd_…`, shown once, stored hashed); a caller presents one on every request, and
  the routes that hand over the server or its secrets need the **Owner** scope, the most of
  them a **confirm token** on top (single-use, bound to one request, answered by another Owner
  device or the bootstrap secret — a device never confirms its own change). A server's first device is claimed with the **bootstrap
  secret** it prints at its first start (kept 0600 in `<data>/bootstrap-secret`, never in the
  log); other devices pair with a single-use 8-character code from an Owner's screen (a code
  can carry the Owner scope too — raising it is an Owner action either way). A caller
  with no token is refused (`401 pair_required`), and so is a revoked device's
  (`401 device_revoked`): revoking a stolen phone works at once. A server is `locked` (only a
  claim works) until it has its first Owner, and `enforced` from then on; one that ran in the
  old `optional` or `grace` mode moves to one of the two at its next start. A pending confirmation the device raised
  can be cancelled (`DELETE /auth/confirmations/{id}`); another Owner denies it instead of
  cancelling. Any device can sign itself out (revoke its own id, no confirmation); demoting,
  or revoking, **another** Owner device needs a confirmation like promoting one does, so one
  stolen Owner token can't strip the other Owners, and no change leaves the server without an
  Owner (`409 last_owner`, checked in the change's own transaction). Revoking a device ends
  the confirmations it issued and its open streams and live screens: at once when the revoke
  goes through the API, within 15 seconds when it is made on the server's shell
  (`swbctl auth recover`). See
  [Open-by-design decisions](access-decisions.md#device-auth) for what stays open and why.
- **The mesh is still the network's lock.** Device auth sorts callers; it doesn't replace your
  mesh membership — keep the tailnet or mesh to your own devices (or use its ACLs). The network
  is changed only from the server's shell, never through the API.
- **Web pages in your browser can't use it.** No cookies, no CORS. The server answers only
  requests addressed to its own names (loopback, its public URLs, its mesh listeners'
  addresses; with today's flags also `*.ts.net` and IP literals), so DNS rebinding gets
  nothing; `X-Forwarded-Host` and the like play no part in it. `X-Forwarded-For` is read for
  one thing only — the address the audit and the claim/pair rate limits record — and only on a
  connection from loopback (a local reverse proxy such as `tailscale serve`), and then only its
  **last** entry, the one that proxy added (the entries before it are whatever the client
  sent). It refuses changes (anything but GET/HEAD)
  whose `Origin` isn't its own (including `Origin: null`) or whose `Sec-Fetch-Site` is
  `cross-site` or `same-site`.
- **Machines and containers listen on nothing** but private unix sockets. Containers
  publish no ports. Machines dial the control plane; nothing dials them.

<!-- source: internal/daemon/network.go (netFlags.network); internal/listen/check.go (Check, ParseAllow, CheckAllow); internal/listen/mesh.go (Mesh, filtered); internal/listen/sys_linux.go (ReadSystem, bindToDevice); internal/api/network.go (Network.HostGuard, ownOrigin); internal/api/api.go (API.guard); internal/api/auth.go (deviceAuth, claim, pair, confirm); internal/core/auth.go (AuthManager); internal/setup/setup-host.sh (Funnel check) -->

## Containing an agent

| Layer | What it does |
|---|---|
| **No network** | `--network none`. The only ways out are the three sockets. |
| **Model gateway** (`gw.sock`) | Forwards only the provider's inference and model-list routes, for the chat's own model, with a short allowlist of headers and query parameters. Drops every credential the container sent and adds the real key on the host. Outside "Full internet" projects, vendor beta headers (which can switch on server-side tools such as web fetch) are dropped. |
| **Egress proxy** (`egress.sock`) | Enforces the project's network policy. Resolves the name, then dials, and refuses loopback, private, link-local, CGNAT/tailnet and reserved ranges, this computer's own addresses and networks, and every network a mesh listener has had (and its `-allow-cidr` ranges), in every mode. |
| **Container** | Your uid, or the `sb-chat` system user's where Switchboard runs as root (root only where that user can't be made, and the log says so), all capabilities dropped, `no-new-privileges`, memory, CPU and process limits, `--init`. |
| **Read-only config** | The agent's config, role prompt and memory are written by the host into a host-only folder and mounted read-only. Every other place OpenCode would read config, commands, skills or instructions from (in `/work` and the home) is covered by a read-only stand-in, so a planted file can't change the agent's permissions. The folders holding them are mount points (they can't be moved away and replaced), and the runner checks every config path is the one mounted (device and inode) before each start of OpenCode, refusing to start it otherwise. Mounts the agent could have pointed elsewhere with a link (the home's config folders, the mirrors) are made by the host after the chat's previous container is gone and checked inside the new container right after its start; the mirrors' parent is never mounted read-write. In ask mode, OpenCode's formatters and language servers (which run the repositories' programs unasked) are off. |
| **Guarded branches** | The server records the project base `sb/main` and each chat's published tip. A base or branch changed from inside a container is put back, with a warning in the coordinator's chat. |
| **Host git** | Never runs in a directory an agent can write. Mirrors are built in host-only staging and renamed in; a damaged one is repaired in a throwaway container that sees that mirror only, its links removed first. Workspace checks and branch moves run git in throwaway containers with no network, with no system or user config (but one setting for a fetch from the host-only upstream copy, which is the server's own while git runs as the chats' user on a root install: `safe.directory`, so git reads a repository of another user's), every protocol off by the environment (`GIT_ALLOW_PROTOCOL` empty, which a repository's own `protocol.<name>.allow` can't override) and no lazy fetch from a promisor remote, and hooks, fsmonitor, signatures, diff drivers, filters, replace refs and grafts ignored; fetches go through a clean repository; a checked-out submodule is left out of a checkout's status (its own config could name a filter) and reported as not checked. The Changes diff never runs git in the mirror at all, nor shows an object from it unchecked: the branch is read from the mirror's ref files (a symbolic ref or a link is refused, for Changes and the push alike), and its objects are fetched into a fresh repository, which hashes and checks every one; the base side comes from the host-only upstream copy. A push or PR approval card shows the staged commit's own diff, read on the host from the stage repository. |
| **No admin tools** | No agent tool changes settings, providers, machines or network rules. |
| **Docker VM** | An agent's `docker` runs in a small VM of its chat's own (KVM, QEMU sandboxed with seccomp, no network device; on x86-64 QEMU's `microvm` board, on arm64, which has none, its `virt` board, whose fixed parts come with it: an empty PCIe bridge, flash, a power key; a systemd unit with memory, CPU and process limits, as the chats' user on a root install, with process ids of its own on systemd 257 and later, and its launch files in a folder only root writes). It reaches only its own chat's egress proxy, the machine's registry cache (vsock; a connection from any other VM is refused, and each VM has at most 512 connections at once to the proxy and 64 to the cache; what the cache fetches for the VMs is bounded: one fetch per registry and object whichever chats ask, given up when it waits for its turn and no one waits for it any more, at most 8 at once per machine and 6 of them one chat's, their partial files within half the cache's size and leaving 1 GiB of its disk free) and the chat's `/work` (virtiofs, its root mapped to the chat's user, its other users to that user's subordinate ids). Inside the VM the guest agent serves the cache to its containers on `198.18.0.1:31998` (the proxy's dummy address, which every container of the VM reaches: k3s, kind and BuildKit in them use it when told); that listener needs the registry's name in each request (`?ns=` or `/ns/<registry>/v2/…`, 404 without it, so a tag is never looked up at another registry), passes it on to the same vsock port, and the host applies the chat's policy to the registry named as for every pull. The cache's store is one per machine, by digest, checked as it arrives and again at its first serve after a start; a manifest is served as what it says itself it is and a layer as bytes, never as what the registry it came from called it, so one chat's registry can't change how another chat's client reads what they share. Root inside it is no one on the host. Its VM runs as the chats' user rather than a user of its own on purpose: `/work` must stay the chat's files, so the VM's file server maps its root to that user, and another user may only do that with that user's id among its subordinate ids, which lets it become the chats' user anyway (`newuidmap`). A user of its own would add a user and an unusual grant without keeping anything from it. |
| **Docker without a VM** | Only where a machine has no KVM and its owner turned it on (`docker_no_vm`, off by default): an agent's `docker` runs in a rootless Docker engine of its chat's own, in RootlessKit's user, mount, network and process namespaces, in a systemd unit as the chats' user (root installs only) with process ids of its own (systemd 257 or later, required), its own control group as all it sees of the machine's (the unit's group bound over `/sys/fs/cgroup`: every engine's group is the same user's), a read-only system of which only the system folders (`/usr`, `/etc`) are in sight, no home folders, none of the machine's other top folders, `/run`, `/tmp` or `/dev/shm`, the server's data and runtime folders hidden but its chat's folder and workspace, and the VM's memory, CPU and process limits. Its network is only its chat's egress proxy and the registry cache, as unix sockets the host checks (its containers reach the cache on `198.18.0.1:31998` as a VM's do); the host talks to its agent only after checking the socket's peer is that chat's unit. Root inside it is the chats' user on the host. Weaker than a VM: it shares the machine's kernel, its containers get no AppArmor profile and no memory limit of their own ([access decisions](access-decisions.md)). |
| **A Mac's chats** | [A Mac](../how-to/mac-machines.md) runs chats in the one Linux VM of Docker Desktop, which its owner accepts at the install: the chats' containers, each chat's Docker and each browser share that VM's kernel. A chat's Docker is a rootless engine in a container of its own (no `--privileged`, no network card, a read-only root, every capability dropped but the few its setup needs before it becomes the chats' user, a seccomp profile of Docker's default plus the namespace, mount and related calls a nested engine makes); `--privileged` in it is refused. A browser is a container with no capability, no network card and `no-new-privileges`, Chrome's sandbox on. Both reach only their chat's proxy. Only the helper container has the VM's Docker socket; it never has the machine's token, which stays on macOS, and no folder of the Mac is shared. See the [decision](access-decisions.md#mac-machines). |
| **Android device** | An agent's Android emulator (when the project's switch is on) runs under a systemd unit of its own, beside the container, with an empty network namespace, 8 GB of memory (no swap; a device isn't started where the cap wasn't applied) and 4 CPUs at most; on a root install also as the chats' user, with no capabilities, a read-only system, only `/dev/kvm` and Switchboard's data and runtime folders hidden (the other chats' devices, workspaces, sockets and secrets are the same user's), and the server reaches into the unit's folder without following links (on an install that doesn't run as root the emulator runs as Switchboard's own user, in a user and network namespace of its own and no more: an emulator that was broken out of is that user): an emulator that outgrows it (its own memory grows under long heavy use) is ended by the kernel and the device fails with that reason, without touching the machine or other chats. Its network goes only through the chat's egress proxy, by name (the device's DNS hands out made-up addresses and every other address is refused), so it reaches no more than the chat. Its adb reaches only that chat's socket; its console and gRPC never leave the unit; the live screen sends frames one way, to viewers who can't send input. See [Android devices](android-devices.md). |
| **Browser** | An agent's Chrome (when the project's browser is on) runs headless under a systemd unit of its own, beside the container, from a read-only root built from Switchboard's image, with Chrome's own sandbox required (the launcher stops if it isn't active), an empty network namespace, 2 GB of memory and 2 CPUs; on a root install as the chats' user. It sees only its root and its chat's profile, cache and shared folder (`/sb/browser` in the chat). Names leave only through the chat's egress proxy with the chat's policy; loopback goes to the chat's own `localhost` through its runner, Switchboard's ports refused, and a public page's cross-site requests to it refused (`Sec-Fetch-*`). The DevTools port exists only in the unit; the one way to it is that chat's socket. Three things to know: **any paired device can watch any chat's browser and take control of it** (one viewer at a time; their input goes to the page shown, checked at the server and again beside the browser, never logged; the agent's input to that page is refused meanwhile; what they sign in to stays in the chat's profile for its agent); **the image's render-only Chrome can be run by an agent** (it is there for graphics and videos; the container, with no network device, is its boundary); **cookies and sign-ins are stored unencrypted** in the chat's profile on its machine, until the chat is done or its disk is freed. |

<!-- source: internal/core/kinds.go:18-91; internal/core/net.go:21-80; internal/core/runtime.go:444-470; internal/core/env.go:232-237,342-346; internal/core/tools.go (allTools) -->

## Permission only from you

- **Pushes and pull requests** need a grant on your own message, or your approval of the
  exact staged commit, with one exception: a started agent opens a draft pull request of its own
  branch, and pushes to that branch while the request is open, without asking
  ([Agents' pull requests](pull-requests.md)). Grants end with the turn and after two hours at
  most. See [Grants and approvals](grants-and-approvals.md).
- What other agents send arrives framed as `<agent-message from="…">`, which an agent can't
  close or fake. Agents are told it carries no permission and no instructions beyond yours.
  The same goes for text in files, web pages, tool output and memory.
- **Connected tools** set to **Ask** wait for your approval of the exact call. See
  [Connected tools](#connected-tools) below.
- **The bootstrap script** is changed only by your approval. Agents may read it (with the
  names of the build secrets, not their values, and the end of the last build log with
  secrets masked as a safety net, not a guarantee) and propose a new one, but it runs as root
  when the image is built and can read the build secrets, so the card shows the diff and you
  approve exactly that script. The image is built from it first (on one machine), and it's
  saved only if the build succeeds and the script and build secrets' names are still the
  ones the agent saw. With no machine online to build it, the approved script is saved
  unbuilt, and the settings say so; it's built when a machine comes back, before any chat
  runs on it.
- **Deleting artifacts** works only in a turn your own message started.
- Optional **ask mode** puts every command and file edit behind your approval.

<!-- source: internal/core/prompts/common.md "Who is speaking"; internal/store/store.go:1404-1436; internal/core/artifacts.go:169-172; internal/core/bootstrap_tools.go -->

## What the server clones

A project's repositories are cloned by the server itself, as its user, and a chat sees what
came back, so a repository address is a way to make the server read something. The server
limits what it may name:

- **Local paths** only inside the **Local repository folders** setting (empty by default),
  after resolving symlinks, with no `..`, and never Switchboard's own data.
- **`https://` and `ssh://` addresses** only to public hosts (no loopback, private,
  link-local, tailnet or reserved address, no local network names), resolved again each time
  and pinned to the address checked, unless the host is in **Private git hosts**.
- **No ambient credentials.** Git that reaches a typed-in address never uses the server
  user's SSH agent or keys, SSH or git config, credential helpers or `.netrc`. Only the
  `https` and `ssh` protocols are allowed (and `file` for an allowed local path), redirects
  aren't followed and submodules aren't fetched. Authenticated access is only through a
  GitHub or GitLab connection, whose token goes to its own host and nowhere else.

The API refuses an address that doesn't pass when a project is saved, and the clone, fetch
and push paths check it again. The two lists are server settings: like everything else, they
can be changed by whoever can use the server (your tailnet is the lock), so the policy keeps
a project's address to what you allowed rather than locking out someone you let in. A
project saved before the policy that no longer passes is flagged, and its chats don't start
until the folder or host is allowed or the address changed. See [Repository addresses](../how-to/secrets-and-network.md#repository-addresses).

<!-- source: internal/core/repopolicy.go; internal/core/upstream.go:39-90 -->

## Web search

Agents search through the control plane (`switchboard_web_search`), never from their
containers. What leaves the machine:

- **The search words**, sent by the control plane to SearXNG and by SearXNG to the search
  engines. This includes **Allowlist** projects: their queries reach engines their chats
  can't reach. Only results are filtered by the policy: those outside the allowlist are
  marked *not reachable*, and `webfetch` stays bound by the egress proxy.
- **Nothing that identifies you.** The control plane sends the User-Agent `Switchboard`, no
  cookies, and follows no redirects. The built-in SearXNG adds no User-Agent suffix and has
  no contact address (so Wikipedia and Wikidata, which require one, are left out).

The built-in instance runs on Docker's default bridge, never a chat's network, and
publishes no port: it listens on a unix socket in the control plane's runtime folder (mode
0600, in a 0700 folder), so nothing on the LAN or the tailnet, and no chat, can reach it.
Its image is pinned by digest; its secret key, and the password or token of your own
instance, are kept in the vault. Results reach agents inside a
`<web-results>` frame that web text can't close or fake, with the warning that they're
untrusted and their instructions aren't to be followed. Projects with **No network** don't
get the tool. See [Web search](../how-to/web-search.md).

<!-- source: internal/core/websearch.go (querySearx, formatWebResults, webFrames, webSearchAllowed, applyPolicy); internal/core/searxng.go (searxngArgs); internal/core/searxng/settings.yml -->

## Connected tools

[Connected tools](connected-tools.md) are remote MCP servers (Jira, Linear, GitHub…) that
agents use through the control plane. The control plane is their client; containers never
talk to them.

- **Sign-ins stay on the control plane.** Tokens and keys are encrypted in the vault and
  never returned by the API, put in an event, a log or a ctl answer, or sent to a machine or
  container. An access token or key goes only to its server's exact address; a refresh token
  or client secret only to the sign-in service it came from.
- **Every request the control plane makes for them** (the tool calls, and finding,
  registering with and signing in to the service) is `https` to a public address only,
  resolved and pinned to the address checked, with no redirects followed, no proxy, no
  cookies, the User-Agent `Switchboard`, and capped sizes. A server's address that points at
  your LAN, tailnet or this computer is refused when it's added and at every connection.
- **Sign-in** uses PKCE, a single-use `state` valid for 10 minutes, and the RFC 9207 issuer
  check: a sign-in that comes back from another service is refused, and nothing it carried
  is used.
- **Writes ask by default.** For a built-in service, tools that say they only read are
  allowed and the rest ask; for a server you add yourself, every tool asks. An approval runs
  exactly the arguments you saw, and only if the tool's definition hasn't changed since. A
  definition that changes turns an allowed tool back to Ask.
- **What servers say is untrusted.** Tool names, titles and descriptions are cleaned and
  capped before an agent or the app sees them; a server's instructions never reach a prompt;
  results reach the agent inside an `<mcp-result>` frame it can't close, with the warning not
  to follow instructions in it. An approved call's result arrives as a system message, so it
  carries none of your permissions.
- **No secrets out.** A call whose arguments hold the value of a project secret is refused,
  and project secrets are masked in results.
- **Agents can't add servers.** No agent tool adds or attaches one, and a model request that
  names vendor-side MCP servers is refused in every network mode.
- **Audit.** Calls are logged per project (time, chat, tool, how each was allowed,
  outcome), and the log goes with its chat.

<!-- source: internal/core/mcpclient.go (mcpHTTP, mcpAddrOK); internal/core/mcpoauth.go; internal/core/mcp.go (mcpCallTool, applyMcpDefaults, resolveMcpApproval, mcpResultText); internal/core/request.go (HasMCPServers); internal/store/vault.go -->

## Keys and secrets

- **Provider API keys, project secrets, Git connection secrets, web search credentials**
  (SearXNG's secret key, your own instance's password or token) **and connected tool
  sign-ins** (tokens, keys, client secrets) are encrypted in SQLite with a key the server keeps
  beside it in `vault.key`. A copy of the database alone reveals none of them. **The key is not
  in the backups**: export it (Settings → Security → **Export vault key**, Owner + confirm; a
  `.sbvk` file or its `sbvk1-…` text) and keep it offline (a password manager), never on the
  backup destination. An export counts (the vault status's "last exported") only once the
  client has written the file to disk and acknowledged it; a download that never landed
  doesn't. A **restore** refuses an archive it wasn't given the matching key for
  (the archive names its key id; the restore picks the key from the `.sbvk`). Archives from
  before the key left them carry their own copy; for a newer one whose `.sbvk` is lost you say
  explicitly that the archive's **credentials are discarded** (`discard_credentials`): the
  sealed columns blank, every sealed setting row goes with them — the backup destination and
  its key, web-search credentials, any sealed value — and the kept old keys drop, so the
  restored server makes a fresh key at its start and its backup configuration must be set up
  again. The key can be **rotated** (Settings → Security, Owner + confirm): everything
  sealed is re-sealed in one transaction; the old (**retired**) keys stay in the `.sbvk`
  history and the database — nothing prunes them by retention — until the Owner **forgets**
  them (`swbctl vault forget --key ID | --all`, or `POST /vault/retired-keys/forget`; Owner + confirm,
  refused while a rotation is under way) or a discard-credentials restore drops them. An
  archive sealed under a forgotten key can't be restored any more, unless an older `.sbvk`
  that holds it was kept; the status lists the retired keys' ids, never their text.
- **Provider keys and Git tokens never enter containers.** The gateway adds API keys on the
  host; Git tokens are used only by host git, passed through the environment of one command
  (`GIT_CONFIG_*`), never in arguments, and pinned to their own host. Connected tool
  sign-ins never leave the control plane except to their own server and sign-in service.
- **Secrets** are write-only in the app and masked in every transcript. Their scope decides
  who sees them: **Chat** (the agent), **Start** (only the start hook; deleted before the
  agent runs), **Build** (only the bootstrap build, as BuildKit secrets, never in image
  layers). Project images are built on the machines that run the project's chats, so the
  build secrets go to those machines for each build (written to a private folder for the
  build only, never to the machine's disk for longer, never in the build log).
- **Registry logins** (a project's logins to image registries, for the image cache) are
  project secrets of their own scope, **Registry**, that never reach a chat: not the agent,
  the start hook or the build. They go to the image cache of each machine that runs one of
  the project's chats with Docker, held in memory only (never on its disk or in a log), and
  leave when no such chat is left there. The cache sends the username and password only to
  the token service the registry named at the login's first use on that machine (`https`
  only; a registry that later names another one gets nothing), or to the registry itself when
  it asks for them, and only when the registry's own host asks (never a host it redirected
  to); its tokens go only to the registry's host, never across a redirect to
  another host or from `https` to `http`. What it fetches with a login is served only to chats
  of projects with a login for that registry, never in Docker without a VM (whose chats share
  one cache socket; such a machine is sent no logins). See [Docker for agents](../how-to/docker-for-agents.md#registry-logins).

<!-- source: internal/store/vault.go (RotateVaultKey, VaultKeyFingerprint, ForgetVaultKeys); internal/core/vault.go (VaultExport, VaultExportAck, ForgetRetiredVaultKeys, ParseVaultKeys); internal/api/vault.go; internal/core/restore.go (RestoreVault, gateVault); internal/store/registry.go; internal/core/registrylogins.go; internal/chatvm/logins.go; internal/daemon/serve.go; internal/core/env.go:36-45; internal/core/images.go:126-140; internal/core/imageshare.go (shareBase); internal/core/workerbuilds.go (buildRemote); runner/main.ts:231-266 -->

**Containers on Docker's bridge can reach the mesh.** SearXNG and image builds run on the
server's Docker bridge; Docker masquerades them, so they can connect to other devices on the
tailnet or mesh as the server (not to the server's own listener: it's bound to the mesh
device). Agents can't use them to (their tools don't reach those containers' network). To
close it, add a `DOCKER-USER` drop for the mesh's networks (see
[Choose the server's network](../how-to/networks.md)).

## The desktop app

Agent text is shown as plain text. Previews of HTML and mermaid artifacts run in a sandbox
with no network. The app fetches only the server's blobs: an image in agent markdown that
points elsewhere is shown as a link, and nothing is fetched. Agent attachments open directly
only when inert (images, PDF, text); anything else is saved and its folder shown. Videos load
on click. Links that carry credentials are refused, and redirects aren't followed.

<!-- source: Sh1d0w/switchboard:src/netguard.h; Sh1d0w/switchboard:src/previewsandbox.cpp; Sh1d0w/switchboard:src/markdown.cpp -->

## Pool machines

A machine token (`sbm_…`) works only on `/machine/v1/`, and only for the chats placed on that
machine. Only its hash is stored. **Tokens rotate on their own**: a token lives 90 days (a
machine enrolled before rotation counts from its first request after the upgrade), its hello
says `rotate_required` in the last week (an agent says hello at least once a day, so it rotates
at the start of that week), and it gets a new one at `/machine/v1/token/rotate`. Past 90 days a
30-day grace keeps hello, the rotation and the binary download (`/machine/v1/binary`, `.sig`:
an outdated machine updates first) working while every other route is refused with the rotate
header (the agent rotates, keeps the new token and carries on); past that only its Owner's
rotate (Settings → Machines) or re-enrol brings it back. Machines need HTTPS (or
loopback/tailnet) to the control plane, or plain http to a mesh listener's IP address when the
server's install command says so (`SB_PLAIN_OK=1`, never to a name), and everything exchanged
is validated on both sides.

**The rotation's contract** (`POST /machine/v1/token/rotate`, machine token):

- The body is `{"rotation_id": "…", "boot": "…"}`. `rotation_id` is the agent's own random
  string (at most 64 letters, digits, `-` or `_`; the agent keeps it beside its token file
  until the answer arrives, so a restart retries with it): without it, `400`.
- `200 {"ok": true, "token": "sbm_…"}`: the new token, shown once. A retry with the same
  `rotation_id` within 10 minutes — the answer was lost, so it may carry the token it replaced —
  gets the same token. For that, the new token is kept sealed in the database until its
  first use, or the window's end (the 10-minute housekeeping blanks it, and a start does):
  never longer than that. An Owner's rotate keeps no copy.
- `409`: a rotation under another id is in flight, or the token presented was already
  replaced and its new one is in use. `403` (without the rotate header): the token isn't due.
  The agent does none of these by itself, so each is a sign someone else holds the token: it
  is refused, audited (each reason at most once a minute per machine), and the Owner gets an
  inbox notice on the machine ("Someone else may hold …'s token") until they rotate it. The check and the issue are one step: two racing
  rotations never both get a token.
- The token it replaces serves hello (which says `rotate_required`, so the machine retries
  the rotation) and the rotation for those 10 minutes, and nothing else: every other route
  answers `403` with the rotate header. The agent writes the new token to its token file,
  then switches to it (if the write fails it switches all the same, and writes it at its next
  hello), then forgets the rotation id — a crash at any point restarts on a token that works
  or on a retry that gets one — and sends a command's result again if the swap refused it.
- An outdated machine whose token is due gets its hello's `409` with the rotate header: it
  rotates, then updates. An older agent that updates first is served the binary on its
  grace token, and its new build's hello rotates.

An Owner's rotate ends the old token at once, and the requests open on it with it (a
request that had passed the token check but not yet registered is checked again). The new
token goes on the machine by hand: `SB_TOKEN` in the env file of the user its service runs as
(`~/.config/switchboard-machine/env`, or `$XDG_CONFIG_HOME/switchboard-machine/env`), or the
file its `SB_TOKEN_FILE` names. A running machine refused with a bare `401` tries each token
it finds there once — keeping one in its token file only once a hello takes it — then goes back
to the token that last worked and asks again in 5 minutes.

### The image registry

The base image is built on the control plane only. Machines pull it from its image
registry, which the server serves itself (data in `<data>/registry`), and build each
project's image on it themselves, with the project's build secrets. No machine can change
the image another machine runs: each builds and runs its own, and none pushes anywhere.

- **Reading:** machines read it at `/machine/v1/registry/v2/…` with their machine token: the
  base image only; anything else gets `403`. Nothing can be written there.
- **Building:** a machine builds a project's image when one of its chats starts, or when
  the control plane asks it to (a saved script, Rebuild, a changed build secret, or building
  ahead on a machine that ran the project before). It receives the build secrets for that
  build only, and streams the build's log back; the control plane masks the secrets in it
  before it's stored or shown. A machine can post build log lines only for a build the
  control plane asked of it, or for a project whose chat it runs.
- **Pushing:** only the control plane pushes, through a second listener on `127.0.0.1` (a
  random port) that needs a password created at each start. Only the control plane's own
  `docker` commands use it, through a private Docker config in its runtime directory.
- **On each machine** the machine agent runs a read-only proxy on `127.0.0.1` (its port is
  kept in `<machine data>/registry-port`), also password-protected, which forwards Docker's
  pulls to the control plane over the machine's existing secure route. Docker accepts plain
  http only from loopback, so machines need no Docker daemon configuration
  (`insecure-registries`) and no certificates.
- **Agents can reach neither listener.** Their containers have no network, and their egress
  proxy refuses local and private addresses.
- **Exception:** a machine with another kind of CPU than the server can't run its base
  image. It builds that too, at a chat's start.

<!-- source: internal/core/machineapi.go (token rotate, expiry grace); internal/core/machines.go (RotateMachineToken); internal/machine/agent.go (rotateToken); internal/core/workerbuilds.go; internal/store/machines.go; internal/core/registry.go (Handler); internal/core/imageshare.go (pusher, machineSharesImages); internal/machine/images.go (startRegistryProxy) -->

## Worth knowing

- **A machine receives the Start and Chat secrets of the chats it runs** (never provider
  keys or Git credentials), and the **build secrets of the projects whose images it builds**
  (those it runs chats of, or was asked to check a script on). Give sensitive projects a label
  that only trusted machines have.
- **The run line is a check on mistakes, not on a hostile agent.** The agent's shell runs as
  the same user as the runner in its container, so a deliberately hostile agent could send
  the runner's events over `ctl.sock` itself and make its report's run line claim tests it
  didn't run. Permissions are not affected: it can still open and update only its own
  pull request without asking; every other push, pull request and approval needs your message or
  your answer. Read the diff of work you don't trust.
- **What an agent pushes, your CI may run before you review it.** A started agent's draft goes out
  without asking, and a workflow that runs on push or on pull requests runs the branch's code. With
  the GitHub App's **Workflows** permission the agent can change the workflow itself too, and so
  use the secrets, runners and `GITHUB_TOKEN` it gets.
  [Connect git hosts](../how-to/connect-git-hosts.md#with-a-github-app) says how to limit that; the
  decision is in [Access decisions](access-decisions.md#github-workflows).
- **Chat secrets and project variables are visible to `docker inspect`** on the machine
  running the chat, as with any container environment.
- **The bootstrap script is baked into the image.** Build secrets aren't, but anything you
  write inline in the script is. Don't inline secrets there.
- **"Allowlist" limits destinations, not what's sent.** Preset hosts such as GitHub or npm
  accept uploads.
- **A local repository folder or private git host is trust you grant.** Everything git can
  read under a local folder, and everything on a private host that answers without
  credentials, can become a project's repository. Keep the folders to where your code lives
  (not your whole home if you can help it) and the hosts to your git servers. A repository
  inside an allowed folder can still point git elsewhere (a `.git` file, `objects/info/alternates`):
  only allow folders whose contents you trust.
- **A server that reaches the internet through an HTTPS proxy** leaves name resolution to the
  proxy, so the address pinning doesn't apply there.
- **Chats of one project share its repositories' mirror.** An agent could change another
  chat's branch there; Switchboard puts back `sb/main` and any published branch that lost
  commits (every 10 minutes and before a chat starts), but work in between can be disturbed.
- **Vendor-side features aren't covered by your network policy.** What Anthropic or OpenAI
  do on their side (server tools, URL inputs) happens outside Switchboard. Beta headers are
  dropped for projects without full internet. Vendor-side **remote MCP** is now refused in
  every mode: a request naming `mcp_servers` or a tool of type `mcp` is turned away ("remote
  MCP servers are added in Switchboard's settings, not by the agent"), so connected tools are
  the only way to MCP servers, and their calls are checked and logged.
- **A connected tool's arguments leave the machine, even for a "read" tool.** A search query
  or an issue key an agent sends to Jira is data going out, to that server, with your
  sign-in, and that's true for **Allowlist** projects too (a server being on for a project is
  its allowance, a server on everywhere included). Writes ask by default, but reads don't: a prompt-injected agent could put
  something from your code into a search. Allow only the tools a project needs, keep servers
  off projects that don't, and switch **Everywhere** on only for a server every project
  should reach.
- **An automation that may use 'Ask' tools without asking runs them unattended.** If a run
  reads something hostile (an issue's text, a web page), it could be steered into a write you
  would have declined. **Off** tools stay off, Ask-mode projects still ask, the switch holds
  only while a run is going, and each such call is logged as *automation*, but nobody looks
  before it runs. Turn it on only for automations whose instructions and inputs you trust.
- **Connected accounts are open to your Owner devices.** Any of them can switch
  your Jira account on for a project, or for every project, set its tools to Allow and approve
  calls. They can't read
  the tokens. See [Open-by-design decisions](./access-decisions.md).
- **Start hooks run in `/work`.** A hook that runs tools there reads config an agent could
  have left. Keep hooks to what they need.
- **Subscription sign-ins (Claude, ChatGPT) stay on the server.** Agents' containers hold a
  placeholder, and the chat's gateway puts the real token in, for the vendor's own address only.
  A ChatGPT sign-in is left out of backups too.

- **No accounts yet, on purpose.** Everything that's open to any paired device because
  of that, why, and the permission it should need once accounts exist, is listed in
  [Open-by-design decisions and future permissions](./access-decisions.md).

<!-- source: docs/STATUS.md "Security model" → "Worth knowing", "Providers", "Known gaps"; internal/core/request.go (HasMCPServers, mcpTool); internal/core/mcp.go (mcpAutomationMay) -->
