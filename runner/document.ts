// The look at a document before it goes to the user (attach): a PDF, Word or PowerPoint file an
// agent made is drawn page by page (bin/sbdoc look: LibreOffice lays out Office files, poppler
// draws the pages) and comes back to the agent as one sheet of its pages, the way record.ts shows
// a picture or a video's frames first. Agents sent decks whose text ran off the slides and
// documents with blank pages they never looked at; the sheet makes the look one call.
//
// What is never sent: a file that isn't what its name says (a .docx that is no zip, a .pdf
// without %PDF, an empty file, a zip that fails its checksums): the agent makes it again.
// What is refused once, and sent when attached again: a blank page, a shape off the slide, and a
// file LibreOffice or poppler couldn't open (they can be wrong about a file Office opens, and an
// agent must never be left unable to send the user's own file back).
// What goes without a look: a file protected by a password (there is nothing to draw), a model
// without vision, a look that ran out of time, and an image built before the document tools
// (no LibreOffice or poppler). So attach sends any document by the third call at the latest.

import { spawnSync } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { modelSees, type Result } from "./record.ts";

export const DOCUMENT = /\.(pdf|docx|pptx|doc|ppt|odt|odp|rtf)$/i;
const SBDOC = path.join(path.dirname(new URL(import.meta.url).pathname), "bin", "sbdoc");
// ms: sbdoc gives its look 170 s in all (LOOK_BUDGET) and then says so; this is the backstop,
// under the agent's 300 s for a tool. sbdoc stops LibreOffice and clears up when it's told to end.
const TIMEOUT = 200_000;
const KNOWN = 2000; // documents remembered (the sets below are per runner, which lives as long as the chat's container)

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
  unsure?: boolean;
  locked?: boolean;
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
  // (file is absolute, from attach's realpath: never an option. "--" all the same.)
  const r = spawnSync("python3", ["-I", SBDOC, "look", "--json", "--", file], { encoding: "utf8", timeout: TIMEOUT, killSignal: "SIGTERM", maxBuffer: 8 << 20 });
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

function remember(set: Set<string>, id: string) {
  if (set.size >= KNOWN) set.delete(set.values().next().value as string); // (the oldest)
  set.add(id);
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
    if (!l.broken || l.locked) return null; // (a fault of the look itself, or a password: the file goes as it is)
    if (!l.unsure) return { text: `Not sent: ${base} can't be opened (${l.error}). Make it again, then attach the new one.`, isError: true };
    if (warned.has(id)) return null; // (refused once, attached again on purpose)
    remember(warned, id);
    return {
      text:
        `Not sent: ${base} couldn't be opened here (${l.error}). If you made it, it's damaged: make it again, then attach the new one. ` +
        `If it's the user's own file, or you know it opens in Word, PowerPoint or a PDF reader, attach it again: then it's sent.`,
      isError: true,
    };
  }
  if (l.pdf && l.pages) {
    if (drawn.size >= KNOWN && !drawn.has(id)) drawn.delete(drawn.keys().next().value as string); // (the oldest)
    drawn.set(id, { pdf: l.pdf, pages: l.pages });
  }
  const said = (l.problems ?? []).map((p) => p[0].toUpperCase() + p.slice(1) + ".").join(" ");
  const notes = (l.notes ?? []).join(" ");
  if (said && !warned.has(id)) {
    remember(warned, id);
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
  remember(seen, id);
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

// The document itself is streamed to the server (mcp.ts: PUT /blob, any size the server takes);
// only its PDF rides in the attach call, base64-encoded: 50 MB of it is 67 MB there, under the
// control socket's 80 MB, and what the server keeps as a preview at most (core/previews.go). A
// larger one doesn't come along: the server makes the PDF itself.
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
    if (n > MAX_PREVIEW) return null;
    return { pdf: d.pdf, pages: d.pages };
  } catch {
    return null;
  }
}
