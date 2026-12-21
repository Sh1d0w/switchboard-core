---
name: bootstrap
description: Analyse the project's repositories, write the bootstrap script that installs the tools they need, and propose it for Project settings → Bootstrap script
arguments: optional notes, e.g. "only the api repo" or "tests need Postgres 16"
---

# Write the project's bootstrap script

The goal: one bash script for **Project settings → Bootstrap script**. Switchboard runs it
once to build this project's image, and every chat of the project then starts from that image.
You propose it with `switchboard_project_bootstrap_save`; the user sees it as a diff against
the current script and approves it; the image is then built from it, and it's saved once that
build succeeds (a script that fails to build is never saved). Read the
current script, its build state and the end of its last build log first with
`switchboard_project_bootstrap` (when the user asks you to fix a failing build, start from that
log). It also leaves the current script in `/work/.scratch/bootstrap.sh`, exactly as saved: to
change it, edit that file and propose it with `switchboard_project_bootstrap_save(file:
"/work/.scratch/bootstrap.sh", reason)`. Never retype a long script into the call. The image's
own copy, `/sb/bootstrap.sh`, is root's and may be older. Notes the user added after
`/bootstrap` come first.

## 0. Who does the work

If you are the project's orchestrator (its lead), or `/work` has no repositories: don't
analyse anything yourself. Start one agent with `switchboard_spawn_agent` (role `bootstrap`)
with this task: "Load the `bootstrap` skill with `switchboard_skill` and follow it: write this
project's bootstrap script, propose it with `switchboard_project_bootstrap_save`, and report
what it installs and what you verified." Add the user's notes. When it reports, tell the user
in a few lines what it proposed and that its approval card is waiting (in that agent's chat and
in Needs you), then stop.

Otherwise do it yourself, starting with a todo list: investigate, write, verify, deliver.

## 1. What the image already has

The image is built `FROM switchboard/base`, which is `node:24-trixie-slim`:

- Debian 13 (trixie), on amd64 or arm64 (`dpkg --print-architecture`). Its packages are
  current enough for most projects (Qt 6.8 via apt, not preinstalled; Python 3.13, GCC 14).
- Node.js 24 with npm and corepack.
- Python 3.13 (`python3`) but **no pip and no working venv** (`python3-pip` and `python3-venv`
  aren't installed: `python3 -m venv` fails).
- git, ca-certificates, curl, jq, ripgrep (`rg`), unzip, xz-utils, procps, less, make, g++/gcc.
- Fonts: DejaVu, Liberation, the URW clones, Inter, Montserrat, Lato, Open Sans, Manrope, Sora,
  Bebas Neue, League Spartan, Comfortaa, JetBrains Mono, Courier Prime, Noto Color Emoji.

Your own container is built from the same image (plus the project's current bootstrap script,
if it has one: tools you find beyond this list came from it, and the new script replaces it, so
keep what is still needed). Don't reinstall what's there.

## 2. How the script runs

- As **root**, at image build time (`docker build`), with internet access. Switchboard puts
  `#!/usr/bin/env bash` and `set -euo pipefail` above it: a failing command fails the build,
  **except one inside a `&&` or `||` chain**: bash's `set -e` ignores those (only the chain's
  last command counts). `apt-get install … && rm -rf …` that fails goes on as if nothing
  happened, and the image is built without the packages. So write **one command per line**,
  never `&&`/`||` chains at the top level. Don't add a shebang.
- Switchboard also fails the build when apt prints an error (`E: …`), but other tools'
  failures inside a chain would still slip through. (A script that handles an apt error on
  purpose, `apt-get install a || apt-get install b`, needs the comment
  `# switchboard: apt errors handled`; avoid that unless a package really differs by release.)
- It doesn't see the repositories: it can't install the projects' own dependencies (npm, pip,
  Go modules). Install the toolchains and package managers those need; the agents fetch the
  dependencies themselves.
- Non-interactive: `export DEBIAN_FRONTEND=noninteractive`, `apt-get install -y`, no prompts.
- **No secrets in the script**: it ends up in the image and the build log. Something that needs
  a credential (a private registry, a licence) uses a **build secret**: the user adds it in
  Project settings → Secrets with scope "build", and the script reads it from
  `/run/secrets/<NAME>`, which exists only during the build.
- Agents later run as an ordinary user (not root, no sudo) with their own HOME (`/home/sb`,
  replaced when a chat starts). So:
  - install system-wide, in `/usr/local` or `/opt/<tool>`, never under `/root` or `$HOME`;
  - put every command on PATH with a link in `/usr/local/bin` (`export PATH=…` in the script
    doesn't reach the agents);
  - leave files readable (and runnable) by every user;
  - variables the agents need (`JAVA_HOME`, `RUSTUP_HOME`…) go in Project settings →
    Environment variables: list them in your notes.
- The image is rebuilt only when the script changes, so make it deterministic.

## 3. Investigate the repositories, broadly

For each repository under `/work` (`ls /work`), read rather than guess:

- **Docs**: README, CONTRIBUTING, `docs/` (look for "Getting started", "Prerequisites",
  "Development", "Building", "Testing").
- **CI**: `.github/workflows/*.yml`, `.gitlab-ci.yml`, `.circleci/`, `Jenkinsfile`,
  `azure-pipelines.yml`, `bitbucket-pipelines.yml`. Usually the most reliable list of what a
  build and test run needs: `setup-*` actions and their versions, apt installs, services.
- **Containers and dev environments**: `Dockerfile*`, `docker-compose*.yml` (services the tests
  use), `.devcontainer/devcontainer.json`, `flake.nix`, `shell.nix`, `Vagrantfile`.
- **Version pins**: `.tool-versions`, `mise.toml`/`.mise.toml`, `.nvmrc`, `.node-version`,
  `package.json` (`engines`, `packageManager`), `.python-version`, `pyproject.toml`
  (`requires-python`, build system), `go.mod` (`go`, `toolchain`), `rust-toolchain(.toml)`,
  `.ruby-version`, `.java-version`, `pom.xml`/`build.gradle*` (toolchains), `global.json`,
  `composer.json`.
- **Build files and scripts**: `Makefile`, `CMakeLists.txt`, `*.pro`, `meson.build`,
  `justfile`, `Taskfile.yml`, `scripts/`, `bin/`. Note native dependencies: Qt, CMake,
  pkg-config libraries, protobuf, database client libraries, OpenSSL headers, browsers.
- **Tests**: the exact commands (`make test`, `npm test`, `go test ./...`, `pytest`…) and what
  they need: a database or service (Postgres, Redis…), a browser (Playwright, Puppeteer: the
  chat's browser serves them; don't install one), a display
  (Xvfb, or `QT_QPA_PLATFORM=offscreen`), the linters and formatters CI runs.

Search across all of them, for example
`rg -n --hidden "apt-get install|brew install|setup-(go|node|python|java)|version" /work -g '!**/node_modules/**'`.
For each tool, note the version wanted and the file that says so. When files disagree (README
says Node 18, CI uses 20), trust CI and mention it.

## 3a. Nested runtimes: mirror before the first inner pull

Applies whenever a bootstrap (or the project it serves) runs Docker inside a container or VM
and then another runtime inside that. The inner runtime has its own image store: it does
**not** inherit the host Docker VM's shared image cache, even though host `docker pull` and
`docker build` use it. The cache serves k3d/k3s, kind and BuildKit (their configs are in
`/sb/docker/registry`). Docker-in-Docker, and minikube or anything else on an inner dockerd,
can't use it: the cache needs the registry's name in each request, which dockerd doesn't send.

- **Configure the registry mirror before the first pull by the inner runtime**, not only
  afterwards. k3d pulls the `rancher/k3s` node image through the host Docker, which already
  uses the cache; `--registry-config` covers what k3s's containerd pulls inside the node.
  Installing the mirror after cluster creation means the k3s system images were already pulled
  from upstream.
- Example: pass `--registry-config /sb/docker/registry/registries.yaml` on
  `k3d cluster create` (mirror at `198.18.0.1:31998`). Keep any later merged write to the
  node's `/etc/rancher/k3s/registries.yaml` only for extra config, e.g. gcr.io auth; k3s reads
  that file only at start, so restart the node after writing it.
- Related: each chat's Docker VM disk is fresh, even when the project image is reused. The
  machine's shared image cache is keyed by digest and tags are always re-checked, so a
  first-seen or evicted digest still downloads once. `ContainerCreating` after a Tilt or
  similar restart does not necessarily mean every layer was re-downloaded.

## 4. Write the script

Rules:

- **Pinned versions**: the one the repositories ask for; for a range, the newest release in it,
  pinned exactly.
- **Every download verified** with a checksum the vendor publishes. Have the script fetch the
  vendor's checksum file or API at build time (`SHASUMS256.txt`, `*.sha256`, `checksums.txt`,
  Go's `https://go.dev/dl/?mode=json&include=all`), or paste a value you fetched from the
  vendor in this session. **Never write a checksum from memory**: an invented one fails the
  build, or worse. If a vendor publishes none, say so in a comment.
- **Idempotent**: running it twice works (check before installing, `mkdir -p`, `ln -sf`,
  remove an old copy before extracting).
- Debian packages: `apt-get update`, then one `apt-get install -y --no-install-recommends …`,
  then `rm -rf /var/lib/apt/lists/*`, **each on its own line** (no `&&`). Prefer Debian's
  package when its version fits; a vendor release otherwise. A third-party apt repository gets its key in `/etc/apt/keyrings` and
  `signed-by=` on that source only.
- Both architectures where the vendor ships both (`arch="$(dpkg --print-architecture)"`), or a
  clear error for the other.
- **A short comment above each step**: what, which version, and why (the file that asks for it).
- Don't start services (there's no init system in the image). If the tests need Postgres or
  Redis, install them and say in your notes how a chat starts them (for example a start hook).
- Remove downloads from `/tmp` when done.
- **End with a verification block**: each tool's version command (`go version`,
  `qmake6 --version`, `command -v xvfb-run`…), one per line. A tool that didn't install then
  fails the build at once, with its name in the build log, instead of surprising a chat later.

Skeleton (adapt it; the Go step shows the checksum pattern):

```bash
export DEBIAN_FRONTEND=noninteractive
arch="$(dpkg --print-architecture)" # amd64 or arm64
# fetch URL FILE SHA256: download a file and check it
fetch() { curl -fsSL --retry 3 "$1" -o "$2" && echo "$3  $2" | sha256sum -c --quiet -; }

# System packages: pkg-config and libpq for the api's Postgres driver (api/README.md)
# (one command per line: set -e doesn't stop at a failure inside a && chain)
apt-get update
apt-get install -y --no-install-recommends pkg-config libpq-dev
rm -rf /var/lib/apt/lists/*

# Go 1.23.4 (api/go.mod), checksum from go.dev's release list
go_version=1.23.4
if [ "$(/usr/local/go/bin/go env GOVERSION 2>/dev/null)" != "go$go_version" ]; then
  go_file="go$go_version.linux-$arch.tar.gz"
  go_sha="$(curl -fsSL 'https://go.dev/dl/?mode=json&include=all' | jq -r --arg f "$go_file" '.[].files[] | select(.filename == $f) | .sha256')"
  fetch "https://go.dev/dl/$go_file" /tmp/go.tgz "${go_sha:?no checksum for $go_file}"
  rm -rf /usr/local/go
  tar -xzf /tmp/go.tgz -C /usr/local
  rm /tmp/go.tgz
fi
ln -sf /usr/local/go/bin/go /usr/local/go/bin/gofmt /usr/local/bin/

# Verify: a missing tool fails the build here
go version
pkg-config --modversion libpq
```

Patterns for common tools:

- **Another Node.js major** (the base `node` is 24): the official tarball from
  `https://nodejs.org/dist/vX.Y.Z/node-vX.Y.Z-linux-<x64|arm64>.tar.xz` into `/opt/node<major>`,
  its checksum from `https://nodejs.org/dist/vX.Y.Z/SHASUMS256.txt`; link it as
  `/usr/local/bin/node<major>`, or over `node`/`npm`/`npx` only if the project can't run on 24.
- **pnpm, yarn and other npm tools**: `npm install -g pnpm@X.Y.Z` (npm checks the package's
  integrity), then `npm cache clean --force`.
- **Python tools** (no pip or venv in the image): `apt-get install python3-pip python3-venv` for
  Debian's, or uv: its release binary from GitHub (a `.sha256` file sits next to each asset)
  in `/usr/local/bin`, with `UV_TOOL_DIR=/opt/uv/tools UV_TOOL_BIN_DIR=/usr/local/bin
  UV_PYTHON_INSTALL_DIR=/opt/uv/python UV_PYTHON_BIN_DIR=/usr/local/bin` exported in the script so
  tools and Pythons land system-wide (and `UV_PYTHON_INSTALL_DIR=/opt/uv/python` in the
  project's environment variables, so agents' uv finds them).
- **Rust**: `rustup-init` from `https://static.rust-lang.org/rustup/archive/<ver>/<target>/rustup-init`
  (checksum at the same address plus `.sha256`), run with `RUSTUP_HOME=/opt/rustup
  CARGO_HOME=/opt/cargo` and `-y --no-modify-path --profile minimal --default-toolchain <ver>`;
  link `/opt/cargo/bin/*` into `/usr/local/bin`, and ask for `RUSTUP_HOME=/opt/rustup` in the
  project's environment variables.
- **Java**: Debian's `openjdk-17-jdk-headless`; other versions from Adoptium's apt repository.
  Maven or Gradle only when the repository has no wrapper (`mvnw`, `gradlew`).
- **Binaries from GitHub releases**: most publish `checksums.txt` or `<asset>.sha256`; fetch it
  and take the line for your file.

## 5. Verify before handing it over

You can't run the script as root here: you aren't root, there's no sudo and no Docker. Check
what you can, and say exactly what you checked:

1. Save it to a file and run `bash -n` on it (and `shellcheck` if it's installed).
2. Run each download step yourself into a scratch directory: the same URLs and checksum
   lookups, extracted under `$HOME/bootstrap-check/`, then the tool's version command from
   there (for example `$HOME/bootstrap-check/go/bin/go version`). That proves the URLs,
   checksums and archive layouts. The project's network policy may block a host: say so.
3. Check **every** Debian package name exists in trixie, without root (a name from another
   release, or a module Debian doesn't ship, fails the build; don't skip this):

   ```bash
   mkdir -p ~/apt/lists/partial ~/apt/cache/archives/partial
   o="-o Dir::State::Lists=$HOME/apt/lists -o Dir::Cache=$HOME/apt/cache -o Debug::NoLocking=1"
   apt-get $o update -qq 2>/dev/null; apt-cache $o policy <package>…   # "Candidate: (none)": no such package
   ```

   Report each package you checked; never write "checked at name level" for names you didn't
   look up.

4. Read the script once more as root would run it: absolute paths, nothing that depends on your
   HOME or the repositories, no step that fails on a second run.
5. Once the image is rebuilt, a new chat can confirm each tool's version as the agent user
   (`go version`…). Offer that.

## 6. Deliver

1. Propose the **whole script** with `switchboard_project_bootstrap_save` (`script`: nothing
   elided and no placeholders, it replaces the current script; `reason`: one line; `notes`:
   what the user must add in Project settings themselves: build secrets with their names and
   purpose, environment variables for chats, private registries, services the tests need and
   how to start them). The user approves it from a card that shows the diff.
2. Your reply (an agent: your `switchboard_report`): a short list of what it installs, which
   version, and why (the file that asks for it); the same notes; and what you verified and
   what you couldn't, honestly ("package names checked, not installed"). Don't repeat the
   whole script: the card shows it.
3. When the image build fails, you get a message with the end of its log: the script was not
   saved, so fix it and propose it again. If it was declined, ask what to change. Once it's
   saved (a note says the image is ready), offer the version check of step 5.
