// switchboard_video: following a moving thing (3.4). In-house, no model: the box at the op's start
// is the template; each frame (320 px wide, grey, 15 a second) is searched within ±10% of the frame
// around the last place by normalised cross-correlation (coarse, then fine), the template updated
// slowly; the path is smoothed with a one-euro filter. When the match falls under the threshold
// (the thing left the frame or was covered) it stops and says when, holding the last good place.
// Limits: no re-finding after a cut, poor on fast spins and big changes of size.

import { spawn } from "node:child_process";
import type { Source } from "./project.ts";

export type TrackKey = { t: number; x: number; y: number }; // seconds after the start; the box's centre, fractions of the frame
export type Track = { keys: TrackKey[]; lostAt: number | null; score: number };

const TW = 320;
const RATE = 15;
const THRESH = 0.45;

/** Frames of a stretch as grey 320-px pictures, one at a time (never the whole stretch in memory). */
async function eachFrame(file: string, demux: string, from: number, len: number, h: number, fn: (f: Uint8Array, k: number) => boolean | void) {
  const size = TW * h;
  const p = spawn("ffmpeg", ["-hide_banner", "-loglevel", "error", "-ss", String(from), "-t", String(len), "-protocol_whitelist", "file,pipe", "-f", demux, "-i", file, "-vf", `fps=${RATE},scale=${TW}:${h}:flags=area,format=gray`, "-f", "rawvideo", "-"], { stdio: ["ignore", "pipe", "pipe"] });
  let buf: Buffer = Buffer.alloc(0);
  let k = 0;
  let stop = false;
  let err = "";
  p.stderr.on("data", (c: Buffer) => void (err = (err + c.toString()).slice(-2000)));
  await new Promise<void>((resolve, reject) => {
    p.stdout.on("data", (c: Buffer) => {
      if (stop) return;
      buf = buf.length ? Buffer.concat([buf, c]) : c;
      while (buf.length >= size && !stop) {
        const frame = new Uint8Array(buf.buffer, buf.byteOffset, size).slice();
        buf = buf.subarray(size);
        if (fn(frame, k++) === false) {
          stop = true;
          p.kill("SIGKILL");
        }
      }
    });
    p.on("error", reject);
    p.on("close", (code) => (stop || code === 0 ? resolve() : reject(new Error(`reading frames to follow failed: ${err.trim().split("\n").pop()}`))));
  });
}

/** Normalised cross-correlation of template T (tw×th, mean-free, its norm) at (x, y) in frame F. */
function ncc(F: Uint8Array, W: number, T: Float32Array, tn: number, tw: number, th: number, x: number, y: number): number {
  let sf = 0;
  let sff = 0;
  let sft = 0;
  for (let j = 0; j < th; j++) {
    const row = (y + j) * W + x;
    const trow = j * tw;
    for (let i = 0; i < tw; i++) {
      const f = F[row + i];
      sf += f;
      sff += f * f;
      sft += f * T[trow + i];
    }
  }
  const n = tw * th;
  const varF = sff - (sf * sf) / n;
  if (varF <= 1e-6 || tn <= 1e-6) return 0;
  return sft / Math.sqrt(varF * tn);
}

function template(F: Uint8Array, W: number, x: number, y: number, tw: number, th: number): Float32Array {
  const T = new Float32Array(tw * th);
  let s = 0;
  for (let j = 0; j < th; j++) for (let i = 0; i < tw; i++) s += T[j * tw + i] = F[(y + j) * W + x + i];
  const m = s / (tw * th);
  for (let k = 0; k < T.length; k++) T[k] -= m;
  return T;
}
const norm2 = (T: Float32Array) => T.reduce((a, v) => a + v * v, 0);

/** The one-euro filter (smooth when still, quick when moving). */
function oneEuro(minCut = 0.6, beta = 0.02, dCut = 1) {
  let xPrev: number | null = null;
  let dxPrev = 0;
  const alpha = (cut: number, dt: number) => 1 / (1 + 1 / (2 * Math.PI * cut * dt));
  return (x: number, dt: number) => {
    if (xPrev === null) return (xPrev = x);
    const dx = (x - xPrev) / dt;
    const ad = alpha(dCut, dt);
    dxPrev = ad * dx + (1 - ad) * dxPrev;
    const a = alpha(minCut + beta * Math.abs(dxPrev), dt);
    return (xPrev = a * x + (1 - a) * xPrev);
  };
}

/**
 * Follows box (fractions of the frame) in a source from `from` for `len` seconds. Keys are the
 * box's centre, 15 a second, smoothed.
 */
export async function follow(src: Source, file: string, demux: string, from: number, len: number, box: number[]): Promise<Track> {
  const H = Math.max(2, Math.round((TW * src.h) / Math.max(1, src.w) / 2) * 2);
  const tw = Math.max(8, Math.round(box[2] * TW));
  const th = Math.max(8, Math.round(box[3] * H));
  // (centred on the box: a small box's patch is widened to 8 px, which must not push it down and right)
  let x = Math.round((box[0] + box[2] / 2) * TW - tw / 2);
  let y = Math.round((box[1] + box[3] / 2) * H - th / 2);
  x = Math.max(0, Math.min(TW - tw, x));
  y = Math.max(0, Math.min(H - th, y));
  const rx = Math.round(TW * 0.1);
  const ry = Math.round(H * 0.1);
  let T: Float32Array | null = null;
  let tn = 0;
  const raw: TrackKey[] = [];
  let lostAt: number | null = null;
  let worst = 1;
  await eachFrame(file, demux, from, len, H, (F, k) => {
    const t = k / RATE;
    if (!T) {
      T = template(F, TW, x, y, tw, th);
      tn = norm2(T);
      raw.push({ t, x: (x + tw / 2) / TW, y: (y + th / 2) / H });
      return;
    }
    // where it was first (a thing that hasn't moved stays put: among look-alikes, lines of text, a
    // coarse search that steps over the true place took a neighbour and drifted), then around it
    const stay = ncc(F, TW, T, tn, tw, th, x, y);
    let best = stay;
    let bx = x;
    let by = y;
    const x0 = Math.max(0, x - rx);
    const x1 = Math.min(TW - tw, x + rx);
    const y0 = Math.max(0, y - ry);
    const y1 = Math.min(H - th, y + ry);
    for (let yy = y0; yy <= y1; yy += 3)
      for (let xx = x0; xx <= x1; xx += 3) {
        const s = ncc(F, TW, T, tn, tw, th, xx, yy);
        if (s > best + 0.02) (best = s), (bx = xx), (by = yy);
      }
    const cx = bx;
    const cy = by;
    for (let yy = Math.max(y0, cy - 2); yy <= Math.min(y1, cy + 2); yy++)
      for (let xx = Math.max(x0, cx - 2); xx <= Math.min(x1, cx + 2); xx++) {
        const s = ncc(F, TW, T, tn, tw, th, xx, yy);
        if (s > best) (best = s), (bx = xx), (by = yy);
      }
    worst = Math.min(worst, best);
    if (best < THRESH) {
      lostAt = t;
      return false;
    }
    x = bx;
    y = by;
    // the template learns slowly (light and angle change; a sudden cover doesn't take over)
    const N = template(F, TW, x, y, tw, th);
    for (let i = 0; i < T.length; i++) T[i] = 0.92 * T[i] + 0.08 * N[i];
    tn = norm2(T);
    raw.push({ t, x: (x + tw / 2) / TW, y: (y + th / 2) / H });
  });
  const fx = oneEuro();
  const fy = oneEuro();
  const keys = raw.map((k, i) => {
    const dt = i ? k.t - raw[i - 1].t : 1 / RATE;
    return { t: Math.round(k.t * 1000) / 1000, x: Math.round(fx(k.x, dt) * 10000) / 10000, y: Math.round(fy(k.y, dt) * 10000) / 10000 };
  });
  // thinned: a key every 0.2 s (straight lines between are below a pixel at this smoothing)
  const thin = keys.filter((k, i) => i === 0 || i === keys.length - 1 || i % 3 === 0);
  return { keys: thin, lostAt, score: Math.round(worst * 100) / 100 };
}

/** A tracked value at time t (seconds), as an ffmpeg expression of t: straight lines between keys. */
export function trackExpr(keys: { t: number; v: number }[], tvar = "t"): string {
  if (!keys.length) return "0";
  if (keys.length === 1) return String(keys[0].v);
  const r = (x: number) => String(Math.round(x * 100000) / 100000);
  // nested if(): before the first key its value, after the last its value
  let e = r(keys[keys.length - 1].v);
  for (let i = keys.length - 2; i >= 0; i--) {
    const a = keys[i];
    const b = keys[i + 1];
    const slope = (b.v - a.v) / Math.max(1e-6, b.t - a.t);
    // (a key before the part starts has a time under 0: added, never "--")
    e = `if(lt(${tvar},${r(b.t)}),${r(a.v)}+${r(slope)}*(${tvar}${a.t < 0 ? `+${r(-a.t)}` : `-${r(a.t)}`}),${e})`;
  }
  return `if(lt(${tvar},${r(keys[0].t)}),${r(keys[0].v)},${e})`;
}

/** The value of a track at t (for drawing a frame of a mark that follows). */
export function trackAt(keys: TrackKey[], t: number): { x: number; y: number } {
  if (!keys.length) return { x: 0.5, y: 0.5 };
  if (t <= keys[0].t) return keys[0];
  for (let i = 1; i < keys.length; i++) {
    if (t <= keys[i].t) {
      const a = keys[i - 1];
      const b = keys[i];
      const f = (t - a.t) / Math.max(1e-6, b.t - a.t);
      return { x: a.x + (b.x - a.x) * f, y: a.y + (b.y - a.y) * f };
    }
  }
  return keys[keys.length - 1];
}
