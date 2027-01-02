---
title: Dependencies
description: The Go modules Switchboard depends on, why each is there, what it costs in the binary, and the rules for adding or updating one.
sidebar_position: 2
tags: [contributing, dependencies]
---

# Dependencies

Small things are built in-house (the QR code, the code highlighter, the NDJSON writer). A new
module is added only with the user's approval, recorded here with what it costs.

## The rules

- **Exact versions**, pinned in `go.mod`; `go.sum` is committed.
- **Updates only through a reviewed change** that shows the `go.sum` diff and, for anything in
  the binary, the size before and after (the recipe below).
- **One major line per family**: the four Charm libraries are all on v2.
- **Contained**: a library used for one job is imported by one package. Charm is imported only
  by `internal/ui/tui`; the test `TestOnlyTUIImportsCharm` (`internal/ui/imports_test.go`) and
  CI's step "Charm stays in internal/ui/tui" fail otherwise. So replacing or removing it
  touches one package, and `go build -tags notui` builds swbctl without it (line prompts
  instead of the terminal UI).

## Direct requirements

| Module | Version | Why | In the binary |
|---|---|---|---|
| `github.com/anthropics/anthropic-sdk-go/v2` | v2.15.0 | Anthropic's API (providers of kind `anthropic`): `internal/core` and its model client `internal/core/llm` | yes |
| `modernc.org/sqlite` | v1.62.0 | the server's database, without cgo | yes |
| `golang.org/x/sys` | v0.49.0 (unchanged by the setup engine) | tests read terminal modes with it (the pty end-to-end runs); already required indirectly, by sqlite (Charm needs it too) | yes (through sqlite and Charm) |
| `charm.land/bubbletea/v2` | v2.2.0 | the terminal UI of `swbctl setup` and of `swbctl` alone: the event loop, keys, resize | yes |
| `charm.land/lipgloss/v2` | v2.1.1 | its styles and layout | yes |
| `charm.land/huh/v2` | v2.0.3 | its form fields (typed text, the masked sudo field, confirm) | yes |
| `charm.land/bubbles/v2` | v2.2.2 | its spinner and download bar | yes |
| `github.com/charmbracelet/colorprofile` | v0.4.3 | the colour profile (`NO_COLOR` gives plain ASCII) | yes |
| `github.com/charmbracelet/x/ansi` | v0.12.0 | cutting styled lines to the terminal's width | yes |
| `github.com/charmbracelet/x/exp/teatest/v2` | v2.0.0-20261206002344-4cc49e817cf1 | tests: driving the terminal UI at fixed sizes | no (tests only) |
| `github.com/creack/pty` | v1.1.24 | tests: the end-to-end runs of the real swbctl on a pseudo-terminal | no (tests only) |

The Charm libraries were approved by the user for the terminal UI of `swbctl setup` and
`swbctl` alone: forms, spinners, resize, key handling and an accessible mode, maintained by a
funded team, rather than weeks of in-house terminal code. The QR code of the approval link
stays in-house (`internal/ui/tui/qr.go`).

## What Charm costs

Measured on 2026-12-08 at the commit that added `swbctl setup`, building
`CGO_ENABLED=0 go build -trimpath -ldflags "-s -w -X …core.Build=1.0.0" ./cmd/swbctl` (linux/amd64,
Go 1.26):

| Build | Stripped | Unstripped |
|---|---|---|
| before the setup engine | 31,105,184 bytes | |
| with the setup, `-tags notui` (no Charm) | 31,563,936 bytes (+0.44 MiB) | 47,251,798 bytes |
| with the setup and the terminal UI (the release build) | 34,111,648 bytes (+2.87 MiB in all) | 50,641,040 bytes |

So Charm itself adds **2,547,712 bytes (2.4 MiB, +8.1%)** to a stripped swbctl, and the setup
engine with its plain and JSON views 0.44 MiB. The design's limit was 6 MB.

**Modules linked into the binary:** 23 more (49 against 26): the four libraries, `colorprofile`,
`x/ansi` and their indirect modules `atotto/clipboard`, `catppuccin/go`,
`charmbracelet/{harmonica,ultraviolet}`, `charmbracelet/x/{exp/ordered,exp/strings,term,termios,windows}`,
`clipperhouse/{displaywidth,uax29/v2}`, `lucasb-eyer/go-colorful`, `mattn/go-runewidth`,
`mitchellh/hashstructure/v2`, `muesli/cancelreader`, `rivo/uniseg` and `xo/terminfo`. Test-only:
`teatest/v2`, `creack/pty`, `aymanbagabas/go-udiff`, `charmbracelet/x/exp/golden`.

**At start-up:** the serving paths (`swbctl serve`, `swbctl machine serve`) never start the
terminal UI. Charm's package initialisers run in every swbctl process and take about 0.14 ms
together, with no terminal I/O (`GODEBUG=inittrace=1 swbctl version`).

## The chat image's system packages

The chat image (`images/base/Dockerfile`) is Debian's: what agents need is installed from Debian
with apt, and every layer says what it's for and what it weighs. Debian's packages are reviewed,
signed and updated by Debian's security team, and the image pins its starting point by digest.
Nothing comes from a language's package registry (pip, npm) while the image builds, with two
exceptions, below: python-pptx and the Grok Build SDK.

| Layer | Packages | Why | Size |
|---|---|---|---|
| media, X, the renderer's libraries | `ffmpeg`, `imagemagick`, `scrot`, `xvfb`, `fonts-urw-base35`, `libnss3`, `libgbm1`, `libgtk-3-0t64`… | screenshots, recordings, motion videos; what Switchboard's renderer and apps with windows load (no browser: web pages use the chat's browser) | 580 MB unpacked (measured 2026-12-15) |
| renderer | Chrome for Testing's `chrome-headless-shell`, the chat's browser's version (`internal/chatweb/browser.lock`), by URL and SHA-256, in `/usr/lib/switchboard/render`, off `PATH` | graphics, motion videos, HTML to PDF, offline (`runner/render.ts`) | 294 MB unpacked (measured) |
| everyday tools | `git`, `curl`, `ripgrep`, `jq`, `python3`, `make`, `g++`, `xdotool`… | an agent's shell | |
| fonts | Inter, Montserrat, Lato, Open Sans, Manrope, Sora, Bebas Neue, League Spartan, Comfortaa, JetBrains Mono, Courier Prime, Noto Color Emoji | what agents design and render | about 85 MB |
| documents | `libreoffice-writer-nogui`, `libreoffice-impress-nogui`, `poppler-utils`, `qpdf`, `python3-docx`, `python3-pypdf`, `python3-lxml`, `python3-pil`, `python3-xlsxwriter`, `python3-typing-extensions`, `fonts-crosextra-carlito`, `fonts-crosextra-caladea` | PDF, Word and PowerPoint files ([HELP-029](../reference/features.md#help-029--pdf-word-and-powerpoint-files)): LibreOffice lays out and converts Office files, poppler reads and draws PDFs, qpdf merges and splits them, python-docx and pypdf script edits, Pillow, XlsxWriter and typing_extensions are what python-pptx imports, Carlito and Caladea have Calibri's and Cambria's metrics | 396 MB unpacked (measured) |
| python-pptx | `python-pptx` 1.0.2, from PyPI | scripted changes to a deck beyond `sbdoc`'s (pictures, tables, charts and their data, text boxes, notes) | 3 MB unpacked (measured) |
| Grok Build SDK | `@cursor/sdk` 1.7.0, `@statsig/js-client` and `@statsig/client-core` 3.31.0, `zod` 4.6.7, from npm, in `/usr/lib/switchboard/grok` | chats on the user's [Grok plan](../how-to/grok-plan.md) | 19 MB unpacked (measured) |

The document layers were approved by the user with the feature (2026-12-09). Smaller choices
made there: Writer and Impress only (no Calc, Base, Java or UI: `-nogui`), no pandoc (190 MB on
its own), no Tesseract.

**The Grok Build SDK is xAI's, under its terms of service, not a free licence.** The user chose
it for the Grok plan (2027-01-02). Each server downloads it from npm when it builds the image, so
Switchboard passes no copy on. Only its ES modules and the three packages they load are kept
(none of its CPU-specific ones), unpacked without npm or install scripts, each archive at least
7 days old and checked against the SHA-256 in the Dockerfile.
The gateway's two hosts are in xAI's documents: `api.cursor.com` is its REST API, and its
[network page](https://docs.grok.com/build/agents-window/enterprise/network-configuration) lists `api2.cursor.sh` for
"most API requests". That page names `api5.cursor.sh` for agent requests; whether `api2` takes the
SDK's runs over HTTP/1.1, as the relay sends them, isn't checked with an account yet.

**python-pptx is the one Python package from outside Debian** (MIT; Debian doesn't package it), approved
by the user (2026-12-09). How it's kept as safe as a Debian package:

- **One exact release, at least 7 days old** (1.0.2, of 2024-08-07), as for npm packages and Actions here.
- **Checked by hash.** The build downloads the release's wheel (`python_pptx-1.0.2-py3-none-any.whl`,
  pure Python) and stops unless its SHA-256 is the one in the Dockerfile (`PPTX_SHA256`, PyPI's
  digest for that file). To move on, change `PPTX` and `PPTX_SHA256` together.
- **No pip.** A wheel is a zip: it's unpacked into `/usr/local/lib/python3.13/dist-packages`,
  which Debian's `python3` reads and apt never writes, so Debian's own Python packages stay as
  apt installed them (this is what `pip install --break-system-packages` would do, without
  installing pip, and without pip resolving and downloading anything else).
- **Its dependencies are Debian's**: lxml, Pillow, XlsxWriter and typing_extensions, from the
  layer above. The build imports all of them and fails if one is missing.

## Docker for agents: what each machine builds and needs

Each machine builds what its chats' Docker runs from `images/vm/Dockerfile`, with its own Docker,
once per change of that folder ([Docker for agents](../how-to/docker-for-agents.md)). Every
download is one exact release, checked against its SHA-256 for each CPU in the Dockerfile; to
move one on, change its version and both of its sums together, to a release at least 7 days old.

| What | From | Why | Target |
|---|---|---|---|
| Debian trixie-slim (by digest) and its packages: the kernel, systemd, iptables, iproute2, e2fsprogs | Debian | the VM's root disk and kernel | default (the VM) |
| Docker 29.10.2 (`docker-29.10.2.tgz`: dockerd, containerd, runc, docker-proxy, docker-init, the CLI) | Docker's static releases | the daemon (in the VM, or the engine), the `docker` command (for the chats) | both |
| Docker Compose 5.8.1, Buildx 0.39.1 | their GitHub releases | the command's plugins, for the chats | both |
| RootlessKit (`docker-rootless-extras-29.10.2.tgz`, only `rootlesskit` from it) | Docker's static releases | the compose tier's engine: its user, mount, network and process namespaces ([Docker without a VM](../how-to/docker-for-agents.md#docker-without-a-vm)) | `engine` |

RootlessKit was approved by the user for the compose tier (2026-12-12), from Docker's own
release of the same version as the daemon rather than a separate project's.

The machine's own packages, which Switchboard never installs silently: QEMU (`qemu-system-x86`;
`qemu-system-arm` on arm64), virtiofsd for VMs, installed by `swbctl machine setup --kvm` when
its owner runs it, or as part of setting up a machine; the
subordinate id tools (`uidmap`: `newuidmap`, `newgidmap`) for a root install's VMs and for the
compose tier, which also uses the machine's `ip`, `iptables` and `unshare` (its probe).

<!-- source: go.mod; internal/ui/imports_test.go; internal/cli/tuiview.go, tuiview_notui.go; .github/workflows/ci.yml; images/base/Dockerfile; images/vm/Dockerfile; internal/chatvm/setup.go, capability.go -->
