// switchboard_video: what was said, per source (speech.ts makes it): words with their times in the
// source, grouped into phrases with ids (P001 …, numbered across the sources in their order).

import fs from "node:fs";
import path from "node:path";
import { readJSON } from "./media.ts";
import type { Project, Source } from "./project.ts";
import { srcDir } from "./ingest.ts";

export type Word = { w: string; s: number; e: number; p?: number; gap?: number; relisten?: number };
export type Phrase = {
  id: string; // P012 (numbered across the project)
  src: string;
  s: number;
  e: number;
  text: string;
  words: Word[];
  flags: string[]; // filler, stutter, false start, retake of P007, retake->P009, unfinished, trails off
  loud?: number;
};
export type SpeechFile = {
  lang: string;
  model: string;
  secs: number; // how long it took
  dur: number;
  words: Word[];
  phrases: Omit<Phrase, "id" | "src">[];
  floor: number; // room tone, dBFS
  speech: number; // loud speech, dBFS
  relistened?: number;
};

export const speechFile = (p: Project, s: Source) => path.join(srcDir(p, s), "speech.json");

export function speechOf(p: Project, s: Source): SpeechFile | null {
  const f = speechFile(p, s);
  return fs.existsSync(f) ? readJSON<SpeechFile | null>(f, null) : null;
}

/** Every phrase of the project, with its id (only sources whose speech is done; numbered in source order). */
export function phrasesOf(p: Project): Phrase[] {
  const out: Phrase[] = [];
  let n = 0;
  for (const s of p.sources) {
    if (s.kind !== "video" && s.kind !== "audio") continue;
    const sp = s.speech === "done" ? speechOf(p, s) : null;
    if (!sp) {
      // (numbers stay as they'll be: a source not transcribed yet holds the ones after it back)
      if (s.speech === "queued") break;
      continue;
    }
    for (const ph of sp.phrases) {
      n++;
      out.push({ ...ph, id: `P${String(n).padStart(3, "0")}`, src: s.id, text: applyReplace(p, ph.text) });
    }
  }
  return out;
}

/** caption-replace, applied to what the transcript shows (a misheard name, fixed everywhere). */
export function applyReplace(p: Project, text: string): string {
  let t = text;
  for (const r of p.replace ?? []) {
    if (!r.find) continue;
    const re = new RegExp(`(?<![\\p{L}\\p{N}])${r.find.replace(/[.*+?^${}()|[\]\\]/g, "\\$&")}(?![\\p{L}\\p{N}])`, "giu");
    t = t.replace(re, () => r.replace); // (as written: "$&" in a replacement is two characters, not the match)
  }
  return t;
}
