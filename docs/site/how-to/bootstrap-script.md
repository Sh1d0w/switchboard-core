---
title: Write a bootstrap script
description: Install your project's toolchain into its image once, add a start hook for per-chat setup, and let an agent write the script for you.
sidebar_position: 4
tags: [how-to, projects, images]
---

# Write a bootstrap script

Every chat of a project starts from the project's **image**. The **bootstrap script** is how
you put your toolchain in it: it runs once, as root, on top of the base image, and every chat
reuses the result until you change the script.

## What the base image already has

`switchboard/base` is `node:24.22.3-trixie-slim`, pinned by digest (Debian 13, amd64 or
arm64; its packages include Qt 6.8 via apt — not preinstalled — Python 3.13 and GCC 14) with:

- Node.js 24.22.3 with npm and corepack;
- Python 3.13 (`python3`), but **no pip and no venv** (`python3-pip` and `python3-venv`
  aren't installed);
- git, ca-certificates, curl, jq, ripgrep, unzip, xz-utils, procps, less, make, gcc/g++;
- screenshot/video: ImageMagick (`import`), `scrot`, `ffmpeg`;
- no browser: web pages, browser tests and recordings use the chat's browser, beside the
  container (Switchboard's renderer, Chrome for Testing's `chrome-headless-shell` in
  `/usr/lib/switchboard/render`, off `PATH`, draws graphics, motion videos and HTML to PDF only);
- documents: LibreOffice without its UI (Writer and Impress: `soffice --headless`), poppler-utils
  (`pdftotext`, `pdftoppm`, `pdfinfo`), `qpdf`, python-docx, pypdf, lxml, Pillow and XlsxWriter
  (`python3-docx`, `python3-pypdf`, `python3-lxml`, `python3-pil`, `python3-xlsxwriter`),
  python-pptx 1.0.2 (in `/usr/local/lib/python3.13/dist-packages`; the image has no pip), and the
  Carlito and Caladea fonts (Calibri and Cambria metrics); agents use them through `sbdoc` ([PDF, Word and PowerPoint files](documents.md));
- local server/debug: `iproute2`, `net-tools`, `xvfb`/`xauth`/`x11-apps` (`xeyes`, `xwininfo`), `dbus-x11`;
- fonts: DejaVu, Liberation (Arial, Times and Courier metrics), Carlito and Caladea (Calibri and Cambria metrics), the URW clones (Helvetica, condensed Helvetica, Avant Garde, Palatino, Century Schoolbook), Inter, Montserrat, Lato, Open Sans, Manrope, Sora, Bebas Neue, League Spartan, Comfortaa, JetBrains Mono, Courier Prime and Noto Color Emoji;
- OpenCode 2.6.7 (the agent harness), only its binary (`/usr/local/bin/opencode`): the x64
  "baseline" build on x86-64, which runs on every x86-64 CPU, and arm64 on arm64;
- GitHub CLI 2.107.0 (`gh`), only its binary (`/usr/local/bin/gh`): the official release
  tarball for both architectures, checked against the release's checksums file.

Don't reinstall what's there.

<!-- source: images/base/Dockerfile -->

## Write the script

**Project settings → Image → Bootstrap script**:

```bash
# SQLite headers for the api (one command per line: see below)
apt-get update
apt-get install -y --no-install-recommends libsqlite3-dev
rm -rf /var/lib/apt/lists/*
# Go 1.24 from the official tarball, checked
GO_VERSION=1.24.5
GO_SHA256=<sha256 from go.dev/dl>
curl -fsSL "https://go.dev/dl/go${GO_VERSION}.linux-amd64.tar.gz" -o /tmp/go.tgz
echo "${GO_SHA256}  /tmp/go.tgz" | sha256sum -c -
rm -rf /usr/local/go
tar -xzf /tmp/go.tgz -C /usr/local
rm /tmp/go.tgz
ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/
# Verify: a missing tool fails the build here, not in a chat later
go version
```

How it runs:

- Switchboard wraps it as `#!/usr/bin/env bash` with `set -euo pipefail`, so a failing
  command fails the build, **except inside a `&&` or `||` chain**: bash's `set -e` ignores a
  failure there unless it's the chain's last command. `apt-get install … && rm -rf …` would go
  on without the packages. Write one command per line, and end with each tool's version
  command so a missing one fails the build.
- An apt error in the build output (`E: Unable to locate package …`) fails the build too,
  even if the script went on past it. A script that handles apt's errors on purpose
  (`apt-get install a || apt-get install b`) says so with a comment anywhere in it:
  `# switchboard: apt errors handled`.
- It runs **as root** in a Docker build (`FROM` the base image), then chats run as your
  user, with `HOME=/home/sb`. Install tools system-wide (`/usr/local/bin`), not into root's
  home.
- The image is tagged by a hash of the base image, the script, the names of the build
  secrets and a mark of their values and of **Rebuild** (an HMAC with a key only the server
  has). Same inputs, same image: it's reused across chats and restarts; a changed secret
  value builds it again.
- Building happens on the machine that runs the project's chats, from the base image it
  pulls from the server (see [Containers → Built on the machine that runs it](../concepts/containers.md#built-on-the-machine-that-runs-it)).
  Saving the script builds it once on one machine to check it (one that ran the project
  before, else the pool machine with the most room), and the machines that ran the project before
  build it ahead. The log shows in project settings ("Building on GMKtec M3…", "Built on
  GMKtec M3 · 2 min", "Last build failed"). With no machine online it says "Not built yet:
  no machine is online", and builds as soon as one comes back. Every build runs the script from scratch, without Docker's cache, so the log
  always shows everything it did (a cached step would replay nothing, and could hide an
  earlier failure). **Rebuild** builds again even when the script hasn't changed
  (`swbctl project build <id> --force`).
- A new image doesn't stop running chats. An idle chat on the older image is restarted on
  the new one when you next send it a message; a chat in the middle of a turn is never
  interrupted. A build that fails changes nothing: the project keeps its last good image.
- After each build, the project's older images and the untagged ones a rebuild leaves are
  removed; old base images go when a new base is built. Every hour a sweep also removes images
  no project needs any more (built from an earlier script or base), and the server's image
  registry keeps only the base image. Each machine keeps only each project's newest image it
  built, and the server keeps a project's image only while its chats run on the server
  itself. An image a running chat still uses stays
  until a later sweep. Docker's build cache from these builds is removed right after each
  build (builds don't use it).

<!-- source: internal/core/images.go (Project, aptError), internal/core/env.go (pruneImages, pruneDangling, sweepImages, PruneBuildCache); internal/core/imageshare.go (shareBase, staleImage, sweepRegistry); internal/core/workerbuilds.go; internal/machine/images.go (projectImage, build, tidyPulled); Sh1d0w/switchboard:src/ProjectDialog.qml; internal/cli -->

From the terminal:

```sh
swbctl project set <project-id> --bootstrap-file bootstrap.sh
swbctl project build <project-id>          # follow the build (exits 1 if it fails); --force to rebuild
```

### Tips

- **Pin versions and check downloads** (a checksum, as above). A script that installs
  "latest" gives you a different image each time you rebuild.
- **Keep it idempotent**: it may run again, on a rebuild or on a machine with another kind
  of CPU than the server.
- **Network:** the build itself uses Docker's network, not your project's egress policy.

### Secrets in the build

Need a private registry token to install something? Add a secret with scope **Build**. The
build gets it as a BuildKit secret, readable at `/run/secrets/<NAME>` during the `RUN` step,
and it never enters an image layer:

```bash
NPM_TOKEN="$(cat /run/secrets/NPM_TOKEN)"
npm config set //registry.npmjs.org/:_authToken "$NPM_TOKEN" --location=global
npm install -g @your-org/cli
npm config delete //registry.npmjs.org/:_authToken --location=global
```

**Never write a secret inline in the script**: the script itself is copied into the image.

Build secrets go to the machine that builds the image (the one a chat of the project starts
on, the one that checks a saved script, or one that builds it ahead), for that build only:
they're written to a private folder for the build and removed after it, and the build's log
is masked before it's stored or shown. Give a project whose build secrets are sensitive a
label only trusted machines have (see [Add machines](add-machines.md)). Changing a build
secret's value builds the image again, everywhere.

<!-- source: internal/core/images.go:126-145; internal/core/workerbuilds.go (imageMarkOf, buildRemote); internal/core/imageshare.go (shareBase, machineSharesImages) -->

## The start hook

**Project settings → Environment → Start hook** runs for **each chat**, in `/work`, before the agent starts:
quick steps such as fetching dependencies or activating a licence.

- It sees **Start** secrets as environment variables; they're deleted before the agent runs.
- Its `HOME` is a fresh, empty folder; `$SB_HOME` is the chat's home, for files the agent
  should have later.
- Its `PATH` leaves out directories the agent can write.
- Its output shows in the chat.

```bash
# example: put a licence where the editor will find it
LIC="$SB_HOME/.local/share/unity3d/Unity"
mkdir -p "$LIC"
printf '%s' "$UNITY_LICENSE" > "$LIC/Unity_lic.ulf"
```

The coordinator doesn't run the start hook (it runs lean, from the plain base image).

For a full worked example (the Unity editor in the image, the licence as Start secrets,
activation in the hook), see the Unity recipe in `docs/recipes/unity.md`.

<!-- source: runner/main.ts:231-266; internal/core/runtime.go:362-372; docs/recipes/unity.md -->

## Let an agent write it: `/bootstrap`

> The `bootstrap` skill ships with Switchboard. See [Skills](../concepts/skills.md).

<!-- source: internal/core/skills/bootstrap.md; internal/core/bootstrap_tools.go; internal/chatvm/registryconfig.go, internal/chatvm/guestmirror.go; Sh1d0w/switchboard:src/ProjectDialog.qml, Sh1d0w/switchboard:src/BootstrapApproval.qml; docs/STATUS.md "Skills" -->

Send `/bootstrap` in the project's chat, optionally with notes (`/bootstrap only the api repo`
or `/bootstrap tests need Postgres 16`), or press **Ask the agent** next to the bootstrap
script in project settings.

- The coordinator hands the job to an agent, which loads the `bootstrap` skill.
- The agent reads your repositories broadly: docs, CI files, containers, version pins,
  build files, tests.
- When the project runs a runtime inside Docker (k3d/k3s, kind, BuildKit), it notes that the
  runtime must use the [image cache](docker-for-agents.md#the-image-cache) from its first pull,
  e.g. `k3d cluster create --registry-config /sb/docker/registry/registries.yaml`.
- It writes a **pinned, checksum-verified, idempotent** script for the base image.
- It checks what it can without root: the script's syntax, each download and its checksum
  in a scratch folder, each tool's version, and Debian package names.
- It **proposes the whole script** with `switchboard_project_bootstrap_save`, and tells you
  what it installs, what it verified and what it couldn't.

You don't paste anything. An **approval card** appears in the chat (and under **Needs you**,
and in `swbctl watch`). It shows the script as a diff against the current one (or the whole
script), the agent's notes about what you must add yourself (build secrets, environment
variables), and a warning: the script runs as root when the image is built and can read the
build secrets (not shown for a removal). A long diff (more than 12 lines) must be opened with **Read all** before **Save and rebuild** turns on.

- **Save and rebuild** builds the image from the proposed script first, in the background, and
  saves the script only if the build succeeds. The card follows along ("building the image",
  then "Saved"). If the image **doesn't build**, the script is never saved: the project keeps
  its previous script and image, and the agent gets the end of the build log (masked as a
  safety net) as a message, fixes the script and proposes again, so you only approve the next
  card. If the server stops mid-build, nothing is saved.
- **Decline** saves nothing, and the agent asks what to change.
- Nothing is saved if the script in Project settings, or the set of build secrets' names, changed after the agent read it: the card
  says so, and the agent reads it again and proposes again.
- A newer proposal from the same chat replaces its waiting one.

### Ask for a fix or a change

You don't need `/bootstrap` to change an existing script. In any chat of the project, ask:
"the image build failed, fix the bootstrap script" or "add Postgres 16 client tools to the
bootstrap script". The agent reads the script, its build state and the end of the last build
log with `switchboard_project_bootstrap`, then proposes the change the same way. It sees the
build secrets' names, not their values, and the build log it reads has the project's secrets
masked as a safety net (not a guarantee: a value transformed some other way isn't caught). Chats an [automation](../concepts/automations.md) started, and the agents they start,
can read the script but can't propose a change.

![The / list offering /bootstrap under Skills](../assets/slash-picker.png)
