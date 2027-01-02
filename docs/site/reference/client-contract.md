---
title: Client Contract
description: Everything a Switchboard client must implement to match the desktop app, from connecting and the event stream to the transcript rules worth copying exactly.
sidebar_position: 10
tags: [reference, clients, api, android]
---

This page is the contract for any Switchboard client: the desktop app, `swbctl`, and the Android app. It says how to reach the server safely, how to follow the live event stream, which REST calls each feature uses, and the client-side behaviour the desktop app has, described closely enough that you can build it again. The desktop client (`Sh1d0w/switchboard:src`) is the reference implementation and every rule below points at its source. Where the desktop does something only a desktop can (SSH, `systemctl`, keyboard shortcuts), the page says so. Section 4 describes the chat, sidebar, inbox, artifact, changes, memory and skills behaviour in detail; the settings screens (models and providers, usage, Git connections, machines, project settings, memory search) are covered by their REST calls in section 3, with their behaviour left to the desktop source. The page matches the desktop at commit `789d29a`; section 5 covers code blocks, written from their branch before it merged (re-check it against the merged source).

In prose this page says "chat"; the API and its fields say "thread" (`thread_id`, `/threads/...`).

## 1. Connecting

### Choosing the server

The first time it runs, the desktop shows **Where should Switchboard run?** and nothing else until a choice is made. There are two choices, **On a server** (in two ways) and **On this computer**:

| Option | What it does | Desktop only? |
|---|---|---|
| **On a server** → **Set it up** | Picks the **network** (Tailscale, Headscale + its login server, Other mesh + the interface, SSH tunnel), sets up a control plane over SSH with your own keys (`swbctl setup server <target> --network … --yes --json --schema 1`, the [setup protocol](setup-protocol.md), run by `hostSetup.setupServer("user@host", network, arg)`), then connects to the URL it reports (for an SSH tunnel it shows the `ssh -N -L 7778:127.0.0.1:7777 <target>` command and fills `http://127.0.0.1:7778` instead). | Yes (needs `ssh`) |
| **On a server** → **I already have one running** | Asks for the server's address and connects (`connectTo`). | No: this is what a mobile client needs |
| **On this computer** → **Start it here** | Probes `http://127.0.0.1:7777/api/v1/health`; if nothing answers, runs `swbctl setup server --here --yes --json --schema 1` (swbctl in `~/.local/bin`, `switchboard.service`, started) and polls health every 0.5 s, 20 times. Warnings on its steps (Docker or git missing) come back once before the choice is saved; **Continue** goes on. | Yes |

<!-- source: Sh1d0w/switchboard:src/Welcome.qml; Sh1d0w/switchboard:src/hostsetup.cpp (setupServer, networkArgs, run); Sh1d0w/switchboard:src/backend.cpp (runHere, startLocalThen); Sh1d0w/switchboard:src/swbctl.cpp -->

The desktop runs one exact `swbctl` release, pinned in its `swbctl.lock` (version and each CPU's SHA-256, compiled in): downloaded once and checked ("Getting Switchboard's tools", [Install](../getting-started/install.md#1-install-the-app)), never one from `PATH`.

When you enter an address, the client normalises and checks it before saving anything. The
client sends the server everything, its device token included, so **plain `http` never goes to an
address a network in between could read**: only to this computer or a mesh (WireGuard and the
like encrypt it). A mobile client must apply the same rules.

1. Trim spaces and remove trailing slashes.
2. With no `://`: add `http://` when the host is an IP address, `localhost` or a name with no
   dot; otherwise (a dotted name) `https://`. (Before the network modes, every name but a
   `.ts.net` one got `http://`; now dotted names default to `https`.)
3. The URL must be valid, `http` or `https`, have a host, and no path, user info, query or
   fragment. Otherwise: "Enter the server's address, e.g. https://box.your-tailnet.ts.net or http://10.8.0.1:7777".
4. **Plain `http`** is allowed only to:
   - `localhost`, or an IP address that is loopback, private (`10/8`, `172.16/12`,
     `192.168/16`), CGNAT (`100.64.0.0/10`) or unique-local (`fc00::/7`), IPv4-mapped forms
     included. Link-local addresses are **not** allowed any more;
   - a **name** only when **every** address it resolves to is one of those (and at least one
     resolves). Resolve it (asynchronously) before connecting; one public address refuses it.
     The first time, ask: "&lt;name&gt; is reached over plain http. That's safe only on a mesh that
     encrypts it (WireGuard, Tailscale, NetBird, ZeroTier, Nebula), never on a LAN. Connect
     anyway?" and go on only when the user confirms (the desktop shows it under the address
     with **Connect anyway**). The name suffixes `.local`, `.lan`, `.home.arpa` and `.ts.net`
     no longer pass on their own.

   Anything else: "Use https for &lt;host&gt;: plain http goes only to this computer or a mesh
   (WireGuard, Tailscale, NetBird, ZeroTier, Nebula), and that isn't one of its addresses."
   A name that doesn't resolve: "Couldn't find &lt;host&gt;: &lt;error&gt;".
5. **Resolve once, dial the checked address.** For an `http` name, pick one of the checked
   addresses (IPv4 first) and send every request of that connection to it (`http://<ip>:<port>`),
   with the typed name and port in the `Host` header. Never let the HTTP stack resolve the name
   again: a second lookup (TTL 0, or a LAN DNS spoofer) could lead to a public or LAN address.
6. **The route must be a mesh.** Plain `http` to any address but loopback (a typed mesh IP, or
   the checked address of a name) is sent only while the device's route to that address goes
   through a mesh (VPN) interface. Check it **before every request** (cache the answer for about
   a second). Desktop (Linux): the kernel's route to the address (netlink `RTM_GETROUTE`, as
   `ip route get`) must leave through a WireGuard or tun/tap device (`/sys/class/net/<if>`:
   `DEVTYPE=wireguard` or `tun_flags`; not `device`, `bridge` or `brport`) that has no public
   address and no unicast route, in any routing table, to anything outside the private, CGNAT
   and unique-local ranges (no default route: a full-tunnel VPN would carry the traffic to its
   provider; a route whose interface can't be told refuses). **Android:** the address must be
   covered by a route (`LinkProperties.getRoutes()`, not a default route) of a network whose
   `NetworkCapabilities` has `TRANSPORT_VPN`, and the request must be bound to that network
   (`Network.openConnection`, or OkHttp's `socketFactory(network.socketFactory)`); without such a
   VPN network, refuse. When the check fails: "Not sending anything to &lt;host&gt; over plain
   http: &lt;why&gt;. Is the mesh up on this computer?" (Android: "…on this phone?"); treat it as disconnected, stop the stream,
   and check the address again (resolve, route) before the next reconnect. This is what stops a
   LAN that uses the same range from receiving the requests while the mesh is down.
   **While connected** over plain http, check the route **every second** too: on failure abort
   every open request (the event stream, uploads) and drop kept-alive connections (desktop:
   `QNetworkAccessManager::clearConnectionCache` on its own and QML's managers), so the kernel
   can't move an open connection onto another route in the clear. (Android: requests bound to
   the VPN `Network` can't be rerouted; still cancel them when it's lost.)
   **Never through a proxy:** requests to the server ignore the system or environment proxy
   (desktop: `QNetworkProxy::NoProxy` on every manager that talks to the server; Android:
   `Proxy.NO_PROXY`), or plain http would reach the proxy in the clear.
7. `GET <dial>/api/v1/health` with a 10 s timeout. HTTP 401 means an older, token-based server ("That server runs an older Switchboard: set it up again from here"). Any other error or a status other than 200: "Couldn't reach …".
8. On success the typed URL (not the IP) is saved and the app restarts on it. An address the
   setup itself reported is used without the plain-http question (rules 4 to 6 still apply).
9. **At every start and every reconnect**, a saved `http://` name is resolved and checked again
   (rules 4 to 6), and a saved mesh IP's route checked, before anything is sent; while it
   fails, the client shows the error as its connection error and tries again 1.5 s later.
   Image and file requests for the server's blobs go to the same checked address, under the
   same route check.

The same checks guard the restore flow's calls to a server not chosen yet (`requestAt`): they
carry storage credentials and the backup key.

<!-- source: Sh1d0w/switchboard:src/serveraddress.h (normalize, check, meshIp, allMesh); Sh1d0w/switchboard:src/meshroute.h (viaMesh, meshDevice, routeOif); Sh1d0w/switchboard:src/backend.cpp (checkPlain, serverOk, serverRequest, connectTo, probeAndSave, requestAt, refresh, setConnected); Sh1d0w/switchboard:src/netguard.h -->

Where the choice is stored: the desktop keeps it in files, not in its settings store. `$XDG_CONFIG_HOME/switchboard/server` (default `~/.config/switchboard/server`) holds the URL; an empty file named `local` in the same folder means "this computer" (`http://127.0.0.1:7777`). A legacy `server-token` file is deleted whenever the choice changes. The environment variable `SB_ADDR` overrides both (development). **Settings → Server → Change server** (asks once more) deletes all three files and restarts into the first-run screen. A mobile client keeps the same single value in its own preferences.

<!-- source: Sh1d0w/switchboard:src/backend.cpp:140-148, 218-228, 269-290; Sh1d0w/switchboard:src/main.cpp:44-47; Sh1d0w/switchboard:src/ServerPane.qml:116-150 -->

### Startup and connection state

After a server is chosen, both apps ask `GET /whoami` first (while the app and the server can't work together nothing else is asked: see "Health, whoami and versions"). It also says this device's scope, which decides what is asked next. Then, in parallel:

- **The chats' lists:** `GET /projects` (then a project opens if none is open: the last one used, else the newest; a kept selection is never changed), `GET /models` and `GET /providers`.
- **The event stream's start** (section 2), always in this order: `GET /last_event`, then `GET /threads`, then the stream from that event. The desktop starts it at once; Android once `GET /projects`, `/models` and `/providers` have answered.
- **The rest:** `GET /inbox`, `/connections`, `/automations`, `/uploads/limits`, `/feed` (when `/whoami` says `feed`) and, for an Owner only, `/machines` and `/mcp/servers` (the desktop: `/backup` too). The chats never wait for these. Android asks again for one that couldn't be reached, alone; the desktop retries the whole load, below. One that is refused is left out.

**The Owner's lists.** `/machines` and `/mcp/servers` answer 403 to a Device-scope device, so an app paired as one never asks for them: not at the start, nor when an event says they changed. An Owner's app does, and so does an unpaired one on a server that serves it. When `/whoami` says the scope changed, a promotion loads them and a demotion drops what's shown, answers still on their way included.

**An answer that events overtook is dropped.** The stream runs while these lists load, so an event can be newer than the answer. When a `project`, `project_deleted`, `automation` or `feed` event came after its list was asked for, the app drops the answer and asks again: a rename or a delete is never undone by an older list. The same goes for an answer from a server the app has since left.

Both apps allow 16 requests at once to the server over HTTP/1.1 (their libraries' own limits are 5 and 6), so slow lists don't hold the chats back.

The client is **connected** after any successful REST call or the stream's `ready` frame (Android: the stream's first frame, so a long replay already counts). A refused connection or unknown host sets it to disconnected, shows "Can't reach Switchboard at URL. Is the server running?", and retries the whole load 1.5 s later, again and again. The sidebar shows a green or red dot with the error as its tooltip.

Until the client is connected and has at least one provider and one project, the main window is covered by a first-run card: "Connecting to Switchboard…" (with the error and a **Connect to a server…** button), then "Add your first model" (opens Settings → Models), then "Create your first project".

<!-- source: Sh1d0w/switchboard:src/backend.cpp:292-347, 495-512; Sh1d0w/switchboard:src/Main.qml:58-59, 152-200; Sh1d0w/switchboard:src/Sidebar.qml:38-45 -->

### Health, whoami and versions

| Call | Answer |
|---|---|
| `GET /api/v1/health` | `{"ok": true, "mode": "local", "version": "<build>", "api": <n>, "api_min": <n>, "time": "<RFC 3339>"}` |
| `GET /api/v1/whoami` | `{"version", "api", "api_min", "arch", "updatable", "restartable", "url", "network", "security"}`: the server's build, its CPU (`amd64`, `arm64`), whether it can replace its own binary, whether it can restart itself, its main public URL, how it's reached (below), and its device auth state (`security`, below). `api` is the client API level (`core.APIVersion`, an integer; missing from servers older than it). `api_min` is the oldest client level the server still serves (`core.APIMin`; missing from servers older than it: treat it as equal to `api`). Additive features say they're there with a key of their own, no level: `"feed": true` (the Dashboard's feed), `"log": true` (`GET /log`, the server's own log), `"operator": true` (Operator: [its contract](operator.md)), `"operator_global": true` (its conversations are over every project: no scope to pick), `"operator_files": true` (its messages take files: [Files](operator.md#files)), `"pull_preview": true` (a request's preview, media and merge: below, **Ready to merge**), `"pull_review": true` (its diff, its conversation and commenting on it: same place), `"usage_report": true` (`GET /usage/report`: usage over time and the Claude plans' limits), `"chat_usage": true` (`GET /threads/{id}/usage/summary`: what a chat and its agents used per model), `"export_training": true` (`GET /export` also writes the training dataset under `training/`; without it the export is the raw events only), `"update_one_confirm": true` (an update's uploads are staging and its `POST /server/update` is the one confirmed request: below, **Update server**); a server without the key hasn't the feature |
| `GET /api/v1/whoami` → `security` | `{"mode", "claimed", "grace_until", "grace_expired", "claim_available"[, "device"]}` (`device` — `{"id", "name", "scope", "caps"}`, the caller's own — only for a paired caller): the server's device auth mode (`none` — a server that doesn't check devices — `locked`: no Owner yet, `enforced`; a server from before 2026-12-26 can also say `optional` or `grace`, in which it still served unpaired callers: a client that isn't paired shows its pairing screen there too), whether an Owner device exists, `grace_until` and `grace_expired` (always `0` and `false`: kept for apps that read them), and whether a claim is possible (a server with no Owner yet: it can be claimed with the bootstrap secret). **`network` is trimmed for unpaired callers** (they don't get its network map): a client that has no token for the server reads `security` and opens its pairing screen (claiming, when `claim_available`) whenever `mode` isn't `none`, and on a `401 {"error": "pair_required"}` (or `device_revoked`: drop the token first) to open its pairing screen |

Every API response also carries `Switchboard-Api: <api_min>-<api>` (today `1-4`), the host
guard's `421 unknown host` included. A client may send `Switchboard-Client-Api: <its level>` on
every request, streams included. When it does and its level is below `api_min`, the server
answers `426 Upgrade Required` with
`{"error": "this app is too old for this server (it speaks level N; the server needs M or newer): update the app"}`.
`GET` and `HEAD` on `/health` and `/whoami` still answer such a client, so it can show both
versions (other methods on them don't). `/machine/…` never answers 426: machines are matched by
`protocol` and build. Without the header (or with a value that isn't a whole number) the request
is served as before. `swbctl` and the desktop send it on every request and the event stream
(the desktop: `Switchboard-Client-Api: 5`); Android sends its `SERVER_API` on every request
too (since 1.0.0). Both apps follow the same rules:

- `GET /whoami` goes first, before anything else is loaded. Its `api` and `api_min` decide the
  rest ([What a client does with it](versions.md#what-a-client-does-with-it)): no `api`, or one
  of 0 or below, is no comparison (no level is 0 or below); a missing `api_min` is `api`, and a
  present one, 0 included, is taken as given.
- While the result is `app-too-old` or `server-too-old`, the app sends only `/whoami`,
  `/health` and `/server/…` (the server's update), and no event stream.
- While blocked, it asks `/whoami` again every 30 s and when its window comes to the front (on
  Android: when the app comes to the foreground). An answer that changed and fits lifts the
  block and loads everything again.
- A 426 shows the server's text and asks `/whoami` again, once until its answer changes: the
  levels say which side to update.
- An event stream refused with 426 while `/whoami` says the two fit (a proxy in front of
  another server, say) isn't reconnected every 1.5 s: it waits for `/whoami`'s answer to
  change, asked the same way.

See [Versions and compatibility](versions.md).

`version` is SemVer from 1.0.0 on: `1.0.0`, `1.0.1-dev.5+g1a2b3c4[.dirty]`,
`0.3.0-rc.1.dev.2+g…`; servers from before the split say `0.1.0.r976.g97a78e4`. A client must not
order versions across repositories: compare `api`/`api_min` ([versions.md](versions.md)).
`swbctl setup --json` starts with `{"type":"hello","schema":1,…}`; an app sends `--schema` with
the schema it reads and swbctl refuses another (exit 2): see the
[setup protocol](setup-protocol.md). `swbctl version --json` lists the release keys it trusts
(`keys`: id and status), and a key may carry `"dry_run": true` (a test key, never in a release).

`network` is read-only (the network changes only from the server's shell, never through the
API). Show it in the client's server screen (desktop: **Settings → Server → Network**):

```json
"network": {
  "kind": "wireguard",
  "primary": "http://10.8.0.1:7777",
  "urls": ["http://10.8.0.1:7777"],
  "machines": true,
  "machine_os": ["linux", "darwin"],
  "listeners": [
    {"kind": "loopback", "addresses": ["127.0.0.1:7777"], "up": true},
    {"kind": "interface", "interface": "wg0", "port": 7777, "addresses": ["10.8.0.1:7777"],
     "sources": ["10.8.0.0/24"], "up": true, "error": ""}
  ]
}
```

- `kind`: the `-network` label the setup gave (`local`, `tailscale`, `headscale`, `wireguard`,
  `netbird`, `zerotier`, `nebula`, …; show an unknown one as it is), or inferred: `tailscale`
  (main URL on `*.ts.net`), `local` (no public URL, or a loopback one), `mesh` (a mesh
  listener, no label), `proxy` (anything else: a reverse proxy bound to the mesh). Desktop
  names: Local only, Tailscale, Headscale, WireGuard, NetBird, ZeroTier, Nebula, Mesh, Reverse
  proxy.
- `urls`: every public URL, the main one (`primary`) first.
- `machines`: `false` when the main URL is a loopback address, so other computers can't
  join: say so where machines are added ("This server is reachable on its own computer only,
  so other computers can't join it…").
- `machine_os`: the systems a machine may have, as `info.os` says them: `["linux", "darwin"]` (`darwin`:
  an Apple Silicon Mac). An older server has no such field and takes Linux only.
- `listeners`: the loopback one, then each mesh listener with its current addresses, the
  networks it accepts connections from, whether it's up, and why not (`error`, for example
  "waiting for the interface (it isn't there or has no address)" or "wg0 carries the default
  route: …"). Show the error in red.

Servers older than the network modes answer without `network`: hide the section.

<!-- source: internal/api/api.go (whoami); internal/api/network.go (Network.Summary); internal/listen/status.go; internal/api/update.go:70-73; Sh1d0w/switchboard:src/ServerPane.qml -->

The desktop compares API levels, not versions (`Backend::compareApi`): it speaks `C = 5` and works with servers from `C_min = 1` on, against the server's `api_min`..`api` from `/whoami` (no `api_min`: `api_min = api`, while a present `api_min` of 0 is taken as given; no `api`, or one ≤ 0: no comparison):

- `C < api_min`: `app-too-old`. `api < C_min`: `server-too-old`.
- `C < api`: `app-older`. `api < C`: `server-older`. Equal: `same`.

For the update offer only, it orders the server's `version` against the swbctl release it pins (SemVer, as `swbctl version --compare`; builds from before the split by their `r` number among themselves and as `0.1.0` against SemVer). It offers an update only up to the pin, never a downgrade, and nothing when either side is a development build (`dev`, or a `dev` pre-release identifier) or can't be ordered, or the app pins no hashes.

What the desktop offers (`serverUpdate`):

| Comparison | Server | Offer | What the user sees |
|---|---|---|---|
| `app-too-old` | any | `app-too-old` | the window covered: "This app is too old for this server" (update the app) |
| `server-too-old` | any | `server-too-old` | the window covered: "This server is too old for this app", with **Update server** when `updatable` |
| the server's release older than the pin | version `0.1.0.r…` | `by-hand` | "…a build from before Switchboard's releases. Update it once on its computer…" (no button) |
| the server's release older than the pin | `updatable` | `update` | "The server runs an older version. Update it to Switchboard <pin>…" + **Update server** |
| the server's release older than the pin | not updatable | `package` | "…installed there by a package: update the package on the server." (no button) |
| `app-older` | any | `app-older` | a muted line in Settings → Server: "The server is newer than this app: everything works…" |
| anything else | any | nothing | |

`update` also shows a banner at the foot of the sidebar that opens Settings → Server.

- **Update server** runs `swbctl release fetch --arch <whoami.arch> --version <pin> --json` (the pinned release for the server's CPU, checked against its signed manifest; itself when the CPU is this computer's), then uploads its `binary` as `PUT /server/update/swbctl` and its `update_sig` as `PUT /server/update/swbctl.sig` (raw bytes, 10 min timeout), sends `POST /server/update {"version": "<pin>", "binary_sha256": "<the binary's>", "sig_sha256": "<swbctl.sig's>"}` (a client that pins a pre-release adds `"prerelease": true`, or a server that runs a release refuses it with `prerelease`), then polls `/health` once a second, up to 90 times, until it reports that version (a server that answers as its old version: "the update didn't take"). Before anything is uploaded, the desktop opens the file `release fetch` gave once, checks its size and SHA-256 against the lock's entry for the server's CPU (refused when the lock has none), checks that `update_sig` names that file (its manifest's `linux/<arch>` asset), and uploads from that same handle. Until the upload starts, **Stop** ends it (the fetch is stopped, nothing goes to the server); one update at a time. Refusals are mapped by their `code` (rest-api.md, "Refusal codes") to the app's words (for example `trial_open`: wait and try again; `older_than_server`: update the app; `unordered_version`: a server from before the releases; `app_older`: update the app; a signature code: try again, or update the server on its computer); a server from before the codes by its text ("hasn't proven itself yet", "older than this server", "can't be ordered", "this app is older than the server"). A code the app doesn't know gets a general sentence, never the server's text. **One confirmation an update:** on a server with `"update_one_confirm": true` (whoami) the two uploads are an Owner's staging, with no confirmation, and `POST /server/update` alone is owner+confirm: its body names the staged files' SHA-256s (hex; `sig_sha256` left out only when no `swbctl.sig` was uploaded: a staged one it doesn't name is refused), so the one card another Owner device approves covers exactly the bytes installed, and the server refuses the install with `staged_changed` when what is staged isn't what the POST names (an upload in between: upload again). A server without the key confirms each of the three requests (a card each); a client keeps answering a `confirm_required` on an upload for it. A POST without the hashes (a client from before them) installs only what its own device staged (`staged_changed` otherwise). A client that has no swbctl has nothing to upload. A server on the single binary (`swbctl`) takes one upload, `PUT /server/update/swbctl`, and refuses `switchboardd` and `sbctl` (an app from before it) with "this app is older than the server: update the app". A release-build server (its version is SemVer with no `dev` pre-release identifier) installs only a signed release: upload the release's `swbctl.sig` too (`PUT /server/update/swbctl.sig`, at most 1 MB): JSON `{"manifest": "<base64 of the release's manifest.json bytes>", "signature": "<the release's manifest.json.sig line>"}`. `POST /server/update` checks it **before it runs the upload**: Ed25519 by a key this server trusts, the manifest names `{version}`, and the upload's SHA-256 and size are the manifest's `linux/<arch>` asset. Otherwise 400 with `{"error": "this server is a release build (…), so it installs only a signed release: …"}`, `"the signed manifest is release X, not Y"` or `"the uploaded swbctl isn't release Y's for linux/<arch> (…)"`. Such a server also refuses a signed release older than itself, and any update when its own version can't be ordered (the error contains "older than this server": an update never goes back through the API). A development build (`dev`, or SemVer with a `dev` pre-release identifier) takes any upload, as before. `swbctl server update` uploads both too.
- **Restart server** (`POST /server/restart`): the desktop no longer offers it (it had for a server on this computer that its package had updated; the package carries no server now). A client that offers it: wait 1.5 s, then poll `/health` once a second, up to 60 times.

The Android app is built from its own repository, so its `r` number says nothing about the server's. It compares the client API level instead: its own (`SERVER_API` in `core`) with the server's `api`. Either missing (an older server): no comparison. Equal: `same` ("Compatible with this server"). The app's lower: `app-older` (the same "This app is older than the server" notice, in the sidebar and Settings → Server). The app's higher: `server-older`.

The API levels so far:

| `api` | Since | What a client must handle |
|---|---|---|
| 1 | 2026-11-30 | (the first level) |
| 2 | 2026-12-08 | `@model` in a chat other than the coordinator asks a **consult agent** instead of switching the chat's model (no `handoff` for it): threads carry `consult` (`handover`, `working`, `ended`); the events `consult`, `consult_ack`, `consult_changes`, `consult_freed`; `POST /threads/{id}/end-consult`; an ended consult refuses messages and un-archiving. See [Consult agents](#consult-agents). |
| 3 | 2026-12-24 | A project's [stage agents](../concepts/stage-agents.md): `stages` on projects and `PATCH /projects/{id}`; `advisor` stays as the advisor stage's model, and the server has no default advisor. See [The API levels so far](./versions.md#the-api-levels-so-far). |
| 4 | 2026-12-24 | The agent model's effort: `default_agent_effort` on projects, `POST /projects` and `PATCH /projects/{id}`, a level `default_agent_model` takes. Shown from this level on; an older server ignores the field. See [The API levels so far](./versions.md#the-api-levels-so-far). |

<!-- source: Sh1d0w/switchboard:src/backend.cpp (compareApi, serverUpdate, updateServer, updateRefusal, tooOld); Sh1d0w/switchboard:src/backend.h (clientApi, clientApiMin); Sh1d0w/switchboard:src/semver.cpp; Sh1d0w/switchboard:src/ServerPane.qml; Sh1d0w/switchboard:src/VersionBlock.qml; Sh1d0w/switchboard:src/Sidebar.qml; scripts/version.sh; internal/api/update.go; internal/api/compat.go; docs/site/reference/versions.md -->

### Device tokens and pairing

Since device auth (2026-12-16) the server checks every `/api/v1` caller against its list of
paired devices. **A client carries its device token** — `Authorization: Bearer sbd_…` — on
every request, streams included. The server listens on `127.0.0.1:7777` by default; other
devices reach it only over the user's private mesh: through `tailscale serve` (HTTPS, tailnet
only), or a listener bound to a mesh interface (Headscale without certificates, WireGuard,
NetBird, ZeroTier, Nebula: plain `http` to the server's mesh address, which the mesh encrypts),
or an SSH tunnel to its loopback port. Agents can't reach it: their containers have no network,
and their egress proxy refuses local, tailnet and mesh addresses. A mobile client doesn't open
SSH tunnels.

Getting a token, and what a client does with the answers:

- **`security.claim_available`** (`/whoami`): a server with no Owner device yet is claimed once
  with its **bootstrap secret** — `POST /api/v1/auth/claim {"secret", "name", "kind"}` answers
  `{"device", "token"}`, shown once. The secret is printed at the server's first start and shown
  again on its shell (`swbctl auth bootstrap`); a client never stores it after claiming.
- **Pairing**: an Owner makes a code (`POST /api/v1/auth/pair/code`, 8 Crockford characters,
  1–60 minutes, single use) and shows it; the new device spends it with
  `POST /api/v1/auth/pair {"code", "name", "kind"}` → `{"device", "token"}`. The code says the
  device's scope (Device, or Owner) and its capabilities (a Device-scope phone may carry
  `approve`: answering the agents' approvals and grant-bearing questions,
  `POST /api/v1/inbox/{id}/answer` — it confirms nothing); a device can't raise its own. An
  **Owner-scope code** creates a new confirmer, so it takes a **confirm credential** like the
  routes below (a stolen Owner token alone can't mint a second Owner); a Device-scope code is a
  plain Owner action, `approve` included — as is giving an existing device `approve` with
  `PATCH /api/v1/auth/devices/{id} {"caps": [...]}`.
- **Your own device** (`/whoami.security.device`): for a paired caller, `/whoami` names its
  device as the server has it now — `"device": {"id", "name", "scope", "caps"}`; the key is
  absent for an unpaired caller. Take the scope and capabilities from here on every `/whoami`,
  not from what pairing returned: a promotion or demotion since shows at once.
- **`401 {"error": "pair_required", "detail": …}`**: this request needs a paired device and
  carries no token (or something that isn't a device token's shape, `sbd_` + 64 hex). The
  client opens its pairing or claim screen (`/whoami.security` says which fits).
- **`401 {"error": "device_revoked", "detail": …}`**: the token the client presented is a
  revoked (or unknown) device's. The client drops its
  token for that server and shows the pair gate. A revoked device's open streams end too: at
  once when the revoke is made through the API, within 15 seconds when it is made on the
  server's shell (`swbctl auth recover`); the live screens likewise. The public routes
  (`/health`, `/whoami`, claim, pair, confirm) don't refuse a token that doesn't verify — it is
  simply no token there (`/whoami` then names no device), so a device whose token is gone can
  pair again.
- **Unpaired callers** (no token at all) get `401 pair_required` on everything but the public
  routes. (Servers from before 2026-12-26 could serve them, in `optional` and `grace` mode; an
  update ends that: [Update](../how-to/update.md#paired-devices-only).)
- **Signing out is revoking your own device**: `POST /api/v1/auth/devices/{own id}/revoke`
  (the id from `/whoami.security.device`) needs no confirmation, from any paired device, Device
  scope included. `200 {"ok": true}`: drop the local token. `409 {"error": "last_owner",
  "detail": …}`: this is the server's last Owner device — show the message and **keep** the
  token. On a network error, offer "forget on this device only" explicitly (the server still
  knows the device until an Owner revokes it). Clients put a confirm dialog in front of it.
- **Owner and confirm routes**: the routes that hand over the server (backup, restore, server
  update, provider and machine admin, vault, device admin) need an **Owner**-scope token, and
  the most sensitive a **confirm credential** on top — `X-Switchboard-Confirm: …`, one of two,
  and never the requesting device's own approval (a device can't confirm its own change):
  - a **confirm token** (`sbd_…`): `POST /api/v1/auth/confirm` `{purpose, method, path,
    body_sha256[, secret]}` issues one — single-use, 2 minutes, bound to one method, the
    **canonical target** of the request and its body hash → `201 {"confirmation_id", "token",
    "expires_at"}`. An Owner device confirms from its own screen (the token then rides only on
    *another* device's request — the same device's request is refused 403); with `secret`, the
    bootstrap secret confirms and the token binds to no device, so any Owner device's request
    may carry it. The issuance is listed as a card with status **`issued`**: nobody answers it,
    its id runs nothing (only the token does), its issuer may cancel it (the token dies with
    it), and it expires with the token.
  - a **confirmation card's id** (`cf…`): the requesting device raises one with `POST
    /api/v1/auth/confirmations` `{purpose, method, path, body_sha256}` → `201
    {"confirmation_id", "expires_at", "approvers_online"}` (`approvers_online`: the other Owner
    devices with an open event stream — an app older than the approval modal counts too, and
    only lists the card; 0 → the raising device says nobody can see it now and
    offers the bootstrap secret; a device with 3 cards waiting is refused `429`; a request
    with no paired device `403 pair_required`); another
    Owner device answers it at `POST
    /api/v1/auth/confirmations/{id}/answer` `{approve}` (the raising device's own answer is
    refused). While it waits, the requesting device **polls `GET
    /api/v1/auth/confirmations/{id}`** (Owner scope; the card's JSON — `{id, device_id,
    purpose, method, path, body_sha256, status, expires_at, answered_by, answered_at,
    created}`, `status` one of `pending`, `approved`, `denied`, `expired`, `cancelled`,
    `used`, `issued`) instead of re-sending the request, and sends the request **once**, with
    the card's id, when the status is `approved`. Sent earlier, the request is answered `409
    {"error": "confirm_pending", "confirmation_id"}` without its body being read; `403` when
    denied; the card runs the request once, and an approval that outlives the card's 10
    minutes runs nothing.

  **Approval requests on the other Owner devices.** Every change of a card (raised `pending`,
  `approved`, `denied`, `cancelled`, `used`) is an ephemeral global `auth_confirmation` event
  `{id, status}`, sent only to Owner devices' streams (never a Device-scope device's, never an
  unpaired one's). It is only a wake-up: a client reads `GET /api/v1/auth/confirmations`
  (the latest 100 cards; `?status=` filters before that cut: `pending` lists every waiting
  one, `expired` the past-due ones, which the list shows as `expired`) on the
  stream's `ready`, on each event, and every 30 s while it is an Owner, and shows each pending
  card it didn't raise (`device_id` ≠ its own) as a modal: method and path first, the
  requester's `purpose` labelled as its claim, and a countdown to `expires_at` on the server's
  clock. The client never decides alone that a card expired: an answer the server refuses
  ("expired", "already answered") closes the modal with that state. Expiry sends no event.

  **Some changes on one route need it and some don't**: `PATCH /projects/{id}` runs at once for
  `default_model`, `default_effort`, `fallback_model`, `default_agent_model`,
  `default_agent_effort`, `stages` and `advisor`, `PATCH /providers/{id}` for `name` and
  `service_tier`, `PATCH /connections/{id}` for `name`; any other field in the body, even with
  its present value, makes the whole request need one. So send only the fields the user changed,
  and let the server's answer decide instead of a list of your own.

  A `409 {"error": "confirm_required", "detail": …}` tells the client to get one; the server
  answers it — and `confirm_pending`, and a token bound to another method or target — before it
  reads the request's body, so a large upload isn't sent twice to learn it.
  **Demoting or revoking another Owner device** (`PATCH /api/v1/auth/devices/{id}`
  `{"scope": "device"}`, or `{"caps": [...]}` without `approve` for an Owner; `POST
  …/{id}/revoke` of an Owner) and **promoting** a device to Owner are confirm-guarded the same
  way (`409 confirm_required` → token or card). A device lowering itself needs none. No change
  leaves the server without an Owner: demoting or revoking the last one answers `409
  {"error": "last_owner", "detail": …}`, checked in the same transaction as the change. A
  `PATCH` whose device was changed by someone else while it was on its way (promoted,
  demoted, its capabilities changed) answers a plain `409` with a message and changes
  nothing: read the devices again and retry.
- **The canonical target** (the `path` of a confirm) is the request **as it goes on the
  wire**: its **escaped** path (`%3F`, `%2F` and every other escape stay as sent — a `%3F` in
  a path is not a query, a `%2F` not a second segment) and, when the query is not empty, `?`
  plus the query's pairs re-encoded the way Go's `url.Values.Encode` does it — keys sorted,
  **every** value kept in order, escaped. The query is everything after the first `?`, a raw
  `#` included (the server receives it as part of the query: nothing is ever cut at `#`). A
  query that doesn't parse (a bad `%` escape, a `;`) is bound exactly as sent; one that encodes
  to nothing (`?`, `?&`) is no query. The client sends this exact string as `path` when it
  raises the token or card — the server re-canonicalises what it is sent, and the result is
  idempotent, so sending your own canonical form always lands. Fixed vectors (the server's
  `TestCanonicalTarget` and these are one table):

  | the request | the canonical target |
  |---|---|
  | `POST /api/v1/restore` | `/api/v1/restore` |
  | `POST /api/v1/restore?` | `/api/v1/restore` |
  | `POST /api/v1/restore?&` | `/api/v1/restore` |
  | `POST /api/v1/restore?b=2&a=1` | `/api/v1/restore?a=1&b=2` |
  | `DELETE /api/v1/machines/m1?force=1` | `/api/v1/machines/m1?force=1` |
  | `POST /api/v1/restore?a=1&a=2` | `/api/v1/restore?a=1&a=2` (repeated values are kept — `?a=1` does **not** bind `?a=1&a=2`) |
  | `POST /api/v1/restore?a=hello%20world` | `/api/v1/restore?a=hello+world` (`%20` and `+` are one value) |
  | `POST /api/v1/restore?a` | `/api/v1/restore?a=` |
  | `POST /api/v1/restore?a=%zz` | `/api/v1/restore?a=%zz` (doesn't parse: bound as sent) |
  | `DELETE /api/v1/machines/m1%3Fforce=1` | `/api/v1/machines/m1%3Fforce=1` (an escaped `?` is part of the path) |
  | `PUT /api/v1/projects/p%2Fsecrets` | `/api/v1/projects/p%2Fsecrets` (an escaped `/` stays escaped) |
  | `DELETE /api/v1/machines/m1?#&force=1` | `/api/v1/machines/m1?%23=&force=1` (a raw `#` is part of the query) |

  A confirm raised for one query does not run another: `?force=1` and the bare path are
  different requests. Compute the target from the request you are about to send — the
  escaped path you put on the wire, query and all. Percent-encode the path the way HTTP
  libraries do before you compute it: a byte a URL path can't carry as it is (anything
  outside ASCII, a quote, `<`, `>`) is bound in its escaped form (`é` is `%C3%A9`), even if it
  was sent raw.
- **The token is this device's identity**: store it per server (the desktop keys it by the
  server's URL, 0600; Android wraps it in a Keystore key), never in a log, and drop it on
  `401 device_revoked` (and when signing out succeeds). There are still no accounts: a device is the whole identity, and one person's setup
  has few of them.

Pool machines keep their own token, outside device auth: an `sbm_` token on `/machine/v1/`
(now rotating: its hello says `rotate_required` near the end of its life, and
`POST /machine/v1/token/rotate` with the agent's `rotation_id` gives it a new one — `400`
without the id, `409` for another rotation in flight or an already-replaced token, `403` when
it isn't due; the agent keeps it in `SB_TOKEN_FILE` and the env file beside it; the full
contract is in [the security model](../concepts/security-model.md#pool-machines); past its
grace only the Owner's rotate, `POST /api/v1/machines/{id}/rotate`, or re-enrol works). An
expired (grace) or replaced token is served on hello, the rotation and the binary routes only;
elsewhere it gets `403` with `X-Switchboard-Token-Rotate: 1`, as does an outdated hello's `409`
when the token is due. There, `GET /machine/v1/binary` serves the program the server
**runs** (`/proc/self/exe`), even after the file at its path was replaced without a restart,
and `GET /machine/v1/binary.sig` the release's `{"manifest": "<base64>", "signature": "<line>"}`
for it (`404` when it has none). A machine on another CPU gets the server's release for its own CPU
there, and a new one, which hasn't said hello, the one it names with `?arch=`
([REST reference](rest-api.md)). A machine that isn't a development build takes that binary only
when it verifies against the signature (no version floor for machines); the machine installer
checks its first download the same way (hash and size, then `swbctl release verify --update-sig`),
keeps `swbctl.sig`, and warns when a non-development build comes unsigned. A machine's build
matches the control plane's exactly (`core.SameBuild`), unless the control plane is a development
build, or is still downloading the release for the machine's other CPU.

<!-- source: internal/api/api.go (API.guard); internal/api/auth.go (deviceAuth, claim, pair, confirm); internal/core/auth.go (AuthManager); internal/daemon/network.go (netFlags.network); internal/api/machines.go (GET /machine/v1/binary); internal/core/machineapi.go (token rotate) -->

### The cross-site guard

Two checks protect the API from web pages open in a browser on the same device or tailnet:

1. **Host allowlist** (`HostGuard`). The `Host` header (port removed, brackets removed, lower-cased) must be `localhost`, the host of one of the server's public URLs, or, on a server started with today's flags only, any IP address literal or a name ending in `.ts.net`. On a server with the newer network flags (`-listen-iface`, `-allow-cidr`, `-network`, more than one `-public-url`) the list is strict instead: `localhost`, loopback addresses, the public URLs' hosts and the mesh listeners' current addresses; no `*.ts.net`, no other IP. Anything else gets HTTP 421 "unknown host". This stops DNS rebinding. `X-Forwarded-Host` and the like are ignored (`X-Forwarded-For` is read only to name the client in the audit, from a loopback proxy: its last entry).
2. **Requests from web pages** (`guard`). A request that changes something (any method other than `GET` and `HEAD`) is refused with HTTP 403 `{"error": "requests from web pages aren't accepted"}` when it carries an `Origin` header that isn't one of the server's own public URLs (or, with the newer flags, a mesh listener's `http://<address>:<port>`; compared case-insensitively, trailing `/` ignored; `Origin: null` is refused), or `Sec-Fetch-Site: cross-site` or `same-site`.

What this means for a mobile client:

- **Must:** connect with the server's real name or IP, as one of its URLs in `whoami.network.urls` gives it, so the `Host` header passes (your HTTP library does this when you use the URL as given). A mesh name the server doesn't list gets 421 on a server with the newer flags: use its mesh IP address.
- **Must not:** send an `Origin` header on writes, unless it is exactly the server's public URL. Must not send `Sec-Fetch-Site: cross-site` or `same-site`. A native HTTP stack (OkHttp, `HttpURLConnection`) sends neither. A WebView calling the API from page JavaScript would, and its writes would be refused: call the API from native code.
- `Sec-Fetch-Site: same-origin` or `none` is accepted.

<!-- source: internal/api/network.go (Network.HostGuard, hostAllowed, ownOrigin); internal/api/api.go (API.guard); internal/daemon/serve.go (http.Server) -->

### Protections the client must keep

Agent-written content (markdown, file names, links, HTML artifacts, media) is untrusted: an agent may be steered by a prompt injection. The desktop enforces the following, and a client must keep the same protections.

| Protection | Desktop rule |
|---|---|
| Only the daemon's blobs are fetched | Every network request the UI layer makes (images, markdown resources) goes through a guarded network manager. It allows only `GET` to the same scheme, host and port as the server, with no user info, no query, a path starting `/api/v1/blobs/` and no `..`. Anything else is answered with an empty `data:,` URL. Without this, a remote image in agent markdown would be fetched with no click (an exfiltration channel around the project's network policy), and agent text could call the daemon's other routes. |
| No redirects | Both the API client and the guarded manager use a manual redirect policy: a 3xx is never followed. |
| Agent markdown loads nothing | Markdown is parsed GitHub-flavoured with raw HTML off. Every image, in any markdown form, is replaced by a link `▣ <file name>` (or `▣ image`) to its source. |
| Links leave the app only if safe | `artifact:` links open an artifact (section 4). Otherwise only `http`, `https` and `mailto` open, and only with no user info (`user:pass@host`) in the URL: such links are refused with "Not opening this link from agent content: URL" (they disguise where a link goes). A `mailto` link loses its query, so no prefilled mail. |
| Agent text is plain text | Titles, file names, tool output, questions, approval details and errors are always shown as plain text, never markup. |
| Opening files is limited | A file opens in the system's default app only if its extension is inert: `png jpg jpeg gif webp bmp pdf txt md csv log json`. Anything else (an `.html`, `.desktop`, `.jar`) is saved to the cache and its folder shown, so the user decides. |
| SVG is a file | In messages the user sent and in the composer, only `image/png`, `image/jpeg`, `image/gif`, `image/webp`, `image/bmp` are shown as pictures; SVG is markup and is shown as a file chip. An agent's `media` event follows the same rule: those five types are pictures (the mime matched however it is cased), SVG and every other type a file chip. |
| Video waits for a tap | Nothing of the video is fetched or decoded until the user taps play (or Enlarge, then play); then the blob is downloaded to the cache by the app's own client and plays from there while it arrives (section 3, "Playing while it downloads"; the media player never gets the URL: it would fetch outside the network guard). Its `poster`, when the event has one, is a picture from the blob store (a server-made JPEG or PNG, never the video's own bytes): the app never decodes a video's first frame itself. It's decoded strictly: one the decoder can't read whole (cut off; on desktop also a corrupt scan) shows the no-poster look (the film icon, or black in a player), never the partial picture. A cached copy whose bytes don't hash to its sha was damaged on its way and is dropped, so the next look fetches it again; the server's own damaged poster stays cached. |
| HTML and diagrams run sandboxed | HTML and mermaid artifacts render in an off-the-record web view with all traffic sent to a proxy that doesn't exist, a request interceptor allowing only `data:`, `about:` and the internal page scheme, and a content security policy (`default-src 'none'`, inline scripts only and no `eval`, `img-src data:`, no connections, workers, objects, forms, frames or base URL). No WebGL, storage, popups, clipboard, permissions, file or JS dialogs. A page with `<meta name="switchboard-theme">` in its head gets the theme as `--sb-*` CSS variables (and `data-sb-theme` on `<html>`) and the theme's background; a theme change is pushed into the open page without a reload (one way: there is no bridge back). Other pages show on white. A link the page tries to open is only offered: "The page wants to open: URL" with **Open in browser**, which goes through the link rules above; an `artifact:` link opens that artifact, on a click only (a script's own navigation to one is dropped). |
| GitHub setup link | The URL from `POST /connections/github` is opened only if it is `https` or on the server's own host. |

The server adds its own layer: blobs are served with `Content-Security-Policy: default-src 'none'; sandbox` and `X-Content-Type-Options: nosniff`.

<!-- source: Sh1d0w/switchboard:src/netguard.h:7-31; Sh1d0w/switchboard:src/main.cpp:56-62; Sh1d0w/switchboard:src/backend.cpp:29, 1116-1128, 1271-1317; Sh1d0w/switchboard:src/markdown.cpp:19-26, 101-112; Sh1d0w/switchboard:src/Ui.qml:44-48; Sh1d0w/switchboard:src/MessageDelegate.qml:723-758; Sh1d0w/switchboard:src/previewsandbox.cpp:13-103; Sh1d0w/switchboard:src/SandboxView.qml:1-73; Sh1d0w/switchboard:src/ArtifactPanel.qml:107-127; internal/api/api.go:586-602 -->

## 2. The event stream

### Opening it

```
GET /api/v1/stream?since=<last event id>
Accept: text/event-stream
```

| Parameter | Meaning |
|---|---|
| `since` | Replay stored events with an id greater than this first. `0` replays everything. |
| `Last-Event-ID` header | Same as `since`, and wins over it when both are sent. The desktop doesn't send it. |
| `project` | Only events of this project. The desktop doesn't use it: it streams every project, because the sidebar shows all of them. |

The server replays stored events in pages of 1000, then sends a `ready` frame, then live events as they happen. A `: ping` comment comes every 20 s. If the subscriber fell behind, the server replays from the database before sending more, so no stored event is lost.

<!-- source: internal/api/api.go:1009-1078 -->

### Frame format

A stored event:

```
id: 1234
data: {"id":1234,"project_id":"pj_0a1b2c3d4e","thread_id":"t5f6a7b8c9d","type":"status","payload":{"status":"running"},"ts":1764331200000}

```

An ephemeral event (streamed text, tool progress, stats, build output) has no `id:` line, `"id": 0`, `"ts": 0`, and `"ephemeral": true`. It is never stored and never replayed.

After the replay:

```
event: ready
data: {"last":1234}

```

The event envelope:

| Field | Type | Meaning |
|---|---|---|
| `id` | integer | Increasing event id; `0` for ephemeral events |
| `project_id` | string | The project, or `""` for server-wide events |
| `thread_id` | string | The chat, or `""` for project-level events |
| `type` | string | See the table below |
| `payload` | object | Depends on `type` (may be `null` for `machines`) |
| `ts` | integer | Unix milliseconds; `0` for ephemeral events |
| `ephemeral` | boolean | Present and `true` only for ephemeral events |

Secret values of the project are masked in every payload before it is stored or sent.

<!-- source: internal/api/api.go:1027-1033, 1053; internal/store/store.go:910-932; internal/core/engine.go:135-163 -->

The desktop's parser buffers bytes, splits on a blank line (`\n\n`), and reads `event:` and `data:` lines in each block (several `data:` lines are joined). A `ready` block marks the client connected. Every other block with data is parsed as JSON and handled. The request has a 45 s transfer timeout: with a ping every 20 s, 45 s of silence means the connection is dead.

<!-- source: Sh1d0w/switchboard:src/backend.cpp:1346-1408 -->

### Starting and resuming

The first time:

1. `GET /api/v1/last_event` → `{"id": N}`: the newest stored event.
2. `GET /api/v1/threads`: every chat of every project, each with `pending` (messages waiting to start the chat's turn, or in flight: "The agent state", section 4).
3. Open the stream with `since=N`, so the replay applies on top of the snapshot, in order.

Merging the chat list with what the stream already said: a chat whose local `updated` is newer than the snapshot's keeps the local copy, and the local `unread` flag is kept.

The client remembers the highest `id` it has seen. When the stream ends for any reason it reopens 1.5 s later with `since=<highest id>`, so no stored event is missed. Android: on every return to the front, a stream that ended, waits for its next try or sent nothing for 25 s is reopened at once. Ephemeral events sent while it was disconnected are gone, but each streamed message ends with a stored `assistant_text` or `reasoning`, and each tool with a stored `tool_call`.

<!-- source: Sh1d0w/switchboard:src/backend.cpp:27-38, 514-540, 643-665, 1361-1371, 1410-1413; internal/api/api.go:330-364 -->

### Loading a chat's history

When the user opens a chat:

1. `GET /threads/{id}` → `{"thread", "todos", "stats", "placement", "start"}`: the chat, its todo list, its context stats (when known), why it runs where it does (when placed), and the step of a start under way (only while it starts: section 4, "Start steps").
2. `GET /threads/{id}/events?last=500`: the chat's newest 500 stored events, oldest first. The chat opens at its end with them; when the transcript is scrolled to within a screen of its top, `GET /threads/{id}/events?last=500&before=<oldest id held>` reads the 500 before, and so on until a page has fewer than 500. A view the pages so far don't fill (a stopped agent's status events make no rows) reads the next one at once, and a coordinator's chat is read back to the user's last message, since its plan is the helpers started after it. Each page joins the held events and the transcript is built again from all of them (rows join across a page's edge: a run of steps, a card and its later status), and the view keeps its place: it notes the rows in sight before (`historyExtending`) and finds them again by the event that made each row (`ChatModel.rowOf`). Small dots at the top (`historyOlderLoading`) show a page on its way; `historyOlder` says there's more. The tidy view adds `lean=1`: `tool_call` events come without `output` and `reasoning` events without `text`, which it never shows (for a long coordinator chat, about a fifth of the bytes). JSON answers are gzip-compressed when the request accepts gzip (Qt's network access does, and unpacks them). For the Switchboard project's coordinator (7,154 events), opening it read 3.6 MB (950 KB compressed) in two calls, 2.2 to 3 s over the tailnet; its newest page is 240 KB (65 KB compressed, 0.2 s). A server from before `last=` answers with the chat's first 5000 events: the app then reads the rest with `since=<last id of the page>` while pages have 5000, as before, and holds the whole history.
3. While the history loads, live events for this chat are buffered and applied after it. Events are de-duplicated by id: an event whose id isn't greater than the newest one shown is dropped.
4. **Copies of opened chats.** The desktop keeps what it read of the last 16 chats opened (the pages so far; lean in the tidy view). Every stored event the stream brings for one of them joins its copy, made lean the same way (the stream brings every stored event in order, resuming after a reconnect from the last id seen, so a copy has no gaps). Opening such a chat again shows its copy at once, then asks `GET /threads/{id}/events?since=<newest id of the copy>` (with `lean=1` in the tidy view) and merges anything the copy lacked by id. A deleted chat's copy goes with it, a deleted project's chats' copies go, and every copy goes when the view is switched. `historyLoading` is true only while a chat with no copy loads: the empty-chat welcome waits for it, and once it has lasted 150 ms the transcript shows a skeleton (a few message shapes, breathing; it fades in and out), so a quick load shows nothing in between.
5. After loading, nothing is marked streaming any more. If the chat isn't `running` or `starting`, any open work row is closed.
6. If loading fails and rows are already on screen, they stay.

The desktop also fetches `GET /threads/{child}` for each agent of the opened chat that isn't archived and whose todos it doesn't have yet, so agent cards show progress at once.

Switching **Show every tool call and thought** reloads the open chat's history in the other view (in full: the debug view isn't cached).

<!-- source: Sh1d0w/switchboard:src/backend.cpp:59-71, 124-138, 904-968; Sh1d0w/switchboard:src/chatmodel.cpp:69-87, 320-326; internal/api/api.go:391-403, 436-444 -->

### Project-level and server-wide events

Some events have no chat: `project`, `build`, `build_log`, `project_mcp`, `mcp_auth`, `pulls`, a user's `artifacts_deleted`, and a user's `memory_write` (an edit or delete in the memory view) carry only `project_id`. `machines`, `connection`, `mcp_servers`, `inbox_resolved`, `auth_confirmation` and `project_deleted` carry neither. The desktop ignores `build`, `build_log`, `artifact`, `artifacts_deleted`, `pulls` and `pr_status` of a project that isn't open (for `pr_status`, only its project-level reload: the chat's own transcript still takes it).

The server also offers `GET /projects/{id}/events?since=` (5000 at a time) and `GET /projects/{id}/last_event`. The desktop doesn't use them.

<!-- source: Sh1d0w/switchboard:src/backend.cpp:1521-1522; internal/api/api.go:365-381 -->

### Event types

There are 62 event types: 51 from the control plane (50 emitted now, and `relayed` from older servers only) and 11 more relayed from the chat's runner. (The runner also sends `session`, which the server stores on the chat and doesn't emit.) "Stored: no" means ephemeral.

In the last column, **state** is what the desktop updates, **tidy** is the default transcript and **debug** is the transcript with **Show every tool call and thought** on. Where only one transcript is named, both views show the same.

<!-- source: internal/core/ctl.go:152-208, 297-301; runner/main.ts:170-226, 260-379 -->

#### From the runner (the agent's turn)

| Type | Stored | Payload | What the desktop does |
|---|---|---|---|
| `run_started` | yes | `mail_ids`, `compact` (true: a compaction the user asked for, `/compact`), `queued` (newer servers: the `user_message` events still Queued after the turn took its messages) | Server sets status `running`. Transcript: closes the open work row; live, sets the Queued bubbles (section 4, "Queued messages"). Clears the chat's agent stage. |
| `run_finished` | yes | `stop_reason`, `usage`, `compact` | Server sets status `idle` (after a compaction: the status the chat had; after a failed turn, `stop_reason` `error`, newer servers set `error`: the chat shows it failed, and an agent's coordinator is told why). Transcript: closes the open work row. Clears the activity line. |
| `assistant_delta` | no | `message_id`, `text` | Appends `text` to the assistant row with that `message_id` (creating it), marked streaming. Clears the activity line and agent stage. |
| `assistant_text` | yes | `message_id`, `text` | Final text of that row; streaming ends. Dropped (and its row removed) if it equals a compaction summary. Tidy: a short line whose next stored row in the turn is the agent's own tool call becomes narration in the work row (section 4, "Narration"); a row is found by `message_id` until it folds. In another chat: marks it unread. |
| `reasoning_delta` | no | `message_id`, `text` | Activity: "Thinking". Tidy: the work row shows "Thinking" (the text is never shown). Debug: appends to a reasoning row. |
| `reasoning` | yes | `message_id`, `text` | Tidy: widens the work row's time span. Debug: final text of the reasoning row. |
| `tool_progress` | no | `id`, `title`, `kind`, `status`, `input`; a running shell command (`kind` `execute`, `status` `in_progress`, newer servers) also `since` (Unix ms: when it started, the server's clock). OpenCode sends no output while a command runs: there is none to show before its `tool_call` | Activity and agent stage from `kind` and `title`. Tidy: a step in the work row. Debug: a tool row, status `running`. With `since` (`in_progress` only: a `pending` call may wait for the user's permission): the activity line reads "Running <title> · 2m 10s" (the time ticking each second from `since`, "Ns" under a minute; the server's clock, so the app adds its offset from the stream's `ts`es, or ignores a `since` ahead of its own clock). It goes on the next `tool_call` for that `id`, any status but `running`/`starting`, and `run_finished`. |
| `tool_call` | yes | `id`, `title`, `kind`, `status` (`completed` or `failed`), `input`, `output`; for a shell command (`kind` `execute`) also `exit` (integer, or `null` when stopped) and `timed_out` (optional); `stopped` (optional); `started` and `ms` (optional: when it began, how long it took); `tree`, `head`, `tree_changed`, `tree_more`, `tree_skipped` (the work tree's fingerprint: the server's, clients ignore them) | Tidy: a step in the work row. Debug: the tool row's final status and output. |
| `todo_update` | yes; no when only `check` changed | `items`: `[{content, status, priority, check}]` (at most 200 items, 500 bytes each). `check` (additive, no level; live and in `GET /threads/{id}`, not in replayed or listed events): `{state, why}`, below | Replaces the chat's todo list (plan ribbon, agent card progress). No transcript row. |
| `start_hook` | yes | `ok`, `code`, `output` | When `ok` is false: an error row "Start hook failed:" with the output. Otherwise nothing. |
| `runner` | yes | `state`: `agent_exited`, `resumed`, `fresh_session` or `ready` (`cleared` never reaches clients: it becomes `context_cleared`); `ready` carries `repos`, `repos_ok`, `server_ms`, `prepare_ms`, `workspace_ms`, `hook_ms`, `agent_ms`, `runner_ms` (each may be missing) | `fresh_session`: a system line "The agent's session couldn't be restored; it continues from a summary of this chat." `ready`: a system line with a clock icon, "Ready in 4.0 s: repositories 1.2 s, checkout 0.6 s, start script 1.1 s, agent 0.9 s": the total is `server_ms + runner_ms`; repositories (`prepare_ms`) and checkout (`workspace_ms`) only when `repos` > 0, start script only with `hook_ms`, agent with `agent_ms`; a time is "N.N s" under 10 s (at least 0.1 s), whole seconds under a minute, else "M min S s" ("M min" on the minute). A warm start's (ahead of any message) isn't sent. Others: no rendering. |
| `error` | yes | `message` (also sent by the server, below) | An error row with the message. |

<!-- source: runner/main.ts:174-274, 309, 343-372, 396, 427-433, 570-631; internal/core/ctl.go:227-362, 663-688; Sh1d0w/switchboard:src/backend.cpp:3029-3061; Sh1d0w/switchboard:src/chatmodel.cpp:1151-1302, 1699-1712 -->

#### From the control plane

| Type | Stored | Payload | What the desktop does |
|---|---|---|---|
| `agent_message` | yes | `from`, `to`, `text`, `kind` (`task` on an agent's first message; absent on older ones), `run_line` (a report's, optional), `files` (names of the user's files passed on with it, optional), `run_brief` (the server's, clients ignore it), `starts_turn` (`false` alone, newer servers: the message starts no turn of `to`; it waits for its next one: an agent's mid-turn message to its coordinator, held, or one to a coordinator the user stopped) | Emitted to both chats. State: if `to` is this chat, it isn't working and `starts_turn` isn't `false`, its `pending` count goes up (a held message would show the coordinator Queued while its agent still works). Default (tidy) view: unless `kind` is `task` or it is the chat's **own report** (`kind` `report` and `from` equal to the event's `thread_id`), no card: it's a step of the current work row (`message` count +1, `steps` +1; stage "Hearing back from an agent" for a report, else "Messaging between agents"), and a `switchboard_send_message` tool call adds no step of its own; the summary says "N message(s) between agents" after fetched pages. A `switchboard_report` tool call (tidy) makes no row and joins none (live it comes before the report's card, from history after it). Debug view, a task, and the chat's own report (both views; a dim line may follow it, see "Narration"): a message card "sender → recipient" (by agent title), plus " · report" when `kind` is `report`; under it, when the event has `run_line`, that line (markdown, small, muted, with the `square-terminal` icon), also while folded; when it has `files`, "With a.docx, b.png" (small, muted, `paperclip` icon), also while folded; markdown body, folded to 4 lines when 400 characters or more, tap to unfold. |
| `answer` | yes | `id`, `question`, `text`, `via` (`"operator"`: the user approved Operator's card with the answer) | Reloads the inbox. The question's card shows the answer (with `via`, the "via Operator" note); with no card, a system line "You answered: …". |
| `approval` | yes | Push or PR: `id`, `action` (`push_branch`, `open_pull_request`), `repo`, `branch`, `title`, `chat_branch`, `commit`. Ask mode: `id`, `action: "tool"`, `title`, `kind` (`edit`, `execute`), `detail`. Skill: `id`, `action: "skill_save"`, `name`, `description`, `arguments`, `body`, `exists`, `overrides`. Connected tool: `id`, `action: "mcp_call"`, `server_id`, `server_name`, `server` (slug), `tool`, `title`, `args` (an object), `destructive` (a boolean), `automation` (`{id, name, allow_mcp_ask}` or `null`); the inbox item's body has `args` and `destructive` as strings instead | Reloads the inbox. An approval card, a skill approval card for `skill_save`, or a connected tool approval card for `mcp_call` (section 4). |
| `approval_resolved` | yes | `id`, `approved`, `action`; for `mcp_call` also `server_name`, `tool` and `outcome` (`done`, `failed`, `stale`, `declined`; an approved call that runs comes twice, first without it) | The item leaves the inbox at once; reloads the inbox. The card shows Approved/Allowed or Denied; a connected tool call's card shows its outcome (section 4). |
| `archive_deleted` | no | `deleted` (how many chats), `skipped`: `[{id, reason, code}]` | Sent when a bulk delete of archived chats has run. When some weren't deleted after all, a toast in place of the answer's, counting the chats the answer kept too: "An archived chat wasn't deleted: reason" or "N archived chats weren't deleted: 2 with unsaved work, 1 that changed meanwhile, or failed". It can come before the answer, whose toast then tells both (`deleted` from the event). Another device's delete counts only the event's own. A project deleted twice at once counts what both kept, each chat once, without those that sent `thread_deleted` since. |
| `artifact` | yes | `id`, `title`, `kind`, `version`, `action` (`created`, `updated`), `by` (a chat id or `user`) | Reloads the project's artifact list. If that artifact is open and `by` isn't `user`, reloads it. Transcript: one card per artifact, updated in place. |
| `artifacts_deleted` | yes, unless the user deleted them (then no chat and not stored) | `ids`, `titles`, `count`, `reason`, `by` | Reloads the list; closes the open artifact if it was deleted. Transcript: "Deleted an artifact" or "Deleted N artifacts", plus ": reason"; the titles as detail; their cards stay, marked deleted. |
| `build` | yes | `status`: `building`, `ready` (`hash`, `image`, `seconds`, `built`), `failed` (`error`) or `none` (`reason`: `no_machine`); `machine` and `machine_name` with the first three | Reloads the open project (its build status and log; the project's `build_machine_name`, `build_seconds` and `build_reason` say where it was built, how long it took, or why it isn't). |
| `build_log` | no | `text`: one line | Appended to the open project's build log (kept to the last 30,000 characters once over 40,000), published at most every 150 ms. |
| `chat_done` | yes | `chat`, `by` (`user` or an agent's chat id) | Emitted to the chat and to its parent. In the parent: the agent card shows "Done · container and files freed". In the chat itself: "Marked done by you: the container and its files were freed" or "Marked done: …". |
| `chat_stats` | no | `model`, `context`, `limit`, `known`, `output`, `tps`, `ttft_ms`, `compactions`, `breakdown` (object: ≈ per-category tokens + the cache split, omitted when unavailable), `compact_at`, `compact_kind` | For the open chat: the context gauge and its hover panel (see [Context gauge](#context-gauge)). |
| `connection` | no | `kind`, `id` (when known) | Reloads Git connections. |
| `container` | yes | `state` (`started`, `exited`, `paused`), `image`, `machine`, `reason` | No rendering on desktop (deliberately: the status pill and the start's steps already say it, `start_phase`). |
| `context_cleared` | yes | none | A centred system line with the eraser icon: "Context cleared: the agent starts afresh from here" (section 4, "The `/` picker: actions"). Every row before it is removed (live) or never built (history): the chat shows from its newest clear on, and the history client stops reading older pages at it. An event from before it that arrives again (same or lower id) isn't shown. |
| `context_refreshed` | yes | `from`, `limit` | A centred system line with the `refresh-cw` icon: "Context refreshed at Nk tokens: the coordinator continues from the project's current state and your recent messages" (N is `from` / 1000; without `from`: "Context refreshed: the coordinator continues…"). |
| `context_compacted` | yes | `from`, `limit`, `summary` | A compaction line (section 4). |
| `egress_blocked` | yes | `host`, `reason` | An error row "Network blocked: host (reason)". |
| `error` | yes | `message`, `kind` (`retention` for archive clean-up notices; `model_unreachable`, newer servers: the chat's model couldn't be reached, with `provider`, its provider's id; from API level 6 `plan_limit`, `plan_reconnect`, `plan_consent`, `plan_refused`: the ChatGPT plan stopped the chat, with `code`, OpenAI's own, and for a limit `usage_url`) | An error row. `plan_limit`: "Usage limit reached" with a **Manage usage** link to `usage_url`; `plan_reconnect` and `plan_consent`: with a way to Settings → Models. `model_unreachable`: instead a system line with the `unplug` icon (muted, not red) and the message ("The model couldn't be reached (…). This chat waits for it and carries on by itself when it answers again."). |
| `handoff` | yes | `from`, `to`, `reason` (`rate_limited` or empty) | Reloads all chats. A system line "Switched model: a → b" or "Rate limited: switched model a → b" (the part after the last `/` of each model id). |
| `interrupted` | yes | `by` (`user`), `events` (the `user_message` events waiting) | The user's Send now stopped the agent's step: a system line "Interrupted: the agent reads your message now" (icon `zap`). The bubbles stay Queued until the next turn starts. |
| `interrupt_deferred` | yes | `events` (the `user_message` events waiting), `command` (`{id, title, since}`: the shell command running) | The user's Send now came while the agent ran a shell command (newer servers): the command goes on, and the messages reach the agent as soon as it ends. A system line with the `clock` icon: "Your message reaches the agent when its command ends: <title>" (the title on one line, plain text). While any of its `events` is still Queued and the chat works, an **Interrupt anyway** link after it posts `/interrupt` without `defer`. |
| `interjected` | no | `mail_ids`, `kinds` (each message's mail kind: `user`, `agent`, `report`, …), `events` (newer servers: the `user_message` event ids of the user's messages among them) | With `events`: those bubbles lose "Queued" and get the mark below. Without (older servers): for each `user` in `kinds`, the newest of your bubbles not marked yet gets a small muted "✓ Reached the agent mid-task" under it (a check icon), in both views; no row of its own, so a run of steps stays one line. Other agents' messages have rows of their own. Live only (not stored), so the mark is gone after a reload. |
| `auth_confirmation` | no | `id`, `status` | A confirmation card changed (Owner devices only; see "Confirming a change"). Reloads the confirmation cards: the approval modal opens for a new pending one and closes for one answered elsewhere. |
| `inbox_resolved` | no | `id` | The server closed an inbox item itself (a sign-in item when its server signs in again; a question closed without an answer: `question_closed` says why; its item is answered, with an empty `answer`). Reloads the inbox and the connected tool servers. |
| `machines` | no | none | Reloads the machine list (one load at a time, one more after). |
| `resource` | no | a resource object (section 4, "Chat resources") | Updates the resource in the chat's, the project's and the machine's lists. Additive (no level). |
| `resource_gone` | no | `id`, `kind`, `thread_id`, `machine_id` | Drops the resource (its disk went). Additive (no level). |
| `resource_shared` | no | a shared item (the machine's VM image); `state` `removed` when it went | Updates the shared items and the totals of the lists showing them. Additive (no level). |
| `resource_note` | yes | `kind`, `text` | A system line in the chat's transcript, with the kind's icon. Additive (no level). |
| `resource_notice` | yes | `id`, `machine_id`, `kind`, `cause`, `title`, `text` | An inbox item of kind `resource` arrived (a cause only the user can fix). Additive (no level). |
| `models` | no | `provider_id` | A provider or its models changed: added, removed or listed again (from any device), a capability test began or ended (often the server's own, in the background), or a model's prices, context size or name were set. Reload both lists (`GET /models`, `GET /providers`). It isn't replayed: reload them after a reconnect too. |
| `mcp_auth` | yes | `id` (inbox item), `server_id`, `server_name`, `reason` | Project-level. Reloads the inbox and the connected tool servers (section 4, "Needs you"). |
| `mcp_call` | yes | `server` (slug), `server_id`, `server_name`, `tool`, `policy` (`allow`, `ask`, `automation`, `off`), `outcome` (`ok`, `tool_error`, `refused`, `declined`, `failed`, `unknown`, `stale`), `ms`, `approval_id` | Debug: a system line with the plug icon, "Jira · getJiraIssue · 412 ms", plus " · " and the outcome when it isn't `ok` ("the tool reported an error", "refused", "declined", "not run: the tool changed", "no answer in time", "failed"). With `policy` `automation` the line also shows in the tidy view, ending " · ran without asking: this automation may". |
| `mcp_servers` | no | none | Reloads `GET /mcp/servers` (Settings → Connections → Connected tools, and the names the transcript uses for "Using Jira"); an open project's Connected tools reloads `GET /projects/{id}/mcp` too (a server's Everywhere switch changes what it gets). |
| `advice` | yes | `situation` (`plan`, `stuck`, `asked`), `question`, `advice`, `model`, `ms` | An advisor card, in both views (never folded into the steps): a sparkles avatar; "Consulted the advisor on its plan" / "…: stuck" / "…, as asked"; the advisor model's label and the seconds it took; the question in italics (two lines folded); the advice as rendered markdown, selectable, folded to about 96 px with **Show all advice** / **Show less** when longer. |
| `media` | yes | `sha`, `mime`, `name`, `size`, `caption`; a video may have `poster` (`{sha, w, h}`: a JPEG or PNG of its first frame that shows something, made by the runner when the agent attached it; optional, absent on older events and when none could be made); an agent's file forwarded to the main chat also has `from` (the agent's chat id), `role`, `title`; a document (PDF, Word, PowerPoint) also `preview` and `path` (section 4, "Document previews and comments") | A document with `preview` is a document card (section 4) in place of its file chip. A media row: picture, video or file chip, with the caption under it. Two or more consecutive picture and video events — the mime sets `Ui.isImage` and `Ui.isVideo` name (`image/png`, `image/jpeg`, `image/gif`, `image/webp`, `image/bmp`; `video/mp4`, `video/webm`, `video/quicktime`, `video/x-matroska`), matched however cased — with nothing between them are one block of uniform tiles instead of a row each (desktop: 148 px tiles, cap 8; Android: ~115 dp tiles, cap 6; the block, its "+N" overflow and the video tiles: section 3, "Blobs"); a document or file chip is a row of its own and breaks a run. The run must end at the newest stored row: live, a streamed step between two events splits them, while a reload, which has no streamed steps, may merge them. With `from`: one row per run of consecutive files from that agent (the row must be the last one: live, a streamed step between two files splits them, while a reload, which has no streamed steps, may merge them), headed by the agent's avatar and "Screenshot from TITLE" / "Screenshots from TITLE" (every file a picture), "Video from …" / "Videos from …" (every file a video) or "File from …" / "Files from …" (TITLE: the agent's current title, else `title`, else `role`); tapping the heading opens the agent's chat. Below it, the files as the attachment grid, aligned left, at most 520 px wide, then each caption (prefixed with the file name when there are several). |
| `attachment_preview` | yes | `sha` (the document), `preview` | The preview of the file with that `sha` changed (made or failed): update every document card in that chat for that `sha`, user attachments and media alike, and remember it for a card that comes later (history pages). Idempotent: it may come twice. No row of its own. |
| `memory_write` | yes | `path`, `reason` (`deleted` for a user's delete), `by` | Refreshes the memory view if it's open and not being edited. In a chat: a system line "Saved to memory: path" with the reason. |
| `permission` | yes | `request`, `decision: "allow"`, `mode: "auto"` | A record of a tool request allowed automatically. No rendering on desktop (deliberately: nothing happened that needs you). |
| `project` | yes | the project | Adds or renames it in the list. If it's the open project: refreshes its settings, retries opening its main chat if that had failed. |
| `project_deleted` | yes (newer servers; older ones: no) | `id` | Drops its chats; reloads everything (another project opens). Stored, so an app that reconnects hears it in the replay. |
| `project_mcp` | no | `server_id` | Project-level. If that project's settings are open, reloads `GET /projects/{id}/mcp` (its switches, policies, or its own servers changed). |
| `pr_status` | yes | the request: `thread_id` (the agent's chat), `repo`, `number`, `url`, `title`, `kind`, `branch`, `base`, `state` (`open`, `merged`, `closed`), `draft`, `checks` (`passing`, `failing`, `pending`, `none`, `unknown`), `conflict`, `reviews`, `changes_requested`, `head_sha`, `checked` (Unix ms) | Emitted to the agent's chat and its coordinator's. State: reloads the project's requests (the Pull requests panel), once for a burst. Transcript: updates that request's Git cards in place (section 4, "Pull request cards and the Pull requests panel"); never a row of its own, and nothing when there's no card. |
| `pull_request` | yes | `repo`, `number`, `title`, `url`, `kind` (`pull_request`, `merge_request`), `base`, `branch`, `exists`, `draft`; in the coordinator's chat also `from` (the agent's chat) | A Git card "Opened pull request #N" or "Updated merge request #N" with the repository and title, the request's status chips, and in the coordinator's chat "by" and the agent's title; **Copy link** copies `url`, **Open** goes to it (section 4). |
| `pulls` | no | `project` | Project-level: the project's list of requests changed. If it's the open project, reloads `GET /projects/{id}/pulls` (once for a burst). |
| `pushed` | yes | `repo`, `branch`, `commit`, `url` | A Git card "Pushed branch to repo"; **Open** goes to `url`. |
| `question` | yes | `id`, `text`, `ask`: `{kind, options, allow_other, network?}` (`network: {host}` on a network access request, NOTIF-006) | Reloads the inbox. A question card (section 4). In another chat: marks it unread. |
| `question_closed` | yes | `id`, `by`, `reason?` | The question's card shows as closed (section 4). `by`: `agent` (the agent that asked withdrew it), `coordinator`, `stopped` (its chat was stopped), `done` (its chat was marked done), `ended` (its consult agent ended). Sent just before `inbox_resolved`; servers before 1.26.2 send only that. |
| `rate_limited` | yes | `provider`, `retry_after` (seconds) | A warning line "provider is limiting requests; retrying in N s". |
| `relayed` | yes | `to` | Not emitted any more (older servers only). Show nothing. |
| `schedule_ran` | yes | `schedule`, `child` | (Older transcripts.) In the main chat: "Scheduled run started: name"; tap opens the new chat. |
| `automation_ran` | yes | `automation`, `name`, `child`, `run` | In the main chat: a calendar-clock row "<name> started" + **Open chat**; the name opens the automation. |
| `automation` | yes | `action`, `automation`, `by`, `reason`, `run`, `notify` | Updates the automations list. `notify: true`: a toast with the name and the run's outcome. In an agent's chat, `paused` shows "Paused <name>" + **Resume** and `deleted` "Deleted <name>" + **Restore** (`POST /automations/restore` with the event's `automation`). All text plain. |
| `automation_notice` | yes | `id`, `automation`, `name`, `error` | Reloads the inbox ("Automation couldn't start: <name>", opening the automation). |
| `skill_deleted` | yes | `name` | Project-level. Reloads the skill list (picker, Skills tab) if it's the open project. |
| `skill_saved` | yes | `name`, `description`, `by`, `action` (`created`, `updated`), `overrides` | Reloads the skill list if it's the open project. In the chat that saved it (an agent's approved save): a system line "Skill added: /name" or "Skill updated: /name" with the description. A user's save has no chat. |
| `start_phase` | no | `phase` (`machine`, `image`, `sending`, `repos`, `pulling`, `workspace`, `agent`; empty: the start ended), `since` and `began` (Unix ms: this step's start and the start's), `remote`, `machine` (its name), `built` (the image step is a build), `done` and `total` (`pulling`: layers; `workspace`: the repositories a machine copies), `bytes` (`workspace`: the repositories' bytes received so far), `image_built` (this start built the image), `took` (ms each finished step took, by step) | The open chat's start, step by step (section 4, "Start steps"): kept on the chat as `start` (removed when `phase` is empty, and on any `status` but `starting`). |
| `status` | yes | `status`: `idle`, `starting`, `running`, `done`, `stopped`, `error` (a chat waiting for its model is `error` too, with `model_wait` (newer servers): below); `pending` (any status but `running`/`starting`; newer servers only): the chat's messages still waiting; `queued` (newer servers): the `user_message` events still Queued ("Queued messages") | Updates the chat's status and `updated` (from `ts`). `running` resets `pending` to 0; any other status with `pending` sets it to that (the app's own count misses a turn that ends before it runs, which would leave the chat queued for good; an older server sends none, and the app's count stays). Any status other than `running`/`starting` ends streaming, closes the work row and clears the activity line. |
| `pending_spawn` | yes | `action` (`added`, `started`, `dropped`), `id`, `role`; `model`, `task` (added), `child` (started), `reason`, `by` (`user` or the coordinator's chat id) (dropped) | State: reads `GET /api/v1/pending-spawns` again (once for a burst) and rebuilds the sidebar's pending rows (section 4, "The sidebar"). Nothing in the transcript. |
| `timer` | yes | `action` (`set`, `fired`, `cancelled`, `moved`, `ended`), `timer` (`id`, `note`, `due` Unix ms, `every_s` (0: once), `fires`, `max_fires`, `expires`), `by` (`cancelled`: `agent`, `user` or `stop`) | A system line with the alarm-clock icon: `set` "Timer set: in 30m — «note»" (repeating: "in 30m, then every 10m"); `fired` "Timer fired — «note»"; `cancelled` "Timer cancelled" (`by` `user`: "You cancelled a timer"; `stop`: "Timer cancelled: chat stopped"); `moved` and `ended` nothing (nor an action the app doesn't know). The note is shown in the « » quotes, on one line (whitespace collapsed), as plain text (the agent's words: never markdown, never a link). The `set` line's "in 30m" is `due` minus the event's `ts` (to the nearest minute, the words of the timers chip, section 4), so the line from history reads as it did live; "every" is `every_s`. State: reads `GET /threads/{id}/timers` again when the event is for the open chat (once for a burst; the header's timers chip, section 4). |
| `subagent_finished` | yes | `child`, `role`, `title` | The agent's card shows "Reported back"; with no card, a line "Agent reported back: title". In another chat: marks it unread. |
| `subagent_started` | yes | `child`, `role`, `title`, `model`, `task`, `grant`: `{push, pr}` (the user's permission passed on with the task), `price` (may be empty) | An agent card (section 4). |
| `thread` | yes | the chat (`id`, `project_id`, `parent_id`, `kind`, `role`, `title`, `model_id`, `status`, `branch`, `session_id`, `created`, `updated`, `archived`, `machine_id`, `done_by`, `disk`) | Replaces the chat, keeping the local `unread` and `pending`; if the local copy has a newer `updated`, keeps its `status` too. Rebuilds the sidebar. Sent after every change to a chat's fields, a rename (`PATCH` `title`) and a model switch (the user's or a fallback) included. |
| `thread_deleted` | yes (newer servers; older ones: no) | `id` | Drops the chat. If it was open, opens the project's main chat. Reloads the inbox. Stored, so an app that reconnects hears it in the replay. |
| `review_changed` | no | any of `comment`, `state`, `deleted`, `discarded`, `reanchored` | If it's the open chat: reload `GET /threads/{id}/review`. |
| `review_reply` | yes | `comment`, `reply`, `repo`, `path`, `side`, `line_start`, `line_end`, `text`, `resolved`, `about` | Transcript: a "Replied on [file:line chip]" row (agent side) with "Resolved" when `resolved`, the comment's first line quoted, and the reply as markdown. If it's the open chat: reload its review comments. |
| `user_message` | yes | `text`, `grant`: `{push, pr}`, `attachments`: `[{sha, name, mime, size}]` (a document's also `preview`, its state when the message went), `skill` (the skill's name when the message started with `/name`), `review` (a code review), `reply_to` (a reply in a review thread), `queued` (true: the chat was in a turn, so the message waits for its current step), `via` (`"operator"`, newer servers: Operator proposed the message and the user approved its card; absent on a message the user sent themselves) | State: if the chat isn't working, `pending` goes up. Live with `queued`: the bubble is **Queued** (below, "Queued messages"); from history the flag is ignored (the chat record's `queued` says which still wait). Transcript: the user's bubble, with its files above it and a skill chip when it ran a skill. With `via: "operator"`: a small muted note under the bubble, the `headset` icon and "via Operator" (on a line of its own, above "Queued" when both apply); the agent reads it as Operator's, but the app draws it as any message. Any other `via` shows no note. With `review`: a "Code review · N comments" card instead of the bubble (section 4). With `reply_to`: "Reply on [chip]" above the bubble. With either, reload the open chat's review comments. |
| `warning` | yes | `message` | A notice on a chat, for example: a repository couldn't be updated from upstream when the chat started or began a turn (it may work from older commits; once per chat until the remote answers again), a repository left the project (once per removal to the project's coordinator, plus a follow-up when a shared copy a running chat held could finally move), or OpenRouter refused a request for lack of credits (at most once a minute). A system line with the `warning` icon (yellow triangle) and the message. |

**After a reconnect** (every `ready` after the first: a timeout, a sleep, the server restarted) both apps read `GET /threads`, `GET /inbox` and `GET /projects` again. The chat list is merged as at start (a chat the stream told a newer `updated` of keeps its `status`, `updated` and `pending`; the rest is the list's), and a chat the app knew before asking that the list no longer has is dropped as on `thread_deleted` (one created while the list was on its way stays). Opening a chat whose `GET /threads/{id}` answers 404 drops it too. This covers an older server's unstored `thread_deleted` and a replay that started after it. The inbox is read one load at a time, one more after, so two answers can't land out of order.

What the replay can't say is read again only where it matters. (When the server couldn't be reached meanwhile, the desktop also goes through its whole load, above.)

| Changed while the stream was away | Read again |
|---|---|
| Chats, inbox, projects, models and providers, upload limits, pending spawns, confirmations, resources, Work | After every reconnect |
| The open chat's step, running command and use; the open project | After every reconnect, for the one that's open |
| The feed | After every reconnect, once it has been read |
| Machines, connected tools (MCP), Git connections, backups | When a screen that shows them opens, on the next event that says they changed, and at a full load (the start, or a server that couldn't be reached) |
| Automations, pull requests (`pr_status`), artifacts, timers | By the replay: their events are stored |

<!-- source: internal/core/tools.go:222, 278, 291, 319, 342, 390, 483, 526-545, 579, 606, 632; internal/core/permissions.go:27, 45, 82, 88; internal/core/artifacts.go:49-51; internal/core/cleanup.go:295, 371; internal/core/net.go:241; internal/core/env.go:170-193, 580, 614; internal/core/retention.go:115-139, 342-345; internal/core/skills.go:520-521, 553, 685-686, 694; internal/core/titles.go:88, 115; internal/core/done.go:137, 153, 161, 306, 329-333; internal/core/runtime.go:215, 285, 317, 663, 900, 916, 950, 995, 1070; internal/core/stats.go:13-22, 96, 112; internal/core/upstream.go:81, 138-143, 312, 365-374, 429; internal/core/repocleanup.go (the removal notice); internal/core/machineapi.go:220, 264; internal/core/machines.go:506; internal/core/usage.go:73; internal/core/automations.go (automation, automation_ran, automation_notice); internal/core/ctl.go:40, 238; internal/api/api.go:563, 697, 704, 886, 923, 999; internal/api/machines.go:82, 105; internal/store/store.go:602-620; Sh1d0w/switchboard:src/backend.cpp:1418-1600; Sh1d0w/switchboard:src/chatmodel.cpp:404-588; timer: Sh1d0w/switchboard:src/chatmodel.cpp:247-267, 743-763; Sh1d0w/switchboard:src/backend.cpp:84-96, 2846-2848; Sh1d0w/switchboard:src/MessageDelegate.qml:801-803; mediaGroup: Sh1d0w/switchboard:src/Ui.qml (isImage, isVideo); Sh1d0w/switchboard:src/chatmodel.cpp (tileableMedia, the merge); switchboard-android core/src/main/java/app/switchboard/core/store/Blobs.kt (isPicture, isVideo); switchboard-android core/src/main/java/app/switchboard/core/chat/Transcript.kt (the merge) -->

A thread's `status` can be `idle`, `starting`, `running`, `done`, `stopped` or `error`.

**Waiting for the model** (newer servers). A chat whose turn failed because its model couldn't be reached (the endpoint refused, dropped the connection, or answered 502, 503 or 504) has status `error` and, on its record (`GET /threads`, `GET /threads/{id}`), `model_wait`: `{since, error}` (Unix ms, the error). The server probes the model's provider (30 s, backing off to 5 min) and, when it answers, the chat carries on by itself (a note to its agent, status `idle` then `running`), and `model_wait` goes. The wait outlives the idle stop and a server restart; Stop, Done, archiving or deleting the chat end it, and a message from the user starts a turn as usual. A chat woken six times without its model answering once (the endpoint answers its model list but can't serve the model), or waiting 6 hours, fails for good: status `error` with an error row, its coordinator told. A model server that hangs instead of refusing isn't a wait: the agent's own timeout gives the request up, and the turn fails as any other. Apps don't notify a waiting chat; a wait given up (6 hours, or six wakes) is notified once, as a failure ("its model couldn't be reached"); a wait ended by archiving isn't notified. A coordinator isn't "finished" while one of its agents waits for its model (the server counts it at work). Apps show such a chat as waiting, not failed: the status reads "Waiting for the model" with the `unplug` icon (muted), it isn't listed under "Needs you", and its row isn't red. A `status` event `error` carries `model_wait` while the chat waits; when a wait ends without another status (6 hours, archiving), a `status` `error` without it follows. Earlier servers of this feature sent `model_wait` only on the record: an app that reads `GET /threads/{id}` (or the list) on `status` `error` works with both. Any other status drops it. A `thread` event doesn't carry it.

**The running command** (newer servers). `GET /threads/{id}` also has `command`: `{id, title, since}`, the shell command the chat's agent runs now, the oldest when it runs several at once (absent when none; each one's `tool_progress` and its `tool_call` say when it starts and ends): an app opening a chat mid-command, or reconnecting (progress isn't replayed), shows the activity line from it (above, `tool_progress`) until the next event. `since` is the server's clock: apps keep it so and apply their clock offset when they show the time, learning the offset from live events' `ts` (not replayed ones) and answers' `Date` headers.

## 3. REST calls

All calls are under `/api/v1`, take and return JSON (`Content-Type: application/json`), and answer errors as `{"error": "message"}`: HTTP 404 for "not found", 409 for "version conflict", 400 for anything else, unless noted. Successful commands without data answer `{"ok": true}`. The desktop gives each call a 60 s timeout (10 min for `/models/test`).

<!-- source: internal/api/api.go:36-50, 1082-1109; Sh1d0w/switchboard:src/backend.cpp:317-347 -->

### Trying it with curl

curl sends no `Origin` or `Sec-Fetch-Site` header, so it passes the cross-site guard just as a native mobile client does. Ids look like `pj_0a1b2c3d4e` (project), `t5f6a7b8c9d` (chat), `ib_…` (inbox item), `ar_…` (artifact).

```bash
S=https://box.your-tailnet.ts.net

# Is it there, and which version?
curl -s $S/api/v1/health
curl -s $S/api/v1/whoami

# Follow every event from the start (-N: don't buffer)
curl -N "$S/api/v1/stream?since=0"

# Upload a file to a chat, then send a message with it and a push/PR grant
curl -s -X POST "$S/api/v1/threads/t5f6a7b8c9d/attachments?name=screenshot.png" \
  -H 'Content-Type: application/octet-stream' --data-binary @screenshot.png
# → {"sha":"9f86d0…","name":"screenshot.png","mime":"image/png","size":48213}
curl -s -X POST $S/api/v1/threads/t5f6a7b8c9d/messages -H 'Content-Type: application/json' \
  -d '{"text":"Fix the layout bug in this screenshot, then push and open a PR",
       "grant":{"push":true,"pr":true},
       "attachments":[{"sha":"9f86d0…","name":"screenshot.png"}]}'

# What's waiting for you, and approve one item
curl -s $S/api/v1/inbox
curl -s -X POST $S/api/v1/inbox/ib_1a2b3c4d5e/answer -H 'Content-Type: application/json' -d '{"text":"approve"}'
```

### Calls per feature

| Feature | Calls | Notes |
|---|---|---|
| Health and version | `GET /health`, `GET /whoami` | Section 1 |
| Device auth: claim, pair, devices | `POST /auth/claim` `{secret, name, kind}` → `{device, token}` (409 claimed, 403 wrong secret), `POST /auth/pair` `{code, name, kind}` → `{device, token}` (403 unknown or used code), `POST /auth/pair/code` `{scope, caps, minutes}` → `201 {code, scope, caps, expires_at}` (Owner; an Owner-scope code needs a confirm credential), `GET /auth/devices` (Owner), `PATCH /auth/devices/{id}` (Owner; promoting a device to Owner, or demoting another Owner — its scope, or its `approve` — needs a confirm; giving `approve` doesn't; the last Owner's scope: `409 last_owner`), `POST /auth/devices/{id}/revoke` (any device for its own id — signing out, no confirm, `409 last_owner` for the last Owner; the Owner for another device, another Owner needing a confirm; the revoked token gets `401 device_revoked` and its streams and live screens close) | Section 1, "Device tokens and pairing". The token is shown once: store it per server. Your scope and caps: `/whoami.security.device`. |
| Device auth: confirmations | `GET /auth/confirmations` (the cards: `pending` ones wait for an answer, `issued` ones record a confirm token), `GET /auth/confirmations/{id}` (one card: poll it while it waits), `POST /auth/confirmations/{id}/answer` `{approve}` (another Owner device — the raising device's own answer is refused), `DELETE /auth/confirmations/{id}` (the raising device cancels a card it raised — a secret-issued card, belonging to no device, any Owner may cancel; another Owner denies instead), `POST /auth/confirm` `{purpose, method, path, body_sha256[, secret]}` → `{confirmation_id, token, expires_at}` (an Owner device, or the bootstrap secret with `secret`; the token rides as `X-Switchboard-Confirm`), `POST /auth/confirmations` `{purpose, method, path, body_sha256}` → `{confirmation_id, expires_at, approvers_online}` (the requesting device raises a card; at most 3 waiting per device, else `429`; `GET /auth/confirmations?status=pending` lists the waiting ones, past-due ones listed `expired`; event `auth_confirmation` `{id, status}` to Owner devices), `GET /auth/audit` (Owner) | The confirm routes' `409 {"error": "confirm_required"}` tells the client to raise one. A confirm token is single-use and bound to one method, the request's canonical target (see "Confirming a change" above — the query counts) and body hash; a device's token never rides its own device's request (403). A card id rides on the raising device's own request: poll `GET /auth/confirmations/{id}` until its `status` is `approved` and send the request once (sent earlier: `409 confirm_pending`, the body unread); the card runs it once. A cancelled card answers `409 {"error": "this confirmation was cancelled"}`. |
| Device auth: enforce | `POST /auth/enforce` (Owner) → `{ok, mode: "enforced"}` | Kept for apps from before 2026-12-26 (it ended the grace period, which is gone): a server that answers it is enforced already |
| Vault key | `GET /vault` (Owner; metadata: `key_id`, `rotating`, `exported_at`, `exported_stale`, `old_keys`, `retired_keys` — `[{key_id, created}]`, `[]` when none, never a key's text — `format`), `POST /vault/export` (Owner + confirm; the `.sbvk` file as an attachment, `Cache-Control: no-store`), `POST /vault/export/ack` (Owner, no confirm; `{key_id, created}` from the file; answers the `GET /vault` object; `409 export_stale` with a `detail` when it isn't the last export prepared under the key in use), `POST /vault/rotate` (Owner + confirm; runs in the backup job's slot), `POST /vault/retired-keys/forget` (Owner + confirm; `{key_ids: [...]}` or `{all: true}`, exactly one; answers `{ok, forgotten, retired_keys}`; the key in use 400, an unknown id 404 with nothing forgotten, `409 "rotation in progress"` while a rotation is under way or unresolved) | Settings → Security. The export downloads the keys to keep offline; a client acknowledges it only after the file is written and synced to disk, and only then does `exported_at` move. `exported_stale` says the last kept export was under a key since rotated away from (it can't restore later backups). A rotation re-seals everything and keeps the old keys — they stay in the `.sbvk` history and the database, never pruned by retention, until the Owner forgets them (archives sealed under a forgotten key can't be restored any more; say so before asking for the confirmation) or a discard-credentials restore. |
| Machine token (Owner) | `POST /machines/{id}/rotate` → `{token}` (shown once; the machine's old token ends at once) | An expired machine's way back: put the token on it, or re-enrol it. |
| Update the server | `PUT /server/update/swbctl`, and `PUT /server/update/swbctl.sig` for a release-build server (raw bytes, 512 MB max, 1 MB for the signature; `switchboardd` and `sbctl`, an older app's uploads, are refused with "this app is older than the server: update the app"; any other name with 400 "an update carries swbctl (and its release's swbctl.sig) only"), `POST /server/update` `{version, binary_sha256, sig_sha256}` (202; the one confirmed request of an update, the uploads are staging, on a server with `update_one_confirm`; 400 when the signature doesn't fit, or for a release older than a release-build server), `POST /server/restart` (202). Every refusal carries a stable `code` beside `error` (`trial_open`, `older_than_server`, `unordered_version`, `unsigned`, `manifest_mismatch`, `untrusted_key`, …; the list is in the REST reference, "Refusal codes"): map by `code`, fall back to the text for a server from before the codes, and show a general sentence for a code you don't know | The desktop (**Update server**: `swbctl` and `swbctl.sig` from `swbctl release fetch`) and `swbctl server update` |
| Live events | `GET /stream`, `GET /last_event` | Section 2 |
| Chat resources (Docker for agents) | `GET /threads/{id}/resources`, `POST /threads/{id}/resources/{kind}/stop`, `DELETE /threads/{id}/resources/{kind}/disk`, `GET`/`POST /projects/{id}/resources…`, `GET`/`POST /machines/{id}/resources…`, `GET /resources`, `/resources/setup`, `/settings/resources`; chats' `resources`, projects' `docker`, machines' `capability` and `resources` | Additive (no level): gate on machines' `capability`. Section 4, "Chat resources" |
| Project events (unused by desktop) | `GET /projects/{id}/events?since=`, `GET /projects/{id}/last_event` | |
| Sidebar | `GET /projects`, `GET /threads` (all chats, with `pending`), `GET /inbox`, `GET /pending-spawns`, `DELETE /pending-spawns/{id}` | Pending spawns: section 4, "The sidebar" |
| Open a project | `GET /projects/{id}` → `{project, secrets}`, `GET /projects/{id}/artifacts?limit=1000`, `GET /projects/{id}/pulls`, `POST /projects/{id}/main` | `main` returns the project's main chat, creating it on first use, and warms it up. A main chat the app already knows opens at once, `main` going out beside it. Its error is shown as "This project can't start its agent yet: …" with **Open project settings**. |
| Open a chat | `GET /threads/{id}` → `{thread, todos, stats, placement, start}`, `GET /threads/{id}/events?since=` | Section 2 |
| Send a message | `POST /threads/{id}/messages` `{text, grant: {push, pr}, attachments: [{sha, name, mime, size}], now, client_id}` | Empty text and no files: 400 "empty message". On failure the desktop toasts "Not sent: …" and gives the text and files back. `now: true` (Ctrl+Enter while the agent works) is Send now: the message is stored, then the chat is interrupted as below. `client_id` (optional, at most 64 characters, else 400): the app's own id for the message. The same one again in the same chat within 10 minutes, with the same text, isn't posted twice: it answers `{"ok": true, "duplicate": true}` (a send still under way is waited for; one that failed is forgotten, so its retry is posted). With another text it is 409 and nothing is posted: a new message needs a new id. Kept in the server's memory (at most 4,096): a restart between the two posts the retry. Both apps send one with a document's comment and with a canvas's comments ([Comments wait, then go together](#canvas-comments-wait)), and keep it for the retries. |
| Send now | `POST /threads/{id}/interrupt` `{defer}` (optional body) → `{interrupted, deferred, command}` | The chat's current turn is cancelled (as Stop's cancel: the work stays) and its waiting messages start the next turn at once. With `"defer": true` (newer servers; the apps send it), while its agent runs a shell command nothing is cancelled: `{"interrupted": false, "deferred": true, "command": {id, title, since}}`, an `interrupt_deferred` event, and the messages reach the agent with the command's result. Without it (older apps, and **Interrupt anyway**): cancelled as before. `interrupted` `false` without `deferred`: the chat isn't in a turn, or none of the user's messages wait (the agent took them meanwhile). `"now": true, "defer": true` on a message is the same Send now. |
| Attach files | `POST /threads/{id}/attachments?name=` (raw bytes) → 201 `{sha, name, mime, size}`, `DELETE /threads/{id}/attachments/{sha}` | Below |
| Stop | `POST /threads/{id}/stop`, `POST /threads/{id}/stop?tree=1` (with its agents) | |
| Switch model | `PATCH /threads/{id}` `{model_id}` → the chat | Unknown model: 400 |
| Rename a chat (unused by desktop) | `PATCH /threads/{id}` `{title}` | |
| Archive, restore | `PATCH /threads/{id}` `{archived: true \| false}` | Restoring also clears a done mark |
| Delete a chat | `DELETE /threads/{id}` | Runs in the background; the apps hear `thread_deleted`. The project's main chat can't be deleted on its own (400 "the project's main chat can't be deleted on its own: delete the project instead"). |
| Delete archived chats | `POST /projects/{id}/archive/delete` `{older_than_days}` (0 to 36500) or `{ids}`, and `discard_work` → `{deleted, skipped: [{id, reason, code}]}` | The answer is the plan; chats that hold unsaved or unmerged work stay unless `discard_work`; the deleting runs on and ends with `archive_deleted`. Section 4. |
| Mark done | `POST /threads/{id}/done`, `?discard=1` → 200 `{done, later}` or 409 `{error, uncommitted}` | Section 4 |
| Code review | `GET /threads/{id}/review`, `POST /threads/{id}/review/comments`, `PATCH`/`DELETE /threads/{id}/review/comments/{cid}`, `DELETE /threads/{id}/review/comments`, `POST /threads/{id}/review/comments/{cid}/replies`, `POST /threads/{id}/review` | Section 4, "Code review on the diff". |
| Changes on the branch | `GET /threads/{id}/changes` → per repository, its `head` and its files with `path` and `patch` | Read from the branch as last published, so it lags a running agent by one turn. The apps read it when the Pull requests view, a request's Changes or a branch shows, and again when a turn ends meanwhile. Each read runs a check container per repository; the server keeps a chat's last answer while nothing it came from moved (a publish, a push to the chat's branch, a new base, a review comment's commit; at most 10 minutes), so reading it again costs nothing. |
| Needs you | `GET /inbox` (pending; `?all=1` for all), `POST /inbox/{id}/answer` `{text}` | Section 4 |
| An approval's staged diff | `GET /inbox/{id}/diff` → one repository's changes, shaped like an entry of `GET /threads/{id}/changes` (`{repo, branch, head, base, commits, files, truncated, error}`) | Push and PR approvals only (400 for any other; 404 for no such item). The server takes the repository and the staged commit from the stored item, never from the request, and reads the diff from its host-only stage copy: what approving publishes, not the branch in the agent's mirror. `head` is the staged commit; `base` the branch it's compared with (the PR's base when the agent named one, else the remote's default branch), from their merge-base. A non-empty `error` (the approval was answered and its staged copy dropped, say) is shown instead of a diff. Section 4. |
| Pull requests | `GET /projects/{id}/pulls` (`?chat=` for every one of a chat's) → a bare array of requests, newest first: every open one, and the 20 closed or merged ones that changed last within the last 7 days (not the project's whole history): `{thread_id, repo, project_id, kind, number, url, title, branch, base, state, draft, checks, conflict, reviews, changes_requested, head_sha, checked, created, updated}` | Loaded when a project opens and on reconnecting; reloaded on `pulls` and `pr_status`. One request at a time: a newer answer is never overwritten by an older one. Section 4, "Pull request cards and the Pull requests panel". |
| Artifacts list and search | `GET /projects/{id}/artifacts?q=&kind=&chat=&updated_after=&updated_before=&sort=&order=&limit=&offset=` | A bare array, newest first, 200 by default, 1000 at most; the total is in `X-Total-Count`. `kind` may repeat or be comma-separated; times are Unix ms. `sort`: `updated`, `created`, `title`, `size`. |
| Read an artifact | `GET /artifacts/{id}`, `GET /artifacts/{id}?version=N` | A `plan` also carries `page`: the HTML page the server builds from its text. Show it in the sandbox like an `html` artifact (it asks for the theme), with the markdown as its source view and what an edit changes. A plan that isn't in the plan format (one from before 1.23.0, a user's own edit) comes without `page`, as from an older server: render the markdown. A design canvas comes with this server's canvas bar and script, whichever server saved it. Every artifact carries `canvas`: `2` when the server built that version's page as a design canvas (an agent's canvas source, or the user's edit of a canvas, built again), `0` otherwise (absent from older servers: treat as 0). Only a `2` is hosted (below). A design canvas's `content` is sent with its shared SVG definitions once: a `<template id="sb-defs-store">` at the start of the artboards holds each distinct `<defs>` once (`<svg data-sb-d><defs>…</defs></svg><!--sb-d-->` per entry), and each artboard's copy of them is an empty `<svg data-sb-defs data-sb-refs="0 3">` naming its entries; the page's script fills the copies back in before the artboards are drawn, so render the content as it comes (a 24-artboard canvas: 1.24 MB as saved, about 0.6 MB sent; switchboard-core: `internal/core/canvasdefs.go`). The store is the first element of the artboards' `#world`, and the script reads it only there: a `<template>` with that id inside an artboard is the design's own markup, and a page whose artboards carry any of these marks themselves (or a definition holding `</template>`) is sent as it is stored. The server sends this form only when expanding it gives back the stored page byte for byte. An edit sent back in that form (`PUT`) is expanded first, so it is stored and checked as written (sent back unchanged, it is stored as the page it was); a definition may be edited in its store entry, and reaches every artboard that has it. One whose marks no longer read as they were sent (an entry or a `data-sb-refs` list changed, a number with no entry), or that would expand to more than 4 MB, is refused with 400 and nothing is saved: show the error, keep the edit. A download saves the page as sent, which the page draws the same. A canvas page carries its own Content-Security-Policy meta, first in its head: only its own script (by hash) runs; inline styles, `data:` images and fonts load. An app's own scripts (injected or run by the WebView) and its theme `<style>` aren't affected. |
| Answer a plan's question | `POST /artifacts/{id}/answer` `{version, q, a, thread_id}` | From API level 5. The page of a plan's newest version has answer buttons when the request for it declared level 5 (`Switchboard-Client-Api`). A click writes the console line `sb-plan {"t":"answer","q":0,"a":1}`: take it only from a `plan` artifact's `page`, only as whole numbers from 0 to 9, ignore any other shape, and send it with the version shown and the chat a canvas comment would go to (section 4). The server writes the message, never the app. Then show the artifact it answers with (no second read) without loading the page again: `sbPlan.update(page)` in the open page, with the new `page` as a string, puts it in place and answers `true` (anything else: load the page). When the `page` is the one already open (the answer was sent but not marked), and on an error, call `sbPlan.retry()`, which gives the buttons back. On an error also show why, and read the artifact again (`409`: it changed or was answered elsewhere). |
| Edit an artifact | `PUT /artifacts/{id}` `{content, base_version, title}` | 409 when `base_version` isn't the latest (section 4). Answers with the artifact as saved; a `plan` with its new `page`, so the view shows the page again (an older server sends none: read it again, or show the markdown). An edit of a design canvas that the server's check refuses is saved as a plain page (`canvas: 0`) and the answer carries `canvas_refused`, why: say "Saved as a plain page: <why>" (both apps do, as a toast). |
| Delete artifacts | `POST /projects/{id}/artifacts/delete` `{ids}` → `{deleted}`, `DELETE /artifacts/{id}` | All or nothing. The desktop uses the first. |
| Project memory | `GET /projects/{id}/memory` (file names), `GET`, `PUT` `{content}` and `DELETE /projects/{id}/memory/{path}`, `GET /projects/{id}/memory-search?q=` (20 hits) | The desktop encodes each path segment; new files must look like `notes/testing.md`. |
| Project skills | `GET /projects/{id}/skills`, `GET /projects/{id}/skills/{name}?source=`, `PUT /projects/{id}/skills/{name}` `{description, arguments, body, base_version}` or `{content}` → `{ok, created}`, `DELETE /projects/{id}/skills/{name}` | Section 4. A `base_version` that isn't the current one: 409. |
| Memory search settings | `GET /memory-search`, `PUT /memory-search` `{embedding_model}` | Settings → Models |
| Files | `GET /blobs/{sha}` | Below |
| Create, edit, delete a project | `POST /projects`, `PATCH /projects/{id}`, `DELETE /projects/{id}` | Fields: `name`, `repos` (each `{name, url, conn, branch}`: send every field back as read, `branch` included, or it's cleared; `branch` empty is the remote's default branch, else a branch name the server checks, 400 when it isn't one or the remote doesn't have it), `bootstrap`, `start_hook`, `env`, `default_model`, `network` (`open`, `restricted`, `none`), `allow`, `permission` (`auto`, `ask`), `machine_labels`, `fallback_model`, `default_agent_model`, `default_agent_effort` (API level 4) |
| Resync a repository | `POST /projects/{id}/repos/{repo}/resync` → 200 `{state, message, checked, problems?}` when it's done (minutes for a large repository: allow 25), or an error with the reason | `GET /projects/{id}` → `repo_mirrors` `{"<name>": {state, message, checked}}`: the server's shared copy as last checked, `state` `ok`, `missing` or `damaged`. No entry: no agent needed it yet. No `repo_mirrors`: a server from before; offer no Resync. The row shows a chip for `missing` and `damaged` with the message; a Resync's answer is shown as it came, with each of its `problems` (a warning, not a failure: the server's copy is sound). Then load the project again |
| Project image | `POST /projects/{id}/build`, `?force=1` (Rebuild) → 200 `{status: "ready"}`, 202 `{status: "building"}`, or 202 `{status: "none", reason: "no_machine"}` (no machine online: it's built when one is) | Progress arrives as `build` and `build_log`. Show the image's state from the project: `build_status` `ready` with "Built on `build_machine_name` · `build_seconds` as a duration" (desktop: "Built on GMKtec M3 · 2 min"; "the server" for `build_machine` `local`; no line when the fields are absent), `building` ("Building on `build_machine_name`…" when named, "the server" for `local`), `failed`, and `none`: with `build_reason` `no_machine` "Not built yet: no machine is online. It's built as soon as one is."; else "Not built yet" (also for `build_reason` `interrupted`, a build the server's stop cut, and any reason the app doesn't know). The state is the saved script's: while an agent's proposed script builds (the approval card), it reads `building`, and goes back to what it was if that build fails. Fields a server before 2026-12-12 doesn't send are absent: show the state as before |
| Project secrets | `PUT /projects/{id}/secrets/{name}` `{value, scope}` (`chat`, `start`, `build`), `DELETE /projects/{id}/secrets/{name}` | Values never come back: `GET /projects/{id}` lists names |
| Registry logins | `GET /projects/{id}/registry-logins` → `[{host, username}]`, `PUT /projects/{id}/registry-logins/{host}` `{username, password}` → `{host, username}`, `DELETE /projects/{id}/registry-logins/{host}`; `GET /projects/{id}`' `registry_logins` | Passwords never come back. Section 4, "Registry logins" |
| Network presets | `GET /presets` → `{"@name": [hosts]}` | Project settings loads it each time it opens: a chip per preset, sorted by name, its hosts as the tooltip. If the call fails no chips show, and the project's saved `@` entries are kept on save. |
| A project's chats (desktop: create unused) | `GET /projects/{id}/threads`, `POST /projects/{id}/threads` `{title, model_id, kind, text, grant}` | The desktop doesn't create top-level chats, but shows the ones made here (by `swbctl chat new`, say) in the sidebar, after the main chat's agents. |
| Automations | `GET /automations?project=`, `GET`/`POST /automations`, `PATCH /automations/{id}` (`if_rev`, `resolves`, `allow_mcp_ask`), `DELETE /automations/{id}`, `POST /automations/{id}/run`, `GET /automations/{id}/runs`, `POST /automations/preview`, `POST /automations/restore` | See [AUTO-001…010](features.md#auto-automations). The schedules routes remain as aliases. An automation's `mode` is `helper` (an agent under the coordinator; show it as "agent") or `chat`: the server takes `agent` as `helper` on input, but stores and answers `helper`, which the released apps compare against. The editor shows **May use 'Ask' tools without asking** when `GET /projects/{id}/mcp` has a server with `enabled` and `network` isn't `none` (or the switch is already on). |
| Connected tools: servers | `GET /mcp/catalog`, `GET`/`POST /mcp/servers` (`scope`, `global_on`), `PATCH /mcp/servers/{id}` (`global_on`, …), `DELETE /mcp/servers/{id}`, `POST /mcp/servers/{id}/disconnect`, `POST /mcp/servers/{id}/refresh-tools` | Settings → Connections → Connected tools: the servers with `project_id` empty, each with its **Everywhere** switch (`global_on`); then **Projects' own tools**, the others grouped by `project_id`, read only, each group linking to that project's settings. See [MCP-001…004, MCP-014, MCP-015](features.md#mcp-connected-tools). Never shows a key: `has_key` only. |
| Connected tools: sign-in | `POST /mcp/servers/{id}/auth` `{callback_url}` → `{url, state, callback_url, scopes, issuer}`, `POST /mcp/auth/complete` `{state, code, iss?, error?}` or `{redirect}`, `DELETE /mcp/auth/{state}` | Section 4, "Connected tool sign-in". |
| Connected tools: a project | `GET /projects/{id}/mcp` (`servers` with `enabled`, `choice`, `project_id`, `global_on`; `context`), `PUT /projects/{id}/mcp/{server}` `{enabled?, tools?}` (send `tools` alone to leave the switch), `DELETE /projects/{id}/mcp/{server}`, `POST /mcp/servers` with `scope: "project:<id>"`, `DELETE /mcp/servers/{id}` (its own), `GET /projects/{id}/mcp/calls?limit=&before=`; `GET /projects/{id}` (`mcp_reach`) | Project settings → Network & tools → Connected tools: Everywhere (`global_on`), This project's own (`project_id`), Off everywhere; the line from `context`; the Network line. Changes apply at once (no Save). See [MCP-005, MCP-015, MCP-016](features.md#mcp-connected-tools). |
| Providers and models | `GET /providers`, `POST /providers` `{name, kind, base_url, api_key}`, `DELETE /providers/{id}`, `POST /providers/{id}/refresh`, `GET /models`, `PATCH /models/{id...}` `{price_in, price_out, price_cached, context, label}`, `POST /models/test` `{id}` | Model ids contain `/` (`provider/model`): the PATCH route takes the rest of the path as the id, and the desktop sends it unencoded. `/models/test` can take minutes. `label` is the user's display name for the model (at most 60 characters, one line of plain text; `""` clears it): show `caps.label` wherever a model is named (it is the user's name when there is one, else the vendor's), and put `caps.label_user` in the rename field. |
| Usage | `GET /usage?days=` (1 to 366, default 30). A row's `tokens` is its total, `input + cache_write + cached + output` (additive; an older server has none: add the four up): show it wherever a client totals tokens, never `input + output`, which leaves out the cache (nearly all of a Claude Code chat's prompt). The dashboard's Today window is `days=1`. No event says a request was recorded: a dashboard that stays open reads `days=1` again 1.5 s after a chat's `updated` moves on and every 30 s, and an older answer never replaces a newer one, so its tokens and cost never stand behind its chat counts | Settings → Usage, Dashboard |
| Usage over time | `GET /usage/report?days=` (1, 7, 30, 365), only when `/whoami` says `"usage_report": true`; from an older server, `GET /usage?days=` for the totals and breakdowns, without 1 year, the chart, the comparison and the plan limits. Section 4, "Usage page" | Settings → Usage |
| A chat's use | `GET /threads/{id}/usage/summary`, only when `/whoami` says `"chat_usage": true`. Section 4, "Context gauge" | The gauge's panel |
| A chat's activity log | `GET /threads/{id}/audit/commands`, `GET /threads/{id}/audit/network`, only when the server's `api` is 7 or more ([their fields](rest-api.md#a-chats-activity-log)). Totals, filters and grouping are the server's: a client shows them as they come. Never say a row is a page or a request: it is a host | CHAT-023 |
| Archive retention | `GET /settings/retention` → `{days}`, `PUT /settings/retention` `{days}` | Section 4 |
| Git connections | `GET /connections`, `POST /connections/github` `{name}` → `{url}`, `POST /connections/github/token` `{name, token}`, `POST /connections/gitlab` `{base_url, token}`, `PATCH /connections/{id}` `{name}` and/or `{token}`, `GET /connections/{id}/repos?q=`, `DELETE /connections/{id}` | GitHub App setup finishes in the browser; several named accounts; a token connection shows its expiry (`expires` absent: never) and offers Replace token |
| Machines | `GET /machines`, `POST /machines` `{name, labels, capacity}` → `{machine, token, install, server, plain_ok}` (Owner + confirm: the token lets a computer take chats and their secrets), `PATCH /machines/{id}` `{name, labels, capacity, state, price, docker_no_vm, docker_cache_max}`, `DELETE /machines/{id}`, `?force=1`, `GET /machines/{id}/usage` (503 when not available), `GET /machines/{id}/storage[?refresh=1]` (503 not available, 409 machine too old: "update this machine"), `POST /machines/{id}/storage/clean` `{kind, id}` → `{freed, done}` (409 `{error}`: not offered now, with the reason); see the REST reference. Read the storage on opening its tab, after a clean-up and on the user's refresh, never on a timer (a scan walks the machine's files); show a disabled button's `why_not` on hover, a clean-up's cost in its confirmation (the desktop words it from `kind`, `current` and `pulled`; the `note` on hover). An image with `current_unknown` shows as unknown, not earlier. A clean-up answer whose `done` says it is still running on the machine isn't an error; with `freed` 0 show `done` alone. Wait about 11 minutes for a clean-up (a tidy may take 10 before the server answers); past that, say it is still running on the machine. A new reading disarms an armed clean-up (rows move), and buttons wait while one is read. When the storage can't be read, still offer Tidy now (it needs no reading), except for the 409 "update this machine". Say what Tidy frees from `totals.tidy` when it is there (additive; an older server has only `totals.reclaimable`, what the buttons free together, which no longer counts the current images of projects used there and package caches); a chat row's `state` may be `deleted` (a folder whose chat is gone, swept soon), shown as such. The low-disk notice follows the server's floor: below 15% of the disk free, at least 5 GiB, at most 100 GiB (a machine's `disk.low` says it in the list). A machine's `outdated` `{build, arch, self_update, reason?, since}` (absent while it fits) means its hello is refused for another build or runner: show it as outdated, with "updating itself" when `self_update` is true and "update it by hand" when false (another CPU than the server's, and the server is a development build, with no release to download for it, or older than the machine). Show `reason` (additive; absent from an older server) after it as it is: why it must be updated by hand, or why its last try to update, or the server's download for it, failed. `outdated` is kept in memory: it clears on a fitting hello, 15 minutes after the machine's last refused hello (it then shows `online: false`), and is absent after a server restart until the machine's next hello. A machine's `online` turns false at once when its service stops or restarts (its agent says so), not only after 45 s without a poll; a restart's hello turns it true again within seconds. A machine's `running` is the chats that take its `capacity`; its `orchestrators` (additive; absent from an older server, which counts them in `running`) are the projects' main chats live there, which take none: never add them to `running` against `capacity`. A machine's `disk` `{free, total, low}` shows in the list. A machine's `docker` `{version, source, package?, latest?, live_restore, rootless?, notices?}` (absent until it has been read: a machine that said hello, or the server's own computer after its first reading; an older machine has none) is its Docker: `source` `ce` (Docker CE), `distro` (the distribution's package, `package`), `other` (a static install, Docker Desktop, a snap) or `""` (unknown); `latest` Docker CE's newer version the machine's package lists know of; show "Docker 29.1.0 (Docker CE)" in the machine's details, and each of `notices` `[{text, command?, docs?}]` (a distribution's Docker, an update available, live-restore off, a prune of Switchboard's build cache that failed) as a line under the machine: `text` as it is, with **Set up again**, and the same copy + How to fix as a capability's cause: `command`, the root command that fixes it on that computer (`sudo <its swbctl> docker-config update`, or `sudo <its swbctl> machine setup --limits` where chats have no memory ceiling together; absent where it doesn't, e.g. Arch's own package), to copy; `docs`, the how-to's part. `latest` is the only name for the newer version (no `update` field). A machine sends its Docker with every poll, and a `machines` event says when it changed (a notice that Set up again fixed goes away within about 30 seconds): reload the list then, not on a timer. `GET /machines/{id}/usage` carries the same as `docker_host`. A machine's `pressure` `{level, reason, …}` (additive; [its fields](rest-api.md#machines)) is how hard it is pressed: show `busy` as a warning and `high` as a problem on its row with `reason` as it is, nothing for `ok`, for a level you don't know and without the field; the usage view shows the figures, those that are there. A `machines` event says when a level changed; the figures between come with the next load | Settings → Machines → ⓘ → Usage / Storage |

<!-- source: internal/api/api.go:51-658; internal/api/artifacts.go:15-104; internal/api/machines.go:20-108; internal/api/update.go:217-243; Sh1d0w/switchboard:src/backend.cpp:610-641, 826-861, 972-982, 1080-1154; Sh1d0w/switchboard:src/MemoryView.qml:23-83; Sh1d0w/switchboard:src/ProjectDialog.qml; Sh1d0w/switchboard:src/ModelsPane.qml:36-45, 99-225; Sh1d0w/switchboard:src/UsagePane.qml:16-18; Sh1d0w/switchboard:src/GitConnections.qml:23, 210, 257, 379; Sh1d0w/switchboard:src/MachinesPane.qml:23-59, 159-166; internal/api/skills.go:10-79; internal/core/cleanup.go:205 -->

### Uploads

A file is uploaded as soon as it is added to the message being written, then the message is sent with references to the uploads.

```
POST /api/v1/threads/{id}/attachments?name=<percent-encoded file name>
Content-Type: application/octet-stream

<raw bytes>
```

Answer: 201 `{"sha", "name", "mime", "size"}`, and `preview` for a document (section 4, "Document previews and comments"). The server sniffs the type from the bytes and cleans the name (one path element, no control or format characters, no leading dots, at most 200 bytes, `file` if nothing is left).

| Limit | Server answer |
|---|---|
| 20 MB per file in this one request (larger files: the chunked upload below) | 413 `file too large (max 20 MB)` |
| Empty file | 400 `the file is empty` |
| 10 files per message | 400 `too many attachments (max 10)` |
| The server's `max_message` per message (8 GB by default; 50 MB before chunked uploads) | 400 `attachments too large together (max 8 GB)` |
| A ref not uploaded to this chat | 400 `attachment NAME was not uploaded to this chat` |

When sending, the server takes only `sha` and `name` from each ref; type and size come from the stored file. An upload never sent is forgotten after 24 hours. `DELETE /threads/{id}/attachments/{sha}` removes an unsent upload at once (`sha` is 64 lower-case hex digits).

The desktop uploads with a 10 min timeout and reports progress from the upload's sent/total bytes.

<!-- source: internal/api/api.go:445-476; internal/core/attachments.go (UploadAttachment, resolveAttachments); Sh1d0w/switchboard:src/backend.cpp:986-1042 -->

#### Large files: chunked, resumable uploads

A server with this feature answers `GET /api/v1/uploads/limits`; one without it answers 404, and the app then takes 20 MB a file, 50 MB a message and 10 files, the single request only, and says over the limit "This server takes files up to 20 MB. Update the server to send larger ones." Ask with `/whoami`, and again after a reconnect. No API level marks the feature: the probe does.

```
GET /api/v1/uploads/limits
→ 200 {"max_file": 4294967296, "max_message": 8589934592, "max_files": 10, "chunk": 8388608}
```

Files up to 20 MB use the single request above; larger ones, up to `max_file`, go in chunks:

| Call | Body | Answer |
|---|---|---|
| `POST /api/v1/threads/{id}/uploads` | `{"name": "raw.mp4", "size": 1288490188}` | 201 `{"id": "up_<32 hex>", "name", "size", "offset": 0, "chunk": 8388608}` (the name cleaned as for the single request) |
| `PATCH /api/v1/uploads/{id}?offset=<n>` | the raw bytes from `n` (`application/octet-stream`), at most 32 MB; send `chunk` bytes | 200 `{"offset": <new offset>}` |
| `GET /api/v1/uploads/{id}` | | 200 `{"id", "name", "size", "offset"}`: where to go on from |
| `POST /api/v1/uploads/{id}/complete` | | 201 the same attachment as the single request (`sha`, `name`, `mime`, `size`, `w`/`h` for a picture, `preview` for a document); the same again when repeated |
| `DELETE /api/v1/uploads/{id}` | | 204, also for an unknown id: the part file and the record go |

Errors are `{"error": "<sentence>"}`; a 409 that names an offset also carries `"offset": <n>`. What each status means, and what the app does:

| Call | Status | Meaning | The app |
|---|---|---|---|
| create | 400 | no name, or `size` under 1 | gives up |
| | 404 | unknown chat | gives up |
| | 413 | `file too large (max 4 GB)` (the server's `max_file`) | gives up: "Too large (max 4 GB)" |
| | 429 | `too many uploads in progress` (10 unfinished in the chat) | gives up (or waits for one to finish) |
| | 507 | `not enough disk space on the server`: the volume would keep under 5 GB free after twice this file and what the other unfinished uploads and the files streaming in from agents will still take | gives up: "Not enough disk space on the server" |
| PATCH | 400 | `offset` missing or not a number | gives up (a client bug) |
| | 404 | unknown, swept or cancelled id (also when the cancel arrives while the chunk is written) | starts again with a new id, once |
| | 409 | `offset mismatch`, or `another request is writing this upload`; both with `offset` | goes on from the server's `offset` (for the second, after a moment) |
| | 413 | the chunk passes the file's size, or is over 32 MB | gives up (a client bug) |
| | 507 | `not enough disk space on the server`: the volume filled since the upload began | **gives up, as on create; never retried as a 5xx.** Cancels the upload (`DELETE`) and shows the message |
| | 503 | `the upload stalled: no bytes for 120 seconds`: the body went quiet and the server cut the connection | as any other 5xx (below) |
| | 500 | the server failed (disk, database) | as any other 5xx |
| `GET` | 404 | unknown or forgotten | starts again with a new id, once |
| complete | 404 | unknown upload, or its chat was deleted | gives up |
| | 409 | `upload incomplete` with `offset`, or `another request is writing this upload` (a complete still running) | sends the rest / waits and asks again |
| | 500 | the server failed; the upload is kept | calls complete again |

**The rule:** 507 is always final; any other 5xx, a dropped connection or a timeout resumes: wait (1, 2, 5, 10 s, then every 30 s, showing "Waiting for the connection…"), `GET /uploads/{id}`, and go on from its `offset`; a 4xx other than 409 is final; a 404 on `PATCH` or `GET` starts again from 0 with a new id, once.

**The client:** create, then `PATCH` `chunk`-sized pieces read from the file (never the whole file in memory), then complete; progress is `offset / size`. Complete hashes the whole file before it answers (a few seconds for 4 GB): give it a 120 s timeout and show "Finishing…". Cancel (the chip's ×) aborts the request in flight and sends `DELETE`. Both apps upload one file at a time; the others wait ("Waiting"). The chip reads "Uploading… 34% · 412 MB of 1.2 GB · about 2 min left" (the time left after 5 s of transfer, from a 10 s average); sizes have GB with one decimal. An upload isn't kept across an app restart; the server forgets an unfinished one after 24 hours untouched, and any with its chat. Android runs uploads over 20 MB in a foreground service (a progress notification "Uploading NAME · 34%" with Cancel), so they go on when the app is in the background.

The limits are server settings (`GET`/`PUT /api/v1/settings/uploads` `{"max_file", "max_message"}` in bytes; `swbctl uploads set --max-file 8GB`): each at least 20 MB and at most 1 PB (else 400), and `max_message` at least `max_file`. An app shows them only through `/uploads/limits`.

<!-- source: internal/api/uploads.go; internal/core/chunkupload.go; internal/core/blobstream.go (UploadRefusal, claimRoom, IdleBody); internal/store/bigfiles.go (PendingUpload); Sh1d0w/switchboard:src/backend.cpp (loadUploadLimits, olderServerLimits); Sh1d0w/switchboard:src/AttachmentStrip.qml; switchboard-android app/src/main/java/app/switchboard/chat/Uploads.kt -->

### Blobs

`GET /api/v1/blobs/{sha}` serves any stored file (attachments, agent media). The answer has the file's `Content-Type`, `Content-Security-Policy: default-src 'none'; sandbox`, `X-Content-Type-Options: nosniff`, `Cache-Control: private, no-store` (it can be a private attachment: no shared or HTTP cache keeps it), and supports `Range` (to resume, and to seek in a video). The bytes of a sha never change, so an app keeps its own copies: the download cache below.

| What | How the desktop shows it |
|---|---|
| Pictures (`png`, `jpeg`, `gif`, `webp`, `bmp`) in a user message | Fetched once into the download cache and decoded from there: a tile and the viewer on it share one download. A grid above the bubble, no names under the tiles: one picture is a thumbnail 240 px on its long side (its shape kept, height/width clamped to 0.4–3, the rest cropped); 2 or 4 pictures in 2 columns of 160 px; otherwise 3 columns of 124 px. Tap opens the viewer. A video in the same message counts with the pictures: two or more pictures and videos together are one grid of uniform tiles (a video's tile: its poster with a play disc, a film icon when the server made none), and the viewer steps through them mixed; a video alone plays in place below. |
| Pictures in a `media` event | The same grid with one picture (a 240 px thumbnail) and the event's `caption` under it, up to 3 lines; tap opens the viewer. SVG is a file chip. Two or more consecutive picture and video events are the tile block below. |
| Consecutive pictures and videos in a `media` event | One block of uniform square tiles, cover-cropped, nothing of a video fetched until a tap: desktop 148 px tiles, as many columns as the room allows — never below two, at most five — at most 8 of them and a "+N" tile for the rest; Android ~115 dp tiles (three to a row at phone width, shrinking to fit, never below two columns, at most five), at most 6 and a "+N" tile. A tile's tap opens the viewer on the one tapped — it steps through the run's pictures and videos mixed, a video on its player — and "+N" opens it on the first hidden one. A video's tile is its poster with a play disc, a film icon on the surface (no disc) when the server made none or it's damaged ("Video waits for a tap"). Captions live in the viewer, not the timeline; a tile's Download (desktop: the hover corner, Android: a long press) saves its file, picture or video. |
| The viewer | Opens on the pictures and videos of the row tapped (not every picture in the chat), at the one tapped: "2 / 5" at the top, prev/next buttons and Left/Right (they stop at the ends), the name and full caption at the bottom (the name only for a user's upload). It opens fitted, and the picture is loaded at its own size, so a long screenshot is readable: Android draws a smaller copy until zoomed in, then the picture's own pixels (up to 96 MB decoded); desktop refuses one over 512 MB decoded. The wheel (at the pointer), a pinch (at the fingers) and the buttons (out, the percentage, in, fit) zoom, from the fit to 6× or 400% of the picture's own size, whichever is more; the percentage is of its own size, and a click on it shows 100% (on Android never less than the fit; on desktop a small picture shrinks to it). A double-click (double tap) toggles between the fit and a readable size: 2.5×, or for a long picture as far as fills the view across, at most its own size (Android: a dp a pixel). Drag pans when zoomed (Android: with a fling), never past the picture's ends; stepping resets the zoom, and a window resized or a phone turned keeps the size on screen and what was in the middle. Desktop keys: + and −, 0 fits, 1 is 100%, Up/Down, PgUp/PgDn and Home/End pan. A picture that won't load says so. Only a click on the dark background, the close button or Esc closes it. Download, beside the close button, saves the picture shown (below); not for a picture still in the composer. |
| Download a picture | On hover a tile has a round Download button (28 px, black at 55%, white `download` icon) in its top-right corner; a click on it never opens the viewer. It and the viewer's button save the original file (the blob, not the scaled copy shown) through a save dialog opened in the Downloads folder on a name nothing there has yet, the picture's own made safe (the artifact rule, ART-012) with its extension kept when it is the picture's type, else the type's added (`png`, `jpg`, `gif`, `webp`, `bmp`; "image" when nothing is left): "evil.html" as a PNG is "evil.html.png". The button is there only for a picture the server has, and only a sha of 64 hex digits is asked for (`GET /blobs/{sha}`). The dialog's title is the safe name; while it is up Esc is the dialog's (the viewer stays), and when it closes, saved or not, the keys go back to what had them. Toast (over the viewer; a click on it never reaches the viewer under it): "Saved NAME" with **Show in folder**, or "Couldn't download NAME: …" with **Resume** when trying again can help (no file left). While it comes the button is its progress ("Downloading files" below). Both buttons have the accessible role of a button (the tile's is named "Download NAME"). Android: a long press on a picture opens a menu with Download; it and the viewer's button save into Downloads/Switchboard through MediaStore (pending until written, removed on failure), snackbar "Saved NAME to Downloads/Switchboard" with **Show**, or "Couldn't save NAME: …"; the save runs in the store's scope, so it goes on when the picture scrolls away or the viewer closes. |
| Video in a `media` event | A box in the video's shape (the poster's `w`×`h` until the video is known, else 16:10) showing the `poster` (else black) with a play button; nothing of the video is fetched until the user taps it (section 1), then it plays while it downloads, and the poster (with a spinner) gives way to the video's frames once the first one shows. Two buttons on it, with these names as tooltips or accessibility labels: **Download** (Lucide `download`: the file, as a picture's Download saves it: desktop, a save dialog on the Downloads folder with the name made safe, `.mp4` kept; Android, Downloads/Switchboard) and **Enlarge** (Lucide `maximize-2`: the picture viewer on this video alone, the player as large as the window allows in the video's shape, its poster until played, the caption under it, the viewer's own Download beside its close; desktop: it goes on from where the small player was, Space plays and pauses, Left/Right seek 5 s, F or the bar's button make the window fullscreen, Esc leaves fullscreen and closes; a window that was fullscreen before the viewer stays so). Before 2026-12-11 the one button opened the system's player, which most users read as a download. A video among two or more consecutive pictures and videos is a tile in the group block above, not this player. |
| An agent's files in the main chat (`media` with `from`) | The user-message grid (pictures `png`, `jpeg`, `gif`, `webp`, `bmp`; tap for the viewer), at most 2 columns, each picture with its `caption` under it (up to 3 lines); file chips for everything else, SVG included, with `name: caption` lines under them: in the main chat they open as files. A video is a tile in the grid when there are two or more pictures and videos, and plays in place when it is alone. The agent's own chat shows each file as its own row (consecutive pictures and videos: the tile block above). |
| Any other file (and SVG in a user message) | A file row (type badge, name, size). Tap: it downloads, and the row shows how far ("Downloading files" below). An inert file (`png`, `jpg`, `jpeg`, `gif`, `webp`, `bmp`, `pdf`, `txt`, `md`, `csv`, `log`, `json`) stays in the cache and opens in the system's app; any other is saved to the Downloads folder (Android: Downloads/Switchboard) under its own name made safe as a picture's is, its extension as it is, and is never opened. |

The download cache is `<cache dir>/attachments` (owner-only permissions). Files are named `<sha>-<name>` with the name reduced to `A-Z a-z 0-9 . _ -` and its last 80 characters. A file used again is touched; files neither modified nor read for 14 days are deleted at start-up. The desktop also keeps the cache within 2 GB then, the longest unused files going first.

**Downloading files.** A download the user asked for (a file row, a Download button, a document's preview over 25 MB on desktop, 10 MB on Android) has one state per file and kind, whatever row or screen shows it. It goes on when the user opens another chat.

| State | When | What shows |
|---|---|---|
| Running | From the tap | At once: an arrow, no second request. Once it takes longer than 250 ms the row opens, once, into a bar with the percentage, "35.5 of 84.6 MB", the speed and the time left (after 5 s, from a 10 s average) and **Stop**. Under 100 KB/s: "Downloading, slow connection", which is no error |
| Waiting | No byte for 5 s | "Waiting for the connection", "trying again by itself", in the warning colour. A dropped connection is retried as a playing video's is (below) |
| Stopped | The user's Stop | "35.5 of 84.6 MB kept", **Resume**: the rest only (`Range`). Kept across a restart of the app, as long as the cache has the partial copy |
| Failed | An HTTP error, or no try got further | Why, in words, with **Resume** (**Try again** when nothing came). A 404 says "No longer on the server" and offers neither |
| Done | All of it is here (and saved) | A check and the file's own button: **Open** for an inert file that isn't saved in Downloads, else **Show in folder** (Android: **Show in Downloads**), Android also **Share**. Later: "on this computer"/"on this phone", or "in Downloads" |

- A tap while it runs does nothing. A tap on a file that is here opens it or shows its folder: it never downloads or saves a second copy, unless the saved one is gone.
- It opens by itself only when it is inert, took under 3 s and its row is still on screen. One that ends with its row elsewhere is a toast: "Downloaded NAME" with **Open**, "Saved NAME to Downloads" with **Show in folder** (Android: "Downloaded NAME" with **Show**), or why it failed with **Resume**. With the user in another app nothing opens, and the toast waits for them.
- The same bytes may come under two names: one download, and the name tapped says what becomes of it. What opens is never a copy cached under a name that isn't inert ("p.html"), since other apps go by the file's own name.
- A Download button (pictures, videos, documents) saves to Downloads (a desktop picture or chat video: where its save dialog says). Its icon becomes a ring that fills, a click on it stops; then a check for 2 s.
- A document's preview shows the same as a ring, with the sizes: on its card where the first page goes, and in the page viewer.
- In the background: Android keeps a download over 20 MB going in a foreground service, with a notification of its own and **Cancel** (which keeps what came), and says so in a notification when it ends; a smaller one goes on only as long as Android lets the app run. The desktop downloads as long as the app is open, minimised or not, and has no notification for it; quitting keeps the partial copy.

**Playing while it downloads.** A video (a chat's, or an artifact's review copy) starts as soon as its first frame can be decoded, from the bytes the app has so far; the media player reads them through the app, never from the server's URL.

- One request at a time, the first one without a `Range` (or `bytes=<length>-` to go on from a partial copy). When the player needs bytes far from where the transfer is (a jump ahead, a file with its index at the end), the app drops that request and asks for `bytes=<there>-`; what is still missing before that comes afterwards.
- The size comes from `Content-Length` or `Content-Range`. An answer without one, or a `200` to a `Range` request, means the file arrives whole, from its start.
- A dropped connection is retried after 1, 2, 5 and 10 s, counted again once a try gets further than any before it (not when each starts over and stops at the same place); an HTTP error is final. The player shows what it has meanwhile, and also once the rest won't come: only when it runs out does it stop, say why, and offer another try, which goes on from the partial copy.
- When the player runs out of bytes, playback holds until about 2 s more are here, then goes on by itself.
- While a video waits (for its first frame, or for more), a ring over it fills with the download, with how much is here under it ("1.2 of 4.9 MB", both in the size's unit); a spinner while the size isn't known. The timeline shows the downloaded stretches lighter, also those past a gap (one under 1% of the file, such as an index at its end, is left out). Android's chat player has the system's controls: one stretch, for the whole share.
- A partial copy with a gap in it is never taken for a resumable one: only its first unbroken part is kept (`<sha>….part`). The file gets its name in the cache once all of it is there.

<!-- source: internal/api/api.go:586-602; Sh1d0w/switchboard:src/AttachmentGrid.qml:1-262; Sh1d0w/switchboard:src/MediaGroup.qml; Sh1d0w/switchboard:src/chatmodel.cpp (tileableMedia, the mediaGroup merge); Sh1d0w/switchboard:src/MessageDelegate.qml:691-786; Sh1d0w/switchboard:src/backend.cpp:1225-1294; Sh1d0w/switchboard:src/Lightbox.qml:8-21; Sh1d0w/switchboard:src/ImageSaver.qml; Sh1d0w/switchboard:src/downloads.cpp; Sh1d0w/switchboard:src/FileDownload.qml; Sh1d0w/switchboard:src/backend.cpp (Backend::pictureFileName, safeFileName); switchboard-android core/src/main/java/app/switchboard/core/store/Downloads.kt; switchboard-android app/src/main/java/app/switchboard/chat/FileDownload.kt; switchboard-android core/src/main/java/app/switchboard/core/text/FileNames.kt; switchboard-android core/src/main/java/app/switchboard/core/chat/Transcript.kt (the mediaGroup merge); switchboard-android app/src/main/java/app/switchboard/chat/Rows.kt (MediaGroupRow, GroupTile, AttachmentGrid) -->

## 4. Client-side behaviour to copy exactly

### Tidy transcript and the debug view

The transcript has two views. The default, tidy, folds the agent's steps; **Settings → Chat → Show every tool call and thought** (stored as `chat/showDetails`, off by default) shows every tool call and the reasoning text, for debugging agents.

**Tidy folding rules** (`ChatModel::applyWork`):

1. `tool_progress`, `tool_call`, `reasoning_delta` and `reasoning` go to a **work row** and never get rows of their own.
2. If the last row is a work row that isn't done, it is used; otherwise a new work row is appended.
3. A **step** is a tool call id seen for the first time. Each step adds 1 to `steps` and 1 to its category: `read`, `search`, `execute`, `fetch` and `edit` count as themselves, `delete` and `move` count as `edit`, anything else as `other`. Reasoning is not a step.
4. Appending any row that isn't a work row closes the work row (it becomes a summary). So do `run_started`, `run_finished`, and a `status` other than `running` or `starting`.
5. While the row is the last one and open, it shows the newest step: its **stage** and **subject** (below). A `reasoning_delta` sets the stage to "Thinking" with no subject.
6. The row has a time span, `start` to `end`. Live events are timed by the client's own clock (ephemeral events carry no time, and the server's clock can't skew it); history uses each event's `ts`.

**Stage** (what it's doing), from the tool's `kind` and `title`. Titles come from the agent, so a title only names a Switchboard tool when the kind is not one of `read`, `edit`, `delete`, `move`, `search`, `execute`, `fetch`:

| Title starts with `switchboard_` then | Stage |
|---|---|
| `spawn_agent` | Starting an agent |
| `wait_for_messages` | Waiting for agents |
| `send_message` | Messaging an agent |
| `read_mail` | Reading a message |
| `team_status` | Checking on agents |
| `drop_pending` | Dropping a pending agent |
| `report` | Reporting back |
| `ask_user` | Asking you |
| `attach` | Attaching a file |
| `web_search` | Searching the web |
| `mcp_tools` | Checking connected tools |
| `mcp_call` | "Using " and the server's name, looked up from the `server` field of the event's `input` JSON (found in the text when the JSON was clipped) in `GET /mcp/servers` (`slug` → `name`); "Using a connected tool" when it isn't known |
| `push_branch` | Pushing the branch |
| `open_pull_request` | Opening a pull request |
| `memory_…` | Using project memory |
| `artifact_delete` | Deleting artifacts |
| `artifact_search`, `artifact_list`, `artifact_read` | Looking through artifacts |
| other `artifact_…` | Writing an artifact |
| anything else | Working |

(The tool name is the lower-case letters and underscores after `switchboard_`.) Otherwise, with the same guard (the kind is none of the seven above), a title containing `todo` (any case) → "Updating the plan". Then by kind: `read` → Reading, `edit` → Editing, `delete` → Deleting, `move` → Moving files, `search` → Searching the code, `execute` → Running, `fetch` → Browsing the web, `think` → Thinking; anything else → Working.

**Subject** (what it's working on): empty for an empty title, a bare tool name (`bash`, `read`, `write`, `edit`, `multiedit`, `patch`, `grep`, `glob`, `list`, `ls`, `webfetch`, `fetch`, `websearch`, `task`, `todowrite`, `todoread`), a Switchboard tool (except `web_search` and `mcp_call`) or a todo tool. A `switchboard_web_search` step's subject is the `query` from the event's `input` JSON (found in the text when the JSON was clipped), followed by " · " and the `site` when there is one. A `switchboard_mcp_call` step's subject is the `tool` from its `input` the same way. A connected tool step counts as `other`. For `read`, `edit` and `delete` with a title without spaces, it is the last path segment. Otherwise the first line of the title with spaces collapsed. Cut at 90 characters plus "…".

<!-- source: Sh1d0w/switchboard:src/chatmodel.cpp:155-336; Sh1d0w/switchboard:src/backend.cpp:51-52, 59-71; Sh1d0w/switchboard:src/ChatSettingsPane.qml:37-53 -->

**How the work row looks** (`MessageDelegate.qml`, `workC`):

- **Live** (not done, the last row, and the chat is `running` or `starting`): a spinner, the stage (pulsing), the subject in monospace (elided), then "N steps · elapsed", with an indeterminate accent sweep under it. Elapsed is "Ns" under a minute, else "Nm Ns", updated every second.
- **Done**: a small dot and one quiet summary line. The parts, in this order, joined with " · ": "read N file(s)", "N search(es)", "ran N command(s)", "edited N file(s)", "fetched N page(s)", then "N more step(s)" (or "N step(s)" when there are no other parts). The first letter is capitalised. If the span is at least 1 s, "  ·  elapsed" follows. With no steps at all: "Thought for elapsed", or "Thought".
- **With narration** (below): live, the caption replaces the stage and subject (in the foreground colour, normal weight, elided, pulsing like the stage), and the stage moves to the right part: "Running  ·  4 steps  ·  12s". Done, the caption follows the summary in the muted colour, italic, at 85% opacity, elided to the row, with a chevron at the right (live too, with the caption cut 64 px short of the steps and time); hovering tints the row and a tap opens it. Opened (done or live; live, the list grows as steps arrive): under the line, in order, each step as a 20 px line (its kind's icon, the stage in muted, the subject in monospace, elided; a message between agents has the `messages-square` icon and no subject) and each line of narration as its markdown, rendered at body size minus one, selectable, behind a thin muted bar, with **Copy message** (the line's exact text) on hover. The done caption is hidden while the row is open. A new caption fades in (320 ms), live and done. The chat's own report is not a step: it is a card (see `agent_message`).

**Narration** (`ChatModel::decideText`, `foldText`, `unfoldNote`, `settleTurn`; tidy view only, the debug view is unchanged). Small models write a line before almost every tool call; those lines join the work row instead of being messages. Every decision rests on **stored** events, so a chat built from its history and the same chat watched live end with the same rows; live-only events (`tool_progress`, `assistant_delta`, `reasoning_delta`, the client ending streaming) only make changes that a stored event later confirms or undoes. Order facts this relies on: the runner stores an `assistant_text` before any update of a tool call (so before that call's `tool_progress`) and before thinking, and the turn's last text before its `run_finished`; a `tool_call` is stored only when the call completed or failed; the server stamps its own events (`agent_message`, `user_message`, `egress_blocked`, approvals, media, timers, `status`) between the runner's.

1. **Narration** is a text that, trimmed (white space at both ends removed), is non-empty, at most 280 characters (UTF-16 code units, as Qt and Kotlin count them), does not end in `?`, and has no match for this pattern (as Qt's `QRegularExpression` and Kotlin's `Regex` read it, no flags; `$` is the text's end):

   ```
   (?:^|\n)[ \t]*(?:[-*+][ \t]|\d{1,3}[.)][ \t]|#{1,6}(?:[ \t\n]|$)|>|\||```|~~~)|:?-{3,}:?[ \t]*\||\|[ \t]*:?-{3,}
   ```

   In words: no line that starts, after spaces or tabs, with `-`, `*` or `+` then a space or tab; 1 to 3 digits, `.` or `)`, then a space or tab; 1 to 6 `#` then a space, a tab, a line break or the text's end; `>`; `|`; three backticks; or `~~~`. And nowhere an optional `:`, three or more `-`, an optional `:`, optional spaces or tabs and `|`; nor `|`, optional spaces or tabs, an optional `:` and three or more `-` (a table's rule). The cases (the desktop's test has this same table):

   | Text | Narration |
   |---|---|
   | `pytest installed. Running the tests now.` | yes |
   | ``Now `calc.py`: **two** functions.⏎Then the tests.`` | yes |
   | `Costs 5 - 3 = 2, see #12 and 1.5x faster.` | yes |
   | `#tag and a\|b are fine` | yes |
   | `Is it fine? Yes, going on.` | yes |
   | `Found:⏎- a bug in a.go` | no |
   | `Found:⏎* a bug` | no |
   | `Then:⏎⇥+ more` | no |
   | `Steps:⏎1. build⏎2. test` | no |
   | `1)⇥build` | no |
   | `## Status` | no |
   | `#⏎Status` | no |
   | ``Run:⏎```⏎make⏎``` `` | no |
   | `~~~⏎make⏎~~~` | no |
   | `> quoted` | no |
   | `\| a \| b \|` | no |
   | `a \| b⏎---\|---⏎1 \| 2` | no |
   | `a \| b⏎:--- \| ---:` | no |
   | `a\|b⏎x \|  :---` | no |
   | `Shall I also update the docs?` | no |
   | three spaces | no |
   | 280 × `a` | yes |
   | 281 × `a` | no |

   (⏎ is a line break, ⇥ a tab.)
2. The agent's newest text row (an `assistant` row) is **undecided** until a stored event decides it. Note whether the last row was an open work row just before the text's row was appended (the text "joins" that run). `assistant_delta` makes no row while its text so far is only white space (both views: the runner stores no blank text, so history never has one); the white space is held for that `message_id`, put before the text when the text says something, and dropped when the runner moves on (below) or the turn ends. A row made by `assistant_delta` is **unstored** until its `assistant_text` arrives; an unstored text is never folded or settled. It **died** unstored when the runner shows it moved on: `run_started` or `run_finished`; or a `tool_progress`, `tool_call`, `reasoning_delta`, `reasoning`, or an `assistant_delta` or `assistant_text` with another `message_id` (the runner stores its text before any of these). A dead text stays a message, decided (tidy; live only, as history has no unstored text).
3. **Stored events decide:**
   - The agent's own stored **`tool_call`** (any id, also one whose progress came) **folds** the text if it is narration, unless the call **may make a row**: a Switchboard tool (the title, trimmed, starts with `switchboard_` and the kind isn't a concrete one; the name is the lower-case letters (Unicode) and `_` right after `switchboard_`, up to the first other character) other than `wait_for`, `wait_for_messages`, `send_message`, `read_mail`, `team_status`, `list_agents`, `web_search`, `mcp_tools`, `memory_read`, `memory_search`, `memory_list`, `artifact_list`, `artifact_read`, `artifact_search`, `project_bootstrap`, `project_pull_requests`, `list_pull_requests`, `read_issue`, `automation_list`, `skill`, `drop_pending`. Such a call decides nothing (its card, approval or line decides).
   - `reasoning`, and an `agent_message` folded into the run (tidy, `kind` not `task`, not the chat's own report: another agent's message, or the chat's own to another), decide nothing.
   - **Any other row** stored (a question, the chat's own report, an agent card, an advice card, media, an error, a user's message, another text, a compaction) keeps it. A `question` whose `ask` has no `rule` (the agent's own `ask_user`; a memory tidy's question about a rule has one) and the chat's **own report** (`kind` `report` and `from` equal to the event's own `thread_id`; its card's key is `report<event id>`) become the turn's **said card**.
   - The **turn's end** (`run_started`, `run_finished`, a `status` other than `running` or `starting`) settles it (4).
4. **Settling** at the turn's end: first a provisional fold (6) is undone. If the text is unstored, it is left for the next end (it is stored after this one) and no `said_after` is set; the last-line check below still runs. Else the text stays a message, except when it is narration and comes **right after** the turn's said card (every row between them is a work row whose log holds only steps whose `tool` starts with `switchboard_ask_user`, or nothing: thinking): its row goes and the card gets `said_after` (the text), shown under the card as a dim line (muted, italic, small, plain text without `` ` ``, `**` and `__`, selectable, wrapped, with **Copy message**, the exact text, on hover). Then the turn's **last line of narration** (the last one folded since the turn began), if no stored message (`assistant` row) and not the turn's said card comes after its work row, is the turn's answer: it **unfolds** (5) back into a message. Then the said card is forgotten. So "Done: merged, 6 tests pass." followed by a `todowrite` and the turn's end is a message; "Committing." followed by the commit and the chat's own report stays a line.
5. **Folding** a text: when it joins, its line goes at the end of the run's row, which opens again (not done); a work row right after the text (thinking, or calls that decided nothing) merges into it (counts, time span, log), and the text's row goes. Else, if a work row follows the text, its line goes first in that row and the text's row goes. Else the text's row becomes the work row in place (no steps yet, start 0), keeping its event (`rowOf` finds it). The folded text's `message_id` no longer finds it: a later text with the same id is a new row. A line that joined a run records it (`joined`, and that run's `end` as `joinedEnd`). **Unfolding** a line: its work row splits into the run before it (a done row: when the line joined a run, always, even with no steps, as thinking alone makes "Thought"; its end is `joinedEnd`; else only if steps come before it), the text as a message again (its `message_id`, time and event), and the steps after it (the rest of the run, if there are steps or thinking); each part's counts come from its log, and a part with steps stays open if the row was. The text is undecided again and joins a run exactly when it had (`joined`).
6. **Live, provisionally:** a **new** call's `tool_progress` (an id not seen yet) that would fold the text (3) folds it at once, so the line shows in the running row. Its stored `tool_call`, or any other plain stored `tool_call`, confirms the fold. A stored row (3) before it, a new text row made by `assistant_delta` (its stored version comes before the call's), a turn's end (4), or the client ending streaming undoes it first: the line unfolds (5) and is undecided again, then that event decides as in history.
7. **A stored event while the agent's text is unstored** (live: the text still streaming; once the client ended streaming, a text not yet stored is no longer waited for) is stored before that text, so it goes before it: a row is inserted before the text (and the text no longer joins a run); a step (an `agent_message`) goes into the run the text closed, or a done work row inserted before it (which the text then joins). It decides nothing about the text. When a text that was no longer waited for is stored after rows stored meanwhile (the chat was stopped mid-line, then the user wrote, then the runner stored the line), its row moves after them, undecided, as history has it.
8. The row's **log** lists its steps (`{id, cat, stage, subject, tool, ts}`, `tool` the call's title, trimmed, for a Switchboard tool (title `switchboard_…`, kind not a concrete one), else empty; a message between agents `{cat: "message", stage, ts}`) and lines (`{note, key, n, ts, origin}`, plus `joined` and `joinedEnd` when it joined a run: `n` numbers it, the rest makes it a message again) in order; a later update of a step's title updates its stage and subject, and its stored `tool_call` moves its step to the end of its row's log (where history has it). **notes** counts the lines; **caption** is the newest line with `` ` ``, `**` and `__` removed, spaces collapsed, cut at 300 characters plus "…" (both absent with no line).
9. **Opened** rows: the model keeps which work rows are open (`meta.open`, `ChatModel::setWorkOpen`), by its **key**: the first log entry that has an id (`step:<id>`) or is a line (`note:<origin>:<message_id>`, `origin` the id of the line's stored `assistant_text`), so a rebuilt transcript keeps them open. When an open row's key changes live (a line put first, a step moving to its stored place, two runs merging), the new key is kept; when it splits (5), each part with steps stays open under its own key. An opened **advice card** is kept the same way, by the event that made it (`meta.open`, `ChatModel::setAdviceOpen`), so a rebuilt transcript keeps it open, and a row the list drops and makes again while the view follows the chat's tail is open too. The Android app keeps it the same way, by the advice event's id (switchboard-android#62): a transcript rebuild makes its rows again, so a row's uid can't key it. The row is a button for screen readers and the keyboard (Tab, Space or Enter opens it; named by its summary or stage and its caption, expanded while open); each line, step and line under a card is named by its text.

Live and replayed history build the same rows, with one known difference (below): where a step that was running sits relative to a row stored while it ran. Measured on 2026-12-06: of 305 texts in the 40 latest chats, 168 ended a turn; the rest mostly came straight before a plain tool call, some before a Switchboard call or a card (an ask, a spawn, advice, media, an approval), once before thinking.

Under the transcript, while the chat works and the last row isn't an open work row, a footer shows three bouncing dots and the **activity**: the stage of the open chat's latest `tool_progress`, "Thinking" on `reasoning_delta`, cleared by `assistant_delta`, `run_finished` or a status other than `running`; "Working" when empty.

A known difference: a step whose call was running when a stored row arrived (the user's message during a long command, an agent card of `spawn_agent`, an error) shows before that row live, but after it when replayed, because progress isn't stored; a call stopped before it completed has its step live only. What the agent said and where it went is the same either way.

<!-- source: Sh1d0w/switchboard:src/MessageDelegate.qml:275-397; Sh1d0w/switchboard:src/ChatPane.qml:256-260; Sh1d0w/switchboard:src/WorkingIndicator.qml:1-55; Sh1d0w/switchboard:src/backend.cpp:1580-1588; Sh1d0w/switchboard:src/chatmodel.cpp:113-127 -->

**Debug view**: each tool call is a one-line row keyed by its id: a spinner while `running`, `pending` or `in_progress`, else a check (or a red x for `failed`); an icon by kind; the title in monospace, with `switchboard_` shown as "switchboard · " and line breaks as " ⏎ ". Tap expands the output (at most 320 px tall, scrollable). Reasoning is a collapsed row, "Thinking…" while streaming then "Thought", with the first 140 characters as a preview; tap shows the full text.

**Streaming answers**: deltas are appended to the row and repainted at most every 33 ms; the markdown is re-rendered at most every 120 ms while streaming and once more when it ends. A blinking accent caret sits after the last character. Rows that arrive live fade and rise in (for 1.5 s after arrival); history appears at rest.

<!-- source: Sh1d0w/switchboard:src/MessageDelegate.qml:101-273; Sh1d0w/switchboard:src/chatmodel.cpp:5-29, 37-54, 343-362 -->

### Other transcript rows

| Row | Looks |
|---|---|
| User | Right-aligned bubble (82% of the column at most), selectable text, files above it |
| Assistant | Markdown (rules in section 1), links through the link rules |
| Agent message | Tinted card, "from → to" header by agent title |
| System line | Centred, small, muted: an icon by meta (`spawn` plus, `done` check in green, `memory` pencil, `handoff` arrows, `answer` return arrow, `warning` triangle in yellow, `delete` trash, `relay` split), otherwise a dot; " — detail" after the title; tappable when it names a chat |
| Error | Red-tinted box with the message |
| Git | Card with the push icon (a pushed branch) or the request's state icon, the title, the repository and PR title or the URL, **Open** when there's a URL; a request's card also shows its status chips and, in the coordinator's chat, "by" the agent (below) |
| Artifact | Card: kind icon, title, "kind · version N · new / updated / deleted"; tap opens it; dimmed when deleted |

<!-- source: Sh1d0w/switchboard:src/MessageDelegate.qml:43-99, 569-646, 788-828, 948-1008 -->

### Agent cards

A `subagent_started` event adds a card keyed by the agent's chat id: title (or role), the task on one line (400 characters at most), and meta `thread`, `role`, `model`, `price`, and `grant` (`push`, `PR` or `push, PR`, only when one was passed on).

What the card shows, from `Backend::helper(id)`:

| Field | Source |
|---|---|
| `state` | The agent's sidebar state (below), so "needs you" counts its inbox items |
| `title` | The agent chat's current title |
| `done`, `total` | Its todo list: `completed` and `cancelled` items are done |
| `current` | The first `in_progress` item |
| `stage`, `subject` | Only while working: from its latest `tool_progress` (or "Thinking" on `reasoning_delta`), cleared by `assistant_delta`, `run_started`, `run_finished` and `status` |

Layout: a bot avatar, the title, "Agent · role · model label · $in/$out/M" ("Agent" alone when the role is the default: `agent`, or `helper` from older chats; the price, muted, when `price` isn't empty: "$4/$20 per M tokens" shown as "$4/$20/M"), a yellow chip "push allowed", "PR allowed" or "push, PR allowed" when `subagent_started` carried a grant (tooltip: "Your message allowed it on its own branch"), its state on the right; the task (2 lines); when it has todos, a progress bar (green at 100%) and "done / total › current" or "All steps done"; while working, a spinner with "stage  subject"; when its status is `reported` or `done` and it isn't working, "Reported back" or "Done · container and files freed" in green. The border is red when it needs you, accent while working. On hover: **Mark done** (when not working and not done) and **Open**, and after the delay a tooltip: the whole title when it's cut off, else the model when the card doesn't show it, else none (Android: the same line over a long-press's menu). Tapping the card opens the agent's chat.

Card status changes: `subagent_finished` → `reported`; `chat_done` for that chat → `done`.

Todos come from `todo_update` events for any chat, and from `GET /threads/{child}` when the parent is opened. Updates are coalesced: cards repaint at most every 200 ms.

<!-- source: Sh1d0w/switchboard:src/chatmodel.cpp:419-444; Sh1d0w/switchboard:src/backend.cpp:53-56, 73-95, 124-138, 1552-1576; Sh1d0w/switchboard:src/MessageDelegate.qml:399-567 -->

### The plan ribbon and the team plan

The plan is a one-line **ribbon** above the composer, and a tap opens its **stepper**. It shows the open chat's own todo list. **When the chat has no todos, its agents stand in as the plan** (the "team plan"); this applies to any chat, and in practice to a coordinator that delegates instead of keeping a list.

Team plan items (`Backend::teamPlan`): the agent cards after the last user message (scan back from the end until a user row), oldest first. For each:

| Agent | Item status |
|---|---|
| Card `reported` or `done` | `completed` |
| Else state `error` or `stopped` | `cancelled` |
| Else state `idle` (waiting, not reported back) | `pending` |
| Else | `in_progress` |

The item's text is the agent's title, or its role. Items carry a stable `id` (the agent's thread id) so the panel can key rows by it.

Ribbon and stepper rules (both clients, the same words):

- Hidden (fades out) when there are no items.
- **Steps** are the items not `cancelled` (dropped); M is their number, K the `completed` ones. Current = the first `in_progress`, else the first step not completed.
- **The ribbon**, full width above the composer: a progress ring (K / M, green when all done; desktop 22 px, Android 28 dp), the current step's text (14 px bold, one line, elided; "All done" when every step is done; "Every step dropped" when every item is dropped) and under it the status line (12 px, muted): "Step N of M" (N the current step's place among the steps), then " · D dropped" when D items are dropped, else " · K done" when K > 0. The team plan says "K of M agents done" (all done too, then with "All done" above it); a todo list all done, "All M done"; either with " · D dropped". With every item dropped there are no steps: the status is "D dropped" alone and the ring empty. A chevron at the end; the whole ribbon is one button. It starts closed and its state isn't remembered.
- **The stepper** (desktop: a popover rising from the ribbon, closed by a click elsewhere or Esc; Android: a bottom sheet). Header "Plan" (or "Agents") with "K of M done" at the right, and a segmented bar under it: one segment a step, green done, accent current, the line colour pending.
  - Done steps: a green check, muted text. The current step: bold, its row tinted (desktop) and "now" in the accent (desktop: yellow, at the row's right; Android: under the text), with a sweep under it on Android. Pending: a hollow circle. Android joins the circles with a line (green between two done steps).
  - **A step that stands still.** An open item with a `check` shows its `state` ("waiting", "paused" or "outdated"; the current step instead of "now", in the muted colour, outdated in the warning colour) and its `why` under the text, and doesn't animate as working. The ribbon's status line ends with " · " and the current step's state. An unknown `state` shows as if there were no `check`. Without one (older servers, the team plan) the step is "now", as before. Checks aren't replayed: after a reconnect, read the open chat's `todos` again (`GET /threads/{id}`), unless a `todo_update` comes meanwhile.
  - Dropped steps are folded behind one line, "1 dropped step folded" / "D dropped steps folded"; a click shows them in place (a struck-through crossed circle) and the line becomes "Fold the dropped step(s)". There is no "Hide done".
  - Todos carry no times, so the stepper shows no durations.
- Text wraps to 3 lines in the stepper. A chat named by its id in a step shows by its title, as a link to that chat (the ribbon shows the title as text).
- The list is updated in place by id (falling back to content when an item has no id) so changes animate; opening another chat replaces it outright.

<!-- source: Sh1d0w/switchboard:src/TodoPanel.qml; Sh1d0w/switchboard:src/backend.cpp:105-122; Sh1d0w/switchboard:src/chatmodel.cpp:241-247; Sh1d0w/switchboard:src/ChatPane.qml (chatPlan, before Composer); switchboard-android app/src/main/java/app/switchboard/chat/PlanRibbon.kt -->

### Tooltips and help notes

One style in each app, and nothing else shows a text on hover or a long-press except the [context gauge](#context-gauge)'s panel.

- **What a tooltip says.** One short line that names a control or completes it: an icon button's name, a text that's cut off, a count in words. At most 60 characters of our own text (names, titles and other data come on top; past 4 lines it ends in "…"). It never repeats what's on screen, and never holds something the user must read: that goes on the screen. A shortcut shows as key caps after the text (desktop).
- **Help notes.** What a setting or a screen does, behind a "?" icon: at most 200 characters, and "Learn more" to its page of these docs.
- **One at a time.** The innermost control under the pointer wins: a chip on an agent card shows its own, and the card's stays shut.
- **Desktop.** After 500 ms (80 ms when another showed just before), above the item (below without room), at most 280 px wide, 12 px text; it goes when the pointer leaves, on a click and on Esc (then it stays away until the pointer has left). It also shows on keyboard focus. A help note is 300 px wide at most, stays while the pointer is over it, and closes on Esc.
- **Android.** A long-press, or a tap on what has no other action, shows it above the item, at most 240 dp wide, 12.5 sp text; it closes at the next tap or 3 s after the finger lifts (longer when the system asks for it). A long-press never triggers the button. A help note opens on a tap, 300 dp wide at most, and closes on a tap outside or Back.
- **Accessible names** are the control's own, short; the tooltip isn't read a second time.

<!-- source: Sh1d0w/switchboard:src/tip.cpp; Sh1d0w/switchboard:src/TipPopup.qml; Sh1d0w/switchboard:src/InfoTip.qml; switchboard-android core/src/main/java/app/switchboard/core/ui/Tip.kt; switchboard-android core/src/main/java/app/switchboard/core/ui/HelpIcon.kt -->

### Status pill, sidebar glyphs and counts

**The agent state** (`Backend::stateOf`), in order of what matters to the user:

1. `needs`: the chat has at least one inbox item.
2. `working`: status `running` or `starting`.
3. `queued`: `pending` above 0 and status `idle` or `stopped`.
4. Otherwise the status (`idle` when empty).

**`pending`** comes from `GET /threads`. The client raises it by 1 on a `user_message`, or an `agent_message` addressed to the chat without `starts_turn: false`, while the chat isn't working; a `running` status resets it to 0. Queued means the chat runs as soon as it can: mail that waits for a turn something else starts (an agent's held mid-turn news, notes, relayed words) is in neither the server's count nor the client's.

**Glyphs** (`AgentState.qml`):

| State | Glyph | Colour | Word |
|---|---|---|---|
| `working`, `starting` | a lamp with a pulsing halo | accent | working, starting |
| `needs` | circle with "!", blinking (opacity 0.35 to 1, 700 ms each way) | red | needs you (bold) |
| `queued` | clock | yellow | queued |
| `idle` | small circle | muted | idle |
| `done` | circle with a check | green | done |
| `stopped` | small square | muted | stopped |
| `error` | circle with an x | red | error |

**The header's status pill** shows the open chat's agent state, as the sidebar does (so "needs you" wins over working). Both clients' headers show it **compact**: the state's word alone ("Working", "Needs you", "Queued", "Idle", "Done", "Stopped", "Error", "Waiting"), sized to that word, with the sidebar's mark (a lamp or, for needs, queued and waiting, the icon). What the pill doesn't show — the start's step in a few words (status `starting`: "Building image", "Downloading image 3/7"…, section 4 "Start steps"; "Starting" before the first) or what it's doing now (the activity line, or "Working") — the desktop's tooltip says (it shows on hover whenever it says more than the word) and a tap on Android shows in a tooltip at the pill; a screen reader hears the whole thing either way. It follows the chat, the chat list (for `pending`) and the inbox. The words come from the one list each app answers them from (desktop `ChatModel::stageWords` and `Ui.startWords`; Android `Steps.stageWords`, guarded by its test), never a copy, in the language showing and with tabular figures. The header's title is the project name for the main chat, the role for an agent, and the chat's title for another top-level chat; every chat but the main one has the project name and a chevron before it, which opens the main chat. The branch and the machine are not in the header: they are in its ••• menu (desktop), under WHERE IT RUNS, or the chat sheet's This chat card (Android) (see [The chat header](#the-chat-header)).

<!-- source: Sh1d0w/switchboard:src/backend.cpp:687-698, 1474-1493; Sh1d0w/switchboard:src/AgentState.qml:1-50; Sh1d0w/switchboard:src/StatusPill.qml (compact: shortLabel, compactNarrowest); Sh1d0w/switchboard:src/StatusLamp.qml:1-48; Sh1d0w/switchboard:src/ChatPane.qml:201-231; switchboard-android app/src/main/java/app/switchboard/chat/ChatHeader.kt (StatusPill); switchboard-android core/src/main/java/app/switchboard/core/chat/Steps.kt (stageWords) -->

**The sidebar** is one list built from all projects and chats (`Backend::rebuildTree`): projects are **listed A to Z by name, case-insensitively, in a stable order** (the server may answer in creation order — the client sorts a copy at render time and keeps `m_projects` in server order). A project added by an event is appended to the list and renders in its alphabetical slot.

- A **project row** for each project; it is also the project's **main chat**: the earliest-created top-level `orchestrator` of the project. It shows a monogram, the name (bold when current or unread), then a red "needs" badge with the count, or an accent "working" badge with the count, or, with neither, the main chat's glyph. Counts: working = the main chat (if working) plus the active rows working; needs = inbox items of the main chat and the active rows. Tap: the project opens on its tab ([A project's work](#work-cards)), finding its main chat.
- A chevron opens the project's agents. Projects start closed; those opened are remembered (`sidebar/open`). Picking a project doesn't open them.
- Under it, **active agents**: the main chat's descendants, oldest first, indented 14 px per level below the first. A row shows its glyph, title (or role; bold when unread) and state word.
- Then the main chat's **pending spawns** (`GET /pending-spawns`, the project's, oldest first): agents the coordinator asked for that the agent limit refused, not started yet. Those another top-level chat asked for follow that chat's agents instead, one level in (depth 2); those whose chat isn't listed (archived) follow the main chat's. Each is a muted two-line row keyed `w:<id>`, indented as an agent row of its depth: a dashed circle where an agent's glyph sits, the role and, at the right end, "waiting" (under a minute) or "waiting · 12m" (`Schedule::ago`: m, h, d), refreshed every 30 s; under it, smaller and fainter, the task's first line (trimmed). It has no chat to open. Why it waits (desktop: hover tooltip; Android: tap or long-press opens its menu, which says it): "Can start when another agent finishes". **Drop** (desktop: an x over the row's end on hover, as an agent's actions; Android: the menu's "Drop: don't start this agent") asks once more: the first click arms it ("Drop?" pill, red tint / "Drop? Tap again"), a second within 3 s drops it, one within 500 ms is ignored. Dropping removes the row at once, sends `DELETE /pending-spawns/{id}` (no reason), then reads the list again; a 404 (started or dropped meanwhile) isn't an error, other errors are toasted. The list is read after the stream's `ready` (every connect and reconnect) and on each `pending_spawn` event (once for a burst); an older server's 404 means none. They don't count towards the project row's badges or count.
- Then the project's **other top-level chats** (made through the API, such as `swbctl chat new`), oldest first, each followed by its own agents one level in. Their own rows (not their agents') have a muted title, unless selected: they're outside the main chat's team. They count towards the project row's badges and count, and archive like any other chat.
- An agent is **archived** when it or an ancestor is archived, **unless it is working or needs you**: then it shows with the active ones.
- Archived chats aren't in the sidebar: they are on their own page in Settings ([Archived chats](#archived-chats)). A project's menu has **Archived chats**, which opens it for that project.
- **Unread**: `assistant_text`, `question` or `subagent_finished` in a chat that isn't open marks it unread (bold). Opening it clears that. Unread is kept only in memory.
- **New project** is the **+** beside the *Projects* heading. Above them, always one click away: **Dashboard** (its badge: the inbox without machine notices, plus the Server card's items), **Operator** (a ring while it works; its waiting count wins) and **Automations**.
- The foot: **Settings**, and above it a line for each of these only while it lasts: not connected, a server update, backups failing or paused, a machine offline, full, overloaded or low on disk (the worst one a machine). A click opens where it's settled.

<!-- source: Sh1d0w/switchboard:src/backend.cpp:672-824, 1593-1600; Sh1d0w/switchboard:src/Sidebar.qml:1-527; Sh1d0w/switchboard:src/threadmodel.cpp:1-66 -->

### Start steps

A chat's start can take minutes: the base image downloaded by the chat's machine after a Switchboard update, and the project's image built there after it changed (a Switchboard update, a new bootstrap script, a build secret's value, Rebuild). "Starting" alone looks stuck, so the server reports each step: live as `start_phase` events (not stored), and the current one as `start` in `GET /threads/{id}`, so a chat opened mid-start shows it too. The record ends when the chat leaves `starting`. A chat whose machine is offline is `starting` from the moment it waits for it (the `machine` step); if its machine comes back with its container still running, the chat returns to its status before.

Each record carries `now`, the server's clock when it was sent (ms). The apps keep `now` minus their own clock on arrival as an offset and add it to their clock for every time on the card, so a phone or computer whose clock is off still shows the right times. A `GET` answer whose `now` is older than the step a `start_phase` event already gave is ignored (it was asked first); a `GET` with no `start` clears the app's only once the chat isn't `starting` (a start's end always comes with its status). Steps aren't replayed after the stream reconnects: the apps ask `GET /threads/{id}` again for the open chat if it is still starting, and when the open chat turns `starting` with no step 1.5 s later (a start that began while the stream was away).

The steps, in order (`remote` false: no `sending`, `pulling` or `building`; on a machine, `sending`, `pulling` and `building` only when the start needs them):

| `phase` | Pill | Card line |
|---|---|---|
| `machine` (only when it waits) | Waiting for MACHINE; no `machine` (a new chat, waiting for any): Waiting for a machine | Waiting for MACHINE to come online; Waiting for a machine to come online |
| `image` | Checking image; with `built`: Building image | Project image; Building the project's image; after a build (`image_built`): Built the project's image |
| `sending` | Sending image | Sending the image to MACHINE (the base image, once a Switchboard version) |
| `repos` | Fetching repositories | Fetching the repositories |
| `pulling` | Downloading image; with `total`: Downloading image 3/7 | Downloading the image |
| `building` | Building image | Building the image on MACHINE |
| `workspace` | Preparing workspace; with `total` (a machine copying the project's repositories): Copying repositories 20/21 | Preparing the workspace; with `total`: Copying the repositories to MACHINE |
| `agent` | Starting agent | Starting the agent |

- **The pill** (header) names the step while the status is `starting`.
- **The working line** under the transcript says the same while the card isn't shown.
- **The card** replaces it once the start has lasted over 4 s (from `began`), or at once for a slow step (`image` with `built`, `sending`, `pulling`, `building`, `machine`, `workspace` with `total`). It is centred in the transcript column, with a surface background, a line border and a 12 px radius (Android: 14 dp):
  - Header: a spinner, "Starting on MACHINE" ("Starting" on the server itself), and the time since `began` (m:ss, monospace) at the right.
  - A muted note when one applies: a build ("The project's image changed (a Switchboard update or a new bootstrap script), so it is built again. This happens once; later starts reuse it."), `sending` or `pulling` ("MACHINE gets the new image once; its later starts reuse it."), `workspace` with `total` ("MACHINE gets the project's repositories once; its later starts fetch only what's new."), `building` ("MACHINE builds the project's image (it changed: a Switchboard update, a new bootstrap script or a build secret). This happens once; later starts reuse it."), `machine` ("MACHINE is offline. The chat starts as soon as it is back."; none named: "No machine that can run this chat is online. It starts as soon as one is.").
  - A remote start lists `image`, `repos`, `pulling`, `building`, `workspace`, `agent`; `sending` only when it is the step or in `took`. `machine` heads the list when it is the step or in `took`. A step the start skipped (the machine had the base, or the project's image) passes with no time. Apps from before this (servers from 2026-12-12 on build the project's image on the machine) put `building` in `pulling`'s place when it is the step or in `took`, and drop `sending` then, as for a machine with another kind of CPU; their note for it says so.
  - One row per step: green `circle-check` before the current one, a spinner on it, a faint `circle` after it. The current row is in the text colour with the time since `since`; for `pulling` with a `total`, "3 of 7 layers · 0:37" (Android: "3/7 · 0:37"); for `workspace` with a `total`, "20 of 21 repositories · 2.1 GB · 12:34" (`bytes` as a file size; Android: "20/21 · 2.1 GB · 12:34"). A finished row shows `took` for it when 1 s or more.
  - While pulling with a `total`: a 4 px bar, accent on a faint track, `done`/`total` wide. The count covers the start's downloads together (the base image's, then the project's, whose shared layers count once), and is full when a download ends.
- **A machine copying the repositories.** A chat's first start of a project on a machine brings the project's repositories there whole (later starts fetch only what's new). While they come, the machine reports the `workspace` step with `done` (repositories finished), `total` (all of them) and `bytes` (received so far, every repository together); it sends none until 16 MB have arrived (a few new commits come in a moment: the card would only flash), and the step without them again once the copy is over, which shows in the usual words. The history a repository's copy shares with its upstream copy crosses the network once.
- The times tick every second. The card and pill go when the status leaves `starting`.

<!-- source: internal/core/startphase.go; internal/machine/startprogress.go; internal/machine/sync.go (syncCount, seed); Sh1d0w/switchboard:src/StartProgress.qml; Sh1d0w/switchboard:src/Ui.qml (startLabel); switchboard-android app/…/chat/StartCard.kt, core/…/model/StartPhase.kt -->

### "Needs you"

`GET /inbox` lists what waits for the user, across all projects: `{id, project_id, thread_id, kind, body, ask, answer, created, answered}`. `kind` is `question`, `approval`, `automation` (a notice), `mcp_auth` (a connected tool server needs a new sign-in) or `resource` (a machine's resources need the user: section 4, "Chat resources"). A notice (`automation`, `resource`) is dismissed by answering it with anything (`POST /inbox/{id}/answer`); nothing is sent to a chat. For an approval, `body` is JSON with `action`:

| `action` | Meaning | Other fields |
|---|---|---|
| `push_branch` | The agent wants to push without the user's go-ahead | `repo`, `branch` (the target; empty for the chat's own), `chat_branch`, `commit`, `key`, and the unused `title`, `body`, `base` |
| `open_pull_request` | The agent wants to open a PR/MR | the same, with `title` (required), `body` and `base` |
| `tool` | A permission request: in a project with `permission: "ask"`, a command or file edit waits for the user (30 min at most) | `title`, `kind` (`edit` or `execute`), `detail` |
| `mcp_call` | An agent called a connected tool set to Ask (or any connected tool in an ask-mode project). At most 3 wait per chat; stopping the chat declines them. | All strings: `server_id`, `server_name`, `server` (slug), `tool`, `title`, `args` (the exact arguments as canonical JSON: parse it), `def_hash`, `destructive` (`"1"` or `""`) |

An `mcp_auth` item has no chat (`thread_id` is empty) and its `body` is JSON `{action: "mcp_auth", server_id, server_name, reason}`. There is at most one per project and server, and the server closes it (with `inbox_resolved`) once the server is signed in again. Its **Sign in** opens Settings → Connections → Connected tools, or, when the server (from `GET /mcp/servers`) has a `project_id`, that project's settings on Network & tools.

The desktop reloads the inbox on `question`, `answer`, `approval`, `approval_resolved`, `thread_deleted`, `mcp_auth`, `inbox_resolved`, and after each answer.

A connected tool call shows in the sheet as "Approve Jira: Create an issue" (server name, then the tool's title, or its name) above the same approval card as in the chat. A sign-in item shows "Jira needs you to sign in again", then the reason and ". Its tools fail until then; chats carry on without them.", with **Sign in** (opens Settings → Connections) and **Dismiss** (answers `dismiss`). Tapping a sign-in item also opens Settings → Connections.

The **Needs you** sheet lists every item: "Approval" or "Question", the chat's label (its title, plus ", project" unless it's the main chat; tap opens it), then for an approval its text ("Push chat_branch of repo as branch", "Open a pull request "title" from chat_branch in repo", or the command or file in monospace) with **Approve** and **Deny**, and for a question an ask card. A push or PR approval also shows "Commit abc123def456 — exactly this commit is published if you approve" and the same **Show changes** fold as its card in the chat (below).

Answering: `POST /inbox/{id}/answer` with `{"text": "approve"}` or `{"text": "deny"}` for approvals (only `approve` approves; for `mcp_call`, `{"text": "approve", "always": true}` also sets the tool to Allow in the project), `{"text": "dismiss"}` for a sign-in item, the answer text for questions. A 409 "version conflict" or 404 "not found" means it was answered elsewhere (another device) or is gone: don't show it as an error, just reload.

From the click until the answer comes back the card says so: the pressed button spins, the card's other buttons are off, and a second answer to the same item isn't sent. Once the server took it (or said 409 or 404) the item leaves the inbox and the work cards at once, without waiting for a reload; an inbox or work read sent before that doesn't bring it back. Any other error is shown and the card can be answered again. No timer does either.

**Approval cards in the transcript**: "The agent wants to push", "…to open a pull request", "…to edit a file", "…to run a command" or "…to use a tool"; the details; for push/PR "Commit abc123def456 — exactly this commit is published if you approve"; while pending, **Approve** (or **Allow** for tools) and **Deny**, with the tip to tick "Allow push / open PR/MR" next time. A card is pending only while its status is pending *and* its id is in the inbox. Resolved: "Approved"/"Allowed", "Denied", or "Answered".

**Connected tool approval cards** (`action` `mcp_call`, in the chat and the inbox; the screenshot is in [Grants and approvals](../concepts/grants-and-approvals.md#connected-tool-calls)):

- A plug icon, "Jira wants to: Create an issue" (the server's name, then the tool's title, else its name), the tool's name in monospace under it, and a **destructive** chip when `destructive`. The card is tinted red when destructive, yellow otherwise, with a slow pulse on its border while pending.
- Each argument on its own row: the name in monospace, the value as plain text (a string as is, anything else as indented JSON). A value over 3 lines or 240 characters folds to its first 2 lines (200 characters) and "…", with "N lines, Show all" / "Show less". No arguments: "No arguments.".
- "This runs with your Jira sign-in, with exactly these arguments." (with the server's name).
- When the event's `automation` is set: "From the automation "Nightly triage". Its runs wait for you on 'Ask' tools unless "May use 'Ask' tools without asking" is on in its settings."
- Pending: **Decline** (`deny`), **Approve** (red when destructive), **Approve and always allow this tool** (`approve` with `always`).
- Resolved, from `approval_resolved`: "Declined", "Approved, but it failed" (`failed`), "Not run: the tool or its server changed since" (`stale`), "Approved · done" (`done`), "Approved · running…" (approved, outcome not known yet).
- Every string on the card is the agent's or the server's: render it as plain text.

<!-- source: internal/store/store.go:1519-1530; internal/core/tools.go:328-330, 360-393, 563-606; internal/core/permissions.go:15-50; internal/core/mcp.go (askMcp, resolveMcpApproval); Sh1d0w/switchboard:src/InboxPopup.qml:1-200; Sh1d0w/switchboard:src/McpApprovalCard.qml; Sh1d0w/switchboard:src/MessageDelegate.qml:830-1010; Sh1d0w/switchboard:src/backend.cpp:562-575, 601-608, 1156-1165, 1826-1837; Sh1d0w/switchboard:src/Sidebar.qml:132-154 -->

### Connected tool sign-in

The browser sign-in for a connected tool server (Settings → Connections → Connected tools):

1. Listen on `127.0.0.1`, port **33418** first, else a random free port, on the fixed path `/callback`. (A server with a client id you entered — or one signing in with Switchboard's own client ID metadata document — needs 33418: if it's busy, the server answers "Port 33418 is in use: close what uses it and try again".)
2. `POST /mcp/servers/{id}/auth` with `{callback_url: "http://127.0.0.1:<port>/callback"}`. Check the answer's `callback_url` is the one you sent.
3. Show "It will ask for:" and the `scopes` (or "It asks for no particular access."), with **Continue in browser** and **Cancel**. Only then open `url`.
4. While waiting ("Waiting for the browser…"), offer **Paste the address instead** and **Cancel**. Cancel calls `DELETE /mcp/auth/{state}`.
5. When the browser arrives at the callback with the `state` you were given, send its whole query to `POST /mcp/auth/complete`: `state`, `code`, and `iss` and `error` when present (an absent `iss` isn't an empty one). A pasted address goes as `{state, redirect}`.
6. The answer is the server, `connected`; reload `GET /mcp/servers`.

A device that can't listen on loopback (Android in phase 1, `swbctl`, a browser on another computer) skips step 1's listener and uses only the paste path: the user copies the address the browser ended on (`http://127.0.0.1:33418/callback?code=…`; the page may fail to load, which is fine).

<!-- source: Sh1d0w/switchboard:src/loopbackauth.cpp; Sh1d0w/switchboard:src/backend.cpp (mcp sign-in, 1402-1500); Sh1d0w/switchboard:src/McpConnect.qml; internal/core/mcpoauth.go (StartMcpAuth, CompleteMcpAuth) -->

**The staged diff on a push or PR card** (while it's pending, and in **Needs you**): a fold, "Show changes" / "Hide changes" with a chevron. The first unfold loads `GET /inbox/{id}/diff`; a refresh button reloads it. It shows "N files, +A −R · compared with BASE" (binary files add nothing to the counts; no files: "No changes compared with BASE."), the commits it publishes (one per line, monospace, at most 12 lines), then a request's file list and patch view, read only (no comment "+", no comment boxes, its scroll not kept). Everything in it is agent-written and shown as plain text. The diff is shown only when its `head` is the commit the card names: any other head (or none, or a card with no commit) is an error, "The server's staged copy is at X, not at the commit this approval names (Y). Deny it and ask the agent to push again.", with nothing else; a request error or the answer's own `error` is shown the same way, in red.

<!-- source: internal/core/tools.go (gitAction, resolveApproval); Sh1d0w/switchboard:src/StagedDiff.qml; Sh1d0w/switchboard:src/ChangedFileList.qml; Sh1d0w/switchboard:src/DiffView.qml (reviewable); Sh1d0w/switchboard:src/backend.cpp (approvalDiff, checkStagedDiff) -->


### Notifications

What the app tells the user outside its window while it runs (feature NOTIF-005; the user's page is [Get notified](../how-to/notifications.md)). It is all client-side: the same `GET /inbox` and stream events as above, no server setting.

- **Settings** (kept on the device): the mode, `off`, `sound` (the chime alone), `silent` ("Notification only": a notification, never a sound) or `both` (a notification and the chime), default `both` (also for a value the app doesn't know); **Needs you** (default on) and **Agent finished** (default off). Desktop: Settings → Notifications, keys `notifications/mode`, `notifications/needsYou`, `notifications/finished`. **Test notification** does what the mode says: a notification "Notifications work" / "This is how agents reach you when they need you." and the chime.
- **On screen for 5 s:** every notification, an urgent one, an approval request and the test too. What it told of isn't told again and stays in Needs you; the next one tells only of what's new. The desktop sends `expire_timeout` 5000 and closes it itself (`CloseNotification`) when the 5 s are over, since a service may keep one longer (the Omarchy shell for at least 16 s, a critical one for good). News that joins a notification on screen gives it 5 s again; an answer that shortens it doesn't. Android's pop-up is the system's (about 5 s) and the notification stays in the shade: no `setTimeoutAfter`, which would take it from there too, but on an approval request (its time left). The progress of an upload or a download isn't one of these: it stays while it runs.
- **Needs you comes from the inbox, by item id**, never from single events. Every inbox load is compared with the ids seen before. A new id is told once for the life of the app, so reloads and reconnects tell nothing again. The ids kept are bounded: every id still in the inbox, and the newest 2048 that left it (an answered item never comes back). The first load after the app starts is taken as it is (nothing told). An id that left the inbox leaves what's shown. Every `kind` counts.
- **Not the chat in front:** an item whose `thread_id` is the chat open in the window, while the window is focused (not the Dashboard), is never told. Opening a chat in the focused window takes back what was told about it.
- **Bursts:** new items wait about a second and are told together. One item gets its own notification; several get "N things need you" (the first three titles, one a line, then "and N more"). A notification still on screen takes new items in (desktop: `replaces_id`). It changes as items are answered, and closes when none is left. The chime plays at most once in 2 s and never over itself.
- **Words** (title, then text). The chat is the chat's `title` (else its `role`); the text is the project's name, " · ", then the detail, without the project when the chat is named after it (the main chat). The detail is shown on one line, cut at 280 characters with "…".
  - `question`: "<chat> asks", the question.
  - `push_branch`: "<chat> wants to push", "Push <chat_branch> of <repo>[ as <branch>]".
  - `open_pull_request`: "<chat> wants to open a pull request", "“<title>” from <chat_branch> in <repo>".
  - `tool`: "<chat> wants to run a command" (`execute`), "…to edit a file" (`edit`) or "…to use a tool", then `detail` (else `title`).
  - `mcp_call`: "<chat> wants to use <server_name>", then `title` (else `tool`). It is urgent when `destructive` is `"1"`.
  - `skill_save` / `skill_import` / `skill_delete`: "<chat> wants to save / install / delete a skill", then the name.
  - `automation_save`: "<chat> wants to save an automation" ("…to change an automation" for `op` `edit`).
  - `bootstrap_save`: "<chat> wants to change the bootstrap script".
  - Automation notices: "Automation couldn't start: <name>" (its `error`), or "Automations paused after a restore" (its `error`, the server's explanation).
  - `mcp_auth`: "<server_name> needs you to sign in again" (the reason).
  - Anything else: "<chat> needs your approval" (an approval) or "<chat> needs you". With no chat, "An agent".
- **Agent finished:** a `run_finished` event (not `compact`) of a chat without a `parent_id`, newer than the last one taken (a replay isn't news), that ended at most 10 minutes ago by its `ts` (the catch-up after a sleep isn't news), and not the chat in front. An agent's report isn't told on its own: it wakes its coordinator, whose finished turn is. It is checked again when told. It is skipped when the chat has an inbox item, when one of its agents (not archived) is `running` or `starting`, or when its `run_started` came meanwhile. "<chat> finished", then the project and the chat's latest `assistant_text` on one line (else "Waiting for you"). Several: "N chats finished". A chat that is deleted (`thread_deleted`) leaves what's shown.
- **A click** brings the app to the front. One item opens its place, as the inbox's own link does: its chat; a sign-in opens its settings; an automation's notice opens the automation. Several open Needs you, and a finished chat opens that chat (the latest that still exists, for several; none left, the window only comes forward). Desktop: the notification's `default` action, offered when the service has `actions`. Before activating the window, the app hands the service's `ActivationToken` to the toolkit (Qt: `XDG_ACTIVATION_TOKEN`) for Wayland's xdg-activation, and takes it out of its environment again right after, so no program it starts inherits it. A minimized window is restored; a maximized or full-screen one keeps its state. Nothing but a click on one of the app's own notifications brings the window forward.
- **Desktop service:** `org.freedesktop.Notifications` on the session bus, every call asynchronous. Hints: `urgency` (byte), `desktop-entry` `switchboard`, `sender-pid` (int64), `suppress-sound` (the app plays its own chime), and `image-path` when the icon isn't installed. Agent text in the body is escaped when the service reads `body-markup`. With no bus, or nothing answering `GetCapabilities`, `both` plays only the chime and Settings says "No notification service answers on this desktop, so only the sound plays."; `silent` does nothing ("…, so nothing shows."). A service that starts, restarts or quits later is noticed (its notifications are taken as closed, and an answer still on its way from the old one is dropped). A notification the service closes while its replacement is on its way stays tracked under the id the answer brings.
- **The chime** is made by the app: two soft bell notes, G5 then C6, 0.7 s, a 16-bit mono 44.1 kHz WAV at −6 dBFS, played at volume 0.7 under the system volume, on the current output; nothing is played when there is no output. Its file in the cache is written through a temporary file renamed into place, so two windows starting together never load half of it.
- **Android differs** (switchboard-android `core/.../store/Notifier.kt`, `app/.../PhoneNotifications.kt`), on purpose:
  - New things wait 2 s, not 1.
  - The sound is the phone's notification sound: from the channel with a notification, and played by the app for Sound only (not in silent mode or Do Not Disturb), at most once in 1.5 s.
  - A replayed turn's end counts only when it is under 2 minutes old.
  - A top-level chat that stops with an error is told under Needs you ("<chat> stopped with an error").
  - An automation run that asks to be told is told on the Agent finished channel.
  - "N chats finished" opens the Dashboard.
  - Notifications aren't cleared when the app comes to the front.
  - A switch of server clears the last server's notifications at once. (The desktop app restarts to change server.)
  - Android keeps notifications in the shade when it ends the app's process. At its first inbox list the next run keeps those whose item still waits (they go when it's answered) and removes the rest.
  - Channels: `needs_you` and `approval_requests` (high importance) and `agent_finished` (default). `silent` posts on their twins, `needs_you_quiet` and so on (named "Needs you (no sound)"…), with no sound and no vibration: a channel's sound can't be changed once it exists, and `setSilent` also stops the pop-up. A twin is made when it's first needed, with the importance the one with sound has then (off stays off). With notifications blocked, `silent` plays nothing. The single channel of earlier builds, `needs-you`, is deleted; when the user had turned it off, the new ones start turned off.
  - Settings → Notifications is section 9 of `Route.Settings`, the desktop's number.

<!-- source: Sh1d0w/switchboard:src/notifier.h, Sh1d0w/switchboard:src/notifier.cpp (DBusNotifications::notifyArgs, probe; Chime::wav; Notifier::describe, inboxChanged, streamEvent, stillDone, flush, showNeeds, showDone, seen, chime, test, raise, clicked), Sh1d0w/switchboard:src/soundchime.cpp, Sh1d0w/switchboard:src/NotificationsPane.qml, Sh1d0w/switchboard:src/Main.qml (Connections on notifier) -->

### Ask cards

A question's `ask` is `{kind, options, allow_other, network?}`:

| `kind` | Control | Sent answer |
|---|---|---|
| `choice` | One row per option (radio): label, a "Recommended" chip, description. One tap sends. | The label |
| `multi` | Rows with check boxes; **Send** or **Send N choices** (disabled until one is ticked) | The labels, one per line |
| `confirm` | **Yes** and **No** | `Yes` or `No` |
| `text` | A text field and **Answer** | The text |

Unless `allow_other` is false (always true for `text`), **Something else…** opens a field to answer in your own words; for `multi`, the typed answer is sent after the ticked labels. A missing `ask` means `text`.

`network`, when present, is `{host}`: the card is a **network access request** (NOTIF-006, the server's card asking you to let the chat reach one host the project's allowlist refused). Show the host as the card's anchor (a globe icon and the host name, above the question text); the options are the server's fixed three (Deny / Allow for this chat / Always allow) and the answer is one of those exact labels — the server sends `allow_other: false`, so "Something else…" is already hidden. A client that ignores `network` renders a plain choice card and still answers correctly; the host shown is the server's, from its own record of the refusal, and only that exact host is ever granted.

Behaviour to copy:

- The question is plain text, line breaks kept, in which only [artifact links](#artifact-links) and the ids of chats the app knows are links (no other markdown). An artifact link shows the artifact's own title, from the open project's list; an artifact that isn't in it (another project's, a deleted one) keeps the agent's wording, and a link with none its id. A click or tap opens it, with the pointing hand over it on the desktop.
- In **Needs you**, a link in another project's question opens that project and the question's chat first (only the open project's artifacts open).
- Where a question shows as plain text (the Dashboard's and the Overview panel's rows, a notification), each artifact link is its name alone, by the same rule.
- One answer per question: after sending, the card is disabled. If it is still pending 6 s later, it becomes usable again (the answer didn't go through).
- What was ticked or typed survives the card being rebuilt, kept in memory per inbox id (not saved), and is dropped once answered.
- A card is pending while its event status is pending and its id is in the inbox. It is **closed** once a `question_closed` came for it, or (older servers and chats) the inbox, read after the question came, doesn't have it and there's no answer. Until the inbox was read, and between sending an answer and its `answer` event, it is neither: drawn as pending, taking no clicks.
- A closed card must not look like one to answer: its question is muted (on the desktop its header says "The agent asked"), its options are plain lines (no radio, box, tile or button), and a line with an icon says why: "Withdrawn by the agent", "Closed by the coordinator", "Closed when the chat was stopped", "Closed when the chat was marked done", "Closed when the agent ended", each with `: <reason>` when there is one; without the event "No longer waiting for an answer".
- Answered: chosen options stay highlighted, other options are dimmed, and "You answered: …" shows for `text`, `confirm`, or an answer that isn't one of the options.
- The server checks the answer: empty → 400; `choice`/`confirm` not an option and no `allow_other` → "pick one of the options"; `multi` lines are joined with "; " for the agent. Labels can't contain `;`.
- Keyboard: Tab to an option, Space or Enter to pick it.

<!-- source: internal/core/ask.go:16-133; Sh1d0w/switchboard:src/AskCard.qml:1-211; Sh1d0w/switchboard:src/MessageDelegate.qml:830-857 -->

### Mark done

Marking an agent done archives it with its agents and frees their containers and files. Its transcript, artifacts and committed branch stay.

- Offered for an agent (it has a `parent_id`, and isn't a consult agent) that isn't working and has no `done_by`: in the chat header (desktop: the ••• menu's **Mark done** row, its tip "Frees its container; the chat stays"), and on an agent card on hover. The project's main chat can't be marked done (400).
- The first click sends `POST /threads/{id}/done` with **no confirmation**.
- 200 `{"done": [...], "later": [...]}`: done now, or once a turn ends. The apps then receive `thread` (with `done_by`, `disk: "freed"`), `status: done` and `chat_done`.
- 409 with `uncommitted` (`[{chat, repo, files}]`, files as git status lines, unpublished commits or stashes): a yellow banner "TITLE has work that isn't committed. Marking it done deletes its workspace, so this would be lost:", one line per entry ("agent title · " when it's another chat's, then "repo:  files"), "Ask the agent to commit it, or discard it.", **Keep it** (closes the banner) and **Discard and mark done** (asks "Discard for good?", then `POST /threads/{id}/done?discard=1`). Like every two-step confirm button in the app, it ignores a second click within 500 ms.
- 409 without `uncommitted` (an agent still working, finishing a turn, or its workspace can't be checked): the banner shows the error with **Dismiss**.
- The banner is cleared when another chat opens.
- `done_by` is `user` or the id of the agent's chat that marked it; the chat's own line says "Marked done by you…" only for `user`.

<!-- source: internal/api/api.go:527-539; internal/core/done.go:20-70, 170-235, 325-334; Sh1d0w/switchboard:src/ChatPane.qml:30-43, 132-141, 160-222; Sh1d0w/switchboard:src/MessageDelegate.qml:537-557; Sh1d0w/switchboard:src/chatmodel.cpp:438-448 -->

### Archive, restore and delete

On hover, an agent's row in the sidebar shows its actions over its right end:

- **Archive** (hidden while it works or needs you): `PATCH /threads/{id}` `{archived}`. Errors are toasted. An archived agent's chat has **Restore** and **Delete** in its menu.
- **Delete chat**: the first click arms it (the row tints red, the trash becomes a red pill); a second click within 3 s deletes (`DELETE /threads/{id}`, toast "Chat deleted"). A second click within 500 ms of the first (a double click) is ignored. The main chat is the project row and has no delete; another coordinator's row (`kind` `orchestrator`) has none either, since the server refuses to delete one (it goes with its project). The pill says what goes: "Delete?", "Delete with 1 agent?", "Delete with N agents?", or, when it may hold unsaved work, "Delete, unsaved work too?", "Delete both, unsaved work too?", "Delete all N, unsaved work too?" (N = agents + 1). Its tooltip: "Deletes this chat (and its agents): transcripts, branches, workspaces and the attachments only they used." plus a warning about unsaved work.
- The agent count includes all descendants. **Unsaved** is `disk == "kept"`, or a `machine_id` is set and `disk` isn't `freed`.

#### Archived chats

A page in Settings (`GET /archived`, when `/whoami` says `"archived": true`), every project's chats or one project's:

- A search over title and role, and a filter by project. The longest archived come first. The runs of one automation are one row, which opens.
- Each row says where the chat is from, when it was archived and whether deleting it loses anything: nothing, unsaved files, or work that isn't merged. While a branch is being compared it says so, and `archived_holds` fills it in.
- Opening a row opens the chat; **Restore** sends `PATCH /threads/{id}` `{"archived": false}`.
- **Select all** takes the chats that lose nothing and no others. One that holds work, or can't be checked, is picked by itself.
- **Delete** asks first, with Cancel focused, and says which chats' work is lost. It sends one `POST /projects/{id}/archive/delete` `{"ids": […]}` a project, with `discard_work` only for the chosen chats that hold work or can't be checked; one still being checked goes without it, so the server keeps it if it holds work. The toast counts the deleted and the kept, by the codes in `skipped`; those not deleted after all arrive in `archive_deleted` (see the event table).
- A server without `GET /archived`: the list is made from each project's chats, and what they hold reads as unknown. **Select all** then takes all but those with unsaved files, and the dialog warns for each.

**Automatic clean-up**, at the top of the same page (**Delete archived chats after**): Never, 7, 14, 30, 90 days, or Custom (a field for 1 to 365 days, saved with Enter or **Set**) → `PUT /settings/retention` `{days}` (0 is never). After saving: a toast "Archived chats stay until you delete them" or "Archived chats are deleted after N days"; on an error the selector goes back to what's saved. A chat holding unsaved work, or work that isn't in the project base or upstream yet, is never deleted.

Deleting a project (Project settings, confirmed) sends `DELETE /projects/{id}` and toasts "Project deleted".

<!-- source: Sh1d0w/switchboard:src/Sidebar.qml:249-484; Sh1d0w/switchboard:src/backend.cpp:752-772, 826-861; Sh1d0w/switchboard:src/ArchivedPane.qml; switchboard-android feature/settings/src/main/java/app/switchboard/feature/settings/ArchivedSection.kt; Sh1d0w/switchboard:src/ProjectDialog.qml; internal/api/api.go:480-526; internal/core/titles.go:102-117 -->

### Code review on the diff

A request's diff, and a branch's, take comments (see [Review an agent's changes](../how-to/code-review.md)).

- **Rows.** Parse each file's patch from its first hunk: `@@ -a,b +c,d @@` starts the old and new numbers at `a` and `c` (`0` counts as `1`); a space line is on both sides, `-` old only, `+` new only, `\` (no newline at end of file) neither. The fixture `internal/core/testdata/diff-lines.json` lists the numbers a client must give; the server re-anchors by the same ones.
- **Anchors.** A range keeps to the side of the row it ends on (`del` → `old`, else `new`); rows only on the other side are left out, and it starts after the last gap in that side's numbers (a range across hunks keeps its last hunk's part). `snippet` is the code on those lines, joined with `\n`, cut to whole lines under 8 KB. `commit` is the repository's `head` from `GET …/changes`.
- **Gutter.** Hovering a code line shows the comment button; pressing a line number (or the button) and dragging selects a range; release opens the box under the range's last line. The gutter takes no hover over threads or boxes.
- **Keys** act only while the diff itself has the focus, never with Ctrl/Alt/Meta held: ↑/↓ (or J/K) line cursor, Shift+↑/↓ select, C or Enter comment, N/P next/previous thread, Esc clear.
- **The box.** One per file, kept (with its text) while the app runs, per chat. Ctrl+Enter adds a draft, Ctrl+Shift+Enter sends at once, Esc cancels (twice when there is text). After a reload, if the tip moved and the box's lines no longer hold its snippet, it moves to the end of the file with "The code moved; this comment will attach to the old lines."; pressing the button on a line moves it, keeping the text.
- **Threads** sit under the row of their `line_end` on their side; comments that are `outdated`, or whose line the diff doesn't show, go in a folded "N outdated comments" section at the end of the file, with their snippet. Resolved and outdated threads start folded. A thread shows its state (Draft amber, Open accent, Replied cyan, Resolved green), the comment and replies as markdown, Resolve/Reopen for sent comments, Edit and two-click Delete for drafts, and a reply box (Ctrl+Enter).
- **Review bar** while there are drafts: the count (click: next draft), Discard (confirm), Send to agent; an optional overall message (Ctrl+Enter sends). If a box anywhere still has text, or a draft edit isn't saved, the first press says "Send without …?" and a second sends.
- **Grant chips** (the same expressions as the composer's) belong to each box: the review, each comment box (for Send to agent), each reply.
- **Transcript.** `user_message` with `review`: a right-aligned "Code review · N comments" card with the overall message and, per comment, a file:line chip (with a dot in its current state) and its text; a chip opens the request of that repository (the open one, else the latest; none: the branch) on its Changes tab at that file and line (the comment's current line), or the outdated section. `review_reply`: "Replied on [chip]", "Resolved", the comment quoted, the reply.
- **Reloads.** Reload the comments on `review_changed`, `review_reply`, and `user_message` with `review`/`reply_to`, for the open chat. Keep threads by comment id so a reload doesn't rebuild a thread being typed in; keep the diff at the same code (the top row's text, nearest its old place) across reloads.

<!-- source: Sh1d0w/switchboard:src/diffmodel.cpp; Sh1d0w/switchboard:src/DiffView.qml; Sh1d0w/switchboard:src/Review.qml; Sh1d0w/switchboard:src/ReviewComposer.qml; Sh1d0w/switchboard:src/ReviewThread.qml; Sh1d0w/switchboard:src/ReviewBar.qml; Sh1d0w/switchboard:src/ReviewCard.qml; Sh1d0w/switchboard:src/ReviewReplyCard.qml; Sh1d0w/switchboard:src/backend.cpp (reviewEvent) -->

### Push and PR grant chips

A message can carry permission to push and open a PR/MR. Words alone never grant anything ("don't push yet" mentions push too), so the user must tick it.

- The chips appear when the composer text matches either expression below, or while a grant is on:

  ```
  /\b(push|publish|pull request|merge request)\b/i
  /\b(PR|MR)s?\b/          (case-sensitive)
  ```

- "Allow:" then **push** and **open PR/MR**. Both start off. Ticking **open PR/MR** also ticks **push** (a PR needs a push); unticking it leaves push on.
- Sent as `grant: {push, pr}` with the message. Both are reset after sending and when another chat opens.
- The grant lasts for the turn the message starts (two hours at most). On the server a PR grant also allows the push. Without a grant, the agent asks through an approval.

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:22-28, 43, 458-482, 562-583; internal/store/store.go:1406-1420 -->

### Composer attachments

Each chat keeps its own list of files waiting to go with the next message. Files come from the attach button, drag and drop onto the chat, or paste: files copied in a file manager, or a picture alone on the clipboard (not one that comes with text, as office apps do), saved as `Pasted image HH.mm.ss.png`.

| Check (before uploading) | Result |
|---|---|
| 10 files already | Toast "Up to 10 files a message", not added |
| The same local file twice | Ignored |
| A folder | Added in error: "Folders can't be attached" |
| Over the server's `max_file` (4 GB by default) | Added in error: "Too large (max 4 GB)"; on a server without chunked uploads, over 20 MB: "This server takes files up to 20 MB. Update the server to send larger ones." |
| 0 bytes | Added in error: "The file is empty" |

States of a file:

- **Uploading**: a picture shows a dark veil with a white ring filling with progress; another file shows a card with a thin bar and "Uploading… N%" (a chunked upload: "Uploading… 34% · 412 MB of 1.2 GB · about 2 min left", "Waiting for the connection…", "Finishing…", "Waiting" for its turn; see "Large files" in section 3).
- **Uploaded**: has a `sha`.
- **Failed**: a red border and alert icon (picture) or red card with the error (client check or the server's message, or "The upload timed out."). The remove button stays visible.

Rules:

- **Remove** (×, on hover or always when failed): aborts an upload in flight (its result is ignored) and, if uploaded, deletes it on the server at once. An upload that finishes after its file was removed is deleted then.
- **Send waits for uploads**: Enter while files upload queues the send: the text becomes read-only and the hint reads "Sending once the files are uploaded…"; it sends when the last one finishes. Opening another chat cancels the queued send (the files stay with their chat).
- **Failed files block sending**: the send button is disabled, the hint reads "Remove the files that couldn't be attached to send" in red, and Enter toasts "Remove the files that couldn't be attached first".
- **Sending** sends the refs of uploaded files, then clears the text, files and grants.
- **A failed send** gives everything back: the text if the composer is empty, the files (already uploaded) if the list is empty.

<!-- source: Sh1d0w/switchboard:src/AttachmentStrip.qml:1-277; Sh1d0w/switchboard:src/FileChip.qml:1-30; Sh1d0w/switchboard:src/ChatPane.qml:390-405, 483-523, 550-591; Sh1d0w/switchboard:src/backend.cpp:1044-1078 -->

### Document previews and comments

A PDF, Word or PowerPoint file in a chat, sent by the user or attached by an agent, is shown by its pages (TRANS-014). The server keeps a **preview** of it: a PDF the app draws the pages from. The app never asks the server for page images.

**Which files.** The name ends in `.pdf`, `.docx`, `.pptx`, `.doc`, `.ppt`, `.odt`, `.odp` or `.rtf` (any case) and the bytes agree (`%PDF`; a zip; the old Office signature; `{\rtf`). Spreadsheets aren't. Only such a file carries `preview`; anything else stays a file chip.

**The preview** (on `user_message` `attachments[]`, on `media`, and in `attachment_preview`):

| `state` | Fields | The card shows |
|---|---|---|
| `pending` | `unit` | The file's name and "Preparing preview…" |
| `ready` | `sha` (the PDF, `GET /api/v1/blobs/{sha}`, `application/pdf`), `pages` (left out for a PDF the user sent: read the count from the file), `unit` (`page` or `slide`), `size` | The first page, "12 pages" / "4 slides", the name |
| `failed` | `unit`, `error` (one line, already worded) | "No preview: " and `error`; the file opens as a file chip does |

An unknown `state` is `failed` without a reason. A PDF the app can't open (damaged, a password) is shown as failed too ("No preview: this PDF can't be opened"). For a `.pdf`, `sha` is the file's own. The app keeps, per chat, the latest preview each `attachment_preview` gave for a `sha`, and shows it on every card of that file in place of the card's own, also on a card that appears later (an earlier history page). The server sends the event whenever a preview settles after a card went out with it `pending`, so the events alone are enough (Android also keeps a settled preview from a card's own payload while no event has said otherwise). Older servers send no `preview`: the file chip as before.

**Fetching.** Like a picture, the card fetches its PDF through the guarded network manager ("Protections the client must keep": the server's own `/api/v1/blobs/` only) and draws it natively (QtPdf on the desktop, `PdfRenderer` on Android): no scripts run, and links in the PDF are never followed or opened. The PDF is cached like any download. A preview over 25 MB on the desktop, or over 10 MB on Android, isn't fetched until the user asks for it on the card ("Show the preview (…)", "Tap to show the pages (…)", with the size). The app bounds what it draws, since a PDF sets its own pages' sizes: the desktop draws a page at most 4000 px wide and 12 million pixels (the card's first page 2 million), Android at most 2400 × 4800 px.

**The comment message.** A comment is a normal message, `POST /threads/{id}/messages` with `grant: {push: false, pr: false}` and a `client_id` of its own (kept for the comment's retries, as canvas comments do). It goes to the chat whose `user_message` carries the file (the user's own), or to the agent that made it: `media`'s `from` when that chat still exists, else the chat the media row is in. Its text, for a whole page:

```text
Feedback on NAME, page 3 (`sbdoc text 'PATH' --pages 3`):

COMMENT
```

and for a box drawn on a page:

```text
Feedback on NAME, page 3, the part 10% from the left, 30% from the top, 50% wide, 12% high (`sbdoc text 'PATH' --pages 3 --box 0.10,0.30,0.50,0.12`):

COMMENT
```

- `page` is `slide` when `unit` is `slide`; the number is 1-based.
- NAME: the file's name on one line (white space runs as one space), without `[`, `]` and backticks, at most 120 characters with `…`.
- PATH: for the user's file `/work/.attachments/<first 12 of sha>/<name>` (the name as the message carries it: where the agent's workspace has it); for an agent's file, `media`'s `path`. In single quotes, each `'` written `'\''`. With no `path` (an older server), the part in brackets is left out.
- The code span is one backtick each side; when PATH has backticks, a run one longer than the longest inside, with a space inside each end.
- The box: x, y, width, height as fractions of the page from its top left, and always inside the page. Both apps follow these steps (`normBox` in Sh1d0w/switchboard:src/DocumentViewer.qml, `DocComments.norm` in switchboard-android `core/src/main/java/app/switchboard/core/chat/DocComments.kt`):
    1. x and y are clamped to 0–1; the width to 0–(1 − x), the height to 0–(1 − y).
    2. A box now under 0.01 wide or high is a comment on the page: no box.
    3. Each value becomes whole percents, half up: ⌊v × 100 + 0.5⌋.
    4. The width is at most 100 − x and the height at most 100 − y, in those percents, so the rounded box still ends on the page (12.5% + 87.5% is 13% and 87%, not 88%).
    5. The words say the percents (`13% from the left`); `--box` has the same numbers as fractions with two decimals (`0.13`).
- COMMENT: the comment, trimmed.

The agent reads the part with that command (switchboard-core: `runner/bin/sbdoc`, `box_text`); the coordinator, which can't, passes the message on word for word, and the file named by its path goes with it (`handFiles`). Pins (numbered per page) and drafts are kept by the app only: nothing is stored on the server.

<!-- source: internal/core/previews.go; internal/store/previews.go; internal/core/helperwork.go (showMedia); internal/core/attachments.go (UploadAttachment, resolveAttachments, AttachmentPath); internal/core/prompts/common.md (Attach); internal/core/prompts/orchestrator.md (8. Report); internal/core/skills/documents.md -->

### Videos and review notes

An agent's edited video is an artifact of kind `video` (ART-015); the user reviews it in a viewer and sends notes back as one message (ART-016). The server has no model for notes: they are kept on the device until sent, and sent as an ordinary message with a small attached file. No event or API level is new: the card comes from the `artifact` event and row as for any artifact, and "Version N is ready" from the same event (`kind` `video`, `action` `updated`).

**The manifest.** `GET /artifacts/{id}[?version=N]` answers as for any artifact; `content` is JSON (`sbvideo` 1), written and checked by the server (only `switchboard_video deliver` writes one: `PUT /artifacts/{id}` on a video answers 409 `a video is changed with switchboard_video deliver`; the app has no Edit for it). The keys a client reads:

| Key | What it is |
|---|---|
| `sbvideo` | 1. A manifest that isn't 1, or has no `review` or `poster`, or no `duration` above 0, isn't played as a video |
| `duration`, `width`, `height`, `fps` | Seconds (above 0), the file's size in pixels, frames a second. Frame k is at k / `fps` in the file and the review copy alike |
| `file` | `{sha, name, mime, size}`: the full-quality MP4 (`video/mp4`), the Download. `null` with `"file_removed": true` on every version but the newest: say "Full-quality file no longer kept" and offer the review copy instead |
| `review` | `{sha, size, width, height}`: the copy the app plays: H.264 + AAC in MP4, the file's frame rate and frame count, a keyframe at least every 0.5 s, 720p (540p past 20 minutes) |
| `poster` | `{sha, w, h, at}`: a picture (JPEG from the tool; any image but SVG) for the card and the stage while the review copy loads (`at`: its time) |
| `captions` | `[{sha, name, lang?}]`: caption files (`.srt` from the tool; any `text/` type), at most 20; Download offers each ("Captions, es (.srt)" when there are several) |
| `chapters` | `[{t, title}]`, at most 200 |
| `summary` | The agent's sentence or two (at most 2000 characters) |
| `from_notes` | `{version, count}`: this version answers that many notes sent on that version |
| `changes` | `[{n, status, at, text}]`, at most 100: one line per note, `status` `done` \| `partly` \| `skipped` (shown with `check`, `circle-alert`, `x`), `at` a time in this version or `null`, `text` at most 500 characters: the "What changed in version N" list |
| `checks` | `[{name, ok, text}]`: the render's checks, as the agent left them |
| `project` | The tool's project name (not shown) |

Unknown keys are dropped by the server; ignore any you find. Show every string as plain text (never Markdown or HTML): the agent wrote them.

**Playing.** Fetch the review copy with `GET /api/v1/blobs/{sha}` into the download cache and play it while it arrives (section 3, "Playing while it downloads"), with progress until the first frame shows ("Loading the preview · 1.0 of 40.0 MB"): never hand the server's URL to a media player (it would bypass the guarded network manager, section 1). A cached copy is reused (the cache's 14 days). The poster loads the same way. Older apps that don't know the kind show the JSON as text.

**The card** (in place of the artifact row, for kind `video`): the poster with a play disc and the duration, the title, and "Video · version N · new" or "· updated", with " · N changes not sent" when drafts wait for this video; a click or Enter opens the viewer, nothing plays inline. A deleted video's card says so and offers nothing to open (no Open, no hover), also when the app learns it from a 404.

**Versions.** Switching version keeps the playhead's time (clamped), paused. A version older than the newest shows "Viewing an older version, newest is vN" and takes no new notes ("Notes go on the newest version"), but notes queued on it before the newer version came can still be sent ("These notes are on version N; the agent will match them to the newest."). A newer version arriving while the viewer is open shows a banner "Version N is ready" with **Show**; nothing switches by itself.

**A note** is a moment, an optional mark and the user's words. Marks show *where*, never a shape to draw: a **point** (one spot) or an **area** (a rectangle); a **range** is the note's `to`. Drafts are kept on the device per artifact and version, written on every change, and survive a restart; sent groups are kept read-only ("Sent · N changes"). Drafts from before format 2 named a shape: read a `box` or `circle` as the area of its `box`, an `arrow` as the point of its `tip`, a `point` as its point.

**Sending** (`client_id` `vr-<random>`, the same for retries of the same text):

1. Upload the notes file with the single request: `POST /api/v1/threads/{to}/attachments?name=review-<id>-v<N>.sbnotes.json`, where `<id>` is the artifact id without `ar_`, letters and digits only, its first 8 (`ar_a7f3c210d4` → `review-a7f3c210-v3.sbnotes.json`). At most 256 KB.
2. `POST /api/v1/threads/{to}/messages` with `text`, `grant: {push: false, pr: false}`, `attachments: [{sha, name}]`, the notes' `@` mentions merged (each once, at most 10) as `mentions`, and `client_id`.

`{to}` is the chat that made the video (the artifact's `thread_id`) when it exists and isn't archived, else the chat open in the app when it's in the same project; with neither, Send is disabled. The button reads "Send N changes to TITLE" ("Send 1 change to …"); text typed but not added is added first. A failure keeps the notes ("Couldn't send. Your changes are kept.").

**The file**, format 2 (`sbnotes` 2), keys in this order, no spaces, numbers with at most three decimals and no trailing zeros:

- `artifact`, `version`, `title`, `duration`, `width`, `height`, `fps`: the version reviewed, from its manifest.
- `notes`, in list order, numbered 1… (at most 50): `n`; `at` and `to` in seconds, each put on the frame grid (`round(t × fps) / fps`), then to milliseconds, clamped to 0..`duration`; `to` only for a range and after `at`, else `null`; `mark` `"point"`, `"area"` or `null`; `area` `[x, y, w, h]` and `point` `[x, y]` as fractions of the frame to three decimals (x and y clamped to 0–1, w to 0–(1 − x), h to 0–(1 − y)), the one not used `null`; `text` trimmed, line breaks as `\n`, at most 2000 characters.

**The message text**:

- `Review of [TITLE](artifact:ID) vN: K changes` (`1 change`), the title written as for a `#` reference (section 4, "# artifact references in the composer"), then a blank line.
- Each note: `N. At CLOCK` or `N. From CLOCK to CLOCK`; then, with a mark, `, ` and its words; then `:`. Its text follows, each line indented by the width of `N. ` (an empty line stays empty).
- CLOCK: `m:ss.t` under an hour (tenths, half up: 5.033 → `0:05.0`, 62.367 → `1:02.4`), `h:mm:ss` from an hour.
- An area: `the user marked an area L–R% from the left, T–B% from the top`, L = x, R = x + w (at most 1), T = y, B = y + h, each in whole percents from the thousandths, half up. A point: `the user pointed at X% from the left, Y% from the top`. The dash is an en dash (U+2013).
- A blank line, then the two closing lines exactly as below (the second names the file).

The shared fixture, byte for byte (`docs/site/reference/fixtures/video-notes.sbnotes.json` and `video-notes.txt`; `internal/api/contract_fixtures_test.go` keeps this page and those files equal; both apps keep a copy in their tests: `Sh1d0w/switchboard:tests/video-notes/`, `switchboard-android core/src/test/resources/video-notes/`; a change here is copied there by hand). The file (one line, no newline at the end):

```json
{"sbnotes":2,"artifact":"ar_a7f3c210d4","version":3,"title":"Thank you, Wikimedia India","duration":84.633,"width":1920,"height":1080,"fps":30,"notes":[{"n":1,"at":19.6,"to":null,"mark":"area","area":[0.819,0.044,0.152,0.106],"point":null,"text":"Circle this button when I say \"deploy button\""},{"n":2,"at":38,"to":53,"mark":null,"area":null,"point":null,"text":"Add the pricing slide here, keep me in the corner"},{"n":3,"at":34.6,"to":null,"mark":"point","area":null,"point":[0.61,0.4],"text":"Arrow to the status pill when it turns green"},{"n":4,"at":5.033,"to":null,"mark":"area","area":[0.05,0.72,0.4,0.12],"point":null,"text":"The caption says Mehdad, it's Mehrdad.\nSame at 1:02."},{"n":5,"at":61.5,"to":62.367,"mark":"point","area":null,"point":[0.5,0.333],"text":"Blur the café's sign here"}]}
```

The message (no newline at the end):

```text
Review of [Thank you, Wikimedia India](artifact:ar_a7f3c210d4) v3: 5 changes

1. At 0:19.6, the user marked an area 82–97% from the left, 4–15% from the top:
   Circle this button when I say "deploy button"
2. From 0:38.0 to 0:53.0:
   Add the pricing slide here, keep me in the corner
3. At 0:34.6, the user pointed at 61% from the left, 40% from the top:
   Arrow to the status pill when it turns green
4. At 0:05.0, the user marked an area 5–45% from the left, 72–84% from the top:
   The caption says Mehdad, it's Mehrdad.
   Same at 1:02.
5. From 1:01.5 to 1:02.4, the user pointed at 50% from the left, 33% from the top:
   Blur the café's sign here

Marks show where; each note's words say what to do. A change starts at its note's moment (or covers its range) unless the words say otherwise.
The notes are in the attached review-a7f3c210-v3.sbnotes.json: switchboard_video with action "notes" reads it and shows each frame.
```

**In the transcript**, the message shows as its text, and its `.sbnotes.json` attachment as a chip "N changes · version N" that opens the viewer at that version (an app that doesn't know it shows a file chip). The agent reads the file with `switchboard_video` `notes` (switchboard-core: `runner/video/notes.ts`, which also accepts format 1).

<!-- source: internal/core/video.go (VideoManifest, ParseVideoManifest, retire); internal/store/bigfiles.go (ErrVideoKind); runner/video/notes.ts; Sh1d0w/switchboard:src/videoreview.cpp; Sh1d0w/switchboard:src/VideoViewer.qml; Sh1d0w/switchboard:src/VideoCard.qml; Sh1d0w/switchboard:src/VideoDownloadMenu.qml; switchboard-android core/src/main/java/app/switchboard/core/chat/VideoNotes.kt; switchboard-android feature/artifacts/VideoViewer.kt -->

### Artifact links

Agents cite artifacts as markdown links: `[Title](artifact:ar_0123456789)`. A link matches `^artifact:(?://)?(ar_[0-9a-f]{10})/?$`, case-insensitive (the id is lower-cased). Anything else starting with `artifact:` toasts "Not an artifact link: …". A valid link opens the artifact (`GET /artifacts/{id}`):

- 404: "This artifact was deleted." (and it closes if it showed).
- Another project's artifact (from a link): "That artifact belongs to another project.", not opened.

On the desktop an artifact opens in the **Artifacts view**, over the window in two columns: the artifacts on the left (in an agent's chat the ones made in it, read from the server by chat, `GET /projects/{id}/artifacts?limit=1000&chat=<chat id>`, never the project's list filtered: that list is the project's newest 1000, so a chat's older ones wouldn't be in it; with "Made in this chat" and **Show all (N)** to widen it to the project, **Only this chat's (N)** to narrow it back, N being the server's `X-Total-Count`; the switch is reached with Tab, and Enter or Space flips it; the coordinator's and the main chat's show the project's; the view opens narrowed again each time, and widened when the artifact it opens on was made elsewhere, by its `thread_id`) (newest first; a title filter once there are more than six; a search button opening the browser), the one picked on the right. The dock's Artifacts pill and Ctrl+P → Artifacts open it with none picked ("Pick an artifact on the left to read it here."); a link, a card or the browser open it on theirs. Picking another row, or opening or deleting it from the browser, while an edit is unsaved toasts "Save or cancel the edit first." and stays (canvas comments wait, so they hold nothing). The title filter only filters while it shows. Full window hides the list. Closing the view closes the artifact; the artifact closing or being deleted leaves the view on the list. (Desktop only: Android keeps its Artifacts screen.)

**A design canvas** (an `html` artifact whose page calls `window.sbCanvas`) talks to the app over console lines `sb-canvas {json}` of at most 20,000 characters, and the app calls back only `window.sbCanvas.<fn>(…)` with ids, a level or a tool name (see [Comments on a design canvas](../concepts/artifacts.md#comments-on-a-design-canvas)):

| Page → app | Meaning |
|---|---|
| `{"t":"ready","v":2,"boards":[{"id":"A","title":"A · Home"}],"can":["image","part"]}` | A canvas the app can host, if the server says it built the version shown (the artifact's `canvas` is `2`): any other page saying so is ignored, whatever its markup carries. No fallback to the page's marks for a server without the field: such a server is older than v2 canvases, so a v2 `ready` from one of its pages can only be a page's own claim. Answer `hosted(2)`, then `mark(ids)` with the parts already commented on and `pick(id)` for an open pop-up (its answer `false`: the version shown hasn't the part; say so, keep the comment). `v` missing or 1 is a v1 canvas (the skill's old template, or any canvas an older server built): don't host it (it keeps its own panel and copyable text). `can` (absent from older pages: none) lists what the page does beyond that: `"image"`, it draws an artboard as a picture (below), so offer **Copy as image** and the saves; `"part"`, it lists an artboard's regions and draws one of them too, so offer a section (without it: no trace of sections). |
| `{"t":"pick","id":"A3","board":"A","label":"Hero buttons","r":[l,t,w,h],"vp":[l,t,w,h]}` | The user clicked a part with the comment tool, or a pin: open the pop-up. `id` is `A3` or a whole artboard `A`; `label` is the region's `data-label` (empty when it has none: never its text), and for an artboard the app takes the title from `ready`'s list instead; `r` is the part's box and `vp` the canvas area, in CSS px of the page's viewport. Once the user put the pop-up away (Esc, Back, its close button) or the app took the comment tool off, drop every `pick` (calling `unpick()`) until the app itself sees the user press on the canvas (a mouse press or a touch on the web view, not a line from the page): a page can't bring the pop-up back, however long it waits. |
| `{"t":"at","id":"A3","r":[…],"vp":[…]}` | Where the picked part is now (pan, zoom, resize), at most once a frame: move the pop-up. |
| `{"t":"dismiss"}` | A click outside the artboards (with Move: anywhere but a pin), or Esc on the page: put the pop-up away. |
| `{"t":"tool","tool":"comment"}` | The tool changed (`pan` or `comment`). |

Check every line: ids like `^[A-Z]([0-9]{1,3})?$`, a label as one line cut to 80 characters, a box as four finite numbers (else none), at most 26 boards with titles cut to 60. App → page: `hosted(2)`, `focus(id)`, `pick(id)`, `unpick()`, `mark([ids])` (the pins, numbered in that order), `tool("pan"|"comment")`, and with `can` `"image"`: `inView()` → `{id, title}` (the artboard the user is on: the part picked, the artboard fitted, else the one most in sight; null when none), `snapshot(id, {brand, maxPixels})` → a token such as `"s1"` (`""`: no such artboard; it never throws: what goes wrong while drawing is `snapshotResult`'s `error`) and `snapshotResult(token)` → null while it draws, then `{done: true, ok: true, data: "data:image/png;base64,…", w, h, scale, board, title}` (`scale`: the picture's pixels to one of the design's, 2 when it is absent, as older pages leave it) or `{done: true, ok: false, error}` (kept for one read). The picture is the artboard as drawn, twice its size (at most 8192 px a side and 40 megapixels, or the fewer pixels `maxPixels` asks for, 1 to 40 million: Android asks for 16 million, a picture a phone can hold), without the canvas's numbers, pins, outlines or flashes. Attributes only HTML can name (`@click`, `x-on:click`) and control characters are left out of the picture's markup, which is read as XML. With `can` `"part"`: `parts(board)` → `[{id, label}]`, the artboard's regions in the order they are in it (a `label` is its `data-label`, or without one its text, unlike `pick`'s: one line, at most 60 characters), and `snapshot` also takes a region's id (`A3`): its part of the artboard with 16 px around it (never past the artboard; a region scrolled out of its list is scrolled to in the picture, the page stays as it is), at its own scale, its `title` `A3 · Hero buttons` (or `A3`); a region nothing of which shows is an `error`. `brand: true` adds a 44 px footer with the Switchboard mark and the artboard's title. Read it by asking `snapshotResult` every 100 ms (at most 20 s): a PNG is too long for a console line. Check it before it reaches the clipboard: a `data:image/png;base64,` URL whose bytes are a PNG (at most 64 MB) that decodes. The desktop copies the picture (the header's image button: **Copy as an image**, which puts the PNG and a file of it on the clipboard together, so a file manager pastes it too (`image/png` and `x-special/gnome-copied-files`, no `text/uri-list`: with one, some browsers give a page no picture); **Save as PNG**, **Save as PDF**, or the whole canvas as a PDF with a page an artboard; toasts "Copied A · Home as an image", "Saved …" or "Not copied: …"); Android copies it as a content URI or shares it (the More menu's **Copy artboard as image**, **Share artboard as image** and a **Switchboard mark on images** switch), and its **Export as PNG or PDF…** sheet copies, shares or saves a section or an artboard as a PNG, and shares or saves an artboard or the canvas as a PDF. The message for one comment is `Feedback on [Title](artifact:<id>) vN, A3 "Label":` (`artboard B "Title"` for a whole artboard; the label left out when empty; `"`, `[`, `]` and backticks taken out of it; the title with `[`/`]` as `(`/`)`, on one line, at most 120 characters with `…`, the id when empty; white space as JavaScript's `\s`), a blank line, then the comment trimmed, posted with `POST /threads/{id}/messages` and `grant: {push: false, pr: false}` to the chat that made the artifact (else the open chat, when it is of the artifact's project). **@model:** `@` (the composer's trigger rules, [@model mentions](#model-mentions-in-the-composer); only an `@` typed now) opens the composer's model picker in the pop-up (by account, the same filter, keys and dimmed rows; the desktop shows it above the card, or under it when the card is near the canvas's top; Android in the card under the field), and its tokens are the composer's: atomic, styled, kept with the comment; a token whose model is gone is underlined red, and nothing is sent until it's replaced ("A mentioned model is gone: replace it to send"). The comments still go to that chat, with their whole tokens as the message's `mentions` (`[{model_id, text}]`, each text once, as the composer sends them; none: no field at all), so the server does what it does for any message there: an agent's chat or a plain chat asks the model as a consult agent (one model a message: two are refused), a coordinator (`kind` `orchestrator`, no `parent_id`) starts an agent on each; the picker's note says which. The list the comments are sent from names the chat they go to. `vN` and the label are the ones the part was picked with, even if a new version arrived since. When the version shown isn't that one but has the part, the pop-up says "On v3, where it was picked."; when it hasn't the part, "A3 isn't in v4: …". Esc (Back) is the user's way out: after the app took the comment tool off (it calls `tool("pan")` and treats the tool as Move whatever the page answers), the next Esc (Back) leaves the view, until the user clicks, taps or types in it again. That is counted by the app, never by the page: on the desktop a key press reaches the app through a script in its own world (not the page's), main frame only, that takes only trusted events and signs its lines with a token made for each load, so a page can neither fake one nor hold Esc; Android counts the touches and the pop-up's keys it gets itself. Android saves the pins of sent comments with the screen within a Bundle's means: 8 KB a comment, 64 KB in all. An app that calls `hosted()` with no level gets the earlier bridge (`sel` lines with the picked regions, and `select`, `deselect`, `clear`).

<a id="canvas-comments-wait"></a>**Comments wait, then go together.** The app never sends a canvas comment as it's written. It keeps each one per artifact, on the device (it survives a restart; nothing goes to the server): the part, its name and version as picked, the text and its `@` tokens, at most 50 an artifact; deleting the artifact removes them. Waiting parts have pins (`mark`: the parts of sent comments first, then the waiting ones, in order). While any wait, or the pop-up is open, a newer version is offered ("v4 is ready. You're still on v3.") and not loaded in the canvas's place, unless the user asks for it. The user reads them in a list and sends them with one press, as one `POST /threads/{id}/messages` with `grant: {push: false, pr: false}`, `mentions` (each token's text once) when there are any, and a `client_id` made from the artifact, the chat, the message, its mentions and the comments' own ids: the same comments retried, after a restart too, have the same one, so a first try whose answer was lost isn't posted twice. A failed send keeps them all and says why: in the list, or where the user is once it's closed. Don't post what the server would refuse: two models for a chat that isn't a coordinator, more than 10 tokens; say which comments name them. Nor a token whose model is gone.

The text, for one comment:

```text
Feedback on [Fernwood: autumn storefront](artifact:ar_0123456789) v3, A3 "Hero buttons":

One button, in terracotta
```

and for several, in the order they were added, each text's lines indented by two spaces (an empty line stays empty), so no comment can pass for another's heading:

```text
Feedback on [Fernwood: autumn storefront](artifact:ar_0123456789), 2 comments to apply together:

- v3, A3 "Hero buttons":
  One button, in terracotta

- v3, artboard B "Product":
  Too busy. Drop the badges.
```

The title is written as a [reference's link](#artifact-references-in-the-composer) writes it; a name is one line without quotes, brackets or backticks, at most 80 characters (none: the id alone); a text is trimmed. The shared cases are `docs/site/reference/fixtures/canvas-comments.json` (`internal/core/canvascomments_test.go` keeps them true to what the agent's instructions say; both apps keep a copy in their tests: `Sh1d0w/switchboard:tests/canvas-comments/`, `switchboard-android feature/artifacts/src/test/resources/canvas-comments/`).

<!-- source: Sh1d0w/switchboard:src/backend.cpp:1167-1201, 1296-1324; Sh1d0w/switchboard:src/Main.qml (onArtifactChanged); Sh1d0w/switchboard:src/ArtifactViewer.qml -->

### Reading and editing artifacts

Kinds: `markdown`, `plan` (rendered as markdown), `code` (monospace source), `html`, `mermaid` (rendered in the sandbox, with a **source** toggle), `video` (its own viewer, section 4, "Videos and review notes"; never edited: `PUT` answers 409).

- The header: title, "kind · edited by you / CHAT", **older** and **newer** version arrows, "vN" or "vN / latest".
- **latest** never goes backwards: it is the highest version seen from opens, list reloads and saves (lists and opens can arrive in any order). Viewing an older version shows a bar "Viewing an older version — newest is vN"; tap returns to the latest.
- **Edit** works on the latest only (from an older version it first opens the latest). Editing remembers `baseVersion`, the version the edit started from.
- **Save** (or Ctrl+S): with no change and the same base, just leaves edit mode. Else `PUT /artifacts/{id}` `{content, base_version}`; edit mode stays until the server confirms.
- **Conflict**: the server answers 409 "version conflict" when `base_version` isn't the latest. The desktop then reads the latest version; if it is newer than the base, it sets the base to it, keeps the user's text, and says "The agent saved vN while you were editing. Your text is kept: save again to keep yours." (so a second save overwrites on purpose). Other errors: "Not saved: …".
- An agent's update of the open artifact (`artifact` event, `by` not `user`) reloads it, but the editor's text is never replaced while editing. Opening another artifact leaves edit mode, so text can't be saved into the wrong one.

**The Artifacts browser** (search and manage): search (title and content, highlighted words in snippets), kind filters (Plans, Docs, Code, Pages, Diagrams) with counts, sort (Last updated, Created, Title, Size; ascending or descending), 500 rows per load, live reload on artifact changes. One row is lit at a time: the one under the pointer, or after Up/Down the keys' row (until the pointer moves); none on opening. The same holds for every list with row hover on the desktop, and it holds while data streams in: a list fed by live data (the Dashboard's cards, the Pull requests view, the Artifacts view's list, the timers list, a diff's files, memory's files, an automation's runs, the skills list) matches its rows by id (`KeyedModel`), so a row that stays is updated in place and keeps its hover, and only rows that come, go or move change. A list bound straight to a rebuilt array remakes every row on every event, and the lit row drops out and fades back in. Select with click while selecting, Ctrl/Shift-click ranges, Space, Ctrl+A; delete one (arm, then click again within 3.5 s) or the selection ("Delete for good? Click again") with `POST /projects/{id}/artifacts/delete`.

<!-- source: Sh1d0w/switchboard:src/ArtifactPanel.qml:1-202; Sh1d0w/switchboard:src/backend.cpp:610-627, 1167-1223, 1533-1540; internal/store/store.go:1275-1339; Sh1d0w/switchboard:src/ArtifactsBrowser.qml:24-212, 385-423, 569-608 -->

### Model picker

One list names and lays out models the same way wherever one is chosen: the chat's model chip, Project settings (default, agent and fallback model, the stage agents), Settings → Models (memory search), an automation's editor, Memory's housekeeping and Operator.

- **A model's name:** the user's own (`caps.label_user`) exactly as typed. Else a Claude model's id tidied: `claude-opus-5-6` is "Opus 5.6", `claude-3-5-sonnet-20241022` is "Sonnet 3.5" (a vendor's path before the last `/` is dropped; an id with a suffix such as `:batch` isn't tidied). Else the vendor's `caps.label` without "Vendor: " and "Claude " in front. Else the id after its last `/`. Two models of one account that read the same show their ids instead (never in place of the user's own name).
- **The account** (the provider's name) shows only when another account has a model of that name.
- **Closed** (the chip, a setting's field): "Opus 5.6 · Claude Personal", the account muted. Short of room, the account shortens and then goes; the name stays whole. The desktop's tooltip has what was left out.
- **Open:** a search field ("Search models or accounts") with the number of models, then the setting's own choices ("None", "Wait and retry"…), then the models under a header per account (the provider kind's icon, its name, "subscription" or "API key"), which stays on top while its models scroll. Claude accounts list the newest version first; others keep the server's order. The chosen model has a check.
- **Older models fold** under "N older models" at the end of their account: a family's versions below its highest (`claude-opus-4-8` beside `claude-opus-5-6`). A date in the id (`gpt-5-2025-08-07`) is no version, and a four-digit stamp (`mistral-large-2411`) only orders models of the same version. The chosen model never folds, nor does a name without a version.
- **Searching** gives one flat list: every word typed must be in the model's name, id or account, in any case. Most words in the name first, then the newest version, then the accounts' order. Each row names its account, the matches are marked, and older models are included.
- **A row** has the context size (`caps.context_user`, else `caps.context`: "400k", "1M", "1.5M", in thousands and millions, not 1024s, with a dot in every language) and only the exceptions: **chat only** (yellow, the row dimmed; it can still be picked for a chat) when `caps.tools` is `false`; **untested** (yellow, `circle-alert`) when the model has `untested`: a self-hosted model whose capability test hasn't run, so its chats can't see images; **testing** (`loader`) while `testing` is set. Tools, vision and reasoning are in Settings → Models.
- **Keys** (desktop): ↑/↓ move, Enter picks, Esc closes; the list starts on the current model.
- **The chat's picker** opens from the composer's model chip, the one place the chat's model shows (desktop: a click, or Ctrl+P → Switch model; Android: a tap opens the sheet), with the effort in effect after the name and its effort row under the list. Picking another model sends `PATCH /threads/{id}` `{model_id}`. The note says: "Switching writes a handoff summary and starts a new session. Files and branch stay as they are." (Android: "Switching starts a new session with a handoff summary.")

<!-- source: Sh1d0w/switchboard:src/modelnames.cpp; Sh1d0w/switchboard:src/ModelList.qml, ModelSelect.qml, ModelText.qml, ModelPicker.qml, ModelChip.qml; Sh1d0w/switchboard-android:core/src/main/java/app/switchboard/core/model/ModelNames.kt; internal/core/claudesub.go (the labels) -->

### Stage agents

Project settings → Models → **Stage agents** ([what they are](../concepts/stage-agents.md)), a part of the Models section below its other settings: one row per stage, in this order, saved with the rest of the form.

| Stage | Description |
|---|---|
| **Planner** | Plans a feature or fix once the agent has researched it, before it implements. |
| **Advisor** | Gives a second opinion when an agent is stuck or unsure. |
| **Tester** | Builds, runs and exercises the finished work, and passes or fails it. |
| **Reviewer** | Code-reviews the work once the tester passes. |

- **The model** is the model picker above, its first choice "None". Planner, tester and reviewer list only models that can run agents (`caps.tools` isn't `false`, and not an embedding model); the advisor lists every model.
- **The effort** has "Default" and the picked model's `caps.efforts`, in their order; it's disabled when there is no model or the model has none. A stored effort the model doesn't list still shows as the choice, and can be set back to Default. Picking another model keeps the effort when that model has it, else goes back to Default.
- **Default model and Agent model** are the same pair of controls. Default model: `default_model` with `default_effort`, the levels of the model shown (with none set, the first that can use tools). Agent model: `default_agent_model` with `default_agent_effort`, its first choice "Same as the chat that starts them", which has no effort; below API level 4 it has no effort control, and `default_agent_effort` isn't sent.
- **Below API level 3** (`whoami.api`): no Stage agents. The advisor stays where it was: in Project settings → Models ("Server default", "Off for this project" or a model, sent as `advisor`) and Settings → Models (`/settings/advisor`). From level 3 on neither is shown, and a client sends `stages`, never `advisor`.

### Untested models

- A model with `untested` is self-hosted and its capability test hasn't run. Its chats are text-only (images reach the agent as file paths), and the server tests it in the background.
- **Chat header** (desktop; Android next to the composer's model chip): when the chat's model is untested, a yellow chip says **model untested**. Its tip: "This model hasn't been tested yet, so this chat can't see images. Switchboard tests it on its own; click to test it now." A click sends `POST /models/test` `{id}` and the chip reads **testing model** until the answer arrives; an error is a toast. The chip goes once the model is tested; the chat reloads by itself, with no restart.
- **Settings → Models:** the model's row has a dot and a line: green and "tested … ago" once `tested` is set; yellow and **untested** otherwise, with **Test** beside it; red and "last test: …" when `caps.note` starts "not tested yet:" (a background test that failed: the reason after it, "model call failed:" dropped) or a Test from this visit failed, with **Re-test** beside it, on a line of its own. A failure from this visit is forgotten once `tested` is later than it. A Claude subscription's models have a muted dot and no Test. While `testing` is set, the button is busy.
- **Model pickers:** an **untested** / **testing** chip.
- The `models` event reloads the models, so all of these follow a test run anywhere.

### The list of models is the server's

- A client holds a copy of `GET /models` and `GET /providers`. It loads them at the start, on every `models` event, after the stream reconnects (the server may have been updated, and its Claude Code with it), and when a view that shows them opens: Settings → Models, project settings, the model picker, an automation's editor, Memory's housekeeping. No timer; a failed load keeps the copy it has.
- Settings → Models and project settings ask `GET /models?fresh=1`, so the server also asks the vendors again (see the REST reference); a `models` event brings what's new.
- A model that is set (a project's default, agent or fallback model, a stage agent, an automation's or housekeeping's model) always shows as the choice, whether or not the client's copy has it: its name when known, else the id's part after the last `/` (a Claude id tidied), with "not available" in the account's place once the lists have loaded. It is never shown as another model or as none, and saving something else never changes it: `PATCH /projects/{id}` carries a model's key only when the user's choice differs from what the project has, and in `stages` only the stages that differ.

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml (chatUntestedChip); Sh1d0w/switchboard:src/ModelsPane.qml (untestedChip); Sh1d0w/switchboard:src/ModelPicker.qml; internal/core/modeltest.go -->

### Reasoning effort, service tier and provider names

- **The effort in the model chip** (desktop and Android). When the chat's model has `caps.efforts`, the composer's model chip shows, after the model's name, a thin divider, a five-bar gauge and the level in effect (the chat's own when the model takes it, else the project's `default_effort` when the model takes that, else "Default"); the gauge is in the accent for the chat's own level and muted otherwise. There is no separate effort chip or menu: a click on the chip (desktop: or Ctrl+P → Switch model; Android: a tap) opens the model picker or sheet, whose effort row sets it (below). The desktop's chip tip reads "Switch model or effort" ("Switch model" without levels). A screen reader hears the chip as a button named "Model: Opus 5.6 · Work, reasoning effort: High" ("Model: …" alone without levels; the account only when it shows). A consult agent's chip has neither the effort nor a click or tap (it keeps the model it was asked of). Nothing for a model without levels.
- **Effort in the model picker.** For the selected or highlighted model with `caps.efforts` (low to high; absent: no row), an effort row shows **Default** plus each level. Picking one sends `PATCH /threads/{id}` `{effort}` (`""` for Default); picking a model and a level together sends both in one request (the server checks the level against the new model). The row's help says: "Changing it re-reads the conversation once." The server keeps the effort across a model switch when the new model takes it, and clears it otherwise (a `thread` event says so).
- **The `effort` event** adds a one-line notice: "Effort set to high", or "Effort set to the default" when `to` is empty.
- **Project settings:** an effort beside the default model and beside the agent model, as a stage agent's ([Stage agents](#stage-agents)): `PATCH /projects/{id}` `{default_effort}`, for chats without their own effort whose model takes that level (the control offers the default model's levels, and another default model without the level clears it), and `{default_agent_effort}`, for agents on the agent model.
- **Settings → Models, an OpenRouter provider's card:** **Service tier**: OpenRouter default (`""`), Standard (`default`), Flex ("cheaper, may be slower or refused when busy", `flex`), Priority ("faster, costs more", `priority`), sent as `PATCH /providers/{id}` `{service_tier}`. Agents can't choose it.
- **A Claude subscription's card** (`kind` `claude-subscription`): "Claude subscription" with the token's end date from `expires` ("Token valid until …"; a warning from 30 days before, an error once past) and **Replace token** (`PATCH /providers/{id}` `{api_key}`, the token `claude setup-token` prints). Adding one is the Anthropic choice's second option, **Claude subscription**, with a token field (`POST /providers` `{name, kind: "claude-subscription", api_key}`).
  - **Confirmation:** `POST /providers` and a `PATCH /providers/{id}` with an `api_key` are Owner routes that need a confirmation (device auth), as for every provider's key (a new name or service tier needs none): a `409 confirm_required` goes through the confirm flow (a confirm token, or a card another Owner device answers) and the request is sent again with it.
  - **The token's form, checked before sending:** strip every space and line break from the pasted token (a terminal wraps it). A setup-token (`sk-ant-oat…`) is taken only for `claude-subscription`, and only a setup-token is: an API key there is refused, and a setup-token pasted as another kind's key is refused with "add it as a Claude subscription". The server refuses both with `400` all the same.
  - **A server without the kind** (before 1.10) answers `400` "unknown provider kind": show "This server doesn't offer Claude subscriptions yet: update it, then add it again." rather than the raw error.
  - **Typed keys don't linger:** the token or key field is cleared when the kind changes and when the page or dialog closes.
  - Its models can't be Operator's model or be tested: the server refuses each with a message to show. They can be stage agents, the advisor included (its advice runs as a read-only guest agent); a server from before that refuses it with `400` and a message to show. Advisor pickers list every model of every provider; the memory-search picker keeps its own list (no subscription models).
- **Every provider card: Rename** in place (`PATCH /providers/{id}` `{name}`): 1 to 60 characters, unique whatever the case; a `409` keeps the field open with the server's error. Other clients hear the transient `provider` event and reload names (model picker groups, mention rows, tokens' account part).

<!-- source: internal/api/api.go (PATCH /providers/{id}, PATCH /threads/{id}); internal/core/effort.go; internal/core/providers.go -->

### Context gauge

Shown in the chat header of every open chat, archived ones too (Android's coordinator chat has its panel in the chat sheet instead). Stats come from `GET /threads/{id}` (`stats`) and live `chat_stats` events for the open chat. The server keeps them in memory only, so after it restarts a chat has none until its next step. **Without stats that have a `limit`** the readout is "–", its icon untinted, and the panel has only its last part, **The chat**: no headline, bar, categories or meta line. They appear when the first `chat_stats` arrives, in an open panel too.

- **The speed readout** (desktop and Android). The header shows the gauge compact: a `gauge` icon (desktop 12 px, Android 14 dp), tinted by how full the context is, and "58 tok/s" (`tps` rounded; "–" while there is none yet), muted. The used / limit figures, the bar and everything else are in the desktop's hover panel and Android's breakdown sheet (below). A screen reader hears the Android readout as "Context 45% full, 58 tokens per second", or "No context figures yet". Both headers measure their form with the readout at three figures, never the figure showing (see [The chat header](#the-chat-header)).
- `used = min(1, context / limit)`. Colour: red above 0.85, yellow above 0.6, else accent — the readout's icon tint and the panel's bar and figures alike.
- `k(n)`, the panel's thousands: from 999,500, millions with one decimal (none from 9,950,000) and "M"; from 1000, rounded thousands and "k"; else the number; the decimal is a dot in every locale, as on the panel's rows (a German desktop reads "1.0M", never "1,0M"). (Each step starts where the one below would round up into it, so 999,600 reads "1.0M", never "1000k".)

**The hover panel** (desktop: hovering the gauge; Android: tapping it opens the same content as a bottom sheet) is a 440 px panel (wide enough for the longest name, "Instructions (AGENTS.md, memory)", whole), not the old five-line text tip. It opens below the gauge, centred on it (above it when the window has no room below), kept 8 px inside the window and never over the gauge, whose hover holds it open. It shows, top to bottom:

- **Headline:** `context` / `limit` tokens in full (locale-grouped), and the percentage `round(used × 100)` in the accent colour. When `known` is false, a muted line says the model's context size isn't known (set it in Settings → Models).
- **Usage bar:** a 6 px bar filled to `used` in the gauge's tint (at least as wide as it is tall), with a threshold tick (2 px, yellow) at `compact_at / limit` when `compact_at` is above 0. Below it, a muted line when `compact_at` is above 0: "summarises at ≈`k(compact_at)`", or, when `compact_kind` is `refresh` (the coordinator), "starts afresh at ≈`k(compact_at)`". The gauge itself never clamps: `limit` stays the model's window and the tick shows where the context restarts.
- **Category breakdown** (only when `breakdown` is present):
  - a 7 px stacked bar of the categories with tokens, in prompt order — **System prompt**, **Instructions (AGENTS.md, memory)**, **Agent tools**, **Switchboard & MCP tools**, **Conversation**, **Tool results**, **Last answer** — filling the width (100% is what they add up to), its two outer ends rounded;
  - under the stacked bar, the **cache split**, only when `breakdown.cached` is above 0: a muted line "≈`k(cached)` of the input came from cache", then " · ≈`k(new)` new" when `breakdown.new` is above 0 — the vendor's exact cache split of the input (`cached + new` equals the six categories' sum);
  - one 26 px row per category (44 dp on Android, a touch target), **biggest first** (a tie keeps the prompt order): a colour swatch, the name, a 60 px share bar, the tokens, and the share percentage. A category at 0 keeps its row, with an empty share bar, and stays out of the stacked bar. Each row's share is its tokens over `context`.
  - The tokens: the six categories are estimates and read "≈n"; **Last answer** is the vendor's exact `output` and has no "≈". `n` is the number below 1,000, one decimal of thousands below 100,000 ("54.2k"), whole thousands below a million ("150k"), then millions ("1.2M", from 10 million "12M"), always with a dot. Each step starts where the one below would round up into it: 99,950–99,999 read "100k" (not "100.0k"), 999,500–999,999 "1.0M" (not "1000k"), from 9,950,000 whole millions ("10M").
  - The colours are theme colours only (never the accent, red or yellow, which belong to the gauge's states): the cyan for Agent tools and a lighter cyan for Switchboard & MCP tools, the green for Tool results, the magenta for Last answer, and three greys stepped from the strong ink toward the panel's surface (30%, 55%, 75% of the way) for Conversation, Instructions and System prompt, so they stay apart in a dark and a light theme alike.
- **Meta line:** decoding speed, time to first token (seconds with one decimal, a dot in every locale), and "summarised N×", as today.
- **The chat**, under a line (no line when it's all there is):
  - **Elapsed since the chat started**: the chat's age, the server's `now` less the thread's `created`, ticking each second, in its two largest units: "42s", "12m 5s", "3h 24m", "12d 4h". It never stops, for an archived chat neither. The server's clock is this device's plus the summary's `now` less the time it arrived; without a summary, the best the client has. It shows with any server.
  - Only when `/whoami` says `"chat_usage": true`, from `GET /threads/{id}/usage/summary` ([its fields](rest-api.md#a-chats-use-per-model)): "Tokens by model" (", with 1 agent", ", with N agents") and the total ("7.5M total"), then a row per model in the server's order: its name, "agents N" when `agents_tokens` is above 0, and its `tokens`. The figures are the category rows' without "≈", and from 999,500,000 billions with two decimals ("1.24B"). The desktop shows at most six rows: from seven models on, the first five and "N more models" with their sum; Android's sheet scrolls and shows all. An empty `model_id` reads "Unknown model".
  - **The cost is in a row's tooltip only** (desktop: hovering the row; Android: tapping it): the model's name, "Input N · output N", "Cache read N · cache write N", then the requests and the cost ("96 requests · $6.42", "<$0.01", or "no cost recorded" at 0). So the desktop's panel stays open while the pointer is on it, and 300 ms on the way there.
  - With `partial`, a muted line: "Some requests older than 30 days were made before this server kept their tokens: they aren't counted."
  - Read when the panel opens (once `/whoami` is known) and, while it's open, after a reconnect and on `chat_stats` and `run_finished` of the chat or any chat under it, at most once in 5 seconds (the last event is never dropped: it's read once the 5 seconds are over). A failed read leaves what's shown.

Every category figure is an approximation ("≈"): the server classifies each agent step's request into categories, estimates them with the len/4 estimator OpenCode uses, and scales them to the vendor's reported input, so the six categories sum to `context - output` exactly. The last answer is the vendor's exact `output`. The request is read as it goes to the vendor, so images the gateway leaves out (a model's image limit) don't count. An inline attachment (an image, document or sound sent as data) is counted once, at a fixed estimate, in the bucket it sits in, never by its base64 length. It is recognised by where it sits, never by what a string looks like: a typed image, file or document part, Google's `inlineData`/`fileData`, anything under `inline_data` or `input_audio`, a `source` of type `base64`, an `image_url`'s data URL (chat completions and the Responses API's `input_image`), a `file_data` that is a base64 data URL. A data URL anywhere else (a string content, a text part, a tool's string result, a call's arguments) is text, counted by its length, as vendors tokenise it; so is text that only mentions such things.

When `breakdown` is absent (an older server, or a step whose usage reported no input), the panel shows the headline, usage bar and meta line, and hides the category section; without `compact_at` the threshold line hides too — the gauge keeps today's behaviour.

`stats` fields added for this (all additive; the client API level is unchanged): `breakdown` (object, omitted when unavailable) with `system`, `instructions`, `agent_tools`, `mcp_tools`, `conversation`, `tool_results` (each an approximate token count) and `cached`, `new` (the vendor's exact cache split of the input); `compact_at` (int: the context at which the conversation restarts; omitted when unknown, which is when the step ran on a model other than the chat's own (the coordinator's refresh threshold is still sent)); and `compact_kind`, sent with `compact_at`: `summary` (the agent summarises its conversation there: `limit` less the compaction reserve) or `refresh` (the project's coordinator starts a fresh session there: its refresh threshold, `min(150,000, 60% of limit)`, which comes before compaction on any window of 125,000 tokens or more). A client that doesn't know the kind reads it as `summary`.

<!-- source: Sh1d0w/switchboard:src/ContextGauge.qml (compact, compactWidest, held); Sh1d0w/switchboard:src/ChatPane.qml (chatSpeed); Sh1d0w/switchboard:src/backend.cpp (watchChatUsage); switchboard-android app/src/main/java/app/switchboard/chat/ContextSheet.kt, ChatUse.kt; internal/core/stats.go; internal/core/contextbreakdown.go; internal/store/store.go (ChatUsage) -->

### The compaction line

`context_compacted` adds a centred line with a fold icon: "Context compacted at N tokens: the conversation so far was summarised" (N in the locale's format) or, with no `from`, "Context compacted: the conversation so far was summarised". When there is a summary, tap expands it, rendered as markdown.

The summary also arrives as the agent's answer text; it must not show twice. On `context_compacted`, the most recent assistant row (within the last 200 rows) whose text equals the summary is removed; later `assistant_text` events equal to a known summary are dropped.

<!-- source: Sh1d0w/switchboard:src/chatmodel.cpp:363-371, 523-538; Sh1d0w/switchboard:src/MessageDelegate.qml:648-689 -->

### Composer and chat pane

- **Enter** sends, **Shift+Enter** adds a line. While the agent works, **Ctrl+Enter** sends with `now` (Send now). The box shows no key hints: the desktop's keyboard help lists the keys.
- Placeholder: "Queued until the agent's current step ends" while working, "Message this agent" in an agent, else "What should we work on?".

**Queued messages** (`ChatModel::setQueued`; CHAT-014). The chat record (`GET /threads`, `GET /threads/{id}`) carries `queued`: the `user_message` event ids of the user's messages the agent hasn't taken yet, oldest first. A user bubble whose event is listed, or that arrived live with `queued`, is dimmed (opacity 0.6) with a muted clock icon and "Queued" under it, and while the chat works a **Send now** pill (`zap` icon, accent) that posts `/interrupt`. Newer servers put the full list (`queued`, event ids, possibly empty) on every `status` and on `run_started`: live, replace the set with it (that also sets right a bubble whose `interjected` the app missed, or that Stop dropped). The mark also goes on `interjected` naming its event, and, from an older server without the list, on a live `run_started` with `mail_ids` (a compaction's turn takes no mail). Keep the set across rebuilds of the rows (older history loaded); take it from the chat list when a chat opens, then from `GET /threads/{id}`, and fetch the record again after a catch-up and when `/interrupt` answers `{"interrupted": false}` (with `deferred`, nothing changes: the `interrupt_deferred` line says the messages wait for the command).
- The send button turns into a red **stop** (whole tree) while the agent works and the composer is empty.
- **Stop** (desktop: the red square in the header while the chat works; both clients: the ••• menu's / sheet's Stop row): an agent stops itself (`stop`; the row reads "Stop"), any other chat (the main chat, a plain chat) stops with its agents (`stop?tree=1`; the row reads "Stop chat and its agents"). The desktop button's tip: "Stop this agent", "Stop: ends this consult agent" or "Stop this chat and its agents".
- An empty main chat offers four suggestions that fill the composer: "Explain how this codebase is organised", "Find and fix failing tests", "Plan a new feature as a plan artifact", "Review recent changes for bugs".
- The transcript sticks to the bottom while the user is within 40 px of it, and stays put when they scroll up; a **Latest** pill jumps back. Opening a chat jumps to the end.
- An agent's header shows "project › role" (role `helper` from older chats reads `agent`; tap opens the main chat); every chat but an agent's has project settings (desktop: the gear in its header, Ctrl+,; Android: the chat sheet's **Project settings…** row).
- **Connected tools**: the chat dock's **Tools** pill, after Skills (see "The chat dock").
- **Timers chip** (the header, desktop and Android). The chat's agent may have set timers ([Timers](../concepts/timers.md)). With one or more, a chip shows the alarm-clock icon and "in 12m" (the first timer's `due`, the next to fire, from now: "in under a minute" below a minute and for a `due` just past, else to the nearest minute, "in 12m", "in 1h", "in 2h 5m"), followed by "· 2", the number of timers, when there is more than one; with none, nothing. Desktop: it sits in the header's row at the roomy form, in the accent colour; at the tight form it leaves the bar and the ••• menu's **Timers** row takes its place (the count as its detail), which opens the same list under •••. Android: it sits at the end of the header's status line, in cyan (the coordinator's line has its counts instead: the chat sheet's **Timers** row stands in, opening the list in a sheet of its own). Its tip (long-press on Android) counts them: "2 timers · next in 12m"; no tip while the list is open. Clicking it (a tap on Android) opens a small list under it: a muted line "When a timer fires, the agent's next turn starts with its note.", then each timer with the alarm-clock icon, its note (up to 4 lines), when next ("in 12m"; "in 2h 5m, then every 10m · fired 2 of 12" for a repeating one: `every_s`, `fires`, `max_fires`) and a **Cancel** button (`DELETE /threads/{id}/timers/{tid}`; no confirm: the agent can set it again; then reads the list again, an error shows as a toast). The list closes when another chat opens and when the last timer goes. State: `GET /threads/{id}/timers` when the chat opens, on reconnecting, and on every `timer` event for it (once for a burst of them); the relative times are redrawn every 30 seconds. The note is the agent's plain text: never markdown, never a link.

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:53-105 (grants, drafts), 114-410 (header; 363-371 Stop), 424-487 (the uncommitted-work banner), 488 on (transcript); Sh1d0w/switchboard:src/SendButton.qml:1-47; timers chip: Sh1d0w/switchboard:src/TimersChip.qml:1-45, Sh1d0w/switchboard:src/TimersList.qml:1-125, Sh1d0w/switchboard:src/ChatPane.qml:286-290, Sh1d0w/switchboard:src/OverflowMenu.qml (ovTimers), Sh1d0w/switchboard:src/backend.cpp:84-96, 928, 1110-1123, 2846-2848, Sh1d0w/switchboard:src/chatmodel.cpp:247-267 -->

### Pull request cards and the Pull requests panel

An agent's request shows in two places, from the same data: its cards in the chat (from `pull_request` and `pr_status` events) and the **Pull requests** view (from `GET /projects/{id}/pulls`; desktop: over the window, from the dock's pill or Ctrl+P → Pull requests; Android: its screen). On the desktop the coordinator's view is titled "Open pull requests" and lists only open requests (its summary, empty state and "Show the project's N open requests" count those); an agent's lists every state.

**The card's key.** A `pull_request` card is keyed by whose request it is, its repository and its number: whose is `from` when the event has it (the coordinator's chat), else the chat the event is in (the event's `thread_id`). A repeated `pull_request` for the same request (`exists`: new commits) adds an "Updated … #N" card that starts from the status the earlier one showed.

**`pr_status` on the cards.** Find the request's cards by the payload's `thread_id`, `repo` and `number`. On every card of that request, set `state`, `draft`, `checks`, `conflict`, `reviews`, `changes_requested`, `checked`, `title` and `url`, and mark it watched. A `pr_status` never adds a row and never closes a run of steps (a work row); with no card it changes nothing. Applied in the same order, a replayed history (`load`) and live events (`apply`) give the same cards.

**The status chips** (the card, and each panel row):

| Chip | Shows | Look |
|---|---|---|
| State | always | filled: **Draft** (draft and open; neutral text colour, draft icon), **Open** (green, pull-request icon), **Merged** (magenta, merge icon), **Closed** (red, closed icon) |
| Checks | open, and watched (a `pr_status` arrived, or `checked` > 0) | passing: "Checks passing", green check; failing: "Checks failing", red x; pending: "Checks running", yellow loader; none: "No checks", muted dashed circle; unknown: "Checks unknown", muted question mark, with the tooltip "Switchboard can't read its checks" (a merge request: "Switchboard can't read its pipeline"); the request's page says how to fix it: the GitHub App needs read access to Checks and Commit statuses |
| Conflicts | open and `conflict` | red, warning triangle; tooltip "Conflicts with <base>. The agent is asked to fix it." (the request's `base`, or "its target") |
| Changes requested | open and `changes_requested` | yellow |
| Reviews | `reviews` > 0 | muted, "1 review" / "N reviews"; no tooltip |
| Checked | panel rows only, open | a clock and "checked just now" / "checked N min ago" / "checked N h ago" / "checked" and the date; "not checked yet" while `checked` is 0 |

Before the watcher's first look a request's `checks` is `unknown` by default: that's why checks show only once it's watched. On a light background (the theme's background lightness above 0.5) chip text is drawn a shade darker than its tint.

**The card.** Its icon tile and border take the state's colour (a push card stays green). The title, then (in the coordinator's chat) "by" and the agent's title (its role when it has none, "an agent" when unknown), muted; tapping it opens the agent's chat. Under it, "repo · PR title"; then the chips. At the top right, **Copy link** (`link` icon, the link colour; "Copied" with a check for 1.5 s) copies `url` exactly, before **Open** (desktop: the word and `external-link`; Android: the icon). Tapping the card opens `url`; Copy link and "by" don't, with a mouse, a finger or a pen alike (the desktop tells them apart by where the tap landed, not by hover). The card is a link to screen readers, Copy link a button, "by" a link.

**The view.** **Pull requests** (the dock's pill or Ctrl+P → Pull requests; desktop: over the window, see [The chat dock](#the-chat-dock); its summary counts the open requests in the open chat's tree).
- **Scope.** **This chat** (the default) shows the requests of the open chat's tree: the open chat and every chat under it (its agents, theirs, and so on by `parent_id`). An agent's tree is its own subtree, not its coordinator's. **Project** shows them all. A summary line counts them: "N open · N merged · N closed". A reload button calls the list again.
- **Groups.** One per agent chat (the request's `thread_id`), titled with that chat's title (its role when untitled; "An agent" when unknown) and a bot icon; "this chat" after it when it's the open chat. Order: the open chat's own group, then the rest of its tree, then the others, each in the list's order (newest request first). In **Project**, the first group outside the tree has "Elsewhere in the project" above it. Tapping a group's title opens that chat.
- **Rows.** A card per group, a row per request: the state's icon tile; the title (or "Untitled request"); "repo #N · branch → base"; the chips; a chat button ("Open the agent's chat") on the right, shown when the app knows that chat (it and the group title's tap are off otherwise). Tapping the row opens `url` in the browser.
- **Window.** Under the list, when it holds merged or closed requests: "Merged and closed requests stay here for a week (the latest 20)." (what the server lists of them).
- **Empty.** No requests: a pull-request icon, "No pull requests yet", "Agents open a draft when their work is ready, and Switchboard follows it until it's merged." Requests, but none in this chat's tree: "None from this chat lately", "This chat's agents have no open or recently closed request. Others in the project have." and **Show the project's N requests** (switches to Project).
- **The tab's count** is the open requests in the open chat's tree, as the dock's pill (below): the project's number is the **Project** scope's summary and the pill's tooltip.
- **The dock's pill** replaces the header's pull-request button: see [The chat dock](#the-chat-dock).

**Ready to merge** (a request's preview and merge, [REST](rest-api.md): `…/pulls/{repo}/{n}/preview`, `/media`, `/merge`):

- **The gate:** additive, no level. Only when `/whoami` says `"pull_preview": true` does a row open the preview; otherwise it opens the request on the host, as before. A 404 from `/preview` then means the request isn't one of the project's chats': show its `error`.
- **The page:** the header (`base ← branch · <head_sha 7>`), then three tabs that each keep their scroll while another shows, with a merge bar under all three (Android: a blocked one under Overview only). The apps reload the preview every 30 s while it's open and unmerged; an unchanged answer changes nothing on screen.
- **Overview:** one chip per `gates[]` entry (red with its `detail` when not `ok`; `tester` and `reviewer` show the server's `label`, and can come more than once; so does an `ok` `checks` while `checks.state` is `none`, muted; a `checks` held while `checks.state` is `pending` and no run has failed is yellow and turning; no chip for an `advisor` that is `ok` while `agent.advisor` is `none`), the description (`description_html` in a sandbox: no scripts, a CSP, its images loaded only from the server's `/media` path with the app's own auth, links asking first; the wheel over it scrolls the tab), checks (failing runs opened up: `annotations`, or `log_tail` on GitLab; the `note` when there is one; with no runs and no note, "Checks failing", "Checks still running", "Checks unknown" or "Checks passing" by `checks.state`, and "No checks ran on this commit" for `none`), reviews, commits (newest first), the agent, and `related[]` in `order`.
- **Changes** (its count: `changed_files`): the files and the picked one's diff, from `GET …/diff`, read again when `head_sha` moves. A file with `omitted` has no patch: say why (`large`: with a link to the host; `renamed`; `binary`). `files_truncated`: say the rest are on the host. Lines take [review comments](#code-review-on-the-diff) while the request is open, its chat is known and the head of `GET /threads/{tid}/changes` for the repository is the diff's `head_sha`; past it, say why they don't. Unsent comments keep their bar (send, discard) once the request is merged or closed. Without `pull_review` the tab shows that branch instead, and says so.
- **Comments** (its count: the entries): `comments[]`, the reviews with a `body` and `threads[]`, in one list by time, `*_note` under it; a thread's `path:line` opens Changes there. The box: **Comment on GitHub** (or GitLab; Android: **Comment**) is `POST …/comments {body}` (not without `pull_review`), its 201 shown at the end of the list at once, posted as `comment_as`; **Send to agent** is `POST /threads/{tid}/messages` with "About <repo> #<n> “<title>” (<url>):", a blank line and the text (off when the chat is gone). An error keeps the text and shows what the host said; a line starting with `/merge` is refused on GitLab, which would merge past the gates. What is typed is kept per request while the app runs.
- **The merge bar:** blocked: "Can't merge yet: <the failing gates>." with a disabled Merge (checks: the failing runs' names, or "checks failing" when none is named; otherwise their `note`, else "checks still running" or "checks unknown"; "no checks ran" from an older server that holds the merge for it). Ready (N leaves out checks that never ran): "All N gates green. Merges exactly <sha>; refused if the branch moves." and one button, "Squash and merge at <sha>" (or "Merge at", "Rebase and merge at"), opening a confirm step where the method is picked (Merge commit, Squash and merge, Rebase and merge; GitLab: no rebase; default squash) and the merge is sent. Moved (the polled `head_sha` isn't the one the user saw): "Review new commit" only ("Waiting for checks on <sha>" above it while `checks.state` is `pending`), which opens Changes and makes the new head the seen one.
- **The merge** is `POST …/merge {sha: <the seen head>, method}`, only from that confirm. 409: show its `error` and take its `preview` (Android) or reload (desktop). Nothing merges on its own.

<!-- source: Sh1d0w/switchboard:src/chatmodel.cpp (pull_request, pr_status), Sh1d0w/switchboard:src/PrStatusChips.qml, Sh1d0w/switchboard:src/PullsPanel.qml, Sh1d0w/switchboard:src/PullDetail.qml, Sh1d0w/switchboard:src/PullComments.qml, Sh1d0w/switchboard:src/DiffFiles.qml, Sh1d0w/switchboard:src/MessageDelegate.qml (gitC), Sh1d0w/switchboard:src/ChatDock.qml, Sh1d0w/switchboard:src/Main.qml (pullsDialog), Sh1d0w/switchboard:src/backend.cpp (loadPulls, rootChat, chatTitle) -->

### The chat header

Desktop. One 48 px row over the dock, its left edge the dock's (24 px, 52 with the sidebar hidden), 16 px at the right, 12 px between its parts, in this order:

- the crumb (every chat but the main one: the project's name, at most 120 px, and a chevron; it opens the main chat), and for a consult agent a second crumb to the chat that asked it (at the tight form the only one, and it gives way down to its chevron);
- the **title** (the project's name for the main chat, the role or title for an agent, the chat's title otherwise; 15 px DemiBold). It gives way first: it elides, never hides and never goes under 48 px, and while it's cut off, hovering it shows it whole;
- the **compact status pill** ([status pill](#status-pill-sidebar-glyphs-and-counts): the state's word, its tooltip the activity or the start's step) and the **speed readout** (`gauge` icon and "58 tok/s", "–" until the chat has stats; its hover panel is the [context gauge](#context-gauge)'s);
- the **Work** and **Chat** tabs, in the middle, in a coordinator's chat of a server with [Work cards](#work-cards);
- the automation chip, for a chat an automation started (opens it);
- then, at the row's end: the **model untested** chip, the **Consult agent** chip, the **timers chip**, the **model chip** (the model and the effort in effect: [Reasoning effort](#reasoning-effort-service-tier-and-provider-names)), **Stop** (red square, while the chat works: [Composer and chat pane](#composer-and-chat-pane)), the **gear** (project settings, Ctrl+,; not in an agent's chat) and **•••**.

**Two forms**, chosen by measuring, like the dock's: **roomy** when the title would get at least 48 px with everything in the bar, else **tight**. The measure counts the status pill at its narrowest word ("Idle" in English) and the speed readout at three figures ("120 tok/s"), never what they say now, so a state or a speed changing never flips the form; a wider word than that takes its few pixels from the model chip's name, never from the title's 48 px. The title's own room counts what they show. At the tight form the effort leaves the model chip, the timers chip leaves the bar (the ••• menu takes both), and the automation, model-untested and consult chips show their icon alone (their names stay in their tips and for screen readers); when even that is too little, the speed readout leaves too. Under a real shortage the model chip elides the model's name (never under its dot, chevron and 40 px). The essentials never clip: the gear and ••• stay inside the pane down to the smallest window.

**The ••• menu** (`ellipsis`, tip "More: views, this chat, where it runs"). A 288 px menu under the button, kept 8 px inside the window (right to left too), 32 px rows: an icon, the label, a detail (a count, the effort), a trouble glyph and the shortcut, muted, at the end. Three groups, each with a small uppercase title, a hairline between them (one only between groups that show rows):

| Group | Row | Shows | Does |
|---|---|---|---|
| Views | Pull requests | this chat's tree's open requests as the dock's pill counts them; the pill's trouble glyph, in its colour (red for conflicts or failing checks, yellow for changes requested; the coordinator's always red) | opens the Pull requests view (Ctrl+P → Pull requests) |
| | Artifacts | the pill's count | opens the Artifacts view (Ctrl+P → Artifacts) |
| | Memory | | opens Memory (Ctrl+P → Memory) |
| | Skills | | opens Skills (Ctrl+P → Skills) |
| | Connected tools | how many are on; a glyph red when one can't be reached, yellow when one needs signing in (as the Tools pill); `unplug` without network | opens the project's settings at Network & tools |
| This chat | Mark all work seen | the coordinator's, while a card is new | marks every new card |
| | Ask Operator about this chat | where the server has Operator | [Operator](#operator) with the chat named in the message box |
| | Project settings… | not in an agent's chat | opens project settings (also Ctrl+P → Project settings) |
| | Timers | the count; only at the tight form, when the chat has timers | opens the timers list under ••• |
| | Stop | red; while the chat works (not an ended consult agent). An agent: "Stop"; another chat: "Stop chat and its agents" | `POST /threads/{id}/stop` (with `?tree=1` for another chat) |
| | Mark done | an agent (not a consult agent) that isn't working and isn't done; tip as in [Mark done](#mark-done) | `POST /threads/{id}/done` |
| | End | a consult agent that hasn't ended; tip "End this consult agent now: …" | `POST /threads/{id}/end-consult` |
| Where it runs | on MACHINE / on the server | when the chat runs on a pool machine, or the server chose where it runs among several; its tip "Started here: REASON", or the warning in its place (with a yellow glyph on the row), only when the server chose the place | nothing (a line of information) |
| | the branch | an agent's own branch, in monospace; the coordinator: "plans and delegates · base sb/main" | nothing |

The view rows reach the same views as the dock's pills, and the only ones in a chat's header for Memory, Skills and Connected tools. The rows read the chat's kind from the pane and the views' counts and trouble from the dock, never derived a second time, so a row and its pill always agree; the shortcuts shown are the ones the window binds (`Ui.keys`). Keyboard: the menu takes the focus when it opens, no row lit; ↓ and ↑ move over the rows that do something (one row lit at a time, the pointer's too), Enter runs the lit row, Esc closes; each row is a menu item to a screen reader, its tip its description. The menu closes when a row runs and when another chat opens.

**Android.** The top bar is one row: the drawer (with the inbox's badge), or **Back** in an agent's chat; the title over a **status line**; and the **Chat details** button. The status line is the coordinator's counts ("2 agents working · 1 needs you", from its Overview; with the compact status pill first while it isn't idle), or for any other chat its place (the project, which a tap opens, the agent's role, or a consult agent and whether it ended), the compact [status pill](#status-pill-sidebar-glyphs-and-counts) while it isn't idle (a tap shows the whole activity in a tooltip), the [context gauge](#context-gauge), what runs beside it and its timers chip. The model is not in the top bar: the composer's model chip is its one place (a tap opens the model sheet, whose effort row sets the effort).

The Chat details button carries the coordinator's needs-you count, or a yellow mark when something beside its agents failed, and opens the **chat sheet**, a Material 3 modal bottom sheet: the dock's chips (below), then, only on a server without Work cards, in the coordinator's chat on a phone its Overview's **Needs you** and **Agents**, one line each, empty sections left out (docked beside the chat from `Overview.DOCK_WIDTH_DP`, they don't show here), then a **This chat** card with the menu's rows, minus the shortcuts and the model row: Project settings… (not in an agent's chat), Stop, Mark done and End only while they apply, what runs beside it, in the coordinator's chat **Context, time and tokens** (its status line has no gauge: the row opens the gauge's panel), and where it runs (the machine and the branch, read-only; the machine's row reads **on the server** when the server placed the chat on its own machine and the project has more than one machine, and a second line says "Started here: REASON", or the placement's warning in yellow). A row closes the sheet first, then opens its screen. Each row is one button to a screen reader. The sheet and the timers list close when another chat opens.

<!-- source: Sh1d0w/switchboard:src/ChatPane.qml:114-410; Sh1d0w/switchboard:src/OverflowMenu.qml; Sh1d0w/switchboard:src/ChatDock.qml (the menu's state); Sh1d0w/switchboard:src/StatusPill.qml; Sh1d0w/switchboard:src/ContextGauge.qml; Sh1d0w/switchboard:src/TimersList.qml; Sh1d0w/switchboard:src/Ui.qml (keys); Sh1d0w/switchboard:src/Main.qml:219-240; switchboard-android app/src/main/java/app/switchboard/chat/ChatHeader.kt (the status line, the pill, the gauge, the chat sheet), TimersChip.kt (TimersSheet), Composer.kt (ModelPickerSheet) -->

### The chat dock

A row of pills directly under the chat header, shown whenever a chat is open: one per view of the chat and project, each with its live state. On the desktop a pill opens its view large over the window (not in a side panel; the column beside the coordinator's chat is not one of these views): Pull requests, Artifacts, Memory, Skills (see "The dock's views" below); the pill of the view showing is active. Tools, the last pill, opens a list under itself instead, has no shortcut, and is active while its list shows. It replaces the header's pull-request button (with its badge). Order in the chat's column: header, dock, the uncommitted-work banner, transcript; the header's scroll hairline sits at the dock's bottom edge. The plan's ribbon sits above the composer, not in the dock ("The plan ribbon and the team plan").

**Which pills.** One rule, on every client: the chat is **lean** (the coordinator) when its `kind` is `orchestrator` and it has no `parent_id`.

| Chat | Pills, in order |
|---|---|
| Coordinator (lean) | Pull requests, a divider, Artifacts, Memory, Skills, Tools |
| Agent, plain or any other chat | Pull request, a divider, Artifacts, Memory, Skills, Tools |

The left group is the chat's own work, the right the project's. All of a kind's pills are always there (the row never jumps); an empty one is dimmed, not hidden.

**Pull request(s)**: the requests whose `thread_id` is in the open chat's tree (as the Pull requests view's **This chat**), from `GET /projects/{id}/pulls`.
- One open: the state's icon in its colour (`git-pull-request` green; a draft: `git-pull-request-draft`, and the word "Draft"), "#42" in DemiBold, and one 13 px status glyph, the first that applies: conflict `triangle-alert` red; changes requested `message-square-diff` yellow; checks failing `circle-x` red; checks running `loader` yellow; checks passing `circle-check` green; otherwise none.
- Several open: `git-pull-request`, "2 open" and the worst glyph across them (that order is the severity).
- Lean: `git-pull-request`, "Pull requests", the open count in DemiBold, and `triangle-alert` in red when one of them has a conflict, changes requested or failing checks.
- Trouble elsewhere: when an open request outside the tree has a conflict, changes requested or failing checks and the tree's own open requests have none of those, the pill adds the worst such request's glyph (lean: `triangle-alert` in red) without counting it; a pill that would be dimmed isn't. The tooltip then adds "1 elsewhere needs attention" ("N elsewhere need attention").
- None open, some merged: `git-merge` in magenta, "Merged #44" (one), "2 merged" (several); not dimmed. Only closed: dimmed, `git-pull-request-closed`, "Closed #38" / "2 closed". Nothing in the tree: dimmed "No PR" (lean: "Pull requests"). Desktop, lean: what's merged or closed is done with, so with none open the pill is "Pull requests" (dimmed unless there's trouble elsewhere) (Android keeps the merged and closed forms for now.)
- Tooltip, one line: "3 open pull requests", then what needs a look: "· 1 failing", "· 1 conflict", "· 1 with changes requested". With none open: "No open pull requests", then "· N open elsewhere" when the project has some.
- Unsent review comments (drafts in `GET /threads/{id}/review`; not lean): `message-square-diff` and the count, in yellow, and the pill isn't dimmed; the tooltip adds "· 2 comments not sent".

**Artifacts** (`layers`): "Artifacts" and the count in DemiBold; none: dimmed, no number. Whose: the project's in a chat that sees the whole project (no `parent_id`, and `kind` `orchestrator` or the project's main chat), else the artifacts made in this chat, counted by the server: `GET /projects/{id}/artifacts?limit=1000&chat=<chat id>` and its `X-Total-Count`, read when the chat opens and again when the project's artifacts change (`artifact`, `artifacts_deleted`); not the project's list filtered by `thread_id`, which holds only the newest 1000. An answer is kept to the artifacts whose `thread_id` is the chat's, so a server that doesn't know `chat` can't show the project's as the chat's. The project's count is the list's `X-Total-Count` too (desktop). Tooltip "12 artifacts in this project", or in an agent's chat "3 artifacts from this chat" ("No artifacts from this chat yet"). Android opens the browser on this chat's (`?chat=`), with a **This chat** pill that widens it to the project; the pill's count, the kind counts and the total are the server's for the chat. **Memory** (`book-open`) and **Skills** (`wand-sparkles`): the word only, never dimmed; their tooltips are their names.

**Tools** (`plug`; `unplug` without network), after Skills, in every chat. The connected tools the chat's agents get: the project's servers that are on for it (`GET /projects/{id}/mcp`, the servers with `enabled`: its own and those on everywhere it doesn't switch off; the same in every chat of the project). "Tools" and the count in DemiBold, as Artifacts; none on: dimmed "Tools", no number (never hidden: its list still opens). A 13 px (Android 14 dp) `triangle-alert` after the count, first match: red when one's `status` is `error` (it can't be reached); yellow when one's isn't `connected` (a sign-in to renew, a key refused, not signed in or not checked). Without network (the project's `network` is `none`: no agent gets them then, MCP-009): `unplug`, dimmed, no alert. The colour is never the only sign: the tooltip (long-press on Android) says it and is the pill's accessible name: "2 connected tools"; with one that needs you, "1 of 2 connected tools need attention" (the list says which); with none on, "No connected tools in this project"; without network (first), "Connected tools are off: no network access". A click (a tap) opens a list under the pill, not a view: a line "Every chat, agent and automation in this project may use these, with your sign-in." (without network: "Off: this project has no network access, so its agents get none of these.", yellow; with none on: "None are on for this project. Turn some on, or add the project's own, in its settings."), then a row per server: `globe` (on everywhere) or `folder` (the project's own), its name, the host and "14 allowed · 7 ask · 2 off" muted, and its state as in Settings (Connected, Sign in again or Key refused, Can't be reached, Not signed in or Not checked); then **Choose in project settings**, which opens the project's settings at Network & tools (and closes the list). Desktop: the pill is a button to the keyboard and to screen readers (Tab reaches it, Enter or Space opens the list); it has no shortcut; it is active (the dock's active look) while its list shows, and its tooltip hides then (its accessible name stays); the list is 380 px wide, 6 px under the pill and kept inside the window, and closes on a second click on the pill, Esc, a press outside it or another chat opening. Android: no active look; the list closes on a tap outside, Back, or another chat opening. Until the first answer the pill is as with none on. Read when the project opens, and again on that project's `project_mcp` and `project` (its network), on `mcp_servers`, on a sign-in that ran out (`mcp_auth`; the desktop hears it as the `mcp_servers` list changing) and when the server comes back after being unreachable. Never on every `inbox_resolved`. A burst of these is one read (they're collected for a moment: 40 ms desktop, 150 ms Android), and only the newest request's answer counts: an older one, or one for a project no longer open, is dropped. Another project opening empties the pill at once, before its own answer. A read that fails keeps what that project showed. Names are plain text.

**Look** (desktop). 26 px pills, 10 px side padding, 6 px between their parts and between pills; corner radius min(13, max(theme radius, 4)); 1 px border; a 14 px icon, 12 px label, numbers DemiBold, +/− monospace 11 px; a 1 × 14 px divider in the line colour. The row's left edge is the header's (24 px, 52 with the sidebar hidden). States: rest (surface fill, line border, text ink, numbers strong); hover (selection fill, strong ink); active, its view showing (Tools: its list) (the accent's soft fill, the accent at 0.55 for the border, accent ink, made darker on a light theme until it reads); dimmed (no fill, muted ink). Status tints stay in every state; on a light theme (background lightness above 0.5) they are drawn a shade darker. Each pill's [tooltip](#tooltips-and-help-notes) is its accessible name. No animation on a chat switch; a pill widens smoothly when its numbers arrive.

**In the header** (desktop). The dock sits in the chat header's own row (CHAT-020) at one fixed form: the pull-request pill (its icon, the number or count and the glyph) and Artifacts (its icon and count), flat, their words in the tooltips. Memory, Skills and Tools are not in the row: the header's ••• menu has them, with their counts and trouble, and so does Ctrl+P. Right to left the row is mirrored.

**The dock's views (desktop).** Each pill but Tools (or its row in Ctrl+P; Tools has no view) opens its view over the window, modal: 640 px wide for Pull requests, Memory and Skills, 960 for the Artifacts list alone, and the window less 48 px, at most 1600 wide, with a request, a branch or an artifact open. The first three are as tall as their content, up to 720 px or the window less 48 px, with a header (title, a count, close button) over it; past that the content scrolls. Picking the view showing again (its pill, or its row in Ctrl+P) closes it; another view switches to that one, unless an edit holds it (an unsaved artifact edit, a skill being edited or saved: the toast "Save or cancel the edit first."); nothing changes under another dialog, over the Dashboard or with no chat open. An artifact opened from a link or the browser takes the place of the view that shows (it stacks over Skills only while a skill is edited). Opening a chat from Pull requests closes the view. A click on an artifact whose answer arrives after the Artifacts view hid doesn't bring the view back. Esc and a click outside close the view on top only (a memory file over Memory, a skill file over Skills), and a click on a view never reaches what lies under it (the browser's rows over the Artifacts view included). Memory and Skills open their files over the view; Skills stays open while a skill is edited or saved. In a lean chat a file:line chip's reveal is dropped; elsewhere the chip opens the repository's request on that line. No resizable panel, no Ctrl+B. (Android keeps its screens.)

**Android** (Material 3): the dock is the chat sheet's first part (CHAT-020): 32 dp chips with an 8 dp corner on `surface2`, 16 dp icons and 14 dp glyphs, `labelMedium` text, touch targets 48 dp tall, `Role.Button` and the tooltip's text as the content description. The same chips, order, states and lean rule, each at its full form, wrapping onto a second line when the sheet's width runs out; a tap closes the sheet and opens the existing screen (Pull requests, the Artifacts browser, Memory, Skills), Tools its list under the chip (a `DropdownMenu`); the tooltip is a long-press. No `SERVER_API` change.

<!-- source: Sh1d0w/switchboard:src/ChatDock.qml, Sh1d0w/switchboard:src/DockChip.qml, Sh1d0w/switchboard:src/ConnectedToolsChip.qml, Sh1d0w/switchboard:src/ModalFrame.qml, Sh1d0w/switchboard:src/ArtifactViewer.qml, Sh1d0w/switchboard:src/Main.qml (inspect, openView, lean), Sh1d0w/switchboard:src/ChatPane.qml (dock) -->

### The coordinator's Overview panel

Only on a server without [Work cards](#work-cards); one that has them shows the project's work there. A static panel at the right of a project's coordinator chat (a top-level `orchestrator` chat, the same test as the dock's lean rule; one made through the API gets it too, for its own tree). It is not one of the dock's views and has no control that hides it. Agents' chats, consult agents, plain chats and the Dashboard don't have it. It needs no server change: every figure comes from lists the app already keeps.

**Scopes.** Agents and Pull requests are the coordinator's tree (every chat under it, at any depth), so the panel's request count is the dock's pull-request pill's. Needs you and Artifacts are the project's: Needs you includes items with no chat (a connected tool's sign-in, an automation's notice), and the dock's Artifacts pill counts the project's in a coordinator.

**Header.** "Overview", then the counts: "1 needs you" / "N need you" (the project's items), "N working" (agents working or starting) with the working lamp, "N queued" (agents with messages waiting to run) with a clock; none of them: "All quiet".

**Sections**, in this order, one scroll for the whole panel. Each: a hairline, a tinted tile with the section's icon, its title, a badge with its count (hidden when empty), and a link at the end. Empty, a section shows one quiet line instead of rows and no badge or link.

| Section | Rows | Order | Shown | Badge | Link |
|---|---|---|---|---|---|
| Needs you | the project's inbox items: a kind icon (question, approval, sign-in, automation), the item in one line (the Dashboard's words: a question's first line, "Approval · push sb/x", "Tracker needs you to sign in again"), whose it is ("Coordinator", the agent's title, "Connected tools", "Automations") and its age, a pill with what answering takes (Answer, Review, Sign in, Open) | newest first | 3 | all items | **All**: Needs you |
| Agents | the tree's agents and its pending spawns (an agent the limit refused: "waiting · 3m", not clickable): the state glyph, the title, the plan's current step (else what it's doing, "Waiting for you", the start's step, "N messages waiting", "last message 12m ago"), the state word, the plan's done/total with a small meter | by state: needs you, working or starting, queued, waiting for a slot, error, stopped, idle, done; within a state the latest change first, then by id (`t:<chat id>`, `w:<spawn id>`) | 5, then **Show all** / **Show fewer** | all rows | **Show all** |
| Pull requests | the tree's open requests: the state icon (open or draft), the title, `repo #n`, one status glyph and its word, Draft | worst first (conflicts, changes requested, checks failing, running, passing, none), then the highest number | 3 | all open in the tree | **All**: Pull requests (this chat); how many are open elsewhere in the project is in its tooltip (desktop) or a line under the rows (Android) |
| Artifacts | the project's artifacts: the kind's icon, the title, the version (from 2) and the age | changed last first | 10 | the project's total | **All N**: the Artifacts browser |

An agent that is archived, or under an archived agent, shows only while it works, needs you or has messages waiting (the sidebar's rule). Rows are kept by id: a `todo_update` changes a step and a meter in place, `pr_status` re-sorts the requests, a new `artifact` comes first, and a row that stays is never remade.

**Clicks.** A Needs you row opens Needs you at that item: scrolled into view and marked for a moment; it's answered there as everywhere (approvals keep their staged diff; no one-click approve in the panel). An agent row opens its chat. A request row opens the request's preview in the app (`pull_preview`; the browser without it), as one on the Dashboard does; its chat button opens the agent's chat. An artifact row opens it in the Artifacts view.

**Desktop.** The panel is the third column of the window's row, after the chat, on the sidebar's colour with a 1 px rule on the chat's side; under a view over the window it's dimmed and disabled with the rest. Width `clamp(264, chat area − 808, 320)` px (808 keeps the transcript's 760 px column whole when it can; the chat area is the window less the sidebar). The chat is never narrower than 636 px (the narrowest it gets without the panel: a 900 px window with the sidebar): when the chat area less 264 would go under 636 (a window under 1164 px with the sidebar open), the projects sidebar tucks away by itself, drawn as its hide button hides it but with the saved preference untouched, and comes back when there is room or a chat without the panel opens. While tucked, its button opens it over the chat's left edge (264 px, with a shadow), closed by picking anything in it, Esc, a click outside or the button again. Under 744 px (a tiling window manager can go below the 900 px minimum) the panel isn't shown. The default window is 1400 px wide. With the focus in the panel, Esc gives it back to the composer. In the panel Up and Down move row by row across the sections, the header links included, Home and End to the first and last, Enter or Space does the row's click, Right on a request moves to its chat button; the focused row scrolls into view; Tab leaves. Rows are buttons for a screen reader (their title and state in words); each section is a list with its title and count. Right to left the panel sits at the left, mirrored.

**Android.** From 840 dp of width the panel is docked at the chat's right, 340 dp wide, with a 1 dp rule; narrower, the chat's top bar has an **Overview** button (the `panel-right` icon) with the project's needs-you count as its badge, which opens the panel as a bottom sheet; the sheet closes before a row opens what it leads to. The same sections, order, caps, words and clicks; rows are at least 56 dp (artifacts 48 dp), every target 48 dp; a request's chat button is always shown (no hover). No `SERVER_API` change.

<!-- source: Sh1d0w/switchboard:src/OverviewPanel.qml, Sh1d0w/switchboard:src/GlanceSection.qml, Sh1d0w/switchboard:src/GlanceRow.qml, Sh1d0w/switchboard:src/Main.qml (panelShown, panelWidth, sidebarYields, sidebarPeek), Sh1d0w/switchboard:src/InboxPopup.qml (openAt); Sh1d0w/switchboard-android:app/src/main/java/app/switchboard/chat/OverviewModel.kt, OverviewPanel.kt -->

### Work cards

- **The gate:** additive, no level. Only when `/whoami` says `"work": true`. Then a project's page has two tabs, **Work** and **Chat**, and the Overview panel is gone. Without it, no tabs and the panel as above.
- **The tab:** the one last picked in that project, kept on the device (`project/<id>/tab`); Work the first time. While the user hasn't picked, a project whose cards are read and empty shows Chat, and stays there as work comes. Always Chat: a chat asked for by itself, a draft link, a share, the timers. A dot on Work while a card is new.
- **Reading:** `GET /projects/{id}/work?chat=<coordinator>` when the page opens, on a `work` event (one read at a time, 150 ms after it while the Work tab or a card shows, 1.5 s beside the chat, not at all while neither shows), on `inbox_resolved` (the same) and after a reconnect. Rows are kept by id.
- **Whose work:** the coordinator's agents and, in the main coordinator's list, the project's plain chats. Both are cards of kind `agent`: treat them alike.
- **The list:** the five groups under their names, empty ones left out, Earlier folded. New results has seen cards too, those with an open request (`new` false: no dot, and the muted glyph of Earlier). A row: the state's glyph, the title, a dot when new, the outcome (Working: the step; needing you: what it asks), and one fact: "2 of 4", "2 requests" or its age. Items no card has (the coordinator's own, a tool's sign-in) are rows of Needs you, pending spawns rows of Working.
- **Beside the chat** the same rows, slim: what needs the user is there as its question, answered in place as in Needs you (an approval opens Needs you at that item), and a last line says what runs beside the agents ("Docker runs in 2 chats").
- **One card:** the outcome and the state, the question, the requests, who checked it, the proof (one picture large and whole, never cropped, the others picked by caption; a click or tap opens the app's viewer), the report, the artifacts, "New since 09:40" (`news` after `seen`, as they were when the card was opened; "Latest" when nothing is new), and **Open chat**. It stands beside the list where there's room (desktop: a page of 800 px; Android: 840 dp), else in its place, with a way back. Beside the list the first card shows by itself. Who did it is named in words ("Anthropic · Opus 5.5"), never by its `model_id`, and so are the ids inside the outcome, `error`, the step, the news and (desktop) the checks' `detail`: `pv_` and 10 hex digits, then perhaps `/` and the model; in an outcome the `_` is gone and "…" may cut it anywhere (without its `_`, take 4 to 9 hex digits before the "…", one of them a number, for a cut id: "pvc…" is a word). The report and the questions stay as written. The chat page names models the same way in its errors, its warning and waiting lines, the plan, an agent card's step, the live step's caption, toasts, a refused Mark done, "can't start its agent" and why a consult ended or had no handover; the agent's messages, a command it runs and the user's answers stay as written.
- **One card, from the Dashboard:** it opens over the Dashboard, at every width, and the open project stays as it was. It is read with `GET /projects/{id}/work?chat=` of its own project (`project_id` and `chat` of the Dashboard's row), again 150 ms after that project's `work` event, and marked seen as below. Back returns to the Dashboard as it was left. An agent with no card opens its chat. What it leads to closes back to the card: its artifact (on the desktop its request too) makes its project the open one underneath.
- **Ready to merge:** each `ready` request has **Review and merge**, which opens the request's preview. It never merges by itself. A device that isn't an Owner's opens the request's URL.
- **Seen:** opening a card posts its `through`, and leaving it the newer `through` of what came meanwhile; **Mark all seen** posts every new card's. A card that shows by itself, the list and the column beside the chat mark nothing. An opened card stays in its group until another opens. Neither rings nor notifies: Needs you does that already.
- **After an answer** presses on the list do nothing for 0.7 s: another row comes under the pointer or the finger.

<!-- source: internal/core/work.go, internal/api/work.go, Sh1d0w/switchboard:src/WorkPage.qml, WorkList.qml, WorkRow.qml, WorkDetail.qml, DashPiece.qml, ProjectTabs.qml, Main.qml (projectTab); Sh1d0w/switchboard-android:app/src/main/java/app/switchboard/chat/WorkScreen.kt, WorkModel.kt, core/src/main/java/app/switchboard/core/store/Switchboard.kt (shownTab) -->

### Every project's work, and archived chats

Both are additive, with no level. The Dashboard uses the first; no released app uses the second yet.

- **The Dashboard in one call:** only when `/whoami` says `"work_all": true`, `GET /work` ([its shape](rest-api.md#every-project-at-once)). On a `work` event read `?project=` again for that project alone, and put it back in the [order the server uses](rest-api.md#every-project-at-once); on `auth_confirmation`, `mcp_auth`, `resource_notice` and `inbox_resolved`, and after a reconnect, read all of it. Count an approval down from `now`, not from the device's clock.
- **Without `work_all`** put the same rows together from the chats, the inbox, the automations and the requests, in the same order. The needs-you counts come from the inbox either way.
- **Machine notices** (`resource_notice` with a `cause` other than `token`) are shown with their machine, not on the Dashboard, in Needs you or in the counts.
- **What isn't in it:** machines that are offline, backups and updates keep their own routes. Show the server's card only while `server` has something.
- **Archived chats:** only when `/whoami` says `"archived": true`, `GET /archived`, patched by id from `archived_holds`. Select all takes only `clear` chats. Delete with one `archive/delete` per project; send `discard_work` only after the user confirmed losing what the chosen chats hold.
- **Telling what stayed:** by `code`, not by the words of `reason`.

<!-- source: internal/core/worksummary.go, internal/core/archived.go, internal/api/work.go, internal/api/archived.go -->

### A chat's branch, and the Memory panel

**What a chat committed that no request shows** is a row per repository under the Pull requests list, "On this chat's branch", from `GET /threads/{id}/changes`: one entry per repository, `{repo, branch, base, head, commits, files, truncated, error}`, each file `{path, added, removed, patch}` (`added` and `removed` are -1 for a binary file). Not in a lean chat, which has no branch.

- A row shows for a repository with files whose `head` is no request's `head_sha` of this chat, and for one with an `error` other than "Nothing committed yet." and no request. While the branch is read again a repository with a request has no row (its head may be the older one).
- The row: the repository and "2 commits · 3 files · +42 −7" (binary files add no lines), or the error. It opens the branch in the request's place: "Changes on this chat's branch", "repo · base ← branch · N commits", the files and their diffs, with line comments.
- Selecting a file shows its patch line by line: `+` lines green, `-` lines red, `@` lines accent, all monospace plain text. A file with no patch: "No text changes: a binary file or a mode change." `truncated`: "The diff is long; it was cut short here."
- The file list and the patch view are the same pieces as a request's Changes and the approval card's staged diff (`ChangedFileList.qml`, `DiffView.qml`); the card takes no review comments.
- It's read when the list, the branch or a request's Changes shows, when a turn ends meanwhile (the status leaves `running`/`starting`), when a request's head moves and on **Refresh**; one request at a time per chat. A failed read keeps what was read before.

**Memory** is the project's markdown files: the user's rules (in every agent's instructions), facts, notes, the work log and the archive.

- The list (`GET /projects/{id}/memory`) is ordered `RULES.md`, `MEMORY.md`, other files and notes by name, `work/` newest first, `archive/`; each kind has its icon (shield-check, book-open, file-text, history, archive), `RULES.md` in the accent colour. The lede: "Every agent follows RULES.md. Facts, notes and past work come up when a message is about them. Ask an agent to "remember …" or edit here."
- **Search memory** queries `GET /projects/{id}/memory-search?q=` 250 ms after typing stops; each hit shows "path · heading" and up to 3 lines of text, and a tap opens the file. "Nothing found" when a search returns nothing.
- A file opens rendered as markdown (through the usual link rules). **Edit** / **Save** (Ctrl+S) with `PUT` `{content}`; **Delete** asks once more, and isn't offered for `RULES.md` or `MEMORY.md` (the server refuses it). **New note** asks for a file name, which must look like `notes/testing.md` (letters, digits, `.`, `_`, `/`, `-`, ending in `.md`, no `..`).
- On `memory_write`, the list (and any search) reloads unless the user is editing. Opening another project resets the view.

<!-- source: internal/core/changes.go:14-38; Sh1d0w/switchboard:src/BranchChanges.qml; Sh1d0w/switchboard:src/BranchDetail.qml; Sh1d0w/switchboard:src/PullsPanel.qml; Sh1d0w/switchboard:src/MemoryView.qml:1-288 -->

### The Dashboard's feed

The feed is a column beside the Dashboard's cards (on the desktop cards to feed 3:2), under them where there's no room, and goes when it's empty: **Feed** with the number of new items, and **Mark all read** and **Unread only** in its menu. An unread urgent alert is a row of its project's card and not here.

- **The gate:** the feed is additive and the level wasn't raised. Show the card only when `/whoami` says `"feed": true`; a server that doesn't (an older one) gets no `GET /feed` at all and no card: one line at the page's foot says "The feed needs a newer server. Update in Settings › Server" and opens that page (only once `/whoami` has answered, never before). The desktop keeps it as `Backend::feedSupported`, Android as `WhoAmI.feed`.
- **The page:** `GET /feed?project=<scope>` (`""` for every project; `limit=50`). `next` is passed back as `before`; the card loads one page and offers older items at its foot.
- **Groups, in this order:** *Needs a look* (unread alerts, `open_alerts` of them), *Pinned*, then one group per day ("Today", "Yesterday", then "Wed 9 Dec"), each with a label, a hairline and its count. Within a group: unread first, then read; newest first.
- **An item:** a 3 px rail in its kind's colour while unread (digest accent, list cyan, reminder amber, alert red), a 24 px tinted icon tile, the title (plain text, one line, elided; an alert shows its severity as a small pill), the source and time, the markdown body (the app's own renderer: tables scroll sideways), then labels, an optional artifact or link (opens on a click through `Backend::openLink`, never on its own) and, on hover, pin / mark read / dismiss. The body is the app's rendered markdown at the card's size; it is selectable, and the item is not one big button.
- **Read items** collapse to one line (title, source, time); unread ones keep their body, so 20+ items stay tidy. A reminder shows its due time ("Due today · 17:00"), red once it's late; an alert's tile and wash are red whatever the theme.
- **Actions:** pin and read are one `PATCH` each; dismiss is a `PATCH` with `dismissed: true` and a toast with **Undo** (`dismissed: false`). **Mark all read** is `POST /feed/read-all` for the scope. All of them patch the page in place.
- **Live:** a `feed` event patches the item by id (upsert, or remove when dismissed), so a post from an agent appears without a reload; `read_all` reloads the first page. A reconnect reloads rather than replays.
- **Scope:** every project's items, the source line naming each project.
- **Operator's items:** an item with `"from": "operator"` was posted by [Operator](operator.md), its source "Operator" and no chat. It never has `artifact` or `url`, and the server refuses any link in its title and body (URLs, markdown links and images, HTML tags, email addresses, domain names), so it is shown as any other item; an app that reads `from` may give its source line Operator's icon. A server or an item without `from` is an agent's.

<!-- source: internal/api/feed.go, internal/store/feed.go, internal/core/feed.go (OperatorFeedPost), Sh1d0w/switchboard:src/DashboardPage.qml, Sh1d0w/switchboard:src/backend.cpp (feed) -->

### Usage page

Settings → Usage draws one answer of `GET /usage/report?days=` (1, today, at first), without the `provider` and `model` filters: the page needs what's filtered out too, so it filters `rows`, `today` and `previous.rows` itself. It reads again every minute while it shows; an older answer never replaces a newer one's.

- **Names.** An account is a provider; one that was removed reads "Removed account". Models are grouped across accounts by their short name ("Model picker", above). Operator's rows are a project of their own, **Operator**.
- **Colours.** Accounts take the chart colours in order of their tokens in the whole period, filters aside, so a filter never recolours them. The chart colours are the theme's own, leaving out any too like an earlier one; once they run out, the other accounts share grey.
- **Period.** 1 year needs the report: on a server without it, fall back to 30 days. Label buckets from `local`, and count down from the answer's `now` plus the time since it arrived, not from the device's clock. Compare with `previous` only when `complete`, and when it has tokens: under 1% either way is "About the same as".
- **Costs.** Sum `cost`. Subscription use with no cost reads "Plan" in a row and "None, covered by the plan" as the total ("Plan" where there's no room); an API account's without prices reads "—".
- **Filters.** Several accounts and several models may be picked; pressing a row in **By account** or **By model** adds or removes it. While filtered, each of those two lists ignores its own filter (so the others can be added), the chart draws the total faintly behind, and a line says the share of all tokens shown. When what's shown cost nothing, the chart draws tokens in place of API cost, which comes back with the filter gone.
- **Plan limits.** One card per entry of `plans`, for the accounts shown; the model filter doesn't change it. Draw the windows the entry has:
  - `resets_at` ahead: the percentage, the reset and how long until it. The mark on the bar is the time passed, `1 - (resets_at - now) / length`. From 80% the warning colour; at 100% or `limited` the error one, and with `limited` a line saying chats on this plan move to their project's fallback model, or wait if it has none.
  - `resets_at` passed: no percentage. "Reset at …", and that a new reading comes with the next request. The card then says "Last reading … ago" instead of "Reported by Anthropic, … ago".
  - `read_at` 0: "No reading yet", with `tokens_5h` and `tokens_7d` as Switchboard's own count.
  - Never work a percentage out from token counts.

<!-- source: internal/core/usagereport.go; Sh1d0w/switchboard:src/UsagePane.qml, src/usage.js; switchboard-android feature/settings/…/UsageModel.kt, UsageSection.kt -->

### The server's log

The server's own recent log, for a viewer in Settings → Server (planned in both apps) and for Operator. Every line is masked and scrubbed by the server before it is kept, so an app shows it as it comes, as plain text (never rendered as markdown, never with links made clickable).

- **The gate:** ask only when `/whoami` says `"log": true`; otherwise the viewer says "The server's log needs a newer server". No API level marks it.
- **The page:** `GET /log?lines=300` answers `{"lines": [{"seq", "ts", "text"}], "more"}`, oldest first: show it in a monospace list, newest at the bottom, each line with its time (`ts`, Unix ms, in the user's zone). `more` true: offer older lines at the top, `GET /log?lines=300&before=<the first line's seq>`. `lines` is at most 2000.
- **Filter:** a field sends `grep=<text>` (any case, plain text), from the newest again; clearing it reloads.
- **Fresh lines:** no event carries them: **Refresh** asks for the newest page again. A newest `seq` lower than the last one shown means the server restarted: start over from that page.

<!-- source: internal/api/log.go, internal/logring/logring.go, internal/api/update.go (info) -->

### Operator

The assistant built into the server has a contract of its own: [Operator](operator.md) (its gate, routes, stream, objects, events and rendering rules). In short:

- **The gate:** show the **Operator** entry only when `/whoami` says `"operator": true` (no API level marks it); never call an `/operator` route otherwise.
- **Its own stream:** `GET /operator/stream`, opened only while the page is open or its badge must stay current. Nothing of Operator comes on `/stream`, `/threads` or `/inbox`.
- **Its text:** rendered with no external links: only `switchboard:` deep links are buttons.
- **Ask Operator about this chat:** with `"operator_global": true`, open its one conversation and put the chat's name in the message box, after what is there: "About “Fix login” in Portal: ". Never send it. Without it, make a conversation with the project as `scope` and the `chat`.
- **Keys (desktop):** **Ctrl+O** opens Operator.

<!-- source: internal/api/operator.go, docs/site/reference/operator.md -->

### Skills and the `/` picker

A project has **skills**: named instructions an agent loads when a task matches one, or that the user runs by starting a message with `/name`. Built-in (system) skills ship with Switchboard and are read-only; a project skill of the same name replaces one (the built-in is then `shadowed`).

| Call | Meaning |
|---|---|
| `GET /projects/{id}/skills` | Skills in effect: `{name, description, arguments, source (system, project), overrides, shadowed, updated_by, updated, version, files, origin}`, without instructions. `files` (omitted when none): the skill's files besides `SKILL.md`, `{path, size, exec, text}` (`exec`: a script; `text`: readable as UTF-8 text). `origin` (omitted when none): where an import came from, `github.com/<owner>/<repo>/<dir>@<40-hex commit>` |
| `GET /projects/{id}/skills/{name}?source=` | One skill with its `body` |
| `PUT /projects/{id}/skills/{name}` | `{description, arguments, body, base_version}` or `{content}` (the whole `SKILL.md`, kept as written) → `{ok, created}`. The skill's other files stay. `base_version` is the `version` the edit started from (`""` for a new skill); a skill changed meanwhile answers 409 "/name was changed meanwhile; reload it and apply your edit again". A skill containing a secret's value is refused. |
| `DELETE /projects/{id}/skills/{name}` | Deletes the project's skill and its files (a built-in it replaced comes back) |
| `GET /projects/{id}/skills/{name}/files/{path}` | One file's bytes (`application/octet-stream`, `X-Skill-File-Exec: 1` for a script). Path segments are URL-escaped one by one |
| `PUT /projects/{id}/skills/{name}/files/{path}[?exec=1]` | Adds or replaces one file (raw body, 4 MB at most) → `{ok, version}`. Text files are checked like `SKILL.md` (no hidden or control characters, no secret's value) |
| `DELETE /projects/{id}/skills/{name}/files/{path}` | Removes one file |
| `POST /projects/{id}/skill-imports` | `{url}`: a GitHub link to a skill's folder, its `SKILL.md`, or a repository holding one skill → `201` with the fetched import: `{id, name, description, arguments, body, raw, origin, url, files, skipped, size, scripts, exists, overrides, findings, findings_more}` (`findings`: the automatic checks, at most 40 listed, each flagged file's first before any second; `findings_more`: how many more were found, left out when 0, shown as "…and N more, not listed here: open the files to read them." and counted in the title; `[{file, line, kind, text, why}]`, `kind` one of `injection`, `hidden`, `download-run`, `obfuscated`, `credentials`, `system`, `network`, `binary`; `line` 0 or left out for a whole file; an agent's import also has `thread`, `read`, `proposed`, `review`, `changed`, `removed`) (`raw`, omitted when the fields say it all: the whole `SKILL.md` when it holds more, such as other keys; show it instead of `body`) (`url`: the folder at the commit; `skipped`: hidden files left out; `exists`: replaces the project's skill; `overrides`: replaces a built-in). `400` with a readable error (not a skill, several skills: "link one of their folders: …", too big, a link or submodule, a refused file, GitHub's rate limit) |
| `GET /projects/{id}/skill-imports/{import}` | The same import again; `GET …/{import}/files/{path}` one of its files |
| `POST /projects/{id}/skill-imports/{import}/install` | Installs it (replacing the project's skill of that name) → `{ok, name, version}`; the import is gone afterwards. An agent's import (`thread` set) is refused here (`400`): it installs only by approving its card |
| `DELETE /projects/{id}/skill-imports/{import}` | Drops it (`204`). Imports not installed go after 7 days |

**Running a skill.** A message that starts with `/name` (lower-case letters, digits and `-`, 40 at most) of a skill in effect runs it: the server gives the agent a note, the message and the skill's instructions, and the `user_message` event carries `skill`. The transcript keeps the message as typed, and its bubble shows a small accent "skill name" chip above the text. An unknown `/word` is sent as an ordinary message.

**The picker** (above the composer):

- Shown while the whole composer text is `/` followed by lower-case letters, digits or `-` (no space yet), the composer has focus, Esc hasn't closed it for this text, and no send is waiting for uploads. It loads the project's skills (hiding shadowed ones, and any named like an action) each time it opens, when the project changes, and on `skill_saved` / `skill_deleted`.
- Two sections, in this order, each under a heading drawn above its first row (a muted icon, the word, a hairline): **Actions** (icon `zap`), the built-in actions below, then **Skills** (icon `wand-sparkles`). A section with no match has no heading. The headings aren't rows: the keys and the highlight skip them.
- Filtering by the typed word: names that start with it first, then names containing it, then (from 2 characters, skills only) skills whose description contains it. Actions match by name only, so an action never comes before the skill whose name is being typed (`/re` highlights `/release`). A skill named exactly what's typed is highlighted first (`/comp` with a skill `comp` highlights it, not `/compact`); Enter acts on the highlighted row.
- **↑/↓** move across both sections (wrapping). **Tab** completes the highlighted skill to `/name` plus a space, an action to `/name` (no space). **Enter** on a skill completes it too, except that Enter sends the message as usual when nothing matches, when the highlighted name is exactly the typed word, or when the highlighted skill matched only by its description. **Enter** on an action completes it while the text isn't `/name` yet, and runs it once it is. **Shift+Enter** is a new line. **Esc** closes the list for the text as it is (and nothing else: the app's other Esc actions wait); any edit may open it again.
- Each skill row: an icon (project or built-in), `/name` with the typed part in the accent colour, the arguments hint in italics, a "project" or "project · replaces built-in" chip, and the description. Each action row: its icon, `/name` and its description. Hover highlights; a tap completes a skill and runs an action.
- Empty states: "This project has no skills yet. Add them in the Skills panel (Ctrl+P → Skills)." under the actions when the project has no skills and nothing is typed, or "No action or skill "/word": sent like this, it's an ordinary message."
- While the message starts with a known `/name` followed by a space and the list is closed, a pill above the composer says "Runs the skill /name · description"; while the message is exactly an action, "Runs the action /name · description".

**The `/` picker: actions.** Built in, the same in every project, never sent as a message (no `user_message`):

| Action | Icon | Description | Call |
|---|---|---|---|
| `/compact` | `fold-vertical` | "Summarise the conversation so far to free the agent's context" | `POST /threads/{id}/compact` |
| `/clear` | `eraser` | "Start the agent afresh: only its instructions and memory. The transcript stays" | `POST /threads/{id}/clear` |

- A message whose whole text (trimmed) is `/compact` or `/clear` runs the action when sent (Enter or the send button), whether or not the list is open; the composer empties. Attachments waiting in the composer stay. Anything after the name makes it an ordinary message.
- `/clear` asks first, with no dialog: the first run arms it. Armed, its row's description reads "Press Enter again (or click) to clear the agent's context" in the warning colour (the icon tile too), and with the list closed the pill reads "Press Enter again to clear the agent's context · Esc cancels" in the warning colour. The second Enter or tap clears. Esc, or any edit that changes the text from `/clear`, disarms it.
- The answer is `202 {"after_turn": bool}`. A toast: `/compact` "Compacting the context…", or "The context is compacted when the agent's current turn ends" when `after_turn`; `/clear` with `after_turn`: "The context is cleared when the agent's current turn ends" (else no toast: the line shows). An error (`409` "Nothing to compact yet: the agent has no conversation.", "Nothing to compact: the context was just cleared.") is shown as a toast with the server's text. With no chat open, nothing is sent and the toast says "Open a chat first: /name acts on the open chat".
- `/compact` then shows as a turn: `run_started` / `run_finished` with `compact: true`, the summary as `assistant_text`, and `context_compacted` (folded as in "The compaction line"). `/clear` shows the `context_cleared` line when it happened, with the transcript above it gone from the view; the plan ribbon empties with the `todo_update` (`items: []`) just before it, and the context gauge drops with the `chat_stats` that follows.

**Starting a message with a skill** (the Skills tab's **Use in the chat**, or **Ask the agent** for the bootstrap script in project settings): the text `/name ` is put before what the user had already written (a `/word` already at the start gives way), with the cursor at the end. **Ask the agent** sends it to the project's main chat, opening it first if an agent (or nothing) is open. Nothing is added while a send waits for uploads.

**Skill approval card.** An agent changes skills only with the user's approval: an `approval` with `action` `skill_save`, `skill_import` or `skill_delete`. All three use the one card (the icon `wand-sparkles`, `download` or `trash-2`).

- `skill_save` events carry `{name, description, arguments, body, exists, overrides, files, scripts, reason, findings}`, `files` as `{path, size, exec, text, removed}`; the inbox item's body carries `files` as a JSON string `{path: content}` (`""` removes it), `exec` as `{path: true}`, `findings` as a JSON string of the list and `findings_more` as a number in a string. The card shows the findings as for an import (the automatic checks on its instructions and the files it adds). A text file's row opens its content.
- `skill_import` events carry the import (as from `GET …/skill-imports/{import}`) plus `import_id` and `reason`; the inbox item's body only `{name, import_id, origin, reason}`, so the card fetches the import for the rest **from the inbox item's own project** (`project_id`: the inbox spans projects), only while it's pending (an event always has `files`, `[]` for a skill that is only a `SKILL.md`: an event card never fetches). Until it has loaded, "Loading what it would install…" (an error: "Couldn't load what it would install: …" with **Retry**) and **Install skill** stays off. Title "The agent wants to install a skill from GitHub" ("…to replace a skill with one from GitHub" when `exists`), the origin as a link chip (`owner/repo/dir @ 7-hex`, then " · adapted by the agent" when `changed` or `removed` has anything), "Why: …", **the agent's review** in its own box headed with the `bot` icon and "The agent's review (its own words)", then **the findings** (below), the scripts warning, the instructions, and the file list (rows of `changed` paths get a "changed by the agent" chip; `removed` paths are listed struck through with "removed"), the button **Install skill**; resolved: "Installed".
- **Findings** (the import page and the card): a `shield` icon and "Automatic checks found N things to look at (patterns: a match can be harmless)", then a row per finding: `file:line` in monospace, the `why` in the warning colour, the matched `text` in muted monospace under it; a row opens its file (not for `binary`). None: `shield-check` and "Automatic checks found nothing. They look for known patterns (hidden instructions, scripts that download and run code or reach for credentials), so read it anyway." Never word a clean result as safe.
- Once answered, file rows and findings no longer open (the copy they'd open is gone).
- `skill_delete` events carry `{name, description, files (a count), restores (a built-in comes back), reason}`; the inbox body `{name, base, reason, description, files, restores}` as strings (`files` a number in text, `restores` `"1"` or empty). "The agent wants to delete a skill", "Its N files go too." and "The built-in skill of that name comes back." or "Git on the server keeps its history.", no instructions box, **Delete skill**; resolved: "Deleted". Approving deletes nothing if the skill changed after the agent asked.
- A `reason` shows as "Why: …". When the skill has or adds scripts, a warning box: "It has scripts. Agents can run them in their containers when the skill says to; read them first."
- The file list: a folder icon and "N files · size · M scripts", then a row per file (an icon by kind: `square-terminal` script, `database` binary, `file-text` .md/.txt, `file-code` other; the path in monospace, middle-elided; a "script", "data" or "removed" chip; the size), 8 rows then "Show all N". A text file opens in a read-only viewer with a Copy button.

For `skill_save`: The card says "The agent wants to add a skill", "…to change a skill" or "…to replace a built-in skill", then shows the name chip, the description, "Arguments: …", and the instructions in monospace, folded to 168 px with **Read all** / **Fold** when longer. While pending: **Save skill** (`approve`), enabled only once all of the instructions have been shown (opened with **Read all** at least once, or short enough to fit), and **Decline** (`deny`); the hint reads "Read it all first (Read all): agents follow skills like your own instructions." until then. Resolved: "Saved", "Declined" or "Answered". In **Needs you**, the same card replaces the plain approval text and buttons. After an approved save the chat shows "Skill added: /name" or "Skill updated: /name"; after a delete, "Skill deleted: /name" (`skill_deleted`, which now carries `by`: `user` or the agent's chat id).

**The Skills view** (the dock's pill, Ctrl+P → Skills; desktop: over the window) lists the project's skills and the built-ins (a skill with files has a "N files" chip). A skill opens to read its instructions, its source as a link chip "from owner/repo/dir @ 7-hex" (opens the folder at that commit on GitHub), and its file list above the instructions (both scroll together), with **Use in the chat**, **Delete** for a project skill (asks "Delete?", or "Delete? The built-in returns" when it replaces one), and **Copy to project** for a built-in (or **Edit the project's copy** when one exists). **New skill** and editing show fields for the name (1 to 40 lower-case letters, digits and dashes; not one the project already has), the description (1024 characters at most), arguments and instructions; Ctrl+S saves with the `base_version` it started from.

**Import from GitHub** (beside **New skill**): a page with a link field ("https://github.com/owner/repo/tree/main/skills/name") and **Fetch** (`POST …/skill-imports`; "Fetching…" while it runs, the server's error under the field). What was fetched shows in a box: the name chip, "replaces the project's" / "replaces the built-in" chips, the description, the origin chip, the scripts warning, the file list (`SKILL.md` first) and "Left out (hidden files): …", then **Install** (or "Replace /name") and **Cancel**. The findings show between the origin chip and the scripts warning. Install opens the installed skill; Cancel and the back arrow drop the import (`DELETE`), and are off while installing. Fetching again drops the import shown first, and a fetch's reply that arrives after back, Cancel or another fetch is dropped (`DELETE`) rather than shown. An installed skill with `adapted` shows "from … · adapted".

<!-- source: internal/api/skills.go:10-79; internal/core/skills.go:52-61, 440-490, 520-521, 553, 604-625, 676-694; Sh1d0w/switchboard:src/SkillPicker.qml:1-303; Sh1d0w/switchboard:src/SkillChip.qml:1-40; Sh1d0w/switchboard:src/SkillApproval.qml:1-153; Sh1d0w/switchboard:src/SkillsEditor.qml:1-428; Sh1d0w/switchboard:src/ChatPane.qml:17, 436, 529-537; Sh1d0w/switchboard:src/Main.qml:28-45, 83, 93, 101-104; Sh1d0w/switchboard:src/MessageDelegate.qml:50, 59-86, 859-868; Sh1d0w/switchboard:src/InboxPopup.qml:42-71; Sh1d0w/switchboard:src/ProjectDialog.qml; Sh1d0w/switchboard:src/chatmodel.cpp:411-412, 458-462; Sh1d0w/switchboard:src/backend.cpp:1543-1544 -->

### @model mentions in the composer

A message can name the exact model (and so the account) with `@`. In the coordinator a mention means "start an agent on exactly this model and account" for the work the sentence names; in any other chat (a plain chat, an agent's chat) it asks that model as a consult agent, and the chat keeps its own model; a new chat's first message starts the chat on it.

**When the picker opens.** Only for an `@` typed in this editing session (not when returning to a draft, after a failed send is restored, or for text set by code), at the start of the text, after whitespace, or after `(`, `[`, `{`, `"`, `'` (also `“`, `‘`, `«`). Not after a letter, digit or `_` (so `me@example.com` doesn't), not inside a backtick code span on the current line, not inside a code fence (an odd number of ```` ``` ```` before the cursor), and not during IME composition.

**Query and closing.** The query is the text from `@` to the cursor: at most 40 characters, no newline, not starting with a space; it may contain spaces. The picker closes on a newline, when the cursor leaves the token, on Esc (dismissed for that `@`: it stays closed while that `@` is edited), or when nothing matches and the query contains a space. The highlighted row is kept by model id when the model list reloads; it goes back to the first row only when the query changes.

**The list.** Models grouped by account (provider name and its kind's icon), filtered on the model's label, name and the account's words; models that can't run an agent (`caps.tools` false, embedding models: the same check as `spawn_agent`) are dimmed with the reason and can't be picked; at most about 50 rows. Styled like the skill picker.

**Keys.** ↑/↓ move, Enter or Tab insert the highlighted model, Esc closes. While the list is open and has matches, Enter inserts instead of sending; with nothing to choose, ↑/↓/Tab keep their usual meaning.

**The token.** Inserting writes, in this order: `@` + the label (the user's own display name, `caps.label_user`, whole and exactly as the server sends it when it is set: a `": "` in it is the user's; else `caps.label` with any `Vendor: ` prefix removed, everything up to the last `": "`, whitespace collapsed; else the model's name); then ` (<model name>)` when another model on the same account has the same label (ignoring case; the model name is the id's part after `provider_id/`); then ` · <account>` when a model on another account has the same label (ignoring case); then a space. For example `@Claude Haiku 5`, `@Claude Opus 5.5 · Work`, `@Claude Opus 5.5 (amazon/claude-opus-5.5) · OpenRouter`. A token has at most 120 characters (Unicode code points). One that would be longer is written `@` + the label + ` (<hash>)` + ` · <account>` (the account as above, only when it is needed): the hash is the FNV-1a 32-bit hash of the model's id as 8 lower-case hex digits, an account over 40 characters is its first 39 and `…`, and a label that doesn't fit in what is left is cut the same way (spaces before the `…` dropped). So models whose names begin alike still get tokens of their own; the id sent with the token is what counts.

**Where a token counts.** Only where its exact text stands as a word: no letter, decimal digit or `_` right before or after it, no `.`, `-`, `/` or `:` with one of those behind it, and no `,` with a decimal digit behind it (so `@Opus 5` isn't found inside `@Opus 5.5` or `@Opus 5-mini`). By code point: letters are Unicode's (L*), digits its decimal ones (Nd). The composer, the transcript, a canvas comment, a video note and the server all use this one check.

**The shared table.** `docs/site/reference/fixtures/mentions.json` has the cases of these rules: `whole` (a token between other text), `tokens` (accounts and models with each one's token), `sends` (a message as drafted, the `mentions` it sends, and what comes of it in the coordinator, in a chat, and as a new chat's first message) and `swbctl` (mentions without a token, which the server writes). The server's tests run it (`TestMentionsTable`), and both apps keep a copy in theirs: `Sh1d0w/switchboard:tests/mentions/`, `switchboard-android core/src/test/resources/mentions/`; a change here is copied there by hand.

**In the text.** Tokens are shown styled (an accent, chip-like highlight) while the text stays plain text.

**Tokens are atomic.** Backspace or Delete touching a token removes all of it, and a selection overlapping a token grows to cover it. Any other edit that breaks a token turns it into plain text and drops it from the message's mentions; an undo or redo that puts its exact text back at its place makes it a token again (the client remembers the last few broken tokens). The draft (text and mentions) is kept per chat, sent with the message (`mentions: [{model_id, text}]`, each token's `text` once, exactly as in the message), and restored when a send fails: into the chat that sent it (only if its draft is empty), never into whichever chat is open by then. A token whose model has disappeared (refresh, removed account) is underlined red and blocks sending, with the note "A mentioned model is gone: replace it to send". "Gone" is judged only once the models have been read from the server (`GET /models` answered): before that no token is gone, and after it an empty list means every token's model is. Drafts of deleted chats are dropped.

**No overlap with `/`.** The skill picker fires only on `^/word$`, so `/skill @model …` works.

**In the transcript.** The user's bubble styles the tokens from the event's `mentions` snapshot (`text`, `label`, `provider`); a token whose model is gone is muted.

**Server side** (for reference): at most 10 mentions, tokens up to 120 characters; a chat other than the coordinator takes one model at most (`400` "mention one model: outside the coordinator, @ asks one model at a time"); a mention whose token isn't in the text is dropped. See [the REST API](rest-api.md#chats-and-messages).

**The picker's footer** says what sending does: in the coordinator "The coordinator starts an agent on each model you mention, on exactly that account."; elsewhere "Sending asks the model you mention as a consult agent: it works in this chat's workspace, alongside it, and reports back." (API level 2; before it, a mention switched the chat.)

### # artifact references in the composer

A message can refer to one of the project's artifacts with `#`; picking one writes its link, the same `[Title](artifact:<id>)` agents write, into the text. Nothing else is sent: no field beside `text`, so it works with every server level.

**When the list opens.** As for `@` (above), with `#` in its place: only for a `#` typed in this editing session, at the start of the text, after whitespace or an opening bracket or quote; not after a letter, digit or `_`, not in a code span or fence, not during IME composition, and not inside an artifact link or an `@model` token already in the text. The query (from `#` to the cursor, at most 40 characters, one line) may hold spaces but doesn't start with one, so a heading `# Title` never opens it. A query of digits alone (digits and spaces: `#1`, `#12`, `#123 `) never opens it either, whatever the titles hold: it is an issue's number, and Enter sends it; once it holds anything else (`#1a`, `#12 plan`) it is a query as any other. When an `@` and a `#` are both open for the cursor, the one nearer it (the later in the text) shows its list and takes the keys. A `#` with nothing to list isn't open: it never hides the `@` list.

**The list.** The open project's artifacts (`GET /projects/{id}/artifacts`, as the Artifacts view loads them) (the newest 1,000) whose title, with its white space collapsed as the row shows it, matches the query with the `@` picker's matcher (word matching; letter-by-letter fuzzy matching was decided against): the query's words (split on spaces, any case, a lone `·` dropped) must each be in the title, in any order, anywhere (`#plan auth` finds "Auth plan"). The best matches come first: titles that start with the query, then those where every word starts a word of the title (after a character that isn't a letter or digit), then those with a word inside one; within each, newest `updated` first (with no query: newest first). At most 50 rows: the kind's icon (as in the Artifacts view: plan `list-todo`, markdown `file-text`, code `file-code`, html `app-window`, mermaid `workflow`, else `file`), the title (plain text), `vN` from version 2 and when it was updated. The header is the `hash` icon. With nothing matching (or no artifacts) there is no list and every key works as usual: `#zz` is text and Enter sends it. The list is filtered only while it is open (a `#word` a draft holds costs nothing), and Enter or Tab act on the text as it is at that moment, not on a list that hasn't followed it yet.

Android highlights each query word's first place in the title in the accent, as its `@` rows do; the desktop, as its `@` rows, doesn't.

**Keys.** ↑/↓ move (wrapping), Enter or Tab insert the highlighted artifact (on Android a tap; the soft keyboard's Enter too), Esc (Back) closes it for that `#`: it stays closed while that `#` is there.

**The link.** Inserting replaces `#query` with `[<title>](artifact:<id>)` and a space (none when a space follows already): the title with `[` and `]` as `(` and `)`, white space (JavaScript's `\s`) collapsed to one space and trimmed, at most 120 characters (119 and `…`, never half of a surrogate pair), the id when it's empty, as the design canvas's comment writes it and as the server links one (`ArtifactLink`). It stays plain text, found in the text by `\[([^\]\n]{0,300})\]\(artifact:(?://)?(ar_[0-9a-f]{10})/?\)` (any case) rather than kept in a list, so drafts, failed-send restores and undo need nothing extra. In the field (still editable text, so nothing is hidden there) the `[Title]` part is styled as a mention token and `(artifact:…)` muted; Backspace or Delete touching a link removes all of it, as for a token; any other edit inside it just edits the text.

**In the transcript.** The user's bubble shows each link as a chip: the kind's icon (the kind as the open project's list has the artifact now; `file` when it isn't there) and the title on the token's fill. The brackets and `(artifact:<id>)` are not shown, but the bubble's text is still the message as typed: selecting and copying give the link whole (the apps hide those characters rather than remove them). On the desktop a tooltip over the chip names the artifact (title, kind, `vN` from version 2, or that it isn't in the project's list) and says a click opens it; Android has no hover. A click (tap) on the chip opens the artifact (only one of the open project, as for any `artifact:` link); a click in the blank beside or under the text opens nothing. The text otherwise stays as typed.

**Server side** (for reference): when the message reaches the agent, the server adds a note under it naming each of the chat's project's artifacts the text links, once each in the order linked, by the server's own title and kind (each flattened to one quoted line, with any `[Switchboard` in it defused: both are an agent's words), id and version, asking the agent to read them with `artifact_read` before it acts; another project's artifacts and deleted ones aren't named, and at most 10 are (then "and more"). The note goes to the agent only: the `user_message` event keeps the text as typed. A canvas comment (`Feedback on [Title](artifact:<id>) …`) and links pasted or sent with `swbctl send` get the same note. A message that asks a consult agent carries it twice: under the message the asking agent reads, and in the consult agent's task.

### Hex colours

A hex colour written in a message (`#ff8800`) shows a small swatch beside it, in the composer and in the transcript (the user's bubble and the agent's markdown), and the composer's `@` list has a **Color** row that writes one. It is all on the client: the text sent and stored is the text as typed, so it works with every server level.

**Which ones.** `#` and hex digits (any case). The composer and the transcript use the same rule, so a sent message shows the swatches it had while it was written:

| Where | Forms |
|---|---|
| In prose | `#rrggbb`, `#rrggbbaa` (so an issue's `#123` and a word such as `#bad` stay plain) |
| In inline code | `#rgb`, `#rgba`, `#rrggbb`, `#rrggbbaa` |

Never one after a letter, digit, `_`, `/`, `&` or `#` (`a#ff8800`, `path/#ff8800`, `&#123456;`, `##ff8800`), nor one followed by a letter, digit or `_` (`#ff8800x`, `#1234567`); never in a URL (the run of non-space characters before it holds `://` or starts with `www.`), in a link's address or in a fence (```` ``` ```` or `~~~`, as CommonMark opens and closes one; an indented one too). In the composer and the user's bubble (plain text as typed) code spans are backtick runs matched as CommonMark does (an unclosed run is literal text), and a colour inside an `@model` token or an artifact link has no swatch. In the agent's markdown the characters around a colour are the ones shown (`**a**#ff8800` and `#ff8800**x**` are words, not colours). `#abc` means `#aabbcc`, `#abcd` means `#aabbccdd`; the last pair of an 8-digit colour is its alpha (a see-through colour's swatch shows a checkerboard under it). Both apps check these rules against the same table of cases (desktop `hexColorRules`, Android `HexColorsTest`).

**The swatch.** A rounded square about 0.8 of its text's height (a heading's is the heading's size), with a hairline border (the theme's strongest text colour at 40%, so a white swatch shows on a light theme and a black one on a dark theme), right after the colour, kept on its line with it (it never wraps away from it) and never over a character. In the composer the swatch is drawn over room the text leaves after the colour (letter spacing on the desktop, a figure space shown only on Android: the text itself is unchanged); a click (tap) on it opens the picker on that colour and **Change** replaces the colour in place. In the transcript a click (tap) copies the colour as written in the canonical form (`#rrggbb`, `#rrggbbaa`; lower case) and toasts "Copied #ff8800"; the desktop's tooltip says the hex and its `rgb(…)` (`rgba(…, a)` with alpha) and "Click to copy". The swatch isn't text and never changes its line's height: a selection copied from a message or from the composer gives the text as written, without it (both apps clean what they put on the clipboard of the swatches' placeholders, and of those alone: a selection that ends between a colour and its swatch ends at the colour, and a word joiner or a no-break space the message has itself is copied). The swatch goes after the colour rather than before it (GitHub's place too): a text being edited can't keep room before a word at a line's start or across a wrap.

**@color.** The `@` list (the composer's, [@model mentions](#model-mentions-in-the-composer)) has a **Color** row in the chat's composer only (a design canvas's comment pop-up lists models alone; the `palette` icon, "Pick a color, sent as its hex") while the query is empty or a beginning of "color" or "colour" (`@`, `@c`, `@co`, `@colour`): first in the list. It is the highlighted row once the query is three letters long (`@col` + Enter opens the picker) or when no model matches; for `@`, `@c` and `@co` the first model stays highlighted, so Enter there still picks a model (`claude…`, `codestral…`) as it did before the row was there. Choosing it (Enter, Tab, a click or tap) closes the list for that `@` and opens the picker: on the desktop a pop-up at the caret, on Android a bottom sheet. It has a saturation and brightness square, a hue bar, the hex (`#rgb` or `#rrggbb`, with or without `#`, any case; `#rgba` and `#rrggbbaa` too), a preview and the colours picked lately (the newest first, at most 8, kept on the device: [Preferences](#preferences-kept-on-the-device)). On the desktop it works by keys too: the hex has the focus when it opens, Tab goes square → hue bar → hex → button (each shows a focus ring), and the arrows move the square's saturation and brightness or the bar's hue by 1%, with Shift by 10%. Enter or **Insert** replaces the `@color…` typed with the colour, `#rrggbb` lower case (`#rrggbbaa` when it isn't opaque), and a space (none when one follows); Esc, a click outside or Back closes it and leaves the text as typed. The colour goes in only if the text it replaces is still there as it was when the picker opened; otherwise nothing changes; switching to another chat closes the picker. The agent gets the hex as text: nothing tells it a picker made it.

<!-- source: Sh1d0w/switchboard:src/hexcolors.cpp, src/ColorPicker.qml, src/mentions.cpp (swatches), src/markdown.cpp (colorSwatches); switchboard-android core/.../text/HexColors.kt, core/.../text/Swatches.kt, app/.../chat/ColorPicker.kt -->

### Consult agents

API level 2. `@model` in an agent's chat or a plain chat asks that model as a consult agent ([Consult agents](../concepts/consult-agents.md)): a chat with `kind` `sub`, `role` `consult` (a [stage agent](../concepts/stage-agents.md): `planner`, `tester` or `reviewer`; tell a consult by `consult`, never by `role`), `parent_id` the asking chat, and `consult` `handover` → `working` → `ended`. An ended one is archived and read-only. Clients:

- **The card in the asking chat.** One card per `consult` event's `child`, updated in place by later `consult` events (and `consult_ack`): its title and model ("Consult agent · <model>"; with `stage`, "Planner", "Tester" or "Reviewer" in place of "Consult agent", and its `verdict` as "Passed" or "Failed" once it reported); while `handover` "Waiting for this chat to hand it over" with a spinner; `handover: record` "Started on Switchboard's record of this chat: <why>"; while working, the child's live state (as an agent card); `edited` + `ran` as "Changed: a, b" (at most 6, then "and N more"); `reported` "Reported back"; `ended` "Reported back · ended, everything of it freed" (`outcome` `finished`) or "Ended: <why> · everything of it freed", with "not confirmed it all stopped yet" in place of "everything of it freed" while `left` is below 0 (a later `consult` event with `left` 0 or more confirms it); after `consult_ack` "Adopted / Partly adopted / Declined: <note>". A tap opens the consult's chat; a tap on End or Open is that button's alone (desktop: the card's tap handler skips its button row). While it isn't ended the card shows **End** (`POST /threads/{id}/end-consult`) and **Open**, always (not only on hover), in both apps. Icon: `messages-square`.
- **The consult's own chat.** A chip "Consult agent" (`messages-square`), or "Consult agent · ended" (`lock`) once ended; a way back to the chat that asked it (desktop: a breadcrumb with that chat's title after the project's; Android: the top bar's back goes to it); **End** while it isn't ended (`POST /threads/{id}/end-consult`; Stop ends it too) and no Mark done; approvals and questions as in any agent's chat. Ended: no composer, but the note "This consult agent has ended: its chat is a read-only record. Its report and changes are with the chat that asked it." with "Open that chat". `consult_freed` is a line: "Consult ended (<why>): its runner, processes and files were freed. This chat is read-only now." (after its report: "Consult ended after its report: …"). With `left` below 0: "Consult ended (<why>). Switchboard couldn't confirm yet that its runner and processes stopped, and keeps trying. This chat is read-only now." (icon `warning`); with `confirmed`: "Confirmed: the consult's runner, processes and files were freed."
- **Lists.** It sits under the asking chat like an agent, marked with `messages-square`; ended, in the archive, with no Restore.
- `consult_changes` adds no row.

<!-- source: internal/core/consult.go; Sh1d0w/switchboard:src/chatmodel.cpp (consult); Sh1d0w/switchboard:src/MessageDelegate.qml (consultC); Sh1d0w/switchboard:src/ChatPane.qml (isConsult) -->

<!-- source: internal/core/mentions.go; internal/core/runtime.go (PostUserMessageWith); .claude/specs/model-mentions-effort-tier.md -->

### Chat resources (Docker for agents)

Additive within API level 2 (the level isn't raised: a field clients gate on by its presence needs no new level). **Detect it** by the `capability` object on each machine of `GET /machines`; a server without chat resources has none, and the client shows nothing of this section.

A **chat resource** is something heavy a chat holds on its machine beside its container. Today one kind, `docker`: a small virtual machine of the chat's own that runs its Docker ([Docker for agents](../how-to/docker-for-agents.md)). Later kinds (an Android device, a browser) use the same object, calls and events: a client written against this section shows them without changes, using `kind` only for its icon and title (an unknown kind: a generic icon and the kind as text). A chat has at most one resource of each kind; a resource exists from its first use until its disk is freed.

**The resource object** (sizes in bytes, times in milliseconds since the epoch):

| Field | Type | Meaning |
|---|---|---|
| `id` | string | `<thread_id>/<kind>`, stable for the resource's life |
| `kind` | string | `docker` |
| `thread_id`, `project_id` | string | Its chat and project |
| `machine_id`, `machine` | string | Where it runs (`local`: the server's own computer) and that machine's name |
| `state` | string | `preparing` (its machine builds what it needs first: `progress`), `starting`, `running`, `stopping`, `stopped` (not running; its disk is kept), `failed` (`reason`) |
| `reason` | string, optional | `stopped`/`failed`: why, a sentence to show as is |
| `by` | string, optional | Who or what stopped it: `idle`, `chat` (the chat stopped, was archived, done or deleted), `user`, `agent`, `machine` (a restart), `error` |
| `progress` | object, optional | A start's steps: `{step, text, done, total, unit, steps, took}`, from `preparing` through `starting` to the `running` that ends them (cleared at its next change of state). `steps` the start's steps in order (`image`, the machine's VM image, built once; `start`, booting the VM), `step` the current one, `took` `{step: ms}` for each finished one (all of them once `running`: the first-use card's times); while `image` builds, `done`/`total` count its own build steps (`unit` `steps`), from `starting` they count the start's steps; `text` the line to show; `total` 0: not known yet (an indeterminate bar) |
| `started_at`, `last_used_at`, `stopped_at` | int, optional | Its last start, its last Docker call (or container running), its stop |
| `memory` | object, optional | `{used, limit}` on its machine (`used` 0 when stopped) |
| `cpus` | int, optional | CPUs it may use |
| `disk` | object | `{own, shared, shared_id?}`: `own` is what freeing it frees; `shared` what it builds on (`shared_id`, a shared item), counted once in totals |
| `stops` | object, optional | When it stops on its own: `{rule, after_s, at?, text}`; `rule` `idle` (after `after_s` seconds without a Docker call and no container running) or `chat`; `at` the time it would stop (absent while a container runs in a VM its chat serves; a VM no chat serves any more stops at `at` whatever runs in it, `by` `chat`); `text` the line to show |
| `detail` | object, optional | `docker`: `{tier, containers, ports}` (`tier` `vm`, or `compose`: [Docker without a VM](#docker-without-a-vm-the-compose-tier); containers running; ports they publish) |
| `stale` | bool, optional | Its machine hasn't reported for 3 minutes: the rest is the last known state (show it dimmed, no actions) |
| `now` | int | The server's clock when it was read: keep the offset and tick uptimes and the stop timer with your own clock |

**On every chat** of `GET /threads`, `GET /projects/{id}/threads`, `GET /threads/{id}` and `thread` events: `resources: [{kind, state}]`, the kinds not `stopped` (absent when none). A `thread` event comes whenever this summary changes (a resource's state changes, or it goes), so lists, agent cards and the coordinator's chip follow it without another call; a chat that opens with it (or after a stream reconnect) asks `GET /threads/{id}/resources`.

**Shared items** are what a machine holds for many chats: `{id, kind, project_id?, machine_id, machine, state, reason?, progress?, disk, used_by, prepared_at?, stale?}`; `kind` `docker-image` (the machine's VM image, for every project) or `docker-cache` (its registry cache: images the VMs pulled, kept by digest; `DELETE /machines/{id}/resources/shared/docker-cache` empties it, also while VMs run); `state` `preparing` (with `progress`), `ready`, `failed` (`reason`: its last build failed; **Set up again** or **Prepare now** tries again at once), or `removed` (in a `resource_shared` event: drop it). An item's `id` is the same on every machine (`docker-image`): key them by `machine_id` and `id`.

**Totals** (`totals`): `{running, resources, memory_used, memory_limit, disk_own, disk_shared}`: resources running and in all, memory of the running ones now and at most, the chats' own disks, and the shared items (each once).

**Capability** (`capability` on machines, and the same shape everywhere it appears: `GET /machines`, `GET /machines/{id}/resources`, `GET /projects/{id}/resources`' machines, `GET /resources/setup`' lines, `POST /machines/{id}/resources/setup`): `{docker: {tier, reason?, fix?, docs?, command?, offer?, registry_logins}}`; `tier` `vm`, `compose` ([Docker without a VM](#docker-without-a-vm-the-compose-tier), on), or `none` with `reason` to show as is ("no KVM: no /dev/kvm …", "Update this machine …"), `docs` (the how-to page's part about it: **How to fix**), and `fix` when the user can act (`kvm`, `packages`) with `command`, the root command that fixes it on that computer (`sudo …/swbctl machine setup --kvm --user …`: show it with a copy button, then **Check again**). `offer` `compose` (only with `none`): the machine has no KVM but can run Docker without a VM once its owner turns it on: show the offer (below). `registry_logins` `true`: the machine's image cache takes the projects' [registry logins](#registry-logins) (`false` on a machine running an older Switchboard). An unknown `tier` reads as `none`; a later kind is a sibling key of `docker` (`android`, `browser`).

**Calls** (under `/api/v1`):

| Call | Answer |
|---|---|
| `GET /threads/{id}/resources` (`?tree=1`: its agents' too) | `{resources}` (empty when none); `404` no such chat |
| `POST /threads/{id}/resources/{kind}/stop` | `200 {ok}`: stops it, disk kept (a stopped one: as it is). One still `preparing` or `starting` ends at once (it reads `stopped`, by `user`; the machine's shared image build goes on for the others). The agent is told with its next tool result. `404` no such resource; `400` unknown kind |
| `DELETE /threads/{id}/resources/{kind}/disk` | `200 {ok}`: **Free disk**; then `resource_gone`. `409 {error}` unless `stopped` or `failed` ("Stop it first") |
| `GET /projects/{id}/resources` | `{resources, shared, totals, machines}`; `machines`: `[{machine_id, machine, online, capability, prepared}]`, the machines the project's chats may run on (its labels), `prepared` per kind `ready`, `preparing`, `failed` or `missing` (absent: can't run there) |
| `POST /projects/{id}/resources/{kind}/prepare` (`{machines?}`) | `200 {machines}`: **Prepare now** on the project's online machines that can run it (or those named); the ids it started on. Progress as `resource_shared` |
| `POST /projects/{id}/resources/stop`, `POST /machines/{id}/resources/stop` | `200 {stopped}`: **Stop all** there |
| `GET /machines/{id}/resources` | `{resources, shared, totals, capability}` |
| `POST /machines/{id}/resources/setup` (`{kind}`) | `200 {capability}`: **Check again** / **Set up again** (probes at once, prepares the kind) |
| `DELETE /machines/{id}/resources/shared/{item}` | `200 {ok}`: removes a shared item; `409` while a VM uses it |
| `GET /resources` | `{resources, shared, totals}`, every machine's |
| `GET /resources/setup` | `{docker: {keep, machines: [{machine_id, machine, online, capability, state, bytes, items}]}}`; `state` `ready`, `preparing`, `failed`, `missing` or `cant` |
| `POST /resources/setup` (`{kind, machines?}`) | `200 {machines}`: **Set up** on every machine that can (or those named) |
| `GET`/`PUT /settings/resources` | `{docker_keep}`: **New machines set it up** (a machine that says hello prepares the VM image) |

**Project setting.** A project's `docker` (`GET`/`PATCH /projects/{id}`): reads `on` or `off`, with `docker_default` (`true`: never set, on by default); `PATCH` takes `on` or `off` (set: it reads back with `docker_default: false`), or `""` (the default again: `on` with `docker_default: true`). `on`: its chats get Docker where their machine can run it; `off` (none: running chats lose the socket and their VMs stop at once, `by` `user` with the `reason` "Docker for agents was turned off for this project" (the user's own **Stop** reads "you stopped it"), disks kept until the chats are done; each agent whose Docker ran is told once, and the agents' instructions drop it at their next turn). Turning it on reaches a running chat at its container's next start.

**Machines** (`GET /machines`): each has `capability` (above) and `resources`, its totals ("2 Docker · 9.4 GB" on the machine's row), `docker_no_vm` (below) and `docker_cache_max` (below).

#### Docker without a VM (the compose tier)

A machine without KVM can run each chat's Docker as a rootless engine of the chat's own, without a VM, once its owner turns it on; it's off by default and never turns on by itself ([the how-to](../how-to/docker-for-agents.md#docker-without-a-vm)). The setting is the machine's `docker_no_vm` (bool, `GET /machines`; `PATCH /machines/{id}` `{docker_no_vm: true|false}`; the server's own computer is `local`); a server without it has no such field (don't show the setting).

- **Where:** the machine's view (**Settings → Machines**, the machine), and **Settings → Docker & devices** (a line per machine that has `capability.docker.offer` `compose` or has it on).
- **What to show:** a switch **Docker without a VM (weaker isolation)**, with one sentence: "Each chat's Docker runs as a rootless engine on this machine's own kernel, without a VM: a container can't get root here, but a kernel bug would reach the machine, and containers' own memory limits aren't applied." and a **Learn more** link to `capability.docker.docs` (or the how-to's `#docker-without-a-vm`). Show it where `capability.docker.offer` is `compose`, or `docker_no_vm` is on (so it can be turned off); otherwise not.
- **After a change:** the machine's `capability` follows (`tier` `compose` once on, `none` with the offer once off) in its next `machines` event or report (seconds); turning it off stops its chats' engines at once, each chat getting a `resource_note`.
- A resource's `detail.tier` `compose` reads "Docker (no VM)" where a VM's reads "Docker (VM)"; the machine's capability label likewise.

#### A Mac as a machine

[A Mac](../how-to/mac-machines.md) is a machine like the others, with its differences in `GET /machines`. Additive (no level).

- **Adding one:** offer it where `whoami`'s `network.machine_os` has `darwin`. It goes only by the install command, not over
  SSH. Say that it needs Docker Desktop, and that the command shows how chats are isolated there and
  asks to accept it; link the how-to.
- **In the list:** `info.os` is `darwin` and `info.provider` names the Docker app whose VM runs its chats
  (`docker-desktop`: "Mac · Docker Desktop"; show an unknown one as it is). `cpus` and `memory_mb` are
  that VM's.
- **What it can never run:** `info.cant`, by kind, with the reason to show (`android`). Its `capability` of that kind
  says the same, with `tier` `none` and no `fix`.
- **Docker:** `tier` `compose` with no `offer` and `docker_no_vm` off: there is no switch to show.

#### The image cache's size

Each machine keeps one image cache for all its chats (the `docker-cache` shared item, **Image cache**, with **Empty**). How much it keeps is the machine's `docker_cache_max`: bytes, `0` for the default (20 GiB); `GET /machines`, `PATCH /machines/{id}` `{docker_cache_max}` (`0`, or 1 GiB to 64 TiB; anything else is 400). A server without the field has no such setting (don't show it). Additive (no level).

- **Where:** the machine's view (**Settings → Machines**, the machine), beside its Storage.
- **What to show:** "Image cache: keep up to [20] GB", a whole number of GB (empty or 20: `0`); under it "Images the machine's chats pull, kept for the next chat. The least recently used go first; it shrinks by itself when the disk runs low."
- **After a change:** the machine applies it at once (a smaller size empties it down to 90% of it). A machine running an older Switchboard keeps 20 GiB until it's updated.

#### Registry logins

A project's logins to container registries, used by the image cache to fetch what those registries keep private ([Docker for agents](../how-to/docker-for-agents.md#registry-logins)). Additive within API level 2, like the sections above. **Detect it** by `registry_logins` in `GET /projects/{id}` (an array, empty when the project has none); a server without it has no registry logins: show nothing of this.

| Call | Shape |
|---|---|
| `GET /projects/{id}` | `registry_logins: [{host, username}]` beside `secrets` (which never lists them) |
| `GET /projects/{id}/registry-logins` | `[{host, username}]`, by host |
| `PUT /projects/{id}/registry-logins/{host}` (`{username, password}`) | `200 {host, username}`, `host` as kept: lower case, without `:443`, Docker Hub's names (`index.docker.io`, `registry-1.docker.io`, `registry.hub.docker.com`) as `docker.io`. Replaces the project's login for that host. `username` comes back as kept: without the spaces around it. `400 {error}` (show it): not a registry host, no username (or one with a colon, a line break or another control character, or over 256 characters), no password, a password over 64 KiB, more than 64 logins |
| `DELETE /projects/{id}/registry-logins/{host}` | `200 {ok}`; a host without a login is no error |

The password never comes back, and a login isn't a secret of the secrets list: `DELETE /projects/{id}/secrets/registry:<host>` is 400. Changes take effect at once on every machine (no event: reload the project after a change, as for its secrets).

- **Where:** Project settings, beside the secrets: **Registry logins**.
- **What to show:** a row per login, "gcr.io · _json_key", with **Remove** (confirm-click). **Add** asks for the registry (placeholder `gcr.io`), the username and the password or token (a multi-line field: a service account's JSON key is pasted whole). Under it: "The image cache uses these to pull this project's private images once per machine; agents never see them. Use read-only credentials: a token with read:packages (ghcr.io), a read-only access token (Docker Hub), a service account with read access and username _json_key (gcr.io, Artifact Registry)." and a **Learn more** link to the how-to's `#registry-logins`.
- **Machines that can't use them:** a machine's `capability.docker.registry_logins` is `true` when its agent takes registry logins; `false` (or absent: an older server) on a machine running an older Switchboard, which pulls the project's private images from the registry each time. Where a project has a login and one of the machines its chats may run on (`GET /projects/{id}/resources`' `machines`) has `capability.docker.tier` `vm` with `registry_logins` not `true`, show under the logins "<machine> runs an older Switchboard: update this machine to cache this project's private images there." The machine's own view (Settings → Machines) needs no line of its own: its update offer covers it. A machine with `tier` `compose` (Docker without a VM) uses no logins whatever the flag says, and is sent none: nothing to show for it beyond what the tier's own section says.
- **In the chat:** a pull that needed a login the project doesn't have (or whose login the registry refused) gets a `resource_note` in the chat, once per project and registry on each machine, and once more after the project's login for that registry changes ("… Add a registry login for gcr.io in Project settings …"); nothing new to build.

**Storage** (`GET /machines/{id}/storage`): `resources: [{id, clean, kind, thread_id, title, project, state, size, clean_option}]` and `totals.resources`. `clean` is the clean-up kind for `POST …/storage/clean`: `resource_disk` (a chat's disk, `id` `<chat>/<kind>`, refused while it runs) or `resource_shared` (the VM image, refused while a VM uses it); `clean_option` `{ok, note, why_not}` as the other items'.

**Events** (on the chat's and the project's streams):

- `resource` (ephemeral), the payload a resource object: it appeared or changed; while one runs, every 10 s with its memory.
- `resource_gone` (ephemeral) `{id, kind, thread_id, machine_id}`: its disk went (freed, chat done or deleted, its machine removed).
- `resource_shared` (ephemeral, server-wide), the payload a shared item: an item appeared, changed or was `removed`.
- `resource_note` (stored, the chat's) `{kind, text}`: a system line of the transcript ("Docker was stopped: 10 minutes without use", "Docker couldn't start: …"); drawn with the kind's icon, not news for a coordinator.
- `resource_notice` (stored, server-wide, like `automation_notice`) `{id, machine_id, kind, cause, title, text}` with an inbox item of kind `resource` (no chat; body `{action: "resource_notice", machine_id, kind, cause, title, text}`): a cause only the user can fix (`capability` lost, a `prepare` failing three times; or `kind` `machine` with `cause` `token`: a rotation of the machine's token was refused — someone else may hold it — which the Owner's rotate of that machine settles). One per machine, kind and cause while it lasts; it leaves the inbox (`inbox_resolved`) when the cause goes. An older app shows it as a generic "needs you" line.

<!-- source: internal/core/resources.go; internal/core/resourcetypes.go; internal/api/resources.go; internal/chatvm -->

### Android devices

Additive within API level 2, like the section above. **Detect it** by `capability.android` on a machine of `GET /machines`; a server without it has none, and the client shows nothing of this section ([Android devices](../concepts/android-devices.md)).

A chat's **Android device** is a resource of kind `android`: an Android emulator of the chat's own on its machine, which its agent starts with `switchboard_device_start` and drives with `adb`. Everything in "Chat resources" holds for it (the object, Stop, Free disk, the events); what differs:

- `detail` (kind `android`): `{api, name, profile, width, height, density, serial, boot_ms?, viewers}`: the Android API level and its name ("Android 15"), the shape (`phone` 720×1600, `phone_hd` 1080×2400, `tablet` 1200×1920), the screen in pixels and dpi, `serial` (`emulator-5554`), the last boot's time and how many watch its screen now.
- `progress.step` while `preparing`: `emulator` (downloading adb and the emulator), `image` (the system image), `base` (the version's fresh device, booted once); `steps` lists them in order.
- `stops.rule` `idle`: after `after_s` seconds without adb use (20 minutes during a turn), or with its chat; while the chat isn't working, after `android_idle_quiet_min` minutes (`by` `idle`, the reason says so).
- `by` `idle`: no adb use for 20 minutes; `error` with `reason` such as "the emulator ran out of the device's 8 GB of memory" (it is not started again on its own: the agent starts it).
- `by` `user` has two reasons: "you stopped it" (the user's **Stop**, or Stop all) and "Android devices were turned off for this project" (the project's switch turned off: `PATCH /projects/{id}` `{android: ""}`). Show `reason` as it comes, as for every resource, and fall back to `by`'s own words only when it is empty: both apps do, so they need nothing for it. The transcript's `resource_note` and the live screen's `E` record carry the same reason. A machine on an older Switchboard than its control plane still says "you stopped it" for the switch.
- `disk.shared_id`: `android-<api>`.

**Shared items** of a machine: `android-emulator` (the emulator and adb) and `android-system` (one per API level: its system image and fresh devices) with `api`, `profiles` (the shapes whose fresh device is made), `last_used_at` (a device's last start from it), `kept` (Settings keeps it ready) and `disks` (chats' device disks that build on it). One not kept, with no disk on it, no chat here of a project whose devices use it, and unused for 14 days is removed by the tidy (every 10 minutes, and at once when the machine is low on disk).

**Capability** `capability.android`: `{tier, reason?, fix?, packages?, docs?, limit}`; `tier` `device` or `none` with `reason` and `docs` (the how-to's "What a machine needs": the link to show); `fix` `kvm` or `packages` (`packages` names the host packages to install: show them with the `docs` link and **Check again**); `limit` the machine's **Android devices at once** (0: no limit, the default).

**The licence.** Nothing of Android is downloaded, and no device starts, until someone accepts the Android Software Development Kit License Agreement for the server. `GET /resources/setup`'s `android.license` is `{text, url}`: show the text and the link beside **Set up**; `license_accepted` says whether it was. `POST /resources/setup` with `{kind: "android", accept_license: true, apis?, machines?}` accepts it and sets the versions up. Prepare now and Set up answer `409` while it isn't accepted.

**Calls** besides those of "Chat resources":

| Call | Answer |
|---|---|
| `PATCH /projects/{id}` `{android, android_api, android_profile}` | `android` `on` or `""` (off, the default); `android_api` a pinned level (0: the server's default), `android_profile` a shape. Off: running devices stop at once (`by` `user`, `reason` "Android devices were turned off for this project"), disks kept until the chats are done; on: a running chat gets the tools at its container's next start |
| `POST /projects/{id}/resources/android/prepare` (`{machines?}`) | Prepare now: the project's version and shape on its machines that can run devices |
| `GET /resources/setup` | `android`: `{keep, versions, machines, license, license_accepted, profiles}`; `versions` `[{api, name, download, default?}]`; `machines` `[{machine_id, machine, online, capability, bytes, items, versions}]` (`capability` nested as everywhere: `{android: {tier, …}}`), `versions` per API level `ready`, `preparing`, `failed`, `missing` or `cant` |
| `POST /resources/setup` (`{kind: "android", accept_license?, apis?, machines?}`) | Set up these versions (default: the kept ones) on every machine that can |
| `GET`/`PUT /settings/resources` | `android_keep`: the API levels kept ready on every machine (a machine that says hello sets them up); `android_idle_quiet_min` (0 to 120, default 5; 0: off): a device stops after this long without adb use while its chat isn't working |
| `DELETE /machines/{id}/resources/shared/android-<api>` | Remove a version from a machine (`409` while a device of it runs; stopped devices on it are freed); `android-emulator` removes every version |
| `PUT /machines/{id}/resources/android-limit` `{limit}` | The machine's **Android devices at once** (0 to 64; 0: no limit). A start past it is refused to the agent with the chats holding them; three in an hour make a notice (cause `limit`) |

**Refusals** a device's network makes reach the chat as `egress_blocked` with `via: "device"` (the platform's own background hosts are not reported).

<!-- source: internal/core/devices.go; internal/chatdev; internal/api/resources.go -->

### Agents' browser

Additive within API level 2, like the two sections above. **Detect it** by `capability.browser` on a machine of `GET /machines`; a server without it has none, and the client shows nothing of this section.

A chat's **browser** is a resource of kind `browser`: a Chrome of the chat's own, sandboxed, running headless beside its container on its machine. Its agent drives it over the DevTools protocol at `127.0.0.1:9222` in its container (Playwright's `connectOverCDP`, Puppeteer's `connect`, or its own CDP client); the first such request starts it (a bare connection doesn't), and `switchboard_browser_start` starts it with options. It is agents' only browser (the image has none). Its name is **Browser**, its icon Lucide's `app-window`, its detail line "Chrome 159". Everything in "Chat resources" holds for it (the object, Stop, Free disk, the events); what differs:

- `detail` (kind `browser`): `{chrome, shape, width, height, viewers, held, webgl, start_ms?, control?}`:

  | Field | Type | Meaning |
  |---|---|---|
  | `chrome` | string | Chrome's version: the running one's, else the one its next start gets (`159.0.8154.112`) |
  | `shape` | string | `desktop` (1280×800, the default), `laptop` (1440×900), `tablet` (820×1180); `""` or an unknown one: show `width`×`height`. (No phone shape: headless Chrome widens a window that narrow, so a phone's viewport is a per-page setting the agent's client makes) |
  | `width`, `height` | int | Its pages' viewport in CSS pixels |
  | `viewers` | int | How many watch it now |
  | `held` | bool | The user stopped it (**Stop**): the agent's next debugging request doesn't start it, only the agent's `switchboard_browser_start` does. Show "Stopped by you" on a stopped row with it |
  | `webgl` | bool | Software WebGL is on for it (the project's switch, at its start) |
  | `start_ms` | int, optional | Its last start's time |
  | `control` | string, optional | `user` while a viewer is in control of it ([Take control](#take-control)); absent otherwise. Show "in control" on the row |

- `progress.step` while `preparing`: `root` (its machine builds the browser's root folder from Switchboard's image, once per machine and Chrome version: `unit` `steps`, `total` 0) and `chrome` (Chrome's download: `unit` `bytes`). A start after that is about a second.
- `memory` `{used, limit}`: `limit` the server's **Memory per browser** (2 GiB by default). `disk.own` its profile, downloads and uploads (capped by **Disk per browser**, 2 GiB by default; past it the browser is `failed` with that reason and doesn't start until it's freed or the agent starts it `fresh`); `disk.shared_id` `browser-root`.
- `stops.rule` `idle`: it stops after `after_s` seconds without the agent's use (5 minutes while its chat isn't working, `browser_idle_quiet_min`; 20 minutes during a turn; a watched browser waits up to 30 minutes), or with its chat. `text` says which.
- `by`: `idle`; `agent` (the agent stopped it, or its client closed Chrome: the next debugging request starts it again); `user` with `reason` "you stopped it" (**Stop**: `held` follows) or "the browser was turned off for this project"; `error` with `reason` (its memory cap, its disk cap, Chrome's crash: the agent starts it again); `chat`, `machine` as for every resource. Show `reason` as it comes.
- **Watch** on a `running` row opens the viewer ([The live screen](#the-live-screen), `kind` `browser`).

**Shared items** of a machine: `browser-root` (kind `browser-root`): the root folder every browser of the machine runs from, Chrome included, with `chrome` (its Chrome's version), `state` (`preparing` with `progress`, `ready`, `failed` with `reason`), `disk` (about 1 GB) and `used_by` (browsers running from it). `DELETE /machines/{id}/resources/shared/browser-root` removes it (`409` while a browser runs; the next start builds it again). A root of an older Chrome goes by itself once no browser runs from it.

**Capability** `capability.browser`: `{tier, reason?, fix?, docs?, limit, chrome, control}`; `tier` `browser` (browsers run here) or `none` with `reason` (show as is: "Chrome's sandbox needs user namespaces, and …", "Docker isn't there to build the browser") and `docs` (the how-to's "What a machine needs"); `fix` `apparmor` when the machine's AppArmor needs Switchboard's profile (Ubuntu 24.04 and later) and its agent runs as root, so **Set up** (`POST /machines/{id}/resources/setup` `{kind: "browser"}`) can write and load it: show first "Set up adds an AppArmor profile, switchboard-browser, which lets Switchboard's browser units (and any local program that asks for it by name) use user namespaces, as Ubuntu's own profiles for browsers do." On a machine whose agent isn't root there is no `fix`: the `reason` says what its administrator does (the how-to's commands), and **Check again** probes it afterwards. `limit`: the machine's **Browsers at once** (0: no limit, the default). `chrome`: the version its browsers get. `control`: `true` when the server and that machine offer [take control](#take-control) (every machine this server pairs with, once its browsers run there); `false`: no **Take control** button. A machine that hasn't reported yet (offline since the server started, or on an older Switchboard, which this server doesn't pair with) reads `tier` `none` with a `reason` that says so.

**Not on such a machine:** a chat there has no browser: its tools are listed and answer the machine's reason at once, its prompt says there is none, and a request to `:9222` is answered `503` with the same reason. Web screenshots, web recordings and browser tests answer the reason; graphics, motion videos and HTML to PDF still work (they render on their own, inside the chat).

**The project's switch.** `GET`/`PATCH /projects/{id}` `{browser, browser_shape, browser_webgl}`:

| Field | Reads | `PATCH` takes |
|---|---|---|
| `browser` | `on` or `off`, with `browser_default` (`true`: the project never set it and follows the server's **Browser for agents**) | `on`, `off`, or `""` (the default again). Off: its chats have no browser (no tools, nothing at `:9222`); running ones stop at once (`by` `user`, `reason` "the browser was turned off for this project"), their profiles kept until the chats are done; each agent whose browser ran is told once. On: a running chat gets it at its container's next start |
| `browser_shape` | `desktop`, `laptop` or `tablet` (`""` reads `desktop`) | one of them, or `""` |
| `browser_webgl` | bool, `false` by default | `true` or `false`: software WebGL in the project's browsers (slower, more CPU; for pages that need a WebGL context) |

The shape and WebGL hold from each browser's next start on this server; on another machine a debugging request starts the browser with the options its chat's container start brought (the agent's `switchboard_browser_start` and the user's **Start** always use the project's as they are now).

New chats of a project with the browser on prefer a machine whose `capability.browser.tier` is `browser` (a preference in placement's score, about as strong as a machine that has the project's image already: a busy machine that can run it can still lose to an idle one that can't, and a chat is placed where none can; a machine that hasn't reported its capability yet isn't counted out).

**Calls** besides those of "Chat resources":

| Call | Answer |
|---|---|
| `POST /projects/{id}/resources/browser/prepare` (`{machines?}`) | Prepare now: builds the browser's root on the project's machines that can run it |
| `GET /resources/setup` | `browser`: `{on, chrome, memory_gb, disk_gb, idle_quiet_min, shapes, machines}`; `shapes` `[{id, width, height}]` the shapes offered, the default first; `machines` `[{machine_id, machine, online, capability, state, bytes, items, running}]` (`capability` nested: `{browser: {tier, …}}`), `state` `ready`, `preparing`, `failed`, `missing` or `cant`, `running` its browsers running now |
| `POST /resources/setup` (`{kind: "browser", machines?}`) | **Set up**: builds the root on every machine that can run browsers (or those named) |
| `POST /machines/{id}/resources/setup` (`{kind: "browser"}`) | **Check again** / **Set up again**; with `fix` `apparmor` on a machine whose agent is root, writes and loads the AppArmor profile first |
| `GET`/`PUT /settings/resources` | `browser_on` (bool, default `true`): **Browser for agents**, the default of every project that hasn't set its own switch (turning it off is the switch-off of every such project); `browser_memory_gb` (1 to 8, default 2): **Memory per browser**; `browser_disk_gb` (1 to 20, default 2): **Disk per browser**; `browser_idle_quiet_min` (0 to 20, default 5; 0: only the 20-minute rule): a browser stops after this long without use while its chat isn't working. The caps apply from each browser's next start on this server; on another machine, from its chat's next container start (a chat's options travel with it) |
| `PUT /machines/{id}/resources/browser-limit` `{limit}` | The machine's **Browsers at once** (0 to 64; 0: no limit). A start past it is refused to the agent with the chats holding them; three in an hour make a notice (cause `limit`). A change holds for the machine's next starts |
| `POST /threads/{id}/resources/browser/start` | **Start** on a stopped row of a live chat: starts it with the project's options and ends the hold of the user's own **Stop** (a browser that runs is answered as it is). `409` the project's browser is off, or the chat isn't running; `400` with the reason when the machine can't run one or is at its **Browsers at once** |
| `GET /threads/{id}/resources/browser/screen` | The live view ([The live screen](#the-live-screen)) |
| `POST /threads/{id}/resources/browser/control`, `POST /threads/{id}/resources/browser/input` | [Take control](#take-control): take and hand back, and the input while in control. Same required header as the stream |

**Refusals** the browser's network makes reach the chat as `egress_blocked` with `via: "browser"`, coalesced: one per host in 10 minutes and at most 10 hosts a minute (what is past that is counted in one `resource_note` line, "The browser's pages asked for 12 more hosts …"), Chrome's own background hosts not at all. Only a host the agent navigated to is askable (the network question's card); a page's own requests to other hosts are reported, not asked. The transcript's `resource_note` (`kind` `browser`) says when it stopped by itself or failed.

**Storage** (`GET /machines/{id}/storage`): a `browser` line per chat (`clean` `resource_disk`, refused while it runs) and the machine's `browser-root` (`resource_shared`, refused while a browser runs).

<!-- source: internal/core/browser.go; internal/chatweb; internal/api/resources.go -->

### The live screen

A view of a chat's running Android device's screen, or of its browser's page (kind `browser`: [below](#the-browsers-live-view)), **view only** (no input, no sound, no clipboard). Offered on a device or browser row that is `running` (**Watch**).

`GET /api/v1/threads/{id}/resources/android/screen` with the `Switchboard-Client-Api` header (required: `400` without it, so a web page can't read the stream). Before the stream: `404` no such chat or device, `409` the device isn't running, `429` four watch it already, `503` its machine isn't answering. Then `200`, `Content-Type: application/vnd.switchboard.screen`, a stream of records until the device stops or the client closes it:

| Record | Payload |
|---|---|
| one byte `M`, a 4-byte big-endian length, JSON | `{width, height, rotation, device_width, device_height, max_fps, viewers}`: the frames' size from now on, the screen's rotation (0 to 3: 0°, 90°, 180°, 270° from the device's natural orientation; for information: the frames are already upright), the device's own size, how many watch. Again when any of it changes (a turn sends it before the first turned frame) |
| `F` | 8 bytes big-endian: the capture time in ms since the epoch; then a JPEG |
| `K` (empty) | Keep-alive, every 5 s without a frame |
| `E` | `{reason, by?}`: the end ("the device stopped", "4 are watching already", "can't read the device's screen", "the screen's stream was cut"); the last record. Every stream the server ends has one, also when the device went between the answer's headers and the first record (then with the device's own reason); a stream that ends without it was cut on the way (the network), or the client didn't read a record for 30 s (the server gives a viewer that stops reading its place back): look at the device's state again before offering to watch again |

**Frames are upright**: when an app or setting turns the device's screen, the server turns the frames with it (it asks the chat's own adb for the rotation every 2 s while someone watches), so the frames' `width` and `height` swap and a client just shows them. Until the server has seen the turn, frames still come as the device drew them before it: sideways for a moment. That is usually under 2 s (the question's interval; it answers in about 0.1 s); a question that meets the agent's own adb at work waits for it, up to 4 s before it gives up and the next one starts, so a turn can show sideways for up to about 6 s then. A frame comes at most 5 a second while the picture changes, about once a second after 3 seconds still, and not at all while nothing changes (a still screen shows its last frame: a newcomer gets it at once). A client shows the latest frame scaled to fit (never upscaled past 2×), the count of viewers, and closes the stream when its window or view is hidden or closed. Nothing a client sends reaches the device. The `viewers` count is also on the resource's `detail`.

#### The browser's live view

`GET /api/v1/threads/{id}/resources/browser/screen`: the same stream, header and refusals (`409` the browser isn't running), a cap of four viewers of its own (a chat's device and browser each have four), and Chrome's page instead of the device's screen. A browser's viewer can also [take control](#take-control) of the page (the `C` record says who is in control). What differs:

| Record | Payload (kind `browser`) |
|---|---|
| `M` | `{width, height, css_width, css_height, url, title, tabs, chrome, max_fps, viewers, n, viewer?, dialog?}`: the frames' size in pixels; the page's size in CSS pixels (frames are scaled down to a long edge of 1280 at most); the page shown (`url` by the address rules below; `title`, "" for an untitled page or one whose title is its address); `tabs` the browser's pages; Chrome's version (digits and dots, or ""); `n` the picture's number: it goes up only when the page shown or the frames' size changes (take control will name it: an input for another `n` is dropped), not for a new title, address or count; `viewer` this stream's id, in its first `M` only (take control names it); `dialog` `{type, text}` while a JavaScript dialog is open on the page shown (`type` `alert`, `confirm`, `prompt` or `beforeunload`; `text` the page's words, plain text, at most 200 characters; absent when none is open: the page is blocked meanwhile and sends no frames). No `rotation` or `device_*`. Again whenever the page shown, its size, its address or title, or a count changes: before the first frame of a new page |
| `F` | As for the device: the page's frames, at most about 10 a second while it changes, none while it's still |
| `A` | One line of the **action log**, what the agent did in its browser: `{t, kind, by?, text?, x?, y?, url?}`. `t` ms since the epoch. `text` is **the whole line, ready to show**: "clicked 'Sign in'", "typed 12 characters into 'Email'", "typed into a password field", "pressed Enter ×2", "scrolled down", "3 scripts run", "went to https://x.test/reset?token=…", "blocked tracker.example · not in the project's allowlist"; it never holds what was typed (a count at most: none for a password field, for a field the keys may have gone to a password one from, or for one the server couldn't name), a script's source or an address's query values. `kind` says what the line is, for its icon: `navigate` (`url` the address), `click` (`x`, `y` in the frame's pixels, when known: draw a ring there), `type`, `key`, `scroll`, `script`, `shot`, `tab`, `dialog`, `download`, `blocked`, `more` (lines held back, "…and 12 more", or "3 commands the log couldn't read"). Another `kind` (a newer server's or machine's): show its `text` with a generic icon. `by`: absent for the agent's lines; `you` for what this app did while it was in control; `user` for what another viewer did in control. A user's line never holds what was typed, not even a count ("typed into 'Email'", "pasted into 'Email'"). The server sends the log's last 200 lines to a viewer that joins, then each as it happens, at most about 20 a second (the rest counted in one `more` line). Strings are the page's words, re-encoded and clipped by the server (`url` 300, `text` 200 characters): **show them as plain text only**, never as rich text or links |
| `C` | Who is in control: `{held, you, idle_s, reason?}`. First in every stream, again whenever control changes, and every 5 s ([Take control](#take-control)) |
| `K`, `E` | As for the device; `E`'s `reason` names the browser ("the browser stopped") |

**Addresses** (`M.url`, `A.url`, and an address in `A.text`): no user or password and no fragment; a query keeps its names, each value shown as `…` (`https://x.test/reset?token=…`; a value without a name is `…`: `/unsubscribe?…`); an address that isn't `scheme://host/path` shows its scheme only (`data:…`, `blob:…`, `javascript:…`, `view-source:…`, `mailto:…`), an `about:` page its name (`about:blank`); one longer than 4 KiB, or one that can't be parsed, shows as `scheme://host/…`; at most 300 characters (a longer one ends with `…`). The server holds a machine's addresses to the same rules.

Clients skip record types they don't know, so a viewer written for the device shows a browser's picture as it is. When the browser stops, the stream ends with `E` (`by` as the browser's stop: `user`, `idle`, `agent`, `chat`, `machine`, `error`; `limit` when four watch already): show the reason in place of the picture. Nothing a viewer sends reaches the browser except the input of the viewer in control ([Take control](#take-control)).

<!-- source: internal/core/screen.go; internal/core/browserscreen.go; internal/sidecar/screen.go; internal/sidecar/browserrec.go (BrowserFilter, ViewerURL); internal/chatweb/view.go, actions.go (the lines and shownURL); internal/api/resources.go -->

#### Take control

A viewer of a chat's browser can **take control**: its pointer, wheel, keys and text go to the page shown, in that chat's browser, until it **hands back**. One viewer at a time; every viewer sees who is in control. Offered when the browser's machine has `capability.browser.control` `true`; additive within API level 2 (no level is raised). Android devices have no such routes (`404`).

The live view stays a one-way stream. Input goes up beside it, one message at a time, on two routes, each with the required `Switchboard-Client-Api` header (`400` without it: a web page can't send it, so no page on the user's computer can forge input):

**`POST /api/v1/threads/{id}/resources/browser/control`**

| Body | Answer |
|---|---|
| `{action: "take", viewer}` | `200` `{control, idle_s}`: `control` the token every input message carries (keep it in memory only), `idle_s` 300. `viewer` is the id from this app's live stream's first `M`: control belongs to that stream. Answered once the launcher beside the browser has control (on another machine that can take a second or two: show the button as busy), never before |
| `{action: "take", viewer, control}` | Taking it back after a reconnect: `control` the token this app holds, `viewer` its new stream's id. Answered as a take, with the same token, while control is still this app's (a stream that went comes back within 10 s) |
| `{action: "release", control}` | **Hand back**: `200` `{control: "", idle_s: 0}`. A token that isn't in control any more is answered the same (nothing to hand back) |

Refusals (the `error` text is for the user, shown as it comes): `409` "another viewer is in control"; `409` "the browser isn't running"; `400` "watch the browser first" (`viewer` isn't a live stream of this chat's browser); `400` "this machine can't hand over its browser" (`capability.browser.control` false); `503` "the browser's machine isn't answering"; `404` no such chat, or a chat without a browser.

**`POST /api/v1/threads/{id}/resources/browser/input`** `{control, seq, m, events}` → `204`.

- `seq`: a number this app counts up per message, from 1 after each take. A message whose `seq` isn't above the last one taken is answered `204` and dropped: a retry never clicks twice. Send the next message only once the last is answered; at most one every 33 ms, pointer moves merged to the last.
- `m`: the `n` of the `M` record of the frame the app shows. Coordinates are in **that frame's pixels** (`width` × `height`, not the page's CSS pixels: the server maps them). A message for another `n` (the page shown was replaced, resized, or a pop-up took its place) is dropped as a whole, after its `204`: nothing lands on a page the user wasn't looking at.
- `events`: 1 to 64, done in order. `mods` is a bit mask: Alt 1, Ctrl 2, Meta 4, Shift 8 (0 when absent). `x`, `y` are numbers, clamped to the frame.

| `type` | Fields | Does |
|---|---|---|
| `move` | `x`, `y`, `mods?` | The pointer moves (with the buttons held down: a drag) |
| `down`, `up` | `x`, `y`, `button` (`left`, `middle`, `right`), `count?` (1 to 3: a double click is `down`/`up` with `count` 2), `mods?` | A button is pressed, released |
| `wheel` | `x`, `y`, `dx`, `dy` (CSS pixels, −10000 to 10000; positive: right, down), `mods?` | A wheel or two-finger scroll |
| `key` | `down` (bool), `code`, `key?`, `mods?`, `repeat?` | A key from the table below, pressed or released. `code` is the physical key (the DOM's `code`) and picks the table's row. For a character key `key` is the character it gives with this keyboard's layout and `mods` (one printable character: `a`, `A`, `ä`, `@`); without Ctrl, Alt or Meta that character is typed. A named key's `key` is ignored |
| `text` | `text`, `paste?` (bool) | Committed text, typed into the focused field as is: an input method's result, a dead key's letter, a phone keyboard's word, a character from a key outside the table. **Paste** is `text` with `paste` true: the app reads the user's clipboard only on an explicit paste (Ctrl+V, Shift+Insert, the Paste button) and sends it. At most 16 KB of UTF-8 an event |
| `touch` | `phase` (`start`, `move`, `end`, `cancel`), `points` `[{id, x, y}]` (1 to 5; `id` 0 to 31; none for `end` and `cancel`) | Touch, for a shape with touch (`tablet`): Android sends taps 1:1 there, and mouse events on the others |
| `nav` | `to` (`back`, `forward`, `reload`) | The navigation row |
| `go` | `url` | The address line: an `http` or `https` address, at most 4 KB (the app adds `https://` to one without a scheme; another scheme is refused, and so is an address with a user or password in it, `https://user:pass@host/`). It goes through the chat's network rules, as the agent's own navigations do: a refused host shows as it does for the agent |
| `dialog` | `accept` (bool), `text?` (a `prompt`'s answer, at most 4 KB) | Answers the JavaScript dialog `M.dialog` shows: OK (`accept` true) or Cancel |

**The keys** (`code`): `KeyA` to `KeyZ`, `Digit0` to `Digit9`, `Minus`, `Equal`, `BracketLeft`, `BracketRight`, `Backslash`, `Semicolon`, `Quote`, `Backquote`, `Comma`, `Period`, `Slash`, `IntlBackslash`, `Space` (character keys); `Enter`, `Tab`, `Escape`, `Backspace`, `Delete`, `Insert`, `ArrowUp`, `ArrowDown`, `ArrowLeft`, `ArrowRight`, `Home`, `End`, `PageUp`, `PageDown`, `F1` to `F12`, `ShiftLeft`, `ShiftRight`, `ControlLeft`, `ControlRight`, `AltLeft`, `AltRight`, `MetaLeft`, `MetaRight` (named keys). Any other key's character goes as `text`; a key without one (media keys, Print Screen) isn't sent. Shortcuts the app keeps for itself are never sent (the desktop app's hand back, Ctrl+Alt+Escape; paste is sent as `text`). When control ends the server releases every key, button and touch still held down for the user (the app needn't send their `up`), and it does the same whenever the picture changes (a new `n`: another page shown, or a new size), since the app's `up` for the old picture is dropped; when the app's window or view loses focus while in control, it sends the `up` of what it holds itself.

**Bounds**, checked by the server and again beside the browser: a message is at most 128 KB as sent and 64 events (so a text event's 16 KB of UTF-8 always fits, whatever its JSON escapes make of it: quotes, newlines, control characters); 60 messages a second per holder (past it `429` "too fast", the message dropped, never queued); text 16 KB an event and 256 KB a minute (past it `429` "too much text at once"); an unknown `type`, a `code` outside the table, a missing or wrong field, a `go` that isn't http(s) or that carries a user or password: `400` "not an input message Switchboard can send", **nothing of the message done**. Unknown members are ignored. Input is never logged, by the server, the machine or beside the browser: it can hold passwords.

Other answers: `409` "you're not in control" (the token isn't in control: it lapsed, was handed back or the browser stopped; the `C` record says why), then stop sending and show the state.

**The `C` record** `{held, you, idle_s, reason?}`, in every viewer's stream: first in the stream, again whenever control is taken, handed back or lapses, and every 5 s. `held`: a viewer is in control; `you`: it is this stream's (this app); `idle_s`: seconds left, at the record's writing, before control lapses without input (it counts down from 300 and starts again with each message; show a countdown in the last 30 s); `reason`, in the record that says control ended, to the stream that held it, as plain text: "you handed it back", "5 minutes without input", "your view of the browser closed", "the browser stopped", "the browser's machine isn't answering".

**Control ends** when the app hands back; when its stream has been gone for 10 s (a reconnect within that keeps it: take it again with the token, above); after 5 minutes without input; when the browser stops (**Stop**, its chat stopped, done, archived or deleted, a crash); when the machine's agent restarts or the machine goes offline. There is no stealing: another viewer waits, or presses **Stop browser**.

**The page under control.** The cast stays on the page control was taken on (the agent acting in another tab doesn't move it). A page the user's click opens (a sign-in window, a `target=_blank` link) becomes the picture, with a new `M` first; when it closes, the picture goes back to the page that opened it. While a JavaScript dialog is open the page is blocked: `M.dialog` has its text; show it as plain text with OK and Cancel (`prompt`: a field) and send a `dialog` event. A file chooser opens nothing in this browser (uploading from the user's computer comes later).

**The address line while in control** is the user's to edit: it starts empty, with `M.url` beside or under it as it reads (query values are `…` there: never prefill it, the real address has values there). Show the `M.url` **host in full** while in control (elide the path, never the host): a page can't paint the address line, and the host is what says where a sign-in goes. The control bar says the whole time: "What you type goes to this page and to this chat's agent."

**The agent while the user is in control.** It is told, in fixed text, at its next step (or with its next turn): on take, "The user took control of this chat's browser. Don't click, type or navigate in it until they hand it back; reading the page and screenshots still work."; on hand back (or a lapse), "The user handed the browser back." Nothing of the page is in either. Its clicks, keys, text, touches and navigation (`Input.*`, `Page.navigate`, `Page.reload`, `Page.navigateToHistoryEntry`, `Page.setDocumentContent`, `Page.close`, `Page.crash`, `Target.closeTarget`, `Target.activateTarget`) and its answer to a dialog (`Page.handleJavaScriptDialog`: the dialog is the user's to answer) on the page under control, its pop-ups and their frames are answered with the CDP error "the user is in control of this browser" instead of being done, however they are sent (in one WebSocket frame or several, directly or inside `Target.sendMessageToTarget`); Chrome's HTTP `/json/close` and `/json/activate` for that page aren't passed on. A DevTools message that can't be read while the user is in control (past 1 MB, binary, compressed, or not the JSON Chrome's own tools write) ends that DevTools connection (close code 1008, the same words) instead of passing unread; the agent's tool connects again. Reading, scripts and screenshots work, and other tabs are its own. `switchboard_browser_status` answers `control: "user"`. No agent, coordinator or Operator tool can take control.

**The action log** marks the user's actions with `by` (`you` in the holder's own stream, `user` in the others'): "clicked 'Sign in'", "typed into 'Email'", "pasted into 'Email'", "typed into a password field", "pressed Enter", "scrolled down", "reloaded the page", "went to https://x.test/…" (the address line, back and forward): the app writes "You" or "A viewer" before it and draws its rings in a second colour. Never the text typed or pasted, nor a count of it.

**What the user signs in to while in control belongs to that chat's agent**: it can read the page and its cookies, and the sign-in stays in the chat's browser profile until the chat is done, archived or deleted, or its disk is freed. Any paired device can take control of any chat's browser (the access-decisions register, 2026-12-15).

<!-- source: internal/core/browsercontrol.go; internal/sidecar/browserinput.go (the events, the key table, the bounds); internal/chatweb/control.go (dispatch, mapping, the agent's refusals); internal/machine/browser.go (the input stream); internal/api/resources.go -->

### Preferences kept on the device

| Key | Where | Type | Meaning |
|---|---|---|---|
| `sidebar/collapsed` | QSettings | list of project ids | Collapsed projects |
| `chat/showDetails` | QSettings | bool, default false | **Show every tool call and thought** |
| `ui/colorPicker/recent` | QSettings (`ui/` prefix via `pref`); Android: `colorPicker/recent`, comma-separated | list of `#rrggbb[aa]`, newest first, at most 8 | The colour picker's recent colours ([Hex colours](#hex-colours)) |
| server URL | file `$XDG_CONFIG_HOME/switchboard/server` | text | The chosen server |
| this computer | file `$XDG_CONFIG_HOME/switchboard/local` | empty | Use the local server |
| attachment cache | `<cache dir>/attachments` | files | Downloads and pasted pictures, 14 days |

Kept in memory only (lost on restart): unread marks, ask-card drafts, open archives and their searches, each chat's waiting files and the composer's grants. Everything else (projects, chats, memory, settings) lives on the server, so every device shows the same.

<!-- source: Sh1d0w/switchboard:src/backend.cpp:49-51, 63, 97-103, 140-154, 269-290, 807, 1069-1072, 1228-1235; Sh1d0w/switchboard:src/TodoPanel.qml:11-34; Sh1d0w/switchboard:src/backend.h:268, 284-288 -->

### Desktop-only parts

These are part of the desktop app, not of the contract:

- Setting up a server or a pool machine over SSH, and starting a server on this computer (`swbctl setup --json`, read by `HostSetup` and `SetupProgress.qml`).
- Getting and checking the pinned `swbctl` (`Swbctl`), and **Update server** with it (`swbctl release fetch`, then the uploads).
- Keyboard shortcuts (desktop): Ctrl+E switcher (coordinators and agents at work, every project), Ctrl+P the open project's and chat's actions, Ctrl+D Dashboard, Ctrl+O Operator, Ctrl+A Automations (select all in a text field), Ctrl+M Settings › Machines (owner), Ctrl+, Settings, Ctrl+? or F1 help, Esc close or back, Ctrl+Q quit. No other window keys. Settings and Automations are pages over the current view, not dialogs: Esc goes back to it. In a dialog Tab goes round its controls, Up/Down move through a list and Esc closes it ([Keyboard shortcuts](keyboard-shortcuts.md#in-a-dialog)).

<!-- source: Sh1d0w/switchboard:src/hostsetup.h; Sh1d0w/switchboard:src/swbctl.h; Sh1d0w/switchboard:src/Welcome.qml:131-157, 221-239; Sh1d0w/switchboard:src/Main.qml:61-95; Sh1d0w/switchboard:src/HelpOverlay.qml:32-40 -->

## 5. Code blocks

:::note Merged
Code blocks were merged into `master` after this section was written from the branch
(commit `0f9e33e`). Master has later fixes (`8340c06`: a linear highlighter, touchpad
scrolling, fold state kept per message; later, long lines always wrap). Re-check the details below against
`Sh1d0w/switchboard:src/CodeBlock.qml`, `CodeState.qml`, `RichMessage.qml` and `CopyButton.qml`.
:::

### Code blocks in answers

<!-- source: branch worktree-agent-aae02617777400e07, commit 0f9e33e (0f9e33edbb5bfea7847693e38e9b31c1058464a4): Sh1d0w/switchboard:src/markdown.h, markdown.cpp (Markdown::split, Markdown::segments, Markdown::highlight, Markdown::cached, Markdown::themeChanged), RichMessage.qml:1-123, CodeBlock.qml:1-190, CopyButton.qml, clipboard.h, highlighter.h, highlighter.cpp (aliases, languageId, Palette::make, toHtml), MessageDelegate.qml -->

An assistant answer is split into **prose** and **code** segments; prose is rendered as markdown, each code block as its own block with an in-house highlighter.

**Splitting** (`Markdown::split`):

- Fenced blocks: ```` ``` ```` or `~~~`, three or more, indented at most three spaces. A backtick fence's info string can't contain a backtick. It closes with the same character, at least as many, and nothing after but spaces. The body is de-indented by the fence's indent. An unclosed fence runs to the end (`closed` false).
- Indented blocks: four columns or more, after a blank line, outside a list; trailing blank lines go back to prose.
- While streaming, a last unfinished line that may still open or close a fence is held back, so prose doesn't flip to code and back.
- Tables: a header row, then a delimiter row with as many cells (an escaped `\|` or a pipe in inline code stays in its cell); its rows run to a blank line or a line with no pipe. A table in a list item stays at the item's depth (its `indent`, 40 px per level). While streaming, a header row that is the last line so far, or one whose delimiter row is still arriving, is held back, so it doesn't show as text first.
- `segments()` returns `[{kind: "md", md, keep}, {kind: "code", lang, code, closed, lines}, {kind: "table", md, keep, indent}]`. Rendered prose, tables and highlighted code are cached (all caches cleared together past 8 million characters, and on a theme change).

**The highlighter**: one linear pass, no regular expressions; per-language keywords plus generic rules for strings, comments, numbers, calls, types and constants. Unknown languages get the generic rules. Language ids from the fence's first word (`{.python}`, `python{…}`, `js:app.js` all work), with aliases: `bash` (sh, shell, zsh, fish…), `console`, `go`, `javascript` (js, jsx, node…), `typescript` (ts, tsx…), `json` (jsonc, jsonl…), `python` (py…), `yaml`, `toml`, `dockerfile`, `sql` (postgres, mysql, sqlite…), `c`, `cpp` (c++, hpp, cuda…), `qml`, `markdown`, `diff` (patch), `ini` (env, conf, systemd…), `html` (xml, svg, vue, svelte…), `rust`, `java`, `kotlin`. Diff lines get green/red backgrounds. At most 100,000 characters are highlighted per block; the rest is plain.

**Minified lines**: a line longer than 2000 characters is shown only up to 2000, followed by "  … N more characters" in the comment colour, so layout doesn't stall. Copying still copies the exact code.

**Theme recolouring**: the palette is built from the theme (keyword magenta, type cyan, function blue, string green, number and constant orange, comment muted italic, …). Each colour is blended toward the foreground until it has enough contrast on the code background (4.0, or 3.2 for comments and prompts). On a theme change the caches are dropped, a `revision` counter is bumped, and every answer re-renders with the new colours.

**The block** (`CodeBlock.qml`): a surface a shade darker than the chat; a header with the language in small caps ("text" when none, "c++" for cpp) and a labelled **Copy** button (the exact code). Code never scrolls sideways: long lines wrap at the block's width (Qt's `WrapAtWordBoundaryOrAnywhere`: at a space when the line has one, anywhere in a longer word), the code's line breaks and indentation stay (a tab to the next 4-column stop: `tabStopDistance` 4 × the average character width; Android expands it to spaces for display only), and a wrapped line goes on at the left edge. A selection copies the code without the wrapping's breaks; Copy gives it exactly, tabs included. A wheel over a block is the chat's. A block taller than 20 lines as they show (wrapped) folds to exactly its first 20 lines as laid out (`Markdown::linesHeight`; Android counts the laid-out lines the same way, on any screen density) with a fade and "Show all N lines" (more than 20 lines of code: only the first 20 are laid out) or "Show all" (fewer lines, wrapped past 20), and "Show less". Folding is decided from the block's size as it lays out, so a block streaming in folds once it passes 20 lines and only grows. While an answer streams the caret follows the end, inside the block too (after "Show all" when the end is folded away). Android folds a streaming block the same way (its caret stays under the answer).

**Tables** (`TableBlock.qml`; `Markdown::tableDocument`, `tableLayout`): one selectable text holding the table alone (no grid in it), in an outlined box with the theme's corner radius, as wide as the table needs. The box draws a header band (top corners rounded with the box), a slightly stronger line under the header, thin lines between rows and a faint highlight on the row under the pointer, from the rows' positions in the laid-out text. Cells are padded 12 px across and 7 px down; the header is semibold in the strong colour; numbers in right-aligned columns use tabular figures. Text is the body size less one. Columns get fixed widths, worked out for the width available: each as wide as its widest line when they all fit; otherwise, when columns at least 10 em wide (or their longest word, or their whole text if shorter) fit, the long ones wrap and share out what is left; otherwise each takes its text's width up to 22 em (long text wraps there, a long word keeps its width) and the table scrolls sideways, with a slim scroll bar; Shift + wheel, or a mostly sideways gesture, moves it, and any other wheel goes on to the chat. The columns are worked out again when the chat's width changes (in 8 px steps). Tables drawn in rendered text instead (cards, advice, artifacts, memory, a table in a quote) get a 1 px single grid in the theme's line colour at half strength, cells padded 10 × 5 px, a semibold strong header and 12 px after. Android sizes columns with the same rules (`tableColumnWidths`; 140 dp and 260 dp) in a box with its usual 12 dp corners, without the hover row.

**Copy buttons**: copy exactly the given text to the clipboard; the icon turns into a check and says "Copied" for 1.5 s (beside the icon on code headers; in a small rising pill elsewhere). Every user message has a hover **Copy message** button beside its bubble, and every finished assistant answer has one beside its last line (in the margin when there's room); it copies the message's markdown.

Streaming: the answer is re-split at most every 120 ms; segments update in place, so a block keeps its scroll, selection and copy state.
