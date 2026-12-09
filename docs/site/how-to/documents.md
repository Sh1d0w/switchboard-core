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
macros, follow no links out of the document), with a limit on its memory and time, and a file that unpacks to more than
1 GB isn't opened at all.

<!-- source: internal/core/skills/documents.md; runner/bin/sbdoc; runner/document.ts; images/base/Dockerfile -->

## In the chat

The file arrives as a card with its name, type and size; open it in your PDF reader or Office, or
save it. A preview of the pages inside the app, with comments on a page or a part of it sent to
the agent the way comments on a design canvas are, comes in a later version (feature
[TRANS-014](../reference/features.md#trans-014--documents-in-the-chat-previews-and-comments)).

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
