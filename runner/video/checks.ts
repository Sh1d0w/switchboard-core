// switchboard_video: the checks a render ends with (3.8). Blocking ones stop deliver unless the
// agent accepts them by name with its reason in the summary.

import fs from "node:fs";
import { captionWarnings, fileCues } from "./captions.ts";
import { clock, lastLines, run, secs } from "./media.ts";
import { duration, opRange, place, type Check, type Project } from "./project.ts";
import { build } from "./overlays.ts";

export type Streams = { vcodec: string; pix: string; profile: string; fps: string; avg: string; frames: number; vdur: number; acodec: string; arate: number; ach: number; adur: number; format: string; w: number; h: number };

/** What a file holds (ffprobe; frames counted from packets, no decoding). */
export async function streams(file: string): Promise<Streams> {
  const r = await run("ffprobe", ["-v", "error", "-count_packets", "-show_entries", "stream=codec_type,codec_name,pix_fmt,profile,r_frame_rate,avg_frame_rate,nb_read_packets,duration,sample_rate,channels,width,height:format=format_name", "-of", "json", file]);
  if (r.code !== 0) throw new Error(`ffprobe failed on ${file}: ${lastLines(r.err)}`);
  const j = JSON.parse(r.out);
  const v = (j.streams ?? []).find((s: any) => s.codec_type === "video") ?? {};
  const a = (j.streams ?? []).find((s: any) => s.codec_type === "audio") ?? {};
  return {
    vcodec: v.codec_name ?? "", pix: v.pix_fmt ?? "", profile: v.profile ?? "", fps: v.r_frame_rate ?? "", avg: v.avg_frame_rate ?? "", frames: Number(v.nb_read_packets ?? 0), vdur: Number(v.duration ?? 0),
    acodec: a.codec_name ?? "", arate: Number(a.sample_rate ?? 0), ach: Number(a.channels ?? 0), adur: Number(a.duration ?? 0), format: j.format?.format_name ?? "", w: Number(v.width ?? 0), h: Number(v.height ?? 0),
  };
}

const rat = (s: string) => {
  const [a, b] = s.split("/").map(Number);
  return b ? a / b : Number(a);
};

/** Whether an MP4's index (moov) comes before its media (mdat): it starts playing before it's all loaded. */
export function faststart(file: string): boolean {
  const fd = fs.openSync(file, "r");
  try {
    const size = fs.fstatSync(fd).size;
    const h = Buffer.alloc(16);
    let pos = 0;
    for (let i = 0; i < 64 && pos + 8 <= size; i++) {
      fs.readSync(fd, h, 0, 16, pos);
      let len = h.readUInt32BE(0);
      const type = h.toString("latin1", 4, 8);
      if (type === "moov") return true;
      if (type === "mdat") return false;
      if (len === 1) len = Number(h.readBigUInt64BE(8));
      if (len < 8) return false;
      pos += len;
    }
    return false;
  } finally {
    fs.closeSync(fd);
  }
}

/** Plays everywhere: H.264 yuv420p + AAC in MP4, index first, a constant frame rate. */
export async function formatCheck(file: string, fps?: number): Promise<{ check: Check; s: Streams }> {
  const s = await streams(file);
  const bad: string[] = [];
  if (s.vcodec !== "h264") bad.push(`video is ${s.vcodec || "missing"}, not H.264`);
  if (s.pix !== "yuv420p") bad.push(`pixels are ${s.pix}, not yuv420p`);
  if (s.acodec && s.acodec !== "aac") bad.push(`sound is ${s.acodec}, not AAC`);
  if (!/mp4|mov/.test(s.format)) bad.push(`container is ${s.format}`);
  if (!faststart(file)) bad.push("the index is at the end (no faststart)");
  if (Math.abs(rat(s.fps) - rat(s.avg)) / Math.max(1, rat(s.fps)) > 0.01) bad.push(`variable frame rate (${s.avg})`);
  if (fps && Math.abs(rat(s.fps) - fps) > 0.01) bad.push(`${rat(s.fps).toFixed(3)} fps, the edit is ${fps}`);
  return { check: { name: "Format", ok: !bad.length, blocking: true, text: bad.length ? bad.join("; ") : `H.264 ${s.profile} yuv420p${s.acodec ? " + AAC" : ""}, MP4 with faststart, ${rat(s.fps).toFixed(3).replace(/\.?0+$/, "")} fps constant` }, s };
}

/** Loudness of the file's sound (ebur128, sound only: fast). */
export async function loudCheck(file: string, target: number, speech: boolean): Promise<Check> {
  const r = await run("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "info", "-i", file, "-vn", "-map", "0:a:0?", "-af", "ebur128=peak=true", "-f", "null", "-"]);
  const sum = r.err.slice(r.err.lastIndexOf("Summary:"));
  const g = (re: RegExp) => Number(re.exec(sum)?.[1] ?? NaN);
  const I = g(/I:\s+(-?[\d.]+) LUFS/);
  const LRA = g(/LRA:\s+([\d.]+) LU/);
  const TP = g(/Peak:\s+(-?[\d.]+) dBFS/);
  if (!isFinite(I) || I < -70) return { name: "Loudness", ok: !speech, blocking: speech, text: "no sound" + (speech ? " (the sources have speech)" : "") };
  const bad: string[] = [];
  if (Math.abs(I - target) > 1) bad.push(`${I.toFixed(1)} LUFS, the target is ${target} ± 1`);
  if (TP > -1) bad.push(`true peak ${TP.toFixed(1)} dBTP, over −1`);
  if (speech && LRA > 8) bad.push(`range ${LRA.toFixed(1)} LU, over 8`);
  return { name: "Loudness", ok: !bad.length, blocking: true, text: bad.length ? bad.join("; ") : `${I.toFixed(1)} LUFS, peak ${TP.toFixed(1)} dBTP, range ${LRA.toFixed(1)} LU` };
}

/** Black stretches over 0.5 s and frozen ones over 1 s the edit didn't ask for (cards, stills and held frames are). */
export async function blackFrozen(p: Project, file: string): Promise<Check[]> {
  const r = await run("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "info", "-i", file, "-an", "-vf", "blackdetect=d=0.5:pix_th=0.10,freezedetect=n=0.003:d=1", "-f", "null", "-"], { limit: 4 << 20 });
  const black: [number, number][] = [];
  for (const m of r.err.matchAll(/black_start:([\d.]+) black_end:([\d.]+)/g)) black.push([Number(m[1]), Number(m[2])]);
  const frozen: [number, number][] = [];
  let fs0: number | null = null;
  for (const line of r.err.split("\n")) {
    const a = /lavfi\.freezedetect\.freeze_start: ([\d.]+)/.exec(line);
    const b = /lavfi\.freezedetect\.freeze_end: ([\d.]+)/.exec(line);
    if (a) fs0 = Number(a[1]);
    if (b && fs0 !== null) (frozen.push([fs0, Number(b[1])]), (fs0 = null));
  }
  const pl = place(p);
  if (fs0 !== null) frozen.push([fs0, duration(pl)]);
  // what the edit means to be still: cards, pictures, held frames, freezes, still cutaways
  const still: [number, number][] = [];
  for (const s of pl) {
    const src = p.sources.find((x) => x.id === s.src);
    if (s.hold || src?.kind === "card" || src?.kind === "image") still.push([s.t0, s.t1]);
  }
  for (const o of p.ops) {
    if (o.op === "freeze" || (o.op === "overlay" && p.sources.find((x) => x.id === o.src)?.kind === "image" && o.as === "cutaway")) {
      const rr = opRange(pl, o);
      if (rr) still.push(rr);
    }
  }
  const asked = (a: number, b: number) => still.some(([x, y]) => a >= x - 0.1 && b <= y + 0.1);
  const badB = black.filter(([a, b]) => !asked(a, b));
  const badF = frozen.filter(([a, b]) => !asked(a, b) && b - a > 1);
  const span = (l: [number, number][]) => l.slice(0, 4).map(([a, b]) => `${clock(a)}–${clock(b)}`).join(", ") + (l.length > 4 ? ` and ${l.length - 4} more` : "");
  return [
    { name: "Black", ok: !badB.length, blocking: true, text: badB.length ? `black for over 0.5 s at ${span(badB)}` : "no black stretch", at: badB.map((x) => x[0]) },
    { name: "Frozen", ok: !badF.length, blocking: true, text: badF.length ? `the picture stands still at ${span(badF)} (not a card, picture or freeze)` : "no frozen stretch", at: badF.map((x) => x[0]) },
  ];
}

/** Every op landed: inside the video, nothing on a stretch that was cut. */
export function opsCheck(p: Project): Check {
  const pl = place(p);
  const total = duration(pl);
  const g = build(p, pl, p.W, p.H);
  const bad = [...g.lost.map((o) => `${o.id} (${o.op}) is on a stretch that was cut`)];
  for (const o of p.ops) {
    const r = opRange(pl, o);
    if (r && r[0] > total - 0.05 && o.op !== "volume") bad.push(`${o.id} starts at the very end`);
  }
  return { name: "Ops", ok: !bad.length, blocking: true, text: bad.length ? bad.join("; ") : p.ops.length ? `all ${p.ops.length} op${p.ops.length > 1 ? "s are" : " is"} in the video` : "no ops" };
}

export function captionCheck(p: Project): Check | null {
  if (p.captions.mode === "off" && !p.ops.some((o) => o.op === "caption")) return null;
  const w = captionWarnings(fileCues(p, place(p)), clock);
  return { name: "Captions", ok: !w.length, blocking: false, text: w.length ? w.slice(0, 4).join("; ") : "reading speed and line length fine" };
}

/** Sound and picture of the same length (within a frame), the frame count the edit has. */
export function lengthCheck(s: Streams, fps: number, frames: number): Check {
  const bad: string[] = [];
  if (s.frames !== frames) bad.push(`${s.frames} frames, the edit has ${frames}`);
  if (s.acodec && Math.abs(s.adur - s.vdur) > 1 / fps + 0.025) bad.push(`sound ${secs(s.adur)}, picture ${secs(s.vdur)}`);
  return { name: "Length", ok: !bad.length, blocking: true, text: bad.length ? bad.join("; ") : `${frames} frames, sound and picture the same length` };
}

/** The review copy matches the file frame for frame. */
export function reviewCheck(file: Streams, review: Streams): Check {
  const bad: string[] = [];
  if (review.frames !== file.frames) bad.push(`${review.frames} frames, the file ${file.frames}`);
  if (Math.abs(rat(review.fps) - rat(file.fps)) > 0.001) bad.push(`${review.fps} fps, the file ${file.fps}`);
  if (review.vcodec !== "h264" || review.pix !== "yuv420p") bad.push(`${review.vcodec} ${review.pix}`);
  return { name: "Review copy", ok: !bad.length, blocking: true, text: bad.length ? bad.join("; ") : `${review.w}×${review.h}, the file's ${review.frames} frames` };
}

export const checkLines = (cs: Check[]) => cs.map((c) => `${c.ok ? "ok" : c.blocking ? "FAIL" : "warn"} ${c.name}: ${c.text}`).join("\n");

/**
 * Glitch candidates (warns, with times): a flash of one to four frames (the picture jumps away and
 * back) and frames repeated inside motion (a dropped or doubled frame), from the frame-to-frame
 * difference (scdet) of the review copy; cuts, the edges of graphics, cards and stills excluded.
 */
export async function glitchCheck(p: Project, file: string): Promise<Check> {
  const r = await run("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "error", "-i", file, "-an", "-vf", "scale=320:-2,scdet=threshold=100,metadata=print:key=lavfi.scd.score:file=-", "-f", "null", "-"], { limit: 32 << 20 });
  const sc: number[] = [];
  for (const m of r.out.matchAll(/lavfi\.scd\.score=([\d.]+)/g)) sc.push(Number(m[1]));
  if (sc.length < 10) return { name: "Glitches", ok: true, blocking: false, text: "not checked (no frame scores)" };
  const F = p.fps;
  const pl = place(p);
  const edges: number[] = [];
  for (const s of pl) edges.push(Math.round(s.t0 * F));
  const g = build(p, pl, p.W, p.H);
  for (const [, rr] of g.placed) edges.push(Math.round(rr[0] * F), Math.round(rr[1] * F));
  for (const e of g.evs) edges.push(Math.round(e.start * F));
  const nearEdge = (n: number) => edges.some((e) => Math.abs(e - n) <= 2);
  const still: [number, number][] = [];
  for (const s of pl) {
    const src = p.sources.find((x) => x.id === s.src);
    if (s.hold || src?.kind === "card" || src?.kind === "image") still.push([s.f0, s.f0 + s.n]);
  }
  const inStill = (n: number) => still.some(([a, b]) => n >= a - 1 && n <= b + 1);
  const med = (a: number, b: number) => {
    const w = sc.slice(Math.max(0, a), Math.min(sc.length, b)).sort((x, y) => x - y);
    return w.length ? w[w.length >> 1] : 0;
  };
  const spike = (n: number) => sc[n] > Math.max(8, 5 * med(n - 15, n + 15) + 3);
  const found: { a: number; b: number; what: string }[] = [];
  for (let i = 1; i < sc.length; i++) {
    if (!spike(i) || nearEdge(i) || inStill(i)) continue;
    for (let j = i + 1; j <= Math.min(sc.length - 1, i + 4); j++) {
      if (spike(j) && !nearEdge(j)) {
        found.push({ a: i, b: j, what: `${j - i} frame${j - i > 1 ? "s" : ""} that jump away and back` });
        i = j;
        break;
      }
    }
  }
  for (let i = 1; i < sc.length; i++) {
    if (sc[i] > 0.02 || inStill(i) || nearEdge(i)) continue;
    let j = i;
    while (j < sc.length && sc[j] <= 0.02) j++;
    if (j - i <= 3 && med(i - 15, j + 15) >= 1.0) found.push({ a: i - 1, b: j, what: `${j - i} repeated frame${j - i > 1 ? "s" : ""} in motion` });
    i = j;
  }
  found.sort((x, y) => x.a - y.a);
  if (!found.length) return { name: "Glitches", ok: true, blocking: false, text: "no flash or repeated frames" };
  const list = found.slice(0, 6).map((x) => `${clock(x.a / F, 2)}–${clock(x.b / F, 2)} (${x.what})`).join(", ");
  return { name: "Glitches", ok: false, blocking: false, text: `possible glitches: ${list}${found.length > 6 ? ` and ${found.length - 6} more` : ""}. look at them; repair (interpolate, hold or drop) fixes a few frames`, at: found.map((x) => x.a / F) };
}
