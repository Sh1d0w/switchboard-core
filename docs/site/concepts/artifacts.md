---
title: Artifacts
description: Versioned documents agents and you both edit, such as plans, specs, reports, diagrams and small HTML pages.
sidebar_position: 7
tags: [concepts, artifacts]
---

# Artifacts

An **artifact** is a document an agent writes for you to read and edit: a plan, a spec, a
report, a mermaid diagram, a small HTML page, a code sketch. Agents use one whenever they
produce something longer than a chat reply, so your chat stays short and the document stays
editable.

Artifacts belong to the project, live on the control plane, and are shared by every chat in
the project. Agents only ever see their own project's artifacts.

<!-- source: internal/core/prompts/common.md "Artifacts"; internal/core/artifacts.go:12-15 -->

## Kinds

| Kind | Shown as |
|---|---|
| `markdown` | Formatted text: reports, specs, reviews, implementation notes, letters |
| `plan` | A short page you decide from: in short, answers to pick, one picture, changes, risks, proof ([Plans](#plans)) |
| `mermaid` | A rendered diagram |
| `html` | A rendered page, in a sandbox with no network |
| `code` | Source code |
| `video` | A video an agent edited, with a card in the chat and its own viewer where you send review notes ([Edit videos with an agent](../how-to/edit-videos.md)) |

<!-- source: internal/core/tools.go (artifact_create enum); internal/core/video.go -->

A `video` is written only by an agent's `switchboard_video deliver`: neither you nor an agent can
create or edit one as a page (the app gets `409` "a video is changed with switchboard_video
deliver"). Its content is a small manifest naming its files; only the newest version keeps its
full-quality file, and every version keeps its preview copy, poster and captions.

One version's content can be at most 2 MB.

<!-- source: internal/store/artifacts.go:33-34 -->

## One document, one copy

Agents make every document for you with Switchboard's templates: a plan you decide from is a
`plan` (the short page below), a page with charts or interaction is `html`, a UI design is a
design canvas, and a document to read (a report, a spec, a review of work that has no pull
request, notes for a builder, a letter) is `markdown`. Their chat replies, reports and pull
request text stay Markdown as before.

The artifact is the copy you read, so it's the one they change: every later edit goes to the
same artifact as a new version. They don't also keep the document as a file such as `PLAN.md`,
or as a second artifact in another format, so the page you look at never falls behind a copy
you don't see. When an agent builds an artifact from a file in its workspace (a long page, a
design canvas), Switchboard tells it, with the result, that you see the artifact and not the
file, and that a later change reaches you only through an update of that artifact. Files that belong in a repository
(a README, `docs/`) are code and follow the repository's conventions.

<!-- source: internal/core/prompts/common.md "Artifacts"; internal/core/tools.go (artifact_create, artifact_update); runner/mcp.ts (fromFile); internal/core/skills/plan-format.md; internal/core/skills/code-review.md -->

## Versions and conflicts

Every change makes a new version, and you can step through versions in the large view (‹ ›).
Agents and you edit the same artifact safely:

- An update must name the version it was based on (`base_version`).
- If someone changed the artifact since, the update is **rejected as stale**. The agent reads
  it again and merges, so it never overwrites your edits.

The same rule applies to your edits in the app (`PUT /api/v1/artifacts/{id}` with
`base_version`).

<!-- source: internal/core/tools.go:58-59; internal/api/api.go:550-564 -->

## In the chat

When an agent creates or updates an artifact, a card appears in the chat with the title,
kind and version; **Open** shows it in the large view over the window. Agents refer to
artifacts as links, `[Title](artifact:<id>)`, which open it. Such a link opens only an
artifact of the project you're in.

You refer to one the same way: type `#` in the message box and a list of the project's
artifacts opens, newest first; type a few words of the title to narrow it, and Enter (or a
click) puts its link in your message. Backspace removes a link whole, and in the sent message
it shows as a chip with the artifact's icon and title; a click on it opens the artifact. The agent gets your message with a note naming the
artifacts it links, and reads them before it acts (`#` followed by digits alone, such as `#123`,
is an issue's number and never opens the list; so is anything that matches no title).

<!-- source: internal/core/artifacts.go artifactRefNote; Sh1d0w/switchboard:src/ArtifactPicker.qml; switchboard-android app/src/main/java/app/switchboard/chat/ArtifactRefPicker.kt -->

![The Artifacts view: the project's artifacts on the left, none picked yet](../assets/artifacts-panel.png)

## The Artifacts view

A title is plain text on one line. For a page or a design canvas (kind `html`) agents often
write the title as the page's `<title>` has it, with entities (`mobile &amp; desktop`): the
server stores it decoded (`mobile & desktop`).

<!-- source: internal/store/artifacttitle.go ArtifactTitle -->

**Artifacts** (Ctrl+P → Artifacts, or the **Artifacts** pill in the chat's dock, which shows how
many the project has) opens over the window in two columns: the project's artifacts on the
left (newest first, with a title filter once there are more than six, and the search button
for the browser), the one you pick on the right, in a column wide enough to read tables and
code. A link or card in the chat opens the same view on that artifact. Picking another row
(or another artifact in the browser) waits while an edit is unsaved or a canvas comment unsent; the
full-window button hides the list.

- Edit it with the pencil, and save with Ctrl+S.
- Esc, a click outside or the close button (×) close the view and the artifact with it —
  never while an edit is unsaved. Esc works with an HTML page focused too, unless the page uses
  Esc itself (a page's own dialog closes first). Deleting the artifact shown leaves the view on the list. A long artifact scrolls, with its scroll bar in sight.
- **Delete** (the trash button) asks once more ("Delete for good"); the second click deletes
  it with all its versions. To delete several, use the browser below, or ask the coordinator.
- HTML artifacts and mermaid diagrams render in a sandbox **with no network**; `</>` shows
  the source. If a page tries to open a link, you get its address and an **Open in browser**
  button. Why: an agent-written page must not be able to send your data anywhere or load
  remote content behind your back.
- A page shows only once it is drawn as it will look: until then you see the page's own
  background, and the page fades in. A large design canvas is drawn while it is still being
  read, so its artboards used to flash raw and at full size before the canvas fitted them; now
  they stay hidden until the canvas has framed and fitted them (at most a few seconds, if its
  script never gets there). A page whose load doesn't end shows after a few seconds (3.5 s on
  the desktop) with whatever it has drawn; a page busy in a script before it has drawn anything
  stays covered until it draws (the view would still show the page before it), with "The page
  is still loading" and **Reload** on it after those few seconds. Coming back to the window (another workspace or
  monitor, a minimised window) shows the page's background until the page has drawn again,
  also when a new page loaded while the window was away, and the page keeps the keyboard if it
  had it. If the page's renderer stops (it crashed or was killed), the page's background shows
  "The page stopped working" with **Reload**.

<!-- source: Sh1d0w/switchboard:src/ArtifactPanel.qml (remove, dismissRequested); Sh1d0w/switchboard:src/ArtifactViewer.qml; Sh1d0w/switchboard:src/Main.qml (artifactViewer); Sh1d0w/switchboard:src/previewsandbox.cpp; docs/TESTING.md 4b -->

### Download

**Download** saves the version shown as one file. On the desktop the arrow-down button in the
artifact's header opens a menu with each format the artifact saves as, then **Save as…**:

- A format saves straight to your Downloads folder under the artifact's title, as a new file
  ("Checkout redesign (2).html" when the name is taken: nothing is replaced). A note at the
  bottom says where it went, with **Show in folder**.
- **Save as…** opens a save dialog in your Downloads folder with the name proposed; a name
  typed without an extension gets the chosen file type's (typing "plan" saves plan.html, and
  the dialog asks before replacing one).

On Android, Copy, one **Download as …** item per format, and Delete are in the top bar's ⋮ menu;
the system's file picker opens (in Downloads where the picker allows it). If Android closes the
app while the picker is open, the page, Markdown or source is still saved when you come back,
from the version you picked; a diagram's picture needs the diagram open, so it says "Not saved:
the diagram isn't open" then (save it again from the diagram). A failed save leaves no empty
file behind (a file you chose to replace is kept) and says "Not saved".

| Kind | Saves as | Also |
|---|---|---|
| HTML page, design canvas | the page (`.html`), with the sandbox's policy in it | |
| Plan | the page you see (`.html`) | its Markdown (`.md`) |
| Markdown | `.md` | |
| Mermaid diagram | a standalone picture (`.svg`): drawn again with plain text labels, its size set, on the page's background | its source (`.mmd`) |
| Code | the title's own extension when it is source or text (`seed.py`), else `.txt` (`evil.html` saves as `evil.html.txt`) | |

An older version saves as "Title v2" (before the extension: `seed v2.py`). Characters that a
file system doesn't allow in a name (`/ \ : * ? " < > |`, control characters) and odd spaces
(no-break, zero-width…) become spaces; the invisible marks that turn a text's direction around
are dropped (they can make `gnp.exe` read as `exe.png`); a name is at most 200 bytes before the
extension, cut between characters; Windows' device names (`CON`, `NUL`, `COM1`…) get a `_`,
whatever follows a dot.

Why one file and no zip: an artifact can load nothing from outside itself (the sandbox above),
so its styles, scripts, fonts and pictures are all inside it already. A saved HTML artifact
carries the sandbox's policy (a `Content-Security-Policy` tag first in the page): opened in a
browser it runs its own scripts but loads nothing and can't connect anywhere (what a file can't
prevent is in [Access decisions](access-decisions.md)), and it looks as it did in the app,
except that a themed page has no app theme there and shows its own fallback colours. A
diagram's picture uses text labels instead of the preview's HTML labels, so other programs
(image viewers, design tools) draw it the same; a long label may wrap differently. The apps
hold the artifact's text (and a plan's page) already, so there is no download endpoint on the
server: whoever can open an artifact can save it.

<!-- source: Sh1d0w/switchboard:src/ArtifactPanel.qml (remove, dismissRequested, downloadAs, saveAsDialog, saveAs, exportSvg); Sh1d0w/switchboard:src/backend.cpp (artifactFileName, downloadPath); Sh1d0w/switchboard:src/previewsandbox.cpp (exportPage); Sh1d0w/switchboard:src/SandboxView.qml (cover, parked, longest, stopped); internal/core/pages/canvas.css (sb-ready); switchboard-android feature/artifacts ArtifactDownload.kt, Sandbox.kt -->

### Themed HTML pages

An HTML page can ask to follow the app's theme by putting
`<meta name="switchboard-theme" content="app">` in its head. The app then gives it the
current colours, corner radius and fonts as CSS variables (`--sb-bg`, `--sb-surface`,
`--sb-text`, `--sb-accent`, `--sb-ok`… the same names on desktop and Android), sets
`data-sb-theme="dark"` or `"light"` on `<html>`, and shows it on the theme's background. When
the theme changes, the open page gets the new values in place, without a reload, so a running
game or a half-filled form keeps its state. Pages without the tag look as written, on white.

Pages run their own inline scripts only: no network, no `eval`, no WebGL, no `localStorage`,
on both apps. The built-in `html-artifact` skill teaches agents these rules. The built-in
`design-canvas` skill builds UI designs on the same rails: one page of fixed-size artboards with
numbered regions the user clicks to comment on (below). A link in a page to another artifact
(`artifact:<id>`) opens it in the app when you click it; other links are only offered.

## Plans

A plan is what you decide from, at most 300 words. An agent writes it as text in a set shape (the
built-in `plan-format` skill) and Switchboard builds the page, always in the same order:

1. The title with its status and version, and four facts: effort, pull requests, risk, and what it
   needs from you.
2. **In short**: what, why and how, a line each (40 words together).
3. **Decide**: at most 2 questions, with 2 or 3 answers each as buttons, one marked as recommended.
4. One **picture**, if it helps: a diagram (up to 6 boxes), a bar chart (up to 6 bars) or a
   screenshot or mockup with a caption. The image is inside the page, so the plan shows the same
   picture whenever you open it.
5. **Changes**: up to 7 rows with the area, the size and the days, then what is left out (up to 4).
6. **Risks**: up to 4, each with its guard, and **Proof**: up to 5 checks and what will show each.
7. A link to the **implementation notes**, for larger work: a separate `markdown` artifact with the
   steps, files and tests, for whoever builds it.

A tap on an answer sends the question and your pick to the chat as your message, and the plan keeps
it: the pick is marked and the others fade, in place, and it can't be sent twice, also from
another device. To
change your mind, say so in the chat. An app older than this shows the answers as text: answer in
the chat.

![A plan page: the facts, in short, a question with its answers as buttons, a diagram and the changes](../assets/plan-page.png)

**Enforced by the server** when an agent saves a plan: the sections and their limits, 300 words in
all (labels such as an area, a size or a risk's level don't count, and are 5 words at most), the
lengths of a change, a box, a title and a caption, a different label for each answer, one unit in a
chart, no line given twice, no code blocks, links, file paths or function names, and an image of at most 1.5 MB and 4096 px a side (PNG, JPEG, GIF or WebP, by its
contents) that was shown in the agent's chat. A plan over any of them isn't saved: the agent gets
the counts and cuts it, every time, so you never see the long one. **Left to the agent:** whether
the words are good, whether a picture is worth having, and when the work is large enough for notes.

**Show the source** shows the text, and editing a plan edits it; your own edits aren't held to the
limits. A plan whose text isn't in this shape (one from an older server, or an edit that left it)
shows as formatted Markdown. Mermaid isn't drawn in a plan: it is a kind of its own.

## Design canvases in the app's real look

An agent draws a canvas as a short **source**: one `<section class="artboard">` per screen
(`data-width` for desktop or phone, `data-group` such as `Current` and `Proposed` for the rows,
numbered regions), plus the design's CSS. Switchboard checks the source and builds the canvas
page around it; each artboard keeps its own CSS in a shadow root, and the app's breakpoints
follow the artboard's width, so a 390 px artboard shows the phone layout of the same markup.
An artboard is drawn exactly as a page of its own would be, its CSS and its `<section>` in a
`<body>` at the artboard's width, whatever the app's theme: the browser's light colours, default
font and body margin under whatever its CSS sets, `rem` from its own `html` font size, a
background on `html` or `body` over the whole artboard, `vh` and `vmin` the artboard's (the theme
colours only the bar and the backdrop around the artboards). A dark artboard
(`data-theme="dark"`) starts from the browser's dark colours, and a design that sets
`color-scheme` itself is drawn with that. A fixed-height artboard (`data-height`) is a window
that tall (its `vh`), and at least that tall: a page longer than it shows whole, with its
`position: fixed` boxes where the window has them before any scrolling. The design's CSS means
what it means on the page: `html`, `body` and `:root` rules weigh what they weigh there, `div` or
`span` rules reach nothing of the canvas's own, and nested rules, strings and `url()`s are read
as CSS reads them. So the canvas looks as the website or app will, and as an agent's screenshot
of the same file.
An icon sprite beside the artboards, and styles outside them, reach every artboard. You pan a
canvas as you scroll a page (a finger, the wheel, a trackpad, or a mouse drag, which glides on
when you let go), well past the artboards, on a dotted backdrop, and zoom with two fingers or
Ctrl+wheel, around the pointer, from 5% to 400%. The numbers of the parts you can comment on sit
above the design, so a part that clips what overflows it (a card, a scrolling list) never cuts
its number off.

**Copy as image** puts the artboard you're on (the part picked, the artboard fitted, else the one
most in sight) on the clipboard as a picture, twice its size, without the canvas's numbers and
pins: on the desktop, the image button in the header (it pastes into a chat, a document or a file
manager); on Android, **Copy artboard as image** or **Share artboard as image** in the More menu, which also has **Export as PNG or PDF…**.
What fades or slides in when the design opens is drawn as it ends up, and what moves all the time as
it starts.
A **Switchboard mark** switch beside them adds a small footer with the mark and the artboard's
title.

The same places save it: the artboard as a **PNG or PDF**, one numbered **section** (A3) as a PNG
or a copy, or the **whole canvas as a PDF** with a page for each artboard at its own size. The PDF
holds pictures: its text can't be selected. Sections show for canvases a server with this feature
built; an older canvas offers its artboards.

With the repository at hand, the agent's `design_kit` tool puts in the real design: the app's
Tailwind or stylesheets compiled for the classes the artboards use, its fonts, logo and icons.
The agent copies the markup and copy from the app's components, so an existing screen looks like
a screenshot of it, and a proposal like the product rather than a wireframe.

![A design canvas built with the website's own CSS, fonts and logo: today's pricing page above, the proposal below](../assets/canvas-real.png)

<!-- source: Sh1d0w/switchboard:src/previewsandbox.cpp (optsIn, themed, themeScript); Sh1d0w/switchboard:src/SandboxView.qml; switchboard-android feature/artifacts/Sandbox.kt (PageTheme, SandboxPages); internal/core/skills/html-artifact.md; internal/core/planparse.go, planpage.go, plananswer.go, pages/plan.js, skills/plan-format.md; internal/core/canvaspage.go, pages/canvas.js, skills/design-canvas.md; runner/designkit.ts; Sh1d0w/switchboard:src/ArtifactPanel.qml (planPage); switchboard-android feature/artifacts/ArtifactKit.kt (planPage) -->

## Comments on a design canvas

![A design canvas with the comment tool on: a comment pop-up right above the hero buttons, and a numbered pin on a part commented on before](../assets/canvas-feedback.png)

A design canvas has two tools at the start of its bar:

- **Move** (the hand, H or V) is where it starts: drag to pan, pinch or Ctrl+wheel to zoom.
- **Comment** (the speech bubble, C) turns the cursor into a comment bubble and outlines the part
  under it with its number and name.

The keys work as soon as the canvas opens, without a click on it first.

In comment mode, **click a part** of the design and a pop-up opens right above it (below it when
there's no room), pointing at it and following it as you pan and zoom. It shows the part's number
and name and which agent's chat it goes to. Type your comment: **Enter** sends it, **Shift+Enter**
adds a line, **Esc** puts the pop-up away and keeps what you wrote for that part. A click inside an
artboard but outside its numbered parts comments on the whole artboard; a click outside the
artboards puts the pop-up away. With **Move**, a click anywhere but the pop-up (or a pin) puts it
away. Keys typed into a field drawn in the design (a search box) stay that field's: H, V and C
switch tools only outside it.

Each comment is sent at once, as its own message, to the chat that made the canvas (or, if that
chat is gone, the chat that's open); a busy agent gets it when its turn ends, like any message:

```text
Feedback on [Fernwood: autumn storefront](artifact:…) v3, A3 "Hero buttons":

One button, in terracotta
```

The pop-up says **Sent** for a moment and goes (unless you've clicked another part meanwhile:
that one stays open), and the part gets a numbered pin. Click a pin (with either tool) to see what
you sent on that part and add a follow-up; a part with many comments shows the last two, with
**N earlier** to show the rest, and the list scrolls so the field and Send always fit. If a comment
can't be sent, the pop-up says why and offers **Retry**, with your text still in it; if you had put
the pop-up away meanwhile, it comes back on its part to say so. If you had left the canvas (closed
the view, opened another artifact, left the screen), a notice says "Comment on A3 not sent: …"
and the comment waits on its part for when you come back. On the desktop, coming back does not
bring the pop-up back on its own: whenever a comment that wasn't sent has its pop-up closed (you
left the canvas, or pressed Esc after it failed), a quiet cue at the bottom of the view ("A comment
on A3 wasn't sent — click to open it", or "2 comments weren't sent — click to open them") points at
it. Clicking the cue — or the part — opens the pop-up again with your text, the why and **Retry**,
still on the version you picked the part on (if the agent has saved a version without that part
since, the pop-up says so); with several waiting, each click opens the next one. On Android the
pop-up still comes back on its part by itself when you return to the canvas; it will follow the
desktop. While a comment is on its way the view's close button waits for it. A Retry is never
posted twice, even when the first try reached the server and only its answer was lost. Esc again leaves comment mode, and
once more closes the view. The agent revises the canvas and keeps the numbers, so the pins stay on
the same parts in the next version.

**Bring in a model with @.** Type `@` in the comment and pick a model, just as in a chat's
composer ([Mention a model with @](../how-to/agent-model.md#pick-the-exact-model-with-)): the same
list, by account, filtered as you type, Enter or a click puts it in, Esc closes the list. The
comment still goes to the canvas's chat, and that chat does what it does with a mention: an
agent's chat (or a plain chat) asks that model as a [consult agent](consult-agents.md), which
works alongside it in the same workspace and reports back; in the coordinator's chat it starts an
agent on that model. *"@Gemini 3 Pro the spacing here feels off, have a look"* on a part asks
Gemini while the canvas's agent keeps its own model. One model per comment outside the
coordinator. If a model you mentioned has been removed since, its name is underlined in red and
the pop-up asks you to replace it before sending. Without an `@`, a comment goes exactly as
before.

A comment is about the version you picked its part on: if a new version arrives (or you step to
another one) while the pop-up is open, the comment still says that version (and the part's name
then): the pop-up says "On v3, where it was picked.", and if the new version hasn't that part any
more, "A3 isn't in v4: the comment is on v3, where it was picked." Your text stays.

On Android it's the same: tap **Comment**, tap a part, and the pop-up sits above the keyboard (the
canvas keeps the part in sight, and the part shows through its highlight); **Back** puts it away,
then leaves comment mode. Pinch and pan work with either tool. On a touch screen the tools are
48 by 48 dp, a pin answers a tap within 48 px, and the pop-up's
Send and Close are 48 dp. A send still under way when you leave the canvas finishes and gets its
pin, and your unsent comments survive the app being stopped in the background.

While a comment is unsent, a click outside doesn't close the view (on Android, leaving asks first).
The page can't send anything itself: it only tells the app which part was clicked and where it is,
and everything sent is what you typed in the app. The part's name in the message is its region's
`data-label` (never the text drawn in it) or the artboard's title, checked by the app. Only a
canvas page the server says it built is hosted (the artifact's `canvas`): another HTML page that
says it's a canvas gets nothing, and your own edit of a canvas is built again on save (one the
check refuses is saved as a plain page, and the app says why). The page the server builds
allows only its own script to run, so anything an agent slipped into a design does nothing. And the page can't keep you in: once Esc (Back) has taken
the comment tool off, the next Esc (Back) closes the view whatever the page says, until you click,
tap or press a key on the canvas again; once you put the pop-up away, the page can't open it again
until you click or tap the canvas yourself.

A canvas made before this (the skill's old template, or any canvas an older server built), or one
opened somewhere without the app, keeps its own Feedback panel: notes per region, and a block of
text to copy into the chat.

<!-- source: Sh1d0w/switchboard:src/ArtifactPanel.qml (bridge, partLabel, pageGone, page, target, openComposer, sendComment); Sh1d0w/switchboard:src/CanvasComposer.qml (payload, goneMention); Sh1d0w/switchboard:src/MentionPicker.qml; internal/core/pages/canvas.js, canvas-bar.html, canvas.css; internal/core/skills/design-canvas.md; internal/core/prompts/common.md ("Canvas comments"); switchboard-android feature/artifacts/CanvasBridge.kt, CanvasComposer.kt, ArtifactViewer.kt, core/ui/MentionPicker.kt -->

## The Artifacts browser

The search box at the top of the Artifacts tab opens a browser for
the whole project:

- search titles and content (all words must match, any case);
- filter by kind (Plans, Docs, Code, Pages, Diagrams);
- sort by last updated, created, title or size, ascending or descending;
- see who made each one, how many versions it has and its size;
- select with Ctrl- or Shift-click (Ctrl+A selects all, Space toggles) and press **Delete**,
  then confirm. Deleting is for good, with all versions.

![The Artifacts browser](../assets/artifacts-browser.png)

![Deleting two artifacts asks you to click again](../assets/artifacts-bulk-delete.png)

You can delete up to 1,000 at once from the app.

<!-- source: Sh1d0w/switchboard:src/ArtifactsBrowser.qml:265-424; internal/store/artifacts.go:16-31; internal/core/artifacts.go:17-20 -->

## Agents and artifacts

| Tool | What it does |
|---|---|
| `switchboard_artifact_create` | Create one (title, kind, content). |
| `switchboard_artifact_update` | Replace the content (needs `base_version`). |
| `switchboard_artifact_read` | Read the content and version, the newest or an older one; with `save`, the whole of it (a canvas with all its CSS and images) goes to a file in the agent's workspace. |
| `switchboard_artifact_list` | List with filters (kind, words, `older_than_days`), sorting and paging. |
| `switchboard_artifact_search` | Find by words, with a snippet around the match. |
| `switchboard_artifact_delete` | Delete for good, up to 100 per call, with a reason. |

**Deleting needs you.** Only a top-level chat (the coordinator or a chat you started) may
delete artifacts, never an agent; and only in a turn that **your own message** started (or
that you spoke in), never in one another agent, an agent's report, a schedule or an approval
started, and only when you asked. The coordinator handles cleanups
itself: if it's clear which you mean it deletes them and says what it deleted; if not, it
lists them and asks. The chat shows a line with what was deleted and why.

<!-- source: internal/core/tools.go:56-70; internal/core/artifacts.go:169-202; internal/core/prompts/orchestrator.md item 9 -->

## What deletes artifacts

- You (the browser, `swbctl artifact rm <id>…`, `DELETE /api/v1/artifacts/{id}`, or
  `POST /api/v1/projects/{id}/artifacts/delete`).
- An agent you asked.
- Deleting a chat deletes the artifacts **it** made. Other chats' artifacts stay.
- Deleting the project.

Attachments only a deleted artifact referred to are removed with it.

<!-- source: internal/core/artifacts.go:31-53; internal/core/retention.go:19-23; internal/api/artifacts.go -->

## From the terminal

```sh
swbctl artifacts <project-id> [words]     # list or search
swbctl artifact <id>                      # show one
swbctl artifact rm <id> [<id>…]           # delete for good
```
