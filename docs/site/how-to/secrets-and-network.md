---
title: Secrets, variables and network policy
description: Give chats the credentials they need with the right scope, and decide which internet hosts they may reach.
sidebar_position: 5
tags: [how-to, security, network, secrets]
---

# Secrets, variables and network policy

## Variables

**Project settings → Environment → Variables** takes `KEY=VALUE` lines. Every chat of the
project gets them in its environment. They're not secret: use them for settings such as
`GOFLAGS=-mod=mod` or `NODE_ENV=test`. Values can't contain newlines.

```sh
swbctl project set <project-id> --env GOFLAGS=-mod=mod --env NODE_ENV=test
```

`--env` replaces the whole list, so pass every variable each time.

OpenCode runs an agent's shell commands with defaults for working without a terminal, such as
`TERM=dumb`, `PAGER=cat` and `NO_COLOR=1`. A variable you set here wins over them. You can set
`NO_COLOR` empty but not remove it, and some tools take an empty one as "no colour" too. Git uses
the editor you set (`GIT_EDITOR`, `core.editor` or `EDITOR`); with none, a git command that needs
one fails at once.

<!-- source: internal/core/runtime.go (p.Env); internal/cli (set flags); runner/opencode-plugin/index.ts (SHELL_DEFAULTS, GIT_EDITORS) -->

## Secrets

**Project settings → Environment → Secrets.** Values are write-only (the app never shows them again) and
masked in every transcript, build log and event before anything is stored or sent. Each
secret has a **scope** that decides who can read it:

| Scope | Who sees it | Use it for |
|---|---|---|
| **Chat** | The agent, as an environment variable | API keys the code under test needs, a test database URL |
| **Start** | Only the [start hook](bootstrap-script.md#the-start-hook); deleted before the agent runs | Licence keys, credentials the agent shouldn't hold |
| **Build** | Only the [bootstrap script](bootstrap-script.md#secrets-in-the-build), as a BuildKit secret at `/run/secrets/NAME`, on the machine that builds the project's image (a pool machine that runs or checks the project, or the server for chats on it), for the build only. Changing its value builds the image again | Private registry tokens |

```sh
swbctl project secret <project-id> STRIPE_TEST_KEY --scope chat               # asks for the value, without echo
swbctl project secret <project-id> UNITY_LICENSE --value-stdin --scope start < Unity_lic.ulf   # all of the file
printenv NPM_TOKEN | swbctl project secret <project-id> NPM_TOKEN --value-stdin --scope build
```

The prompt reads one line; `--value-stdin` reads all of stdin (one trailing newline dropped), so
a value of several lines, like a licence file, goes that way. A value given on the command line
still works, with a warning (it lands in your shell history and the process list).

Delete one in the app (trash icon) or with `DELETE /api/v1/projects/{id}/secrets/{name}`
(there's no `swbctl` command for it).

<!-- source: Sh1d0w/switchboard:src/ProjectDialog.qml ("Secrets"); internal/api/api.go:198-202,938-963; internal/core/engine.go:135-163; internal/core/runtime.go:369-386; internal/core/imageshare.go (shareChatImage) -->

Things to know:

- Secrets are stored encrypted with the key in `vault.key`.
- **Chat** secrets reach the machine that runs the chat and are visible to `docker inspect`
  there, like any container environment. A **Chat** secret is readable by the agent, and so
  by anything that prompt-injects it: give agents test credentials, not production ones.
- Masking replaces exact values. Its base64, URL and JSON forms are recognised too;
  one the agent transforms in another way (split, say) isn't.
- Agents are told never to store secrets in memory.

<!-- source: docs/STATUS.md "Worth knowing"; internal/store/vault.go -->

## Network policy

**Project settings → Network & tools → Network** decides what a chat's container can reach on the internet:

| Policy | API value | What chats can reach |
|---|---|---|
| **Full internet** (default) | `open` | Any public host |
| **Allowlist** | `restricted` | Only the hosts you list, and presets |
| **No network** | `none` | Nothing. The model still works: it uses a separate channel. |

In **every** mode, these are refused: loopback, private and link-local addresses, CGNAT
(your tailnet), reserved ranges, and the server's own addresses and networks. The proxy
resolves the name first and checks the answers before it dials, so a DNS name pointing at
your LAN doesn't get through. A refused connection shows in the chat as a blocked-host line.

<!-- source: internal/core/net.go:21-128,230-245; internal/store/store.go:442,490-492; Sh1d0w/switchboard:src/ProjectDialog.qml ("Network") -->

### Allowlist entries

- An exact host: `api.stripe.com`.
- A wildcard: `*.example.com` matches any subdomain (`a.example.com`, `a.b.example.com`) but
  **not** `example.com` itself. List both if you need both.
- A preset:

| Preset | Hosts |
|---|---|
| `@npm` | `registry.npmjs.org`, `*.npmjs.org`, `registry.yarnpkg.com` |
| `@pypi` | `pypi.org`, `files.pythonhosted.org` |
| `@docker` | `registry-1.docker.io`, `auth.docker.io`, `production.cloudflare.docker.com`, `*.docker.io` |
| `@github` | `github.com`, `*.github.com`, `*.githubusercontent.com`, `codeload.github.com` |
| `@gitlab` | `gitlab.com`, `*.gitlab.com` |
| `@go` | `proxy.golang.org`, `sum.golang.org`, `storage.googleapis.com` |
| `@crates` | `crates.io`, `static.crates.io`, `index.crates.io` |
| `@pub` | `pub.dev`, `pub.dartlang.org`, `storage.googleapis.com` |
| `@debian` | `deb.debian.org`, `security.debian.org` |
| `@unity` | `*.unity.com`, `*.unity3d.com` |

<!-- source: internal/core/net.go:27-39,105-126 -->

```sh
swbctl project set <project-id> --network restricted --allow @go,@github,api.stripe.com
swbctl project set <project-id> --network none
```

Changes apply to running chats: the policy is pushed to machines when it changes.

<!-- source: docs/STATUS.md "Machines" (Egress is enforced on the machine with the project's policy, which is pushed to it when it changes) -->

### Connected tools and the network policy

[Connected tools](../concepts/connected-tools.md) (Jira, Linear, GitHub and other MCP
servers) are called by the control plane, not from the chat's container, so they don't go
through the egress proxy:

| Policy | Connected tools |
|---|---|
| **Full internet** | The servers on for the project: its own, those it switched on, and those on everywhere it didn't switch off. |
| **Allowlist** | The same servers, even when their host isn't in the list: **a server being on for the project is the allowance**. |
| **No network** | None. Agents aren't offered the tools, and a call fails as unavailable. The project's Connected tools section says "Turned off: this project has no network access." |

So you can see everything a project reaches, the Network section lists each attached
server's host under the policy: "Also reachable through Switchboard: mcp.atlassian.com
(Jira)".

![Project settings → Network & tools → Connected tools: Jira switched on, Linear waiting for a new sign-in](../assets/connected-tools-project.png)

<!-- screenshot needed: Project settings → Network & tools → Network with an Allowlist and the line "Also reachable through Switchboard: mcp.atlassian.com (Jira)" -->

<!-- source: internal/core/mcp.go (mcpAllowed, network check); internal/api/api.go (mcp_reach on GET /projects/{id}); Sh1d0w/switchboard:src/ProjectDialog.qml ("Also reachable through Switchboard") -->

### What a policy doesn't cover

- **It limits destinations, not what's sent.** Preset hosts such as GitHub and npm accept
  uploads.
- **Vendor-side tools.** What Anthropic or OpenAI do on their side (web fetch, URL inputs)
  doesn't go through the proxy. For projects without full internet, Switchboard drops the
  vendor beta headers that switch such features on. A request that names vendor-side remote
  MCP servers (`mcp_servers`, or a tool of type `mcp`) is refused in **every** mode: "remote
  MCP servers are added in Switchboard's settings, not by the agent". Other vendor-side
  features in a request body aren't inspected.
- **The bootstrap build** uses Docker's network, not the policy.
- **Web search queries.** [Web search](web-search.md) runs on the control plane, so an
  **Allowlist** project's search words reach the search engines; only its results are
  marked when they're outside the list. **No network** projects don't get web search.
- **Connected tool arguments.** What an agent sends to a connected tool (a search query, an
  issue's text) leaves through the control plane, for **Allowlist** projects too. See
  [above](#connected-tools-and-the-network-policy).

<!-- source: internal/core/kinds.go:64-91; internal/core/request.go (HasMCPServers, mcpTool); docs/STATUS.md "Providers" -->

## Repository addresses

The network policy above is for agents. The server has a policy of its own for the
repositories it clones: it clones and fetches them as its own user, before any agent runs,
and a chat then sees what came back. So a project's repository address may name only:

- **A local path**, written in full (`/home/you/code/app`) or as `file:///home/you/code/app`,
  inside one of the **Local repository folders**. The path is resolved first (symlinks
  followed, no `..`), and what it resolves to must be inside a folder. Switchboard's own data
  directory never counts.
- **An `https://` or `ssh://` address** (or the scp form `git@host:owner/repo.git`) on a
  **public host**: not a loopback, private, link-local or tailnet (CGNAT) address, not a
  `.local`, `.internal`, `.lan`, `.home.arpa` (and similar), single-label or numeric name
  (such as `127.1`). The name is resolved again when the server reaches it (answers are kept
  for 30 seconds), and git and ssh are held to the addresses that were checked, so a name
  can't switch to an internal address in between. When the server itself uses an HTTPS proxy
  (`https_proxy`), the proxy resolves the name instead.
- **A host in Private git hosts**: your own git servers on your network or tailnet. An entry
  is a host name, an IP address, or `*.example.lan` for every name under it.

Nothing else is accepted: no `http://`, `git://` or `transport::address` forms, no `#`,
`?`, `%` or `\` in an address (git and other parsers read the host differently there), and
no relative paths or `~`.

Set both lists in **Settings → Connections → Repositories**, or with
`PUT /api/v1/settings/repositories` (see the [REST API](../reference/rest-api.md#repository-policy)).
They are server settings like any other: everyone who can use the server can change them.
They decide what a project may name, so a mistyped or pasted address can't make the server
read a folder or an internal host you didn't choose.

```bash
curl -X PUT http://127.0.0.1:7777/api/v1/settings/repositories \
  -H 'Content-Type: application/json' \
  -d '{"local_folders": ["/home/you/code"], "private_hosts": ["git.example.lan"]}'
```

Both start empty. On the first start of a server with this policy, if existing projects
already use local repositories under your home folder, the local folders start as your home
folder instead, so those projects keep working.

### No credentials of yours

A repository you type in is cloned, fetched and pushed **without** the server user's SSH
agent, SSH keys, `~/.ssh/config`, Kerberos tickets, git credential helpers, `.netrc` or git
config. Git runs
with an empty home, only the `https` and `ssh` protocols (and `file` for an allowed local
path), no redirects (a host that moved the repository must be given its new address) and no
submodules. Private repositories come through a [GitHub or GitLab connection](connect-git-hosts.md),
whose token is only ever sent to its own host. An `ssh://` or `git@` address therefore works
only for repositories readable without a key; use the `https://` address, or pick the
repository from a connection. A self-hosted GitLab on your own network also needs its host
in Private git hosts.

### Existing projects

Nothing is changed or deleted when a repository no longer passes (after an upgrade, or after
you remove a folder or host). Project settings shows on that repository: *This repository is
outside the allowed folders / hosts: add it in Settings or change it*, and the project's chats
refuse to start with the same message. Saving the project's other settings still works; a
new or changed repository address is checked when you save.

<!-- source: internal/core/repopolicy.go, internal/core/upstream.go:39-90, internal/core/runtime.go:611-630, internal/api/api.go -->
