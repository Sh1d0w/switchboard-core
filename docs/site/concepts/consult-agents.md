---
title: Consult agents
description: Typing @model in an agent's chat or a plain chat asks that model as a consult agent — and an agent can ask one for itself with request_consult. It works in the same container and workspace, reports back, and is then freed completely.
sidebar_position: 7.6
tags: [concepts, agents, models]
---

# Consult agents

Type `@` and pick a model in **an agent's chat or a plain chat**. The chat doesn't switch to that
model. Instead, Switchboard asks that model as a **consult agent**: a second agent for one piece
of work, alongside the chat. It works in the chat's own container and workspace, then reports back
to the chat that asked it, and then it is gone. Its chat stays as a read-only record.

*"The flaky test still fails, @Claude Opus 5.5 have a look"* in an agent's chat asks Opus while
the agent keeps its own model and keeps working. In the **coordinator** (the project's main
chat), `@` still names the model for an agent it starts
([Pick the exact model with @](../how-to/agent-model.md#pick-the-exact-model-with-)).

## What happens when you ask

1. **Your message goes to the chat as usual**, with a note from Switchboard: it asked a consult
   agent, and the chat should hand it over.
2. **The chat hands it over.** It calls `switchboard_hand_over` with a summary under eight
   headings: goal; constraints and non-goals; findings (file:line, verified or assumed); files read
   and changed; decisions and rejected options; open questions; remaining work; already verified,
   don't redo. An empty one says "none". When the user asked for a review or an investigation, it
   also names its target (the pull request, branch, diff or files) and what to look at. It then
   carries on with its own work; it doesn't wait.
   - If the chat doesn't hand over within 3 minutes, Switchboard starts the consult on its own
     record of the chat instead, and tells the chat. The same happens when its turn ends without a
     handover, its turn fails, or you stop it.
   - [The record](#what-the-record-holds) goes with a handover too.
3. **The consult works** in the same container, on the same `/work` and branch, with the same
   tools, memory, skills and network (one an agent asked for itself goes without the app map
   in its instructions: it answers that agent, not your questions about the app). Its first message holds your words, the handover and the
   record. You can open its chat, watch it, write to it, and answer its questions and approvals,
   as in any agent's chat.
4. **It reports** to the chat that asked it (`switchboard_report`). Switchboard adds the files it
   edited and the files its commands changed.
5. **It ends, and everything of it is freed:** its runner and every process it started (a job it
   left in the background too), its config and its files in the container. Its chat stays in the
   archive as a **read-only** record, and its artifacts move to the chat that asked it.
6. **The chat acts on the report** (it reviews the changes, keeps what's right and tests it), then
   acknowledges it with `switchboard_ack_consult` (adopted, partly or declined). Until it does,
   it can't report itself. At the end of each turn Switchboard reminds it, at most 3 times; after
   that, you see an error in its chat.

## What the record holds

Switchboard adds its own record of the asking chat to the consult's first message, so what the
chat found doesn't depend on its summary alone:

| Part | Kept |
|---|---|
| Your words | whole |
| The branch, and up to 8 artifacts | names and links |
| The chat's task, as given to it | 12,000 characters |
| What you and its coordinator told it | 12,000 characters, 3,000 a message |
| Its todos, each with its state | 8,000 characters, 300 a todo |
| The files it read and changed, its searches and commands, each once | 8,000 characters, 160 a call; no output |
| Its latest 12 steps | titles |
| Its last 10 messages, sent and received | 9,000 characters, 1,500 a message |

- **A part that doesn't fit keeps its start and its end**, and says how much was left out between.
- **A cleared context stays cleared:** nothing from before the chat's last `/clear` is in the
  record, not even its task or an artifact it hasn't touched since.
- **Who gets it:** a consult you ask with `@`, and the project's
  [planner](stage-agents.md#how-the-stages-are-used). A tester, a reviewer and a consult a chat
  asks for itself get a shorter one: the branch, 5 open todos, the artifacts, the latest steps
  and the recent conversation.

## Asking one yourself

A chat doesn't need you to ask one: outside the coordinator, an agent or a plain chat can start
a consult **for itself** with `switchboard_request_consult`, with instructions of its own — a
code reviewer on the `code-review` skill, a second pair of eyes on work in progress or finished.
The difference from your `@`:

- **No handover, no wait.** The consult starts at once, in the asking chat's container and
  workspace; its first message is the agent's instructions ("Agent … asked you to do this"), with
  the shorter [record](#what-the-record-holds) of the chat.
- **A model chain, not your pick:** the model the agent names, else the project's advisor when it
  can run agents, else the project's default agent model, else the asking chat's own model.
- **Capped:** at most 3 a turn and 2 at a time, per chat (the consults you `@` stay unlimited).
  Past that the call is refused with the cap and what to do instead.
- **No PR commenting:** one the agent asked for itself also has no `comment_pull_request` — its
  report carries the findings, and the asking chat decides what to post.
- **Its report lands before the asker's:** an agent asking chat's own `report` is refused while
  one it asked works (a plain chat has no report tool) — wait for the report (or end the turn: it
  wakes the chat), act on it, acknowledge it, then report.

With `stage`, the call starts one of the project's [stage agents](stage-agents.md) (planner, tester,
reviewer) instead: its model and instructions come from the project's settings, it has its own
limit of runs per task in place of the cap above, and the tester's and reviewer's report carries a
verdict.

Everything else is the same consult: same container and rights, same `git` wrapper, no agent
slot, freed completely once it reports.

## Same workspace, uncommitted changes

The consult's changes are in the same checkout as the chat's, as soon as it makes them, so the
chat keeps them and continues from them. The consult **never stages or commits** in the
workspace. There its `git` lets through only what reads (`status`, `diff`, `log`, `show`,
`blame`, listing branches and tags, `fsck`, `submodule status`, reading a setting), a `fetch` —
remote-tracking refs (`refs/remotes/*`) only, so a pull request's head branch can be fetched and
diffed without checking it out — and `apply` to the work tree; anything else is refused: staging,
committing, stashing, resetting, switching branches, rewriting history, pushing, pulling and
changing settings. An alias is judged by what it runs, wherever it's defined; a shell alias (`!…`), one
with quotes in it, or a word that is neither a git command nor an alias is refused. A repository
outside the workspace (a test's temporary one, a clone in `/tmp`) is the consult's own to init,
clone, commit and push in, though it can't push into the workspace's repository or its
`origin` (the mirror the chat publishes to) from there, or init or clone into the workspace. For those, and for the reading commands' writing forms, its
`git` knows each option exactly: an abbreviated option (`--bran` for `--branch`) or one it
doesn't parse is refused, so spell options out in full. Anywhere, it refuses what has git run
programs or other repositories for it: `for-each-repo`, `submodule foreach`, `bisect run`,
`filter-branch`, `rebase -x` (in its own repositories too), a program named in an option
(`--upload-pack`, `--exec`) or in a setting given for the command (`-c`, `--config-env` or
`GIT_CONFIG_*`: `core.fsmonitor`, `core.sshCommand`, a pager, editor, textconv or credential
helper, an include); run the program yourself instead. An editor, pager or credential helper
that does nothing passes (empty, `true`, `false`, `:` or `cat`: `-c core.editor=true`,
`-c core.pager=cat`). `core.hooksPath` can't be set by a consult, in any form (`/dev/null`
too): its hooks stay as they are, since a hooks path given for a command reaches every git it
starts and would turn off the workspace's guard. A file in the git directory of the
workspace's repositories or their mirrors (a `.git`, or a `.bare` with worktrees) named from
elsewhere (`config -f`, `GIT_CONFIG`, `read-tree --index-output`, `--object-dir`, an output
file there) counts as the workspace. Pushing to the mirror the chat publishes to (`/sb/repos`)
is refused, and so is fetching into it (cloning from it, fetching from it, reading it: all fine) —
it is the chat's to publish to. Behind that, the consult's git refuses
any change to a branch, tag or other ref of the workspace's repositories — a fetch's
remote-tracking refs excepted (a fetch writes no notes ref either) — and any push into them, even
from a program that runs the real git. The chat that asked it
commits the changes with its own work. The consult has no branch of its own: deleting its chat
leaves the chat's branch alone.

Both may write at the same time. Each `git` command that may write takes a lock on the
repository, so two commands never collide (the lock goes when the command ends, even if it
leaves a background job, such as a hook's). Each agent is told to re-read a file before changing
it.

The chat's verify check (it must run something after its last change before it reports) takes
the consult's edits as a change of its own work. The consult's own test runs don't count for the
chat: they ran before the chat looked at the change.

## The device, browser and Docker it shares

A consult uses the asking chat's own Android device, browser and Docker, when the project has them
on: there is one of each per container, never a second one for the consult. A stage agent does the
same; the [advisor](advisor.md) gets none of them.

- **Start, use and stop** work from either side (`switchboard_device_start`,
  `switchboard_browser_start` and their `status` and `stop`; `adb`, `127.0.0.1:9222` and `docker`
  in the shell). Starting one that runs answers with the running one.
- **They belong to the asking chat:** its Resources list shows them, and their data is that chat's.
  A consult can't wipe the data or start fresh, and a start that would make the device afresh
  (another Android version or shape, or a system image that moved) is refused: it asks that chat to.
- **Everyone hears of a stop:** when one agent, you or a failure stops the device or browser, the
  others that share it are told.
- **A working consult counts as use:** the idle rules wait for its turn as for the chat's own. When
  it ends, a device or browser that still runs stays up, and the asking chat is told once.

## What a consult can't do

- Start agents, set timers, open, update or merge pull requests, push, accept or mark anything
  done, or change automations. One an agent asked for itself
  also has no pull-request comments (above).
- Wipe or start afresh the device or browser it shares (above).
- Commit or move the checkout (above).
- Take messages once it has ended: its chat is read-only, and it can't be unarchived.

## Levels and limits

- **Three levels at most:** coordinator, agent, consult.
  - A plain chat's consult is the second level, so you can ask another consult from that
    consult's chat.
  - A consult of an agent's chat is the third level, and `@` in its chat is refused.
- **No limit on how many at once.** A consult doesn't count toward the project's agent limit.
  It shares the container's memory (8 GB) with the chat and its other consults, though. A new
  one is refused while under 1.5 GiB of it is free. A consult's own harness takes about 0.35 GB.
- **No time limit.** A consult runs until it reports or you end it. One that sits idle for 15
  minutes without reporting, with no message waiting for it and no question to you, ends by
  itself (the chat that asked it hears why). Until then it keeps the chat's container running.
- **The chat's own model** after `@` is only named, and nothing is asked.

## Ending one yourself

**End** in the consult's chat (or **Stop**) ends it at once, freed as above. From a terminal,
`swbctl end-consult <chat-id>` does the same. The chat that asked it hears that it ended, with
what it changed. A consult also ends when:

- the chat that asked it is marked done (its consults end once nothing refuses it; that chat isn't told);
- you Stop the chat that asked it along with what it started (a plain chat's Stop does): its consults end as cancelled, and that chat isn't told;
- its container is stopped or killed;
- its turn fails;
- its runner stops, or stops calling in for 2 minutes;
- it sits idle for 15 minutes without reporting (not while a consult it asked itself works, or that one's report waits for it).

In each case the chat hears why, with the files the consult had changed so far. When the
container died under it, no runner was left to clean up: its files go when the container next
starts. The Switchboard server restarting doesn't end a consult. It carries on and reports; one
on another machine waits for the machine's report, even when the chat that asked it isn't running
here. A chat that's archived keeps its container while its consults work in it.

Archiving the chat that asked it doesn't end its consults: they work on and report to it. End
them first if you want them gone.

**"Not confirmed."** When the chat's runner doesn't confirm in 15 seconds that it stopped the
consult (on another machine, or a runner that doesn't answer), the consult still ends, and its
card and chat say Switchboard couldn't confirm yet that everything of it stopped. Switchboard
keeps trying: on this server it stops the consult's processes itself; on a machine it asks
again when the machine is back. A line in the consult's chat says when it's confirmed. A
consult's runner that finds its consult gone (the server answers it 410 Gone) exits by itself,
with everything it started.

## On other machines

A chat on another machine runs its consults there, in its container. The machine must be online
when you ask. If the machine goes quiet, its consults wait for it; one offline for 10 minutes
ends them (not confirmed until the machine is back).

## Related

- [Projects and agents](projects-and-agents.md)
- [Pick the exact model with @](../how-to/agent-model.md#pick-the-exact-model-with-)
- [Access decisions](access-decisions.md#consult-agents)
- [Events](../reference/events.md): `consult`, `consult_changes`, `consult_freed`
