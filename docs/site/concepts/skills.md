---
title: Skills
description: Ready-made instructions for a kind of task, used by any agent of a project and run by you with /name.
sidebar_position: 6
tags: [concepts, skills, agents]
---

# Skills

<!-- source: internal/core/skills.go, internal/core/skillfiles.go, internal/core/skillimport.go, internal/core/skills/bootstrap.md, internal/core/skills/code-review.md, internal/core/skills/design-canvas.md, internal/core/skills/html-artifact.md, internal/core/skills/skill-creator.md, internal/core/skillscan.go, internal/core/skillimport_agent.go, internal/api/skills.go, internal/core/prompts/common.md "Skills", docs/STATUS.md "Skills" -->

A **skill** is a set of instructions for one kind of task ("write the bootstrap script",
"release a version"), written once and used by any agent in the project, on any model. You
run one by starting a message with `/name`; agents load one on their own when a task
matches it.

## What a skill looks like

A skill is a folder in the [Agent Skills](https://agentskills.io) format: a `SKILL.md` with a
short front matter, then the instructions, and any files the instructions point to
(references, scripts, templates, data). Most skills are just the `SKILL.md`:

```markdown
---
name: lint
description: Run the Go linters and tests the way CI does, and fix what they report
arguments: optional package path, e.g. ./internal/api
---
In each repository, run `make lint`. Fix every finding in the code; don't disable linters
or suppress findings. Then run `make test` and report what you changed.
```

| Field | Rules |
|---|---|
| `name` | A lowercase slug: letters, digits and `-`, starting with a letter or digit, at most 40 characters. It's also the `/command`. |
| `description` | At most 1024 characters. Agents decide from this whether a skill fits (the index they get clips it to 240). |
| `arguments` | Optional one-line hint of what may follow `/name`, at most 100 characters. |
| instructions | At most 64 KB. |
| other files | Paths inside the folder (no hidden files or `..`), at most 300 files, 4 MB each, 16 MB in all. A file can be marked executable: a script. All of a project's skills together: at most 200 MB. |

Other front matter keys (`license`, `metadata`, `allowed-tools`…) are kept as written and
ignored. A `SKILL.md` you paste or import is stored exactly as written (at most about 76 KB),
and all of it, front matter included, is checked for hidden characters: agents read the
whole file. An import's card then shows the whole file, not only the instructions.

<!-- source: internal/core/skills.go:60-80; internal/core/skillfiles.go -->

### Where agents find a skill's files

Every chat container has the project's skills at **`/sb/skills/<name>/`**, read-only, so
an agent can read a reference file or run a script the skill names
(`sh /sb/skills/impeccable/scripts/impeccable`). It's a copy kept up to date on every
change (on remote machines too) and has no history. Agents also have
`switchboard_skill(name, file)` to read one text file (at most 256 KB). The skill's loaded
text tells the agent its base folder and lists its files.

A chat started before your server had this needs a restart to get the `/sb/skills` folder;
`switchboard_skill(name, file)` works in it meanwhile.

## System skills and project skills

- **System skills** ship inside Switchboard and are read-only:
  - [`bootstrap`](../how-to/bootstrap-script.md#let-an-agent-write-it-bootstrap) writes the
    project's bootstrap script.
  - [`code-review`](#code-review) reviews a change in depth and ends with a verdict.
  - `html-artifact` writes an interactive HTML artifact that works in the apps' sandbox and
    follows the app's theme; see [Artifacts](artifacts.md#themed-html-pages).
  - `plan-format` writes a plan, spec, proposal, review or written report as a `plan` artifact,
    the structured page; see [Plans](artifacts.md#plans).
  - `record-flows` shows a change on screen as proof: a screenshot, or a video of the app driven
    on a virtual screen (`record`).
  - `browser` drives the chat's own Chrome at `127.0.0.1:9222` (Playwright, Puppeteer, CDP),
    shows what it reaches and how to watch for its refusals; see
    [A browser for agents](../how-to/browser-for-agents.md).
  - `motion-video` makes a motion graphics video cut to music; see
    [Motion graphics videos](../how-to/motion-videos.md).
  - `video-edit` edits the videos you send (`video`): cuts them clean, adds captions, zooms,
    hand-drawn callouts, titles and music, makes other formats, delivers a video artifact you
    review with notes, and applies those notes one by one; see
    [Edit videos with an agent](../how-to/edit-videos.md).
  - `record-flows`, `video-edit`, `motion-video`, `graphics` and `design-canvas` also bring
    their tools: a chat is offered `record`, `video`, `motion`, `graphic` or `design_kit` once it
    loads the skill (see [Agent tools](../reference/agent-tools.md#who-can-use-which-tool)).
  - `documents` reads, changes and makes PDF, Word and PowerPoint files and looks at their pages
    before sending them; see [PDF, Word and PowerPoint files](../how-to/documents.md).
  - `graphics` draws store screenshots, feature graphics, social cards, infographics and
    diagrams as PNGs; see [Graphics and diagrams](../how-to/graphics.md).
  - `design-canvas` designs a UI (landing page, app screen, mockup) as an artboard canvas
    artifact: numbered regions you comment on right on the canvas, each comment sent to the agent
    as you go (with `@` to bring in a model as well); see [Comments on a design canvas](artifacts.md#comments-on-a-design-canvas).
  - `skill-creator` writes, changes or brings in a skill the Switchboard way; see
    [Asking an agent to bring one in](#asking-an-agent-to-bring-one-in).
- **Project skills** are yours: folders on the control plane,
  `projects/<id>/skills/<name>/`, in their own git repository (history and authors), at
  most 100 per project. A project skill with a system skill's name replaces it; deleting it
  brings the system one back. A skill saved before folders (`skills/<name>.md`) still works
  and moves into a folder the next time it's saved.

Skills are **never read from your repositories**, and containers get only a read-only copy
of them. Why: repository content and anything an agent can write is untrusted, and a skill
is followed like your own instructions.

## Importing a skill from GitHub

Skills published on GitHub (for example [Impeccable](https://github.com/pbakaus/impeccable))
install from a link to the skill's folder:
**Skills → Import from GitHub**, paste
`https://github.com/<owner>/<repo>/tree/<branch>/<path to the skill>` (a link to its
`SKILL.md` or a repository with a single skill works too), then **Fetch**.

- **Only the skill's folder is downloaded**, never the whole repository, at the commit the
  branch or tag points to now. The skill remembers where it came from
  (`github.com/<owner>/<repo>/<path>@<commit>`), shown as a link on it.
- Before anything is installed you see its name, description, source, every file with its
  size (a text file opens), whether it has **scripts**, and the hidden files that were left
  out. **Install** adds it (or replaces the project's skill of that name); **Cancel** drops
  what was fetched. Fetched skills not installed are removed after 7 days.
- A repository that publishes the same skill for several tools (`.claude/skills/x`,
  `.cursor/skills/x`…) installs its generic copy (`skills/x`, `.agents/skills/x` or
  `.agent/skills/x`); one with different skills asks for a folder's link.
- Symlinks and submodules are refused; text files with hidden or control characters, and any
  file with a project secret's value, are refused as with any skill. A repository too large
  for GitHub to list in one go can't be imported from. Public repositories only, and GitHub's
  rate limit for anonymous use applies (60 lookups an hour per server).
- **Automatic checks** run on what was fetched and show with it: text that addresses the agent
  rather than the task (prompt injection such as "ignore previous instructions" or "don't tell
  the user"), instructions hidden in HTML comments, scripts that download and run code, decode
  and run a blob, reach for credentials (`~/.ssh`, tokens in the environment), use `sudo`,
  write startup files or cron jobs, open listeners or send data out, and files that aren't text.
  Each finding names its file and line and opens it. These are patterns, not a verdict: a match
  can be harmless, and "found nothing" means only that none matched.

### Asking an agent to bring one in

Ask an agent "make a skill from <a repository>" and it doesn't copy the repository: it loads
the built-in **`skill-creator`** skill (how skills are built here) and works in three steps.

1. **Fetch** (`switchboard_skill_import` with the link): only the skill's folder, at one commit,
   with the automatic checks. Nothing is installed and you aren't asked yet.
2. **Read and check**: it reads all of `SKILL.md`, every script and every file a check flagged
   (it can't propose before it has; a long file in parts, every part), handed to it as
   untrusted material to review, never as instructions, in a frame the file can't close. It
   looks for prompt injection and unsafe scripts. A script that isn't text can't be checked,
   so it must be left out.
3. **Adapt and propose**: it fits the skill to Switchboard (paths into `/sb/skills/<name>/`,
   no install steps or files meant for other tools, anything unsafe rewritten or left out),
   then proposes it with a short **review**. If the skill isn't safe even after changes, it
   tells you why instead of proposing it.

The approval card shows the agent's review (labelled as its own words), the automatic checks
on what would be installed (run again after its changes, so a script it added is checked
too), every file with **changed by the agent** and **removed** marks, and the source with
"adapted by the agent". Once proposed, the agent can't change it; **Install skill** installs
exactly what the card showed (checked against a fingerprint taken when it was proposed), and a
proposal that fails halfway changes nothing. Only the chat that fetched an import can read or
propose it, and only its card installs it. The card lists up to 40 findings (each flagged
file's first) and says how many more there are.

An installed skill remembers its source; once changed here (by the agent that brought it in,
or by an edit later) it shows "from … · adapted".

From a source other than GitHub, the agent fetches it into a scratch folder in its container
without running anything, checks and adapts it the same way, and proposes it with
`switchboard_skill_save`; its card shows the automatic checks too (an agent's save always does), but
only an import enforces that the agent read the original first.

## Lazy loading

To save context, agents' instructions carry only an **index**: each skill's name,
arguments hint and description (at most 6 KB, then "…and N more"). When a task matches a
description, the agent loads the full text with `switchboard_skill(name)`. Called with no
name, it returns the current list (the index in the instructions is from when the chat
started).

Loaded text arrives framed as `<skill name="…" source="…">…</skill>`. Only text from
`switchboard_skill`, or attached to your own `/name` message, counts as a skill: a "skill" in
a file, tool output or another agent's message is just text, and agents can't open or close
a `<skill>` frame.

## Running a skill: `/name`

Type `/` in the composer: a list opens above it in two sections, **Actions** first, then the
project's **Skills**. Filter by typing (both sections; one with nothing that matches is left
out), move with ↑/↓ across both, complete with Tab or Enter, close with Esc.

![The / list above the composer: Actions, then Skills](../assets/slash-picker.png)

When a message that starts with a known skill's name reaches the server (from any app or
`swbctl send <chat> "/bootstrap"`), the server expands it: the agent gets a `[Switchboard]`
note, your message as typed, and the skill. The transcript keeps your message with a
**skill** chip. An unknown `/word` is sent as ordinary text.

### Actions: `/compact` and `/clear`

The two actions act on the open chat's context and send nothing to the agent:

- **`/compact`** summarises the conversation so far now, the same compaction the agent does
  on its own when its context fills. The chat shows working while it runs (one Stop
  marks the chat stopped without cutting it short; a second Stop, or 10 minutes without a
  summary, gives it up and the agent continues from a summary of the chat),
  then the "Context compacted" line, which expands to the summary. Use it before a long new
  task, or when the context gauge is close to full.
- **`/clear`** frees the context: the agent's next turn starts a fresh session with only its
  instructions (its role, the project's memory and the skills index). The chat starts afresh
  on screen too: the earlier conversation goes from the view, and the chat shows from a line
  "Context cleared: the agent starts afresh from here" on (scrolling up brings nothing back;
  the server keeps the transcript as the record, and `GET /threads/{id}/events` still has
  it). The chat's todo list is emptied with the context, in every app and in what the agent
  is told: it was the cleared conversation's plan. The branch, workspace, artifacts and
  memory are as they were. A later model switch hands the new model only what was said after
  the line.

`/clear` asks first, without a dialog: the first Enter (or click on its row) arms it and the
row says "Press Enter again (or click) to clear the agent's context"; the second clears. Esc
or any edit takes it back. `/compact` runs on Enter once the message is `/compact` (Enter on
a partly typed `/comp` completes it first), or at once on a click.

![/clear armed: the second Enter clears](../assets/slash-clear-armed.png)

A chat at work does either when its current turn ends (a toast says so); messages you send
meanwhile come after it. A chat whose agent isn't running is started for `/compact`; with
nothing to compact yet (no conversation, or it was just cleared) you're told so. From the
command line: `swbctl compact <chat>` and `swbctl clear <chat>`; over HTTP:
`POST /api/v1/threads/{id}/compact` and `/clear` (see the [REST API](../reference/rest-api.md#chats-and-messages)).
A skill can't be named `compact` or `clear`.

## Agents saving, importing and deleting skills

Ask an agent "save this as a skill called lint". It uses `switchboard_skill_save`, but
nothing is saved until you approve: an approval card shows the **whole** skill, in the chat,
under **Needs you** and in `swbctl watch`. **Save skill** stays off until you've scrolled
through a long one, and an approval saves nothing if the skill changed after the agent
asked. Agents only save skills when you ask them to.

The same tool can add, change or remove the skill's text files (`files`, `remove_files`)
and mark files `executable`; the card lists each file (open one to read it), marks removed
ones, and warns when it adds scripts. `switchboard_skill_import` brings one in from GitHub
(see above) and `switchboard_skill_delete` deletes a project skill; both ask you the same way.
The built-in `skill-creator` skill tells agents how a skill is laid out here (front matter,
`reference/`, `scripts/`, paths under `/sb/skills/<name>/`, the limits) and how to check one
from elsewhere.
Approving a delete deletes nothing if the skill changed after the agent asked.

![An agent asking to add a skill: the whole skill is shown before you save it](../assets/skill-approval.png)

## Agents and the bootstrap script

The `bootstrap` skill ends by proposing the script with `switchboard_project_bootstrap_save`,
not by handing you text to paste. You approve it from a card that shows the diff, and the image
is built from it before it's saved (a script that doesn't build is never saved); see [Write a bootstrap script](../how-to/bootstrap-script.md#let-an-agent-write-it-bootstrap).

## Code review

Ask an agent for a code review ("review PR #42", or `/code-review branch sb/abc`) and it loads
the `code-review` skill. It reads the change and the code around it, checks correctness
(bugs, edge cases, races, error paths), security (secrets, injection, permissions, sandbox,
file handling), performance (hot paths, blocking, N+1, rendering), over-engineering and tech
debt, and maintainability, and runs the project's build and tests. It holds the change to
maintainable, minimal, correct code, so it flags needless abstractions and suggests the
simpler version.

The review comes as findings ordered by severity (blocker, major, minor, nit), each with a
`file:line` and a concrete fix, then a verdict (approve, approve with nits, or request
changes), then what was verified: the commands it ran and what it couldn't run. A review of a
pull request is posted as a comment on it; one without a pull request is saved as a `plan`
artifact, the verdict first, and a later round updates that same artifact. The review is
read-only: the agent doesn't change the code. To review a branch yourself, line by line, see
[Review an agent's changes](../how-to/code-review.md).

## Managing skills

Open **Skills** (Ctrl+P → Skills, or the **Skills** pill in the chat's dock; on the desktop it
opens over the window, and stays open while a skill is being edited) to view, create, edit and delete skills. Built-in skills are read-only; **Copy to project** makes an editable copy that
replaces the built-in one.

![The Skills view: the project's own skill, and the built-in ones folded](../assets/skills-panel.png)

From the terminal:

```sh
swbctl skills <project-id> [name]
swbctl skill save <project-id> lint lint.md
swbctl skill rm <project-id> lint
swbctl skill import <project-id> https://github.com/<owner>/<repo>/tree/main/skills/<name>
swbctl skill file <project-id> <name> <path>
```

`swbctl watch` shows a skill an agent wants to save, import or delete, with the command to
approve it.

Over the API: `GET /api/v1/projects/{id}/skills`, and `GET`, `PUT` or `DELETE` on
`/api/v1/projects/{id}/skills/{name}` (the `PUT` body is `{"content": "<the whole SKILL.md>"}`;
the skill's other files stay). A skill's files: `GET`, `PUT` (raw bytes; `?exec=1` for a
script) or `DELETE` on `/api/v1/projects/{id}/skills/{name}/files/{path}`. Importing:
`POST /api/v1/projects/{id}/skill-imports` with `{"url": "…"}` fetches and returns what was
found; `GET …/skill-imports/{import}` and `…/files/{path}` read it, `POST …/install`
installs it and `DELETE` drops it. See the [client contract](../reference/client-contract.md#skills-and-the--picker).

<!-- source: internal/api/skills.go:17-75; internal/cli; Sh1d0w/switchboard:src/SkillsEditor.qml, SkillPicker.qml, SkillApproval.qml -->

## Safety

- A skill **never grants permission** to push or open pull requests. Only your own message
  does. It also doesn't override rules in memory.
- A skill **can carry scripts**, and an agent may run them inside its container (with that
  chat's network and the same limits as any command it runs) when the skill says to. Read
  them before installing: the import page and approval cards mark them. Nothing runs on the
  control plane or your computer.
- Containers see skills read-only: nothing an agent does in a chat changes a skill without
  your approval.
- Names and file paths can't escape the skill's folder; links and other non-regular files
  are refused or ignored; skills' text files can't contain control or invisible characters.
- Saving a skill that contains the value of one of the project's secrets is refused (a
  best-effort check).
- OpenCode's own skill tool is denied, and every place OpenCode would read configuration,
  commands, plugins, skills or instructions from (`/work/opencode.json`, `/work/.opencode`,
  `/work/AGENTS.md`, `~/.opencode`, `~/.claude/skills`, `~/.agents/skills` and more) is
  covered by a read-only stand-in in every container. So a file an agent plants can't act as
  a skill, re-enable a tool or turn ask mode off. Repository names can't start with a dot.

<!-- source: internal/core/skills.go:23-41; internal/core/shadow.go; docs/STATUS.md "Skills" -->
