// switchboard_video: frames to look at, as one sheet. Frames of the edit are made by the same
// graph the render uses (one frame each, from the 540p working copies), so what the agent sees is
// what the render will hold: captions, marks, zooms. Each tile says its time and phrase.

import fs from "node:fs";
import path from "node:path";
import { proxyOf, pictureOf } from "./ingest.ts";
import { clock, ffmpeg, fail, safeIn, round3 } from "./media.ts";
import { duration, place, toSource, type Project } from "./project.ts";
import { build } from "./overlays.ts";
import { compilePart, planParts, renderPartFrame } from "./render.ts";
import { phrasesOf } from "./transcript.ts";

export const FONT = "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf";
export const TILE_W = 480;

export type Tile = { png: string; label: string; box?: number[] | null; shape?: any };

/** The size frames are drawn at for looking (the edit's aspect, TILE_W wide or tall). */
export function lookSize(p: Project, long = 640): { W: number; H: number } {
  const ev = (x: number) => Math.max(2, Math.round(x / 2) * 2);
  return p.W >= p.H ? { W: long, H: ev((long * p.H) / p.W) } : { W: ev((long * p.W) / p.H), H: long };
}

/** One frame of the edit at time t (everything applied), as a PNG. */
export async function editFrame(p: Project, t: number, out: string, size = lookSize(p), full = false): Promise<void> {
  const pl = place(p);
  const total = duration(pl);
  const f = Math.max(0, Math.min(Math.round(total * p.fps) - 1, Math.floor(t * p.fps + 1e-6)));
  const g = build(p, pl, size.W, size.H);
  const parts = planParts(p, pl, [f, f + 1]);
  if (!parts.length) fail("the timeline is empty");
  const c = compilePart(p, parts[0], g, size.W, size.H, !full, path.join(path.dirname(out), "look.ass"));
  await renderPartFrame(c, out, path.dirname(out));
}

/** One frame of a source at time t (as recorded), as a PNG. */
export async function sourceFrame(p: Project, srcId: string, t: number, out: string, size = lookSize(p)) {
  const s = p.sources.find((x) => x.id === srcId) ?? fail(`no source ${srcId}: ${p.sources.map((x) => x.id).join(", ")}`);
  if (s.kind === "card" || s.kind === "audio") fail(`${srcId} has no picture`);
  const from = s.kind === "image" ? { file: s.file, demux: s.demux } : fs.existsSync(s.proxy ?? "") ? proxyOf(s) : pictureOf(s);
  const tt = s.kind === "image" ? 0 : Math.max(0, Math.min(t, s.dur - 0.05));
  await ffmpeg([...safeIn(from, s.kind === "image" ? [] : ["-ss", String(tt)]), "-frames:v", "1", "-vf", `scale=${size.W}:${size.H}:force_original_aspect_ratio=decrease,pad=${size.W}:${size.H}:(ow-iw)/2:(oh-ih)/2`, out], "reading a frame");
}

/** A frame of any video file at t. */
export async function fileFrame(file: string, t: number, out: string, size: { W: number; H: number }) {
  await ffmpeg(["-ss", String(Math.max(0, t)), "-protocol_whitelist", "file,pipe", "-i", file, "-frames:v", "1", "-vf", `scale=${size.W}:${size.H}:force_original_aspect_ratio=decrease,pad=${size.W}:${size.H}:(ow-iw)/2:(oh-ih)/2`, out], "reading a frame");
}

const dt = (s: string) => s.replace(/\\/g, "\\\\").replace(/:/g, "\\:").replace(/'/g, "’").replace(/%/g, "\\%");

/**
 * Tiles into one sheet (up to 12, 4 across; 3 across for a tall picture), each labelled, a box
 * drawn where asked. Returns the PNG's path.
 */
export async function sheet(tiles: Tile[], out: string, tw = TILE_W): Promise<string> {
  if (!tiles.length) fail("no frames");
  const probeSize = (f: string) => {
    const b = fs.readFileSync(f);
    return { w: b.readUInt32BE(16), h: b.readUInt32BE(20) };
  };
  const sz = probeSize(tiles[0].png);
  const tall = sz.h > sz.w;
  const cols = Math.min(tiles.length, tall ? 4 : tiles.length <= 4 ? 2 : tiles.length <= 6 ? 3 : 4);
  const w = tall ? Math.round(tw * 0.6) : tw;
  const h = Math.round((w * sz.h) / sz.w / 2) * 2;
  const args: string[] = [];
  const chains: string[] = [];
  tiles.forEach((t, i) => {
    args.push("-i", t.png);
    const draw: string[] = [`scale=${w}:${h}`];
    if (t.box) {
      const [x, y, bw, bh] = t.box;
      draw.push(`drawbox=x=${Math.round(x * w)}:y=${Math.round(y * h)}:w=${Math.max(2, Math.round(bw * w))}:h=${Math.max(2, Math.round(bh * h))}:color=0xFF2D55:t=3`);
    }
    draw.push(`drawtext=fontfile=${FONT}:text='${dt(t.label)}':x=6:y=6:fontsize=${Math.max(12, Math.round(w / 30))}:fontcolor=white:box=1:boxcolor=black@0.65:boxborderw=4`);
    chains.push(`[${i}:v]${draw.join(",")}[t${i}]`);
  });
  const rows = Math.ceil(tiles.length / cols);
  const n = rows * cols;
  for (let i = tiles.length; i < n; i++) chains.push(`color=c=0x202020:s=${w}x${h}:d=1,trim=end_frame=1[t${i}]`);
  const layout = Array.from({ length: n }, (_, k) => `${(k % cols) * w}_${Math.floor(k / cols) * h}`).join("|");
  const graph = n > 1 ? `${chains.join(";")};${Array.from({ length: n }, (_, k) => `[t${k}]`).join("")}xstack=inputs=${n}:layout=${layout}:fill=0x202020[o]` : `${chains[0]};[t0]null[o]`;
  await ffmpeg([...args, "-filter_complex", graph, "-map", "[o]", "-frames:v", "1", out], "making the sheet");
  return out;
}

/** The label of an edit time: clock, and the phrase being said there. */
export function editLabel(p: Project, t: number): string {
  const pl = place(p);
  if (!pl.length) return clock(t);
  const pt = toSource(pl, t).point;
  const ph = phrasesOf(p).find((x) => x.src === pt.src && pt.t >= x.s - 0.05 && pt.t <= x.e + 0.05);
  return `${clock(t)}${ph ? ` ${ph.id}` : ""}`;
}

/** Evenly spread times in [a, b] (n of them), avoiding the very ends. */
export function spread(a: number, b: number, n: number): number[] {
  if (n <= 1) return [round3((a + b) / 2)];
  const step = (b - a) / n;
  return Array.from({ length: n }, (_, i) => round3(a + step * (i + 0.5)));
}
