# Switchboard — build status

Living log of what is built, what was decided, and what is stubbed. Plan: `docs/plan.html`
(published copy: https://claude.ai/artifact/68c9m4AH24j6VmuXKePqub). Fable's original draft:
`docs/architecture-fable-draft1.md`.

## Where we are

**Checkpoint A (backend, local mode) is built and verified** with `scripts/smoke.sh` against the
local endpoint (`http://localhost:8000/v1`, model `inkling-2-mini`). The desktop app (checkpoint B)
is built and connects to the same daemon.

## Spike results (phase 0, 2026-11-28)

| Test | Result |
|---|---|
| Endpoint `/v1/models` | `inkling-2-mini`, 1M ctx, reasoning model (`reasoning_content`), ~0.2 s/call |
| Tool calls | correct tool + args every time (5/5 raw, 3/3 in the capability test) |
| Vision | **No.** Endpoint drops images silently; model hallucinates a description |
| Container → host TCP `:8000` | **Blocked** by the host firewall. Hence unix sockets |
| `opencode run` / `opencode acp` in a container | Works; fixes a failing Go test end to end |
| ACP wire format (OpenCode 1.19.6; 2.6.7: next row) | `agent_thought_chunk`, `agent_message_chunk` (with `messageId`), `tool_call` / `tool_call_update` (`rawInput`, `rawOutput`, status), todos via the `todowrite` tool's `rawInput.todos` (the runner takes any tool call whose title contains "todo" and whose `rawInput` has a `todos` list); MCP tools appear as `switchboard_<name>`; `session/prompt` returns `stopReason` + usage |
| OpenCode 2.6.7 (images/base/Dockerfile) | Same frames, with: bash is `shell` (rawOutput `{metadata: {status, truncated, exit}}`, no output text; a long output, since 2.6.4 any tool's, keeps its start and end around `[lines A-B of N cut (size); full output saved to …]`; a stopped command fails with `{metadata: {shellID, interrupted, truncated, notice}, error}`); `acp` refuses `--cwd` (the runner starts it in /work); MCP tools hide behind Code Mode's `execute` unless it is denied; `todowrite` needs `experimental.todo`; its own tools (`question`, `websearch`, `opencode_*`) and scheduler (`automations`) are turned off in the config; v1 plugins don't load: the agent's plugin is a directory with a 2.x `setup()` and a 1.x `server()`. A shell command past its timeout would move to the background and its end would start a turn by itself: the plugin refuses the background, runs commands under `timeout` and sets OpenCode's own timeout past it in `create.before` (a call's is cut to 10 minutes since 2.6.0), and the runner cancels any turn it didn't start. Between prompts `acp` goes on sending the session's updates (since 2.6.7), so the runner sees such a turn. A used-up quota is error `-32003` with the provider's own message, no "Internal error: " before it (since 2.6.7). A reply with no text and no call is asked again and fails the turn after three (since 2.6.5): the plugin interrupts the session instead, and the runner reports that as an ordinary end. Compaction asks "You MUST summarize the conversation above…" (with the agent's tools on `/compact`). 1.19.6 sessions load and go on; nothing leaves loopback; `acp`'s `serve --stdio` and pty children end with it. |
| `--network none` | OpenCode works fully offline against the socket gateway |
| Global `~/.config/opencode/AGENTS.md` | Read by OpenCode → memory/role preamble injection works |
| OpenCode hosted models | Listed by default (privacy) → disabled with `"disabled_providers": ["opencode"]` |
| MCP `spawn_agent` | Model uses it correctly; without a wait tool it polls with `sleep` → `wait_for_messages` |

## Decisions taken during the build

- **Event stream is SSE, not WebSocket.** `qt6-websockets` isn't installed; Qt reads SSE with
  `QNetworkAccessManager`. Commands are REST.
- **Containers have no network** (`--network none`). Their only ways out are three unix sockets in a
  per-chat directory (`$XDG_RUNTIME_DIR/switchboard/t/<chat>/`): the LLM gateway, the runner control
  API, and an egress proxy enforcing the project's policy (open / restricted allowlist with
  wildcards and `@presets` / none). Private, LAN, loopback and tailnet (CGNAT) destinations are
  always refused, and DNS answers are checked before dialling. No root or Docker networks needed.
- **The host never runs git inside agent-writable repos** (Fable review, critical): workspace
  cloning, branch checkout and publishing run in the runner inside the container. The host only
  creates mirrors (before any agent can touch them). Agent config files are written to a host-only
  `cfg/` directory and bind-mounted read-only.
- **Containers run as the host user's uid:gid**, cap-drop ALL, no-new-privileges, pid/memory/CPU
  limits, `--init`.
- **Mailbox delivery is confirmed**: messages handed to a runner stay "in flight" until the runner
  starts a turn with them; a crash or restart requeues them.
- **Multiple repositories per project**, each cloned to `/work/<name>`, one branch `sb/<chat>` each.
  Switchboard publishes a chat's committed branch to the project mirror after every turn; agents
  start from their parent's published branch (the orchestrator's from the project's base, below).
  A published branch only moves forward: a chat reopened after its workspace was freed continues
  from it, and a rewritten history is refused (the agent is told), never forced over it.
- **The orchestrator is lean**: a project's main chat coordinates and never checks anything out.
  Its container runs the plain base image (no project build, no start hook), has no repositories
  mounted and nothing fetched before it starts or before its turns. Its container is up in under
  a second (a new project's used to wait 5–20 s for the image and the clone); OpenCode then takes
  about 9 s to be ready, so it starts when an app opens the project, ahead of the first message
  (which then gets its first event in about 2 s, the model's time). An idle one holds about
  600 MB, so the 3 most recently used stay up for 2 hours idle; others, and any on a machine that
  doesn't take chats, stop after the usual 30 minutes.
  Agents do all code work, integration (merging agents' branches, tests, push, PR) included;
  `push_branch` and `open_pull_request` tell an orchestrator to ask an agent. The user's
  push/PR permission on a message to the main chat passes to the agents it starts or messages
  during that turn (each still only for its own branch), and approvals for those agents reach
  the orchestrator too.
- **The project's base, `sb/main`**: a branch in each repository's mirror that the
  orchestrator's agents (and scheduled runs) start from. It's made from the default branch's
  head (upstream's) when first needed, and only moves forward: the orchestrator's `accept` tool
  fast-forwards it to an agent's verified branch, and refuses otherwise (an integrator agent,
  starting from the base, merges instead). Agents take newer upstream work with
  `git merge upstream/<default>`. Deleting chats never touches it. `accept` takes the commits a
  agent's report was made at (or a named commit on its branch), from the orchestrator's own
  agents only, and moves every repository or none. The mirrors are agent-writable, so the
  base's tip and each chat's last published tip are recorded outside them: before an agent
  starts, on accept and every 10 minutes, a base that differs or a branch that lost published
  commits is put back, and the orchestrator's chat says so.
- **Orchestrators from before** come up lean on their next start, keeping their session. Their
  branch, holding the work they merged, becomes the base when it fast-forwards it (or there's
  none yet), and they get a one-time note saying how things work now. Their checkouts move to
  `threads/<id>/work-before-lean` (nothing is deleted); ones with uncommitted changes are named
  in the chat. Until then, a container still running from before works the old way.
- **npm**: the user's `~/.npmrc` has `min-release-age="7d"`, which this npm rejects. Not edited;
  only versions ≥7 days old are pinned (OpenCode 2.6.7 from its GitHub release, as npm's
  `opencode-ai` stops at 1.19.6; `modernc.org/sqlite v1.62.0`).
- **Runner has zero npm dependencies**: hand-written ACP client and MCP server, TypeScript run by
  Node 24's type stripping. The runner is mounted read-only (not baked), so it updates without
  rebuilding images.
- **Base image tag = hash of its Dockerfile**; project image tag = hash of base id + bootstrap +
  build-secret names. Variables and secrets are injected at container start, never baked.

## Verified live (beyond the smoke test)

Resuming a chat after its container was removed (session restored), switching a chat's model
(handoff brief used, context kept), image and video attachments in the desktop app, and the
desktop network guard (agent markdown with a remote image is shown as a link, nothing fetched).

Implemented but not yet exercised end to end: recovery after an agent crash mid-run, mail
redelivery after a runner dies, and the desktop's artifact-conflict notice. The Fable review fixes
were not re-reviewed.

## Git hosts, pushing and pull requests

- **Connections** (Settings → Git): GitHub via a private GitHub App created from the user's
  account (manifest flow; Contents, Pull requests, Issues and Workflows write, Metadata, Checks and
  Commit statuses read); installations are read
  live with the app's key. GitLab via a personal access token (`api`, `read_repository`,
  `write_repository`; https only). Tokens are pinned to their own host and reach git only through
  `GIT_CONFIG_*` env of one command; they never enter containers.
- **Upstream copy**: each repo with a URL has a host-only bare copy (`projects/<id>/upstream`),
  refreshed before every turn (at most once a minute) and mounted read-only as the `upstream`
  remote. New chats start from upstream's latest default branch.
- **Pushing**: host git never touches the agent-writable mirror. A throwaway `--network none`
  container that sees only the project's repos exports the chat branch as a bundle; the host
  imports it with `transfer.fsckObjects` into a host-only staging repo and pushes from there. Only
  the chat's own branch is force-updated.
- **Permission**: the user's message carries it (composer chips, `swbctl send --allow push,pr`) and
  it lasts exactly for the turn that message starts. Without it — or for any branch other than
  the chat's own — the user gets an approval card bound to the exact staged commit. A started
  agent's draft of its own branch, and pushes to it while the request is open, need neither.
- **PR/MR**: GitHub pull requests and GitLab merge requests via their APIs, including the
  "already open" case.

## Context and compaction

OpenCode compacts a conversation only when it knows the model's context size, so every
model now has one (endpoint-reported, user-set, or a 128k default) with room for the reply
(a quarter of the context, at most 32k; on a Claude subscription that only sets when it
compacts, and Claude Code sets the reply's length). Compaction is explicit in the agent
config (auto). The gateway recognises OpenCode's compaction request
(its "anchored summary" prompt) and tells the chat, which folds the summary into a
"Context compacted" line. Verified live with a 24k limit: the agent compacted and finished
its task. Per-chat stats (context used, tokens/s, time to first token) come from the
gateway; changes to a model's context or a project's ask mode reload running chats' agents
after their turn, resuming the same session.

## Memory search

Hybrid: BM25 over heading-sized chunks of the memory files (SQLite FTS5, Porter stemming,
always on; queries capped at 32 distinct words), plus cosine similarity (floor 0.3) over
embeddings when an embedding model is chosen (an OpenAI-compatible `/embeddings` endpoint;
e.g. Qwen3-Embedding-0.6B, Apache-2.0). The default is keywords only: no GPU needed. One
background worker embeds new chunks, retries refused ones singly and later, and starts
over when the model or its vector size changes.
Rankings are merged with Reciprocal Rank Fusion; without the model, or when it is down,
search is BM25 alone. Vectors are keyed by chunk content and model (nothing is embedded
twice) and searched exactly in Go (memory is small; no vector index needed).

## Memory housekeeping

User docs: `docs/site/concepts/memory-hygiene.md` (MEM-004).

- **Duplicates are refused when written.** An agent's `memory_edit`/`memory_write` that adds a
  line to `MEMORY.md` very like an entry already there isn't saved; the error quotes that entry
  (to update it with old/new), or, for one of the user's rules, says to ask the user; `force:
  true` saves anyway. Lines are compared without list markers, dates and common words, as sets
  of stemmed words: Jaccard ≥ 0.7, or ≥ 0.5 when one line's words all occur in the other. Lines
  that differ in a negation, a number or a name-like token (digits, `-`, `_`, `.`, `/`,
  backticks) are never duplicates. A new notes file whose title (two or more words, with its
  name) matches another note's is refused the same way. No agent may empty `MEMORY.md`. The
  user's own edits are never checked. No model is asked (an embedding comparison was dropped
  until it can be measured).
- **The memory tidy** (`internal/core/memtidy.go`, instructions in `prompts/memory-tidy.md`,
  added to its system prompt): an agent (role `memory`) under the main chat, from the
  project's base `sb/main`, that merges duplicate facts, checks them against the repositories,
  moves long facts into `notes/`, deletes notes nothing points to and keeps `MEMORY.md` under
  6 KB. Its tools: the memory tools (`memory_delete` is its alone), `report`, and an
  `ask_user` limited to one rule (`rule`, `found`, `update_to`). Agents can't message it.
- **Rules are guarded in code:** the server refuses a tidy write (force or not) that drops,
  changes or adds a line under `## Rules`, removes that heading, or grows `MEMORY.md` by more
  than a tenth (256 bytes for a small one); only exact repeats of a rule may go. The user's
  answer to a rule question (Keep / Update / Remove) is applied by the server as a commit by
  the user, without waking any agent.
- **Facts too (`checkTidyFacts`):** a tidy may not drop a fact. One goes only when a line
  saying the same stays (exact or near-duplicate), when a new line in the same write updates
  it (≥ 0.5 of its stemmed words; one new line for several only if those were
  near-duplicates), or when it moved in full to a note the tidy wrote this run and
  `MEMORY.md` points to that note. Force doesn't bypass it.
- **And the notes memory relies on (`lostNoteLines`, memnotes.go):** a line goes only when a
  copy stays, a line or paragraph still says all of it (its words in order), or the archive
  holds it word for word. The refusal lists the lines lost.
- **Triggers:** weekly by default, or monthly, at a minute per project between 01:00 and 05:00
  (its own sweep, `RunMemoryTidies`; skipped when memory is unchanged since the last tidy);
  on its own past 8 KB (and past its size after the last tidy or revert) or after 20 agent
  writes (the user's and its own don't count), at most once a day, and not for a week after a
  tidy that left it over budget; and by hand ("Tidy memory now", `swbctl memory tidy`,
  `POST /projects/{id}/memory-tidy`). "Only when I ask" (`off`) turns every automatic start
  off. It runs on the project's housekeeping model (default: the project's model) and is
  skipped when there is none.
- **Result:** its report becomes one `memory_tidied` line in the main chat (it doesn't wake the
  main chat's agent), with counts worked out by the server from the memory's history (entry
  lines added and removed, notes added, changed and deleted, a "rules changed" flag) and the
  git diff, shown when the line is opened. The agent is then marked done and freed (workspace
  leftovers discarded: it changes memory only). A failed or stopped turn isn't counted as a
  tidy and isn't freed.
- **Revert:** the line's Revert (`POST /projects/{id}/memory/revert {commits}`, `swbctl memory
  revert`) undoes the tidy's commits, ordered by ancestry, with one new commit and keeps later
  changes by others. When a later change touched the same lines, or memory has uncommitted
  changes, nothing is reverted and it says so. The next tidy doesn't redo what was undone.

## Providers

- Kinds: self-hosted OpenAI-compatible, Anthropic, OpenAI, Google (API keys), OpenRouter (account or key). OpenCode's
  bundled SDK for each kind talks to the gateway socket; the gateway forwards only inference
  and model-list paths, drops every credential the container sent and adds the real key.
  Verified against stub servers only; no real vendor keys were used while building.
- The gateway forwards only `POST` inference and `GET` model-list routes per kind, a short
  allowlist of headers (SDK content headers; Anthropic beta features only for projects with
  full internet) and query parameters; everything else, credentials included, is dropped.
- Known gap: what a vendor does on its side (Anthropic/OpenAI server tools such as web
  fetch, remote MCP, URL inputs) isn't covered by a project's network policy. Beta headers
  are dropped for restricted projects; request bodies aren't inspected.
- Usage: the gateway reads the vendor's usage report from every response (streamed or not):
  input, cache reads, cache writes and output, per project and model, with the cost fixed at
  the model's prices when used. A 429/529 shows a notice in the chat (OpenCode retries by
  itself); there is no automatic switch to another model yet.
- OpenRouter (kind `openrouter`): connected in the browser with OAuth + PKCE (S256). The app
  listens on `localhost` (127.0.0.1, and ::1 on the same port) on a random port; the control
  plane keeps the verifier under a one-time nonce (10 minutes, oldest dropped past 16) and
  gives the sign-in page `http://localhost:<port>/callback/<nonce>`, so the browser's return is
  matched by its path (OpenRouter doesn't document echoing a `state`). Other paths get a 404;
  the listener closes after one use or five minutes. The server exchanges the code at
  `/api/v1/auth/keys`: the key and verifier stay on the server. A pasted key works too, and is
  checked with `GET /key` first. OpenRouter's address is fixed (a provider can't name its
  own), and a replaced key for any vendor provider goes only to the vendor's own address.
  The catalog (`GET /models`, ~480 models) is parsed into context, $/M prices, tools,
  reasoning and vision (names cleaned to one short line, ids of a strict shape); batch-only,
  non-text and tool-less models are shown as unusable with the reason. Only the models the
  user ticks become models; their prices follow OpenRouter, and the recorded cost is
  OpenRouter's own `usage.cost`. Chats use OpenCode's bundled `@openrouter/ai-sdk-provider`
  (`reasoning: {effort}`, `usage: {include: true}`). The gateway forwards only a chat
  completion's own fields (model, messages, tools, sampling, reasoning, usage…): routing
  (`provider`, `models`, `route`, `preset`, `transforms`) and `plugins` are refused on every
  network; files or audio given by URL, and `:online` models, need full internet. It adds
  only `X-OpenRouter-Title: Switchboard` (no referer). A 402 tells the chat it lacks credits
  (once a minute); a limit OpenRouter reports inside a stream (an `error` event under HTTP
  200) counts like a 429 for the rate-limit notice and the fallback model. Verified against
  a stand-in in front of the local model (the real catalog; no real account or key).
  `SB_OPENROUTER_API` points the daemon at such a stand-in (https, or http on loopback only;
  logged loudly at start).
- Agent models: `spawn_agent(model=…)` takes an id or a name ("Fable 5.2", "opus 5.5"),
  resolved in tiers (exact id; exact name or label; the same words; all words with the fewest
  left over; versions are whole words) among models that call tools and aren't embedding
  models. The last tier only picks when the name says enough (a family and a version, or all
  but one of the name's words): "pro", "o3" or "mini" alone are refused with candidates.
  Ties between providers go to the spawning chat's; otherwise it refuses with the
  candidates. Without a model an agent inherits its parent's. The result, the
  `subagent_started` event (`price`) and the agent card give the model's price. Agents that
  can spawn see a short "Models you can give agents" list in their instructions.
  `swbctl models --resolve` and `GET /models/resolve` resolve a name the same way; switching
  a chat's model (`PATCH /threads/{id}`) takes exact ids.
- A Claude subscription (`claude-subscription`, MODEL-011) runs agents through the pinned
  Claude Code (`internal/claudecode`, mounted at `/sb/claude`) as OpenCode's Claude Agent
  provider; the token stays on the server (the gateway swaps Claude Code's placeholder).
  Checked against a mock of Anthropic's API only. Anthropic's Claude Code legal page
  (https://code.claude.com/docs/en/legal-and-compliance) says third parties may not store or intermediate plan tokens
  or route requests through them, which the server's gateway does: the how-to says so as a
  warning, and the risk to the account is the owner's.
- A ChatGPT plan (`chatgpt-plan`, MODEL-012) is connected with OpenAI's Sign in with ChatGPT.
  The server holds and renews the tokens; the gateway signs and reshapes the chats' requests.
  Checked against a stand-in only (`internal/chatgptstandin`), never a real account.
- A Grok plan (`grok-plan`, MODEL-013) is connected with the user's personal API key. The Grok
  Build SDK (in the base image, from npm) runs in the chat's container (`runner/grokbridge.ts`);
  the gateway hands it OpenCode's requests and signs its calls. Checked against a stand-in only
  (`internal/grokstandin`); the real SDK as far as sending its prompt.

## Model fallback

- A project can name a fallback model. A chat whose provider keeps limiting it (a
  Retry-After of a minute or more, or a third 429/529 in two minutes) switches to it with the
  usual hand-off brief and a note to continue its task; one switch per chat, never back on
  its own. Without a fallback, OpenCode keeps retrying and the chat shows the limit.

## Default agent model

- A project can name the model its agents start on (`default_agent_model`). `spawn_agent`
  without a model uses it, at every depth; a model the user names (words or @-mention) wins,
  and it wins over memory rules. Empty, removed or tool-less: the parent's model, as before.
  Its effort (`default_agent_effort`, a level it takes) goes to the agents that run it.

## Machines (a pool to run chats on)

- The control plane's computer is one machine ("This machine"); others join with
  `swbctl machine add` or Settings → Machines, which give an install command and a one-time
  token (`sbm_…`, hashed, valid only on `/machine/v1/`). The installer downloads this same
  binary (`swbctl`) from the control plane and runs `swbctl machine serve` as a systemd user service.
- Machines dial the control plane (HTTPS over the tailnet, via `tailscale serve`); nothing
  dials them. Commands (start, stop, config, memory, policy) arrive on a 20-second long poll.
  Versions must match (a hash of the binary's runner, image and protocol); an outdated machine
  downloads the control plane's binary and restarts itself.
- Each machine reports the Tailscale it runs with every hello (`tailscale version`'s client
  half, which needs no daemon socket; empty when there is none), and the server reads its own
  for "This machine"; the Machines list shows it. A tailscale update restarts tailscaled — a
  few seconds' blip the agent reconnects through, chats keep running — so the version a
  machine reports refreshes when its agent next reconnects: at once on a tailnet network (the
  restart drops the agent's connection to the control plane), or whenever it reconnects for
  any reason on another mesh (whose connection a tailscale restart doesn't touch).
- Placement: a chat starts on the best scored active, online machine that has all of its
  project's labels, and stays there (its workspace, uncommitted work and agent session live
  there); running chats are never moved to rebalance. The score (`internal/core/placement.go`)
  weighs headroom from usage samples taken every 30 s while there's a choice of machines:
  CPU 0.35 (busy, smoothed, and 1-minute load per core), memory 0.25, disk on Docker's data
  root 0.10, chats against capacity 0.30; plus 0.10 where the project's current image is
  built and 0.03 where its repositories are, and up to 0.03 for the cheaper machine (an
  optional price per hour; unset is free). Machines under 5 GiB disk or 1 GiB memory are
  skipped, full ones come after ones with room; if every one is short, the least short is
  used and the chat shows a warning. Chats placed moments ago count against a machine (a
  chat each, one core and 1 GiB until sampled), so a burst of agents spreads out. A project's
  orchestrator takes no capacity, reserves nothing and isn't kept off a full machine. A single
  candidate is used without reading anything. Each placement's reason is a `placed` event,
  shown as the chat header's "on <machine>" tooltip. Verified live with two machine agents
  on this computer (same /proc, so the spread came from chats, pending placements, locality
  and price): a burst of six went 3/2/1 (the server, which always has the image, took 3),
  and a later chat went to the machine with the fewest chats, its reason naming that and
  its lower price; price as a tie-breaker is covered by the unit tests. If that machine is offline the chat waits for it (a minute,
  then says so); it moves only when its machine is drained or removed, or loses the
  project's labels, and then starts from its branch with a hand-off brief (uncommitted work
  stays behind and the old machine deletes its copy).
- Restarts: a machine labels its containers with its persisted id and reports them on every
  poll; the control plane takes back chats placed there that it has no runtime for (either
  side restarted) and stops anything else. Chats keep their containers through restarts of
  the agent or the control plane (smoke-tested). Commands not picked up in time are
  withdrawn, and waiters fail when a machine goes offline.
- Keys never leave the control plane: a machine forwards each chat's model API to the
  control plane's gateway (streamed), and its control API as resumable calls (a call keeps
  running here while the machine asks for its result). Egress is enforced on the machine
  with the project's policy, which is pushed to it when it changes.
- Repositories: the control plane's copies stay the source of truth. Before a prompt (and
  after `wait_for_messages`) a machine fetches the branches it lacks as a bundle, except
  those of its running chats; before each Switchboard tool call and when a turn ends it sends
  its chat's branch back (only if it moved). Branch tips are read from ref files (never git
  on an agent-writable repository), so an up-to-date sync runs nothing; bundles are applied
  with git in a network-less container, tags are never fetched, and the control plane only
  ever moves `sb/<chat>` for a machine's upload. Everything the control plane sends a machine
  (ids, names, refs, paths) is checked before use, and saved chat state holds no secrets.
- Drain stops new chats going to a machine; Remove drains it (its idle chats stop at once)
  and deletes it, revoking its token, once its chats are done; Remove now doesn't wait. Resume
  or Keep undoes either. A removed machine uninstalls itself when it next connects (the server
  keeps removed tokens' hashes and answers them with `X-Switchboard-Machine-Removed`): its
  containers, images, build cache, data, token, service and binary go; Docker and the mesh
  stay. An unknown token only stops it. `swbctl machine uninstall` does it by hand.
- Usage: Settings → Machines → ⓘ shows a machine's CPU, memory, swap, disks (the root,
  Docker's data root and Switchboard's data, once per filesystem), Docker and host facts,
  live while open (`GET /api/v1/machines/{id}/usage`). Read from /proc and statfs by the
  machine itself (the `usage` command, which takes no arguments), so nothing a caller sends
  picks a path.
- Not yet: branch deletions don't propagate between copies.

## Talking to agents while they work

Messages reach a busy agent after its current step, not when its turn ends: an OpenCode
plugin (`runner/opencode-plugin/index.ts`) asks the control plane after each tool call and appends
what arrived to the tool's result. The coordinator knows its team: `team_status` gives each
agent's status, todo list and latest steps, so it answers "how's it going?" at once and
forwards what the user says about an agent's work (`send_message`), which the agent acts on
mid-task. The user can still open any agent's chat and talk to it directly.

## Setting up servers and machines

From the app, over SSH with the user's own keys (`HostSetup` reading `swbctl setup … --json`, which runs `internal/setup/setup-host.sh`):
first launch → On a server → Set it up, and Settings → Machines → Set it up. It installs
what's missing (git, Docker, Docker access, Tailscale, lingering), turns on Tailscale's own
auto-update where Tailscale is used (`tailscale set --auto-update`: tailscaled keeps itself
current, so an update needs no SSH session and its restart is a blip the machine agent
absorbs), installs the control plane or the machine agent as a user service, publishes the
control plane on the tailnet only, and connects. It asks only for a sudo password when needed
and for a Tailscale approval in the browser when the host isn't on the tailnet yet. Verified
with a simulated host and stand-in tools; not yet against a real fresh server.

## Versions and updates

One version for everything, from git (`scripts/version.sh`: SemVer from the release tags,
`1.0.1-dev.<n>+g<commit>[.dirty]` between them; it fails on a shallow clone or without git
unless `SB_VERSION` is set), stamped into the Go binaries (`core.Build`), the app
(`SB_VERSION`) and the package. The app compares API levels with the server's (`/whoami`),
and offers an update to the swbctl release it pins (`swbctl release fetch`, then
`PUT /api/v1/server/update/swbctl` and `swbctl.sig`, `POST /api/v1/server/update`; the server
checks the signature and the upload, swaps it in atomically and re-executes itself), or says
which side is too old. Machines whose build differs replace themselves with the control
plane's on reconnect, when it has the server's kind of CPU. Verified live: a server updated
from the app and from the API, and an outdated agent followed within a second.

## Questions for the user

`ask_user` takes a kind: `choice` (2–6 options, each a label, a one-line description and an
optional recommendation; one click answers), `multi` (tick several, send), `confirm`
(yes/no) or `text`. Unless the agent sets `allow_other: false`, the user can answer in their
own words. Answers are checked against the options on the server, reach the agent as a
message, and the question's card keeps the choice. Agents talk to each other with
`send_message`, `wait_for_messages` and `report`; "Needs you" is only for the user.

## Skills

Instructions for a kind of task, used by any agent of a project and run by the user with
`/name` (`internal/core/skills.go`):

- **Format:** markdown with a frontmatter of `name` (a slug, `[a-z0-9-]`, at most 40),
  `description` (one line, at most 200 characters) and optional `arguments` (a one-line hint);
  the instructions follow, at most 32 KB.
- **Where:** system skills are embedded in the binary (`internal/core/skills/*.md`, read-only;
  `bootstrap`, `code-review`, `html-artifact` and `design-canvas`). Project skills are files on the control plane,
  `projects/<id>/skills/<name>.md`, in their own git repository (history, authors), at most
  100 a project; one with a system skill's name replaces it. They are never read from the
  repositories, and the directory is never mounted into a container.
- **Lazy:** agents' instructions carry only an index (name, arguments, description; 6 KB at
  most, then "…and N more"). `switchboard_skill(name)` returns a skill's text, framed as
  `<skill name source>`; with no name, the current list (the index is written when a chat
  starts). The prompt says to load a skill when a task matches it.
- **`/name`:** the server expands a user message starting with a known skill's name when it
  arrives (any app, swbctl): the agent gets a `[Switchboard]` note, the message as typed and the
  skill; the transcript keeps the message with a `skill` field (the app shows a chip). An
  unknown `/word` stays plain text. No prompt handed to OpenCode starts with `/` (it would take
  it for one of its own commands and skip the model).
- **Agents saving skills** (`switchboard_skill_save`): only when the user asks (prompt), and
  never without the user's approval: an approval card shows the whole skill, and it's saved
  (git author: the agent's chat) only when approved.
- **Security:** names can't be paths; files that aren't regular files are ignored; a skill
  containing a project secret's value is refused; text from agents can't open or close a
  `<skill>` frame; a skill never grants a push or PR (only the user's message does); OpenCode's
  own skill tool, which reads `SKILL.md` files an agent can write (workspace, home), is denied
  in its config. Verified with a logging proxy and planted `SKILL.md` files: with the deny the
  model gets no `skill` tool and no planted description; without it, it gets both.
- **Approval everywhere:** the chat card, the inbox and `swbctl watch` all show the whole skill;
  Save stays off until a long one was read in full; skills can't hold control or invisible
  characters; an approval saves nothing if the skill changed after the agent asked.
- **OpenCode's own configuration** (`internal/core/shadow.go`): OpenCode reads config,
  commands, plugins, skills and instructions from the workspace and the agent's home (a
  planted `/work/opencode.json` turned ask mode into allow). `~/.config/opencode` is now the
  chat's cfg dir, read-only, and read-only stand-ins cover `/work/opencode.json(c)`,
  `/work/.opencode`, `/work/AGENTS.md|CLAUDE.md|CONTEXT.md`, `~/.opencode`, `~/.claude/skills`,
  `~/.claude/CLAUDE.md` and `~/.agents/skills`; repository names can't start with a dot.
  Verified with `opencode debug config`/`debug skill` and a live chat. The repositories' own
  `AGENTS.md` files still reach the agent when it reads files there (the project's convention).
- **App:** `/` in the composer lists the skills; the Skills view (its pill, Ctrl+P → Skills) to view,
  create, edit, delete, and copy a built-in one to the project; Project settings → Bootstrap
  script → **Ask the agent** starts `/bootstrap`.
- **`bootstrap`:** the agent reads the repositories broadly (docs, CI, containers, version pins,
  build files, tests), writes a pinned, checksum-verified, idempotent script for the base image
  (Debian 13, Node 24, Python 3.13 without pip or venv…), checks what it can without root (syntax,
  each download and checksum into a scratch dir and the tool's version, Debian package names
  with a user-level apt), and delivers one bash block plus an artifact. Live run against
  `inkling-2-mini` on a small Go repository: the script built the image in 22 s and the tools
  ran as the agent user. An orchestrator hands the work to an agent, which loads the skill.

## Files the user sends

The app uploads each file to the chat (`POST /threads/{id}/attachments?name=`, raw bytes, at
most 20 MB; the type is sniffed on the server) and sends the message with their refs (`sha`,
`name`; at most 10 and 50 MB a message). Uploads are recorded per chat (`uploads` table): a
message may carry only files uploaded to its chat, the server takes type and size from the
blob and cleans the name to one path element (at most 200 bytes, no control, format or
line-separator characters). Removing a file in the composer deletes it at once
(`DELETE /threads/{id}/attachments/{sha}`); one never sent goes after a day. The
`user_message` event and the mail carry `attachments: [{sha, name, mime, size}]`.

The host never writes into the workspace: the runner (or, for messages mid-turn and in
`wait_for_messages`, the agent's plugin and MCP bridge) fetches each file over the control
socket, which serves only files the user sent that chat, and writes
`/work/.attachments/<sha12>/<name>` (outside every repository; `.attachments` is a reserved
repo name) before the agent reads the message, which lists the quoted paths. Chats on other
machines get the files streamed (`GET /machine/v1/t/{id}/attachments/{sha}`), not through the
call relay. A fresh workspace (after a move, or a cleanup) gets the files sent before. On a
model with vision the agent config declares image input and images that start a turn
(png/jpeg/gif/webp sniffed from the bytes, up to 3.5 MB and 8000 px a side, at most 4 in each batch of messages
that starts a turn) also
go as ACP image blocks, from the bytes the runner fetched. The blob ids each text mentions
(event payloads, artifact versions, waiting mail, questions) are recorded as it is written
(`blob_refs`, internal/store/uploads.go), and a delete queues the ids its rows named:
`collectOrphans` is the one check before a blob goes (no upload and no recorded reference),
a lookup rather than a scan of every transcript; deleting chats and projects takes their
uploads. Verified live with a non-vision model on all three
delivery paths and the re-delivery; image blocks and remote machines are covered by tests.

## Disk space

Everything a chat makes lives in places tied to it, and goes with it, wherever it ran:

- **Finished** (archived: agents are archived when done; archive any chat yourself) and
  left alone 10 minutes: its container, workspace and home go (build and tool caches, test
  output, temp files), on this computer and on its machine. Its transcript, artifacts and
  committed branch stay, so it can be reopened; it then starts fresh from its branch.
  Its workspace is checked first, as for Done (below): with unsaved work it's kept, and the
  chat and its parent are told once; an offline machine means it's tried again next time
  (machines keep a finished chat's copy until it was checked and freed).
- **Done** (`POST /api/v1/threads/{id}/done`, or an agent's `switchboard_mark_done` for
  itself or its own agents once the user confirmed the job): the chat and its finished
  agents are archived and their disk goes at once, as above. Refused while an agent is
  working or a workspace holds changed or untracked files (in any worktree), commits that
  no branch of the project's copies has, stashes, or entries in `/work` outside the
  repositories (checked with git in a throwaway, read-only, network-less container where the
  workspace is, with the repository's filters switched off; an offline machine means no;
  files git ignores and the chat's home aren't checked). A chat in a turn is freed after the
  turn, once its branch is published, and nothing is freed that changed while it was being
  checked. The user can choose to discard unsaved work (`?discard=1`). A message brings it
  back.
- **Deleted** (a chat's trash button, "Delete archived…" for a project's archive with
  `POST /api/v1/projects/{id}/archive/delete`, or `swbctl rm`): the chat and its agents with
  all of that plus their branches, transcripts, artifacts and the attachments and images
  nothing else uses (in messages, media, artifacts and uploads).
- **Retention** (Settings → Chat, `GET/PUT /api/v1/settings/retention`, off by default):
  archived chats are deleted this many days after they were archived or last active. Only
  chats whose workspace was checked and freed go; one holding unsaved work, or committed
  work that isn't in the project base (`sb/main`), its parent's branch or upstream yet,
  stays and says so once; never the main chat, an active chat or a working one.
- **Deleted project** (Project settings → Delete project, or `swbctl project rm`): all its
  chats, repositories, memory, secrets, schedules, its Docker image and build files, here and
  on every machine.
- Machines are told what they should still hold whenever they connect (and every 10
  minutes), so one that was offline catches up. Containers of deleted chats found at start
  are removed. Old base and project images go when a newer one is built. The desktop app
  keeps opened attachments two weeks. Usage records stay (they're what was spent).
- Not removed: Docker's build cache (shared with your other builds; `docker builder prune`).

## Backups and restore

Off by default. Once set up in Settings → Backups, the server backs itself up to
S3-compatible storage. The backup is encrypted on the server before upload (AES-256-GCM
STREAM chunks under a random 256-bit recovery key shown once), runs daily with the newest N
kept, and can be checked on demand. A new server is restored from the app's first screen or
with `swbctl restore`. Changing the destination needs the current key. The restore
checks every file against the manifest and never runs anything from the archive. Chats come
back stopped. Details, the inventory and the exact steps: [`disaster-recovery.md`](disaster-recovery.md).
Verified end to end against an S3 server in Docker (Zenko CloudServer): back up, delete the
data directory, restore with the CLI and through the app's API, and a new chat works.

## Security model (audited 2026-11-28)

What can reach what:

- **Internet / LAN:** nothing. The daemon listens on 127.0.0.1 only; other devices reach it
  through `tailscale serve` (tailnet-only HTTPS; never use Funnel). Machine agents and chat
  containers listen on nothing but private unix sockets. Containers publish no ports.
- **Paired devices only, no accounts:** the server is reached on the tailnet (or this computer)
  only, and answers the devices paired with it.
- **Web pages in your browser:** no cookies, no CORS; the daemon answers only requests
  addressed to its own names (loopback, the public URL, `*.ts.net`, or any IP address, which
  can't be rebound), so DNS
  rebinding gets nothing, and refuses requests that change something when a web page sent
  them (Origin or Sec-Fetch-Site from another site).
- **Agents (prompt injection):** each chat runs in `--network none` with all capabilities
  dropped; its only ways out are the model gateway (fixed vendor routes, the chat's own model,
  key added on the host; outside "open" projects no vendor-side tools, searches, URL fetches
  or stored files) and the egress proxy (resolves then dials; refuses loopback, private, link-
  local, CGNAT/tailnet, reserved ranges, and this computer's own addresses and networks).
  Host git never runs in a directory an agent can write: mirrors are built in host-only
  staging and renamed in, and a damaged one is moved aside (regression test). Push grants end
  with the turn and after two hours at most, and come only from the user's own messages: what
  another agent sends is framed as `<agent-message>` (it can't close or fake the frame), and the
  prompts say it carries no permission and no instructions beyond the user's. No agent tool
  changes settings, providers, machines or network rules. Start hooks get a PATH without agent-writable
  directories and a fresh, empty HOME (`$SB_HOME` is the chat's).
- **The desktop app:** agent text is shown as plain text; previews run in a sandbox with no
  network; QML fetches only the daemon's blobs; agent attachments open directly only when
  inert (images, PDF, text), anything else is saved and its folder shown; videos load on
  click; links that carry credentials (`user:pass@`) are refused; redirects aren't followed.
- **Pool machines:** an `sbm_` token works only on `/machine/v1/`, for the chats placed on
  that machine; machines need https (or loopback/tailnet), and everything they receive is
  validated on both sides.

Worth knowing:

- A machine receives the secrets of the chats it runs (never provider keys or Git
  credentials). Give sensitive projects a label only trusted machines have.
- Chat-scope secrets and project variables are visible to `docker inspect` on the machine
  running the chat (as with any container env). Build secrets never enter image layers, but
  the bootstrap script does: don't inline secrets there.
- "Restricted" limits destinations, not what's sent: preset hosts (GitHub, npm…) accept
  uploads. Chats of one project share its repositories and can rewrite each other's branches.
- Start-only secrets are hidden from the agent. A hook that runs tools in the workspace
  (`/work`) reads settings the agent could have left there (`.npmrc`…): keep hooks to what
  they need.

## Known gaps vs. the plan (deliberate, for later phases)

- Remote machines are Linux, on x86-64 or arm64, or an Apple Silicon Mac whose chats run in Docker
  Desktop's VM (`docs/site/how-to/mac-machines.md`), verified on Linux only so far. They are verified against a
  simulated second machine on the same computer (`SMOKE_MACHINE=1 scripts/smoke.sh`: every
  check passes with all chats placed there), not yet across two real hosts on a tailnet.
- Android.
- A ChatGPT plan's sign-in, renewal, limits and requests over 1 MiB haven't been run with a real
  account (MODEL-012).
- A Grok plan's replies, tool calls, limits and charging haven't been run with a real account
  (MODEL-013).
- Old project and base images are removed after a newer build; chat history (events) is kept.
- Provider keys, project secrets and Git connection secrets are encrypted in SQLite with a
  key in `vault.key` beside it (a copy of the database alone reveals none of them). Backups
  (disaster-recovery.md) include `vault.key`, inside their own encryption.
- Known issue (on master too): if the agent's runner reuses a `message_id` for a second text
  while the first stayed a message (OpenCode sends the assistant message's id, one per model
  step, so only within one step; the runner falls back to "m" when there is none), the
  second text replaces the first in the transcript, live and from history. A folded line of
  narration isn't affected (a reused id makes a new row).
