// switchboard_video: the project (what the tool owns), its timeline and the mapping between the
// edit's time and the sources' time.
//
// The timeline is a list of segments, each a stretch of one source (a video, a picture, a title
// card) at a rate, or a held frame. Everything laid over it (a zoom, a caption, a callout, the
// music) is anchored to a source's time, not to the edit's: a cut made earlier in the video
// doesn't move a callout off the thing it points at, and a callout on a stretch that was cut is
// found (check: "every op landed"). Each segment lasts a whole number of frames, so the pictures
// and the sound are cut at the same instants however many cuts there are.

import fs from "node:fs";
import path from "node:path";
import { fail, readJSON, ROOT, round3, writeAtomic } from "./media.ts";

export type Source = {
  id: string; // A, B, … (cards: T1, T2 …)
  kind: "video" | "image" | "audio" | "card";
  file: string; // the user's file (real path); a card: ""
  name: string;
  demux: string;
  dur: number; // seconds (a picture: 0)
  w: number;
  h: number;
  fps: number;
  audio: boolean;
  notes: string[]; // what was unusual, in words
  conform: string[]; // what ingest makes an edit-ready copy for: vfr, rotate, hdr, odd, sar
  ready?: string; // edit-ready copy (tool-made; CFR at the project's rate); absent: the file itself
  proxy?: string; // 540p copy for looking
  wav?: string; // 48 kHz stereo PCM of its sound, on the file's timestamps
  speech?: "queued" | "done" | "failed" | "none" | "off";
  card?: { text: string; sub?: string; background: string; color?: string; image?: string; frame?: Point };
  soundFrom?: { src: string; offset: number }; // sync: its sound read from another recording (at t + offset)
};

export type Seg = {
  id: string; // k1, k2 …
  src: string;
  a: number; // source seconds
  b: number;
  rate?: number; // speed (1: as recorded)
  hold?: number; // a held frame (at a) for this long; its sound is silence
  fit?: "fill" | "fit" | "blur-fill";
  push?: boolean; // a still's slow push-in
  sound?: "keep-pitch" | "mute"; // a sped-up stretch's sound
};

/** A place in a source: what an op is anchored to. */
export type Point = { src: string; t: number };

export type Op = {
  id: string;
  op: string;
  from?: Point; // a range (from/to) or a moment (from only)
  to?: Point;
  [k: string]: any;
};

export type NoteRef = {
  n: number;
  text: string;
  mark: "point" | "area" | null; // where the user marked (never a shape to draw)
  box: number[] | null; // x, y, w, h fractions of the frame: the area, or a small box round the point
  point: number[] | null; // the point marked [x, y]
  // (a project saved before marks keeps its notes' shape and an arrow's tip: read as the point)
  shape?: string | null;
  tip?: number[] | null;
  at: Point | null; // where in the sources (null: a moment that isn't in this project any more)
  to: Point | null;
  vAt: number; // the time in the version the user watched
  vTo: number | null;
  on?: number[]; // the window that version showed there, [scale, cx, cy] of the picture: the mark is on that frame (none: a version kept before the camera's path was)
};

export type Project = {
  accent?: string; // the video's one accent colour (#RRGGBB): marks, keywords, bars
  v: 1;
  name: string;
  title: string;
  aspect: string; // source, 16:9, 9:16, 1:1, 4:5
  W: number;
  H: number;
  fps: number;
  created: number;
  updated: number;
  rev: number; // +1 for each change
  looked: number; // the rev the agent last looked at (look, preview, render's sheet)
  sources: Source[];
  segs: Seg[];
  ops: Op[];
  counters: Record<string, number>;
  audio: { clean: "off" | "light" | "full"; denoise: number; loudness: number };
  captions: { mode: "off" | "burn" | "file" | "both"; style: "clean" | "bold" | "keywords"; lang?: string; pos?: string; words?: string[] };
  replace: { find: string; replace: string }[]; // caption-replace, remembered for later transcripts
  captionText: Record<string, string>; // caption-text: a phrase's words as they should read
  render?: RenderInfo;
  artifact?: string; // the video artifact this project delivers to
  delivered: { version: number; rev: number; at: number; review?: string }[];
  notes?: { artifact: string; version: number; file: string; list: NoteRef[]; answered?: boolean };
  speechHint?: string; // names for the speech engine's prompt
  reframe?: { aspect: string; focus: number[]; tracks?: Record<string, { t: number; x: number; y: number }[]> }; // the window on the subject (tracks: source times)
  transform?: { rotate?: number; flip?: string }; // the whole video's rotation and flip
  translations?: Record<string, Record<string, string>>; // caption-translate: lang → phrase id → text
};

export type RenderInfo = {
  rev: number;
  file: string;
  review: string;
  poster: string;
  reviewW?: number; // (the review copy's size: the manifest needs it)
  reviewH?: number;
  captions?: string;
  preset: string;
  duration: number;
  frames: number;
  size: number;
  checks: Check[];
  at: number;
  posterAt: number;
  W: number;
  H: number;
  fps: number;
  chapters: { t: number; title: string }[];
  timeline: string; // the timeline this render was made from (for the version)
};

export type Check = { name: string; ok: boolean; blocking: boolean; text: string; at?: number[] };

export const NAME_RE = /^[a-z0-9][a-z0-9_-]{0,39}$/;

export const dirOf = (name: string) => path.join(ROOT(), name);
export const fileOf = (name: string) => path.join(dirOf(name), "project.json");

export function projectName(v: unknown): string {
  const s = String(v ?? "")
    .trim()
    .toLowerCase();
  if (!NAME_RE.test(s)) fail('give the project a name (project: lower case letters, digits, - and _, e.g. "launch-talk"; it\'s its folder: /work/.scratch/video/<project>/)');
  return s;
}

export function load(name: string): Project {
  const f = fileOf(name);
  if (!fs.existsSync(f)) {
    const have = list();
    fail(`no project "${name}"${have.length ? `. Projects here: ${have.join(", ")}` : ""}. Start one with action "new" and the video files.`);
  }
  return JSON.parse(fs.readFileSync(f, "utf8"));
}

export function list(): string[] {
  try {
    return fs.readdirSync(ROOT()).filter((d) => NAME_RE.test(d) && fs.existsSync(fileOf(d)));
  } catch {
    return [];
  }
}

export function save(p: Project) {
  p.updated = Date.now();
  writeAtomic(fileOf(p.name), JSON.stringify(p));
}

/** Keeps the project as it is now, for undo (the last 40). */
export function snapshot(p: Project, what: string) {
  const d = path.join(dirOf(p.name), "history");
  fs.mkdirSync(d, { recursive: true });
  const have = fs.readdirSync(d).filter((f) => /^\d{5,}\.json$/.test(f)).sort();
  const n = have.length ? Number(have[have.length - 1].slice(0, -5)) + 1 : 1;
  writeAtomic(path.join(d, `${String(n).padStart(5, "0")}.json`), JSON.stringify({ what, p }));
  const all = fs.readdirSync(d).filter((f) => /^\d{5,}\.json$/.test(f)).sort();
  for (const f of all.slice(0, Math.max(0, all.length - 40))) fs.rmSync(path.join(d, f), { force: true });
}

export function history(name: string): { file: string; what: string }[] {
  const d = path.join(dirOf(name), "history");
  try {
    return fs
      .readdirSync(d)
      .filter((f) => f.endsWith(".json"))
      .sort()
      .map((f) => ({ file: path.join(d, f), what: readJSON<any>(path.join(d, f), {}).what ?? "" }));
  } catch {
    return [];
  }
}

export function nextId(p: Project, prefix: string): string {
  const n = (p.counters[prefix] = (p.counters[prefix] ?? 0) + 1);
  return `${prefix}${n}`;
}

export const srcOf = (p: Project, id: string): Source => p.sources.find((s) => s.id === id) ?? fail(`no source ${id}`);

// ---------------------------------------------------------------- the timeline

export type Placed = Seg & { t0: number; t1: number; f0: number; n: number };

/** Frames a segment lasts on the timeline. */
export function segFrames(s: Seg, fps: number): number {
  if (s.hold) return Math.max(1, Math.round(s.hold * fps));
  return Math.max(1, Math.round(((s.b - s.a) / (s.rate || 1)) * fps));
}

/** The segments with their place on the timeline (whole frames). */
export function place(p: Project): Placed[] {
  let f = 0;
  return p.segs.map((s) => {
    const n = segFrames(s, p.fps);
    const r: Placed = { ...s, f0: f, n, t0: f / p.fps, t1: (f + n) / p.fps };
    f += n;
    return r;
  });
}

export const duration = (pl: Placed[]) => (pl.length ? pl[pl.length - 1].t1 : 0);

/** The source and its time at an edit time (the last frame at the end). */
export function toSource(pl: Placed[], t: number): { seg: Placed; idx: number; point: Point } {
  if (!pl.length) fail("the timeline is empty");
  const end = duration(pl);
  const tt = Math.max(0, Math.min(t, end - 1e-6));
  let lo = 0;
  let hi = pl.length - 1;
  while (lo < hi) {
    const mid = (lo + hi + 1) >> 1;
    if (pl[mid].t0 <= tt + 1e-9) lo = mid;
    else hi = mid - 1;
  }
  const s = pl[lo];
  // (a card or a still runs its own clock: a hold whose b is past its a; a held frame stays on a)
  const st = s.hold ? (s.b > s.a ? s.a + (tt - s.t0) : s.a) : s.a + (tt - s.t0) * (s.rate || 1);
  return { seg: s, idx: lo, point: { src: s.src, t: round3(Math.min(st, s.b)) } };
}

/** Every edit time a source time plays at (a stretch used twice plays twice). */
export function toEditAll(pl: Placed[], pt: Point): number[] {
  const out: number[] = [];
  for (const s of pl) {
    if (s.src !== pt.src || (s.hold && !(s.b > s.a))) continue;
    if (s.hold) {
      if (pt.t >= s.a - 1e-6 && pt.t <= s.b + 1e-6) out.push(s.t0 + Math.max(0, Math.min(s.b, pt.t) - s.a));
      continue;
    }
    if (pt.t >= s.a - 1e-6 && pt.t <= s.b + 1e-6) out.push(s.t0 + Math.max(0, Math.min(s.b, pt.t) - s.a) / (s.rate || 1));
  }
  return out;
}

/**
 * Where a point plays: its edit time when it is in the edit; otherwise, with near set, the nearest
 * edit time of its source in that direction (a start that was cut: the first frame after it that
 * still plays), else null.
 */
export function toEdit(pl: Placed[], pt: Point | null | undefined, near: "after" | "before" | null = null, limit = Infinity): number | null {
  if (!pt) return null;
  const all = toEditAll(pl, pt);
  if (all.length) return all[0];
  if (!near) return null;
  let best: { d: number; t: number } | null = null;
  for (const s of pl) {
    if (s.src !== pt.src || s.hold) continue;
    if (near === "after" && s.a > pt.t && s.a - pt.t <= limit && (!best || s.a - pt.t < best.d)) best = { d: s.a - pt.t, t: s.t0 };
    if (near === "before" && s.b < pt.t && pt.t - s.b <= limit && (!best || pt.t - s.b < best.d)) best = { d: pt.t - s.b, t: s.t1 };
  }
  return best ? best.t : null;
}

/** An op's place on the timeline now: [from, to] in edit seconds, or null when what it was on is gone. */
export function opRange(pl: Placed[], o: Op): [number, number] | null {
  if (!o.from) return [0, duration(pl)];
  if (!o.to) {
    const t = toEdit(pl, o.from);
    return t === null ? null : [t, t];
  }
  const span = o.to.src === o.from.src ? Math.max(0, o.to.t - o.from.t) : Infinity;
  const a = toEdit(pl, o.from, "after", span);
  let b = toEdit(pl, o.to, "before", span);
  if (a === null || b === null) return null;
  // (the end as the edit plays it: the last frame of its stretch)
  if (b < a) {
    // the range runs across a reorder (its end plays first): from its start to the end of that stretch
    const seg = toSource(pl, a).seg;
    b = seg.t1;
  }
  return [a, b];
}

/** The text a model reads for a range: 0:12.0–0:15.5. */
export const spanText = (r: [number, number] | null, clock: (t: number) => string) => (r ? (r[1] - r[0] < 0.001 ? clock(r[0]) : `${clock(r[0])}–${clock(r[1])}`) : "(cut)");

// ---------------------------------------------------------------- editing the segments

/** Splits the segment that plays at edit time t there (on a frame), returning the index of the segment that starts at t. */
export function splitAt(p: Project, t: number): number {
  const pl = place(p);
  const end = duration(pl);
  if (t <= 1e-9) return 0;
  if (t >= end - 1e-9) return p.segs.length;
  const f = Math.round(t * p.fps);
  const i = pl.findIndex((s) => s.f0 <= f && f < s.f0 + s.n);
  const s = pl[i];
  if (f === s.f0) return i;
  const k = f - s.f0; // frames into it
  const seg = p.segs[i];
  if (seg.hold) {
    const left = { ...seg, hold: k / p.fps };
    const right = { ...seg, id: nextId(p, "k"), hold: (s.n - k) / p.fps };
    if (seg.b > seg.a) {
      left.b = round3(seg.a + k / p.fps);
      right.a = left.b;
    }
    p.segs.splice(i, 1, left, right);
    return i + 1;
  }
  const at = round3(seg.a + (k / p.fps) * (seg.rate || 1));
  const left = { ...seg, b: at };
  const right = { ...seg, id: nextId(p, "k"), a: at };
  p.segs.splice(i, 1, left, right);
  return i + 1;
}

/** Removes edit time [a, b) (whole frames) and closes the gap. */
export function removeRange(p: Project, a: number, b: number) {
  const i = splitAt(p, a);
  const j = splitAt(p, b);
  p.segs.splice(i, j - i);
}

/** Merges neighbouring segments that continue each other (left after a cut that was undone by a keep). */
export function tidy(p: Project) {
  const out: Seg[] = [];
  for (const s of p.segs) {
    const prev = out[out.length - 1];
    if (prev && !prev.hold && !s.hold && prev.src === s.src && (prev.rate || 1) === (s.rate || 1) && Math.abs(prev.b - s.a) < 0.0005 && prev.fit === s.fit && !s.push && !prev.push) prev.b = s.b;
    else out.push(s);
  }
  p.segs = out.filter((s) => s.hold ? s.hold > 0.0005 : s.b - s.a > 0.0005);
}

/** The timeline as stored with a render or version: what notes and later versions map through. */
export function timelineOf(p: Project) {
  return { fps: p.fps, W: p.W, H: p.H, segs: place(p).map((s) => ({ src: s.src, a: s.a, b: s.b, rate: s.rate, hold: s.hold, t0: s.t0, t1: s.t1 })), ops: p.ops.filter((o) => o.op === "zoom" || o.op === "crop" || o.op === "reframe") };
}

export function newProject(name: string, title: string, aspect: string): Project {
  return {
    v: 1, name, title, aspect, W: 1920, H: 1080, fps: 30, created: Date.now(), updated: Date.now(), rev: 1, looked: 0,
    sources: [], segs: [], ops: [], counters: {},
    audio: { clean: "full", denoise: 10, loudness: -14 },
    captions: { mode: "off", style: "clean" },
    replace: [], captionText: {}, delivered: [],
  };
}

/**
 * Changes the project as stored now (load, fn, save) under its own short lock, so a background
 * job's result and an edit made meanwhile both stay. fn returns false to leave it unsaved.
 */
export function update<T>(name: string, fn: (p: Project) => T | false): T | false {
  const d = path.join(dirOf(name), ".lock");
  const until = Date.now() + 20_000;
  for (;;) {
    try {
      fs.mkdirSync(d);
      break;
    } catch (e: any) {
      if (e?.code !== "EEXIST") throw e;
      try {
        if (Date.now() - fs.statSync(d).mtimeMs > 30_000) fs.rmSync(d, { recursive: true, force: true });
      } catch {}
      if (Date.now() > until) throw new Error("the project is busy (another call is saving it): try again");
      Atomics.wait(new Int32Array(new SharedArrayBuffer(4)), 0, 0, 50);
    }
  }
  try {
    const p = load(name);
    const r = fn(p);
    if (r !== false) save(p);
    return r;
  } finally {
    fs.rmSync(d, { recursive: true, force: true });
  }
}

/** Copies what a background job learned about the sources (ready copies, proxies, sound) into p. */
export function mergeSources(p: Project, from: Source[]) {
  for (const s of p.sources) {
    const f = from.find((x) => x.id === s.id && x.file === s.file);
    if (!f) continue;
    for (const k of ["ready", "proxy", "wav", "speech", "conform", "notes"] as const) if (f[k] !== undefined) (s as any)[k] = f[k];
  }
}
