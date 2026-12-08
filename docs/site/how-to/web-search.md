---
title: Web search
description: Let agents search the web through a SearXNG instance the server runs for itself, or your own; what leaves the machine, and how to tune it.
sidebar_position: 6
tags: [how-to, network, search, security]
---

# Web search

Agents can search the web with the `switchboard_web_search` tool, then read the pages they
pick with `webfetch`. The search runs on the control plane, not in the chat's container,
against [SearXNG](https://docs.searxng.org/), a metasearch engine that asks several search
engines at once. It's on by default, with a SearXNG instance the server runs for itself.

![Settings → Web search](../assets/websearch-settings.png)

## Choose how agents search

**Settings → Web search** offers three modes:

| Mode | What it does |
|---|---|
| **Off** | No agent gets the tool. |
| **Built-in SearXNG** (default) | The server runs SearXNG in a Docker container. It starts with the first search (the first start downloads the image, about 100 MB), and with the server afterwards. |
| **My own SearXNG** | Agents search with an instance you run. Give its address and, if it needs one, a sign-in: a user name and password (HTTP basic), or a header and token. JSON results must be on in its `settings.yml` (`search: formats: [html, json]`). |

The password or token is stored encrypted and is never shown again. Switchboard asks for it
again when you change the address or the sign-in, so a saved token never goes to another
server.

<!-- source: internal/core/websearch.go (SetWebSearch, WebSearchSettings); internal/api/websearch.go; Sh1d0w/switchboard:src/WebSearchPane.qml -->

## Which projects get it

Web search follows each project's [network policy](secrets-and-network.md#network-policy):

| Policy | Web search |
|---|---|
| **Full internet** | Search, and fetch any result. |
| **Allowlist** | Search. Results outside the allowlist are marked *(not reachable from this project)*, so the agent doesn't try to fetch them. |
| **No network** | No tool. |

A change to the policy applies to the next search. There's no separate switch per project.

<!-- source: internal/core/websearch.go (webSearchAllowed, applyPolicy); internal/core/tools.go (toolsFor) -->

## What leaves the machine

- **Only the search words.** The control plane sends them to SearXNG, and SearXNG sends them
  to the search engines. That holds for **Allowlist** projects too: the query reaches the
  engines even though the project's chats can't reach them. Don't put secrets in what you
  ask agents to search for.
- Nothing about you: the server's requests carry the User-Agent `Switchboard` and no
  cookies, and SearXNG adds nothing to its own (`useragent_suffix` is empty, and no contact
  address is set).
- Pages are fetched by the agent with `webfetch`, through its chat's egress proxy and the
  project's policy, as before.

See [Security model → Web search](../concepts/security-model.md#web-search).

## The built-in instance

- Image `searxng/searxng`, version `2026.11.20-cd6d28091`, pinned by digest. A server update
  that pins a newer one replaces the container when the server next starts or searches.
- Named `sb-searxng` (another Switchboard server on the same Docker gets
  `sb-searxng-<id>`), with Docker's restart policy `unless-stopped` and a health check.
- On Docker's default bridge network, never a chat's. **It publishes no port**: it listens
  on a unix socket in the server's runtime folder (`<run>/sx/searxng.sock`, mode 0600), and
  only the server connects to it. `docker port sb-searxng` prints nothing.
- At most 512 MB of memory and one CPU; it uses about 120 MB. Read-only filesystem, no
  capabilities, your user id.
- Its settings are generated from a template in the repository
  (`internal/core/searxng/settings.yml`) into `<data>/searxng/settings.yml`, mounted
  read-only. Its secret key is generated once and kept in the vault.

**Status** shows whether it runs and answers, its version, the engines it uses and the last
error. **Restart** recreates it (and applies changed settings). When the running container is
older than the pinned version, **update available** shows beside its state, and **Update**
downloads the pinned image and recreates it.

<!-- source: internal/core/searxng.go (searxngImage, searxngArgs, ensureSearxngLocked, StartWebSearch); internal/core/searxng/settings.yml -->

### The engines

| Category | Engines |
|---|---|
| `general` (the default) | DuckDuckGo, Yahoo, Mojeek |
| `it` (code) | GitHub, GitLab, Stack Overflow, Super User, Ask Ubuntu, pkg.go.dev, PyPI, npm, crates.io, Docker Hub, ArchWiki, Arch Linux packages, AUR, Hacker News |
| `science` | arXiv, Semantic Scholar |
| `news` | Bing News, Brave News, Yahoo News, Mojeek News |

GitHub and Stack Overflow rank a little higher, then pkg.go.dev and the ArchWiki. Google,
Bing, Brave, Startpage and Qwant (and their news) are in the file but off: from the
network they were checked on they refused (access denied or a CAPTCHA), returned unrelated
pages (Bing) or broken links (Brave). MDN is off too: it matched a single word of any query
against Web API names, so a search on updating Tailscale returned eight browser-extension
`update()` pages; the general engines still find MDN's pages. Wikipedia and Wikidata are left out because they need a
contact address that SearXNG would also send to other engines. No image, video, music, map or
torrent engines are loaded.

### Change the settings

Copy the template to `<data>/searxng/settings.template.yml` and edit the copy: the server uses
it instead of the built-in one. Keep the template fields (`{{.SecretKey}}` and the others).
Then press **Restart** in Settings → Web search. For example, to turn Google back on, set
its `disabled: false`.

To send the engines' requests through a proxy (or Tor), set **Proxy for the search
engines**, e.g. `socks5h://127.0.0.1:9050`. Proxies with a password aren't accepted, because
settings aren't stored as secrets.

## Limits

| What | Value |
|---|---|
| Searches per chat | 20 a minute, 300 a day |
| Searches per project (all its chats) | 60 a minute, 1,000 a day |
| Identical searches | answered from a cache for 10 minutes (they don't count) |
| Results per search | 8 by default, at most 20 |
| Snippet | about 300 characters |

When SearXNG doesn't answer, the agent gets a clear error and the chat shows "Web search is
unavailable: …" (at most every 5 minutes). A built-in instance that can't be reached (not started yet, stopped, or failing its health check) is started or replaced once for all waiting searches; one that passes its health check is never restarted by a search, and a failed start is tried again after a minute.

<!-- source: internal/core/websearch.go (webPerMinute, webProjectPerMinute, webCacheTTL, webBackend, kickSearxng, webUnavailable) -->

## Reports need their sources opened

Snippets are short and often out of date, and small models have written price lists from them.
So when an agent has searched twice or more in a turn and opened no page, its first report or
artifact in that turn is refused: it's asked to open the sources (`webfetch`), or to say in the
report that the facts are unverified search snippets. Its next try goes through.

<!-- source: internal/core/progress.go (researchGate); internal/core/tools.go -->

## Try it

Settings → Web search → **Test search** runs a search and shows the results as agents see
them, with the time it took and any engine that didn't answer.

![A test search](../assets/websearch-test.png)

```bash
curl -X POST http://127.0.0.1:7777/api/v1/websearch/test \
  -H 'Content-Type: application/json' -d '{"query": "golang context cancellation", "category": "general"}'
```

In a chat, a search appears as **Searching the web · *query*** in the tidy view.
