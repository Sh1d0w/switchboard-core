---
title: PDF, Word and PowerPoint files
description: Ask an agent to read, change or make PDF, Word (.docx) and PowerPoint (.pptx) files; what it can do, how it checks the pages before sending them, and what it can't do yet.
sidebar_position: 7.6
tags: [how-to, documents, agents]
---

# PDF, Word and PowerPoint files

Agents read, change and make PDF, Word (`.docx`) and PowerPoint (`.pptx`) files. Attach the file
to your message (or point at one in a repository) and say what you want in your own words; you
don't have to name a skill or a tool. What the agent makes comes back in the chat as a file.

## Asking for one

- *"Summarise this contract and list every date and amount in it."* (with the PDF attached)
- *"Replace ACME with Fernwood everywhere in this proposal, keep the formatting."* (a `.docx`)
- *"Turn this plan into a 6-slide deck, dark theme, with the revenue table on its own slide."*
- *"Move the pricing slide before the roadmap and drop the last two slides."* (a `.pptx`)
- *"Fill in this form with my details from the last message."* (a PDF form)
- *"Make a one-page invoice PDF for 3 days of consulting at 800 EUR."*

## What the agent does

It loads the `documents` skill and works with `sbdoc`, a command in every chat:

| You ask to | It does |
|---|---|
| read or summarise | reads the text page by page or slide by slide, with Word's comments and tracked changes and the speaker notes; a scanned PDF it reads by looking at the pages |
| change wording | replaces the text in place, so fonts, colours and layout stay as they were |
| reorder, remove or add slides | reorders or deletes them; a new slide in your design is a copy of a similar one with new text |
| add a picture, a table, a chart or notes to a slide, or change a chart's numbers | scripts the change with python-pptx, then looks at the slide |
| add a paragraph, a table row or a style in a Word file | scripts the change with python-docx |
| change a PDF | merges, splits, rotates or fills in its form; other changes rebuild the document from its text |
| make a document or a deck | writes it as Markdown and builds the `.docx` or `.pptx` from it (a deck gets a clean light or dark design, a title slide, slide numbers and its speaker notes); a PDF from that Word file, or from an HTML page for a designed one-pager |
| convert | between `.docx`, `.pptx`, `.odt`, `.odp`, `.doc`, `.ppt`, `.rtf` and PDF |

Your attachment is never changed: what the agent makes from it is a new file.

**It looks before it sends.** The agent draws the pages (LibreOffice lays out Word and PowerPoint
files as Office would, with fonts metric-compatible with Calibri, Cambria, Arial and Times) and
looks at them: text cut off or running off a slide, blank pages, leftover placeholder text. When
it attaches the file, Switchboard shows it a sheet of the pages once more first. A file that isn't
a document inside (damaged, or something else under that name) isn't sent; one the chat's tools
couldn't open, or with a blank page or something off a slide, is held back once, and sent when
the agent attaches it again on purpose. A document with a password is sent without the look. An
agent whose model can't see pictures gets the checks without the sheet.

**Files from elsewhere.** A document you attach is opened inside the chat's container, like
everything else the agent does. LibreOffice runs there with its own settings for each run (run no
macros, follow no links out of the document, fetch no web address the document names), with a limit on its memory and time, and a file that unpacks to more than
1 GB isn't opened at all.

<!-- source: internal/core/skills/documents.md; runner/bin/sbdoc; runner/document.ts; images/base/Dockerfile -->

## In the chat

A PDF, Word or PowerPoint file, yours or an agent's, shows as a card with its first page, the
number of pages (or slides) and its name. Open it to read its pages in the app: zoom in, jump
between pages with the thumbnails, or download it to open in your PDF reader or Office.

While Switchboard makes the preview of a file you sent, the card says "Preparing preview…" (a few
seconds for most files; an agent's file usually has its preview at once, made when the agent
looked at it). When it can't be made, the card says why ("No preview: …") and the file still
opens or saves as before.

### Comment on a page

1. Open the document and turn on **Comment**.
2. Click (tap) a page to comment on the whole page, or drag a box around the part you mean.
3. Write the comment and send it. Each comment goes at once, as a message, to the agent: the one
   that made the file, or the chat you sent your file to. A numbered pin marks it on the page.

The message names the file, the page and the part, with the command the agent runs to read
exactly that part:

```text
Feedback on report.docx, page 3, the part 10% from the left, 30% from the top, 50% wide, 12% high (`sbdoc text '/work/.attachments/1f2e3d4c5b6a/report.docx' --pages 3 --box 0.10,0.30,0.50,0.12`):

Shorten this paragraph to two sentences.
```

The agent reads that part, changes the document (a new file, when it's yours) and attaches the
new version. Send several comments before it starts and it takes them all at once. In the main
chat, the coordinator passes your comment on to an agent, with the file.

<!-- source: internal/core/previews.go; internal/core/prompts/common.md; internal/core/prompts/orchestrator.md; internal/core/skills/documents.md; Sh1d0w/switchboard:src/DocumentCard.qml; Sh1d0w/switchboard:src/DocumentViewer.qml -->

### How previews are made

- **Your files**: the server makes a PDF of a Word or PowerPoint file with LibreOffice, in a
  throwaway container with no network, a read-only system, 1 GB of memory, one CPU and two
  minutes, that gets only the file. A PDF needs none: it is its own preview.
- **An agent's files**: the PDF the agent's look drew its pages from comes with the file.
- Previews stop at 50 MB and 500 pages. A preview goes when its file goes (a chat deleted, a file
  removed before sending).
- The fonts are the chat image's: a document in a font it lacks (Aptos, your brand's font) is
  previewed with a similar one, so lines may break differently than in Office.

<!-- source: internal/core/previews.go (renderPreview, previewFlags, checkPreviewPDF); internal/store/previews.go; internal/store/uploads.go (collectOrphans) -->

## Limits

- **No OCR**: a scanned PDF is read by looking at its pages, which works for a few pages, not for
  a 200-page scan.
- **A PDF can't be edited like a Word file**: its words are drawn at fixed places. The agent
  changes a PDF by building the document again, unless you have its Word file.
- **Fonts**: a document set in a font the chat's computer doesn't have (Aptos, Segoe UI, your
  brand's font) is drawn with another one there, so the agent's look at it may break lines
  differently than you see in Office. The file keeps your fonts.
- **Decks from scratch** use Switchboard's design (a theme and an accent colour). For your
  company's look, give the agent a deck of yours to copy slides from, or a Word template to take
  the styles from.
- **Spreadsheets** (`.xlsx`) aren't covered.
- **Very large files**: a look at a document gets 170 seconds; past that the file is sent
  without the look.
- A chat still running on its image from before this version has no document tools and says so;
  it moves to the new image the next time you write to it while it's idle, and new chats have
  them (see [When a project's image changes](../concepts/containers.md#when-a-projects-image-changes)).
