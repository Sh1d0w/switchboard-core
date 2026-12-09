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
| `github.com/anthropics/anthropic-sdk-go/v2` | v2.15.0 | Anthropic's API (providers of kind `anthropic`) | yes |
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

## Measuring a change

```sh
v=1.0.0
for t in "" notui; do
  CGO_ENABLED=0 go build -trimpath -tags "$t" -ldflags "-s -w -X github.com/Sh1d0w/switchboard-core/internal/core.Build=$v" \
    -o /tmp/swbctl-${t:-tui} ./cmd/swbctl
done
ls -l /tmp/swbctl-*
go version -m /tmp/swbctl-tui | awk '$1 == "dep"' | wc -l
```

<!-- source: go.mod; internal/ui/imports_test.go; internal/cli/tuiview.go, tuiview_notui.go; .github/workflows/ci.yml -->
