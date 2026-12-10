// switchboard_video: the room around what a mark points at. A circle round a number on a screen
// recording must not strike through the label above it or the line below, and its label must not
// land on other words. So when a mark is made the tool looks at the frame once: it finds what is
// really in the box (the model's box is loose), how much plain ground lies on each side before
// the next thing, and where the frame is plain enough to take a label. A photo (a face, a room)
// has no plain ground: there the answer is "no measure" and the mark is drawn by its box alone.

import { runBytes } from "./media.ts";

/** A grey picture: one byte a pixel. */
export type Gray = { g: Uint8Array; w: number; h: number };

/**
 * What was measured for a mark: `box`, what is in the model's box (fractions of the frame);
 * `clear`, the plain ground past each side of it before the next thing [top, right, bottom, left]
 * (fractions of the frame's height for top and bottom, of its width for the sides; null: not
 * plain there, or plain as far as was looked); `grid`, the frame's busy cells (GRID_W a row, "1" busy).
 */
export type Room = { box?: number[]; clear?: (number | null)[]; grid?: string };

export const GRID_W = 48;
const QUIET = 22; // a row or column whose greys differ by less is plain ground (text on a screen differs by 60 and more)

/** One frame of a file as grey bytes, at most maxW wide. demux: the file's format when known. */
export async function grayFrame(file: string, t: number, o: { demux?: string; maxW?: number } = {}): Promise<Gray | null> {
  // (pgm: the size comes with the bytes)
  const b = await runBytes("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "error", "-ss", String(Math.max(0, t)), "-protocol_whitelist", "file,pipe", ...(o.demux ? ["-f", o.demux] : []), "-i", file, "-frames:v", "1", "-vf", `scale='min(${Math.round(o.maxW ?? 1920)},iw)':-2:flags=area,format=gray`, "-f", "image2pipe", "-c:v", "pgm", "-"]);
  return b ? parsePgm(b) : null;
}

/** The part of a grey picture a window shows (scale, centre in fractions): what is on screen under a zoom or a crop. */
export function windowOf(p: Gray, win: { scale: number; cx: number; cy: number }): Gray {
  const w = Math.max(1, Math.round(p.w / win.scale));
  const h = Math.max(1, Math.round(p.h / win.scale));
  const x0 = Math.max(0, Math.min(p.w - w, Math.round(win.cx * p.w - w / 2)));
  const y0 = Math.max(0, Math.min(p.h - h, Math.round(win.cy * p.h - h / 2)));
  const g = new Uint8Array(w * h);
  for (let y = 0; y < h; y++) g.set(p.g.subarray((y0 + y) * p.w + x0, (y0 + y) * p.w + x0 + w), y * w);
  return { g, w, h };
}

/** A binary PGM (P5, 8 bits) as a grey picture. */
export function parsePgm(b: Buffer): Gray | null {
  const m = /^P5\s+(\d+)\s+(\d+)\s+(\d+)\s/.exec(b.subarray(0, 40).toString("latin1"));
  if (!m || Number(m[3]) !== 255) return null;
  const w = Number(m[1]);
  const h = Number(m[2]);
  if (w < 1 || h < 1 || b.length < m[0].length + w * h) return null;
  return { g: new Uint8Array(b.buffer, b.byteOffset + m[0].length, w * h), w, h };
}

/** Whether row y is plain between x0 and x1 (or column x between y0 and y1). */
function plainRow(p: Gray, y: number, x0: number, x1: number): boolean {
  let lo = 255;
  let hi = 0;
  const o = y * p.w;
  for (let x = x0; x < x1; x++) {
    const v = p.g[o + x];
    if (v < lo) lo = v;
    if (v > hi) hi = v;
    if (hi - lo >= QUIET) return false;
  }
  return true;
}
function plainCol(p: Gray, x: number, y0: number, y1: number): boolean {
  let lo = 255;
  let hi = 0;
  for (let y = y0; y < y1; y++) {
    const v = p.g[y * p.w + x];
    if (v < lo) lo = v;
    if (v > hi) hi = v;
    if (hi - lo >= QUIET) return false;
  }
  return true;
}

/**
 * The room around a box (x, y, w, h fractions) of a grey frame: the box pulled in onto what is in
 * it, and the plain ground past each side. Null when the thing isn't on plain ground (a photo):
 * fewer than two sides have any.
 */
export function roomIn(p: Gray, box: number[]): { box: number[]; clear: (number | null)[] } | null {
  const cl = (v: number, a: number, b: number) => Math.max(a, Math.min(b, v));
  let x0 = cl(Math.round(box[0] * p.w), 0, p.w - 2);
  let y0 = cl(Math.round(box[1] * p.h), 0, p.h - 2);
  let x1 = cl(Math.round((box[0] + box[2]) * p.w), x0 + 2, p.w);
  let y1 = cl(Math.round((box[1] + box[3]) * p.h), y0 + 2, p.h);
  // pulled in onto its content, at most 40% a side (a box of plain ground stays as it is)
  const maxY = Math.floor((y1 - y0) * 0.4);
  const maxX = Math.floor((x1 - x0) * 0.4);
  let t = 0;
  let b = 0;
  let l = 0;
  let r = 0;
  while (t < maxY && plainRow(p, y0 + t, x0, x1)) t++;
  while (b < maxY && plainRow(p, y1 - 1 - b, x0, x1)) b++;
  if (t === maxY && b === maxY) t = b = 0;
  y0 += t;
  y1 -= b;
  while (l < maxX && plainCol(p, x0 + l, y0, y1)) l++;
  while (r < maxX && plainCol(p, x1 - 1 - r, y0, y1)) r++;
  if (l === maxX && r === maxX) l = r = 0;
  x0 += l;
  x1 -= r;
  // the plain ground outward, looked at as far as a mark and its label could reach
  const reachY = Math.max(24, Math.round(Math.min(p.h * 0.12, (y1 - y0) * 1.5 + p.h * 0.03)));
  const reachX = Math.max(24, Math.round(Math.min(p.w * 0.12, (y1 - y0) * 2.5 + p.w * 0.03)));
  // (rows are judged a little wider than the thing, columns a little taller: where a loop passes)
  const ex = Math.round(Math.min(reachX, (y1 - y0) * 0.6));
  const rx0 = Math.max(0, x0 - ex);
  const rx1 = Math.min(p.w, x1 + ex);
  const count = (n: number, plain: (k: number) => boolean | null): number | null => {
    for (let k = 0; k < n; k++) {
      const v = plain(k);
      if (v === null) return null; // the frame's edge: nothing there to strike
      if (!v) return k;
    }
    return null; // plain as far as was looked
  };
  const top = count(reachY, (k) => (y0 - 1 - k < 0 ? null : plainRow(p, y0 - 1 - k, rx0, rx1)));
  const bottom = count(reachY, (k) => (y1 + k >= p.h ? null : plainRow(p, y1 + k, rx0, rx1)));
  const left = count(reachX, (k) => (x0 - 1 - k < 0 ? null : plainCol(p, x0 - 1 - k, y0, y1)));
  const right = count(reachX, (k) => (x1 + k >= p.w ? null : plainCol(p, x1 + k, y0, y1)));
  // on plain ground: at least two sides have some (null counts: open ground), none of them only a hair
  const sides = [top, right, bottom, left];
  const some = sides.filter((s) => s === null || s >= 3).length;
  if (some < 2) return null;
  const f = (v: number, by: number) => Math.round((v / by) * 10000) / 10000;
  return {
    box: [f(x0, p.w), f(y0, p.h), f(x1 - x0, p.w), f(y1 - y0, p.h)],
    // (a side with no plain ground at all is a busy side: no measure there)
    clear: [top === null || top < 1 ? null : f(top, p.h), right === null || right < 1 ? null : f(right, p.w), bottom === null || bottom < 1 ? null : f(bottom, p.h), left === null || left < 1 ? null : f(left, p.w)],
  };
}

/** The frame's busy cells, GRID_W a row (square cells), as a string of 0 and 1. */
export function busyGrid(p: Gray): string {
  const cell = p.w / GRID_W;
  const rows = Math.max(1, Math.round(p.h / cell));
  let out = "";
  for (let r = 0; r < rows; r++) {
    for (let c = 0; c < GRID_W; c++) {
      const x0 = Math.floor(c * cell);
      const x1 = Math.min(p.w, Math.floor((c + 1) * cell));
      const y0 = Math.floor((r * p.h) / rows);
      const y1 = Math.min(p.h, Math.floor(((r + 1) * p.h) / rows));
      let lo = 255;
      let hi = 0;
      for (let y = y0; y < y1; y += 2) {
        for (let x = x0; x < x1; x += 2) {
          const v = p.g[y * p.w + x];
          if (v < lo) lo = v;
          if (v > hi) hi = v;
        }
      }
      out += hi - lo >= QUIET + 6 ? "1" : "0";
    }
  }
  return out;
}

/** The share (0..1) of a rectangle (x0, y0, x1, y1 fractions of the frame) that is busy. No grid: 0. */
export function busyIn(grid: string | undefined, rect: number[]): number {
  if (!grid || grid.length < GRID_W || grid.length % GRID_W) return 0;
  const rows = grid.length / GRID_W;
  const c0 = Math.max(0, Math.floor(rect[0] * GRID_W));
  const c1 = Math.min(GRID_W - 1, Math.floor(rect[2] * GRID_W - 1e-9));
  const r0 = Math.max(0, Math.floor(rect[1] * rows));
  const r1 = Math.min(rows - 1, Math.floor(rect[3] * rows - 1e-9));
  let n = 0;
  let busy = 0;
  for (let r = r0; r <= r1; r++) {
    for (let c = c0; c <= c1; c++) {
      n++;
      if (grid[r * GRID_W + c] === "1") busy++;
    }
  }
  return n ? busy / n : 0;
}

/** Everything a mark needs to know of its frame: the room round its box (if it has one) and the busy cells. */
export function roomOf(p: Gray, box?: number[] | null): Room {
  const r = box ? roomIn(p, box) : null;
  return { ...(r ?? {}), grid: busyGrid(p) };
}
