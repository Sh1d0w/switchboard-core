# Testing Switchboard end to end

A walk through everything the app does, in the order you'd use it. Each step says what you
should see. It drives the server in this repo through the desktop app, which lives in its own
repo, [Sh1d0w/switchboard](https://github.com/Sh1d0w/switchboard). Automated coverage here:
[the Go tests](#the-automated-tests) and `scripts/smoke.sh` (32 checks against a real model, including real pushes;
36 with `SMOKE_MACHINE=1`, which adds a second machine). The app's own tests (`bin/test`, the
transcript benchmark, [pictures of the settings](#pictures-of-the-settings)) run
from its checkout.

Transcript performance, in the app's checkout: save a long chat's history
(`curl -s <server>/api/v1/threads/<id>/events > chat.json`) and run
`SB_BENCH_HISTORY=$PWD/chat.json QT_QPA_PLATFORM=offscreen build/tests/switchboard_tests chatPaneBenchmark`
after `bin/test` has built it. It prints the model load, the first frame of opening the chat,
and per-frame times scrolling it through (300 px a frame), in the tidy and the details view. It
runs with software rendering, so read it for comparisons, not absolute times.

## The automated tests

| When | Command | What runs |
|---|---|---|
| While editing | `go test ./internal/core -run TestName` | What you touched |
| Before each push to a draft | `make test-fast` | Every Go test under a second, without Docker |
| Before "ready for review" | `make test` | `go vet`, every Go test, the scripts' tests |

Both `make` commands go through `scripts/shardtest`, which runs four test processes at once (fewer
when the CPUs, or a container's CPU quota, are fewer) and splits `internal/core` and `runner`
between them. So a test must not count on another one having run before it, nor on a fixed port or
path. It lists the tests first and fails when one of them didn't run. As with `go test`, a passing
result is reused while nothing it read has changed; `go run ./scripts/shardtest -fresh` runs all.

`scripts/shardtest/timings.txt` balances the processes and says which tests take a second or
more. A test it doesn't have counts as quick, so a new one always runs. When a quick test became
slow or a slow one quick, `go run ./scripts/shardtest -record` writes it again (all tests, one at
a time; Docker running, or the Docker tests keep the times they had).

With Docker, the base image is built once before the tests, within 15 minutes. `internal/core`'s
Docker tests also need `busybox:1.37`, pulled when it isn't there; if that or the rest of their
setup fails, each of them fails at once with the reason. On Ubuntu 23.10 and later,
`TestEnginesInContainers` (a Mac's chat engines) skips unless
`sudo sysctl -w kernel.apparmor_restrict_unprivileged_userns=0` was run first. A plain `go test -timeout 30m ./...`
still runs everything, one test at a time in each package.

CI runs the fast tests on a draft pull request, and everything once it is ready for review: that
run must pass before merging. One that only changes `docs/` or the top-level `*.md` files gets the
fast tests and those that read `docs/`. A release runs everything.

## 0. Start

In a checkout of this repo:

```sh
make start      # the daemon, in the background
```

then start the desktop app (from its repo, or the installed package) with
`SB_ADDR=http://127.0.0.1:7777`. `make stop` / `make restart` / `make status` / `make logs`
manage the daemon.

## 1. Models (Settings → Models, or Ctrl+Shift+S)

1. To add a self-hosted model, pick
   **Self-hosted**, enter a name, an OpenAI-compatible URL (e.g. `http://localhost:8000/v1`)
   and an optional key.
2. Press **Test** on a model. Expect `tools ✓`, `vision ✓` or `✕` (a text-only model ignores images; the
   test uses a known-answer image so it can't be fooled) and `reasoning`.
3. **Anthropic / OpenAI / Google**: pick the card, **Get a key ↗** opens the vendor's key
   page; paste the key, **Add provider**. The model list comes from the vendor; **Test**
   makes one short call. Pick a vendor model with Ctrl+K in a chat. *Not verified against
   the real vendor APIs yet (no keys were available while building): tested against stub
   servers that check the key header, that container credentials are dropped and that only
   inference and model-list paths are forwarded.*
4. **OpenRouter**: pick the card, **Connect with OpenRouter**. The browser opens
   openrouter.ai; sign in and approve (set a credit limit there if you like). The card shows
   “Waiting for you in the browser…” with **Cancel**, then “Connected · key …, $… used”, and
   the model chooser opens: search (“claude 5”), filter (Agent-ready, Vision, Reasoning,
   Free, Chosen), sort (Name, Price, Context, Newest), tick models, **Save**. Models without
   tool calling, batch-only and image-only ones are greyed out with the reason and can't be
   ticked. **Paste a key instead** takes a key from openrouter.ai/settings/keys (a wrong one
   is refused). The provider card's **Choose models** reopens the chooser. Usage shows the
   cost OpenRouter charged for each request. *Not verified against a real OpenRouter account
   (the flow was run against a stand-in: `SB_OPENROUTER_API=http://127.0.0.1:<port>/api/v1`
   on the daemon).*
5. **$** next to a model sets its prices (USD per million tokens). **Usage** shows tokens and
   costs for today, 7 days, 30 days or 1 year, by account, model and project; picking an account
   or a model filters the page.

## 2. Git connections (Settings → Git connections)

**GitLab** (for QualiBooth):
1. Pick the GitLab card → gitlab.com (or Self-hosted + URL) → Continue.
2. **Open GitLab token page** — the name and scopes (`api`, `read_repository`,
   `write_repository`) are pre-filled. Create it and copy the token.
3. **I have a token** → paste → Connect. Expect “Connected · @you” and a repository count.

**GitHub**:
1. Pick the GitHub card → **Create app on GitHub**. Your browser opens GitHub; confirm the
   app name. It's private to your account (Contents, Pull requests, Issues and Workflows read & write).
2. GitHub then asks where to install it: choose all or some repositories.
3. Come back to Switchboard: the steps tick over to “Ready” by themselves.

## 3. A project

1. **＋ New project** (or Ctrl+N): a panel with its sections on the left, open on General.
   Name it.
2. **＋ Add repository** → pick from GitHub/GitLab (search works) or paste any URL.
   Add two repos to try a multi-repo project.
3. Optional **bootstrap script**, e.g. `apt-get update && apt-get install -y golang-go`.
   It builds once (watch the build log in project settings → Image); later chats reuse the image.
4. Optional variables (Environment), network policy (Network & tools: Full internet /
   Allowlist with presets like npm, PyPI, GitHub / No network). Switch sections: what you
   typed stays. Secrets and connected tools come once the project exists.
5. **Create project** (or Ctrl+S, or Enter in the name). The project's chat opens automatically.
6. Ctrl+, opens it again: change something in two sections, and each gets a dot and the
   footer says *Unsaved changes*; Esc drops them, **Save** (Ctrl+S) keeps them.

For QualiBooth: open its settings (Ctrl+,), remove the old SSH “Portal” entry and add Portal
from the GitLab list.

## 4. Chat with the project's coordinator

1. Click a suggestion or type a task, e.g. *“Explain how this codebase is organised.”*
2. Watch: the status pill says what it's doing, three dots show the current step, tool calls
   appear as one-liners (click to expand), thinking is collapsed, todos tick off at the top.
3. Ask it to *“remember that we always use table-driven tests”*. A “Saved to memory” line
   appears; a new project chat later knows it.
4. Ask for a plan: *“Plan adding rate limiting as a plan artifact.”* A plan card appears;
   **Open** shows it in the Artifacts view, beside the project's list. Edit it (✎, Ctrl+S); step through versions (‹ ›).
5. Open a long chat (a coordinator with thousands of events) for the first time: it opens at
   its end with its newest 500 events (if that takes over 150 ms, a breathing skeleton of a
   transcript shows meanwhile). Scroll up: near the top, dots show and the earlier messages
   join above without the rows in sight moving. Open another chat and come back: it shows at once.

## 4a. The chat header

One row: the title, the status pill (the state's word; hover it for what it's doing), the
speed ("58 tok/s"; hover it for the context panel), the views' icon pills (Pull
requests, Artifacts), then the timers chip, the gear and **•••**. The model and effort are in
the composer's chip, not the header.

1. Widen the window: the timers chip (when the chat has timers) is in the bar. Narrow it to
   900 px: it leaves for **•••** (**Timers** shows the count and opens the list); the title
   elides first, and hovering it shows it whole; the gear and ••• never clip.
2. At a width where the bar just stays roomy, let the chat go from Idle to Stopped or Error,
   and its speed change: the bar keeps its form (nothing jumps in or out).
3. Open **•••**: **Views** (Pull requests, Artifacts, Memory, Skills, Connected tools, with
   counts, trouble in red or yellow as on the dock's pills, and their keys), **This chat**
   (Project settings…, and Stop / Mark done / End while they apply) and
   **Where it runs** (the machine, and the branch: an agent's own, or the coordinator's
   "plans and delegates · base sb/main"). Each row does what its pill or button does.
4. Stop from ••• in an agent reads "Stop", **Ctrl+.**; in the coordinator or a plain chat
   "Stop chat and its agents", **Ctrl+Shift+>**, and stops its agents too.
5. Hover **on `<machine>`** in a chat the server placed: "Started here: …" (long reasons
   wrap); in one that wasn't placed, no tip.
6. Keyboard: open •••, **↓** lights the first row, **↓/↑** move, **Enter** runs it, **Esc**
   closes. With a screen reader the composer's model chip reads "Model: …, reasoning effort: …".
7. Memory, Skills and Tools have no pill in the header: they're in •••, and by their keys.
   The plan is a ribbon above the composer, never in the header.

## 4b. The dock's views (no side panel)

Each view pill in the chat's header opens its view over the window; its key again closes it,
another view's key switches to that one, Esc or a click outside closes it (a file opened over
Memory or Skills closes first, leaving the view). A click on a view never reaches the pill or
chat under it.

- **Ctrl+Shift+B** (or the panel icon by the Switchboard name) hides the projects sidebar; the
  icon at the chat's top-left corner brings it back (with a dot while something needs you).
  It reopens hidden or shown as you left it, on the project that was open.
- **Pull requests** (its pill, or Ctrl+P): open a request. **Overview**, **Changes** (every file,
  the diff scrolls, and switching tabs keeps its place) and **Comments** (post one on the host, send
  one to the agent; the text survives switching tabs and closing). What a chat committed with no
  request is under the list, "On this chat's branch". The coordinator's are "Open pull requests" only.
- **Artifacts** (Ctrl+Shift+A): the project's artifacts on the left, the one you pick on the
  right (an unsaved edit keeps you on it; the full-window button hides the list). HTML artifacts
  and mermaid diagrams render in a sandbox with no network (`</>` shows the source). If a
  page tries to open a link you get its address and an **Open in browser** button. A page
  with `<meta name="switchboard-theme" content="app">` shows on the theme's background with
  its `--sb-*` colours; switch the Omarchy theme and it follows without reloading.
- **Memory** (Ctrl+Shift+M): the project's memory files. Search them (words; and meaning
  with an embedding model), read, edit (Ctrl+S), add a note, delete a note (MEMORY.md, the
  index, can't be deleted).
- **Memory search by meaning** (optional): serve an embedding model, e.g.
  `vllm serve Qwen/Qwen3-Embedding-0.6B --runner pooling --port 8001`, add it as a
  Self-hosted provider (`http://localhost:8001/v1`), then Settings → Models → Memory search →
  pick it → **Use**. Memory is embedded in the background ("N of M passages embedded").

## 4c. Skills

- **Run one:** in the composer type `/`: the project's skills open above it (filter by typing,
  ↑/↓, Tab or Enter to complete, Esc to close). Send `/bootstrap` in a project with a
  repository: the message shows a **skill /bootstrap** chip and the agent writes the bootstrap
  script (one bash block, a list of what it installs, what it verified, and an artifact).
  Paste it into Project settings → Image → Bootstrap script (or press **Ask the agent** there) and
  Rebuild. `/unknown text` is sent as an ordinary message.
- **Found by the agent:** ask in your own words ("write the script that installs the toolchain
  into the image"): the transcript shows a `switchboard_skill` call before the work.
- **Skills panel** (Ctrl+Shift+K): built-in skills are read-only, **Copy to project** makes an
  editable copy that replaces the built-in one (marked on both); create, edit, delete your own.
- **An agent saving a skill:** ask "save this as a skill called lint": an approval card shows the
  whole skill; nothing is saved until you press **Save skill**.

## 4d. Code review on the diff

Open an agent's chat, its pull request, and **Changes** (or its branch under the list).

1. Hover a line: a blue comment button appears next to its number. Click it, or press on a
   line number and drag over several, to open a comment box under the last line. With the
   diff focused, the keys work too: Up/Down move a line cursor, Shift+Up/Down select lines,
   Enter or C comments, N/P jump between comments, Esc clears.
2. Write (Markdown; the eye icon previews it). **Ctrl+Enter** adds it to your review,
   **Ctrl+Shift+Enter** sends just this comment now, **Esc** cancels (twice when it has text).
3. Drafts show as amber threads and gather in a bar at the bottom: "2 comments in your review",
   an optional overall message, **Send to agent** (Ctrl+Enter in the message) and **Discard**.
   They're kept on the server: close the panel or switch chats and they're still there.
4. After sending, the chat shows a **Code review** card; its file:line chips open Changes at
   that line. The agent amends, commits and answers each comment: the reply shows in the
   thread and as a "Replied on" row in the chat. Resolved threads fold to one line.
5. On a thread: **Reply** (goes to the agent, which answers there), **Resolve** / **Reopen**.
   When the agent changes the commented lines, the comment moves with its code, or lands in
   **Outdated comments** at the end of the file, with the code it was about.
6. In an agent's chat, the coordinator hears one line ("the user sent 2 review comments to your
   agent … on greet.py"), not the code.

## 5. Agents in parallel

Ask: *“Use two agents in parallel: one adds X, one adds Y, each with tests. Wait for both,
merge their branches, run the tests.”*

- Agents appear under the project in the sidebar with a title written from their task and
  their state: ● working, ◆ needs you, ◌ queued, ○ idle, ✓ done, ■ stopped, ✕ error. The
  project row counts working agents and ones that need you; › collapses a project.
- Finished agents move to **Archived** (collapsed; open it to search). Hover an agent for
  the archive / restore button; a new message to an archived agent brings it back.
- Click an agent to open its chat (breadcrumb back at the top). Each has its own container
  and branch.
- Their reports arrive in the main chat, which has no checkout of its own: it gives the merge
  and the test run to another agent (`sb/<id>` branches named in its task) and reports back.
  Once you're happy with the result, it accepts it: the project's base (`sb/main`) moves
  to it, and the next agents build on it.
- **Stop** (■ in the header, or Ctrl+Shift+.) halts the chat and all its agents.
- **An agent on another model**: with two or more models set up, ask *“Have a reviewer on
  Opus 5.5 check it”* (any name from Settings works: “fable 5.2”, “inkling mini”). The agent
  card reads “Agent · reviewer · OpenRouter · Claude Opus 5.5”. Without a model named,
  agents run on the model of the chat that started them. A name that fits several models
  (“opus” with two Opus models) or none makes the agent pick from the list it gets back.
  `swbctl models --resolve "opus 5.5"` shows what a name resolves to.

## 6. Push and pull requests

1. In a plain chat or an agent's chat (each has its own branch), type *“Push your branch and
   open a PR.”* The composer offers **Allow: push / open PR/MR**
   chips — click them to give that permission with this message (words alone never grant).
2. Expect a “Pushed sb/… to …” card and an “Opened pull request #N” card with links.
3. Without the chips, ask again: an **approval card** appears in the chat (and under **Needs you**: Ctrl+I, or from the
   Dashboard) showing the exact commit; **Approve** publishes exactly that commit.
4. Anything but the chat's own branch always asks first.
5. In the project's main chat, an agent does the push or PR on its branch. The chips on your
   message pass to the agents the main chat starts or messages for it, so the push happens
   without asking; without them, the approval card appears in the main chat's tree and the
   main chat hears the result too.

## 7. Model switching

Click the model chip (or Ctrl+K), pick another model. A “Switched model” line appears; the
next answer continues with the conversation's context.

**Fallback.** In the project's settings (Models), set *When rate-limited* to
another model. When the chat's provider asks it to wait a minute or more, or limits it three
times in two minutes, the chat shows “Rate limited: switched model A → B” and carries on with
the task on B (verified with a stand-in provider that always answers 429).

## 7c. Context and compaction

- The chat header shows the last answer's tokens per second ("58 tok/s"); hover it for the
  context panel: context used / the model's context size, where it goes, time to first token
  and compactions so far. Under them, the chat's age and its
  tokens by model. (Android: tap it.) After a server restart it reads "–" until the chat's next
  step, and the panel has the age and the tokens alone.
- Every model has a context size: what the endpoint reports, or yours (Settings → Models →
  the `ctx` chip). Unknown sizes default to 128k and show `ctx ?` / `128k?`.
- When the conversation nears the limit (context + room for the reply), the agent
  summarises it and carries on; the chat shows "Context compacted …", which expands to the
  summary. Changing a context size or a project's ask mode applies to running chats after
  their current turn, keeping the conversation.

## 8. Attachments

Ask the agent to create an image or video in the repo and attach it with its attach tool.
Images show inline (click for full size); videos play in place.

The other way: drag files onto the chat (it dims under a dashed "Drop to attach"), press the
paperclip in the composer, or paste an image or copied files with Ctrl+V. They line up above the
text as thumbnails and file cards, upload at once (a ring or bar shows progress) and show a
remove button on hover. Files over 20 MB, folders and empty files show in red and must be removed to send;
Enter while uploads run sends when they finish. Send with or without text: the message shows
its images as a grid (click for full size) and files as cards (click to open or save), also
after a restart. The agent finds them in `/work/.attachments/<id>/<name>` (outside the
repositories) and, on a model with vision, sees the images too. Messages that arrive
mid-turn or while it waits carry their files the same way.

## 7b. Ask mode

Project settings → Permissions → **Commands and edits** → **Ask me first**. From the next chat start,
every command and file edit the agent wants waits as a card in the chat (and under **Needs you**) with
the exact command or file: **Allow** or **Deny**. OpenCode sometimes asks twice for one
command (for example once because it touches files outside the project). Unanswered
requests are denied after 30 minutes, and when you stop the chat.

## 8a. Scheduled runs

Project settings (Ctrl+,) → **Scheduled runs**: a name, when (every day / weekdays / every
Monday at a time, every hour, or a cron line) and a task. **Run now** starts it at once. Each
run is an agent under the project's chat, titled with the schedule and time; it reports
back and is archived like any agent. `swbctl schedule add|list|run|rm` does the same.

## 8b. Another desktop (or, later, the phone)

Everything lives on the server; apps are clients. To use this machine's server from another
computer on your tailnet:

1. A server set up from the app is already on your tailnet. One started with `make start`
   needs, once: `tailscale serve --bg 7777`, then
   `make restart PUBLIC_URL=https://<machine>.<tailnet>.ts.net`.
2. On the other computer: first launch → **On a server → I already have one running** (or
   Settings → Server → **Change server**), enter the server's address, **Connect**. The app
   restarts on that server and shows the same projects and chats, and can manage it too.

## 8c. Machines

1. On the server, make sure other machines can reach it (a server set up from the app is):
   `tailscale serve --bg 7777` and the daemon started with
   `PUBLIC_URL=https://<server>.<tailnet>.ts.net`.
2. Settings → Machines → name it, optionally a label (`big`), its SSH address → **Set it up**.
   It installs what's missing there and joins the pool. (Or **Install it by hand**: a command
   and a machine token to paste there.)
3. Within seconds it shows up online in Settings → Machines with its CPUs and memory.
4. Turn **Runs chats** off on **This machine** and start a chat: the header says **on <machine>**, and the
   machine's load reads 1 of N. Commit something in that chat: its Pull requests list shows the branch.
5. Give a project **Runs on** = `big`: its chats only start on machines labelled `big`;
   with none online the chat says so.
6. **Remove** the machine while a chat runs there: it shows "removing when idle", takes no
   new chats, and disappears once its chats stop (its token stops working).

## 8b2. Talking to the coordinator while agents work

Ask the main chat for something that needs an agent or two. While they work, ask it "how's it
going?": it answers at once from their todo lists and latest steps. Then tell it something for
an agent ("tell the tester to also cover empty input"): it says it forwarded it, and the
agent's chat shows the message arriving mid-task and acted on.

## 8c2. Questions with choices

Ask a chat: "Before you start, ask me which database to use (PostgreSQL, SQLite or in-memory),
which extras I want (tests, load test, docs), and whether to delete the old table." It asks
with cards: click an option to answer one, tick several and **Send**, or **Yes/No**;
**Something else…** answers in your own words. The same cards appear under **Needs you**, and
an answered card keeps your choice highlighted.

## 8d. Disk space

1. Note `du -sh ~/.local/share/switchboard/threads`. Archive a chat that did some work and
   wait 10 minutes: its folder under `threads/` is gone (and on its machine); reopening it and
   sending a message starts it again from its branch.
2. Hover the archived chat → **×**, click again: it disappears with its agents; its branch
   is gone: `git show-ref` in the project's mirror.
3. Project settings → Danger zone → **Delete project…** → **Delete project**: `~/.local/share/switchboard/projects/<id>`
   and `docker images switchboard/p-<id>` are gone.

## 8e. Backups and restore

Use any S3-compatible storage: a bucket on R2 or B2, or MinIO on another machine.
[`disaster-recovery.md`](disaster-recovery.md) has the details.

1. Settings → **Backups** says "Backups are off". Nothing is uploaded yet.
2. **Set up backups** → fill in the storage → **Test connection** (expect "Connected") →
   **Continue**. A key `sbk1-…` appears once: copy it, tick **I've saved the key**, then
   **Turn on backups**. Within a minute, "Last backup just now" appears, and the backup is
   listed under Stored backups. Press **Verify** on it: expect "all N files check out".
3. **Change** the destination without the key: refused. With the key: saved, and every
   connected app shows "Backups now go to …".
4. Restore on a fresh data directory, as if the server were lost: stop the daemon, then run
   `swbctl restore -data /tmp/sb-restored` with the `SB_BACKUP_*` variables set. Start
   a daemon on it with its own runtime directory, so it never shares chat sockets with
   another server: `swbctl serve -data /tmp/sb-restored -addr 127.0.0.1:7790 -run /tmp/sbr`. The
   projects, chats, memory and artifacts are there, and chats are stopped. A message starts
   a chat again from its branch.
5. App restore: with an empty config (`XDG_CONFIG_HOME=$(mktemp -d)`), the first screen →
   **Restore from a backup** → this computer or a new server → storage and key → pick →
   watch it download, check and restart. The app then opens on the restored server.

## 9. Things that should never happen

- Agents can't see your Git tokens or API keys (`docker exec` into a chat container and
  look: there are none; each repository's upstream copy at `/sb/upstream/<repo>.git` is
  read-only).
- Containers can't reach your LAN or tailnet (`curl http://192.168.1.1` from a chat → refused).
- Agent markdown can't make the app load remote images or open non-web links.

## CLI equivalents

`./bin/swbctl help` — everything above from the terminal: `provider add`, `models --test`,
`project create --repo name=url --bootstrap-file f`, `chat new <project> --coordinator --wait
"task"`, `send <chat> --allow push,pr "push it"`, `inbox`, `approve`/`deny`, `chats`, `watch`,
`skills <project> [name]`, `skill save <project> <name> <file.md>`, `skill rm <project> <name>`
(`send <chat> "/bootstrap"` runs a skill from the terminal too).

## Pictures of the settings

The desktop app's opt-in tests save PNGs of Settings and Project settings, to look at a change in both
themes and at several sizes. They only read from the server (no save, build or delete). They are in the app's repo,
[Sh1d0w/switchboard](https://github.com/Sh1d0w/switchboard); run them from its checkout.

```sh
cd build/tests   # in the app's checkout, after its bin/test has built them
# every Settings section, and every Project settings section of a project, plus New project
SB_SETTINGS_SERVER=https://<server> SB_SHOTS=/tmp/shots ./switchboard_tests settingsShots
SB_SETTINGS_SERVER=https://<server> SB_SHOTS=/tmp/shots SB_SHOT_PROJECT=<name or id> ./switchboard_tests projectShots
# states a server rarely shows (made up, nothing sent): a failed build, secrets, a refused repository, …
SB_SHOTS=/tmp/shots SB_STATE_SHOTS=1 ./switchboard_tests settingsStateShots projectStateShots
```

`SB_SHOT_W` / `SB_SHOT_H` set the window (default 1280×860), `SB_SHOT_THEME` a folder with `theme/colors.toml` for
another theme (a light one, say), and `SB_SHOT_WAIT` how long to wait for the server's answers.
Run them with `QT_QPA_PLATFORM=offscreen` on a machine without a display.

A chat's timers (the header's chip, or at a narrow header ••• → Timers, its list, the transcript's lines) have a live check of their
own, which **cancels a timer**: run it only against a scratch server (its own `-data`, `-run`
and port, with a `docker` stub first on its `PATH` so its sweeps never reach your Docker). Give
it a chat with at least two timers, one due within a few minutes (insert rows into the
`timers` table of its `switchboard.db`); it waits for that one to fire, then cancels another
from the list, and saves `timers-live-*.png`:

```sh
SB_SETTINGS_SERVER=http://127.0.0.1:<port> SB_SHOTS=/tmp/shots SB_TIMER_CHAT=<chat id> ./switchboard_tests timersLiveShots
```
