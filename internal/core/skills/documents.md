---
name: documents
description: Load for any .pdf, .docx or .pptx file (.doc, .ppt, .odt, .odp, .rtf too), one the user attached or one to make, and when asked for a document, report, letter, slide deck or presentation as a file. Read their text, comments and notes; change text keeping the formatting; reorder, copy or remove slides; add pictures, tables and charts to a deck (python-pptx); build a Word file or a deck from Markdown; merge, split or fill in PDFs; convert between them; and look at the pages before they're sent
arguments: optional the file or what to make, e.g. "a 6-slide deck from this plan"
---

# PDF, Word and PowerPoint files

`sbdoc` (on your PATH) does each job in one command. Run `sbdoc` alone for its list. A file the
user attached is at `/work/.attachments/<id>/<name>` (their message names it): never change it,
work on what `sbdoc` writes to `/work`. Notes the user added after `/documents` come first.

What's installed, and what each is for:

| Tool | For |
|---|---|
| `sbdoc` | everything below in one command each: start here |
| python-docx (`import docx`) | Word edits beyond text: paragraphs, table rows, styles |
| python-pptx (`import pptx`) | deck edits beyond text and slide order: pictures, tables, charts, text boxes, notes |
| pypdf (`import pypdf`), `qpdf` | PDFs: forms, merge, split, rotate, unlock |
| LibreOffice (`soffice`), poppler (`pdftotext`, `pdftoppm`) | what `sbdoc` converts and draws with: use `sbdoc`, not these |

Run Python as `python3 script.py`. Nothing else is installed for documents, and nothing needs installing.

## 1. Read

| To | Run |
|---|---|
| What it is: pages, size, outline or slide titles, comments, missing fonts | `sbdoc info FILE` |
| All its text (Word: headings `#`, lists, tables, comments, tracked changes; PowerPoint: slide by slide with notes; PDF: page by page) | `sbdoc text FILE` |
| Only some pages or slides | `sbdoc text FILE --pages 3-5` |
| How it looks | `sbdoc look FILE`, then open the sheet image it names (your file-reading tool shows pictures) |

**The user's comments on pages.** The app shows a document's pages, and the user comments on a
page or on a box drawn on it. Each comment is a message:

```
Feedback on report.docx, page 3, the part 10% from the left, 30% from the top, 50% wide, 12% high (`sbdoc text '/work/.attachments/1f2e3d4c5b6a/report.docx' --pages 3 --box 0.10,0.30,0.50,0.12`):

Shorten this paragraph to two sentences.
```

`slide 3` in a deck; without "the part …" and `--box` it is about the whole page. The box is x, y,
width and height as fractions of the page from its top left. Run the command first: it prints the
text in that part (none: a picture, so look with `sbdoc look FILE --pages 3`). Then do what the
comment asks on that page and nowhere else, make the file again (a new file for the user's own),
look at the page, and attach it. Several comments may come one after another: take them all, then
make one new version.

A PDF with little or no text is scanned pages: read it by looking (`sbdoc look FILE --pages 2` shows
one page at full size). There is no OCR. Quote the user's document from `sbdoc text`, never from memory.

## 2. Change

Keep the user's file as it is and write a new one (`-o /work/<name>.docx`); a file of yours may
be changed in place.

**Text, keeping all formatting** (Word and PowerPoint): `sbdoc replace FILE --find "old" --with "new"`
(repeat `--find … --with …` for more; every match changes). The find must match the text exactly
as `sbdoc text` shows it. It reports what it didn't find: then copy the exact text from `sbdoc text`
and try again with a shorter, unique piece.

**Slides**: `sbdoc slides DECK.pptx --order 3,1,2` (every slide once), `--delete 4,5`, or
`--duplicate 2` (a copy right after slide 2, without its notes). To add a slide in the user's design:
duplicate a similar slide, then change the copy's text only: `sbdoc replace DECK.pptx --pages 3 --find "old" --with "new"`
(`--pages` limits a replace to those slides; check with `sbdoc text DECK.pptx --pages 3`).

**More than text in a deck** (a picture, a table, a chart, a text box or notes on a slide of an
existing deck): python-pptx. Slides count from 0 here: `p.slides[2]` is slide 3.

```python
from pptx import Presentation
from pptx.chart.data import CategoryChartData
from pptx.enum.chart import XL_CHART_TYPE
from pptx.util import Inches, Pt

p = Presentation("/work/.attachments/a1/deck.pptx")
s = p.slides[2]
for sh in s.shapes:                              # what is on the slide, and where
    print(sh.shape_id, sh.name, sh.left, sh.top, sh.width, sh.height, sh.has_text_frame and sh.text_frame.text)

s.shapes.add_picture("/work/chart.png", Inches(7), Inches(1.8), width=Inches(5))
t = s.shapes.add_table(2, 2, Inches(0.6), Inches(4.5), Inches(6), Inches(1)).table
t.cell(0, 0).text, t.cell(0, 1).text = "Region", "Q3"
t.cell(1, 0).text, t.cell(1, 1).text = "North", "2.4M"
box = s.shapes.add_textbox(Inches(0.6), Inches(6.6), Inches(8), Inches(0.4))
box.text_frame.text = "Source: finance, October"
box.text_frame.paragraphs[0].runs[0].font.size = Pt(12)
s.notes_slide.notes_text_frame.text = "Say where the numbers come from."

data = CategoryChartData()                       # a chart: new numbers into one that's there…
data.categories = ["Q1", "Q2", "Q3"]
data.add_series("Revenue", (1.9, 2.1, 2.4))
for sh in s.shapes:
    if sh.has_chart:
        sh.chart.replace_data(data)
# …or a new one: s.shapes.add_chart(XL_CHART_TYPE.COLUMN_CLUSTERED, Inches(0.6), Inches(1.8), Inches(6), Inches(3.5), data)
p.save("/work/deck.pptx")
```

Place things inside the slide (`p.slide_width`, `p.slide_height`; 16:9 is 13.33 × 7.5 inches) and
clear of what's there (the loop prints it). Then `sbdoc look /work/deck.pptx --pages 3`. A whole
new deck is still `sbdoc pptx` from Markdown (section 3); a slide in the user's design is a
duplicate with new text (above), not a slide built shape by shape.

**More than text in Word** (a new paragraph after a heading, a table row, a style): python-docx.

```python
import docx
d = docx.Document("/work/.attachments/a1/brief.docx")
for i, p in enumerate(d.paragraphs):
    if p.text.strip() == "Budget":           # the heading to add after
        new = d.paragraphs[i + 1].insert_paragraph_before("Travel is capped at 2,000 EUR.")
        break
t = d.tables[0]; row = t.add_row(); row.cells[0].text = "Q3"; row.cells[1].text = "4.2M"
d.save("/work/brief.docx")
```

**PDF**: its text can't be edited in place. With qpdf: merge `qpdf --empty --pages a.pdf b.pdf -- out.pdf`,
some pages `qpdf in.pdf --pages . 1-3,7 -- out.pdf`, rotate `qpdf in.pdf out.pdf --rotate=+90:2`,
unlock `qpdf --decrypt --password=PW in.pdf out.pdf` (ask the user for the password). A form:
`sbdoc fields FORM.pdf` lists the fields, then write `{"Name": "Ada", "Agree": true}` to a .json
file and run `sbdoc fill FORM.pdf values.json -o /work/filled.pdf`. Different content: build the
document again (section 3) from its text.

A deck converted from a PDF, or a PDF turned into Word, comes out wrong: don't. Rebuild instead.

## 3. Make

Write Markdown, then build. Markdown it reads: `#`…`######` headings, paragraphs, `**bold**`,
`*italic*`, `` `code` ``, `[links](https://…)`, `-` and `1.` lists (indent 2 spaces per level), tables
with a `|---|` line (`---:` right-aligns), `![caption](picture.png)` alone on its line (PNG, JPEG or
GIF in your workspace; paths relative to the .md file), `> quotes`, fenced code, `---` alone on a line.

**Word**: `sbdoc docx report.md -o /work/report.docx`. One `#` heading at the top becomes the
title; `##` the sections. `---` starts a new page. To take the user's look (fonts, colours,
margins, heading styles) from a document of theirs: `--reference /work/.attachments/a1/template.docx`.

**PowerPoint**: `sbdoc pptx deck.md -o /work/deck.pptx` (`--theme dark`, `--accent "#0F766E"`,
`--size 4:3`, `--font "Calibri"`). Each slide starts with a heading:

```markdown
# Launch plan
Q3 2026, product team

## Why now
- Customers asked for it in 40% of calls
- Two competitors shipped last month
Notes: Mention the survey here.

## Revenue
| Region | Q2 | Q3 |
|---|---:|---:|
| North | 1.9M | 2.4M |

## The new screen
- One tap to reorder
![The new screen](shots/reorder.png)
```

- `#` with only a line or two under it: a title or section slide. `##`: a slide with a title.
- At most 6 bullets of under 12 words each; a slide holds bullets with pictures (side by side,
  up to 4) or bullets with one table, not a table and pictures. More than fits is shrunk and
  `sbdoc` says `Check: … split it`: split it into two slides.
- `Notes:` (to the next heading) is the speaker's notes, not on the slide.

**PDF**: build the Word file, then `sbdoc pdf /work/report.docx`. For a designed one-pager
(an invoice, a flyer, a poster) write an HTML page with its own CSS (`@page { size: A4; margin: 18mm }`,
fonts installed here: Inter, Lato, Open Sans, Montserrat, Liberation; no web fonts or remote
pictures: Switchboard's renderer, the tool's own and not yours to run, prints it offline, with
pictures from files next to it) and run
`sbdoc pdf page.html`. Any other conversion: `sbdoc convert FILE --to docx|pptx|pdf|odt`.

## 4. Look, then send

1. `sbdoc look /work/report.docx` and open the sheet. Check every page or slide: what the user
   asked for, nothing cut off, overlapping or off the slide, no empty pages, no leftover
   placeholder text, pictures and tables where they belong, readable sizes. Lines starting
   `Check:` are problems sbdoc found: fix them.
2. Fix the Markdown (or your script) and build again until it's right.
3. Send it with `switchboard_attach` (path under `/work`). attach shows you the pages once more
   before it goes; attach again with the same path to send it. Say in one line what it is.

A note that fonts are missing here means the user's document names a font this computer doesn't
have: the pages you see break a little differently than in Office. That's the rendering, not the
file: don't "fix" it, and don't swap the user's fonts unless they ask.

## 5. Don't

- Don't edit the XML inside a .docx or .pptx by hand, and don't install Python packages: use
  `sbdoc`, python-docx and python-pptx; say what you couldn't do if they can't do it.
- Don't send a file you haven't looked at, and don't describe a document you haven't read.
- Spreadsheets (.xlsx) aren't covered: ask for a CSV or read the file's XML with Python's zipfile.
