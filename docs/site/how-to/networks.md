---
title: Choose the server's network
description: Reach the control plane over Tailscale, Headscale, your own WireGuard, NetBird, ZeroTier or Nebula mesh, an SSH tunnel or a mesh-bound reverse proxy, and why a plain LAN or a public proxy is never supported.
sidebar_position: 1.5
tags: [how-to, network, security, setup]
---

# Choose the server's network

Switchboard has no accounts: a **paired device's token controls the server**, and the network you
put it on keeps everyone else from trying. Every supported way is a private mesh of your own devices
(or this computer only), and nothing else can reach the server.

<!-- source: internal/daemon/network.go; internal/listen/check.go; internal/listen/mesh.go; internal/api/network.go; internal/setup/setup-host.sh -->

| Network | Setup does | How other devices connect | Machines join |
|---|---|---|---|
| [Local only](#local-only) | nothing extra | they don't (this computer only) | no (or over an SSH tunnel) |
| [Tailscale](#tailscale) | installs Tailscale, signs in, `tailscale serve` | `https://<server>.<tailnet>.ts.net` | yes, over HTTPS |
| [Headscale](#headscale) | Tailscale signed in to your Headscale server; HTTPS if it has certificates, else a listener on `tailscale0` | `https://<name>` or `http://100.x.y.z:7777` | yes |
| [Another mesh](#wireguard-netbird-zerotier-nebula) (WireGuard, NetBird, ZeroTier, Nebula) | checks the interface you name, listens on it only | `http://<mesh address>:7777` | yes, over the mesh |
| [SSH tunnel](#ssh-tunnel) | listens on `127.0.0.1` only | `ssh -L`, then `http://127.0.0.1:<port>` | each machine runs its own tunnel |
| [Reverse proxy bound to the mesh](#reverse-proxy-on-the-mesh) | you set it up | `https://<proxy name>` with a real certificate | yes, over HTTPS |

In the app: **On a server → Network** picks one of the first five (Local only is **On this
computer**). From a terminal: `swbctl setup server <ssh-target> --network tailscale|headscale|mesh|local`
(or `swbctl setup` for the wizard; see [swbctl](../reference/swbctl.md#setting-up)). By hand, on
the server: `setup-host.sh server [network]`. Settings → Server shows which network
the server is on, its addresses and its listeners; it's **read-only**, because the network
changes only from the server's own shell (the setup script or the service's flags), never
through the API.

> **Not supported, on purpose:** a plain LAN without a VPN (every device on the Wi-Fi,
> including a guest's phone or a smart TV, would control the server and could read its traffic),
> a reverse proxy or port forward that faces the internet or the LAN, mDNS advertising, and
> failing over between meshes automatically. The server refuses to listen anywhere but
> loopback and a mesh interface.

## Local only

The control plane runs on the computer you use, listening on `127.0.0.1:7777`. Choose **On
this computer** in the app. Nothing else can reach it, so other machines can't join (Settings
→ Machines says so) unless they [forward the port over SSH](#ssh-tunnel).

## Tailscale

The default, unchanged since the first release. The setup installs Tailscale if it's missing,
signs the server in (a browser tab opens for the approval), and publishes the loopback port
with `tailscale serve --bg 7777`: HTTPS, tailnet only. It refuses to continue while Tailscale
Funnel is on, which would put the server on the internet. With device approval or Tailnet Lock
on, it waits after the sign-in until the computer is approved or signed (the app shows the
`tailscale lock sign` command for a signing device), then carries on.

```sh
./setup-host.sh server            # or: ./setup-host.sh server tailscale
```

The service runs `swbctl serve -addr 127.0.0.1:7777 -public-url https://<server>.<tailnet>.ts.net`.
Keep your tailnet to your own devices, or limit who reaches the server with Tailscale ACLs.

### DNS on Debian

On a Debian 13 with `dhcpcd` and no DNS manager, `dhcpcd` and Tailscale (or Headscale) both write `/etc/resolv.conf`. Tailscale
gives up after a few rounds, and names like `<server>.<tailnet>.ts.net` stop resolving. Where the
setup finds that, it installs `systemd-resolved`, which both work with, and restarts Docker if that
stops no containers. It also adds a few lines to `/etc/dhcpcd.enter-hook`, so the servers from DHCP
stay when a router advert brings none. Tailscale stops for a minute or two meanwhile, so an SSH session through the
tailnet may drop: the change finishes anyway, set up again then. If `systemd-resolved` gets no
working DNS server, the setup puts the old DNS back, says so and goes on. It tries again only when
you run `setup-host.sh dns` ([Troubleshooting](../troubleshooting.md#machines)).

## Keeping Tailscale up to date

The setup turns on Tailscale's own auto-update (`tailscale set --auto-update`) while it
installs Tailscale: tailscaled then installs updates and restarts itself, so the computer
stays current with no SSH session, and nothing of Switchboard's depends on that restart.
Where it can't be turned on (an install method that doesn't offer it) the setup says so and
goes on: update that computer from the tailnet console, or by hand below.

An update restarts tailscaled, which drops every connection through the tailnet for the
seconds it takes to come back. Switchboard is built for that: a machine's agent reconnects
on its own (a machine is only "offline" after 45 seconds without a sign of life), its
running chats keep running, and the app reconnects and picks up where it left off. The
Tailscale version Settings → Machines shows for a machine refreshes when its agent next
reconnects — at once on a tailnet network, the restart dropping its connection; on another
mesh, whenever the agent reconnects for any reason. Two cautions:

- **Don't update while an Add-machine or server setup is running.** It drives the computer
  over SSH through the tailnet, and that session dies with the restart (the setup then says
  it stopped; starting it again is safe — it installs only what's missing).
- **Update the server's own Tailscale last** in a tailnet-wide round: its `tailscale serve`
  is how every client and machine reaches the server, and it blinks while it restarts.

To update one computer by hand, run it detached so the update outlives the SSH session that
started it (that session drops when tailscaled restarts):

```sh
sudo systemd-run --unit ts-update tailscale update --yes
journalctl -u ts-update   # the result, once it's done
```

On Linux `tailscale update` installs from the package repo and needs root; it isn't offered
on Arch, Alpine, FreeBSD, QNAP and Synology, whose package managers (or apps) update
Tailscale instead. On macOS and the phones, Tailscale updates through its app.

On a Tailscale tailnet the admin console can also update devices that allow it, and set a
tailnet-wide default for them. A self-hosted Headscale has no such console: update those
computers by hand.

## Headscale

[Headscale](https://github.com/juanfont/headscale) is a self-hosted Tailscale control server.
The setup signs the server's Tailscale in to it and accepts sign-in links from that server
only:

```sh
./setup-host.sh server headscale https://headscale.example.com
```

Then, depending on what your Headscale server offers:

- **It gives HTTPS certificates** (the node's `CertDomains` lists its name): published with
  `tailscale serve` as for Tailscale, at `https://<name>`.
- **It doesn't** (the usual case: Headscale doesn't issue `tailscale cert` certificates; see
  [juanfont/headscale#1921](https://github.com/juanfont/headscale/issues/1921)): the server
  listens on `tailscale0` itself, at `http://<its 100.x address>:7777`, and accepts connections
  from the tailnet's ranges only (`100.64.0.0/10`, `fd7a:115c:a1e0::/48`). WireGuard encrypts
  the traffic; the app connects over plain http to that address.

Machines must be on the same Headscale network first (`tailscale up --login-server …` on the
machine); then add them as usual.

## WireGuard, NetBird, ZeroTier, Nebula

Bring the mesh up yourself, then name its interface on the server:

```sh
./setup-host.sh server mesh wg0              # WireGuard; NetBird: wt0, ZeroTier: zt…, Nebula: nebula1
./setup-host.sh server mesh wg0 10.8.0.0/24  # an interface with a /32 address: the peers' network
```

The server listens on that interface's own addresses (`-listen-iface wg0`), next to
loopback, and is open to **every device on that mesh**, the same as a tailnet. Before anything
is installed, and again every 30 seconds while it runs, it checks that the interface can carry
nothing but the mesh, and refuses otherwise:

- only **WireGuard and tun/tap devices**: never loopback, a bridge or bridge port, a veth,
  Docker's or another container network, or a hardware network card (a LAN);
- **no public address** on it;
- **no route to the internet** through it, in any routing table: a default route (as
  `wg-quick` makes for a full-tunnel VPN, or an exit node) or a route to public addresses makes
  it a way to the internet, not a mesh;
- connections must come from the interface's own networks (plus `-allow-cidr`, which must be a
  private, CGNAT or unique-local range that overlaps no other interface's network). The
  listening socket is bound to the device (`SO_BINDTODEVICE`), so a container on Docker's bridge
  sending to the mesh address is refused by the kernel.

**The checks can't tell a mesh of your own devices from a shared one.** A split-tunnel company
or commercial VPN that gives you a private subnet, a public ZeroTier network anyone may join,
or a tap device a virtual machine is attached to all look like a mesh interface; listening on
one hands the server to everyone on it. So use only a mesh whose every member is yours. For
ZeroTier, the setup refuses unless `zerotier-cli listnetworks` shows the network as `PRIVATE`,
and the server accepts a tap device (ZeroTier's are taps) only with `-allow-tap`. The setup
prints the networks the listener accepts, with "these must all be your own devices".

"Every device on that mesh" includes whatever a member brings in: a peer that routes or
bridges its LAN into the mesh (a WireGuard site-to-site peer, ZeroTier bridging, a NetBird
or Tailscale subnet router) makes that LAN's devices mesh devices too. Keep the mesh, and what
its members route into it, to your own devices.

If the interface goes away, the server waits for it (loopback keeps working); if it comes back
with another address, or is re-created, the server listens again; if it turns unsafe, the
listener closes with its connections, and Settings → Server shows why. Linux only.

Connect the app to the address the setup printed, for example `http://10.8.0.1:7777`. Machines
join over the mesh too: their install command carries `SB_PLAIN_OK=1`, which allows plain http
to that mesh IP address (never to a name, which could point elsewhere).

**Plain http leaves a client only through the mesh.** The app, the machine agent and the
machine installer send plain http to a mesh address only while the route to it goes out of a
mesh interface (WireGuard or tun/tap, no default route), bound to that interface; the app and
the agent check before every connection. If the mesh is down, or a LAN uses the same range,
nothing is sent, so a device on that LAN answering for the server's address gets no token, no
secrets and no chance to serve the agent's binary. The app dials the address it checked, never
resolving the name a second time.

**When the checks refuse on purpose** (fail closed):

- an **exit node** (Tailscale or Headscale) or any full-tunnel VPN on a computer puts a route
  to the internet on that interface, so plain http to `100.x` or a mesh address through it is
  refused there (on the server, its listener closes); turn the exit node off, or use https;
- a computer whose routes use **nexthop objects** (`ip nexthop`) refuses every mesh interface,
  because the interface a route leaves through can't be told;
- a **machine agent on the server's own computer** pointed at the server's mesh address is
  refused (that route is local, not the mesh): use `http://127.0.0.1:7777` there;
- **proxies are never used** for the server: the app, the machine agent and the installer's
  plain-http downloads go straight to it;
- the installer's and the install command's downloads are bound to the interface with
  `curl --interface 'if!<name>'`, which needs curl 7.24 or newer (any current distribution); an
  older curl fails instead of sending.

**Containers on the server can reach other mesh devices.** The control plane refuses the mesh
for agents (their proxy, repositories, connected tools), but containers on Docker's bridge on
the server (the built-in web search, image builds) are masqueraded by Docker and can open
connections to other devices on the mesh, as the server would; this was already so on a
tailnet. To close it, drop their traffic to the mesh in Docker's own chain, for example:

```sh
sudo iptables -I DOCKER-USER -d 10.8.0.0/24 -j DROP           # the mesh's network
sudo ip6tables -I DOCKER-USER -d fd00:8::/64 -j DROP
```

**By hand** (or to change the network later), the service's flags are:

```sh
swbctl serve -addr 127.0.0.1:7777 -listen-iface wg0 -public-url http://10.8.0.1:7777 -network wireguard
```

| Flag | What it does |
|---|---|
| `-listen-iface <if>[:port]` | Also listen on that mesh interface (repeatable; the port defaults to `-addr`'s). |
| `-allow-cidr <cidr>` | Also accept connections from this private network on the mesh listeners (repeatable). |
| `-allow-tap` | Accept a tap device (ZeroTier's are taps; so is a VM's). Only for a private ZeroTier network of your own devices. |
| `-public-url <url>` | An address devices use (repeatable; the first is the main one, used for machines and GitHub). |
| `-network <kind>` | Only a label for Settings → Server: `wireguard`, `netbird`, `zerotier`, `nebula`, `headscale`, `local`… |

`swbctl network check <flags>` checks them without starting anything and prints the
address to use.

## SSH tunnel

No network at all: the server listens on its own `127.0.0.1` only, and you reach it through
SSH, which you already use to manage it.

```sh
./setup-host.sh server local                     # on the server (or: Network → SSH tunnel in the app)
ssh -N -L 7778:127.0.0.1:7777 you@server         # here, kept open while you use the app
```

Then connect the app to `http://127.0.0.1:7778`. (`7778` keeps clear of a server on this
computer.) A machine joins by running its own tunnel to the server
(`ssh -N -L 7777:127.0.0.1:7777 you@server`, kept up by a systemd unit) and using
`http://127.0.0.1:7777` as the server address. The Android app doesn't open SSH tunnels.

## Reverse proxy on the mesh

If you want a real certificate (from your own CA, or a DNS-01 Let's Encrypt certificate for a
name that points at a mesh address), put a reverse proxy **bound to the mesh interface only**
in front of the loopback port, and tell the server its address:

```sh
swbctl serve -addr 127.0.0.1:7777 -public-url https://switchboard.mesh.example.com
```

The proxy must listen on the mesh address only (never `0.0.0.0`), forward to
`127.0.0.1:7777`, and keep the `Host` header. The server ignores `X-Forwarded-Host` and its
kind; it reads `X-Forwarded-For` only from a loopback connection, and only its last entry —
the one your proxy appends (nginx's `$proxy_add_x_forwarded_for`) — for the audit's address and
the pairing rate limits, so a client can't pick its own address by sending the header. A
proxy reachable from the internet or the LAN is not supported: it would let
anyone try the server's front door.

## Changing networks

Run the setup again with the new network: it rewrites the service and restarts it. Then, in
the app, **Settings → Server → Change server** and connect to the new address. Running the
setup with no network keeps (or returns to) Tailscale. Existing servers keep working
unchanged: their service has no new flags.

## What the app allows

The app sends everything to the server, so it never talks plain http across a network that
could read it: plain `http` goes only to this computer, a private, CGNAT or unique-local
address, or a name whose every address is one of those (it asks once before using such a
name). An address typed without a scheme gets `https` when it's a dotted name.

## Related

- [Install the server and app](../getting-started/install.md)
- [Add machines](add-machines.md)
- [Security model](../concepts/security-model.md)
- [Open-by-design decisions](../concepts/access-decisions.md)
