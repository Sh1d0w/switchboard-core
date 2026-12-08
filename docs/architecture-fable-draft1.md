> **Historical planning document; the current behaviour is documented in [docs/site/](site/index.md).**

# Switchboard: architecture and implementation plan

Draft 1, 2026-11-28. Plan only; nothing is built. Vendor facts were checked on the web today and are cited inline. Anything I could not confirm from a primary source is marked **UNVERIFIED**.

---

## 1. Summary and principles

**What it is.** Switchboard is a personal, self-hosted agentic coding platform that runs entirely inside your tailnet. You chat with an orchestrator agent per project; it spawns subagents you can watch as sub-chats; every chat runs in its own Docker container on a machine you enrolled. Each thread picks its own provider and model (Claude, OpenAI, Google, or a local model on the RTX 5090 box), and projects, memory, chats and requirements stay with Switchboard when you switch.

**The one decision everything else follows from.** Switchboard owns the durable state (transcript, memory, tasks, messaging, approvals). Vendor agents are replaceable engines that plug into it. A vendor's session file is a cache, never the source of truth.

**Subscription finding, in one paragraph.** All three vendors converge on the same permitted pattern: the *unmodified official agent binary*, on *your own machine*, signed in through *the vendor's own login flow*, used by *one person*, with your app never handling the tokens. Anthropic and OpenAI document this path. Google's position is conflicting and carries real ban risk. "My own loop calls the model with subscription tokens" is prohibited by Anthropic and Google, and available from OpenAI only through its new Sign in with ChatGPT programme. Details in section 4.

**Principles**

1. **Own the state, rent the loop.** Use vendor harnesses for their models; never depend on their storage.
2. **One server, one protocol, thin clients.** All logic lives in the control plane. Desktop and mobile are views over one event stream.
3. **The container is the sandbox.** Agents run freely inside it; approvals gate what crosses its boundary (push, network, secrets, spending).
4. **Subscription logins stay on the machine that made them.** Switchboard launches the vendor login and relays the URL; it never copies or centrally stores those tokens.
5. **Boring infrastructure.** One Go binary, SQLite, files in git, Docker. No Kubernetes, no message broker, no vector database in the first version.
6. **Single user.** No tenancy, roles or sharing. This is also what keeps the subscription use defensible.

---

## 2. Glossary and data model

| Entity | Meaning |
|---|---|
| **Project** | A unit of work: one or more git repos, a memory store, MCP server config, default machine and default model. Has exactly one orchestrator thread. |
| **Thread** (chat) | A conversation with one agent. Either the project's orchestrator, a subagent (has a parent thread), or a standalone chat. Owns one workspace. |
| **Agent** | The occupant of a thread: role prompt + runtime + model + permission mode. A thread has one agent at a time; switching model changes the agent, not the thread. |
| **Run** | One turn: from a user or agent message until the agent stops. Has status, usage and cost. |
| **Machine** | A tailnet host running the `sb-agent` daemon and Docker. Has capabilities (CPU, RAM, GPU, images). |
| **Provider** | A source of models: `anthropic`, `openai`, `google`, or a custom OpenAI-compatible endpoint. |
| **Provider account** | One credential for a provider: a subscription login (bound to a machine) or an API key (in the vault). Has a concurrency cap. |
| **Runtime** (adapter) | The engine that runs the loop: `claude`, `codex`, `acp` (generic), or `native`. |
| **Memory** | The project's persistent knowledge: markdown files in a git repo owned by Switchboard. |
| **Workspace** | A thread's container plus its volume holding a git clone on its own branch. |

**Data model sketch (SQLite)**

```
project(id, name, default_machine_id, default_model_id, settings_json)
repo(id, project_id, origin_url, default_branch)
machine(id, name, tailnet_name, pubkey, caps_json, status, agent_version, last_seen)
provider(id, kind, base_url, label)                  -- kind: anthropic|openai|google|openai_compat
provider_account(id, provider_id, auth_kind,         -- subscription|api_key|none
                 machine_id NULL, secret_ref NULL, max_concurrency, status, login_expires_at)
model(id, provider_id, name, runtimes_json, caps_json)   -- tools, vision, context, reasoning
thread(id, project_id, parent_thread_id NULL, kind,  -- orchestrator|sub|chat
       title, status, machine_id, workspace_id, created_by_thread_id NULL)
agent_segment(id, thread_id, runtime, model_id, account_id, role_prompt, permission_mode,
              vendor_session_id NULL, started_seq, ended_seq NULL)
run(id, thread_id, segment_id, status, started_at, ended_at, usage_json, cost_usd NULL)
event(thread_id, seq, run_id, type, payload_json, ts)    -- append-only, PK(thread_id, seq)
message(id, from_thread_id, to_thread_id, body, delivered_at NULL)   -- inter-agent bus
approval(id, thread_id, run_id, kind, request_json, decision NULL, decided_at NULL)
task(id, project_id, thread_id NULL, title, status, body)            -- requirements/todos
workspace(id, thread_id, machine_id, container_id, volume, branch, image, state)
audit(id, ts, actor, action, target, detail_json)
device(id, name, token_hash, last_seen)                               -- paired clients
```

Memory files and large artifacts live on disk, not in SQLite (section 6).

---

## 3. System architecture

**Where the control plane runs: an always-on box on the tailnet, not the desktop.** Runs must survive your laptop sleeping and must be reachable from the phone. A mini PC or home server is ideal; the RTX 5090 box works if it stays on. In the first version the control plane and the first machine daemon are the same host.

```
                         your tailnet (WireGuard, Tailscale ACLs)
 ┌──────────────┐   HTTPS + WebSocket    ┌─────────────────────────────────────┐
 │ Desktop app  │───────────────────────▶│  switchboardd  (control plane)      │
 │ Qt/QML       │                        │  API · event log · scheduler        │
 └──────────────┘                        │  memory store (git) · vault         │
 ┌──────────────┐                        │  message bus · approvals · audit    │
 │ Android app  │───────────────────────▶│  SQLite + files     ntfy (push)     │
 │ Compose      │◀──── ntfy push ────────│                                     │
 └──────────────┘                        └───────▲───────────────────▲─────────┘
                                                 │ outbound WS       │ outbound WS
                                                 │ (key-signed)      │
                        ┌────────────────────────┴──────┐   ┌────────┴───────────────┐
                        │ Machine A: sb-agent daemon    │   │ Machine B (RTX 5090)   │
                        │  Docker · egress proxy        │   │  sb-agent · Docker     │
                        │  LLM gateway (injects keys)   │   │  Ollama / vLLM :11434  │
                        │  repo mirrors · login volumes │   │  (registered provider) │
                        │ ┌───────────┐ ┌───────────┐   │   └────────────────────────┘
                        │ │ container │ │ container │   │
                        │ │ thread 12 │ │ thread 13 │   │   one container per thread:
                        │ │ sb-runner │ │ sb-runner │   │   sb-runner + vendor CLI
                        │ │ + claude  │ │ + codex   │   │   + /work (git clone)
                        │ └───────────┘ └───────────┘   │
                        └───────────────────────────────┘
```

**Components**

- **`switchboardd`** (Go). REST + WebSocket API, the event log, scheduling, the memory repo, the secret vault for API keys, the inter-agent message bus, approvals, audit. Served over HTTPS with `tailscale serve`, bound to localhost otherwise.
- **`sb-agent`** (Go; same binary, different mode). One per machine. Dials *out* to the control plane, so machines expose no listening port. Manages containers, volumes, repo mirrors, the egress proxy and the LLM gateway. Exposes a fixed set of high-level operations, not a Docker passthrough.
- **`sb-runner`** (TypeScript, inside each container). Hosts one runtime adapter, translates the vendor event stream into Switchboard events, serves the Switchboard MCP tools to the agent, and forwards approvals. Talks only to its local `sb-agent`.
- **Clients.** Desktop (Qt/QML) and Android (Kotlin/Compose). No business logic.

**Flow of one turn.** Client posts a message → `switchboardd` appends it to the thread's log and asks the machine's `sb-agent` to ensure the workspace is running → `sb-runner` starts a turn on the adapter → events stream back runner → daemon → control plane → log → every connected client.

---

## 4. Provider and runtime layer

### 4.1 Research findings (checked 2026-11-28)

Quotes from Anthropic's pages are verbatim (the pages came back raw). Quotes from OpenAI's and Google's pages are fragments as returned by my fetch tool's summarizer; treat the wording as close but confirm before relying on it.

#### Anthropic

- **SDK.** Claude Agent SDK, Python and TypeScript. It is "a library that runs the Claude Code binary" with the same tools, loop, sessions (resume/fork), hooks, subagents, MCP, permissions, and automatic loading of `.claude/` skills, commands and memory. Other languages drive `claude -p --output-format json`. Source: https://code.claude.com/docs/en/agent-sdk/overview
- **Subscription auth.** Yes. `claude auth login` (browser, or paste-a-code when headless) stores the login in `~/.claude/.credentials.json` (mode 0600) on Linux, relocatable with `CLAUDE_CONFIG_DIR`. `claude setup-token` mints "a one-year OAuth token" for `CLAUDE_CODE_OAUTH_TOKEN` that "can only make model requests". Normal logins expire and "using Claude Code doesn't extend the login". Source: https://code.claude.com/docs/en/authentication
- **Usage accounting.** With a plan login, "the Claude Agent SDK and claude -p still draw from your subscription limits"; a planned move to a separate Agent SDK credit was paused on 2026-06-15. Source: https://support.claude.com/en/articles/15036540-use-the-claude-agent-sdk-with-your-claude-plan (read through the summarizer). The credit amounts reported by blogs are **UNVERIFIED**. The same article says, dated 2026-10-07, that "Claude Max, Ultra, and Team plans now include monthly API credits", usable for the API, the Agent SDK and `claude -p` with an API key from a linked Console organization. Pro is not listed and amounts were not shown. If you hold Max or Ultra, this is a plan-funded API key: it works through the gateway, with any loop, with no token in the container.
- **Policy.** From https://code.claude.com/docs/en/legal-and-compliance:
  - "OAuth authentication is intended exclusively for purchasers of Claude Free, Pro, Max, Ultra, Team, and Enterprise subscription plans and is designed to support ordinary use of Claude Code and other native Anthropic applications."
  - "Anthropic does not permit third-party developers to offer Claude.ai login into their own applications, or to route requests through Free, Pro, Max, or Ultra plan credentials on behalf of their users. Moreover, developers may not collect, store, or intermediate Claude.ai credentials or session tokens — sign-in to a Claude account must complete through Anthropic's own flow."
  - "Nor does it prevent an end user from signing in to the unmodified Claude Code binary with their own Claude subscription, including where a platform hosts Claude Code".
  - "Advertised usage limits for Pro, Max, and Ultra plans assume ordinary, individual usage of Claude Code and the Agent SDK."
  - SDK overview: "Unless previously approved, Anthropic does not allow third party developers to offer claude.ai login or rate limits for their products, including agents built on the Claude Agent SDK."
- **My reading.** *Official binary, own login, own machine, single user:* documented and expected. *Your own loop calling the Messages API with a subscription token:* not permitted; use an API key (which the monthly plan credits above may fund). The grey area is distribution: once Switchboard is published for others, it becomes a third-party product offering claude.ai login. Keep it personal, or make the Claude subscription path API-key-only in any public build (decision 3 in section 15).

#### OpenAI

- **SDK.** Codex SDK: TypeScript `@openai/codex-sdk` and Python `openai-codex`; start, resume and fork threads. The Python SDK "controls the local Codex app-server over JSON-RPC". Source: https://learn.chatgpt.com/codex/codex-sdk. Underneath is `codex app-server`: JSON-RPC over stdio with `thread/start|resume|fork`, `turn/start|steer|interrupt`, streamed items (`agentMessage`, `commandExecution`, `fileChange`, `mcpToolCall`, `contextCompaction`), and server-initiated approval requests. It is described as the interface for "a deep integration inside your own product". Source: https://learn.chatgpt.com/docs/app-server
- **Subscription auth.** Yes. "Sign in with ChatGPT" is the CLI default. For headless machines the docs recommend `codex login --device-auth` (beta), and also document copying `~/.codex/auth.json` to a headless machine or Docker container. "Treat `~/.codex/auth.json` like a password". The docs also say: "Use API key authentication for programmatic Codex CLI workflows, such as CI/CD jobs." Source: https://learn.chatgpt.com/docs/auth
- **Policy.** The app-server page says that if you have already built a local or open-source app on app-server authentication you can keep using it, that OpenAI recommends migrating to Sign in with ChatGPT, and that "App-server authentication has never been permitted for commercial or hosted services." (same source). That is tolerance of existing local apps, not an endorsement of new ones. Switchboard therefore signs in with `codex login` in the container and does not call the app-server's own login methods.
- **Sign in with ChatGPT (SIWC).** A developer programme that lets a user spend their ChatGPT plan inside your app. Terms: https://openai.com/policies/sign-in-with-chatgpt-terms/. Fragments: no "pooling, transferring, reselling, gifting, or sharing" of plan usage or tokens; "Any persistent storage of Authentication Tokens must be local and under the user's control"; requests must originate from the user's runtime. Launch details, the `chatgpt.tokens.use.direct` scope, Responses API restrictions and whether registration is self-serve come from a secondary source (https://workos.com/blog/sign-in-with-chatgpt-plan-usage-scope) and are **UNVERIFIED** against OpenAI's own docs.
- **My reading.** OpenAI has the clearest supported path. Signing the Codex CLI in with ChatGPT on a headless machine or in Docker is documented; driving that signed-in Codex from your own local, single-user client is tolerated but OpenAI steers new integrations to SIWC, and steers unattended automation to API keys. SIWC is the only vendor-sanctioned route I found for *your own loop* using a subscription; plan to adopt it if OpenAI closes the app-server path.

#### Google

- **SDK/CLI.** Gemini CLI stopped serving Google AI Pro/Ultra users on 2026-06-18 and was replaced by the **Antigravity CLI (`agy`)**; Gemini CLI survives only with paid API keys. Source: https://developers.googleblog.com/an-important-update-transitioning-gemini-cli-to-antigravity-cli/ (via search summary). An **Antigravity SDK** does exist: Python, `pip install google-antigravity`, preview, version 0.1.24 (2026-11-19), with sessions, MCP, subagents and hooks. Sources: https://www.antigravity.google/blog/introducing-google-antigravity-sdk and https://pypi.org/project/google-antigravity/
- **Subscription auth.** The SDK documents only `GEMINI_API_KEY` and Vertex AI credentials; neither page mentions Google-account or subscription sign-in. So **the Antigravity SDK is an API-key SDK**, not a route to your subscription. Subscription quota is reached through `agy` with its own Google sign-in. Headless `agy` login mechanics are **UNVERIFIED**.
- **Policy.** Antigravity Additional Terms, section 6 (https://antigravity.google/terms), fragments: abuse "includes, but is not limited to, using the Service in connection with products not provided by us"; "Using third party software, tools, or services to access the Service (e.g. using OpenClaw with Antigravity OAuth) is a breach of this Agreement"; this "may be grounds for suspension or termination of your Antigravity and/or Gemini CLI accounts."
- **Conflicting signals.** Forum replies from a poster presented as answering for the team, but with no staff badge I could confirm, say launching the unmodified `agy` from your own orchestrator "for your own development work is fine", with conditions: "Only you use it", "Don't copy sign-in token files between machines", "we recommend one `agy` task at a time" (https://discuss.ai.google.dev/t/terms-clarification-personal-antigravity-cli-integration-with-a-multi-ai-orchestrator/187536). A second reply permits an ACP client with a personal subscription for "single-user, interactive development" and mentions an `antigravity-acp` binary (https://discuss.ai.google.dev/t/tos-clarification-is-t3-code-official-antigravity-acp-agent-permitted-under-the-antigravity-terms-of-service/192027). Against that: many reports of paying users suspended without warning, some claiming they used only official tools (https://www.theregister.com/2026/02/23/google_antigravity_compute_burden/ and the forum threads). All of this is **UNVERIFIED** as policy.
- **My reading.** Highest risk of the three, and the literal terms are broad enough to cover Switchboard. **Default Google to a Gemini API key.** Offer `agy` with subscription as an explicit opt-in with a warning and a concurrency cap of 1.

#### Summary table

| | Agent SDK / CLI | Subscription login in own harness | Own loop on subscription | Recommended default |
|---|---|---|---|---|
| Anthropic | Claude Agent SDK (TS/Py) over the Claude Code binary | Documented for unmodified binary + own login; "ordinary, individual usage" | Not with the login token; plan API credits on Max/Ultra give a key | Subscription via `claude` adapter |
| OpenAI | Codex SDK (TS/Py), `codex app-server` | CLI login documented incl. headless and Docker; custom local clients tolerated | Only via SIWC (partly UNVERIFIED) | Subscription via `codex` adapter |
| Google | Antigravity CLI `agy`; Antigravity SDK (Py, API key only) | Terms read as prohibiting; informal replies permit; bans reported | Not permitted | API key; `agy` opt-in |

#### Cross-vendor protocols

- **MCP**: supported by all three harnesses. This is how Switchboard injects its own tools. Build on it.
- **ACP (Agent Client Protocol, Zed)**: a stdio JSON-RPC protocol between a client and a coding agent. Its agent list (https://agentclientprotocol.com/get-started/agents) includes Gemini CLI, OpenCode, Goose, Cline, Copilot and about 50 others; Claude ("via Zed's SDK adapter") and Codex ("via ACP's adapter") are reached through adapters that wrap the same SDKs Switchboard can call directly. ACP v2 is a draft as of July 2026. **Use ACP as the generic third adapter, not as the core abstraction.**
- **A2A**: not researched (**UNVERIFIED**) and not needed; inter-agent messaging here is internal.

### 4.2 Runtime adapters

One interface, implemented inside `sb-runner`:

```
start(config) → session          config: model, system additions, MCP servers, permission mode, cwd
send(input)                      start or steer a turn
interrupt()
resume(vendor_session_id)
events → stream of normalized Switchboard events
onApproval(request) → decision
```

| Adapter | Wraps | Used for | Notes |
|---|---|---|---|
| `claude` | Claude Agent SDK (TypeScript) | Claude via subscription or API key | `canUseTool` callback for approvals; streaming input for steering; in-process MCP server for Switchboard tools |
| `codex` | `codex app-server` over stdio | OpenAI via ChatGPT plan or API key | Native approval requests and `turn/steer`; pin the Codex version, since the schema is version-specific |
| `acp` | Any ACP agent over stdio | `agy`/`antigravity-acp` (opt-in), OpenCode, Goose, future agents | Lowest common denominator; fewer event types |
| `native` | Switchboard's own loop | Raw APIs and OpenAI-compatible endpoints (local models) | See below |

**Native harness: reuse before you build.** A good loop (file tools, shell, edit formats that weak local models can follow, compaction, tool-call repair) is the largest single piece of scope in this project and a permanent maintenance cost. Recommendation: in the first version, the `native` slot is filled by **OpenCode driven through the `acp` adapter**, pointed at the Switchboard LLM gateway. Write a first-party loop only if that proves limiting (phase 7). OpenCode's provider configuration details are **UNVERIFIED**; phase 0 tests it against Ollama on the 5090.

Adapter mechanics named in this document from memory, not fetched today, are to be confirmed in phase 0: Claude's `canUseTool` callback and system-prompt append option, ACP's `session/request_permission`, the `@AGENTS.md` import in `CLAUDE.md`, user-level `AGENTS.md` in `CODEX_HOME`, and the identity headers added by `tailscale serve`.

**Normalized event types** (the whole client-facing vocabulary): `user_message`, `assistant_text` (+ deltas), `reasoning` (summary only), `tool_call` / `tool_result` (with kind: shell, file_edit, file_read, search, mcp, other), `approval_request` / `approval_resolved`, `agent_message` (inter-agent), `subagent_started` / `subagent_finished`, `handoff`, `compaction`, `usage`, `status`, `error`. The raw vendor event is kept in the payload for debugging.

### 4.3 Custom providers and the model catalog

Registering the 5090 box:

1. Settings → Providers → Add → "OpenAI-compatible".
2. Enter base URL (`http://rtx5090.tailnet.ts.net:11434/v1`), optional key.
3. Switchboard calls `/v1/models`, lists them, and runs a 3-step probe per model: plain completion, a tool call, an image input. Results fill the capability flags.

Works unchanged for Ollama, vLLM, llama.cpp server and LM Studio, since all speak the OpenAI chat API.

**Capability flags per model:** `tools` (none / basic / parallel), `vision`, `context_tokens`, `max_output`, `reasoning`, `prompt_cache`, and `runtimes` (which adapters can drive it). The picker greys out models that cannot do tool calling for agent threads. Flags are editable by hand because probes are imperfect. Vendor catalogs are fetched from each vendor's model list endpoint or the harness (`model/list` on Codex), never hard-coded.

**LLM gateway.** Each `sb-agent` runs a small reverse proxy. Containers call `http://gateway.sb/…` with a per-thread token; the gateway adds the real API key and forwards. This keeps API keys out of containers, gives one place to count tokens, and lets containers reach the 5090 endpoint without general tailnet access. It is used for API keys and local endpoints only, never for subscription tokens (section 9).

### 4.4 Switching a thread between runtimes: handoff

1. The run is interrupted or allowed to finish.
2. Switchboard writes a **handoff brief**: a summary of the thread (produced by the outgoing model if its account still works, otherwise by the incoming one), the last several user and assistant messages verbatim, open tasks, and `git status` plus a diff stat. It is saved to `memory/handoffs/` and shown as a `handoff` event.
3. A new `agent_segment` starts on the new runtime with the usual memory preamble plus the brief. The workspace, branch and files are untouched, so the code state transfers perfectly.
4. The old vendor session id is kept. Switching back resumes that session and adds a short "what happened while you were away" note.

**What is preserved:** files, branch, memory, tasks, the full transcript in the UI, the summary.
**What is lost:** the model's private reasoning; tool-call history as native structured turns (it becomes prose in the brief); the prompt cache (first turn after a switch costs more); harness-specific state such as checkpoints, todo lists and background shells; fine detail from early in a long thread.
**Exception:** switching between two models on the *same* runtime (two models in Codex, or two endpoints behind OpenCode) keeps the session where the harness supports it.

Practical guidance the UI should give: switch at natural boundaries, and prefer spawning a subagent on the other model over switching an in-flight thread.

---

## 5. Agent orchestration

**Orchestrator thread.** Every project has one long-lived orchestrator thread. Its role prompt tells it to plan, delegate, track tasks and keep memory current. It is an ordinary thread on any runtime; nothing about it is vendor-specific.

**Switchboard MCP tools.** Every agent, on every runtime, gets one MCP server named `switchboard`, served by `sb-runner` and scoped by a per-thread token:

| Tool | Purpose |
|---|---|
| `spawn_agent(role, task, model?, workspace?)` | Create a subagent thread; returns its id. `workspace`: `own` (default) or `shared` |
| `send_message(to, body)` | Message another agent in the project (parent, child or sibling) |
| `read_inbox()` / `wait_for_messages(timeout)` | Receive messages; block until a child reports |
| `list_agents()` | Who exists, their role, status and model |
| `report(result)` | Subagent declares its task done; delivers the result to its parent |
| `memory_read(path)` / `memory_search(q)` / `memory_write(path, content, reason)` | Section 6 |
| `task_list()` / `task_update(id, …)` | Requirements and todos |
| `ask_user(question, options?)` | Raises a question in the approvals inbox |

**How a spawn works.** `spawn_agent` is handled by the control plane, not the caller's harness. It creates a thread with `parent_thread_id`, picks model and account (the requested one, else the project default), checks budgets and the account's concurrency cap, provisions a workspace, and starts the first run with the task as the opening message. The child can run on a different provider and a different machine from its parent.

**Messaging.** Messages are rows in `message`, delivered at-least-once. If the recipient is mid-turn, the runner injects the message using the harness's steering feature (Claude streaming input, Codex `turn/steer`); if idle, it starts a new turn; on runtimes without steering it waits for the turn to end. Every message is also an `agent_message` event in both threads, so you see the conversation between agents in the UI.

**Two kinds of subagent, shown differently.**

- **Switchboard subagents** (created by `spawn_agent`): full threads. Own model, own container, addressable, and you can type into them.
- **Vendor-internal subagents** (Claude's built-in subagent tool, Codex's or Antigravity's equivalents): they live inside one harness process. Switchboard shows them as read-only nested blocks in the parent's transcript. They cannot be messaged or re-modelled.

The orchestrator's prompt prefers `spawn_agent` for anything long-running or worth watching.

**Approvals and permission modes.** Since the container is the sandbox, the default is permissive inside and strict at the edge.

| Mode | Inside container | Boundary actions |
|---|---|---|
| **Ask** | Every edit and command needs approval | Ask |
| **Auto** (default) | Free | Ask |
| **Unattended** | Free | Follow the project's allow rules; deny the rest |

Boundary actions: `git push` and PR creation, network access outside the allowlist, use of a project secret, spawning beyond budget, and writes to protected memory files. Vendor approval mechanisms (Claude `canUseTool`, Codex server requests, ACP `session/request_permission`) all map to one `approval_request` event and one inbox.

**Cancellation.** Stop on a thread interrupts its run; "stop tree" interrupts all descendants. Containers are left running so you can inspect state.

**Budgets and limits** (per project, overridable per thread):

- Max subagent depth: 2. Max concurrent agents per project: 4.
- **Per provider-account concurrency cap**, enforced by the scheduler. Defaults: Claude subscription 3, ChatGPT plan 3, `agy` subscription 1, API keys 8, local endpoint 1 per GPU. Runs over the cap queue. This is the main protection against fan-out on a subscription, which is the usage pattern most likely to draw enforcement.
- Per run: max turns and wall-clock. Per thread: token ceiling, and a dollar ceiling for API-key accounts.
- On a rate-limit event the account is marked "cooling" until the reset time, and queued runs offer "switch model" in the UI.

---

## 6. Memory

**Design: markdown files in a git repo owned by Switchboard, one per project.** Not in the code repo (a project can have several repos, and workspaces are disposable), and not in a database (you should be able to read, edit, diff and back up memory with ordinary tools).

```
memory/<project>/
  MEMORY.md          index and standing facts; always injected; capped at ~200 lines
  REQUIREMENTS.md    what the project must do; user-owned, agents propose changes
  DECISIONS.md       dated decisions with reasons
  notes/*.md         topic notes, loaded on demand
  handoffs/*.md      thread summaries written at handoff or archive time
```

- **Search:** SQLite FTS5 over the files, re-indexed on commit. No embeddings in the first version; add them only if keyword search fails in practice.
- **Agent writes:** only through `memory_write`, which commits with the thread id as author and a reason. Each write shows as an event in the thread ("updated notes/auth.md") with a diff. `REQUIREMENTS.md` is protected: agent writes become approval requests.
- **User edits:** the memory editor in the clients, or any editor against the repo on the server. History and revert come from git.
- **Hygiene:** when `MEMORY.md` exceeds its cap, the orchestrator is asked to move detail into `notes/` and keep an index line.

**Injection into each harness.** The runner mounts the memory checkout read-only at `/sb/memory` and gives every runtime the same short preamble: the content of `MEMORY.md`, the open tasks, and a pointer to the memory tools.

| Runtime | How the preamble is delivered |
|---|---|
| `claude` | Appended to the system prompt through the SDK option, keeping Claude Code's preset prompt |
| `codex` | User-level `AGENTS.md` in the container's `CODEX_HOME` |
| `acp` (`agy`, OpenCode) | User-level `AGENTS.md` (secondary sources say `agy` reads `AGENTS.md`; **UNVERIFIED**) or the first-message prefix as fallback |
| `native` | System prompt |

**Repo instruction files.** The repo keeps one canonical `AGENTS.md`. Switchboard generates a one-line `CLAUDE.md` that imports it (`@AGENTS.md`) if none exists. Nothing vendor-specific is hand-maintained.

---

## 7. Containers and workspaces

**One container per thread.** A Switchboard subagent gets its own container and its own branch by default, so parallel agents cannot trample each other. `workspace: shared` runs a second runner in the parent's container, for reviewers and read-only helpers.

**Images.** One base image, `switchboard/base`: Debian, git, common build tools, Node, Python, `sb-runner`, and pinned versions of the `claude`, `codex` and OpenCode binaries (`agy` in an optional layer). Projects may add a `Dockerfile` or `devcontainer.json`; Switchboard builds it and layers the runner on top. Images are built on the machine that will run them and cached there.

**Git: clones, not worktrees.** Each machine keeps a bare mirror per repo. A thread's workspace is `git clone --local` from the mirror (hard links, so it is fast and small) on branch `sb/<thread-slug>`. Worktrees were rejected because their `.git` file points at an absolute host path, which couples every container to the host layout. Containers push only to the local mirror; `sb-agent` pushes to the real remote after approval, so git credentials never enter a container.

**Persistence.** The workspace is a named volume mounted at `/work`. Package caches are shared per project in a second volume. The thread's vendor session files live in the account volume (section 9).

**Lifecycle.**

| State | Meaning | Trigger |
|---|---|---|
| created → running | Container up, runner connected | First message |
| paused | `docker stop`; volume kept | Idle 30 min (configurable) |
| resumed | Container restarted, vendor session resumed by id | Next message |
| archived | Container removed; volume kept until branch is merged or 14 days pass | Thread archived |
| destroyed | Volume removed | Manual or retention |

**Resource limits.** Defaults of 4 CPUs, 8 GB RAM, 256 PIDs, per-machine cap on running containers. No `--privileged`, no host mounts, no Docker socket. Agents that need Docker get a rootless Docker-in-Docker sidecar per thread, off by default.

**Network policy.** Each container sits on its own bridge network with one way out: the machine's egress proxy.

- **Allowlist mode (default):** model provider domains, the LLM gateway, package registries, plus per-project additions. The git host is not included: containers fetch from and push to the local mirror only.
- **Open mode:** any public internet; set per thread.
- **Always blocked:** the tailnet range (100.64.0.0/10), the LAN, and the host. Containers reach the control plane only through the runner's socket.

**Secrets.** Project secrets (deploy tokens and similar) are injected as environment variables only into threads you tick them for, and that use is a boundary action.

**GPU.** Local models run on the 5090 as a *provider*, outside any agent container. Agent containers get a GPU only when a project asks for it (`gpu: true`, NVIDIA Container Toolkit), for example to run tests on ML code.

---

## 8. Machines: enrollment and bootstrap

**Add-machine flow**

1. In the desktop app: Machines → Add. The server issues a join token (single use, 10 minutes) and shows a one-liner:
   `curl -fsSL https://switchboard.<tailnet>.ts.net/install.sh | sh -s -- --token <T>`
2. The script checks for Docker and Tailscale, downloads the `sb-agent` binary for the architecture (checksum verified against a signature key baked into the script), creates an `sb` system user and a systemd unit, and starts it.
3. `sb-agent` generates an Ed25519 keypair, presents the join token and its public key, and receives a machine id.
4. The machine appears as "pending" with detected capabilities. **You approve it in the UI** before it can run anything.
5. The daemon pulls the base image and reports ready.

**What the daemon does.** Holds one outbound WebSocket to the control plane; runs containers; maintains repo mirrors, the egress proxy and the LLM gateway; relays runner events; reports health and capabilities; hosts interactive vendor logins (section 9).

**Updates.** The control plane advertises the expected agent version. The daemon downloads the signed binary, swaps it atomically and restarts through systemd, only when no run is active. Runner and vendor CLI versions ride in the base image, pinned and bumped deliberately.

**Security.** Docker access is root-equivalent, so tailnet membership alone must not be enough.

- **Machine identity:** every daemon connection runs over the control plane's `tailscale serve` HTTPS endpoint and is authenticated by the daemon signing a server challenge with its Ed25519 key. No client certificates and no pinned certificate, so nothing breaks when the served certificate rotates. The join token is useless after first use.
- **Tailscale ACLs and tags:** tag the control plane `tag:switchboard` and machines `tag:sb-machine`. Allow your user devices and `tag:sb-machine` to reach `tag:switchboard:443`, and `tag:sb-machine` to reach each registered local-model endpoint (for example the 5090's port 11434, tagged `tag:sb-llm`), because the per-machine gateway forwards there. Nothing else new. Machines accept no inbound Switchboard traffic at all.
- **Narrow command surface:** the daemon accepts a short list of typed operations (`ensure_workspace`, `start_run`, `stop`, `push_branch`, …). Images must come from the allowlist or a project build; mounts and flags are fixed by the daemon. A compromised control plane can run agents in containers, but cannot ask for a privileged container or a host mount.
- **Least privilege:** prefer rootless Docker on machines that do not need GPU containers. Per-machine capability flags (`allow_gpu`, `allow_open_network`, `allow_dind`, max containers) are set at approval and enforced on the daemon side.
- **Revocation:** removing a machine deletes its key; its connection drops at once.

---

## 9. Security model

**Threat model.** One trusted user; several trusted devices; semi-trusted machines; **untrusted agents**. The realistic attack is prompt injection (a web page, an issue, a dependency) turning an agent against you: stealing credentials, pushing bad code, or reaching into the tailnet.

**Where credentials live**

| Credential | Lives | Reaches the agent how |
|---|---|---|
| API keys (Anthropic, OpenAI, Gemini, others) | Vault on the control plane: SQLite column encrypted with age; master key in a root-only file or the TPM | **Never.** Pushed to the machine's LLM gateway in memory; the container holds only a per-thread gateway token |
| Subscription logins (Claude, ChatGPT, Google) | A Docker volume on the machine where you logged in, created by the vendor's own CLI | Volume mounted into that machine's containers as the vendor config directory |
| Git credentials | Machine daemon only | Never; the daemon pushes |
| Project secrets | Vault | Environment variable, opt-in per thread |
| Client device tokens | Hashed in SQLite | n/a |

**Subscription logins follow the vendors' rules, which shapes the design:**

- **Login is the vendor's flow.** "Connect Claude subscription on machine A" starts a short-lived container on A that runs `claude auth login` (or `codex login --device-auth`, or `agy`'s login). The daemon relays the URL or device code to your client and you complete it in your browser. Where the CLI wants a code pasted back (Claude's headless login does), that step runs over a terminal attached to the login container, so you type into the vendor's CLI directly. Switchboard never sees a password and never reads or stores the resulting token.
- **Per machine, never copied.** A subscription account is bound to one machine. To use it on another, log in again there. This matches Anthropic's "may not collect, store, or intermediate", OpenAI's "local and under the user's control", and the Google reply's "don't copy sign-in token files between machines".
- **Shared mount, not copies.** All containers for an account mount the same volume, because the CLIs refresh tokens in place and copies would race and invalidate each other. The volume holds only what the login needs: each thread gets its own vendor config directory (settings, sessions, vendor memory), with the credential file linked in from the account volume, so vendor state is not shared across projects. Whether each CLI tolerates that layout and concurrent refresh needs validating in phase 0.
- **Expiry is a first-class state.** Claude logins end and are not extended by use. `sb-agent` runs `claude auth status` daily; the account shows "re-auth needed in N days" and sends a notification, and runs fail over to "choose another model" instead of hanging.

**Stopping exfiltration, stated honestly.**

- *API keys:* solved by the gateway. The key is not in the container, so it cannot be stolen from it.
- *Subscription tokens:* **not fully solvable.** The vendor harness must read its credential, and the harness runs in the same container as the agent's shell. A header-injecting proxy would fix this technically, but it is exactly the token-intermediation pattern Anthropic and Google prohibit, so it is off the table. Mitigations: the egress allowlist, which narrows the channel but does not close it (model APIs and package registries accept uploads under an attacker's own account); blocking the tailnet and LAN; and optionally, for Claude, a `claude setup-token` token, which "can only make model requests". That token is printed once and has to be stored, so it is an explicit exception to principle 4: it would live in a root-only file on that machine, never on the control plane, and you would paste it yourself. Residual risk: an injected agent can leak the subscription token, most easily on an open-network thread. The UI says so when you enable open mode on a subscription thread.

**Other controls**

- **Client auth.** `tailscale serve` terminates HTTPS and supplies the caller's tailnet identity; the server accepts only your tailnet user, and each device also holds a pairing token. Two independent factors, no passwords.
- **Audit log.** Append-only table: logins, machine approvals, approval decisions, secret use, pushes, memory writes, config changes.
- **Encryption at rest.** Vault encrypted as above. For the rest, rely on full-disk encryption on the control-plane host.
- **Backup.** Nightly: SQLite online backup + the memory repos + config, as one age-encrypted restic snapshot to a second tailnet machine. Subscription volumes are deliberately excluded (re-login is the restore path). Workspaces are not backed up; their branches are in the mirrors and remotes.

---

## 10. Client protocol and sync

**One API: REST for commands, one WebSocket for events. JSON throughout.** gRPC/Connect was rejected: it buys little for a single user and makes the Qt client harder.

- **REST** (`/api/v1`): CRUD for projects, threads, machines, providers, memory files; `POST /threads/{id}/messages`; `POST /approvals/{id}`; `POST /threads/{id}/interrupt`; `POST /threads/{id}/switch`.
- **WebSocket** (`/api/v1/stream`): the client subscribes with `{thread_id, since_seq}` pairs, plus a global channel for inbox, machine and account status. The server replays missed events, then streams live.
- **Schema.** Event and resource types are defined once as JSON Schema. Go, TypeScript and Kotlin types are generated; the C++ client parses the small event vocabulary by hand.

**Streaming tokens.** Text deltas are sent live but not stored; only the completed item is appended to the log. A client that connects mid-message receives the partial item as a snapshot, then deltas. This keeps the log small and reconnect logic trivial.

**Offline and reconnect.** The server is the only source of truth. Clients cache the last N events per thread for instant display and resync with `since_seq`. Messages typed while disconnected queue locally with a client-generated idempotency key. No conflict resolution is needed.

**Resuming on another device** needs nothing special: runs execute on machines, not clients. Open the thread on the phone and you are subscribed to the same stream.

**Push to Android on a tailnet.** Recommended: run **ntfy** next to the control plane and have the Android app register through UnifiedPush (or use the ntfy app). It holds one battery-friendly connection over the tailnet. Notifications: approval needed, question asked, run finished or failed, login expiring. Approve/deny buttons on the notification call the API directly. This requires Tailscale to be connected on the phone, which is already a precondition for the app. Fallback if delivery proves unreliable: Firebase Cloud Messaging carrying a content-free wake signal, with the app fetching details over the tailnet. iOS would need the APNs equivalent of that fallback.

---

## 11. Clients and UI/UX

**Client strategy.**

- **Desktop: native Omarchy app.** C++ and Qt Quick (QML), built with qmake6 into a single binary, following the Omarchy theme live, shipped as an Arch PKGBUILD. Keyboard-first.
- **Android: Kotlin + Jetpack Compose**, later. Not Qt for Android.
- **iOS: defer.** If it happens, move the Android app's non-UI code to Kotlin Multiplatform at that point.

Why two codebases for a solo developer: the clients are thin (render an event stream, send commands), so each is small. A keyboard-driven tiling-desktop UI and a touch UI share little layout anyway. And Qt on Android makes exactly the mobile-specific parts hard (notifications, background connection, share sheet, voice input), which are the reasons to have a phone app at all.

**Screens** (desktop; mobile is the same set, one pane at a time)

1. **Project view** (home): sidebar of projects and their thread trees; main pane is the chat.
2. **Thread chat** with model picker, status, and collapsible tool calls.
3. **Inbox**: pending approvals and questions across all projects.
4. **Changes**: diff of the thread's branch against base; file viewer; "push / open PR".
5. **Memory editor**: file list and markdown editor with history.
6. **Machines**: list, status, capabilities, "Add machine".
7. **Providers**: accounts, login state and expiry, custom endpoints, model list with capability flags.
8. **Terminal** (later): attach to the thread's container.

**Wireframe 1: project view with sub-chat tree**

```
┌ Switchboard ─────────────────────────────────────────────────────────────────┐
│ PROJECTS          │ shopapi › Orchestrator            [Claude · Opus ▾] ● run │
│ ▾ shopapi         │───────────────────────────────────────────────────────────│
│   ◆ Orchestrator ●│ you   Add rate limiting to the public API                 │
│   ├ ◇ api-impl   ●│                                                           │
│   │   codex·gpt   │ orch  Plan: 1) middleware 2) tests 3) docs.               │
│   ├ ◇ tests      ◌│       ▸ spawn_agent api-impl   (Codex · GPT)              │
│   │   local·qwen  │       ▸ spawn_agent tests      (rtx5090 · qwen-coder)     │
│   └ ◇ review     ✓│                                                           │
│ ▸ blog            │ ⇄ api-impl → orch: middleware done, 3 files changed       │
│ ▸ dotfiles        │                                                           │
│                   │ orch  Sending the diff to review.                         │
│ ───────────────── │───────────────────────────────────────────────────────────│
│ Inbox (2)         │ > message the orchestrator…                    [Stop] [⏎] │
│ Machines · Models │ homebox · sb/rate-limit · +84 −12 · 41k tok               │
└───────────────────┴───────────────────────────────────────────────────────────┘
  ● running  ◌ queued  ✓ done  ! needs you        click a ◇ to open that sub-chat
```

**Wireframe 2: model and provider picker (per thread)**

```
┌ Switch model for "api-impl" ──────────────────────────────┐
│ > filter…                                                 │
│ ANTHROPIC   subscription @homebox · login ok (41 days)    │
│   Opus …            tools vision 1M                       │
│   Sonnet …          tools vision                          │
│ OPENAI      ChatGPT plan @homebox                         │
│ ● GPT …             tools vision            (current)     │
│ GOOGLE      API key                                       │
│   Gemini …          tools vision                          │
│ RTX5090     local · no cost                               │
│   qwen-coder:32b    tools        32k ctx                  │
│   llama-small       no tools — chat only          (grey)  │
│───────────────────────────────────────────────────────────│
│ Switching writes a handoff summary and starts a new       │
│ session on the new model. Files and branch are unchanged. │
│                                     [Cancel]  [Switch ⏎]  │
└───────────────────────────────────────────────────────────┘
```

**Wireframe 3: approvals inbox**

```
┌ Inbox ────────────────────────────────────────────────────────────┐
│ ! shopapi › api-impl        push branch sb/rate-limit to origin   │
│     3 commits · +84 −12                 [View diff] [Deny] [Allow]│
│ ! shopapi › tests           network: registry.example.io          │
│     not in allowlist            [Deny] [Allow once] [Always allow]│
│ ? blog › Orchestrator       "Keep the old RSS URLs?"              │
│                                              [Yes] [No] [Reply…]  │
│ ⚠ Anthropic @homebox        login expires in 3 days   [Re-login]  │
└───────────────────────────────────────────────────────────────────┘
```

**Wireframe 4: Android thread view**

```
┌──────────────────────────┐
│ ← shopapi › Orchestrator │
│   Claude · Opus ▾    ● 2 │
├──────────────────────────┤
│ orch  Plan: 1) middle…   │
│ ▸ spawned api-impl  ●    │
│ ▸ spawned tests     ◌    │
│ ⇄ api-impl: done, 3 files│
│ ┌──────────────────────┐ │
│ │ ! Push sb/rate-limit │ │
│ │  [Deny]     [Allow]  │ │
│ └──────────────────────┘ │
├──────────────────────────┤
│ 🎤  message…          ➤  │
└──────────────────────────┘
 tabs: Chats · Inbox · Agents
```

**UX rules.** Tool calls are collapsed to one line by default. Every thread shows its machine, branch, diff size and usage in a footer. Switching model is two keystrokes. Nothing requires leaving the chat to approve.

---

## 12. Tech stack and repo layout

| Piece | Choice | Why |
|---|---|---|
| Control plane and machine daemon | **Go**, one binary with two modes | Static binary that the install script can drop on any machine (x86 or ARM); strong Docker, WebSocket and proxy libraries; low idle memory on an always-on box |
| In-container runner | **TypeScript** on Node | Forced by the SDKs: Claude Agent SDK and Codex SDK are TypeScript/Python; app-server and ACP are stdio JSON-RPC, easy from Node. One runner language, not two |
| Database | **SQLite** (WAL), FTS5 | Single user, single writer. Backup is one file |
| Queue | **None.** Go channels plus a `run` table polled by the scheduler | A broker adds an operational dependency for no benefit at this scale |
| Memory | Markdown in git | Section 6 |
| Desktop | C++ / Qt Quick, qmake6, PKGBUILD | Omarchy convention |
| Android | Kotlin, Jetpack Compose, OkHttp WebSocket | Native notifications and background work |
| Push | ntfy (self-hosted) | Works inside the tailnet |
| TLS and identity | `tailscale serve` | No certificate management, identity for free |
| Shared types | JSON Schema → generated Go, TypeScript, Kotlin | One definition of the event vocabulary |

Four languages is a lot for one person, but each is dictated by a constraint (SDKs, Omarchy, Android), and three of the four pieces are thin. The alternative worth considering is an all-TypeScript server (decision 8).

**Monorepo layout**

```
switchboard/
  schema/            JSON Schema for events and API resources; codegen scripts
  server/            Go: cmd/switchboardd, cmd/sb-agent
    internal/api  internal/store  internal/sched  internal/memory
    internal/vault  internal/bus  internal/machine  internal/gateway  internal/egress
  runner/            TypeScript: sb-runner
    src/adapters/{claude,codex,acp}.ts  src/mcp/  src/events/
  images/            base Dockerfile, pinned vendor CLI versions
  clients/
    desktop/         Qt/QML app, PKGBUILD
    android/         Kotlin/Compose app
  deploy/            install.sh, systemd units, Tailscale ACL example, backup script
  docs/              this plan, ADRs, protocol reference
```

---

## 13. Phased roadmap

Sizes are relative: S ≈ a few days, M ≈ 1–2 weeks, L ≈ 3–5 weeks of focused solo work with AI assistance.

**Phase 0: spikes (S).** Throwaway code to kill the riskiest assumptions before designing around them.

- Claude Agent SDK in a container with a subscription login in a mounted volume; two containers sharing it; resume by session id.
- `codex app-server` in a container with device-code login; approvals and steering.
- OpenCode over ACP against Ollama on the 5090 through a reverse proxy; check tool calling with one local model.
- Per-thread vendor config directory with a shared credential; concurrent token refresh.
- Confirm the recalled adapter mechanics listed in section 4.2.
- Map all three event streams onto the normalized vocabulary on paper.

**Phase 1: MVP (L).** The smallest slice that replaces Claude Code on the web for daily use.

- `switchboardd` + `sb-agent` on one host; SQLite; event log; REST + WebSocket.
- Projects, standalone threads, one container per thread, git clone per thread, pause/resume.
- `claude` adapter (subscription login flow, expiry state) and `acp` adapter with OpenCode for one custom OpenAI-compatible provider; minimal LLM gateway.
- Memory repo, preamble injection, `memory_*` tools, memory editor.
- Permission modes and the approvals inbox; push through the daemon.
- Desktop app: project list, chat, model picker, inbox, providers, basic diff.
- Tailnet block and default egress allowlist for containers.

**Phase 2: orchestration (M).** Orchestrator thread per project; `spawn_agent`, messaging, `report`; sub-chat tree; nested read-only vendor subagents; budgets and per-account concurrency caps; stop tree. Model switching with handoff (section 4.4).

**Phase 3: OpenAI and API keys (M).** `codex` adapter with ChatGPT plan login; vault; API-key accounts for all three vendors through the gateway; model catalog with capability probes; usage and cost tracking; rate-limit cooling.

**Phase 4: multi-machine (M).** Join tokens, install script, machine approval, key-signed daemon auth, capability flags, daemon self-update, per-machine repo mirrors, machine picker per thread, GPU flag, Tailscale ACL template, backups.

**Phase 5: Android (M–L).** Compose app: chats, sub-chat tree, inbox, model picker, voice input; ntfy push with action buttons.

**Phase 6: polish and Google (M).** Gemini via API key (already possible through the gateway; this adds catalog and testing); `agy` over ACP as a warned opt-in; PR creation; terminal attach; per-project MCP servers; skills portability; full diff/file viewer; audit log viewer.

**Phase 7: optional.** First-party native loop; Sign in with ChatGPT for the native loop; iOS; embeddings for memory search; scheduled and webhook-triggered runs.

---

## 14. Things you probably have not thought of

- **Usage and cost across subscriptions.** Record tokens per run from each harness's usage events; compute dollars for API keys; for subscriptions show "equivalent API cost" and observed rate-limit hits. Whether remaining subscription quota can be queried is **UNVERIFIED**; assume not.
- **Rate limits and fallback.** When an account cools, offer a one-click switch or let a project define a fallback chain. Keep automatic fallback off by default so a subscription limit never silently becomes API spend.
- **Model routing presets.** Per-project role defaults ("planner: Opus, implementer: GPT, tests: local"), applied by `spawn_agent` when no model is named. This is where multi-provider pays off most.
- **Context compaction.** Vendor harnesses compact on their own; record the `compaction` event. Local models with 32k contexts need aggressive compaction and smaller preambles; give the memory preamble a size budget per model.
- **Prompt caching.** Keep the injected preamble byte-stable within a session (inject at start, send later changes as messages), or every turn pays full price.
- **Local model reality.** Many local models are weak at tool calling. The capability probe and an honest "chat only" label prevent frustration. Give local models narrow subagent roles.
- **Git and PRs.** Branch per thread, push via daemon after approval, PR creation with `gh` on the daemon. Decide a merge policy for subagent branches: recommended, the orchestrator merges child branches into its own branch and you review one PR.
- **MCP servers per project.** One project-level config, translated by the runner into each harness's format. MCP servers that need secrets get them through the vault as boundary actions.
- **Skills and commands portability.** Agent Skills (`SKILL.md` folders) are read by Claude Code and, per secondary sources, by Antigravity (**UNVERIFIED** for Codex). Store skills once in the project and mount them where each harness looks. Do not invent a new format.
- **Vendor CLI churn.** These tools ship weekly and Google replaced an entire CLI in 2026. Pin versions in the base image, bump on purpose, and keep a small recorded-conversation test per adapter to catch breaking changes.
- **Observability.** Structured logs, a `/healthz`, and a status page in the app (machines, accounts, queue). Skip Prometheus until something hurts.
- **Updates.** One version number for server, daemon and runner image; the server refuses mismatched daemons with a clear message.
- **Disk.** Images, volumes and caches will fill a small box. Retention defaults and a "reclaim space" button from day one.
- **Mobile on the tailnet.** The phone must have Tailscale connected; Android's always-on VPN setting makes this painless. (Corrected 2026-11-30: a custom control server (Headscale) needs `--login-server`, a sign-in link from that host, and a mesh listener when it gives no serve certificates; see `docs/site/how-to/networks.md`.)
- **Voice.** You dictated this request; make the mobile and desktop composers voice-friendly (push-to-talk into the message box using the platform's dictation).
- **Terms and account risk.** Summarised in section 4. The practical rules: official binaries only, vendor login flows only, one user, modest concurrency, API keys where the terms are unclear. Keep an API-key account configured for each vendor so a suspended subscription never stops your work.

---

## 15. Risks and decisions for you

Each item has my recommended default. Tell me which to change.

1. **What did "IMP code platform" mean?** I read it as "like Amp" (Sourcegraph's agent with threads and subagents) or simply "IDE-like". Default: an agentic chat platform, not an editor. If you want an in-app code editor, that is a large addition.
2. **Was "dop and AI SDK" the OpenAI Codex SDK?** I assumed yes. If you meant Vercel's AI SDK, it would only matter for a first-party native loop.
3. **Personal tool or open source?** Publishing changes the Anthropic analysis ("third party developers" may not offer claude.ai login). Default: private repo, personal use. If you publish later, ship subscription support as "bring your own official CLI login" and get Anthropic's view first.
4. **Google subscription via `agy`?** Terms and informal guidance conflict and bans are reported. Default: Gemini through an API key; `agy` available as an opt-in with a warning and one task at a time.
5. **Native harness: reuse or build?** Default: OpenCode over ACP for local models and API keys; build our own loop only if it falls short. Building first adds roughly one L-sized phase.
6. **Where does the control plane live?** Default: an always-on Linux box on the tailnet. Which machine do you have for this, and is the 5090 PC always on?
7. **Mobile strategy.** Default: Kotlin/Compose for Android after the desktop is solid. Alternative: one Qt/QML codebase for both (less code, worse mobile experience). A small web UI served by the control plane would give phone and iOS access earliest; default is to skip it.
8. **Server language.** Default: Go server and daemon, TypeScript runner. Alternative: all TypeScript (one fewer language and shared types, weaker as an installed daemon).
9. **Subagent isolation.** Default: each Switchboard subagent gets its own container and branch; the orchestrator merges. Alternative: subagents share the parent's container (cheaper, but concurrent edits collide).
10. **Default permission mode.** Default: Auto inside the container, ask at the boundary. Do you want push to always ask, even on personal repos?
11. **Default network mode.** Default: allowlist. Open mode is more convenient and materially raises the risk of a leaked subscription token.
12. **Memory location.** Default: a Switchboard-owned git repo per project. Alternative: a `.switchboard/` folder inside the code repo (travels with the code, but pollutes it and breaks with multi-repo projects).
13. **Concurrency on subscriptions.** Default caps of 3 (Claude), 3 (ChatGPT), 1 (`agy`). Which plans do you hold? Higher tiers can take higher caps.
14. **Which git host and how many repos per project?** Default: GitHub via `gh`, usually one repo, multi-repo supported.
15. **Rootless Docker?** Default: rootless on machines without GPU containers, standard Docker with the narrow daemon surface elsewhere.
16. **Push notifications.** Default: self-hosted ntfy. Acceptable to require Tailscale always-on on the phone?
17. **Backups.** Default: nightly encrypted snapshot to a second tailnet machine. Which machine?
18. **Scope of "everything a harness should have".** Deliberately out of the first three phases: in-app terminal, scheduled runs, web UI, vector search, iOS, multi-user. Object now if any of these is essential.

**Top risks**

| Risk | Likelihood | Mitigation |
|---|---|---|
| A vendor tightens subscription terms or enforcement | Medium (it happened twice in 2026) | Adapters are swappable; API-key fallback per vendor; modest concurrency |
| Vendor CLI or protocol changes break an adapter | High | Pinned versions, per-adapter recorded tests, thin adapters |
| Local models too weak for agent work | Medium | Capability probes, narrow roles, honest labelling |
| Scope creep for a solo developer | High | The phase order above; phase 1 must be usable alone |
| Subscription token leak via prompt injection | Low–medium | Egress allowlist, tailnet block, inference-only token for Claude, clear warning on open mode |
| Shared login volume corrupts under concurrent refresh | Unknown | Phase 0 spike; fall back to one run per account if needed |
