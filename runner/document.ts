// The look at a document before it goes to the user (attach): a PDF, Word or PowerPoint file an
// agent made is drawn page by page (bin/sbdoc look: LibreOffice lays out Office files, poppler
// draws the pages) and comes back to the agent as one sheet of its pages, the way record.ts shows
// a picture or a video's frames first. A file that can't be opened (damaged, a .docx that isn't
// one, protected by a password) is refused with why. Agents sent decks whose text ran off the
// slides and documents with blank pages they never looked at; the sheet makes the look one call.
//
// An image built before the document tools has no LibreOffice or poppler: the file goes as it is.

import { spawnSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { modelSees, type Result } from "./record.ts";

export const DOCUMENT = /\.(pdf|docx|pptx|doc|ppt|odt|odp|rtf)$/i;
const SBDOC = path.join(path.dirname(new URL(import.meta.url).pathname), "bin", "sbdoc");
const TIMEOUT = 200_000; // ms (a large deck through LibreOffice, under the agent's 300 s for a tool)

// Documents looked at (by content): attached again, they go.
const seen = new Set<string>();
// Documents refused once for something that may be intended (a blank page, a shape off the slide).
const warned = new Set<string>();
// The PDF each look drew a document's pages from (by content): attach sends it with the document,
// and the apps show its pages (the server's preview; core/previews.go) without making it again.
const drawn = new Map<string, { pdf: string; pages: number }>();

type Look = {
  ok: boolean;
  pdf?: string;
  error?: string;
  broken?: boolean;
  missing?: boolean;
  facts?: string;
  unit?: string;
  shown?: string;
  pages?: number;
  image?: string;
  problems?: string[];
  notes?: string[];
};

export function lookAtDocument(file: string): Look | null {
  const r = spawnSync("python3", ["-I", SBDOC, "look", file, "--json"], { encoding: "utf8", timeout: TIMEOUT, maxBuffer: 8 << 20 });
  if (r.error || r.status === null) return null; // (no python3, or it ran out of time: the file goes as it is)
  try {
    return JSON.parse(r.stdout.trim().split("\n").pop() ?? "") as Look;
  } catch {
    return null;
  }
}

function sha(file: string): string {
  return crypto.createHash("sha256").update(fs.readFileSync(file)).digest("hex");
}

// beforeAttachDocument: null to send the file; otherwise the answer instead of sending (a refusal
// for a broken document, or the look at one the agent hasn't seen yet).
export async function beforeAttachDocument(real: string, sees = modelSees(), look = lookAtDocument): Promise<Result | null> {
  if (!DOCUMENT.test(real)) return null;
  const id = sha(real);
  if (seen.has(id)) return null;
  const base = path.basename(real);
  const l = look(real);
  if (!l || l.missing) return null;
  if (!l.ok) {
    if (l.broken) return { text: `Not sent: ${base} can't be opened (${l.error}). Make it again, then attach the new one.`, isError: true };
    return null; // (a fault of the look itself: the file goes as it is)
  }
  if (l.pdf && l.pages) drawn.set(id, { pdf: l.pdf, pages: l.pages });
  const said = (l.problems ?? []).map((p) => p[0].toUpperCase() + p.slice(1) + ".").join(" ");
  const notes = (l.notes ?? []).join(" ");
  if (said && !warned.has(id)) {
    warned.add(id);
    return {
      text:
        `Not sent: ${base} (${l.facts}) looks wrong. ${said} Fix it and make it again, then attach the new one. ` +
        `If it really is what you mean to send, attach it again: then it's sent.` + (notes ? ` ${notes}` : ""),
      isError: true,
      image: sees ? l.image : undefined,
    };
  }
  if (said) return null; // (refused once, attached again on purpose)
  if (!sees || !l.image) return null; // (it can't look: the checks above are all it gets)
  seen.add(id);
  const unit = l.unit ?? "page";
  return {
    text:
      `Not sent yet: look first. Below ${l.shown?.match(/[–,]/) ? `are ${unit}s ${l.shown}` : `is ${unit} ${l.shown}`} of ${base} (${l.facts}), as the user will see ${l.pages === 1 ? "it" : "them"}. ${notes}\n` +
      `Check every ${unit}: the content the user asked for, nothing cut off, overlapping or running off the ${unit}, no empty ${unit}s or placeholder text, ` +
      `pictures and tables where they belong, readable sizes. If it's right, call attach again with the same path: then it's sent. ` +
      `If not, fix it, make it again and attach the new one.`,
    isError: false,
    image: l.image,
  };
}

// The request that sends a document carries the document and its PDF base64-encoded: together
// under the control socket's 80 MB (the server makes the PDF itself when it can't come along).
const MAX_WITH_PREVIEW = 58 << 20;
const MAX_PREVIEW = 50 << 20;

// previewFor: the preview to send with a document being attached: its page count, and the PDF the
// look drew them from (null for a PDF: it is its own). null when no look drew this content (an
// image without the document tools, a runner restarted since), or the PDF is gone or too big to
// come along: then the server makes one.
export function previewFor(real: string): { pdf: string | null; pages: number } | null {
  if (!DOCUMENT.test(real)) return null;
  const d = drawn.get(sha(real));
  if (!d) return null;
  if (path.resolve(d.pdf) === path.resolve(real)) return { pdf: null, pages: d.pages };
  try {
    const n = fs.statSync(d.pdf).size;
    if (n > MAX_PREVIEW || n + fs.statSync(real).size > MAX_WITH_PREVIEW) return null;
    return { pdf: d.pdf, pages: d.pages };
  } catch {
    return null;
  }
}
