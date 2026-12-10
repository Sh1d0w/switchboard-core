// switchboard_video: everything drawn over the picture (captions, titles, lower thirds, labels,
// callouts, highlights, the spotlight, title cards' text) is an ASS script drawn by ffmpeg's
// libass: vector shapes with \p, animation with \t and \fad, the image's fonts. No browser.
//
// Text from the user or the model goes through esc() only: a backslash is followed by an
// invisible word joiner and braces are escaped, so "{\an8}" or "\N" in a caption is shown as
// typed and can't become an override tag or a line break.

import { arrowMark, boxMark, bracketMark, checkMark, circleMark, crossMark, highlightMark, keepIn, loopPads, markAt, markParts, rng, tape, tieMark, underlineMark, type Mark, type P } from "./sketch.ts";
import { busyIn, type Room } from "./room.ts";

export const ACCENT = "#FFD400";

/** Text as it is shown, never as tags. */
export function esc(t: string): string {
  return String(t ?? "")
    .replace(/[\u0000-\u0008\u000b-\u001f\u007f]/g, "")
    .replace(/\\/g, "\\⁠")
    .replace(/\{/g, "\\{")
    .replace(/\}/g, "\\}")
    .replace(/\r?\n/g, " ");
}

/** Lines the tool broke itself (a title's two lines), each escaped. */
export const escLines = (lines: string[]) => lines.map(esc).join("\\N");

/** #RRGGBB (and an alpha 0..1, 1 opaque) as ASS &HAABBGGRR. */
export function col(hex: string, alpha = 1): string {
  const m = /^#?([0-9a-f]{6})$/i.exec(String(hex ?? "").trim());
  const h = m ? m[1] : "FFD400";
  const a = Math.round((1 - Math.max(0, Math.min(1, alpha))) * 255);
  return `&H${a.toString(16).padStart(2, "0").toUpperCase()}${h.slice(4, 6)}${h.slice(2, 4)}${h.slice(0, 2)}`.toUpperCase();
}
/** The colour part of an override tag (\1c&HBBGGRR&). */
const tagCol = (hex: string) => `&H${col(hex).slice(4)}&`;
const tagAlpha = (alpha: number) => `&H${Math.round((1 - Math.max(0, Math.min(1, alpha))) * 255).toString(16).padStart(2, "0").toUpperCase()}&`;

export function assTime(t: number): string {
  const cs = Math.max(0, Math.round(t * 100));
  const h = Math.floor(cs / 360000);
  const m = Math.floor((cs % 360000) / 6000);
  const s = Math.floor((cs % 6000) / 100);
  return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}.${String(cs % 100).padStart(2, "0")}`;
}

export type Ev = { layer: number; start: number; end: number; style: string; text: string };

/**
 * Where something drawn a frame at a time changes: halfway between two frames (frame k of the
 * edit is at k / fps), counted from the frame at t. An event's times are written in hundredths
 * of a second, so an edge on a frame's own time lands just before it or just after it by the
 * rounding: one step shows twice and the next not at all (at 30 a second, every third). Halfway
 * between, each frame has its own step.
 */
export function frameEdge(t: number, fps: number): (k: number) => number {
  const f = Math.round(t * fps);
  return (k) => (f + k - 0.5) / fps;
}

/** The frame's measures for text and shapes (a vertical frame scales from its width). */
export function metrics(W: number, H: number) {
  const unit = Math.min(W, H) / 1080; // 1 at 1080p
  return { W, H, unit, mx: Math.round(W * 0.05), my: Math.round(H * 0.05), stroke: Math.max(2, Math.round(6 * unit)) };
}

export function header(W: number, H: number): string {
  const m = metrics(W, H);
  const u = m.unit;
  const sz = (pct: number) => Math.round((Math.min(W, H) * pct) / 100);
  const S = (name: string, font: string, size: number, prim: string, outline: string, back: string, bold: number, border: number, out: number, shadow: number, align: number, ml: number, mr: number, mv: number) =>
    `Style: ${name},${font},${size},${prim},&H000000FF,${outline},${back},${bold},0,0,0,100,100,0,0,${border},${out},${shadow},${align},${ml},${mr},${mv},1`;
  const white = "&H00FFFFFF";
  const black = "&H00000000";
  return [
    "[Script Info]",
    "ScriptType: v4.00+",
    `PlayResX: ${W}`,
    `PlayResY: ${H}`,
    "ScaledBorderAndShadow: yes",
    "WrapStyle: 0",
    "YCbCr Matrix: TV.709",
    "",
    "[V4+ Styles]",
    "Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding",
    // captions: clean (on a plate), bold (heavy, stroked), keywords (big)
    S("Cap", "Inter SemiBold", sz(4.6), white, "&H50101010", "&H50101010", 0, 3, Math.round(10 * u), 0, 2, m.mx, m.mx, Math.round(H * 0.07)),
    S("CapBold", "Montserrat ExtraBold", sz(6.2), white, black, "&H80000000", 0, 1, Math.round(7 * u), Math.round(2 * u), 2, m.mx, m.mx, Math.round(H * 0.3)),
    S("Key", "Montserrat ExtraBold", sz(8), white, "&H00101010", "&H80000000", 0, 1, Math.round(6 * u), Math.round(2 * u), 5, m.mx, m.mx, 0),
    // titles and text
    S("Title", "Inter Display ExtraBold", sz(7.8), white, "&H60000000", "&H60000000", 0, 1, Math.round(7 * u), 0, 5, m.mx, m.mx, 0),
    S("Sub", "Inter Display SemiBold", sz(3.8), "&H00F0F0F0", "&H60000000", "&H60000000", 0, 1, Math.round(6 * u), 0, 5, m.mx, m.mx, 0),
    S("L3a", "Inter Display ExtraBold", sz(5.0), white, "&H60000000", "&H60000000", 0, 1, Math.round(6 * u), 0, 1, m.mx, m.mx, m.my),
    S("L3b", "Inter Display SemiBold", sz(3.3), "&H00F0F0F0", "&H60000000", "&H60000000", 0, 1, Math.round(5 * u), 0, 1, m.mx, m.mx, m.my),
    S("Label", "Inter Display Bold", sz(4.0), white, "&H30141414", "&H30141414", 0, 3, Math.round(14 * u), 0, 5, m.mx, m.mx, 0),
    S("Sticker", "Comfortaa", sz(4.2), "&H00141414", col(ACCENT), "&H90000000", 1, 1, 0, 0, 5, 0, 0, 0), // (a label's words: its tape is drawn under them, labelEvs)
    S("Shape", "Inter", 20, "&HFF000000", col(ACCENT), "&H80000000", 0, 1, m.stroke, 0, 7, 0, 0, 0),
    S("Hi", "Inter", 20, "&HFF000000", col(ACCENT), "&H80000000", 0, 1, m.stroke, 0, 7, 0, 0, 0), // (a highlighter's ink: multiplied, render.ts)
    S("Lit", "Inter", 20, "&HFF000000", col(ACCENT), "&H80000000", 0, 1, m.stroke, 0, 7, 0, 0, 0), // (a glowing highlighter's: screened)
    "",
    "[Events]",
    "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
  ].join("\n");
}

/** The script for the events that fall in [t0, t1) of the edit, their times made relative to t0. */
export function script(W: number, H: number, evs: Ev[], t0 = 0, t1 = Infinity): string {
  const lines = evs
    .filter((e) => e.end > t0 + 0.0005 && e.start < t1 - 0.0005)
    .sort((a, b) => a.layer - b.layer || a.start - b.start)
    .map((e) => `Dialogue: ${e.layer},${assTime(Math.max(0, e.start - t0))},${assTime(Math.min(t1, e.end) - t0)},${e.style},,0,0,0,,${shiftAnim(e, t0, t1)}`);
  return header(W, H) + "\n" + lines.join("\n") + "\n";
}

// An event cut by the part's start: its animations (\t, \fad, \move) run in its own time, so an
// event that began before the part starts its animations as if it had (the part's frames match
// the whole video's). One cut by the part's end doesn't fade out there: its fade-out is in a later part.
export function shiftAnim(e: Ev, t0: number, t1 = Infinity): string {
  let text = e.text;
  if (e.end > t1 + 0.0005) text = text.replace(/\\fad\((\d+),(\d+)\)/g, (_, a) => `\\fad(${a},0)`);
  if (e.start >= t0) return text;
  const skip = Math.round((t0 - e.start) * 1000);
  return text
    .replace(/\\fad\((\d+),(\d+)\)/g, (_, a, b) => (skip >= Number(a) ? `\\fad(0,${b})` : `\\fad(${Number(a) - skip},${b})`))
    .replace(/\\t\((-?\d+),(-?\d+),/g, (_, a, b) => `\\t(${Number(a) - skip},${Number(b) - skip},`)
    .replace(/\\move\(([^,()]+),([^,()]+),([^,()]+),([^,()]+),(-?\d+),(-?\d+)\)/g, (_, x1, y1, x2, y2, a, b) => `\\move(${x1},${y1},${x2},${y2},${Number(a) - skip},${Number(b) - skip})`);
}

// ---------------------------------------------------------------- marks

const R = (x: number) => Math.round(x * 10) / 10;

/**
 * A pop: from `from`% of its size past 100 to `over`% and back, in ms. Every leg is eased (\t's
 * exponent: under 1 slows into its end, over 1 leaves its start slowly): quick out of nothing and
 * slowing into the turn, leaving the turn slowly, then a soft landing. No leg is linear.
 */
export function popTags(from: number, over: number, ms: number): string {
  const sc = (v: number) => `\\fscx${R(v)}\\fscy${R(v)}`;
  const up = Math.round(ms * 0.42);
  const mid = Math.round(ms * 0.7);
  return `${sc(from)}\\t(0,${up},0.5,${sc(over)})\\t(${up},${mid},1.7,${sc(100 + (over - 100) * 0.3)})\\t(${mid},${ms},0.6,${sc(100)})`;
}

export type Callout = {
  id: string; // (seeds its hand-drawn unevenness: the same mark in every frame and every render)
  shape: "circle" | "box" | "arrow" | "underline" | "highlight" | "spotlight" | "check" | "cross" | "bracket";
  box?: number[]; // fractions x, y, w, h
  tail?: number[];
  tip?: number[];
  color?: string;
  style?: "marker" | "glow";
  label?: string;
  animate?: "draw" | "pop" | "fade";
  exit?: "fade" | "undraw" | "cut";
  track?: { t: number; x: number; y: number }[]; // follow: where its target's centre is at each time of the edit (fractions): the mark and its label move with it
  room?: Room | null; // what was measured of the frame it lands on (room.ts): fits it to its target, clear of what is beside it
  start: number;
  end: number;
};

/** How long a mark takes to draw on (s): about a pen's speed, between 0.35 and 0.6 s. */
export const DRAW_TIME: Record<string, number> = { circle: 0.55, box: 0.6, arrow: 0.55, underline: 0.35, highlight: 0.45, check: 0.35, cross: 0.45, bracket: 0.4, spotlight: 0.45 };

/** The marker's width at the widest (px): about 0.9% of a 1080p frame, scaled with the frame. */
export const markWidth = (W: number, H: number) => Math.max(3, 10 * metrics(W, H).unit);

/**
 * A callout's events: a hand-drawn mark (sketch.ts) in its colour. A marker ("marker", the
 * default) sits on a thin soft dark edge so yellow reads on a busy picture; "glow" (white or a
 * brand colour, for dark footage) sits on a soft halo of its own colour. "draw" (the default)
 * reveals the strokes along their paths, one event a frame, an arrowhead landing last with an
 * overshoot; then it holds, and leaves by fading (or un-drawing). A label pops in at the
 * stroke's end once the stroke has landed.
 */
export function callout(c: Callout, W: number, H: number, fps = 30): Ev[] {
  const evs = drawn(c, W, H, fps);
  return c.track && c.track.length > 1 ? carried(evs, c.track, W, H) : evs;
}

/**
 * A mark's events moved with what it follows: each cut at the track's keys, its place sliding from
 * one key's offset to the next (its own animations kept in their time, as a part's cut keeps them).
 */
function carried(evs: Ev[], track: { t: number; x: number; y: number }[], W: number, H: number): Ev[] {
  const at = (t: number): P => {
    let k = track[0];
    if (t >= track[track.length - 1].t) k = track[track.length - 1];
    else if (t > track[0].t) {
      const i = track.findIndex((q) => q.t >= t);
      const a = track[i - 1];
      const b = track[i];
      const f = (t - a.t) / Math.max(1e-6, b.t - a.t);
      k = { t, x: a.x + (b.x - a.x) * f, y: a.y + (b.y - a.y) * f };
    }
    return [(k.x - track[0].x) * W, (k.y - track[0].y) * H];
  };
  const out: Ev[] = [];
  for (const e of evs) {
    const cuts = [e.start, ...track.map((q) => q.t).filter((t) => t > e.start + 0.02 && t < e.end - 0.02), e.end];
    for (let i = 0; i + 1 < cuts.length; i++) {
      const [a, b] = [cuts[i], cuts[i + 1]];
      const [d0, d1] = [at(a), at(b)];
      const still = Math.abs(d0[0] - d1[0]) < 0.05 && Math.abs(d0[1] - d1[1]) < 0.05;
      const text = shiftAnim(e, a, b).replace(/\\pos\((-?[\d.]+),(-?[\d.]+)\)/, (_, x, y) =>
        still ? `\\pos(${R(Number(x) + d0[0])},${R(Number(y) + d0[1])})` : `\\move(${R(Number(x) + d0[0])},${R(Number(y) + d0[1])},${R(Number(x) + d1[0])},${R(Number(y) + d1[1])})`);
      out.push({ ...e, start: a, end: b, text });
    }
  }
  return out;
}

function drawn(c: Callout, W: number, H: number, fps = 30): Ev[] {
  const m = metrics(W, H);
  const glow = c.style === "glow";
  const color = c.color || (glow ? "#FFFFFF" : ACCENT);
  const out: Ev[] = [];
  const r = rng(`${c.id}:${c.shape}`);
  const full = markWidth(W, H);
  const px = (b: number[]) => ({ x: b[0] * W, y: b[1] * H, w: Math.max(4, b[2] * W), h: Math.max(4, b[3] * H) });
  // a mark that goes round or under a thing takes what was measured of it: what is really in the
  // box, and the plain ground on each side (px; null: no measure there)
  const fitted = !!(c.room?.box && c.room.clear) && (c.shape === "circle" || c.shape === "box" || c.shape === "underline");
  const b = px(fitted ? c.room!.box! : (c.box ?? [0.4, 0.4, 0.2, 0.2]));
  const gaps: (number | null)[] = fitted ? c.room!.clear!.map((g, i) => (g == null ? null : g * (i % 2 ? W : H))) : [null, null, null, null];
  // thin enough to pass between the thing and what is next to it (never under a third of itself)
  const tight = Math.min(...(c.shape === "underline" ? [gaps[2]] : gaps).map((g) => g ?? Infinity));
  const width = Math.max(full * 0.34, Math.min(full, tight - 3));
  /** How far a line runs from each side: as far as it would with room (want), half-way into a smaller gap. */
  const pads = (want: number[]) => want.map((w, i) => (gaps[i] == null ? w : Math.min(w, Math.max(width / 2 + 1.5, gaps[i]! / 2))));
  const total = c.end - c.start;
  const exitT = c.exit === "cut" ? 0 : Math.min(0.25, total / 4);
  const anim = c.animate ?? "draw";
  // (nothing is drawn in the outermost 2% of the frame: a stroke cut off by the edge reads as a mistake)
  const edge = Math.max(full, Math.min(W, H) * 0.02);
  const safe = [edge, edge, W - edge, H - edge];
  if (c.shape === "spotlight") {
    // the frame dimmed (about 60%) around a soft-edged ellipse fitted round the box, easing in
    const outer = `m ${-W * 4} ${-H * 4} l ${W * 12} ${-H * 4} l ${W * 12} ${H * 12} l ${-W * 4} ${H * 12}`; // (past the edges, so the blur never lightens them)
    const cx = (b.x + b.w / 2) * 8;
    const cy = (b.y + b.h / 2) * 8;
    const a = ((b.w * 1.22) / 2) * 8;
    const bb = ((b.h * 1.22) / 2) * 8;
    const k = 0.5523;
    const R8 = Math.round;
    const hole = `m ${R8(cx)} ${R8(cy - bb)} b ${R8(cx - k * a)} ${R8(cy - bb)} ${R8(cx - a)} ${R8(cy - k * bb)} ${R8(cx - a)} ${R8(cy)} b ${R8(cx - a)} ${R8(cy + k * bb)} ${R8(cx - k * a)} ${R8(cy + bb)} ${R8(cx)} ${R8(cy + bb)} b ${R8(cx + k * a)} ${R8(cy + bb)} ${R8(cx + a)} ${R8(cy + k * bb)} ${R8(cx + a)} ${R8(cy)} b ${R8(cx + a)} ${R8(cy - k * bb)} ${R8(cx + k * a)} ${R8(cy - bb)} ${R8(cx)} ${R8(cy - bb)}`;
    const inMs = Math.round(Math.min(DRAW_TIME.spotlight, total / 3) * 1000);
    const outMs = Math.round(exitT * 1000) + 100;
    const feather = Math.round(Math.max(12, Math.min(b.w, b.h) * 0.09));
    out.push({ layer: 9, start: c.start, end: c.end, style: "Shape", text: `{\\an7\\pos(0,0)\\fad(0,${outMs})\\1c&H000000&\\1a&HFF&\\t(0,${inMs},0.5,\\1a&H64&)\\bord0\\shad0\\blur${feather}\\p4}${outer} ${hole}{\\p0}` });
    if (c.label) {
      // just under the lit place (else over it), on the dimmed picture
      const mx = b.x + b.w / 2;
      const cands: [P, P][] = [[[mx, b.y + b.h * 1.11], [0, 1]], [[mx, b.y - b.h * 0.11], [0, -1]], [[b.x + b.w * 1.11, b.y + b.h / 2], [1, 0]], [[b.x - b.w * 0.11, b.y + b.h / 2], [-1, 0]]];
      out.push(...labelEvs(c.label, cands, [], [b.x - b.w * 0.11, b.y - b.h * 0.11, b.x + b.w * 1.11, b.y + b.h * 1.11], W, H, c, c.start + inMs / 1000, 0).evs);
    }
    return out;
  }
  let mark: Mark;
  let head = false;
  let tailP: P | null = null;
  let about: P = [b.x + b.w / 2, b.y + b.h / 2];
  if (c.shape === "circle") {
    let fit = {};
    if (fitted) {
      const py = Math.max(1.3 * full, Math.min(3 * full, 0.38 * Math.min(b.w, b.h))) + width / 2;
      // (squeezed across: longer ends, so the loop stays a loop and not a box)
      const want = loopPads(b.w, b.h, py);
      const got = pads(want);
      const wide = b.w >= b.h;
      if (Math.min(got[wide ? 0 : 1], got[wide ? 2 : 3]) < py * 0.6) for (const i of wide ? [1, 3] : [0, 2]) want[i] = Math.max(want[i], Math.min(b.w, b.h) * 1.3);
      fit = { strict: true, pad: pads(want) };
    }
    mark = circleMark(b.x, b.y, b.w, b.h, width, r, fit);
  } else if (c.shape === "box") mark = boxMark(b.x, b.y, b.w, b.h, width, r, fitted ? { pad: pads([full * 1.6, full * 1.6, full * 1.6, full * 1.6]) } : {});
  else if (c.shape === "underline") mark = underlineMark(b.x, b.y, b.w, b.h, width, r, fitted ? pads([0, 0, full * 1.4, 0])[2] : full * 1.4);
  else if (c.shape === "highlight") mark = highlightMark(b.x, b.y, b.w, b.h, r);
  else if (c.shape === "check") mark = checkMark(b.x, b.y, b.w, b.h, width, r);
  else if (c.shape === "cross") mark = crossMark(b.x, b.y, b.w, b.h, width, r);
  else if (c.shape === "bracket") mark = bracketMark(b.x, b.y, b.w, b.h, width, r);
  else {
    const tip: P = c.tip ? [c.tip[0] * W, c.tip[1] * H] : [b.x + b.w / 2, b.y + b.h / 2];
    let tail: P;
    if (c.tail) tail = [Math.max(safe[0] + full, Math.min(safe[2] - full, c.tail[0] * W)), Math.max(safe[1] + full, Math.min(safe[3] - full, c.tail[1] * H))];
    else {
      // from outside in (toward the nearer edge, where a talking head usually isn't), about a fifth of the frame long, kept in frame
      const L = Math.min(W, H) * 0.24;
      let sx = tip[0] > W / 2 ? 1 : -1;
      let sy = tip[1] > H / 2 ? 1 : -1;
      if (tip[0] + sx * L * 0.85 > W - m.mx || tip[0] + sx * L * 0.85 < m.mx) sx = -sx;
      if (tip[1] + sy * L * 0.55 > H - m.my || tip[1] + sy * L * 0.55 < m.my) sy = -sy;
      tail = [tip[0] + sx * L * 0.85, tip[1] + sy * L * 0.55];
      // (a photo is busy everywhere: there the usual way in stays)
      if (c.room?.grid && busyIn(c.room.grid, [0, 0, 1, 1]) < 0.5) {
        // of the ways in that stay in the frame (each quarter; as it is, steeper, flatter), the one
        // whose shaft crosses the least and whose tail (and the label at it) lies on the plainest ground
        let best = Infinity;
        let i = 0;
        const near = (q: P, rx: number, ry: number) => busyIn(c.room!.grid, [(q[0] - rx) / W, (q[1] - ry) / H, (q[0] + rx) / W, (q[1] + ry) / H]);
        for (const [kx, ky] of [[0.85, 0.55], [0.55, 0.85], [1, 0.22]]) {
          for (const [x, y] of [[sx, sy], [sx, -sy], [-sx, sy], [-sx, -sy]]) {
            const q: P = [tip[0] + x * L * kx, tip[1] + y * L * ky];
            const n = i++;
            if (q[0] > W - m.mx || q[0] < m.mx || q[1] > H - m.my || q[1] < m.my) continue;
            let score = n * 0.01;
            // (the shaft, but for its last quarter: it points at something)
            for (const t of [0, 0.25, 0.5, 0.75]) score += Math.ceil(near([q[0] + (tip[0] - q[0]) * t, q[1] + (tip[1] - q[1]) * t], full * 2, full * 2) * 4);
            if (c.label) score += Math.round(near([q[0] + x * W * 0.05, q[1] + y * H * 0.03], W * 0.09, H * 0.05) * 8);
            if (score < best) (best = score), (tail = q);
          }
        }
      }
    }
    mark = arrowMark(tail, tip, width * 1.15, r);
    head = true;
    tailP = tail;
    about = tip;
  }
  const hi = c.shape === "highlight";
  if (!hi) mark = keepIn(mark, about, safe);
  const hiColor = c.color || ACCENT;
  const blur = Math.max(1, 2 * m.unit);
  // under a marker: its outline, ~2.5 px a side, soft, ~35% black, nudged down a touch (a shadow);
  // under a glow: a wide soft halo of its own colour
  const under = glow
    ? `\\1c${tagCol(color)}\\1a&H90&\\bord0\\shad0\\blur${Math.round(Math.max(4, 9 * m.unit))}`
    : `\\1c&H000000&\\1a&HA6&\\bord0\\shad0\\blur${blur.toFixed(1)}`;
  const thin = width / full; // (a thinned line's edge and halo thin with it)
  const grow = (glow ? full * 1.6 : 5 * m.unit) * thin;
  const nudge = glow ? 0 : Math.round(1.5 * m.unit * thin * 10) / 10;
  // a highlighter's ink is see-through, two passes denser where they overlap, in a script of its
  // own the render blends as ink is (render.ts): a marker's ("Hi") multiplied, so dark words under
  // it stay dark; a glow's ("Lit", the accent unless a colour is given: a white band on dark
  // footage would grey it out) screened, so light words stay light
  const solid = `\\1c${tagCol(color)}\\1a&H00&\\bord0\\shad0\\blur0.6`;
  const inkTag = hi ? `\\1c${tagCol(hiColor)}\\1a&H${glow ? "80" : "70"}&\\bord0\\shad0\\blur${glow ? 2 : 0.8}` : solid;
  const inkStyle = hi ? (glow ? "Lit" : "Hi") : "Shape";
  /** One state of a mark (its first f drawn) from start to end: its soft edge under it, its ink over. */
  const pair = (mk: Mark, start: number, end: number, f: number, extra = "", o: { head?: boolean; ink?: boolean } = {}) => {
    if (end - start < 0.001) return;
    const parts = markParts(mk, f, 0, !!o.head);
    if (!parts.some(Boolean)) return;
    const tagOf = o.ink ? inkTag : solid;
    if (!o.ink) out.push({ layer: 10, start, end, style: "Shape", text: `{\\an7\\pos(${nudge},${nudge})${extra}${under}\\p4}${markAt(mk, f, grow, !!o.head)}{\\p0}` });
    if (mk.passes) for (const d of parts.filter(Boolean)) out.push({ layer: 11, start, end, style: o.ink ? inkStyle : "Shape", text: `{\\an7\\pos(0,0)${extra}${tagOf}\\p4}${d}{\\p0}` });
    else out.push({ layer: 11, start, end, style: o.ink ? inkStyle : "Shape", text: `{\\an7\\pos(0,0)${extra}${tagOf}\\p4}${parts.filter(Boolean).join(" ")}{\\p0}` });
  };
  const half = 0.5 / fps;
  const frameT = frameEdge(c.start, fps); // (events change between frames, never on one)
  const fadeOut = c.exit === "fade" || !c.exit ? `\\fad(0,${Math.round(exitT * 1000)})` : "";
  const o = { head, ink: hi };
  let landed = c.start + 0.12;
  if (anim === "draw") {
    const D = Math.min(DRAW_TIME[c.shape] ?? 0.5, Math.max(0.15, total - exitT - 0.2));
    const K = Math.max(1, Math.round(D * fps));
    for (let k = 0; k < K; k++) pair(mark, Math.max(c.start, frameT(k)), frameT(k + 1), (k + 1) / K, "", o);
    const undo = frameEdge(c.end - exitT, fps);
    const holdEnd = c.exit === "undraw" ? undo(0) : c.end;
    pair(mark, frameT(K), holdEnd, 1, fadeOut, o);
    if (c.exit === "undraw") {
      const U = Math.max(1, Math.round(exitT * fps));
      for (let k = 0; k < U; k++) pair(mark, undo(k), k === U - 1 ? Math.max(c.end, undo(U)) : undo(k + 1), 1 - (k + 1) / (U + 1), "", o);
    }
    landed = frameT(K);
  } else {
    const fadeIn = anim === "fade" ? 220 : 120;
    const pop = anim === "pop" ? `\\org(${Math.round(b.x + b.w / 2)},${Math.round(b.y + b.h / 2)})\\fscx85\\fscy85\\t(0,240,0.4,\\fscx100\\fscy100)` : "";
    pair(mark, c.start, c.end, 1, `\\fad(${fadeIn},${Math.round(exitT * 1000)})${pop}`, o);
  }
  if (c.label) {
    // tied to the stroke: at its end first (an arrow's tail, where it comes from; where a loop
    // closes), else off the stroke's nearest point on another side
    const all = mark.strokes.flatMap((s) => s.pts);
    const cands: [P, P][] = [];
    const target = [b.x, b.y, b.x + b.w, b.y + b.h];
    let tie = 2.2 * full;
    if (tailP) {
      const tip = mark.strokes[1].pts[0];
      const L = Math.hypot(tailP[0] - tip[0], tailP[1] - tip[1]) || 1;
      const d: P = [(tailP[0] - tip[0]) / L, (tailP[1] - tip[1]) / L];
      const t0 = mark.strokes[0].pts[0];
      cands.push([t0, d], [t0, [0, Math.sign(d[1] || 1)]], [t0, [Math.sign(d[0] || 1), 0]], [t0, [0, -Math.sign(d[1] || 1)]], [t0, [-Math.sign(d[0] || 1), 0]]);
      tie = 0; // (the arrow is the tie)
    } else {
      const last = mark.strokes[mark.strokes.length - 1].pts;
      const e = last[last.length - 1];
      const L = Math.hypot(e[0] - about[0], e[1] - about[1]) || 1;
      cands.push([e, [(e[0] - about[0]) / L, (e[1] - about[1]) / L]]);
      // the stroke's outermost point each way: right, up and right, down and right, under, over, left…
      for (const deg of [0, -40, 40, 90, -90, 180, -140, 140]) {
        const d: P = [Math.cos((deg * Math.PI) / 180), Math.sin((deg * Math.PI) / 180)];
        let best = all[0];
        for (const q of all) if ((q[0] - about[0]) * d[0] + (q[1] - about[1]) * d[1] > (best[0] - about[0]) * d[0] + (best[1] - about[1]) * d[1]) best = q;
        cands.push([best, d]);
      }
    }
    const lab = labelEvs(c.label, cands, all, target, W, H, c, landed + (tie ? 0.07 : 0), tie);
    if (lab.tie) {
      // the tie drawn from the stroke to the label once the stroke has landed (3 frames), in the mark's ink
      const tm = tieMark(lab.tie[0], lab.tie[1], Math.max(2.5, width * 0.5), rng(`${c.id}:tie`));
      const K = Math.max(1, Math.round(0.1 * fps));
      const tieT = frameEdge(landed + half, fps);
      for (let k = 0; k < K; k++) pair(tm, tieT(k), tieT(k + 1), (k + 1) / K);
      pair(tm, tieT(K), c.end, 1, fadeOut || (c.exit === "undraw" ? `\\fad(0,${Math.round(exitT * 1000)})` : ""));
    }
    out.push(...lab.evs);
  }
  return out;
}

/** The label's size (px): about 4% of the frame's height (a vertical frame: of its width). */
export const labelSize = (W: number, H: number) => Math.round(Math.min(W, H) * 0.042);

/** About how wide a label's words are drawn (px) at a font size: Comfortaa Bold, measured per kind of letter. */
export function labelWidth(text: string, fs: number): number {
  let em = 0;
  for (const ch of text) {
    if (/[̀-ͯ​-‍⁠️]/.test(ch)) continue;
    if (ch === " ") em += LW.space;
    else if (/[iljI.,:;!'|]/.test(ch)) em += LW.narrow;
    else if (/[frt1()\[\]\-"*/\\]/.test(ch)) em += LW.slim;
    else if (/[mwMW@%]/.test(ch)) em += LW.wide;
    else if (/[A-Z&#]/.test(ch)) em += LW.upper;
    else if (ch.codePointAt(0)! > 0x2e7f) em += LW.cjk;
    else em += LW.lower;
  }
  return em * fs;
}
const LW = { space: 0.21, narrow: 0.18, slim: 0.29, wide: 0.68, upper: 0.53, cjk: 0.85, lower: 0.44 };

/**
 * A callout's label: bold rounded words on a strip of tape in the mark's colour (rounded corners,
 * uneven edges, a soft shadow), tilted a touch. It is tied to the stroke: set off a point of it
 * (cands: a point p of the stroke and the way d to go from it) by a short hand-drawn tie (tie: its
 * length, 0 for none), at the first place where it fits inside the safe margins, covers neither
 * the stroke nor what it marks, and lies on the plainest ground (the frame's busy cells, when
 * measured). It pops in once the stroke has landed: 88% → 103% → 100% in 300 ms, each leg eased.
 */
function labelEvs(text: string, cands: [P, P][], stroke: P[], target: number[], W: number, H: number, c: Callout, start: number, tie: number): { evs: Ev[]; tie: [P, P] | null } {
  const m = metrics(W, H);
  const u = m.unit;
  const fs = labelSize(W, H);
  const padX = Math.round(15 * u);
  const padY = Math.round(9 * u);
  const glow = c.style === "glow";
  const color = c.color || (glow ? "#FFFFFF" : ACCENT);
  const full = markWidth(W, H);
  const tw = Math.min(W - 2 * m.mx, labelWidth(text, fs) + 2 * padX);
  const th = fs * 0.98 + 2 * padY;
  const gap = 0.8 * full; // between the stroke and the tie (no tie: between the stroke and the tape)
  const at = ([p, d]: [P, P]) => {
    const q0: P = [p[0] + d[0] * gap, p[1] + d[1] * gap];
    const q1: P = [q0[0] + d[0] * tie, q0[1] + d[1] * tie];
    // the tape's centre lies on along d, so that the tie ends at its edge (a little under it)
    const s = Math.max(0, Math.min(Math.abs(d[0]) > 1e-6 ? tw / 2 / Math.abs(d[0]) : Infinity, Math.abs(d[1]) > 1e-6 ? th / 2 / Math.abs(d[1]) : Infinity) - (tie ? full * 0.3 : 0));
    return { q0, q1, x: q1[0] + d[0] * s, y: q1[1] + d[1] * s };
  };
  const slack = tw * 0.025 + 2; // (its tilt)
  const rectOf = (q: { x: number; y: number }) => [q.x - tw / 2 - slack, q.y - th / 2 - slack, q.x + tw / 2 + slack, q.y + th / 2 + slack];
  const fits = (q: ReturnType<typeof at>) => {
    const [x0, y0, x1, y1] = rectOf(q);
    if (x0 < m.mx * 0.6 || y0 < m.my * 0.6 || x1 > W - m.mx * 0.6 || y1 > H - m.my * 0.6) return false;
    if (x0 < target[2] && x1 > target[0] && y0 < target[3] && y1 > target[1]) return false;
    const e = full * 0.7;
    return !stroke.some((s) => s[0] > x0 - e && s[0] < x1 + e && s[1] > y0 - e && s[1] < y1 + e);
  };
  const busy = (q: ReturnType<typeof at>) => {
    const [x0, y0, x1, y1] = rectOf(q);
    return busyIn(c.room?.grid, [x0 / W, y0 / H, x1 / W, y1 / H]);
  };
  // the first that fits, unless a later one lies on clearly plainer ground
  const places = cands.map(at);
  let q = places[0];
  let best = Infinity;
  places.forEach((pl, i) => {
    if (!fits(pl)) return;
    const score = Math.round(busy(pl) * 8) + i * 0.01;
    if (score < best) (best = score), (q = pl);
  });
  const tied = best < Infinity && tie > 0;
  const x = Math.max(m.mx * 0.6 + tw / 2, Math.min(W - m.mx * 0.6 - tw / 2, q.x));
  const y = Math.max(m.my * 0.6 + th / 2, Math.min(H - m.my * 0.6 - th / 2, q.y));
  const ink = dark(color) ? "&HFFFFFF&" : "&H141414&";
  const rr = rng(c.id + ":label");
  const tilt = ((rr() - 0.5) * 5).toFixed(1);
  const shape = tape(tw, th, rr);
  const end = Math.max(start + 0.3, c.end);
  const t0 = Math.min(start, end - 0.3);
  const pop = `\\fad(70,180)${popTags(88, 103, 300)}`;
  const pos = (dx: number, dy: number) => `\\an5\\pos(${R(x + dx)},${R(y + dy)})\\frz${tilt}`;
  return {
    tie: tied ? [q.q0, q.q1] : null,
    evs: [
      // a soft shadow under the tape, the tape (its edge softened), the words
      { layer: 12, start: t0, end, style: "Shape", text: `{${pos(1.5 * u, 3.5 * u)}\\1c&H000000&\\1a&H8C&\\bord0\\shad0\\blur${Math.max(2, Math.round(5 * u))}${pop}\\p4}${shape}{\\p0}` },
      { layer: 13, start: t0, end, style: "Shape", text: `{${pos(0, 0)}\\1c${tagCol(color)}\\1a&H00&\\bord0\\shad0\\blur${Math.max(0.6, 1.1 * u).toFixed(1)}${pop}\\p4}${shape}{\\p0}` },
      { layer: 14, start: t0, end, style: "Sticker", text: `{${pos(0, fs * 0.02)}\\fs${fs}\\1c${ink}\\bord0\\shad0${pop}}${esc(text)}` },
    ],
  };
}

/** Whether a colour is dark (white words read on it). */
export function dark(hex: string): boolean {
  const m = /^#?([0-9a-f]{6})$/i.exec(hex ?? "");
  if (!m) return false;
  const n = parseInt(m[1], 16);
  const lum = 0.2126 * ((n >> 16) & 255) + 0.7152 * ((n >> 8) & 255) + 0.0722 * (n & 255);
  return lum < 140;
}

// ---------------------------------------------------------------- text

export type TextAnim = "pop" | "rise" | "slide" | "wipe" | "words" | "fade";
export type TextOp = { text: string; sub?: string; style: "title" | "lower-third" | "label" | "keyword" | "end-card"; pos?: number[] | null; start: number; end: number; plate?: boolean; anim?: TextAnim; color?: string };
/** Each style's entrance when none is asked for. */
export const TEXT_ANIM: Record<TextOp["style"], TextAnim> = { title: "rise", "end-card": "rise", "lower-third": "wipe", label: "pop", keyword: "pop" };

/** Breaks a line into at most n lines of about equal length (never inside a word). */
export function balance(text: string, n: number, maxChars: number): string[] {
  const words = text.trim().split(/\s+/).filter(Boolean);
  if (!words.length) return [];
  const total = text.trim().length;
  if (total <= maxChars || n <= 1) return [words.join(" ")];
  const lines = Math.min(n, Math.ceil(total / maxChars));
  const target = total / lines;
  const out: string[] = [];
  let cur = "";
  for (const w of words) {
    if (cur && (cur + " " + w).length > target * 1.15 && out.length < lines - 1) {
      out.push(cur);
      cur = w;
    } else cur = cur ? `${cur} ${w}` : w;
  }
  if (cur) out.push(cur);
  return out;
}

/**
 * Kinetic entrances (all eased, none linear): pop (scales a little past 100% and settles), rise
 * (comes up 3% of the frame while its letters close in) and slide (in from the left), both frame
 * by frame on an ease-out (libass moves only in straight time),
 * wipe (revealed left to right behind an accent bar, the lower-third look), words (word by word,
 * each flashing the accent as it lands), fade.
 */
export function textEvents(o: TextOp, W: number, H: number, fps = 30): Ev[] {
  const m = metrics(W, H);
  const dur = Math.round((o.end - o.start) * 1000);
  const fade = (a: number, b: number) => `\\fad(${Math.min(a, dur / 3) | 0},${Math.min(b, dur / 3) | 0})`;
  const vertical = H > W;
  const plate = o.plate ? `\\4c&H141414&\\4a&H50&\\shad${Math.round(18 * m.unit)}\\xshad0\\yshad0` : "";
  const accent = tagCol(o.color || ACCENT);
  const anim = o.anim ?? TEXT_ANIM[o.style];
  const out: Ev[] = [];
  const u = m.unit;
  /** The entrance's tags (an5/an7 text at x, y), and any extra events (slide's frames). */
  const enter = (layer: number, style: string, an: number, x: number, y: number, body: string, startAt = o.start, extra = ""): void => {
    const t0 = startAt;
    const pos = `\\an${an}\\pos(${R(x)},${R(y)})`;
    if (style !== "Label" && style !== "Key") extra += `\\blur${Math.round(5 * u)}`;
    if (anim === "slide") return stepIn(layer, style, an, x, y, body, t0, 0.4, Math.min(W, H) * 0.06, 0, 0, `${extra}${plate}`, 250);
    if (anim === "rise") return stepIn(layer, style, an, x, y, body, t0, 0.55, 0, H * 0.03, 14 * u, `${extra}${plate}`, 300);
    let tags = "";
    if (anim === "pop") tags = `\\fad(90,${Math.min(180, dur / 3) | 0})${popTags(78, 105, 380)}`;
    else if (anim === "wipe") {
      // a clip opening left to right, ease-out
      const w = W;
      tags = `\\clip(${R(x - 4)},${R(y - H * 0.2)},${R(x - 4)},${R(y + H * 0.2)})\\t(80,480,0.45,\\clip(${R(x - 4)},${R(y - H * 0.2)},${R(w)},${R(y + H * 0.2)}))${fade(0, 250)}`;
    } else if (anim === "words") {
      // every word hidden, then landing one after another in the accent, settling to white
      const words = body.split(" ");
      const step = Math.min(220, Math.max(90, (Math.min(dur, 2400) * 0.5) / Math.max(1, words.length)));
      const b = words.map((w, i) => `{\\alpha&HFF&\\t(${Math.round(i * step)},${Math.round(i * step + 90)},\\alpha&H00&\\1c${accent})\\t(${Math.round(i * step + 220)},${Math.round(i * step + 420)},\\1c&HFFFFFF&)}${w}`).join(" ");
      out.push({ layer, start: t0, end: o.end, style, text: `{${pos}\\fad(0,${Math.min(250, dur / 3) | 0})${extra}${plate}}${b}` });
      return;
    } else tags = fade(220, 250);
    out.push({ layer, start: t0, end: o.end, style, text: `{${pos}${tags}${extra}${plate}}${body}` });
  };
  /**
   * An entrance that moves: from dx to the left and dy below (letters sp apart) to its place over
   * secs, a frame at a time on an ease-out, fading in as it comes (libass's own move is linear: it
   * would start and stop with a jerk); then held, fading out at its end.
   */
  function stepIn(layer: number, style: string, an: number, x: number, y: number, body: string, t0: number, secs: number, dx: number, dy: number, sp: number, extra: string, outMs: number): void {
    const n = Math.max(1, Math.min(Math.round(secs * fps), Math.floor((o.end - t0) * fps) - 1));
    const edge = frameEdge(t0, fps); // (each step on its own frame: the edges are between frames)
    for (let k = 0; k < n; k++) {
      const e = 1 - Math.pow(1 - (k + 1) / n, 3);
      const a = Math.round(255 * (1 - e));
      out.push({ layer, start: k ? edge(k) : t0, end: edge(k + 1), style, text: `{\\an${an}\\pos(${(x - dx * (1 - e)).toFixed(2)},${(y + dy * (1 - e)).toFixed(2)})\\alpha&H${a.toString(16).padStart(2, "0").toUpperCase()}&${sp ? `\\fsp${(sp * (1 - e)).toFixed(2)}` : ""}${extra}}${body}` });
    }
    out.push({ layer, start: edge(n), end: o.end, style, text: `{\\an${an}\\pos(${R(x)},${R(y)})\\fad(0,${Math.min(outMs, dur / 3) | 0})${extra}}${body}` });
  }
  if (o.style === "title" || o.style === "end-card") {
    const max = vertical ? 16 : 26;
    const lines = balance(o.text, 3, max);
    const cx = o.pos ? o.pos[0] * W : W / 2;
    const cy = o.pos ? o.pos[1] * H : o.style === "end-card" ? H * 0.42 : H * (o.sub ? 0.45 : 0.5);
    enter(20, "Title", 5, cx, cy, escLines(lines), o.start, o.plate ? `\\bord${Math.round(3 * u)}` : "");
    if (o.sub) {
      const subY = cy + (Math.min(W, H) * 0.075 * lines.length) / 2 + Math.min(W, H) * 0.05;
      // the accent rule between title and sub, drawn out from the middle
      const half = Math.min(W, H) * 0.06;
      const rule = `m ${R(-half)} 0 l ${R(half)} 0 l ${R(half)} ${R(5 * u)} l ${R(-half)} ${R(5 * u)}`;
      out.push({ layer: 20, start: o.start + 0.2, end: o.end, style: "Shape", text: `{\\an5\\pos(${R(cx)},${R(subY - Math.min(W, H) * 0.035)})\\1c${accent}\\1a&H00&\\bord0\\shad0\\fscx0\\t(0,400,0.45,\\fscx100)${fade(0, 250)}\\p1}${rule}{\\p0}` });
      stepIn(20, "Sub", 5, cx, subY, esc(o.sub), o.start + 0.3, 0.45, 0, 12 * u, 0, `\\blur${Math.round(4 * u)}${plate}`, 250);
    }
  } else if (o.style === "lower-third") {
    // name over role at the bottom left, clear of the caption zone (captions move up); an accent
    // bar wipes in first and the name is revealed from it
    const x = o.pos ? o.pos[0] * W : m.mx;
    const y = o.pos ? o.pos[1] * H : H * (vertical ? 0.66 : 0.73);
    const nameSize = Math.round(Math.min(W, H) * 0.05);
    const barH = nameSize * (o.sub ? 2.75 : 1.35);
    const bw = Math.max(4, Math.round(7 * u));
    out.push({ layer: 21, start: o.start, end: o.end, style: "Shape", text: `{\\an7\\pos(${R(x)},${R(y - nameSize * 0.1)})\\1c${accent}\\1a&H00&\\bord0\\shad0\\fscy0\\t(0,260,0.5,\\fscy100)${fade(0, 250)}\\p1}m 0 0 l ${bw} 0 l ${bw} ${R(barH)} l 0 ${R(barH)}{\\p0}` });
    const tx = x + bw + Math.round(16 * u);
    enter(21, "L3a", 7, tx, y, esc(o.text), o.start + 0.1);
    if (o.sub) out.push({ layer: 21, start: o.start + 0.25, end: o.end, style: "L3b", text: `{\\an7\\pos(${R(tx)},${R(y + nameSize * 1.45)})\\blur${Math.round(4 * u)}${fade(300, 250)}\\clip(${R(tx - 4)},0,${R(tx - 4)},${H})\\t(0,420,0.45,\\clip(${R(tx - 4)},0,${W},${H}))}${esc(o.sub)}` });
  } else if (o.style === "label") {
    const x = o.pos ? o.pos[0] * W : W / 2;
    const y = o.pos ? o.pos[1] * H : H * 0.15;
    enter(21, "Label", 5, x, y, esc(o.text));
  } else if (o.style === "keyword") {
    const x = o.pos ? o.pos[0] * W : W / 2;
    const y = o.pos ? o.pos[1] * H : H * (vertical ? 0.4 : 0.32);
    enter(22, "Key", 5, x, y, esc(o.text.toUpperCase()));
  }
  return out;
}

/** The longest line a text style takes (warns past it). */
export const TEXT_LIMITS: Record<string, number> = { title: 60, "end-card": 80, "lower-third": 40, label: 48, keyword: 18 };
export const tag = { col: tagCol, alpha: tagAlpha };
