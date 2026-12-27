---
title: Use your Claude subscription
description: Run your agents on a Claude Pro or Max plan through the official Claude Code, with the plan's token kept on the server and out of the agents' containers.
sidebar_position: 3
tags: [how-to, models, providers]
---

# Use your Claude subscription

Agents can run on your **Claude Pro or Max plan** instead of an API key. Switchboard runs the
official **Claude Code** for them, signed in to your plan, and keeps everything else as it is:
OpenCode stays the agent loop, with Switchboard's tools, approvals, network rules, memory and
usage records. Claude Code is only the model; it gets none of its own tools.

:::warning Anthropic's terms may not allow this use

A Pro or Max plan is a consumer plan, under Anthropic's Consumer Terms of Service. Anthropic's
[Claude Code legal and compliance page](https://code.claude.com/docs/en/legal-and-compliance) (which links those terms) says that
signing in with a plan "is
designed to support ordinary use of Claude Code and other native Anthropic applications";
that third-party developers may not "route requests through Free, Pro, Max, or Ultra plan
credentials on behalf of their users" or "collect, store, or intermediate Claude.ai
credentials or session tokens"; that the plans' usage limits "assume ordinary, individual
usage"; and that Anthropic may enforce these restrictions "without prior notice". The same
page says this doesn't prevent "an end user from signing in to the unmodified Claude Code
binary with their own Claude subscription".

Switchboard runs the unmodified Claude Code, but it **stores your token on your server and
its gateway puts the token into Claude Code's requests**. That may fall outside what those
terms allow, and the risk (your plan limited or your account suspended) is yours. Read the
terms before you add a subscription. Use it only for your own work. For a server other people
use, or for unattended automations, use an Anthropic API key instead.

Switchboard sends nothing to Anthropic but the agents' model requests.

:::

## Add it

1. On any computer with Claude Code, run `claude setup-token` and sign in. It prints a token
   starting `sk-ant-oat01-`, valid for **one year**. It's a long-lived sign-in to your Claude
   account: treat it like a password.
2. In the app: **Settings → Models** (Ctrl+,) → **Add a provider** → **Anthropic** →
   **Claude subscription**. Give it a name, paste the token, and press **Add provider**.
   On a server with paired devices this needs an Owner device and a confirmation, as for
   any provider's key.

From the terminal (the token is asked for without echo, or read from stdin):

```sh
swbctl provider add "Claude plan" --kind claude-subscription
```

The provider lists the Claude models of the pinned Claude Code (Opus, Sonnet, Haiku and
Fable), each with tools, vision, reasoning and effort levels. Pick one for a chat, a
project's default or its agent model as you would any other.

<!-- source: internal/core/claudesub.go, internal/core/kinds.go (NormalizeProvider), internal/api/api.go (createProvider), Sh1d0w/switchboard:src/ModelsPane.qml -->

## How it works

- **The token stays on the server.** It's stored encrypted like an API key and sent only to
  `https://api.anthropic.com` (a subscription's address can't be changed). Backups carry it
  encrypted, as they do API keys: only the exported vault key opens it. A restore that
  discards the stored credentials leaves the subscription without a token: its chats then
  stop with "the Claude subscription has no token" until you use **Replace token**. Claude Code in a
  container is signed in with a placeholder; its requests go to the chat's gateway, which puts
  your token in the placeholder's place, records the usage and checks each request as it does
  for an API key.
- **Claude Code makes no other calls.** Containers run it with
  `CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1`: its only request is `POST /v1/messages`
  (measured with a mock of Anthropic's API: without the variable it would call Anthropic
  directly for feature flags and telemetry). Its updates are off too. Claude Code's changelog
  says sessions with custom certificate or TLS settings already send some model requests to
  paths under `/v1/messages/`, and all subscriptions behind a proxy or custom CA may from
  January 5, 2027. The gateway forwards `/v1/messages/count_tokens` (as for an API key) and
  `/v1/messages/evaluate_safeguards` (named in the pinned binary) the same way, on the chat's
  model only, and records any usage they report, but never as the chat's context or a
  compaction. Any other subpath, such as `/v1/messages/threads/…`, is refused with `404`;
  each refusal, and each request refused for its body (another model, say), is logged on the
  server (`gateway <chat>: refused POST "…"`). With a custom CA, and with the clock moved past
  January 6 and past February 16, 2027, Claude Code 2.1.352 still sent nothing but
  `POST /v1/messages` against the mock. These variables
  (`CLAUDE_CODE_*`, `DISABLE_*`, `OPENCODE_CLAUDE_PATH`) are set in every chat while a
  subscription exists and win over a project's own variables of the same name.
- **Claude Code sets a reply's length** (up to its own maximum for the model), for
  coordinators too: the room Switchboard keeps for a reply only sets when the conversation is
  summarised.
- **One pinned version.** Switchboard downloads the Claude Code release it was built with
  (`internal/claudecode/claude-code.lock`: the npm package's URL, size and SHA-256 for each
  CPU) from `registry.npmjs.org`, refuses any file that differs, and keeps only the program,
  in the data directory's `claude-code/<version>/` (about 400 MB). The server downloads it when
  you add the subscription in the app or with `swbctl` (and when it starts with one set up and
  hasn't the pinned version, after an update); each other machine at its first chat after
  that. A download that stops sending for a minute fails; it's tried three times in all. Containers
  mount it read-only at `/sb/claude`. A new version comes with a Switchboard release.
- **Every chat gets it while a subscription is set up**, whatever its own model, so switching
  a chat to a subscription model, or consulting one with an @-mention, needs no restart. Chats
  already running when you add (or remove) the subscription restart into the new setup at
  their next message, once idle.
- If Claude Code can't be downloaded (no route to npm, or a CPU it isn't made for), chats on
  the subscription's models don't start and say why (for 15 minutes the same answer comes
  without another download); other chats start without it. Their containers stay as they are
  for an hour, then an idle one restarts at its next message to try again.

<!-- source: internal/claudecode/claudecode.go, internal/core/claudesub.go (MountClaude, withClaudeMark), internal/core/runtime.go (chatSpec, containerArgs), internal/core/net.go -->

## What uses it, and what doesn't

Only agents' own work. Switchboard's own model calls never use a subscription (no request is
made with its token but the agents'):

- **Chat titles**: an agent on a subscription has the title the chat that started it gave it
  (`spawn_agent`'s `title`); without one, it keeps the first words of its task.
- **Model tests**: there's nothing to test; the models' capabilities are known.
- **Memory search**: a subscription's model can't embed memory.
- **Operator**: a subscription's model can't be Operator's model (Settings → Operator). Operator
  runs on Switchboard's own model client, not through Claude Code.

A subscription's model **can be the advisor** (a project's): the advice runs as a
read-only agent on it in the asking chat's container, through Claude Code like any agent's
requests (see [The advisor](../concepts/advisor.md#what-the-advisor-sees)).

**Usage** shows the tokens each chat used, at no cost (your plan covers them) unless you set
prices on the models. When you hit
your plan's limit (Anthropic answers `429`), a chat switches to the project's
[fallback model](providers-and-models.md#a-fallback-when-a-provider-keeps-limiting-you) if it
has one; otherwise it shows **Rate limited** with the time to try again.

## Your plan's limits

**Settings → Usage** shows how much of the plan's 5-hour and weekly windows is used and when
they reset, as Anthropic reported it with its last reply to one of the subscription's chats.

- The percentages cover everything on your plan, claude.ai included. They're as fresh as the
  last request, and the card says when that was. While nothing runs there's no new reading.
- Only the windows a reply names are shown: some plans have no 5-hour one. A separate weekly
  limit for one model isn't shown.
- Before the first reading (a new subscription or token, or a server just updated) it shows
  the tokens Switchboard counted. Anthropic doesn't publish the plan's allowance, so these
  can't be given as a share of it.

The readings come from the `anthropic-ratelimit-unified-5h-*` and `-7d-*` headers, which
Anthropic doesn't document. Their names and units are the ones Claude Code itself reads; they
haven't been checked against a real subscription's reply. If they're missing or change, the
card has no reading and chats go on as before.

<!-- source: internal/core/planlimits.go, internal/store/planlimits.go, Sh1d0w/switchboard:src/UsagePane.qml -->

## The token's year

The provider shows when its token runs out: a year after you saved it (Switchboard can't read
the token's own date, so a token made long before it was pasted ends sooner). From 30 days
before, the provider row shows a warning. To renew, run `claude setup-token` again and use
**Replace token** on the provider (API: `PATCH /api/v1/providers/{id}` `{"api_key"}`); the
year starts again. An expired or revoked token makes chats fail with Anthropic's sign-in
error until it's replaced.

## Who can use it

Like every provider: adding it, replacing its token and removing it are an Owner device's,
with a confirmation (device auth); any device that can use the server can run any project's
agents on your plan, and sees when the token runs out, never the token. See
[Access decisions](../concepts/access-decisions.md#device-auth).

## Not checked yet

Everything above was measured in the design spike, with the pinned Claude Code and the real
runner against a local mock of Anthropic's API, never with a real token
(`SB_CLAUDE_E2E=1 go test ./internal/claudecode -run TestPinnedBinaryOffline` repeats the
binary's part; it isn't in CI). Not yet confirmed: that Anthropic accepts the token from your server's address, which
`/v1/messages/` paths Claude Code really sends from 2027 (that switch may be Anthropic's own
flag, which a mock can't turn on), the
exact errors at a plan's limits, the model list and context sizes for each plan, and the
token's exact form (Switchboard takes `sk-ant-oat01-` followed by letters, digits, `-` and `_`
only, the characters such tokens are made of).

## Moving the pin

`scripts/bump-claude-code <version>|stable|latest` downloads the release's Linux packages, checks
them against npm's own integrity and writes the lock. It only moves the pin forward: when the
release isn't newer than the pin (npm's `stable` can be behind it), it says so and changes
nothing. To go back, revert the bump's commit. After a bump, run
`SB_CLAUDE_E2E=1 go test ./internal/claudecode -run TestPinnedBinaryOffline -v`: the new
binary against a local mock, where nothing but `POST /v1/messages` may leave. Update the
model list (`claudeSubModels`) if the release's models changed.
