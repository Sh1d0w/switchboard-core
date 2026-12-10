// switchboard_video: rendering. The timeline is cut into parts of at most 20 s at its segments'
// edges, anchored to the sources (a part is a stretch of one source within a 20-second slot of
// that source's time), so a cut early in the video doesn't move the later parts. Each part's
// picture is rendered alone with everything laid over it (times relative to the part) and cached
// under a hash of everything that went into it: a change at 0:19 renders that one part again.
// The parts are joined by stream copy (each starts on a keyframe, same settings), the sound is
// made in one pass over the whole timeline (sound.ts) and muxed. The review copy is made per
// part the same way, from the parts.

import crypto from "node:crypto";
import { trackExpr } from "./track.ts";
import fs from "node:fs";
import path from "node:path";
import { script } from "./ass.ts";
import { fpsArg, pictureOf, proxyOf } from "./ingest.ts";
import { ffmpeg, fail, round3 } from "./media.ts";
import { build, type Graphics, type Layer, type Patch, type Zoom } from "./overlays.ts";
import { dirOf, duration, place, type Placed, type Project, type Source } from "./project.ts";

export const PART_SECONDS = 20;
const VERSION = "v2"; // (in every part's hash: a change to how parts are made renders them all again)

export type Preset = "auto" | "youtube" | "shorts" | "square" | "portrait-4x5" | "small" | "master";
export const PRESETS: Preset[] = ["auto", "youtube", "shorts", "square", "portrait-4x5", "small", "master"];

export type Enc = { W: number; H: number; fps: number; crf: number; preset: string; maxrate: number; profile: string; audioK: number; twoPass?: number /* video kb/s */ };

const even = (x: number) => Math.max(2, Math.round(x / 2) * 2);

/** The output's size and codec settings for a preset (3.7). */
export function encFor(p: Project, preset: Preset, maxMb: number | null, totalSecs: number): Enc {
  let W = p.W;
  let H = p.H;
  let fps = Math.min(60, p.fps);
  const fit = (w: number, h: number) => {
    W = w;
    H = h;
  };
  if (preset === "shorts") fit(1080, 1920);
  else if (preset === "square") fit(1080, 1080);
  else if (preset === "portrait-4x5") fit(1080, 1350);
  else if (preset === "small") {
    const s = Math.min(1, 720 / Math.min(W, H));
    fit(even(W * s), even(H * s));
  } else if (Math.min(W, H) > 2160) {
    const s = 2160 / Math.min(W, H);
    fit(even(W * s), even(H * s));
  }
  const short = Math.min(W, H);
  let cap = short <= 720 ? 5000 : short <= 1080 ? 12000 : short <= 1440 ? 20000 : 40000;
  if (preset === "shorts") cap = 10000;
  if (fps > 31) cap = Math.round(cap * 1.5);
  const e: Enc = { W, H, fps, crf: 19, preset: "fast", maxrate: cap, profile: "high", audioK: 192 };
  if (preset === "master") Object.assign(e, { crf: 14, preset: "slow", maxrate: 0, audioK: 320 });
  if (preset === "small") Object.assign(e, { audioK: 128 });
  const mbLimit = maxMb ?? (preset === "small" ? 50 : null);
  if (mbLimit) {
    // two passes at the rate that fits, 4% kept for the container
    const kbps = Math.floor((mbLimit * 8e3 * 0.96) / Math.max(1, totalSecs)) - e.audioK;
    if (kbps < 150) fail(`${mbLimit} MB is too small for ${Math.round(totalSecs)} s of video (it would need under 150 kb/s for the picture): allow more, or make it shorter`);
    e.twoPass = Math.min(kbps, e.maxrate || kbps);
  }
  return e;
}

/** The review copy's settings: the same frames at 720p (540p over 20 min), a keyframe every half second. */
export function reviewEnc(e: Enc, totalSecs: number): Enc & { gop: number } {
  const target = totalSecs > 20 * 60 ? 540 : 720;
  const s = Math.min(1, target / Math.min(e.W, e.H));
  const rate = (totalSecs > 20 * 60 ? 1500 : 2500) * (e.fps > 31 ? 1.3 : 1);
  return { ...e, W: even(e.W * s), H: even(e.H * s), crf: 23, preset: "veryfast", maxrate: Math.round(rate), profile: "main", audioK: 128, twoPass: undefined, gop: Math.max(1, Math.round(e.fps / 2)) };
}

// ---------------------------------------------------------------- parts

export type Piece = { seg: Placed; src: Source; a: number; n: number; f0: number; rate: number; hold: boolean };
export type Part = { f0: number; n: number; pieces: Piece[] };

/** The parts of the timeline (or of frames [f0, f1) of it, as one part: a preview). */
export function planParts(p: Project, pl: Placed[], only?: [number, number]): Part[] {
  const pieces: Piece[] = [];
  for (const s of pl) {
    const src = p.sources.find((x) => x.id === s.src)!;
    const rate = s.rate || 1;
    // a long stretch is cut at its source's 20-second slots
    let f = s.f0;
    const end = s.f0 + s.n;
    while (f < end) {
      const a = s.hold ? s.a : s.a + ((f - s.f0) / p.fps) * rate;
      let next = end;
      if (!s.hold && src.kind === "video") {
        const slotEnd = (Math.floor(a / PART_SECONDS + 1e-9) + 1) * PART_SECONDS;
        const fSlot = s.f0 + Math.round(((slotEnd - s.a) / rate) * p.fps);
        if (fSlot > f && fSlot < end) next = fSlot;
      } else if (end - f > Math.round(PART_SECONDS * p.fps)) next = f + Math.round(PART_SECONDS * p.fps); // (whole frames: 20 s is 599.4 of them at 29.97)
      pieces.push({ seg: s, src, a: round3(a), n: next - f, f0: f, rate, hold: !!s.hold });
      f = next;
    }
  }
  if (only) {
    const [f0, f1] = only;
    const kept: Piece[] = [];
    for (const pc of pieces) {
      const a = Math.max(f0, pc.f0);
      const b = Math.min(f1, pc.f0 + pc.n);
      if (b <= a) continue;
      kept.push({ ...pc, f0: a, n: b - a, a: pc.hold ? pc.a : round3(pc.a + ((a - pc.f0) / p.fps) * pc.rate) });
    }
    return kept.length ? [{ f0: kept[0].f0, n: kept.reduce((x, y) => x + y.n, 0), pieces: kept }] : [];
  }
  const parts: Part[] = [];
  const slot = (pc: Piece) => (pc.src.kind === "video" && !pc.hold ? `${pc.src.id}:${Math.floor(pc.a / PART_SECONDS + 1e-9)}` : `${pc.seg.id}`);
  for (const pc of pieces) {
    const cur = parts[parts.length - 1];
    const last = cur?.pieces[cur.pieces.length - 1];
    if (cur && last && slot(last) === slot(pc) && cur.n + pc.n <= PART_SECONDS * p.fps * 1.5) {
      cur.pieces.push(pc);
      cur.n += pc.n;
    } else parts.push({ f0: pc.f0, n: pc.n, pieces: [pc] });
  }
  return parts;
}

// ---------------------------------------------------------------- one part's filter graph

// ass: the graphics script; hi, lit: the highlighters' (multiplied, screened onto the picture: compilePart)
export type Compiled = { args: string[]; ass: string | null; hi?: string | null; lit?: string | null; key: string; n: number; masks: { file: string; w: number; h: number; r: number }[] };

/** A compiled part's arguments with its scripts' real paths (the highlighters' files end in .hi.ass, .lit.ass). */
function withScripts(args: string[], ass: string): string[] {
  const base = ass.replace(/\.ass$/, "");
  return args.map((x) => x.replace(/ass=filename=([^:]+):/g, (_, f: string) => `ass=filename=${f.endsWith(".hi.ass") ? `${base}.hi.ass` : f.endsWith(".lit.ass") ? `${base}.lit.ass` : ass}:`));
}

/** Writes a compiled part's scripts next to ass (its .hi.ass and .lit.ass too); returns the files to remove after. */
function writeScripts(c: Compiled, ass: string): string[] {
  const base = ass.replace(/\.ass$/, "");
  const files: [string, string | null | undefined][] = [[ass, c.ass], [`${base}.hi.ass`, c.hi], [`${base}.lit.ass`, c.lit]];
  for (const [f, text] of files) if (text) fs.writeFileSync(f, text);
  return files.map(([f]) => f);
}

const num = (x: number) => String(Math.round(x * 100000) / 100000);
const fileId = (f: string) => {
  try {
    const st = fs.statSync(f);
    return `${f}:${st.size}:${Math.round(st.mtimeMs)}`;
  } catch {
    return `${f}:missing`;
  }
};

/** Fits a picture into the frame: fill (cropped), fit (black bars), blur-fill (itself, blurred, behind). */
function fitChain(inLabel: string, out: string, W: number, H: number, fit: string, srcAspect: number): string {
  const ar = W / H;
  const mode = fit === "auto" ? (Math.abs(srcAspect - ar) / ar < 0.03 ? "fill" : "blur-fill") : fit;
  if (mode === "fill") return `${inLabel}scale=${W}:${H}:force_original_aspect_ratio=increase:flags=lanczos,crop=${W}:${H},setsar=1${out}`;
  if (mode === "fit") return `${inLabel}scale=${W}:${H}:force_original_aspect_ratio=decrease:flags=lanczos,pad=${W}:${H}:(ow-iw)/2:(oh-ih)/2:color=black,setsar=1${out}`;
  const id = out.replace(/\W/g, "");
  return (
    `${inLabel}split=2[${id}bg][${id}fg];` +
    `[${id}bg]scale=${even(W / 8)}:${even(H / 8)}:force_original_aspect_ratio=increase,crop=${even(W / 8)}:${even(H / 8)},boxblur=8:2,eq=brightness=-0.08:saturation=0.85,scale=${W}:${H}[${id}b2];` +
    `[${id}fg]scale=${W}:${H}:force_original_aspect_ratio=decrease:flags=lanczos[${id}f2];` +
    `[${id}b2][${id}f2]overlay=(W-w)/2:(H-h)/2,setsar=1${out}`
  );
}

/** The ease of a punch-in at time t (0 out, 1 in), as an ffmpeg expression; slot: its variables. */
function easeExpr(z: Zoom, a: number, b: number, slot: number): string {
  if (z.ease <= 0.001) return `between(t,${num(a)},${num(b)})`;
  const e = Math.min(z.ease, (b - a) / 2);
  // (written out, not kept in st() variables: an expression has ten of them, which five punch-ins in a part used up; the sixth read 0)
  void slot;
  const u = `clip((t-${num(a)})/${num(e)},0,1)`;
  const v = `clip((t-${num(b - e)})/${num(e)},0,1)`;
  return `(${u}*${u}*(3-2*${u})*(1-${v}*${v}*(3-2*${v})))`;
}

/** The highest punch-in a source takes before it goes soft (1.3× at the frame's own size, to 2× from twice as large). */
export function zoomCap(srcShort: number, outShort: number) {
  return Math.max(1.3, Math.min(2, (1.3 * srcShort) / Math.max(1, outShort)));
}

/**
 * The ffmpeg arguments (inputs and filter graph, ending in [vout]) for a part. W×H is the output;
 * look: read the 540p copies (preview, frames to look at).
 */
export function compilePart(p: Project, part: Part, g: Graphics, W: number, H: number, look: boolean, assFile: string): Compiled {
  const F = p.fps;
  const Fa = fpsArg(F);
  const t0 = part.f0 / F;
  const t1 = (part.f0 + part.n) / F;
  const inputs: string[][] = [];
  const graph: string[] = [];
  const ids: string[] = [];
  const pieceLabels: string[] = [];
  const masks: Compiled["masks"] = [];
  part.pieces.forEach((pc, i) => {
    const src = pc.src;
    const lab = `[p${i}]`;
    const n = pc.n;
    const idx = inputs.length;
    const tail = `,tpad=stop_mode=clone:stop=${n},trim=end_frame=${n},setpts=N/(${Fa}*TB)`;
    if (src.kind === "card") {
      const c = src.card!;
      if (c.background === "blur-frame" && c.frame) {
        const fs0 = p.sources.find((x) => x.id === c.frame!.src);
        const from = fs0 ? (look ? proxyOf(fs0) : pictureOf(fs0)) : null;
        if (from) {
          inputs.push(["-ss", num(c.frame.t), "-t", "0.5", "-protocol_whitelist", "file,pipe", "-f", from.demux, "-i", from.file]);
          graph.push(`[${idx}:v]trim=end_frame=1,setpts=PTS-STARTPTS,loop=loop=${n}:size=1:start=0` + `,${fitStr(W, H)},boxblur=${Math.round(W / 60)}:2,eq=brightness=-0.18:saturation=0.8,setsar=1,format=yuv420p${tail}${lab}`);
          ids.push(`card-blur:${fileId(from.file)}:${c.frame.t}`);
        } else c.background = "color";
      }
      if (c.background === "image" && c.image && fs.existsSync(c.image)) {
        inputs.push(["-loop", "1", "-framerate", Fa, "-t", num(n / F + 0.2), "-protocol_whitelist", "file,pipe", "-i", c.image]);
        graph.push(`[${idx}:v]${fitStr(W, H)},eq=brightness=-0.12,setsar=1,format=yuv420p${tail}${lab}`);
        ids.push(`card-img:${fileId(c.image)}`);
      } else if (c.background !== "blur-frame" || !c.frame) {
        const color = /^#[0-9a-f]{6}$/i.test(c.color ?? "") ? `0x${c.color!.slice(1)}` : "0x141821";
        inputs.push(["-f", "lavfi", "-i", `color=c=${color}:s=${W}x${H}:r=${Fa}:d=${num(n / F + 0.2)}`]);
        graph.push(`[${idx}:v]setsar=1,format=yuv420p${tail}${lab}`);
        ids.push(`card-color:${color}`);
      }
    } else if (src.kind === "image") {
      inputs.push(["-loop", "1", "-framerate", Fa, "-t", num(n / F + 0.2), "-protocol_whitelist", "file,pipe", "-f", src.demux, "-i", src.file]);
      const fit = pc.seg.fit ?? "auto";
      // a still gets a slow 3–4% push-in so it isn't dead (over the whole segment: the piece's place in it)
      const segN = pc.seg.n;
      const k0 = pc.f0 - pc.seg.f0;
      const push = pc.seg.push
        ? `,scale=w='2*trunc(iw*(1+0.035*(${k0}+n)/${segN})/2)':h='2*trunc(ih*(1+0.035*(${k0}+n)/${segN})/2)':eval=frame,crop=${W}:${H}`
        : "";
      graph.push(`${fitChain(`[${idx}:v]`, `[pf${i}]`, W, H, fit, src.w / Math.max(1, src.h))};[pf${i}]format=yuv420p${push}${tail}${lab}`);
      ids.push(`img:${fileId(src.file)}:${fit}:${pc.seg.push ? `push${k0}/${segN}` : ""}`);
    } else {
      const from = look ? proxyOf(src) : pictureOf(src);
      // the whole video's rotation and flip, then the window: reframed on the subject, or fitted
      const tf = p.transform ?? {};
      const turn = (tf.rotate === 90 ? ",transpose=1" : tf.rotate === 270 ? ",transpose=2" : tf.rotate === 180 ? ",hflip,vflip" : "") + (tf.flip === "horizontal" ? ",hflip" : tf.flip === "vertical" ? ",vflip" : "");
      const aspect = tf.rotate === 90 || tf.rotate === 270 ? src.h / Math.max(1, src.w) : src.w / Math.max(1, src.h);
      const rf = p.reframe;
      let focusKey = "";
      const windowOf = (inL: string, outL: string): string => {
        if (!rf || pc.seg.fit === "fit" || pc.seg.fit === "blur-fill") return fitChain(inL, outL, W, H, pc.seg.fit ?? "auto", aspect);
        const keys = rf.tracks?.[src.id]?.filter((q) => q.t > pc.a - 1 && q.t < pc.a + (n / F) * pc.rate + 1) ?? [];
        const fx = keys.length && !(pc.hold || pc.seg.hold) ? trackExpr(keys.map((q) => ({ t: (q.t - pc.a) / pc.rate, v: q.x }))) : num(rf.focus[0]);
        const fy = keys.length && !(pc.hold || pc.seg.hold) ? trackExpr(keys.map((q) => ({ t: (q.t - pc.a) / pc.rate, v: q.y }))) : num(rf.focus[1]);
        focusKey = `${fx}|${fy}`;
        return `${inL}scale=${W}:${H}:force_original_aspect_ratio=increase:flags=lanczos,crop=${W}:${H}:x='clip(${fx}*iw-${W}/2,0,iw-${W})':y='clip(${fy}*ih-${H}/2,0,ih-${H})',setsar=1${outL}`;
      };
      if (pc.hold || pc.seg.hold) {
        inputs.push(["-ss", num(pc.a), "-t", "0.5", "-protocol_whitelist", "file,pipe", "-f", from.demux, "-i", from.file]);
        graph.push(`[${idx}:v]trim=end_frame=1,setpts=PTS-STARTPTS,loop=loop=${n}:size=1:start=0,format=yuv420p${turn}[ph${i}];${windowOf(`[ph${i}]`, `[pf${i}]`)};[pf${i}]format=yuv420p${tail}${lab}`);
      } else {
        const len = (n / F) * pc.rate + 0.5;
        inputs.push(["-ss", num(pc.a), "-t", num(len), "-protocol_whitelist", "file,pipe", "-f", from.demux, "-i", from.file]);
        const speed = pc.rate !== 1 ? `,setpts=PTS/${num(pc.rate)}` : "";
        graph.push(`[${idx}:v]setpts=PTS-STARTPTS${speed},fps=${Fa},format=yuv420p${turn}[ph${i}];${windowOf(`[ph${i}]`, `[pf${i}]`)};[pf${i}]format=yuv420p${tail}${lab}`);
      }
      ids.push(`vid:${fileId(from.file)}:${pc.a}:${pc.rate}:${pc.hold || pc.seg.hold ? "hold" : ""}:${pc.seg.fit ?? "auto"}:${turn}:${focusKey}`);
    }
    ids.push(`n${n}`);
    pieceLabels.push(lab);
  });
  let cur = "[base]";
  graph.push(pieceLabels.length > 1 ? `${pieceLabels.join("")}concat=n=${pieceLabels.length}:v=1:a=0${cur}` : `${pieceLabels[0]}null${cur}`);
  const step = (f: string, key: string) => {
    const next = `[s${graph.length}]`;
    graph.push(`${cur}${f}${next}`);
    ids.push(key);
    cur = next;
  };
  const within = (a: number, b: number) => b > t0 + 1e-6 && a < t1 - 1e-6;
  const rel = (t: number) => t - t0;
  // colour, then the punch-ins, then patches and pictures over the frame, then the drawn graphics
  const dur = part.n / F;
  const cl = (t: number) => Math.max(-1, Math.min(dur + 1, t)); // (times past the part's ends say the same: kept out of its hash)
  // what takes the footage's place first (stabilized, repaired, frozen, a dissolve's outgoing clip)
  for (const l of g.layers.filter((x) => x.inPlace && within(x.a, x.b))) layer(l);
  for (const s of g.shades.filter((x) => within(x.a, x.b))) step(`${s.eq}:enable='between(t,${num(cl(rel(s.a)))},${num(cl(rel(s.b)))})'`, `shade:${s.eq}:${cl(rel(s.a))}:${cl(rel(s.b))}`);
  const zs = g.zooms.filter((z) => within(z.a, z.b));
  if (zs.length) {
    const terms = zs.map((z, k) => ({ z, e: easeExpr(z, rel(z.a), rel(z.b), k) }));
    // a zoom that follows: its centre moves with the track (keys near this part, in part time)
    const centre = (z: Zoom, axis: "x" | "y") => {
      if (!z.track?.length) return num((axis === "x" ? z.cx : z.cy) - 0.5);
      const keys = z.track.filter((q) => q.t > t0 - 1 && q.t < t1 + 1).map((q) => ({ t: q.t - t0, v: (axis === "x" ? q.x : q.y) - 0.5 }));
      const head = axis === "y" ? 0.5 / z.scale - 0.5 : -1; // (never above the frame's top)
      return keys.length ? `max(${num(head)},${trackExpr(keys)})` : num((axis === "x" ? z.cx : z.cy) - 0.5);
    };
    // (a zoom wholly over the part, eased outside it, is the same as a constant: keyed by what the part sees)
    const Z = `(1${terms.map((x) => `+${num(x.z.scale - 1)}*${x.e}`).join("")})`;
    const cx = `(0.5${terms.map((x) => `+(${centre(x.z, "x")})*${x.e}`).join("")})`;
    const cy = `(0.5${terms.map((x) => `+(${centre(x.z, "y")})*${x.e}`).join("")})`;
    step(`scale=w='2*trunc(iw*${Z}/2)':h='2*trunc(ih*${Z}/2)':eval=frame:flags=bicubic,crop=${W}:${H}:x='clip(${cx}*iw-${W}/2,0,iw-${W})':y='clip(${cy}*ih-${H}/2,0,ih-${H})'`, `zoom:${JSON.stringify(zs.map((z) => [z.scale, z.cx, z.cy, z.ease, rel(z.a), rel(z.b), z.track ? centre(z, "x") + centre(z, "y") : ""]))}`);
    // motion blur while a punch-in moves fastest (the middle of each ease): a light blend of the
    // frames each side, the current one weighted most, so it reads as a camera move, not a ghost.
    // (tmix holds back the last frame: the stream gets two clones at its end, cut by -frames)
    const moving = zs.filter((z) => z.blur && z.ease > 0.05).map((z) => {
      const e = Math.min(z.ease, (z.b - z.a) / 2);
      const A = rel(z.a);
      const B = rel(z.b);
      return `between(t,${num(A + 0.2 * e)},${num(A + 0.8 * e)})+between(t,${num(B - 0.8 * e)},${num(B - 0.2 * e)})`;
    });
    if (moving.length) step(`tpad=stop=2:stop_mode=clone,tmix=frames=3:weights='1 4 1':enable='${moving.join("+")}'`, `zblur2:${moving.join("+")}`);
  }
  for (const pt of g.patches.filter((x) => within(x.a, x.b))) patch(pt);
  for (const l of g.layers.filter((x) => !x.inPlace && within(x.a, x.b))) layer(l);
  function patch(pt: Patch) {
    const x0 = even(pt.box[0] * W);
    const y0 = even(pt.box[1] * H);
    const w = Math.min(W - x0, even(pt.box[2] * W));
    const h = Math.min(H - y0, even(pt.box[3] * H));
    const en = `enable='between(t,${num(cl(rel(pt.a)))},${num(cl(rel(pt.b)))})'`;
    if (pt.track?.length && pt.how !== "patch") {
      // the box follows: its top-left corner as an expression of the part's time
      const keys = pt.track.filter((q) => q.t > t0 - 1 && q.t < t1 + 1);
      const ex = keys.length ? trackExpr(keys.map((q) => ({ t: q.t - t0, v: q.x * W - w / 2 }))) : String(x0);
      const ey = keys.length ? trackExpr(keys.map((q) => ({ t: q.t - t0, v: q.y * H - h / 2 }))) : String(y0);
      const X = `clip(${ex},0,${W - w})`;
      const Y = `clip(${ey},0,${H - h})`;
      const kk = graph.length;
      const nxt = `[s${kk}]`;
      if (pt.how === "color") graph.push(`${cur}drawbox=x='${X}':y='${Y}':w=${w}:h=${h}:color=${(pt.color ?? "#000000").replace("#", "0x")}:t=fill:${en}${nxt}`);
      else {
        const fx = pt.how === "pixelate" ? `scale=${Math.max(2, Math.round(w / 14))}:-2:flags=neighbor,scale=${w}:${h}:flags=neighbor` : `boxblur=${Math.max(4, Math.round(Math.min(w, h) / 8))}:3`;
        graph.push(`${cur}split=2[pa${kk}][pb${kk}];[pb${kk}]crop=${w}:${h}:x='${X}':y='${Y}',${fx}[pc${kk}];[pa${kk}][pc${kk}]overlay=x='${X}':y='${Y}':${en}${nxt}`);
      }
      ids.push(`patchT:${pt.how}:${w},${h}:${X}:${Y}:${cl(rel(pt.a))}:${cl(rel(pt.b))}`);
      cur = nxt;
      return;
    }
    const x = x0;
    const y = y0;
    if (pt.how === "patch") return step(`delogo=x=${Math.max(1, x)}:y=${Math.max(1, y)}:w=${Math.min(w, W - x - 2)}:h=${Math.min(h, H - y - 2)}:${en}`, `patch:${x},${y},${w},${h}:${cl(rel(pt.a))}:${cl(rel(pt.b))}`);
    if (pt.how === "color") return step(`drawbox=x=${x}:y=${y}:w=${w}:h=${h}:color=${(pt.color ?? "#000000").replace("#", "0x")}:t=fill:${en}`, `fill:${x},${y},${w},${h}:${pt.color}:${cl(rel(pt.a))}:${cl(rel(pt.b))}`);
    const k = graph.length;
    const fx = pt.how === "pixelate" ? `scale=${Math.max(2, Math.round(w / 14))}:-2:flags=neighbor,scale=${w}:${h}:flags=neighbor` : `boxblur=${Math.max(4, Math.round(Math.min(w, h) / 8))}:3`;
    const next = `[s${k}]`;
    graph.push(`${cur}split=2[pa${k}][pb${k}];[pb${k}]crop=${w}:${h}:${x}:${y},${fx}[pc${k}];[pa${k}][pc${k}]overlay=${x}:${y}:${en}${next}`);
    ids.push(`blur:${pt.how}:${x},${y},${w},${h}:${cl(rel(pt.a))}:${cl(rel(pt.b))}`);
    cur = next;
  }
  function layer(l: Layer) {
    const idx = inputs.length;
    const a = Math.max(0, rel(l.a));
    const b = Math.min(rel(l.b), part.n / F); // (clamped to the part: a layer's end past it doesn't change this part)
    const dur = Math.max(0.05, b - a);
    const startIn = l.srcT + Math.max(0, t0 - l.a); // (a layer that began in an earlier part goes on where it was)
    if (l.still) inputs.push(["-loop", "1", "-framerate", Fa, "-t", num(dur + 0.2), "-protocol_whitelist", "file,pipe", "-f", l.demux, "-i", l.file]);
    else inputs.push(["-ss", num(startIn), "-t", num(dur + 0.3), "-protocol_whitelist", "file,pipe", "-f", l.demux, "-i", l.file]);
    const k = graph.length;
    const bw = even(l.box[2] * W);
    const bh = even(l.box[3] * H);
    const x = Math.round(l.box[0] * W);
    const y = Math.round(l.box[1] * H);
    const alpha = l.opacity < 1 ? `,colorchannelmixer=aa=${num(l.opacity)}` : "";
    const pushN = Math.max(1, Math.round((l.b - l.a) * F));
    const k0 = Math.max(0, Math.round((t0 - l.a) * F));
    const push = l.push ? `,scale=w='2*trunc(iw*(1+0.035*(${k0}+n)/${pushN})/2)':h='2*trunc(ih*(1+0.035*(${k0}+n)/${pushN})/2)':eval=frame,crop=${bw}:${bh}` : "";
    let chain: string;
    const fadeOut = l.fadeOut ? `,tpad=stop_mode=clone:stop_duration=${num(dur + 0.2)},fade=t=out:st=0:d=${num(l.b - l.a)}:alpha=1` : "";
    if (l.inPlace) {
      // turned and windowed as the footage is (the reframe's focus; a track is in the source's time, which this clip isn't)
      const tf = p.transform ?? {};
      const turn = (tf.rotate === 90 ? ",transpose=1" : tf.rotate === 270 ? ",transpose=2" : tf.rotate === 180 ? ",hflip,vflip" : "") + (tf.flip === "horizontal" ? ",hflip" : tf.flip === "vertical" ? ",vflip" : "");
      const asp = tf.rotate === 90 || tf.rotate === 270 ? 1 / (l.aspect ?? 16 / 9) : (l.aspect ?? 16 / 9);
      const rf = p.reframe;
      const win = rf
        ? `[lt${k}]scale=${W}:${H}:force_original_aspect_ratio=increase:flags=lanczos,crop=${W}:${H}:x='clip(${num(rf.focus[0])}*iw-${W}/2,0,iw-${W})':y='clip(${num(rf.focus[1])}*ih-${H}/2,0,ih-${H})',setsar=1[la${k}]`
        : fitChain(`[lt${k}]`, `[la${k}]`, W, H, l.fit, asp);
      chain = `[${idx}:v]fps=${Fa},format=yuv420p${turn}[lt${k}];${win};[la${k}]format=yuva420p${alpha}${fadeOut}`;
      ids.push(`inplace:${turn}:${rf ? rf.focus.join(",") : ""}`);
    } else if (l.as === "cutaway") chain = `${fitChain(`[${idx}:v]`, `[la${k}]`, bw, bh, l.fit, (l.aspect ?? 16 / 9))};[la${k}]fps=${Fa}${push},format=yuva420p${alpha}${fadeOut}`;
    else if (l.as === "pip") {
      // rounded corners (a mask made once per size) and a soft shadow, the picture filling its box
      const r = Math.round(Math.min(bw, bh) * 0.06);
      const mask = path.join(path.dirname(assFile), `mask-${bw}x${bh}-${r}.png`);
      masks.push({ file: mask, w: bw, h: bh, r });
      const mi = inputs.length;
      inputs.push(["-loop", "1", "-framerate", Fa, "-t", num(dur + 0.3), "-i", mask]);
      chain = `[${idx}:v]fps=${Fa},scale=${bw}:${bh}:force_original_aspect_ratio=increase,crop=${bw}:${bh},format=yuva420p[lm${k}];[${mi}:v]format=gray,scale=${bw}:${bh}[lk${k}];[lm${k}][lk${k}]alphamerge${alpha}`;
    } else chain = `[${idx}:v]fps=${Fa},scale=${bw}:${bh}:force_original_aspect_ratio=decrease,format=yuva420p${alpha}`;
    const next = `[s${k}]`;
    const shadow = l.as === "pip" ? `[lb${k}]split=2[lc${k}][ld${k}];[ld${k}]colorchannelmixer=rr=0:gg=0:bb=0:aa=0.45,boxblur=${Math.max(4, Math.round(W / 160))}:2[ls${k}];${cur}[ls${k}]overlay=${x + Math.round(W / 240)}:${y + Math.round(H / 135)}:eof_action=pass:enable='between(t,${num(a)},${num(b)})'[le${k}];[le${k}][lc${k}]` : `${cur}[lb${k}]`;
    graph.push(`${chain},setpts=PTS-STARTPTS+${num(a)}/TB[lb${k}];${shadow}overlay=${x}:${y}:eof_action=pass:enable='between(t,${num(a)},${num(b)})'${next}`);
    ids.push(`layer:${fileId(l.file)}:${l.as}:${l.box}:${l.fit}:${l.opacity}:${l.push ? `push${k0}/${pushN}` : ""}:${a}:${b}:${startIn}`);
    cur = next;
  }
  // the drawn graphics, from a script of this part's events
  if (!/^[\w./-]+$/.test(assFile)) throw new Error(`unsafe path for the graphics script: ${assFile}`);
  // a highlighter's ink first, blended as ink is: a marker's ("Hi") drawn on white and multiplied
  // onto the picture, so white paper turns the ink's colour and dark words under it stay dark (as
  // on paper); a glow's ("Lit", for dark footage) drawn on black and screened, so light words stay light
  const blended: Record<string, string | null> = {};
  for (const [style, ext, canvas, mode] of [["Hi", "hi", "white", "multiply"], ["Lit", "lit", "black", "screen"]] as const) {
    const t = script(W, H, g.evs.filter((e) => e.style === style), t0, t1);
    blended[ext] = /\nDialogue:/.test(t) ? t : null;
    if (!blended[ext]) continue;
    const file = assFile.replace(/(\.ass)?$/, `.${ext}.ass`);
    const n = graph.length;
    graph.push(`color=c=${canvas}:s=${W}x${H}:r=${Fa}:d=${num(dur + 1)},format=rgb24,ass=filename=${file}:shaping=complex,format=gbrp[hl${n}]`);
    step(`format=gbrp[hv${n}];[hv${n}][hl${n}]blend=all_mode=${mode}:shortest=1,format=yuv420p`, `${ext}:${crypto.createHash("sha1").update(t).digest("hex")}`);
  }
  const text = script(W, H, g.evs.filter((e) => e.style !== "Hi" && e.style !== "Lit"), t0, t1);
  const hasEv = /\nDialogue:/.test(text);
  if (hasEv) step(`ass=filename=${assFile}:shaping=complex`, `ass:${crypto.createHash("sha1").update(text).digest("hex")}`);
  graph.push(`${cur}format=yuv420p,setsar=1[vout]`);
  const args = [...inputs.flat(), "-filter_complex", graph.join(";"), "-map", "[vout]", "-frames:v", String(part.n), "-fps_mode", "cfr", "-r", Fa];
  const key = crypto.createHash("sha1").update(JSON.stringify({ VERSION, W, H, F, look, ids, n: part.n })).digest("hex").slice(0, 20);
  return { args, ass: hasEv ? text : null, hi: blended.hi, lit: blended.lit, key, n: part.n, masks };

  function fitStr(w: number, h: number) {
    return `scale=${w}:${h}:force_original_aspect_ratio=increase,crop=${w}:${h},setsar=1`;
  }
}

/** The encoder's arguments for a part (the same for every part, so they join by stream copy). */
export function encArgs(e: Enc, gop?: number): string[] {
  const g = gop ?? Math.max(1, Math.round(e.fps * 2));
  const a = ["-c:v", "libx264", "-profile:v", e.profile, "-preset", e.preset, "-pix_fmt", "yuv420p", "-g", String(g), "-keyint_min", String(gop ? g : Math.max(1, Math.round(e.fps / 2)))];
  if (gop) a.push("-sc_threshold", "0", "-x264-params", "scenecut=0:open_gop=0");
  if (e.twoPass) a.push("-b:v", `${e.twoPass}k`, "-maxrate", `${Math.round(e.twoPass * 1.5)}k`, "-bufsize", `${e.twoPass * 3}k`);
  else {
    a.push("-crf", String(e.crf));
    if (e.maxrate) a.push("-maxrate", `${e.maxrate}k`, "-bufsize", `${e.maxrate * 2}k`);
  }
  a.push("-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709", "-color_range", "tv", "-threads", "2", "-an");
  return a;
}

export const graphicsFor = (p: Project, W: number, H: number) => {
  const pl = place(p);
  return { pl, g: build(p, pl, W, H), total: duration(pl) };
};

/** Where a project's renders, parts and the like live. */
export const paths = (p: Project) => {
  const d = dirOf(p.name);
  return { d, parts: path.join(d, "parts"), rparts: path.join(d, "rparts"), out: path.join(d, "out"), tmp: path.join(d, "tmp"), look: path.join(d, "look") };
};

/** Renders one part to a file (twice for a two-pass size), unless it is cached. */
/** An MP4 track timescale the frame rate divides exactly (so parts join by stream copy with no drift). */
export function timescale(fps: number): number {
  const a = fpsArg(fps);
  const m = /^(\d+)\/1001$/.exec(a);
  if (m) return Number(m[1]);
  return Number.isInteger(90000 / fps) ? 90000 : Math.round(fps * 1000);
}

export async function renderPart(c: Compiled, e: Enc, out: string, tmpDir: string, onErr?: (s: string) => void): Promise<boolean> {
  if (fs.existsSync(out)) return false;
  fs.mkdirSync(path.dirname(out), { recursive: true });
  fs.mkdirSync(tmpDir, { recursive: true });
  const ass = path.join(tmpDir, `${c.key}.ass`);
  const scripts = writeScripts(c, ass);
  for (const m of c.masks) if (!fs.existsSync(m.file)) await makeMask(m);
  const args = withScripts(c.args, ass);
  const part = `${out}.${process.pid}.part.mp4`;
  try {
    if (e.twoPass) {
      const log = path.join(tmpDir, `${c.key}.pass`);
      await ffmpeg([...args, ...encArgs(e), "-pass", "1", "-passlogfile", log, "-f", "null", "-"], "rendering a part (first pass)", { onErr });
      await ffmpeg([...args, ...encArgs(e), "-pass", "2", "-passlogfile", log, "-video_track_timescale", String(timescale(e.fps)), part], "rendering a part", { onErr });
      for (const f of fs.readdirSync(tmpDir)) if (f.startsWith(`${c.key}.pass`)) fs.rmSync(path.join(tmpDir, f), { force: true });
    } else await ffmpeg([...args, ...encArgs(e), "-video_track_timescale", String(timescale(e.fps)), part], "rendering a part", { onErr });
    fs.renameSync(part, out);
  } finally {
    fs.rmSync(part, { force: true });
    for (const f of scripts) fs.rmSync(f, { force: true });
  }
  return true;
}

/** A white rounded rectangle on black (a picture-in-picture's corners). */
async function makeMask(m: { file: string; w: number; h: number; r: number }) {
  fs.mkdirSync(path.dirname(m.file), { recursive: true });
  const part = `${m.file}.${process.pid}.png`;
  await ffmpeg(["-f", "lavfi", "-i", `color=c=black:s=${m.w}x${m.h}:d=1`, "-vf",
    `format=gray,geq=lum='if(gt(abs(X-W/2),W/2-${m.r})*gt(abs(Y-H/2),H/2-${m.r}),if(lte(hypot(abs(X-W/2)-(W/2-${m.r}),abs(Y-H/2)-(H/2-${m.r})),${m.r}),255,0),255)'`,
    "-frames:v", "1", part], "making a mask");
  fs.renameSync(part, m.file);
}

/** A compiled one-frame part, written as a picture (for looking). */
export async function renderPartFrame(c: Compiled, out: string, tmpDir: string): Promise<void> {
  fs.mkdirSync(tmpDir, { recursive: true });
  const ass = path.join(tmpDir, `${c.key}-${process.pid}.ass`);
  const scripts = writeScripts(c, ass);
  for (const m of c.masks) if (!fs.existsSync(m.file)) await makeMask(m);
  const args = withScripts(c.args, ass);
  try {
    await ffmpeg([...args, "-update", "1", out], "drawing a frame");
  } finally {
    for (const f of scripts) fs.rmSync(f, { force: true });
  }
}
