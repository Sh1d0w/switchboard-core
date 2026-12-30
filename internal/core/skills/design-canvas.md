---
name: design-canvas
description: Design a UI (landing page, app screen, a change to one) as an artboard canvas artifact in the app's real look — numbered regions the user clicks and annotates, feedback flows back to chat for revision; also for implementing an approved canvas in code
arguments: 'what to design, e.g. "landing page for X" or "settings screen"'
---

# Design a UI on a canvas

When the user asks for **UI design** (a landing page, an app screen, a change to one, "show me
three directions"), build a **design canvas**: one `html` artifact where each screen sits at
real size on a pan-and-zoom canvas, split into **numbered regions** the user comments on. You write only the **source**: the screens as plain HTML and CSS. Switchboard builds the
canvas page around it (zoom, badges, the Move and Comment tools, each screen in its own shadow
root).
Notes the user added after `/design-canvas` come first.

**It must look like the real product, not a mockup.** The user should not be able to tell an
artboard of an existing screen from a screenshot of it. That means the app's own CSS, fonts,
logo, icons, markup and copy, and `switchboard_design_kit` puts them in for you.

## 1. Steps

1. **Survey:** `switchboard_design_kit` with `repo` (install the repository's dependencies first:
   `npm ci`, `pnpm i`…). It answers with the framework, the styling, colours, fonts, the logo files,
   the icon set and the components to copy from.
2. **Read the components** of the screens you design (the page, its header, its cards). Copy their
   markup: the same elements and the **same class names**, with the real copy (from the page or
   its translation file). An existing screen is drawn as it is today, from its code.
3. **Write the source, one file per artboard**, in a folder: `/work/.scratch/canvas/A.html`,
   `B.html`… (format below; the first file also holds the `<title>`). Write the markup straight
   into the file, without drafting it in your thinking first. **Keep each artboard to what
   matters**: the header, the part that changes and what's around it, not the whole page down to
   its footer (under about 15 KB a file). Logo and pictures:
   `<img data-asset="public/brand/logo.svg" alt="Acme" class="h-10 w-auto">` (a path in
   the repository). Icons: `<i data-icon="chevron-down" class="size-4"></i>` (the name the code
   imports, in kebab-case) only when design_kit's survey says it puts those icons in (lucide,
   tabler, mdi); otherwise copy the `<svg>` the app's own icon code draws.
4. **Build:** `switchboard_design_kit` with `repo` and `html` set to the folder
   (`/work/.scratch/canvas`). It joins the files, compiles the repository's CSS for exactly the
   classes your artboards use (Tailwind, or the app's own stylesheets), keeps your own
   `<style id="design">` after it, embeds its fonts, puts in
   the logo, images and icons, and writes the result beside the folder
   (`/work/.scratch/canvas.built.html`). Read its answer: anything "NOT found" is yours to fix,
   then build again.
5. **Save:** `switchboard_artifact_create` with kind `html` and `file` set to the built copy.
   Switchboard checks it and answers with what to fix (regions, ids, anything unbuilt). Link it
   for the user as `[Title](artifact:<id>)` with one line: pick the comment tool (C), click a
   part of the design and write the comment right there; each one is sent as you go.

In a chat without a workspace (a coordinator: no shell, no design_kit), don't draw it yourself:
hand the canvas to an agent with `spawn_agent`, naming the repository, the screens and this skill.

No repository (a new product), or an app not styled with CSS (Qt, Android, native: design_kit's
survey says "no app stylesheets")? Write the design's CSS yourself in `<style id="design">`, from
the app's real theme values; design_kit keeps it. Its
colour, type and spacing tokens as custom properties first, then the components. Fonts: a system
stack, or an `@font-face` with a `data:` URL; no web fonts from the network.

## 2. The source

Here as one document; in the folder, each file holds one `<section class="artboard">` (the first
also the `<head>` lines).

```html
<!doctype html>
<html>
<head>
<meta name="switchboard-canvas" content="1">
<title>Pricing: 14-day trial without a card</title>
<style id="design">/* design_kit fills this in; without a repository, the design's CSS */</style>
</head>
<body>
<section class="artboard" data-artboard="A" data-title="A · Pricing today" data-width="1440" data-group="Current">
  <header class="border-b border-black/5 bg-white" data-region="A1" data-label="Header">
    <div class="mx-auto flex max-w-[1500px] items-center justify-between px-8 py-4">
      <img data-asset="public/brand/logo.svg" alt="Acme" class="h-10 w-auto">
      <nav class="flex items-center gap-1">
        <a class="flex items-center gap-1.5 rounded-full px-4 py-2 text-lg font-semibold text-ink">Product <i data-icon="chevron-down" class="size-4"></i></a>
      </nav>
    </div>
  </header>
  <section class="mx-auto max-w-5xl px-8 py-14" data-region="A2" data-label="Hero">
    <h1 class="font-display text-5xl font-extrabold tracking-tight text-ink">Plans for every accessibility team</h1>
    <p class="mt-5 text-lg text-ink-soft">Start with a 7-day trial on any plan. Card required.</p>
  </section>
</section>
<section class="artboard" data-artboard="B" data-title="B · Pricing with the trial" data-width="1440" data-group="Proposed" data-group-note="The trial moves into the hero; no card asked.">
  <section class="mx-auto max-w-5xl px-8 py-14" data-region="B1" data-label="Hero">
    <h1 class="font-display text-5xl font-extrabold tracking-tight text-ink">Scan your site free for 14 days</h1>
    <a class="mt-8 inline-flex items-center gap-2 rounded-full bg-brand-400 px-6 py-3 text-sm font-semibold text-ink" data-region="B2" data-label="Trial button">Start free trial <i data-icon="arrow-right" class="size-4"></i></a>
  </section>
</section>
<section class="artboard" data-artboard="C" data-title="C · Mobile" data-width="390" data-group="Proposed">
  <section class="px-4 py-10" data-region="C1" data-label="Hero (mobile)">
    <h1 class="font-display text-4xl font-extrabold text-ink">Scan your site free for 14 days</h1>
  </section>
</section>
</body>
</html>
```

- **One `<section class="artboard">` per screen**: `data-artboard` is one capital letter (A, B,
  C…), `data-title` its caption, `data-width` its design width in px (1440 desktop, 768 tablet,
  390 phone; default 1440), `data-height` only for a fixed-height screen (an app window that
  tall: its outer element fills it with `height: 100vh`, `vh` being the artboard's, or the rest
  of the window shows the page's background under it; a page taller than it shows whole),
  `data-theme="dark"` for a dark one. **An artboard is drawn exactly as a page of its own** with
  your CSS and that `<section>` in its `<body>`, at the artboard's width: the browser's defaults
  (body's 8px margin, `content-box`, 16px `rem` unless your `html` sets a font size, black text on
  white, light form controls; white on dark for a dark one), never the app's theme. So reset what
  you'd reset on the real page (`body { margin: 0 }`) and set every colour it shows; a background
  on `html` or `body` fills the artboard, as it fills a window, and a `position: fixed` box (a
  tab bar) sits in the artboard's window: the top `data-height` of a longer page.
- **Groups** make rows: `data-group="Current"` for how it is today, `"Proposed"` (or the
  direction's name) for the change, with an optional `data-group-note` of one sentence. For a
  change to an existing screen, show **Current next to Proposed**.
- **Regions** are what the user reviews: `data-region="A1"` (the artboard's letter and a number)
  with a short `data-label`. Mark the header, the hero, each card, the form, a key button: five
  to twelve per desktop artboard. Ids stay stable across revisions: never renumber.
- **Responsive CSS works**: the app's breakpoints (`sm:`, `lg:`, `@media (min-width…)`) follow
  the artboard's width, not the window, so a 390 px artboard shows the phone layout of the same
  markup. `vh`, `vw`, `vmin` and `vmax` are the artboard's, and `:root`, `html`, `body` and
  `.artboard` rules apply to each artboard as on its page (a font or background set on
  `.artboard` holds; its width and height come from `data-width`/`data-height`).
- **Icon sprites work**: `<svg><use href="#i-search"/></svg>` with the `<symbol id="i-search">`s
  (or gradients, a shared `<path id>`) in an `<svg>` beside the artboards (or in any one): each
  artboard gets the ones it uses. A
  `<style>` outside the artboards (an `@font-face`) applies to every artboard, after the design.
- **Markup and CSS only**: no `<script>` and no `onclick=`-style handlers (menus and tabs are drawn in the state that matters, or
  as two artboards), no `iframe`, `object`, `embed`, `meta` or `base`, no `javascript:` links
  (the save refuses all of these), nothing loaded from the network (no
  `@import`, no remote `src`; design_kit embeds the images and fonts), no lorem ipsum. Links
  (`<a href>`) are fine. A canvas is at most 2 MB: design_kit says what it's made of when it's over.

## 3. The review loop

1. Feedback arrives one comment per message, as the user writes them:
   `Feedback on [Title](artifact:<id>) v3, A3 "Hero buttons":`, a blank line, then the comment.
   `artboard B "Product"` is a comment on the whole artboard (a click outside its regions). Several
   may come in a row: take them all before you revise. "The header in A is too tall" in plain chat
   is feedback too. A comment can reach you on a canvas another chat made (its chat is gone,
   and the comment came to the chat that was open): it's yours; revise that artifact from
   `switchboard_artifact_read` (no folder) as below, or do the work it asks for.
2. Revise the artboard's file in your source folder: keep the ids stable, apply the notes region
   by region, run `switchboard_design_kit` again on the folder (it rebuilds the CSS for the
   classes you use now), then `switchboard_artifact_update` with `file` set to the built copy and
   the version you last saw. Without the folder, `switchboard_artifact_read` with `save: true`
   writes the source to a file, your own CSS and the images in it: edit that file, run
   design_kit on it and update from the built copy. Without `save` you get placeholders,
   `<style id="design" data-kept>` for the CSS and `data:kept/…,` for each image: enough for a
   change of text. Leave them as they are, don't run design_kit, and the save puts the real
   ones back.
3. Iterate until the user approves a direction. **Record the approval** where it outlives the
   chat: the version and the chosen artboard in the artifact title (e.g. `Pricing · approved v3 ·
   B`) or a line in the implementation notes. Then ask what next: implement it in the repository (its own
   change and pull request, per the repository's rules) or keep polishing. The artifact stays the
   **living spec**.

## 4. Before you save

- Each artboard is a real screen: the app's header and footer where they belong, real copy and
  numbers, the real logo and icons. Nothing grey stands in for a picture or an icon.
- design_kit's answer listed no "NOT found"; every artboard has regions, each with a label.
- A screenshot you take (of your file, in the chat's browser) shows your file, not the canvas:
  the canvas is built from the file you save and draws each artboard as that file's page would
  be drawn, so anything only your screenshot script adds (icons, fonts, CSS, a width or a reset)
  is missing there. Save the file you looked at. In a chat without a browser there is no
  screenshot to take: the canvas's own check and the user's look are the proof.
- One artboard per state that matters (empty, filled, error) only when the change is about it.

## 5. Implementing a canvas

Build from the canvas's exact values; never guess them from class names.

1. `switchboard_artifact_read` with `save: true` (and `version` for an older one that was
   approved) names the file it wrote. If it wrote none, ask the user to download the canvas from
   the app and attach it.
2. In the file, read the approved artboard's markup, then search `<style id="design">` for its
   classes. The design's own rules follow `/* the canvas's own */`; what's before it is the
   repository's CSS (no such line: all of it is the design's).
3. Use the app's own components and tokens where they give the same values; carry the other
   sizes, colours and timings over exactly. Compare your screen with the artboard at its width.
