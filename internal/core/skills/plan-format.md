---
name: plan-format
description: Write a plan the user decides from, as a plan artifact of at most 300 words (in short, answers as buttons, one picture, changes with sizes, risks, proof)
arguments: optional notes on the plan
---

# The plan format

A plan is what the user decides from: a screen and a half on a desktop. It is an artifact of kind
`plan`: you write its text in the format below, the server checks it and builds the page. Send it
with `switchboard_artifact_create`, and every later change with `switchboard_artifact_update` on
that artifact. It is the only copy: no `PLAN.md` beside it.

A report, spec, review or research isn't a plan: those are kind `markdown`.

````markdown
# File attachments in Operator chats
Status: Ready to build
Effort: 9–14 days · PRs: 3, core first · Risk: medium

## In short
What: Attach files to an Operator chat; it reads documents and sees images.
Why: Operator chats take text only, so logs and screenshots get pasted.
How: Reuse chat uploads and their limits; the server ships first.

## Decide
? Should files also travel on the cards that start an agent?
- Leave out (recommended) :: It would write into an agent's workspace, which this rules out.
- Build as a follow-up :: Its own card field and approval text, once this has shipped.

## Picture
diagram: How a file travels
Both apps :: Pick, paste or drop a file
Server (new) :: Holds the file for the conversation
File store :: Kept until the conversation is deleted
Model provider (new) :: Gets the text and the newest images
Both apps -> Server -> File store, Model provider

## Changes
Core | Operator conversations hold uploads, as chats do | M · 2–3 d
Desktop | Attach, paste and file strip in the composer | M · 1–2 d
Android | The same composer, the same rules | M · 1–2 d
out: Files on agent cards, Late document previews

## Risks
medium | Images are resent on every step | Capped at 4 and counted in the estimate.
low | Documents need Docker on the server | Without it, Operator says why.

## Proof
Upload, send, read and delete over the API | transcript
Desktop: attach an image and a PDF, ask about each | recording

Notes: [Implementation notes](artifact:ar_5d02c7e1a4) :: Steps, files and tests
````

## The budget

The server refuses a plan over any of these, with the counts:

- **300 words in all**, the picture's included. Labels don't count, and hold 5 words at most: the
  facts under the title, an area, a size, an item
  left out, a risk's level, what shows a check. Nor do keys (`What:`),
  arrow lines, image ids and the `Notes:` line (10 words).
- **In short**: `What:`, `Why:`, `How:`, 40 words together.
- **Decide**: at most 2 questions, 2 or 3 answers each, one `(recommended)`, each with its own label and
  its why.
- **Picture**: one at most, its title in 10 words.
- **Changes**: at most 7 rows, `area | what changes in 10 words | size · days` (S, M, L or XL), and
  at most 4 items left out (`out:`).
- **Risks**: at most 4 rows, `low, medium or high | risk | guard`.
- **Proof**: at most 5 rows, `check | what shows it`.
- No other section. The header, In short, Changes and Proof are always there; leave out Decide,
  Picture and Risks when there is nothing to put in them.
- Plain text: no code marks, bold, links, tables or fences; no file paths or function names.

The keywords stay English; write the rest in the user's language.

## The picture

Only when the plan changes how parts connect, what a screen looks like, or a number. Steps in a
straight line are rows in Changes. Mermaid isn't drawn.

- `diagram: title`, then up to 6 boxes `Name (new) :: detail` of 10 words each, then one arrow
  line through all of them; a comma puts boxes side by side: `A -> B, C -> D`.
- `chart: title`, then 2 to 6 rows `label | value`, drawn as bars by the number in the value: one unit
  for all, no thousands separator (`1200 ms`, `2.5 s`, `7–10 d`).
- `screen: title`, a mockup or screenshot: show it with `switchboard_attach` first, then write
  `image: <the image id attach answered>` and `caption: …` (10 words). PNG, JPEG, GIF or WebP, up
  to 1.5 MB.

## Writing it

- Open with the proposal, then ask what you need. In short never asks the question, and no row repeats it.
- One line per item, an outcome ("Operator opens PDF files"), not the function that does it.
- Over the budget? Cut, or move it to the notes. Never shorten words into fragments to fit.
- **Implementation notes, for larger work only** (several agents or repositories, or steps a builder
  couldn't find alone): a second artifact, kind `markdown`, titled `Implementation notes: …`, with
  the steps and files, findings, assumptions, tests and what can run in parallel. Create it first
  and link it on the `Notes:` line. A small plan has none.

## The answers

Each answer in Decide is a button. The user's pick arrives as their message, `Decision on
[Title](artifact:<id>) vN: question`, then the answer; act on it. The server also writes the pick
under its question as `= <answer>` in a new version: read the plan again before you change it, and
keep that question as it is. Never write one yourself.
