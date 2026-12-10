// switchboard_video: how a model names a time or a place without typing numbers it can point at.
// A time: seconds (34.6), a clock ("0:34.6", "1:02:03.5"), "start", "end", a phrase or one of its
// words ("P012", "P012.w3"), a range of phrases ("P012-P015"), or one of the user's notes ("N2").
// A place: a note ("N2"), a named place ("center", "top-right", "lower-third" …) or four fractions
// [x, y, w, h] of the frame.

import { cropAt, fromPicture, toPicture, windowAt } from "./camera.ts";
import { clock, fail, round3 } from "./media.ts";
import { cameraOf } from "./overlays.ts";
import { duration, place, toEdit, toSource, type NoteRef, type Placed, type Point, type Project } from "./project.ts";
import { phrasesOf, type Phrase } from "./transcript.ts";

export type Ctx = { p: Project; pl: Placed[]; inSource?: string; phrases?: Phrase[] };

export const ctxOf = (p: Project, inArg?: unknown, source?: unknown): Ctx => {
  const c: Ctx = { p, pl: place(p) };
  if (String(inArg ?? "edit") === "source") {
    const s = String(source ?? p.sources.find((x) => x.kind === "video")?.id ?? "A").toUpperCase();
    if (!p.sources.some((x) => x.id === s)) fail(`no source ${s}: the sources are ${p.sources.map((x) => x.id).join(", ")}`);
    c.inSource = s;
  }
  return c;
};

const phrases = (c: Ctx) => (c.phrases ??= phrasesOf(c.p));

export function findPhrase(c: Ctx, id: string): Phrase {
  const ph = phrases(c).find((x) => x.id === id);
  if (!ph) {
    if (!phrases(c).length) fail(`there are no phrase ids yet: call transcript first (it waits for speech to text), then use the ids it shows`);
    fail(`no phrase ${id}: the phrases are P001–${phrases(c)[phrases(c).length - 1].id}`);
  }
  return ph!;
}

/** A source time for a phrase or word reference (start or end). */
function phrasePoint(c: Ctx, ref: string, end: boolean): Point {
  const m = /^(P\d{3,})(?:\.w(\d+))?$/.exec(ref);
  if (!m) fail(`"${ref}" isn't a phrase or word id (P012, P012.w3)`);
  const ph = findPhrase(c, m![1]);
  if (m![2]) {
    const k = Number(m![2]);
    const w = ph.words[k - 1];
    if (!w) fail(`${ph.id} has ${ph.words.length} words: ${ref} isn't one`);
    return { src: ph.src, t: end ? w.e : w.s };
  }
  return { src: ph.src, t: end ? ph.e : ph.s };
}

function note(c: Ctx, ref: string) {
  const n = Number(ref.slice(1));
  const list = c.p.notes?.list ?? [];
  const x = list.find((y) => y.n === n);
  if (!x) fail(list.length ? `no note ${ref}: the notes are N1–N${list.length}` : `no notes loaded: call notes with the user's .sbnotes.json file first`);
  return x!;
}

/** The edit time a value names. role: a range's start (from/at) or its end (to). */
export function timeOf(c: Ctx, v: unknown, role: "from" | "to" | "at", what: string = role): number {
  const end = duration(c.pl);
  if (typeof v === "number") {
    if (!isFinite(v)) fail(`${what} must be a time`);
    if (c.inSource) {
      const t = toEdit(c.pl, { src: c.inSource, t: v });
      if (t === null) fail(`${what} ${v} (in source ${c.inSource}) isn't in the edit any more: it was cut`);
      return t!;
    }
    if (v < -0.0005) fail(`${what} ${v} is before the start`);
    if (v > end + 0.0005) fail(`${what} ${round3(v)} is past the end (${round3(end)}). Did you mean ${round3(end)}?`);
    return Math.min(Math.max(0, v), end);
  }
  const s = String(v ?? "").trim();
  if (!s) fail(`give ${what}`);
  if (s === "start") return 0;
  if (s === "end") return end;
  if (/^-?\d+(\.\d+)?$/.test(s)) return timeOf(c, Number(s), role, what);
  const ck = /^(?:(\d+):)?(\d{1,2}):(\d{1,2}(?:\.\d+)?)$/.exec(s);
  if (ck) return timeOf(c, Number(ck[1] ?? 0) * 3600 + Number(ck[2]) * 60 + Number(ck[3]), role, what);
  if (/^N\d+$/.test(s)) {
    const n = note(c, s);
    const pt = role === "to" ? n.to ?? n.at : n.at;
    const t = toEdit(c.pl, pt);
    if (t === null) fail(`${s} is on a moment that isn't in the edit any more (it was cut)`);
    return t!;
  }
  if (/^P\d{3,}-P\d{3,}$/.test(s)) return timeOf(c, s.split("-")[role === "to" ? 1 : 0], role, what);
  if (/^P\d{3,}/.test(s)) {
    const pt = phrasePoint(c, s, role === "to");
    const t = toEdit(c.pl, pt, role === "to" ? "before" : "after", 0.6);
    if (t === null) fail(`${s} isn't in the edit (it was cut)`);
    return t!;
  }
  fail(`${what}: "${s}" isn't a time. Give seconds (34.6), a clock ("0:34.6"), a phrase ("P012", "P012.w3"), a note ("N2"), "start" or "end"`);
  return 0;
}

/** A range [from, to] in edit seconds from from/to, at + for, phrases, words, or a note. */
export function rangeOf(c: Ctx, a: any, dflt?: { for?: number; whole?: boolean }): [number, number] {
  if (a.phrases !== undefined || a.words !== undefined) {
    // (a note and phrases name two moments: the phrase would win unseen, and a note's change starts at its own)
    const n = [a.at, a.from, a.to].find((v) => typeof v === "string" && /^N\d+$/.test(v.trim()));
    if (n !== undefined)
      fail(`${n.trim()} and ${a.phrases !== undefined ? "phrases" : "words"} name two moments: give ${a.at !== undefined ? "at" : "from"}: "${n.trim()}" alone (the change starts at the note's moment), or the phrase alone when the note's words ask for it ("when I say …")`);
    const ref = String(a.phrases ?? a.words);
    const [x, y] = ref.includes("-") ? ref.split("-") : [ref, ref];
    const from = timeOf(c, x, "from", "phrases");
    // with for: from where it starts, that long ("circle it at that word, 2.6 s"; for was dropped)
    if (a.for !== undefined) {
      const f = Number(a.for);
      if (!(f > 0)) fail("for must be a number of seconds over 0");
      return [from, Math.min(duration(c.pl), from + f)];
    }
    return [from, timeOf(c, y, "to", "phrases")];
  }
  const noteRange = (v: unknown) => isRangeNote(c, v);
  if (a.from !== undefined || a.to !== undefined) {
    if (a.from !== undefined && a.to === undefined && noteRange(a.from)) return [timeOf(c, a.from, "from"), timeOf(c, a.from, "to")];
    const from = a.from === undefined ? 0 : timeOf(c, a.from, "from", "from");
    const to = a.to === undefined ? (dflt?.for ? Math.min(duration(c.pl), from + dflt.for) : duration(c.pl)) : timeOf(c, a.to, "to", "to");
    if (to < from - 0.0005) fail(`to (${clock(to)}) is before from (${clock(from)})`);
    return [from, to];
  }
  if (a.at !== undefined) {
    if (noteRange(a.at) && a.for === undefined) return [timeOf(c, a.at, "from"), timeOf(c, a.at, "to")];
    const at = timeOf(c, a.at, "at", "at");
    const f = a.for !== undefined ? Number(a.for) : dflt?.for;
    if (f === undefined) return [at, at];
    if (!(f > 0)) fail("for must be a number of seconds over 0");
    return [at, Math.min(duration(c.pl), at + f)];
  }
  if (dflt?.whole) return [0, duration(c.pl)];
  fail("give from and to (or at and for, or phrases)");
  return [0, 0];
}

/** Whether a value names a note that marks a range (its change covers the range). */
export const isRangeNote = (c: Ctx, v: unknown): boolean => typeof v === "string" && /^N\d+$/.test(v.trim()) && !!note(c, v.trim()).to;

/** The points in the sources a range of the edit is anchored to. */
export function anchor(c: Ctx, r: [number, number]): { from: Point; to: Point } {
  const from = toSource(c.pl, r[0]).point;
  if (r[1] - r[0] < 0.5 / c.p.fps) return { from, to: from };
  // (the end inside the stretch that plays just before it: at a cut, not the next stretch's start)
  const { seg } = toSource(c.pl, r[1] - 0.25 / c.p.fps);
  const t = seg.hold ? seg.a : Math.min(seg.b, seg.a + (r[1] - seg.t0) * (seg.rate || 1));
  return { from, to: { src: seg.src, t: round3(t) } };
}

const PLACES: Record<string, number[]> = {
  center: [0.35, 0.3, 0.3, 0.4], "top-left": [0.05, 0.05, 0.3, 0.3], "top-right": [0.65, 0.05, 0.3, 0.3], "bottom-left": [0.05, 0.65, 0.3, 0.3],
  "bottom-right": [0.65, 0.65, 0.3, 0.3], "lower-third": [0.05, 0.66, 0.9, 0.28], "top-third": [0.05, 0.05, 0.9, 0.28], "left-half": [0, 0, 0.5, 1],
  "right-half": [0.5, 0, 0.5, 1], full: [0, 0, 1, 1], top: [0.2, 0.05, 0.6, 0.25], bottom: [0.2, 0.7, 0.6, 0.25], left: [0.05, 0.3, 0.3, 0.4], right: [0.65, 0.3, 0.3, 0.4],
};
export const PLACE_NAMES = Object.keys(PLACES);

const clamp01 = (x: number) => Math.max(0, Math.min(1, x));

/** A box [x, y, w, h] in fractions of the frame. at: when the op that takes it starts (a note's mark is read through the camera there). */
export function boxOf(c: Ctx, v: unknown, what = "box", space: Space = "frame", at?: number): number[] {
  if (Array.isArray(v)) {
    if (v.length !== 4 || v.some((x) => typeof x !== "number" || !isFinite(x))) fail(`${what} must be [x, y, w, h], fractions of the frame (0–1), a note ("N2") or a place (${PLACE_NAMES.join(", ")})`);
    let [x, y, w, h] = v as number[];
    if ([x, y, w, h].some((q) => q > 1.0001 || q < -0.0001)) fail(`${what} [${v.join(", ")}]: give fractions of the frame (0–1), not pixels`);
    // (inside the frame, at least half a percent a side: a box at the very edge is moved in, not made empty)
    w = Math.max(0.005, Math.min(1, w));
    h = Math.max(0.005, Math.min(1, h));
    x = Math.min(clamp01(x), 1 - w);
    y = Math.min(clamp01(y), 1 - h);
    return [x, y, w, h].map(round3);
  }
  const s = String(v ?? "").trim();
  if (/^N\d+$/.test(s)) {
    const n = note(c, s);
    if (n.box) return seen(c, n, n.box, space, at);
    const pt = n.point ?? n.tip;
    if (pt) return seen(c, n, [Math.min(0.9, clamp01(pt[0] - 0.05)), Math.min(0.9, clamp01(pt[1] - 0.05)), 0.1, 0.1].map(round3), space, at);
    fail(`${s} has no mark on the picture (it's a note about a time only): give a box or a place`);
  }
  const p = PLACES[s];
  if (!p) fail(`${what} "${s}" isn't a place: give [x, y, w, h] fractions, a note ("N2") or one of ${PLACE_NAMES.join(", ")}`);
  return p;
}

/** A point [x, y] in fractions: a note's point (an area's centre), a box's centre, or two fractions. */
export function pointOf(c: Ctx, v: unknown, what = "point", space: Space = "frame", at?: number): number[] {
  if (Array.isArray(v) && v.length === 2 && v.every((x) => typeof x === "number" && isFinite(x))) {
    if ((v as number[]).some((q) => q > 1.0001 || q < -0.0001)) fail(`${what}: give fractions of the frame (0–1), not pixels`);
    return (v as number[]).map((x) => round3(clamp01(x)));
  }
  if (typeof v === "string" && /^N\d+$/.test(v.trim())) {
    const n = note(c, v.trim());
    const pt = n.point ?? n.tip;
    if (pt) return seen(c, n, pt, space, at);
  }
  const b = boxOf(c, v, what, space, at);
  return [round3(b[0] + b[2] / 2), round3(b[1] + b[3] / 2)];
}

/**
 * Where a note's mark is to be read: on the "frame" as the edit shows it now (what is drawn over
 * the frame: a callout, a blur, text), on the "picture" (a crop, a reframe's subject) or in the
 * "crop" there now (a zoom's box and point). Now: when the op starts (a callout the note's words
 * put at another moment is drawn on the frame of that moment), else the note's moment.
 */
export type Space = "frame" | "picture" | "crop";

/**
 * A note's box or point, marked on the frame its version showed, in the space asked for: through
 * the window the mark was made in (the version's camera, notes.ts) to the picture, and from there
 * to the frame or the crop of the edit as it is now. So a mark made on a zoomed frame stays on the
 * thing marked, zoomed then or now or neither. A note without its window (a version kept before
 * the camera's path was) is read as it was marked.
 */
function seen(c: Ctx, n: NoteRef, v: number[], space: Space, at?: number): number[] {
  if (!n.on) return v;
  const pic = toPicture({ scale: n.on[0], cx: n.on[1], cy: n.on[2] }, v);
  const t = at ?? (n.at ? toEdit(c.pl, n.at) : null);
  if (space === "picture" || t === null) return pic;
  const cam = cameraOf(c.p, c.pl);
  // (just inside the stretch that starts there: an op that starts with a zoom is on its first frame)
  const out = fromPicture(space === "crop" ? cropAt(cam, t + 1e-4) : windowAt(cam, t + 1e-4), pic);
  // (kept in the frame: what is partly out of it now is moved in)
  const [w, h] = out.length === 4 ? [Math.min(1, out[2]), Math.min(1, out[3])] : [0, 0];
  return [Math.min(clamp01(out[0]), 1 - w), Math.min(clamp01(out[1]), 1 - h), ...(out.length === 4 ? [w, h] : [])];
}
