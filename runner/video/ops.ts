// switchboard_video: edit's operations. Each is checked before anything changes; a call's ops are
// applied in order to a copy of the project and saved together (all or none), after a snapshot
// for undo. Ops that last are anchored to the sources (from/to points), so a later cut, move or
// insert carries them along; cut-like ops change the segments.

import { byPhrase, snapRange } from "./speech.ts";
import path from "node:path";
import { TEXT_LIMITS } from "./ass.ts";
import { EASE_MIN, easeFor, steadyWindow, toPicture, windowAt } from "./camera.ts";
import { cameraOf } from "./overlays.ts";
import { clock, fail, round3, secs } from "./media.ts";
import { duration, nextId, opRange, place, removeRange, splitAt, tidy, toEdit, toSource, type Op, type Project, type Seg, type Source } from "./project.ts";
import { anchor, boxOf, ctxOf, isRangeNote, pointOf, rangeOf, timeOf, type Ctx } from "./refs.ts";
import { zoomCap } from "./render.ts";
import { pictureOf, readSource } from "./ingest.ts";
import { grayFrame, roomOf, windowOf } from "./room.ts";
import { applyMore, followSeen, meanColor, MORE } from "./ops2.ts";

export type Applied = { lines: string[]; warnings: string[]; ingest: boolean };

type Spec = { fields: string[]; prefix?: string; does: string };

/** Each op's fields (an unknown field is an error naming these, so a typo can't pass silently). */
export const OPS: Record<string, Spec> = {
  cut: { fields: ["from", "to", "phrases", "words", "at", "for", "exact", "in", "source"], does: "removes a stretch and closes the gap" },
  keep: { fields: ["ranges", "phrases", "exact", "in", "source"], does: "keeps only these stretches, in this order" },
  trim: { fields: ["start", "end", "in", "source"], does: "tops and tails: the video starts at start and ends at end" },
  insert: { fields: ["file", "at", "as", "for", "fit", "corner", "size", "from", "to", "in", "source", "push"], prefix: "i", does: "puts a video or picture in: as a clip, a cutaway, a picture-in-picture, or an image" },
  zoom: { fields: ["from", "to", "at", "for", "phrases", "box", "point", "scale", "ease", "force", "blur", "follow", "in", "source"], prefix: "z", does: "a punch-in" },
  callout: { fields: ["shape", "box", "point", "tail", "tip", "from", "to", "at", "for", "phrases", "color", "style", "label", "animate", "exit", "follow", "in", "source"], prefix: "c", does: "a hand-drawn mark: circle, box, arrow, underline, highlight, check, cross, bracket, spotlight (style: marker, or glow for dark footage)" },
  text: { fields: ["text", "style", "sub", "pos", "from", "to", "at", "for", "phrases", "plate", "anim", "color", "in", "source"], prefix: "t", does: "words on screen" },
  "title-card": { fields: ["text", "sub", "for", "at", "background", "color", "image", "in", "source"], prefix: "T", does: "a card of its own (pushes the rest later)" },
  image: { fields: ["file", "pos", "box", "size", "from", "to", "at", "for", "opacity", "in", "source"], prefix: "g", does: "a logo or sticker over the picture" },
  captions: { fields: ["mode", "style", "lang", "pos", "words"], does: "turns captions on or off and picks their style" },
  "caption-add": { fields: ["from", "to", "at", "for", "text", "in", "source"], prefix: "cap", does: "a caption where nobody speaks" },
  "caption-text": { fields: ["phrase", "text"], does: "fixes what one phrase's caption says" },
  "caption-replace": { fields: ["find", "replace", "all"], does: "fixes a misheard word or name everywhere" },
  audio: { fields: ["clean", "denoise", "loudness"], does: "the sound's clean-up and loudness" },
  volume: { fields: ["from", "to", "at", "for", "phrases", "gain", "mute", "beep", "in", "source"], prefix: "v", does: "louder, quieter, muted or bleeped" },
  style: { fields: ["accent"], does: "the video's accent colour (marks, keywords, bars)" },
  set: { fields: ["id", "*"], does: "changes fields of an op by id" },
  remove: { fields: ["id"], does: "removes an op by id" },
  shift: { fields: ["id", "by"], does: "moves an op later (or earlier, negative) by seconds" },
  move: { fields: ["from", "to", "phrases", "words", "before", "exact", "in", "source"], does: "moves a stretch to before another place (a hook to the front)" },
  transition: { fields: ["at", "kind", "for", "in", "source"], does: "a dissolve or a dip to black or white at a cut" },
  speed: { fields: ["from", "to", "at", "for", "phrases", "rate", "ramp", "sound", "in", "source"], does: "plays a stretch faster or slower" },
  freeze: { fields: ["at", "for", "sound", "in", "source"], does: "holds a frame" },
  repair: { fields: ["from", "to", "at", "for", "how", "in", "source"], does: "fixes a glitch of a few frames" },
  reframe: { fields: ["aspect", "focus", "box", "in", "source"], does: "another shape (9:16, 1:1, 4:5) with the window on the subject" },
  crop: { fields: ["box", "from", "to", "at", "for", "rotate", "flip", "in", "source"], does: "crops (a range or the whole video), rotates, flips" },
  stabilize: { fields: ["from", "to", "at", "for", "strength", "in", "source"], does: "steadies shaky footage" },
  color: { fields: ["from", "to", "at", "for", "auto", "exposure", "contrast", "saturation", "warmth", "tint", "look", "match", "in", "source"], does: "fixes or matches the colour" },
  blur: { fields: ["box", "from", "to", "at", "for", "phrases", "how", "follow", "in", "source"], prefix: "b", does: "blurs or pixelates a face, a plate, a password" },
  cover: { fields: ["box", "from", "to", "at", "for", "phrases", "how", "color", "follow", "in", "source"], does: "covers a small mark (patch) or a box of colour" },
  music: { fields: ["file", "from", "to", "at", "for", "volume", "duck", "fade_in", "fade_out", "loop", "in", "source"], prefix: "m", does: "a music bed under the speech" },
  voice: { fields: ["file", "at", "replace", "in", "source"], prefix: "w", does: "a voice-over or a replacement sound" },
  sync: { fields: ["source", "to"], does: "lines up a separate recording by its sound" },
  chapters: { fields: ["list", "auto", "in"], does: "chapters in the file and for a description" },
  "caption-translate": { fields: ["lang", "lines"], does: "captions in another language, line by line" },
};

const SHAPES = ["circle", "box", "arrow", "underline", "highlight", "spotlight", "check", "cross", "bracket"];
const TEXT_STYLES = ["title", "lower-third", "label", "keyword", "end-card"];
const ANIMS = ["pop", "rise", "slide", "wipe", "words", "fade"];
const CORNERS: Record<string, [number, number]> = { "top-left": [0, 0], "top-right": [1, 0], "bottom-left": [0, 1], "bottom-right": [1, 1] };

export const oneOf = (v: unknown, list: string[], what: string, dflt?: string): string => {
  if (v === undefined || v === null || v === "") {
    if (dflt !== undefined) return dflt;
    fail(`give ${what}: one of ${list.join(", ")}`);
  }
  const s = String(v);
  if (!list.includes(s)) fail(`${what} "${s}" isn't one of ${list.join(", ")}`);
  return s;
};

export const numIn = (v: unknown, lo: number, hi: number, what: string, dflt?: number): number => {
  if (v === undefined || v === null) {
    if (dflt !== undefined) return dflt;
    fail(`give ${what} (${lo} to ${hi})`);
  }
  const n = Number(v);
  if (!isFinite(n) || n < lo || n > hi) fail(`${what} must be a number from ${lo} to ${hi}, not ${JSON.stringify(v)}`);
  return n;
};

export const colorOf = (v: unknown, what = "color"): string | undefined => {
  if (v === undefined || v === null || v === "") return undefined;
  const s = String(v).trim();
  if (!/^#[0-9a-f]{6}$/i.test(s)) fail(`${what} must be a colour like "#FFD400"`);
  return s.toUpperCase();
};

export const textOf = (v: unknown, what: string, max: number): string => {
  const s = String(v ?? "").replace(/\s+/g, " ").trim();
  if (!s) fail(`give ${what}`);
  if (s.length > max) fail(`${what} is ${s.length} characters: at most ${max}`);
  return s;
};

/** An op's anchors for a range of the edit. */
export function anchored(c: Ctx, r: [number, number]) {
  const a = anchor(c, r);
  return { from: a.from, to: r[1] - r[0] > 0.0005 ? a.to : undefined };
}

/** Applies a call's ops to p (a copy: the caller saves it only when all of them went in). */
export async function applyOps(p: Project, ops: unknown[]): Promise<Applied> {
  if (!Array.isArray(ops) || !ops.length) fail('give ops: a list of operations, e.g. [{"op":"cut","from":"0:12.4","to":"0:15.0"}]');
  if (ops.length > 200) fail("at most 200 ops a call");
  const out: Applied = { lines: [], warnings: [], ingest: false };
  const timed = timings(p);
  for (let i = 0; i < ops.length; i++) {
    const o = ops[i] as any;
    const name = String(o?.op ?? "");
    try {
      if (!o || typeof o !== "object" || Array.isArray(o)) fail("each op is an object with an op field");
      const spec = OPS[name];
      if (!spec) fail(`no op "${name}". The ops: ${Object.keys(OPS).join(", ")}`);
      if (!spec.fields.includes("*")) {
        const bad = Object.keys(o).filter((k) => k !== "op" && !spec.fields.includes(k));
        if (bad.length) fail(`${bad.join(", ")} isn't a field of ${name}. Its fields: ${spec.fields.filter((f) => f !== "in" && f !== "source").join(", ")}`);
      }
      const line = await applyOne(p, name, o, out);
      out.lines.push(line);
    } catch (e: any) {
      const msg = e?.message ?? String(e);
      fail(`op ${i + 1} (${name || "?"}): ${msg}${ops.length > 1 ? ". Nothing was changed (a call's ops go in together or not at all)" : ""}`);
    }
  }
  tidy(p);
  p.rev++;
  out.warnings.push(...offNotes(p, timed), ...warnings(p));
  return out;
}

/** Each op's start in the sources, by id (what a call placed or moved is told from what a cut
 * before it only carried along: that keeps its anchor). */
function timings(p: Project): Map<string, Op["from"]> {
  return new Map(p.ops.map((o) => [o.id, o.from]));
}

/**
 * The ops a call placed or moved that start near one of the user's notes but not on it: a
 * note's change starts at its moment (a range note's at its start) unless its words ask for
 * another, so a time typed close to it, or one moved to fit something, is said (it was 0.3 s
 * late once, with nothing to tell).
 */
function offNotes(p: Project, before: Map<string, Op["from"]>): string[] {
  const nb = p.notes;
  if (!nb || nb.answered || !nb.list.length) return [];
  const pl = place(p);
  const moments = nb.list.map((n) => ({ n: n.n, t: toEdit(pl, n.at), range: !!n.to })).filter((x): x is { n: number; t: number; range: boolean } => x.t !== null);
  const half = 0.5 / (p.fps || 30);
  const out: string[] = [];
  for (const o of p.ops) {
    if (!o.from || o.op === "chapters") continue;
    // (placed or moved by this call: a new op, or its start anchored elsewhere in the sources)
    const was = before.get(o.id);
    if (was && was.src === o.from.src && Math.abs(was.t - o.from.t) <= half) continue;
    const r = opRange(pl, o);
    if (!r) continue;
    // the nearest note within 0.6 s of its start, and not on it
    let near: { n: number; t: number; range: boolean } | null = null;
    for (const m of moments) if (Math.abs(r[0] - m.t) <= 0.6 && (!near || Math.abs(r[0] - m.t) < Math.abs(r[0] - near.t))) near = m;
    if (!near || Math.abs(r[0] - near.t) <= half) continue;
    const d = r[0] - near.t;
    out.push(
      `${o.id} starts at ${clock(r[0])}, ${secs(Math.abs(d))} ${d > 0 ? "after" : "before"} N${near.n} (${clock(near.t)}): ` +
        `a note's change starts at its moment (${near.range ? `from: "N${near.n}" covers its range` : `at: "N${near.n}"`}), unless the note's words ask for another; then say so in its changes line`,
    );
  }
  return out;
}

async function applyOne(p: Project, name: string, o: any, out: Applied): Promise<string> {
  const c = ctxOf(p, o.in, o.source);
  const before = duration(c.pl);
  const took = () => {
    const now = duration(place(p));
    return `${secs(before - now)} out, now ${clock(now)}`;
  };
  switch (name) {
    case "cut": {
      let r = rangeOf(c, o);
      if (byPhrase(o)) r = snapRange(p, c.pl, r, "cut");
      if (r[1] - r[0] < 0.5 / p.fps) fail("that range is empty");
      if (r[0] <= 0.0005 && r[1] >= before - 0.0005) fail("that cuts the whole video");
      removeRange(p, r[0], r[1]);
      return `cut ${clock(r[0])}–${clock(r[1])}: ${took()}`;
    }
    case "trim": {
      if (o.start === undefined && o.end === undefined) fail("give start (where the video should begin) and/or end (where it should end)");
      const a = o.start === undefined ? 0 : timeOf(c, o.start, "from", "start");
      const b = o.end === undefined ? before : timeOf(c, o.end, "to", "end");
      if (b - a < 0.5) fail(`that leaves ${secs(Math.max(0, b - a))}`);
      if (b < before - 0.0005) removeRange(p, b, before);
      if (a > 0.0005) removeRange(p, 0, a);
      return `trim to ${clock(a)}–${clock(b)}: ${took()}`;
    }
    case "keep": {
      const list: any[] = o.ranges ?? (o.phrases !== undefined ? (Array.isArray(o.phrases) ? o.phrases : [o.phrases]) : null);
      if (!Array.isArray(list) || !list.length) fail('give ranges: [{"from":…,"to":…} or "P003-P007", …] in the order wanted');
      const segs: Seg[] = [];
      if (list.length > 500) fail("keep takes at most 500 stretches");
      for (const x of list) {
        if (typeof x !== "string" && (!x || typeof x !== "object")) fail(`${JSON.stringify(x)} isn't a stretch: give {"from":…,"to":…} or phrases like "P003-P007"`);
        let r = typeof x === "string" ? rangeOf(c, { phrases: x }) : rangeOf(c, x);
        if (byPhrase(typeof x === "string" ? { phrases: x, exact: o.exact } : { ...x, exact: x.exact ?? o.exact })) r = snapRange(p, c.pl, r, "keep");
        if (r[1] - r[0] < 0.5 / p.fps) fail(`${JSON.stringify(x)} is empty`);
        segs.push(...slice(p, c, r));
      }
      p.segs = segs;
      return `keep ${list.length} stretch${list.length > 1 ? "es" : ""}: ${took()}`;
    }
    case "insert":
      return insert(p, c, o, out);
    case "zoom": {
      const r = rangeOf(c, o, { for: 2 });
      // (a note's mark was made on the frame its version showed: a zoom is given in the crop, refs.ts)
      const box = o.box !== undefined ? boxOf(c, o.box, "box", "crop", r[0]) : null;
      const pt = box ? [box[0] + box[2] / 2, box[1] + box[3] / 2] : o.point !== undefined ? pointOf(c, o.point, "point", "crop", r[0]) : null;
      if (!pt) fail('give box (what to fill the frame with: [x, y, w, h], a note "N2" or a place) or point');
      const src = srcAt(p, c, r[0]);
      const cap = src && src.kind === "video" ? zoomCap(Math.min(src.w, src.h), Math.min(p.W, p.H)) : 1.3;
      let scale = o.scale !== undefined ? numIn(o.scale, 1.01, 4, "scale") : box ? Math.min(0.7 / box[2], 0.7 / box[3]) : 1.2;
      scale = Math.max(1.05, Math.min(4, scale)); // (4× at most, forced or not: the frame is scaled whole before it is cropped)
      const warn: string[] = [];
      if (scale > cap + 1e-6) {
        if (o.force) warn.push(`${scale.toFixed(2)}× is past this source's sharp limit (${cap.toFixed(2)}×): it will look soft`);
        else scale = cap;
      }
      // never crop the top of a head: a box near the top keeps the frame's top edge
      let cy = pt![1];
      if (box && box[1] < 0.15) cy = Math.max(cy, 0.5 / scale);
      // how long the move in and the move out last: as long as they are far, unless given (0: a cut;
      // under EASE_MIN a move of the whole picture is a jerk, not a move)
      const inside = (v: number) => Math.max(0.5 / scale, Math.min(1 - 0.5 / scale, v));
      const far = easeFor({ L: 0, cx: 0.5, cy: 0.5 }, { L: Math.log(scale), cx: inside(pt![0]), cy: inside(cy) });
      let ease = o.ease === undefined || o.ease === null ? far : numIn(o.ease, 0, 2, "ease");
      const given = o.ease !== undefined && o.ease !== null;
      if (given && ease > 0 && ease < EASE_MIN) {
        warn.push(`ease ${ease} s is a jerk: it is ${EASE_MIN} s (0 is a cut; leave ease out for a move as long as it is far, here ${far} s)`);
        ease = EASE_MIN;
      }
      const moves = ease * 2;
      // a zoom at a moment (no end given: not a range note's, not a phrase's) lasts its moves and a good second held
      const moment = o.to === undefined && o.for === undefined && o.phrases === undefined && o.words === undefined && !isRangeNote(c, o.at ?? o.from);
      if (ease > 0 && moment) r[1] = Math.min(before, Math.max(r[1], r[0] + moves + 1.2));
      if (ease > 0 && r[1] - r[0] < moves / 0.9) warn.push(`it lasts ${secs(r[1] - r[0])}: too short for a calm move in and out (${secs(moves)}), so they are hurried. Give it ${secs(moves + 1)} or more, or ease: 0 for a cut`);
      const id = nextId(p, "z");
      const zop: Op = { id, op: "zoom", ...anchored(c, r), scale: round3(scale), center: [round3(pt![0]), round3(cy)], ease };
      if (given && ease > 0) zop.eased = true; // (given: kept as it is; else every move is as long as it is far, camera.ts)
      if (o.blur) zop.blur = true;
      if (o.force && scale > cap + 1e-6) zop.force = true; // (kept: a later set must not cap it again)
      if (o.follow) {
        if (!box) fail("follow needs box: what to keep in the frame as it moves");
        const { keys, note } = await followSeen(p, c, r, box!, "crop"); // (the zoom is given in the crop: followed there)
        zop.track = keys;
        if (note) warn.push(note);
      }
      p.ops.push(zop);
      out.warnings.push(...warn.map((w) => `${id}: ${w}`));
      return `${id} zoom ${scale.toFixed(2)}× ${clock(r[0])}–${clock(r[1])}${o.scale === undefined && box && Math.min(0.7 / box[2], 0.7 / box[3]) > cap ? ` (capped at ${cap.toFixed(2)}×: more goes soft; force: true to go further)` : ""}`;
    }
    case "callout": {
      const shape = oneOf(o.shape, SHAPES, "shape");
      const r = rangeOf(c, o, { for: 1.6 });
      let len = r[1] - r[0];
      if (len < 0.6) {
        // a moment: 1.6 s from it (long enough to read)
        r[1] = Math.min(before, r[0] + 1.6);
        len = r[1] - r[0];
      }
      const op: Op = { id: nextId(p, "c"), op: "callout", shape, ...anchored(c, r) };
      if (shape === "arrow") {
        op.tip = o.tip !== undefined ? pointOf(c, o.tip, "tip", "frame", r[0]) : o.point !== undefined ? pointOf(c, o.point, "point", "frame", r[0]) : o.box !== undefined ? pointOf(c, o.box, "box", "frame", r[0]) : fail("an arrow needs tip (where it points: [x, y], a note or a box)");
        if (o.tail !== undefined) op.tail = pointOf(c, o.tail, "tail", "frame", r[0]);
      } else {
        if (o.box === undefined && o.point === undefined) fail(`a ${shape} needs box (what it marks: [x, y, w, h] fractions, a note "N2" or a place)`);
        op.box = o.box !== undefined ? boxOf(c, o.box, "box", "frame", r[0]) : (() => {
          const q = pointOf(c, o.point, "point", "frame", r[0]);
          return [round3(Math.max(0, q[0] - 0.06)), round3(Math.max(0, q[1] - 0.08)), 0.12, 0.16];
        })();
      }
      // what the frame shows round it, looked at once: the mark is fitted to what is in the box and
      // kept clear of what is beside it, its label set on plain ground (room.ts). Under a zoom or
      // a crop it is what the camera shows that is looked at (a glide's held framing too), when the
      // window is the same all through the mark (not only at its ends: a zoom inside its time
      // counts). Not under a reframe or while the window moves: there the picture under the mark
      // isn't one picture.
      const cam = cameraOf(p, c.pl);
      // (what the frame shows of the picture when the mark starts: where its colours are read)
      const onPicture = (b: number[]) => toPicture(windowAt(cam, r[0] + 1e-4), b);
      {
        const v = srcAt(p, c, r[0]);
        const win = steadyWindow(cam, r[0], r[1]);
        const moved = !!p.reframe || p.ops.some((x) => x.op === "reframe") || !win;
        if (v && (v.kind === "video" || v.kind === "image") && win && !moved && Math.abs(v.w / Math.max(1, v.h) - p.W / Math.max(1, p.H)) < 0.01) {
          const f = pictureOf(v);
          const g = await grayFrame(f.file, v.kind === "video" ? toSource(c.pl, r[0]).point.t : 0, { demux: f.demux }).catch(() => null);
          if (g) op.room = roomOf(win.scale > 1.0005 ? windowOf(g, win) : g, op.box);
        }
        const gaps = (op.room?.clear ?? []).map((q: number | null, i: number) => (q == null ? Infinity : q * (i % 2 ? p.W : p.H)));
        const least = Math.min(...(shape === "underline" ? [gaps[2] ?? Infinity] : shape === "circle" || shape === "box" ? gaps : []));
        if (least < 9 * (Math.min(p.W, p.H) / 1080)) out.warnings.push(`${op.id}: only ${Math.max(1, Math.round(least))} px between it and what is next to it: the ${shape} is drawn thin to pass. A highlight marks words without a line round them`);
      }
      if (o.style !== undefined) op.style = oneOf(o.style, ["marker", "glow"], "style");
      else if (shape === "highlight") {
        // a marker's ink is multiplied: on a dark picture (a dark editor, night) it wouldn't show, a glow's does
        const v = srcAt(p, c, r[0]);
        if (v && v.kind === "video" && op.box) {
          const m = await meanColor(v, toSource(c.pl, r[0]).point.t, onPicture(op.box)).catch(() => null);
          if (m && 0.299 * m[0] + 0.587 * m[1] + 0.114 * m[2] < 90) op.style = "glow";
        }
      }
      if (o.color !== undefined) op.color = colorOf(o.color);
      else if (!p.accent && shape !== "spotlight" && shape !== "highlight" && op.style !== "glow") {
        // the default yellow on a bright background (a white wall, a light app) doesn't read: red there (not a highlighter: its yellow ink is multiplied, as on paper)
        const v = srcAt(p, c, r[0]);
        const box = op.box ?? (op.tip ? [Math.max(0, op.tip[0] - 0.08), Math.max(0, op.tip[1] - 0.08), 0.16, 0.16] : null);
        if (v && v.kind === "video" && box) {
          const at = toSource(c.pl, r[0]).point.t;
          const m = await meanColor(v, at, onPicture(box)).catch(() => null);
          if (m && 0.299 * m[0] + 0.587 * m[1] + 0.114 * m[2] > 175 && m[2] < m[0] + 40) op.color = "#FF3B30";
        }
      }
      if (o.follow) {
        // moves with what it marks (an arrow: with what its tip is on)
        const f = await followSeen(p, c, r, op.box ?? [Math.max(0, op.tip[0] - 0.06), Math.max(0, op.tip[1] - 0.06), 0.12, 0.12], "frame");
        op.track = f.keys;
        if (f.note) out.warnings.push(`${op.id}: ${f.note}`);
      }
      if (o.label !== undefined) op.label = textOf(o.label, "label", 40);
      if (o.animate !== undefined) op.animate = oneOf(o.animate, ["draw", "pop", "fade"], "animate");
      if (o.exit !== undefined) op.exit = oneOf(o.exit, ["fade", "undraw", "cut"], "exit");
      p.ops.push(op);
      if (len < 1.0) out.warnings.push(`${op.id}: on screen ${secs(len)}: under a second is hard to see; 1.5–3 s reads`);
      return `${op.id} ${shape} ${clock(r[0])}–${clock(r[1])}`;
    }
    case "text": {
      const style = oneOf(o.style, TEXT_STYLES, "style", "label");
      const text = textOf(o.text, "text", 200);
      const r = rangeOf(c, o, { for: style === "keyword" ? 1.2 : 3 });
      if (r[1] - r[0] < 0.6) r[1] = Math.min(before, r[0] + (style === "keyword" ? 1.2 : 3));
      const op: Op = { id: nextId(p, "t"), op: "text", style, text, ...anchored(c, r) };
      if (o.sub !== undefined) op.sub = textOf(o.sub, "sub", 120);
      if (o.pos !== undefined) op.pos = pointOf(c, o.pos, "pos");
      if (o.plate !== undefined) op.plate = !!o.plate;
      if (o.anim !== undefined) op.anim = oneOf(o.anim, ANIMS, "anim");
      if (o.color !== undefined) op.color = colorOf(o.color);
      p.ops.push(op);
      if (text.length > TEXT_LIMITS[style]) out.warnings.push(`${op.id}: ${text.length} characters is long for a ${style} (about ${TEXT_LIMITS[style]} read at a glance)`);
      const words = text.split(" ").length + (op.sub ? op.sub.split(" ").length : 0);
      const need = 0.6 + words * 0.25;
      if (r[1] - r[0] < need) out.warnings.push(`${op.id}: ${words} words for ${secs(r[1] - r[0])}: give it at least ${secs(need)} to be read`);
      return `${op.id} ${style} "${text}" ${clock(r[0])}–${clock(r[1])}`;
    }
    case "title-card": {
      const text = textOf(o.text, "text", 80);
      const len = o.for === undefined ? 2.5 : numIn(o.for, 0.5, 15, "for");
      const at = o.at === undefined ? 0 : timeOf(c, o.at, "at");
      // (a colour or a picture given alone says which background is meant)
      const bg = oneOf(o.background, ["blur-frame", "color", "image"], "background", o.image ? "image" : o.color !== undefined ? "color" : "blur-frame");
      if (bg !== "color" && o.color !== undefined) fail(`color is the card's background colour: it goes with background "color", not "${bg}"`);
      const id = nextId(p, "T");
      const card: Source["card"] = { text, background: bg };
      if (o.sub !== undefined) card.sub = textOf(o.sub, "sub", 80);
      if (bg === "color") card.color = colorOf(o.color) ?? "#141821";
      if (bg === "image") {
        if (!o.image) fail('background "image" needs image: a picture file under /work');
        const s = await readSource(p, String(o.image), `${id}-img`);
        if (s.kind !== "image") fail(`${o.image} isn't a picture`);
        card.image = s.file;
      }
      if (bg === "blur-frame" && before > 0) card.frame = toSource(c.pl, Math.min(at, before - 0.001)).point;
      p.sources.push({ id, kind: "card", file: "", name: text, demux: "", dur: 0, w: p.W, h: p.H, fps: p.fps, audio: false, notes: [], conform: [], card });
      const k = splitAt(p, at);
      p.segs.splice(k, 0, { id: nextId(p, "k"), src: id, a: 0, b: len, hold: len });
      if (len > 3) out.warnings.push(`${id}: a title card over 3 s loses viewers; 2–3 s reads`);
      return `${id} title card "${text}" at ${clock(at)} for ${secs(len)} (later things move ${secs(len)} later)`;
    }
    case "image": {
      if (!o.file) fail("give file: a picture under /work (a logo, a sticker)");
      const id = nextId(p, "g");
      const s = await readSource(p, String(o.file), `G${id.slice(1)}`);
      if (s.kind !== "image") fail(`${o.file} isn't a picture (for a video use insert)`);
      p.sources.push(s);
      const r = rangeOf(c, o, { whole: true });
      let box: number[];
      if (o.box !== undefined) box = boxOf(c, o.box, "box", "frame", r[0]);
      else {
        const size = o.size === undefined ? 0.14 : numIn(o.size, 0.03, 1, "size");
        const corner = CORNERS[String(o.pos ?? "top-right")] ?? null;
        const w = size;
        const h = (size * p.W) / p.H / Math.max(0.1, s.w / Math.max(1, s.h));
        if (corner) box = [corner[0] ? 0.95 - w : 0.05, corner[1] ? 0.95 - h : 0.05, w, h];
        else {
          const q = pointOf(c, o.pos, "pos");
          box = [q[0] - w / 2, q[1] - h / 2, w, h];
        }
      }
      const whole = o.from === undefined && o.to === undefined && o.at === undefined;
      p.ops.push({ id, op: "overlay", as: "logo", src: s.id, srcT: 0, box: box.map(round3), opacity: o.opacity === undefined ? 1 : numIn(o.opacity, 0.05, 1, "opacity"), ...(whole ? {} : anchored(c, r)) });
      return `${id} image ${path.basename(s.file)} ${clock(r[0])}–${clock(r[1])}`;
    }
    case "captions": {
      const mode = oneOf(o.mode, ["off", "burn", "file", "both"], "mode", p.captions.mode === "off" ? "burn" : p.captions.mode);
      const style = oneOf(o.style, ["clean", "bold", "keywords"], "style", p.captions.style);
      p.captions = { ...p.captions, mode: mode as Project["captions"]["mode"], style: style as Project["captions"]["style"] };
      if (o.lang !== undefined) {
        // (a language tag, as the server takes it at delivery: "english" or "pt_BR" would be refused there, after the render and the upload)
        const lang = String(o.lang).trim().toLowerCase();
        if (!/^[a-z]{2,3}(-[a-z0-9]{2,8})?$/.test(lang)) fail('lang is a language code, e.g. "en", "de" or "pt-br"');
        p.captions.lang = lang;
      }
      if (o.pos !== undefined) p.captions.pos = oneOf(o.pos, ["bottom", "middle", "top"], "pos");
      if (o.words !== undefined) {
        if (!Array.isArray(o.words)) fail("words must be a list of the words to show (the keywords style)");
        p.captions.words = o.words.map((w: unknown) => String(w).slice(0, 40)).slice(0, 200);
      }
      return `captions ${mode}, ${style}`;
    }
    case "caption-add": {
      const text = textOf(o.text, "text", 120);
      const r = rangeOf(c, o, { for: Math.max(1.2, text.length / 15) });
      const id = nextId(p, "cap");
      p.ops.push({ id, op: "caption", text, ...anchored(c, r) });
      if (p.captions.mode === "off") p.captions.mode = "burn";
      return `${id} caption "${text}" ${clock(r[0])}–${clock(r[1])}`;
    }
    case "caption-text": {
      const ph = String(o.phrase ?? "").trim();
      if (!/^P\d{3,}$/.test(ph)) fail('give phrase: the phrase id ("P012") whose caption to fix');
      p.captionText[ph] = textOf(o.text, "text", 400);
      return `caption of ${ph}: "${p.captionText[ph]}"`;
    }
    case "caption-replace": {
      const find = textOf(o.find, "find", 60);
      const rep = String(o.replace ?? "").trim().slice(0, 60);
      p.replace = p.replace.filter((x: any) => x.find.toLowerCase() !== find.toLowerCase());
      p.replace.push({ find, replace: rep });
      return `"${find}" → "${rep}" everywhere (and in later transcripts of this project)`;
    }
    case "audio": {
      if (o.clean !== undefined) p.audio.clean = oneOf(o.clean, ["off", "light", "full"], "clean") as Project["audio"]["clean"];
      if (o.denoise !== undefined) p.audio.denoise = numIn(o.denoise, 0, 12, "denoise");
      if (o.loudness !== undefined) p.audio.loudness = numIn(o.loudness, -24, -9, "loudness");
      return `sound: clean ${p.audio.clean}, denoise ${p.audio.denoise} dB, loudness ${p.audio.loudness} LUFS`;
    }
    case "volume": {
      const r = rangeOf(c, o);
      if (o.gain === undefined && !o.mute && !o.beep) fail("give gain (dB, −40 to +12), mute: true or beep: true");
      const id = nextId(p, "v");
      const op: Op = { id, op: "volume", ...anchored(c, r) };
      if (o.beep) op.beep = true;
      else if (o.mute) op.mute = true;
      else op.gain = numIn(o.gain, -40, 12, "gain");
      p.ops.push(op);
      return `${id} ${op.beep ? "bleep" : op.mute ? "mute" : `${op.gain > 0 ? "+" : ""}${op.gain} dB`} ${clock(r[0])}–${clock(r[1])}`;
    }
    case "style": {
      p.accent = colorOf(o.accent, "accent") ?? fail('give accent: one colour for the whole video, e.g. "#FFD400"');
      return `accent ${p.accent}`;
    }
    case "remove": {
      const k = p.ops.findIndex((x) => x.id === String(o.id));
      if (k < 0) {
        const card = p.sources.find((s) => s.id === String(o.id) && s.kind === "card");
        if (card) {
          p.segs = p.segs.filter((s) => s.src !== card.id);
          p.sources = p.sources.filter((s) => s !== card);
          return `removed ${card.id} (the title card)`;
        }
        fail(`no op ${o.id}. ${idsText(p)}`);
      }
      const [x] = p.ops.splice(k, 1);
      return `removed ${x.id} (${x.op})`;
    }
    case "shift": {
      const x = p.ops.find((y) => y.id === String(o.id)) ?? fail(`no op ${o.id}. ${idsText(p)}`);
      const by = numIn(o.by, -600, 600, "by");
      if (x.op === "transition") fail(`${x.id} is a transition: it sits on its cut. Remove it and add one at another cut`);
      if (!x.from) fail(`${x.id} is on the whole video: set its from and to to give it a place`);
      const r = opRange(c.pl, x) ?? fail(`${x.id} is on a stretch that was cut: remove it or set its from/to`);
      const len = r[1] - r[0];
      const a = Math.max(0, Math.min(before - len, r[0] + by));
      Object.assign(x, anchored(c, [a, a + len]));
      if (len < 0.0005) delete x.to;
      return `${x.id} now ${clock(a)}–${clock(a + len)}`;
    }
    case "set": {
      const x = p.ops.find((y) => y.id === String(o.id)) ?? fail(`no op ${o.id}. ${idsText(p)}`);
      const kind = x.op === "overlay" ? "image" : x.op === "caption" ? "caption-add" : x.op;
      // (set makes the op again from its stored fields. What can't be made again from them, a crop,
      // a colour change, footage put in or rebuilt, sound laid in, a transition, is replaced whole
      // instead: set would fail on a field it never had, or quietly make something else)
      if (x.crop || x.made || (x.op === "overlay" && x.as !== "logo") || ["color", "transition", "music", "voice", "chapters"].includes(x.op))
        fail(`${x.id} can't be changed in place: remove it ({"op":"remove","id":"${x.id}"}) and add it again as you want it${opRange(c.pl, x) ? ` (it is at ${clock(opRange(c.pl, x)![0])}–${clock(opRange(c.pl, x)![1])})` : ""}`);
      const spec = OPS[kind];
      const fields = Object.keys(o).filter((k) => k !== "op" && k !== "id");
      if (!fields.length) fail("give the fields to change");
      const bad = fields.filter((k) => !spec.fields.includes(k));
      if (bad.length) fail(`${bad.join(", ")} isn't a field of ${kind}. Its fields: ${spec.fields.join(", ")}`);
      // rebuild the op from its fields and the new ones, through the same checks, keeping its id
      const cur = opRange(c.pl, x);
      const merged: any = { op: kind, ...opArgs(x) };
      if (["from", "to", "at", "for", "phrases"].some((k) => fields.includes(k))) for (const k of ["from", "to", "at", "for", "phrases"]) delete merged[k];
      else if (cur) {
        merged.from = cur[0];
        if (cur[1] > cur[0]) merged.to = cur[1];
      }
      // a zoom's scale and centre were worked out from its box: a new box frames it again (unless
      // the call gives them too), or a set box changed nothing on screen
      if (kind === "zoom" && fields.includes("box")) {
        if (!fields.includes("point")) delete merged.point;
        if (!fields.includes("scale")) delete merged.scale;
      }
      for (const k of fields) merged[k] = o[k];
      const k = p.ops.indexOf(x);
      p.ops.splice(k, 1);
      const counters = { ...p.counters };
      const w0 = out.warnings.length;
      const said = await applyOne(p, kind, merged, out);
      const made = p.ops.pop()!;
      p.counters = counters;
      // (it was made under the next free id: what it says goes under its own)
      const tmp = made.id;
      const own = (t: string) => (t.startsWith(`${tmp} `) || t.startsWith(`${tmp}:`) ? x.id + t.slice(tmp.length) : t);
      for (let i = w0; i < out.warnings.length; i++) out.warnings[i] = own(out.warnings[i]);
      made.id = x.id;
      p.ops.splice(k, 0, made);
      return `${x.id} changed (${fields.join(", ")}): ${own(said)}`;
    }
  }
  if (MORE.has(name)) return applyMore(p, name, o, c, out);
  fail(`no op ${name}`);
  return "";
}

/** An op's fields as edit would take them again (for set). */
function opArgs(x: Op): any {
  const { id, op, from, to, src, srcT, as, center, ...rest } = x as any;
  void id; void op; void from; void to; void srcT;
  const out: any = { ...rest };
  if (x.op === "zoom") {
    out.point = center;
    if (!out.eased && out.ease > 0.001) delete out.ease; // (the default's length, written for what reads it: not a wish; 0 is one: a cut)
    delete out.eased;
  }
  // (what was measured or followed is made again from the new fields)
  delete out.room;
  if (out.track) (delete out.track, (out.follow = true));
  if (x.op === "overlay") {
    out.box = rest.box;
    if (as === "logo") out.file = undefined;
  }
  void src; void as;
  for (const k of Object.keys(out)) if (out[k] === undefined) delete out[k];
  return out;
}

const idsText = (p: Project) => (p.ops.length ? `The ops: ${p.ops.map((o) => o.id).join(", ")} (show lists them)` : "There are no ops yet");

/** The segments' pieces covering edit range r (for keep and move). */
export function slice(p: Project, c: Ctx, r: [number, number]): Seg[] {
  const out: Seg[] = [];
  const f0 = Math.round(r[0] * p.fps);
  const f1 = Math.round(r[1] * p.fps);
  for (const s of c.pl) {
    const a = Math.max(f0, s.f0);
    const b = Math.min(f1, s.f0 + s.n);
    if (b <= a) continue;
    const seg: Seg = { id: nextId(p, "k"), src: s.src, a: s.a, b: s.b };
    for (const k of ["rate", "hold", "fit", "push", "sound"] as const) if (s[k] !== undefined) (seg as any)[k] = s[k];
    if (s.hold) {
      seg.hold = (b - a) / p.fps;
      if (s.b > s.a) {
        seg.a = round3(s.a + (a - s.f0) / p.fps);
        seg.b = round3(s.a + (b - s.f0) / p.fps);
      }
    } else {
      const rate = s.rate || 1;
      seg.a = round3(s.a + ((a - s.f0) / p.fps) * rate);
      seg.b = round3(s.a + ((b - s.f0) / p.fps) * rate);
    }
    out.push(seg);
  }
  return out;
}

const srcAt = (p: Project, c: Ctx, t: number) => (c.pl.length ? p.sources.find((s) => s.id === toSource(c.pl, t).seg.src) : undefined);

async function insert(p: Project, c: Ctx, o: any, out: Applied): Promise<string> {
  if (!o.file) fail("give file: a video or picture under /work");
  const as = oneOf(o.as, ["clip", "cutaway", "pip", "image"], "as", "clip");
  const before = duration(c.pl);
  if (p.sources.length >= 120) fail("this project has 120 sources already: start a new project for more");
  const lettered = p.sources.filter((s) => /^[A-Z]{1,2}$/.test(s.id)).length;
  const letter = lettered < 26 ? String.fromCharCode(65 + lettered) : "";
  let id = letter;
  for (let n = p.sources.length + 1; !id || p.sources.some((s) => s.id === id); n++) id = `S${n}`;
  const s = await readSource(p, String(o.file), id);
  if (s.kind === "audio") fail(`${o.file} is sound only: use the music or voice op (in a later package) or a video`);
  p.sources.push(s);
  if (s.kind === "video" && s.conform.length + 1 > 0) out.ingest = true;
  // (a video put in without fit keeps its clip's own: fit is asked for only when given)
  const fit = (o.fit === undefined ? (s.kind === "image" ? "blur-fill" : undefined) : oneOf(o.fit, ["fill", "fit", "blur-fill"], "fit")) as Seg["fit"];
  if (as === "clip" || (as === "image" && o.from === undefined && o.to === undefined && o.at !== undefined && o.as === "clip")) {
    const at = o.at === undefined ? before : timeOf(c, o.at, "at");
    const k = splitAt(p, at);
    const len = s.kind === "image" ? (o.for === undefined ? 3 : numIn(o.for, 0.3, 60, "for")) : 0;
    const seg: Seg = s.kind === "image" ? { id: nextId(p, "k"), src: s.id, a: 0, b: len, hold: len, fit, push: o.push !== false } : { id: nextId(p, "k"), src: s.id, a: 0, b: round3(s.dur), ...(fit ? { fit } : {}) };
    p.segs.splice(k, 0, seg);
    const d = s.kind === "image" ? len : s.dur;
    return `${s.id} ${path.basename(s.file)} as a clip at ${clock(at)} (${secs(d)}; later things move ${secs(d)} later)`;
  }
  // over the picture: cutaway (full frame, the voice goes on), image (a still as a cutaway), pip
  const r = rangeOf(c, o, { for: s.kind === "image" ? 3 : Math.min(s.dur || 3, 8) });
  if (r[1] - r[0] < 0.3) r[1] = Math.min(before, r[0] + (s.kind === "image" ? 3 : Math.min(s.dur || 3, 8)));
  let box = [0, 0, 1, 1];
  if (as === "pip") {
    const size = o.size === undefined ? 0.3 : numIn(o.size, 0.1, 0.6, "size");
    const corner = CORNERS[String(o.corner ?? "top-right")] ?? fail(`corner must be one of ${Object.keys(CORNERS).join(", ")}`);
    const w = size;
    const h = (size * p.W) / p.H / Math.max(0.1, s.w / Math.max(1, s.h));
    // (clear of the bottom caption zone)
    box = [corner[0] ? 0.96 - w : 0.04, corner[1] ? Math.min(0.96 - h, 0.72 - h) : 0.05, w, h].map(round3);
  }
  const iid = nextId(p, "i");
  p.ops.push({ id: iid, op: "overlay", as: as === "pip" ? "pip" : "cutaway", src: s.id, srcT: 0, box, fit: fit ?? "fill", push: s.kind === "image" ? o.push !== false : false, opacity: 1, ...anchored(c, r) });
  if (s.kind === "video" && r[1] - r[0] > s.dur + 0.05) out.warnings.push(`${iid}: ${path.basename(s.file)} lasts ${secs(s.dur)}, the range ${secs(r[1] - r[0])}: its last frame holds`);
  return `${iid} ${path.basename(s.file)} as ${as === "pip" ? "a picture-in-picture" : "a cutaway"} ${clock(r[0])}–${clock(r[1])}`;
}

/** The rules' warnings on the edit as it is now (3.6). */
export function warnings(p: Project): string[] {
  const out: string[] = [];
  const pl = place(p);
  const total = duration(pl);
  // lost ops
  for (const o of p.ops) if (o.from && !opRange(pl, o)) out.push(`${o.id} (${o.op}) is on a stretch that was cut: remove it or set its from/to`);
  // visual change in the first two minutes: a cut, a zoom, a graphic
  const marks = new Set<number>([0, total]);
  for (const s of pl) marks.add(s.t0);
  for (const o of p.ops) {
    const r = opRange(pl, o);
    if (r && ["zoom", "callout", "text", "overlay"].includes(o.op)) (marks.add(r[0]), marks.add(r[1]));
  }
  const ts = [...marks].filter((t) => t <= Math.min(total, 120)).sort((a, b) => a - b);
  for (let i = 1; i < ts.length; i++) if (ts[i] - ts[i - 1] > 40) out.push(`${clock(ts[i - 1])}–${clock(ts[i])}: ${Math.round(ts[i] - ts[i - 1])} s with nothing changing on screen in the first two minutes (a punch-in, a graphic or a cut keeps attention)`);
  const cardsAtStart = pl.filter((s) => p.sources.find((x) => x.id === s.src)?.kind === "card" && s.t0 < 1);
  const contentStart = cardsAtStart.length ? cardsAtStart[cardsAtStart.length - 1].t1 : 0;
  if (contentStart > 25) out.push(`the content starts at ${clock(contentStart)}: people leave before 0:25`);
  return out;
}
