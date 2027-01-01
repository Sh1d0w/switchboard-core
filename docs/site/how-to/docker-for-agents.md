---
title: Docker for agents
description: Let agents run docker, docker compose and docker buildx in a small VM of each chat's own (or, on a machine without KVM, a rootless engine of its own), and see, stop and free what runs.
sidebar_position: 6.2
tags: [how-to, docker, resources, machines]
---

# Docker for agents

Agents can run `docker`, `docker compose` and `docker buildx` in their chat: a database for
the tests, a compose stack of the app, an image build. Each chat gets **its own Docker, in a
small virtual machine** of its own on the machine the chat runs on. It never touches the
machine's own Docker or another chat's: the agent is root only inside its VM.

Nothing is downloaded or started until an agent runs its first `docker` command. That
command starts the VM (two to three seconds), or, the first time on a machine, builds the
VM's image first (a few minutes, once).

## What a machine needs

The server's computer and each [pool machine](add-machines.md) decide for themselves. A
machine can run Docker for agents when it has:

- Linux on **x86-64** or **arm64** (a Mac has [its own way](#on-a-mac));
- hardware virtualisation: `/dev/kvm` (a VPS without nested virtualisation has none), and
  `/dev/vhost-vsock` (`modprobe vhost_vsock`);
- the packages `qemu-system-x86` and `virtiofsd` (Debian and Ubuntu:
  `sudo apt install --no-install-recommends qemu-system-x86 virtiofsd`; on arm64
  `qemu-system-arm` in its place), and `uidmap` where
  Switchboard runs as root;
- systemd, and Docker (it builds the VM's image).

Where Switchboard runs as your own user, that user must be able to open `/dev/kvm` and
`/dev/vhost-vsock` (usually: in the `kvm` group), and its systemd user instance must run
(`loginctl enable-linger <user>` on a server without a login session). Where it runs as root,
the VMs run as the `sb-chat` user, with their own range of subordinate ids, which Switchboard
adds itself.

Each machine says what it can do: **Settings → Machines** shows "Docker (VM)", or why not
("no /dev/kvm …", "qemu isn't installed") with **Check again**. The check also runs every
10 minutes.

### Machines that can't run it

Setting up a [pool machine](add-machines.md) installs all this where the hardware allows. Elsewhere (the
server's computer, a machine set up earlier), and where a command fixes the cause (the packages, the vsock module, the `kvm` group), the app
shows the command with its copy button: run it on that computer, then **Check again**.

```sh
sudo ~/.local/bin/swbctl machine setup --kvm --user <the user Switchboard runs as>
```

It installs QEMU, virtiofsd and the subordinate id tools with the system's package manager
(apt, dnf or pacman), loads `vhost_vsock` now and at every boot, adds the user to the
`kvm` group, lets it use `/dev/kvm` and `/dev/vhost-vsock` right away (as their owner until
the next boot, by a udev rule in `/run`; the group counts from then on) and keeps its own systemd running
without a login (`loginctl enable-linger`: the VMs are its user units). It changes nothing
else, and nothing has to restart. A machine
with no `/dev/kvm` can't be fixed this way: the reason it gives says whether that is the computer's
firmware or, for a virtual machine, its VM's settings. Change it there, or run
the project's chats elsewhere, or, on x86-64, turn on
[Docker without a VM](#docker-without-a-vm) for it.

## Docker without a VM

A machine without KVM (most VPSes, some cloud machines) can't run the VMs. Its owner can turn on
**Docker without a VM (weaker isolation)** for it, in the machine's view (**Settings →
Machines**) or in **Settings → Docker & devices**. It's off by default and never turns on by
itself; until it's on, the machine says "no KVM" and offers it.

Once on, each chat's Docker is a **rootless Docker engine of its own**, started the same way
(its first `docker` command) and stopped by the same rules, with the same `docker`,
`docker compose` and `docker buildx`, `/work` at the same path, the same proxy as the only way
out and its ports at `localhost`. The first use on a machine fetches Docker's engine (a minute
or two, once) instead of building a VM's image.

What it needs:

- Switchboard installed **as root** (the engines run as the `sb-chat` user; only root removes
  what their user namespaces leave behind);
- systemd 257 or later (each engine gets process ids of its own: `PrivatePIDs`), cgroup v2, and
  Linux on x86-64. Debian 13 has 257; Ubuntu 24.04 has 255, and there the machine reads "no KVM
  …; Docker without a VM can't run either: it needs systemd 257 or later (this machine has 255)";
- `newuidmap` and `newgidmap` (the `uidmap` package), `ip` and `iptables`;
- user namespaces its user may use (Ubuntu 24.04 and later restrict them with
  `kernel.apparmor_restrict_unprivileged_userns`: the machine says so, and it can't run there
  until that's allowed);
- Docker, which fetches the engine.

How it differs from a VM: the engine shares the machine's kernel. It runs as the `sb-chat`
user inside its own user, mount, network and process namespaces, in a systemd unit that sees
nothing of the server's data but its chat's folder and workspace, none of the machine's
processes or control groups but its own, and of the machine's folders only the system's
(`/usr` and `/etc`, read-only: `/var`, `/srv`, `/opt`, `/mnt`, the home folders and any other
top folder are empty to it). Its containers' root is `sb-chat` on the machine, never root;
`--privileged` and `--network host` stay inside the engine. What it gives up:

- a container's own memory limit (`docker run -m`, a compose file's `mem_limit`) isn't applied:
  the engine's memory as a whole is (the same as a VM's);
- the containers get no AppArmor profile (Docker's seccomp profile and the user namespace
  stay);
- there's no disk quota per chat: an engine's images and volumes take what they use on the
  machine's disk (shown, and freed, as a VM's disk is);
- a container can read what any user of the machine may read in `/usr` and `/etc` (the
  machine's programs and settings: never a file only root reads);
- a kernel bug reachable from a container reaches the machine itself, where in a VM it reaches
  only the VM.

Agents in such a chat are told it's Docker without a VM, with these limits.

Turning it off stops the chats' engines at once (each chat gets a line saying so); their data
is kept until the chats are done. A machine that gets KVM later runs VMs again: a chat's
engine data is removed when its VM first starts.

### On a Mac

On [a Mac used as a machine](mac-machines.md), each chat's Docker is such a rootless engine too, in a container of Docker
Desktop's VM. It needs no switch: whoever set the Mac up accepted its isolation then. Everything
above about what it gives up holds there, and two things differ:

- **`--privileged` is refused** ("--privileged containers don't run on a Mac …"), so k3d and kind
  can't run.
- The kernel it shares is the one of Docker Desktop's VM, not the Mac's.

## Turn it on or off for a project

Docker for agents is **on** for every project by default. **Project settings → Docker &
devices** has the switch. Off: the project's agents get no Docker; running chats lose it at
once (their VMs stop with the reason "Docker for agents was turned off for this project",
their disks are kept until the chats are done), each agent whose Docker ran is told, and their
instructions drop it at their next turn. On again: each chat gets it when its container next starts.

## What the agent gets

- The `docker` CLI with Compose and Buildx, talking to its VM (`DOCKER_HOST` is set).
- `/work` is shared with the VM at the same path, so `docker run -v /work/app:/src …` and a
  compose file's relative bind mounts work, and files the containers write belong to the
  chat.
- The network as the chat has it: the VM has no network device; image pulls and the
  containers' traffic go through the chat's own egress proxy, under the project's
  [network policy](secrets-and-network.md). A project with no network gets a Docker that can
  only run what it builds from scratch. Local network, tailnet and cloud metadata addresses
  are refused, as for the chat. The containers' proxy settings (`HTTP_PROXY` and the rest,
  which Docker sets in each container) still let them reach each other: a request through
  the proxy for a compose service's name, or a container's address, on a network the asking
  container is on, stays in the VM. So does a container's request for its own `localhost`
  or `127.0.0.1` (a compose healthcheck's `wget http://127.0.0.1:8123/ping`, say: wget can't
  read the `127.0.0.0/8` in `NO_PROXY`, so `NO_PROXY` also lists `127.0.0.1`): it reaches
  that container's own server, if it listens on the container's addresses, rather than being
  refused as a local address. Tools that ignore the proxy settings reach each other
  directly, as on any Docker network.
- Ports the containers publish (`docker run -p 8080:80`, a compose file's `ports:`) reachable
  from the chat's shell at `localhost:8080`, as with Docker on one's own computer, while they
  run, and from the chat's [browser](browser-for-agents.md) at the same address, in both tiers
  (a second or three after the container starts). A port something in the chat's container
  already listens on is left to it. A compose service's name (`http://web:3000`), a
  container's own address and a port it doesn't publish aren't reachable from the chat's shell
  or its browser: publish the port.
- `docker login` for private registries: the login is saved in the chat's own Docker
  configuration (`~/.docker/config.json` in its home, `DOCKER_CONFIG`), never seen by other
  chats or projects, and deleted with the chat. Like everything in the chat's home it is
  readable by the agent; use a token with only the access the chat needs. A project's
  [registry logins](#registry-logins) are kept from the agents instead, and cache what they pull.
- An [image cache](#the-image-cache) on each machine: an image one chat pulled is there for
  the next, from Docker Hub and every other registry, for `docker pull`, `docker build` and
  (when told) k3d, kind and BuildKit inside the containers.
- Its images, containers, volumes and build cache on a disk of its own, kept while the chat
  lives and uses it: a stopped VM starts again with everything there (after a day stopped
  while the chat is idle, the disk is freed and the next command starts afresh).

On a machine that can't run it (no KVM and Docker without a VM off, or the packages
missing), the agent's instructions say so, with the reason its `docker` command gives, and
tell it to ask you rather than install a Docker of its own.

A [consult agent](../concepts/consult-agents.md#the-device-browser-and-docker-it-shares) or stage
agent uses the same Docker as the chat that asked it: its containers, images and volumes are
that chat's.

## The image cache

Each machine keeps one image cache for all its chats: what a registry gives without a login
(public images), kept once by its digest, checked against that digest as it arrives and again
the first time it's served after the machine restarts. Tags are always asked of the registry
(they move); what they point at comes from the cache when it's there. However many chats ask
a registry for the same layer at once, it's downloaded once. A chat that gives up halfway
doesn't stop it, nor does a chat that stops: the download goes on through a chat that still
waits for it, under that chat's own network policy, and one that breaks off goes on from
where it stopped. At most 8 downloads into the cache run at once on a machine (6 of them one
chat's, so one chat's slow registry never keeps all the others waiting; a ninth waits for its
turn), so a machine on a slow link isn't swamped. A layer larger than a quarter of the cache's
size isn't kept, nor one that wouldn't leave 1 GB of the disk free: each chat pulls it itself.
A manifest from the cache is served as what it says itself it is, and a layer as plain bytes,
never as what the registry it came from called it.

- **Who gets what.** A chat gets an image from the cache only if its network policy allows the
  registry it asked; a registry it refuses isn't fetched for it, cached or not. An image is
  kept by its digest only, so the same layer asked of another registry comes from the cache
  too. Private images (those that need `docker login`) are kept only with the project's
  [registry login](#registry-logins) for that registry: Docker gives its own login only to the
  registry, never to a cache.
- **Its size.** Up to 20 GB by default, set per machine with
  `swbctl machine image-cache <id> 50GB` (the apps don't have the setting yet). Past it, the least recently used images go until
  it's at 90%; an image unused for 30 days goes; when the machine's disk has under 5 GB free,
  it shrinks to half, at most once an hour. **Empty** in Settings → Docker & devices or the machine's storage view
  empties it, also while chats use Docker (images already pulled stay on the chats' disks).

`docker pull`, `docker run` and `docker build` (the default builder too) use it without
anything to set. Container runtimes that run *inside* a chat's containers (k3d and k3s, kind,
BuildKit in a container of its own) pull with their own settings, so they use it only when
told. It's at `$SB_REGISTRY_MIRROR` (`http://198.18.0.1:31998`), an address inside the chat's
VM: every container of the chat's Docker reaches it, the chat's own shell doesn't.
`/sb/docker/registry` in the chat has the files to pass on (with a README the agents are
pointed to). The same works in [Docker without a VM](#docker-without-a-vm).

**Their proxy.** The chat's shell has its own proxy (`HTTP_PROXY=http://127.0.0.1:3128`);
inside its Docker the proxy is `http://198.18.0.1:3128`. The `docker` command sets that one in
the containers *it* starts, but k3d's nodes and `buildx create`'s builder get no proxy
settings, and kind copies the shell's into its nodes, where `127.0.0.1:3128` is nothing. What
the cache serves needs no proxy (it's an address inside the VM); anything else does: a private
image, a registry the cache doesn't serve, a node's or builder's own requests. So the commands
below give them the right one.

**k3d** (its k3s asks the cache first for every registry, then the registry itself):

```sh
k3d cluster create dev --api-port 127.0.0.1:6550 \
  --registry-config /sb/docker/registry/registries.yaml \
  -e HTTPS_PROXY=http://198.18.0.1:3128@server:0 -e HTTP_PROXY=http://198.18.0.1:3128@server:0 \
  -e NO_PROXY=198.18.0.1,localhost,127.0.0.1,10.42.0.0/16,10.43.0.0/16,.svc,.cluster.local@server:0
```

`--api-port 127.0.0.1:…`: without it k3d's kubeconfig says `https://0.0.0.0:<port>`, which
`kubectl` sends to the chat's proxy, and the proxy refuses it.

**kind** (containerd in each node reads `hosts.toml`; kind passes the proxy variables it's
run with on to its nodes):

```sh
HTTP_PROXY=http://198.18.0.1:3128 HTTPS_PROXY=http://198.18.0.1:3128 NO_PROXY=198.18.0.1 \
http_proxy= https_proxy= no_proxy= kind create cluster --config=- <<'KIND'
kind: Cluster
apiVersion: kind.x-k8s.io/v1alpha4
containerdConfigPatches:
- |-
  [plugins."io.containerd.grpc.v1.cri".registry]
    config_path = "/etc/containerd/certs.d"
KIND
for n in $(kind get nodes); do
  docker exec "$n" mkdir -p /etc/containerd/certs.d/_default
  docker exec -i "$n" cp /dev/stdin /etc/containerd/certs.d/_default/hosts.toml < /sb/docker/registry/hosts.toml
done
```

**BuildKit in a container** (`buildx`'s docker-container driver; the default builder needs
nothing):

```sh
docker buildx create --use --config /sb/docker/registry/buildkitd.toml \
  --driver-opt env.http_proxy=http://198.18.0.1:3128 \
  --driver-opt env.https_proxy=http://198.18.0.1:3128 --driver-opt env.no_proxy=198.18.0.1
```

(A build's `RUN` steps get the proxy without the `--driver-opt`s; the builder's own pulls
don't.) BuildKit takes a cache per registry, so `buildkitd.toml` names Docker Hub, `ghcr.io`,
`gcr.io`, `quay.io`, `registry.k8s.io`, `public.ecr.aws`, `mcr.microsoft.com` and
`registry.gitlab.com`; another registry is pulled through the proxy. Copy the file and add a
block for it with the same mirror, the cache's address alone (BuildKit says which registry it
asks for; a path after the address would end up in the image's name):

```toml
[registry."registry.example.com"]
  mirrors = ["198.18.0.1:31998"]
```

Anything else that speaks the registry API can use it too, from a container. The registry's
name is required: `http://198.18.0.1:31998/v2/<name>/manifests/<tag>?ns=<registry>`
(containerd and BuildKit add `?ns=` by themselves), or
`http://198.18.0.1:31998/ns/<registry>/v2/...` where a query can't be added. Without it the
answer is 404 and the client goes to the registry itself: a tag of `gcr.io/x` is never looked
up at Docker Hub. `198.18.0.1` is in `NO_PROXY` of the containers the `docker` command starts;
a client that sends it through the proxy anyway still reaches the cache.

### Registry logins

A project's registry logins let the cache fetch what a registry keeps private (an image you'd
`docker login` for), so the project's chats pull it once per machine, k3d, kind and BuildKit
through the cache included, instead of each chat from the registry. Add them in the apps'
Project settings, under **Registry logins** (a row per login with **Remove**; **Add** takes the
registry, the username and the password or token, a key file pasted whole), or with swbctl:

```sh
# gcr.io and Artifact Registry: a service account's key file, user _json_key
swbctl project registry-login <project> gcr.io --username _json_key --password-stdin < key.json
swbctl project registry-login <project> europe-docker.pkg.dev --username _json_key --password-stdin < key.json
# GitHub's registry: a token with read:packages only
swbctl project registry-login <project> ghcr.io --username <github-user> --password-stdin < token.txt
# Docker Hub: an access token with Read-only access
swbctl project registry-login <project> docker.io --username <docker-id> --password-stdin < token.txt

swbctl project registry-login <project>             # list them: host and username
swbctl project registry-login <project> rm gcr.io   # remove one
```

On a terminal, leave out `--password-stdin` to be asked without echo. `swbctl project show`
lists them too.

- **Use pull-only credentials.** The cache only pulls with a login, so give it one that can't
  do more: a Google service account with the Artifact Registry Reader role (Storage Object
  Viewer on the bucket for `gcr.io`), a GitHub token with only `read:packages`, a Docker Hub
  access token with Read-only access, a deploy token with `read_registry` on GitLab.
- **One login per registry host**, written as the cache names it: lower case, without `:443`;
  `docker.io`, `index.docker.io`, `registry-1.docker.io` and `registry.hub.docker.com` are all
  `docker.io`. A login for `gcr.io` isn't one for `eu.gcr.io` or `europe-docker.pkg.dev`: add
  each host the project pulls from.
- **Where it goes.** A login is a project secret, kept encrypted with the others, but it never
  reaches a chat: not its environment, its start hook or the image's build. It goes to the
  image cache of each machine that runs one of the project's chats with Docker, held there in
  memory only (never on its disk, never in a log), and leaves when the project's chats leave
  the machine, Docker is turned off for the project, the machine goes over to Docker without a
  VM, or the login or the project is removed.
  A machine that runs an older Switchboard isn't given any (Settings → Machines says to update
  it): its chats pull private images from the registry, as before.
- **Where its passwords and tokens go.** The username and password go only to the registry's
  token service, the one it named the first time the login was used on that machine (a
  registry that later names another one gets nothing), or, for a registry that asks for the
  login itself, to the registry. Only the registry's own host can ask for them: a host it
  sends a download on to can't. The tokens go only to the registry's own host: a download
  sent elsewhere (a signed URL on a storage service) goes there without them, and never from
  `https` to `http`.
- **Who gets what it brings.** An image the registry gives only with a login is fetched with
  the project's login and kept as that registry's private content. It goes to the chats of
  every project that holds a login for that registry, and to no other chat (Switchboard's
  projects are one owner's: a project with a login for `gcr.io` gets what another project
  pulled privately from `gcr.io`, without the registry being asked again; see the
  [access decisions](../concepts/access-decisions.md)). What the registry gives without a
  login stays public: the cache asks it once, without the login, for each layer and manifest
  it fetches with one (not for a tag's manifest, which it keeps as private).
- **A pull that needs a login the project doesn't have** goes past the cache to the registry
  itself (the agent's own `docker login` still works there), and the chat gets a line, once
  per project and registry: "add a registry login for gcr.io in Project settings". A login the registry
  refuses gets "check it in Project settings". Each is said again, once, after the project's
  login for that registry is added, changed or removed.
- **Docker without a VM** doesn't use logins: its cache socket belongs to the user every chat
  runs as there, so the cache can't tell which chat asks. Such a machine isn't given any, and
  private images come from the registry each time.

## What runs, and stopping it

A chat's Docker is a **chat resource**. It shows in the chat (state, memory, CPUs, disk, and
when it stops on its own), in **Project settings → Docker & devices** for the project, and in
the machine's **Resources** tab, each list with its totals and **Stop all**.

| What happens | Its VM | Its disk |
|---|---|---|
| The agent's first `docker` command | starts (or is built and starts: `preparing`) | made |
| 10 minutes without a Docker command, no container running | stops | kept |
| 10 minutes after the chat's turn ended, with no Docker command since, containers running or not | stops (a stack left up between turns holds memory for nothing; the agent starts it again) | kept |
| Stopped for a day while the chat is idle | n/a | freed (the agent is told; its next `docker` command starts afresh) |
| **Stop** (the chat's panel, a list's **Stop all**) | stops; the agent is told with its next tool result | kept |
| **Free disk** (once stopped) | n/a | freed |
| The chat stops (idle, or **Stop**), or is archived | stops | kept (until the rows below free it) |
| The chat's container is made again (a new image or runner) | keeps running | kept |
| The chat's container exits by itself (a crash, out of memory) | stops | kept |
| No chat serves it for 30 minutes (its container never came back; a VM a restart left whose chat doesn't run any more) | stops, even with containers running (with none: the 10 minutes above) | kept |
| The chat is marked done, deleted, or moves to another machine | stops | freed |
| The chat is archived, once it is finished (10 minutes idle), or **Tidy now** in the machine's Storage tab, or the machine is low on disk | n/a | freed |
| The project is deleted, or the machine removed | stops | freed |
| It runs out of memory or crashes | `failed`, with why; the next command starts it again | kept |

The machine also frees, every 10 minutes, the disks of chats that are gone. None of this touches
what chats start from: the machine's VM image, the shared registry and layer cache (your
private images included) and the projects' package caches stay.

## Sizes

Each VM may use **20 GB of memory and 6 CPUs**, or three quarters of a smaller machine's
memory (never under 4 GB). That is a limit, not a reservation: an idle VM holds about
650 MB, and memory the containers give back is returned to the machine. Its disk grows with
what it holds, up to 256 GB. The machine's VM image takes about 1 GB.

Measured on an i5-12450H: the VM starts in 2 to 2.5 seconds and stops in about 1.3; a
compose stack of three services came up in 44 seconds the first time (pulls) and 8 seconds
after.

## Set it up ahead

The first `docker` command on a machine waits while the VM's image is built. To have that
done before:

- **Project settings → Docker & devices → Prepare now** builds it on the project's machines;
- **Settings → Docker & devices → Set up** builds it on every machine that can run it, and
  **New machines set it up** does so on each machine that joins.

Progress shows per machine. **Remove** takes a machine's VM image away again (refused while a
VM runs from it).

A build checks what it made (the archive is there, not empty or zeros, unpacks, and has the
kernel, initrd, root and the `docker` command). One built from Docker's build cache that
fails the check (a cache record a disk's write failure damaged) is built again at once from
scratch (`--no-cache`); progress says so. If that fails too, the machine's VM image shows as
failed with why, "the VM image build failed: …. Try again builds it from scratch", and **Try
again** (Set up again, Prepare now, or a chat's next `docker` command after 30 seconds)
builds it from scratch. Its build cache is Switchboard's own (its steps are marked), so the
machine's **Storage → Build cache → Clear** and the hourly tidy-up remove it too.

## When it doesn't work

| The agent sees | Why, and what to do |
|---|---|
| `Docker can't run on <machine>: no KVM: no /dev/kvm …` (and the agent's instructions say Docker is none there) | The machine has no hardware virtualisation, or it is off; the reason says where to turn it on (on a Mac's VM: [what it needs](arm-machines.md#4-docker-for-agents)). On x86-64, turn on [Docker without a VM](#docker-without-a-vm) for it, or run the project's chats elsewhere ([labels](add-machines.md)). |
| `exec format error` | The image, or a program in it, is for the other kind of CPU: on an arm64 machine, use an image that has arm64 too, or run the project's chats on an x86-64 one ([labels](add-machines.md)). |
| `… Docker without a VM can't run either: <why>` | The machine has no KVM, and the compose tier's needs aren't met either (see [Docker without a VM](#docker-without-a-vm)). |
| `Docker's engine exited while starting (…)` | Docker without a VM: the engine's own words follow. The engine's log is `<data>/vm/chats/<chat>/run/dockerd.log` on that machine. A start that failed isn't tried again for 10 seconds. |
| `… qemu isn't installed` / `virtiofsd isn't installed` | Run the [setup command](#machines-that-cant-run-it), then **Check again**. |
| `… Switchboard's user can't open /dev/kvm` | The same command (it lets that user use `/dev/kvm`), then **Check again**. |
| `… <user>'s own systemd isn't running` | Switchboard runs as your user and its VMs are that user's systemd units: the same command turns on lingering for it (`loginctl enable-linger <user>`), then **Check again**. |
| `docker: command not found` | The project has Docker for agents off, or the chat's container started before it was turned on: it gets Docker when its container next starts (after it has been idle for 30 minutes), or start a new chat. |
| `Docker for agents is off for this project …` | The project's Docker for agents was turned off while the chat ran. |
| The command waits, then `Docker is still being prepared …` | The machine builds the VM's image (a few minutes, once): run the command again. |
| `the VM image build failed: …. Try again builds it from scratch` | The image's build failed twice (from the cache, then from scratch), or the build itself failed (no network to Debian's or Docker's downloads, a full disk). Fix what it says, then **Try again** (Settings → Docker & devices), which builds from scratch. |
| `the VM image build failed: … E: Failed to fetch http://deb.debian.org/… Temporary failure resolving 'deb.debian.org'` (or `Unable to connect`) | Docker's builds on that machine can't reach Debian's mirror, even if the machine itself can: [check its containers' DNS](#a-build-cant-download). |

A cause only you can fix also puts a notice in **Needs you**, once per machine, which goes
away when it's fixed.

### A build can't download

A build on a machine uses Docker's network and DNS there, which can fail while the machine's own
work. On that machine, compare the two:

```sh
getent hosts deb.debian.org
printf 'FROM debian:trixie-slim\nRUN apt-get --error-on=any update\n' | docker build --no-cache -
```

(Not with `docker run`: it can have DNS where a build has none.)

- **Both fail:** the machine has no working DNS or internet. Fix that first.
- **Only the second fails with "Temporary failure resolving":** Docker's builds have no DNS server
  that answers. When the network gives only an IPv6 one, such as a router's `fe80::…`, set the machine
  up again, or run `sudo swbctl docker-config update` on it: it gives Docker
  [servers that work](add-machines.md#docker-docker-ce-kept-up-to-date-with-live-restore). Otherwise name one that does in `/etc/docker/daemon.json` (your router's address, or a public
  one), beside the settings already there: `"dns": ["192.168.1.1"]`. Then
  `sudo systemctl restart docker`, which stops running containers unless live-restore is on.
- **Only the second fails with "Unable to connect":** a firewall or proxy stands between Docker's
  containers and the internet.
- **Both work:** it was a passing fault.

Then choose **Try again** (or **Set up again** on the machine's page).

<!-- source: internal/chatvm (manager.go, capability.go, image.go, launch_linux.go, units.go, compose.go, engine_linux.go); internal/sidecar/buildlog.go; internal/core/resources.go; internal/machine/resources.go -->
