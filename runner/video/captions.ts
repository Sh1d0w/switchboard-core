// switchboard_video: captions, built from the transcript and re-timed to the edit (a cut word is
// never captioned; a caption never runs across a cut it wasn't said across), plus the captions
// the model adds. Styles: clean (two lines of at most 42 characters, at most 17 characters a
// second, on a plate at the bottom), bold (2–4 words, heavy, the spoken word in the accent colour),
// keywords (only chosen words, big). Lines break at phrase ends, never inside a name; a caption
// moves up when a lower third or a picture-in-picture is in its place.

import { ACCENT, esc, metrics, popTags, tag, type Ev } from "./ass.ts";
import type { Graphics } from "./overlays.ts";
import { opRange, type Placed, type Project } from "./project.ts";
import { applyReplace, phrasesOf, type Phrase } from "./transcript.ts";

export type CapWord = { w: string; a: number; b: number; ph: string; src: string; srcS: number; srcE: number };
export type Cue = { a: number; b: number; text: string; lines: string[]; words: CapWord[]; added?: boolean };

export const MAX_LINE = 42;
export const MAX_CPS = 17;
const MIN_ON = 0.35;
const EARLY = 0.04;

/** A phrase's words as the captions say them: its caption-text if it has one, caption-replace applied. */
export function phraseWords(p: Project, ph: Phrase): { w: string; s: number; e: number }[] {
  const tr = p.captions.lang ? p.translations?.[p.captions.lang]?.[ph.id] : undefined;
  const fixed = tr ?? p.captionText?.[ph.id];
  const orig = ph.words.map((w) => w.w);
  let text = fixed ?? orig.join(" ");
  text = applyReplace(p, text);
  const words = text.split(/\s+/).filter(Boolean);
  if (!fixed && words.length === orig.length) return ph.words.map((w, i) => ({ w: words[i], s: w.s, e: w.e }));
  // re-spread over the phrase's time, by length (timing kept)
  const total = words.reduce((n, w) => n + w.length + 1, 0);
  let t = ph.s;
  const span = ph.e - ph.s;
  return words.map((w) => {
    const d = ((w.length + 1) / total) * span;
    const r = { w, s: t, e: t + d };
    t += d;
    return r;
  });
}

/** Every spoken word that plays, in edit time. */
export function spokenWords(p: Project, pl: Placed[]): CapWord[] {
  const out: CapWord[] = [];
  const phs = phrasesOf(p);
  if (!phs.length) return out;
  const bySrc = new Map<string, Phrase[]>();
  for (const ph of phs) (bySrc.get(ph.src) ?? bySrc.set(ph.src, []).get(ph.src)!).push(ph);
  const wordsOf = new Map<string, { w: string; s: number; e: number; ph: string }[]>();
  for (const [src, list] of bySrc) wordsOf.set(src, list.flatMap((ph) => phraseWords(p, ph).map((w) => ({ ...w, ph: ph.id }))));
  for (const s of pl) {
    if (s.hold) continue;
    const ws = wordsOf.get(s.src);
    if (!ws) continue;
    const r = s.rate || 1;
    for (const w of ws) {
      const mid = (w.s + w.e) / 2;
      if (mid < s.a || mid >= s.b) continue;
      out.push({ w: w.w, a: s.t0 + (Math.max(w.s, s.a) - s.a) / r, b: s.t0 + (Math.min(w.e, s.b) - s.a) / r, ph: w.ph, src: s.src, srcS: w.s, srcE: w.e });
    }
  }
  return out;
}

const isName = (w: string) => /^[\p{Lu}]/u.test(w);
const endsSentence = (w: string) => /[.?!…]["')\]]?$/.test(w);
const endsClause = (w: string) => /[,;:]["')\]]?$/.test(w);

/** Groups words into cues: the clean style's two lines, or the bold style's 2–4 words. */
export function group(words: CapWord[], style: "clean" | "bold" | "keywords"): Cue[] {
  const cues: Cue[] = [];
  let cur: CapWord[] = [];
  const maxChars = style === "bold" ? 22 : MAX_LINE * 2;
  const maxWords = style === "bold" ? 4 : 99;
  const flush = () => {
    if (!cur.length) return;
    cues.push({ a: cur[0].a, b: cur[cur.length - 1].b, text: cur.map((w) => w.w).join(" "), lines: [], words: cur });
    cur = [];
  };
  for (let i = 0; i < words.length; i++) {
    const w = words[i];
    const prev = cur[cur.length - 1];
    if (prev) {
      const text = cur.map((x) => x.w).join(" ");
      const gap = w.a - prev.b;
      const newPhrase = w.ph !== prev.ph;
      const cut = gap > 0.6 || Math.abs(w.srcS - prev.srcE) > 1.5 || w.src !== prev.src; // (a cut between them)
      const tooLong = text.length + 1 + w.w.length > maxChars || cur.length >= maxWords;
      const sentence = endsSentence(prev.w) && cur.length >= (style === "bold" ? 1 : 3);
      const keepName = isName(prev.w) && isName(w.w) && !endsSentence(prev.w) && !endsClause(prev.w) && !tooLong;
      if (!keepName && (cut || tooLong || sentence || (newPhrase && cur.length >= 2) || (style === "bold" && endsClause(prev.w) && cur.length >= 2))) flush();
    }
    cur.push(w);
  }
  flush();
  // timing: shown 40 ms early, on screen at least 0.35 s, no faster than 17 characters a second
  // where the next caption leaves room, never over the next one
  for (let i = 0; i < cues.length; i++) {
    const c = cues[i];
    const next = cues[i + 1];
    c.a = Math.max(0, c.a - EARLY);
    const need = Math.max(MIN_ON, style === "clean" ? c.text.length / MAX_CPS : 0);
    const room = next ? next.a - EARLY : Infinity;
    c.b = Math.min(Math.max(c.b, c.a + need), Math.max(c.b, room));
    if (next && c.b > next.a - EARLY) c.b = Math.max(c.a + 0.1, next.a - EARLY);
    c.lines = style === "clean" ? twoLines(c.text) : [c.text];
  }
  return cues;
}

/** One line, or two of about equal length (never breaking between two capitalised words). */
export function twoLines(text: string): string[] {
  if (text.length <= MAX_LINE) return [text];
  const words = text.split(" ");
  let best: string[] = [text];
  let score = Infinity;
  for (let k = 1; k < words.length; k++) {
    const l1 = words.slice(0, k).join(" ");
    const l2 = words.slice(k).join(" ");
    if (l1.length > MAX_LINE || l2.length > MAX_LINE) continue;
    let s = Math.abs(l1.length - l2.length);
    if (isName(words[k - 1]) && isName(words[k])) s += 100;
    if (endsClause(words[k - 1]) || endsSentence(words[k - 1])) s -= 8;
    if (s < score) (score = s), (best = [l1, l2]);
  }
  return best;
}

/** The captions of the edit (transcript and added), as cues. */
export function cues(p: Project, pl: Placed[]): Cue[] {
  const out: Cue[] = [];
  const mode = p.captions.mode;
  if (mode !== "off") {
    let words = spokenWords(p, pl);
    if (p.captions.style === "keywords") {
      const want = new Set((p.captions.words ?? []).map((w) => norm(w)));
      words = words.filter((w) => want.has(norm(w.w)));
      for (const w of words) out.push({ a: w.a - EARLY, b: Math.max(w.b + 0.6, w.a + 0.8), text: w.w.replace(/[,.;:!?]+$/, ""), lines: [w.w.replace(/[,.;:!?]+$/, "")], words: [w] });
    } else out.push(...group(words, p.captions.style));
  }
  for (const o of p.ops) {
    if (o.op !== "caption") continue;
    const r = opRange(pl, o);
    if (!r) continue;
    out.push({ a: r[0], b: Math.max(r[1], r[0] + MIN_ON), text: o.text, lines: p.captions.style === "bold" ? [o.text] : twoLines(o.text), words: [], added: true });
  }
  return out.sort((x, y) => x.a - y.a);
}

export const norm = (w: string) => w.toLowerCase().replace(/[^\p{L}\p{N}']/gu, "");

/** The libass events for the captions, moved up where a lower third or a picture-in-picture is. */
export function captionEvents(p: Project, pl: Placed[], W: number, H: number, g: Graphics): Ev[] {
  const mode = p.captions.mode;
  const list = cues(p, pl).filter((c) => (mode === "burn" || mode === "both" ? true : c.added));
  if (!list.length) return [];
  const m = metrics(W, H);
  const vertical = H > W;
  const style = p.captions.style;
  const accent = tag.col(p.accent || ACCENT);
  // what sits in the caption zone (bottom), and when
  const busy = [
    ...p.ops.filter((o) => o.op === "text" && o.style === "lower-third").map((o) => ({ r: g.placed.get(o.id), top: o.pos ? o.pos[1] : vertical ? 0.66 : 0.73 })),
    ...g.layers.filter((l) => l.as === "pip" && l.box[1] + l.box[3] > 0.6).map((l) => ({ r: [l.a, l.b] as [number, number], top: l.box[1] })),
  ].filter((x) => x.r);
  const baseY = style === "bold" ? (vertical ? 0.66 : 0.78) : style === "keywords" ? 0.5 : 1 - 0.07;
  const out: Ev[] = [];
  for (const c of list) {
    const clash = busy.filter((x) => x.r![0] < c.b && x.r![1] > c.a);
    let y = baseY;
    if (clash.length && style !== "keywords") y = Math.min(y, Math.min(...clash.map((x) => x.top)) - 0.03);
    const an = style === "keywords" ? 5 : 2;
    const pos = `\\an${an}\\pos(${Math.round(W / 2)},${Math.round(H * y)})`;
    if (style === "bold" && c.words.length) {
      // the group, with the word being said in the accent colour
      for (let i = 0; i < c.words.length; i++) {
        const a = i === 0 ? c.a : Math.max(c.a, c.words[i].a - EARLY);
        const b = i === c.words.length - 1 ? c.b : Math.max(a + 0.05, c.words[i + 1].a - EARLY);
        // (the spoken word a touch larger, landing with a small bounce; the group pops in on its first word)
        const text = c.words.map((w, k) => (k === i ? `{\\1c${accent}\\fscx104\\fscy104\\t(0,90,0.5,\\fscx111\\fscy111)\\t(90,220,1.6,\\fscx108\\fscy108)}${esc(w.w.toUpperCase())}{\\1c&HFFFFFF&\\fscx100\\fscy100}` : esc(w.w.toUpperCase()))).join(" ");
        // (in with a short fade and a small eased pop; out with a short fade: nothing on or off in one frame)
        const len = Math.round((b - a) * 1000);
        const pop = (i === 0 ? popTags(86, 104, 260) : "") + (i === 0 || i === c.words.length - 1 ? `\\fad(${i === 0 ? Math.min(70, len / 3) | 0 : 0},${i === c.words.length - 1 ? Math.min(90, len / 3) | 0 : 0})` : "");
        out.push({ layer: 30, start: a, end: b, style: "CapBold", text: `{${pos}${pop}}${text}` });
      }
    } else if (style === "keywords") {
      out.push({ layer: 30, start: c.a, end: c.b, style: "Key", text: `{${pos}\\fad(60,120)${popTags(78, 106, 300)}}${esc(c.text.toUpperCase())}` });
    } else {
      out.push({ layer: 30, start: c.a, end: c.b, style: style === "bold" ? "CapBold" : "Cap", text: `{${pos}\\fad(${Math.min(80, ((c.b - c.a) * 1000) / 3) | 0},${Math.min(100, ((c.b - c.a) * 1000) / 3) | 0})}${c.lines.map(esc).join("\\N")}` });
    }
  }
  void m;
  return out;
}

const srtTime = (t: number, sep = ",") => {
  const ms = Math.max(0, Math.round(t * 1000));
  const h = Math.floor(ms / 3600000);
  const mi = Math.floor((ms % 3600000) / 60000);
  const s = Math.floor((ms % 60000) / 1000);
  return `${String(h).padStart(2, "0")}:${String(mi).padStart(2, "0")}:${String(s).padStart(2, "0")}${sep}${String(ms % 1000).padStart(3, "0")}`;
};

/** SubRip text of the cues (the file mode's captions: the clean style's lines, whatever is burned in). */
export function srt(list: Cue[]): string {
  return list.map((c, i) => `${i + 1}\n${srtTime(c.a)} --> ${srtTime(c.b)}\n${c.lines.join("\n")}\n`).join("\n");
}

export function vtt(list: Cue[]): string {
  return "WEBVTT\n\n" + list.map((c) => `${srtTime(c.a, ".")} --> ${srtTime(c.b, ".")}\n${c.lines.join("\n")}\n`).join("\n");
}

/** The captions as a file holds them: clean lines whatever style is burned in. */
export function fileCues(p: Project, pl: Placed[]): Cue[] {
  const saved = p.captions.style;
  p.captions.style = "clean";
  const mode = p.captions.mode;
  if (mode === "off") p.captions.mode = "file";
  try {
    return cues(p, pl);
  } finally {
    p.captions.style = saved;
    p.captions.mode = mode;
  }
}

/** Problems a model should hear about: reading speed, line length. */
export function captionWarnings(list: Cue[], clock: (t: number) => string): string[] {
  const out: string[] = [];
  for (const c of list) {
    const cps = c.text.length / Math.max(0.01, c.b - c.a);
    if (cps > MAX_CPS + 0.5 && c.lines.length <= 2 && !c.words.length) out.push(`the caption at ${clock(c.a)} needs ${cps.toFixed(0)} characters a second (over ${MAX_CPS}): shorten it or give it longer`);
    if (c.lines.some((l) => l.length > MAX_LINE)) out.push(`the caption at ${clock(c.a)} has a line over ${MAX_LINE} characters`);
  }
  return out;
}
