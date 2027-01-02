---
title: FAQ
description: Short answers to common questions about Switchboard.
sidebar_position: 7
tags: [faq]
---

# FAQ

### Do I need accounts or an API token to use the server?

No. The server listens on `127.0.0.1` and is reached over your private mesh only (Tailscale's
`tailscale serve`, or a listener on your Headscale, WireGuard, NetBird, ZeroTier or Nebula
interface), or an SSH tunnel. There are no accounts: each app is paired once with a code, and the
server answers only paired devices. See [Security model](concepts/security-model.md).

### Do I need Tailscale?

No. Tailscale is the default because the setup can do everything for you, but you can pick
Headscale, a WireGuard, NetBird, ZeroTier or Nebula mesh you already run, or just an SSH
tunnel. See [Choose the server's network](how-to/networks.md).

### What happens when Tailscale updates?

An update restarts tailscaled, which drops every connection through the tailnet for the
few seconds it takes to come back. Switchboard is built for that: machine agents reconnect
on their own, running chats keep going, and the app picks up where it left off. The setup
turns on Tailscale's auto-update so computers stay current with no SSH session at all. Two
cautions: don't update while an Add-machine setup is running (it works over SSH through the
tailnet), and update the server's own Tailscale last in a tailnet-wide round. See
[Keeping Tailscale up to date](how-to/networks.md#keeping-tailscale-up-to-date).

### Can I put it on my home LAN, or behind a public reverse proxy?

No, on purpose. An app's token controls the server: on a plain LAN anyone who can read the Wi-Fi's
traffic could take it, and behind a public proxy anyone could try the front door. The server refuses to listen anywhere but loopback and a mesh interface. A reverse
proxy is fine when it is itself bound to your mesh only.

### Can agents see my API keys or Git tokens?

No. Model calls go through a gateway on the host that adds the key; Git pushes run on the
host with your connection's token. Neither enters a container. Agents do see **Chat**-scope
secrets you give them.

### Can agents use Jira, Linear or GitHub issues?

Yes, through [connected tools](concepts/connected-tools.md): add the service's MCP server in
**Settings → Connections → Connected tools**, sign in once, then switch it on in each
project that should use it. Tools that only read run on their own; tools that create or
change things wait for your approval, unless you allow them. See
[Connect Jira, Linear, GitHub and other tools](how-to/connect-tools.md).

### Can agents see my Jira or Linear sign-in?

No. Connected tool sign-ins stay on the control plane, encrypted; the control plane makes the
calls and adds the sign-in. Agents only see the tools and what they return.

### Can an agent add its own MCP server?

No. Servers are added only in Settings (or with `swbctl` or the API), and a model request
that names vendor-side MCP servers is refused.

### Can an agent push to GitHub on its own?

Only its own work, as a draft: an agent the coordinator started opens a draft pull request of its
own branch, and keeps that branch up to date, without asking. Any other push or pull request needs
a grant on your own message (the **Allow** chips) or your approval of the exact commit. See
[Grants and approvals](concepts/grants-and-approvals.md).

### Can I use my Claude, ChatGPT or Grok subscription?

A Claude Pro or Max plan, yes: agents run it through the official Claude Code, and the token
stays on the server, out of the agents' containers. See
[Use your Claude subscription](how-to/claude-subscription.md). Read its warning first:
Anthropic's terms say plan sign-ins are for ordinary use of its own apps, and that third
parties may not store or intermediate plan tokens, which is what Switchboard's server does.
The risk to your account is yours.

A ChatGPT plan, yes: you sign in with ChatGPT, through OpenAI's own programme for open-source
apps. It hasn't been checked with a real account yet. See
[Use your ChatGPT plan](how-to/chatgpt-plan.md).

A Grok plan, yes: with your personal API key, through xAI's Grok Build SDK. Read its warning about
xAI's terms first; it hasn't been checked with a real account yet either. See
[Use your Grok plan](how-to/grok-plan.md).

### Which models work?

Any model behind an OpenAI-compatible endpoint, and Anthropic, OpenAI and Google models with
an API key, as long as the model **calls tools** reliably. Press **Test** to check. Through
[OpenRouter](how-to/openrouter.md), hundreds more with one account.

### Why doesn't the coordinator just do small jobs itself?

It has no checkout, on purpose: it stays fast and your chat with it stays readable. Even
small code questions go to an agent. You can always open an agent and talk to it directly.

### Can I talk to an agent directly?

Yes. Click it in the sidebar. The coordinator gets a copy, so the rest of the team stays in
step.

### How many agents can run at once?

Four working agents per project. Idle and finished agents don't count. Only the coordinator
(or a plain chat) starts agents; agents can't start agents of their own.

### Where is my work if I close the app?

On the server. The app is only a view: close it, and agents keep working. Another computer
connected to the same server shows the same projects and chats.

### What happens to uncommitted work when a chat is cleaned up?

It's never thrown away silently. Before freeing a workspace, Switchboard checks it, and keeps
it (and tells you) if anything is unsaved. Only **Discard and mark done**, after you confirm,
loses it. See [Done, archive, retention and deletion](concepts/done-archive-retention.md).

### Does deleting a chat delete my pull request?

No. Anything pushed to GitHub or GitLab stays there. Deleting removes the chat's branch in
Switchboard's own copies, its transcript and its artifacts.

### Can I switch models mid-chat?

Yes: **Ctrl+P** → Switch model. Files and branch stay; the agent continues from a brief of the recent
conversation. Switched while it's working, it stops that step and carries on by itself on the
new model; switched between turns, the brief goes with your next message.

### How do I make every agent follow a convention?

Tell any agent: "from now on, …". It saves the rule to `RULES.md` in project memory, which
is in every agent's instructions, on every model. Or edit `RULES.md` in the Memory tab
(Ctrl+P → Memory). When you change your mind, say so: the agent replaces the rule.

### Does memory fill up every agent's context as the project grows?

No. Only your rules (`RULES.md`) are in every agent's instructions. Facts, notes and the log
of finished work stay in memory, and the few passages a message is about come with it
(at most 3, 1,800 bytes). See [Project memory](concepts/memory.md#how-agents-get-it).

### Can I run Switchboard without a GPU?

Yes. Use a vendor's API, or a model server elsewhere on your mesh. Memory search by
keywords needs no model; search by meaning needs an embedding model, which can be small.

### Can chats run on macOS or arm64 machines?

The control plane runs on Linux amd64 or arm64. Pool machines are Linux
on either too, [set up the same way](how-to/add-machines.md), or an Apple Silicon Mac with Docker
Desktop: [Use a Mac as a machine](how-to/mac-machines.md). Chats there run Linux, not macOS, so
they can't build Xcode projects.

### How do I back up?

Turn on encrypted backups to S3-compatible storage in **Settings → Backups**: they're off
until you set them up. A new server is restored from the app's first screen or with
`swbctl restore`. See [Back up and restore](how-to/backup-restore.md).

### Is there a phone app?

Yes: the Android app, [on Google Play](https://play.google.com/store/apps/details?id=com.beyondrealitystudio.switchboard). It connects to your server over your tailnet
or mesh, like the desktop app; see [Install](getting-started/install.md#on-your-phone). What it
can do beside the desktop is in the [feature inventory](reference/features.md).

### Can I use Switchboard from scripts?

Yes: `swbctl` and the REST API. See the [swbctl reference](reference/swbctl.md) and the
[REST API](reference/rest-api.md).

<!-- source: pages linked above; internal/core/engine.go:78-83; internal/setup/setup-host.sh -->
