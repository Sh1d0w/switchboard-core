// switchboard_video: the sources. A file is probed and refused when it isn't one (a playlist, a
// script, an unreadable file); what the edit needs is made in the background: an edit-ready copy
// where the file would mislead the edit (variable frame rate, HDR), a 540p copy to look at, and its
// sound as PCM on the file's own timestamps (phone footage has gaps in its sound; a plain decode
// closes them up and the sound drifts from the picture).

import fs from "node:fs";
import path from "node:path";
import { clock, ffmpeg, isHDR, mb, probe, safeIn, shown, attachments, inWork, fail, type Probe } from "./media.ts";
import { dirOf, type Project, type Source } from "./project.ts";

export const MAX_SOURCE_SECONDS = 3 * 3600; // a project's sources together

const RATES: [number, string][] = [
  [24000 / 1001, "24000/1001"], [24, "24"], [25, "25"], [30000 / 1001, "30000/1001"], [30, "30"], [50, "50"], [60000 / 1001, "60000/1001"], [60, "60"],
];

/** The project's frame rate from a source's: the nearest common one, at most 60. */
export function pickFps(f: number): number {
  if (!(f > 0)) return 30;
  const c = Math.min(f, 60);
  return RATES.reduce((b, r) => (Math.abs(r[0] - c) < Math.abs(b[0] - c) ? r : b))[0];
}

/** A frame rate as ffmpeg takes it (exact for NTSC rates). */
export const fpsArg = (f: number) => RATES.find((r) => Math.abs(r[0] - f) < 1e-6)?.[1] ?? String(Math.round(f * 1000) / 1000);

const even = (x: number) => Math.max(2, Math.round(x / 2) * 2);

/** The frame size for an aspect, from the first video's size (its short side kept, at most 2160). */
export function canvas(aspect: string, w: number, h: number): { W: number; H: number } {
  if (!w || !h) [w, h] = [1920, 1080];
  const short = Math.min(2160, Math.min(w, h));
  const ratio: Record<string, number> = { "16:9": 16 / 9, "9:16": 9 / 16, "1:1": 1, "4:5": 4 / 5 };
  const r = ratio[aspect];
  if (!r) {
    // as the source, at most 3840 on the long side
    const s = Math.min(1, 3840 / Math.max(w, h));
    return { W: even(w * s), H: even(h * s) };
  }
  return r >= 1 ? { W: even(short * r), H: even(short) } : { W: even(short), H: even(short / r) };
}

/** Reads a file into a source (not yet in the project). */
export async function readSource(p: Project, file: string, id: string): Promise<Source> {
  const real = inWork(file);
  if (!fs.existsSync(real) || !fs.statSync(real).isFile()) {
    const have = attachments();
    fail(`no file at ${shown(real)}${have.length ? `. The user's files: ${have.join(", ")}` : ""}`);
  }
  const pr = await probe(real);
  if (!pr) fail(`${shown(real)} isn't a video, picture or sound file ffmpeg can read (an empty or damaged file, or another kind of file)`);
  return sourceOf(pr!, id, p.fps);
}

export function sourceOf(pr: Probe, id: string, fps: number): Source {
  const v = pr.video;
  const notes: string[] = [];
  const conform: string[] = [];
  const name = path.basename(pr.file);
  if (!v) {
    return { id, kind: "audio", file: pr.file, name, demux: pr.demux, dur: pr.dur, w: 0, h: 0, fps: 0, audio: true, notes: ["sound only"], conform };
  }
  if (v.still) return { id, kind: "image", file: pr.file, name, demux: pr.demux, dur: 0, w: v.w, h: v.h, fps: 0, audio: false, notes: ["a picture"], conform };
  if (!(pr.dur > 0)) fail(`${shown(pr.file)} has no duration ffmpeg can read: it may be damaged or still being written`);
  if (v.fps > 0 && v.avgFps > 0 && Math.abs(v.fps - v.avgFps) / v.fps > 0.01) {
    conform.push("vfr");
    notes.push("variable frame rate, made constant");
  }
  if (isHDR(v)) {
    conform.push("hdr");
    notes.push("HDR, tone-mapped to standard colour");
  }
  if (v.rotate) notes.push(`recorded rotated ${v.rotate}°, turned upright`);
  if (v.h > v.w) notes.push("vertical");
  if (v.w % 2 || v.h % 2) notes.push("odd size, evened");
  if (Math.abs(v.sar - 1) > 0.01) notes.push("non-square pixels, corrected");
  if (v.fps > 61) notes.push(`${Math.round(v.fps)} fps, played at ${Math.round(Math.min(60, fps))}`);
  if (!pr.audio) notes.push("no sound");
  return { id, kind: "video", file: pr.file, name, demux: pr.demux, dur: pr.dur, w: v.w, h: v.h, fps: v.fps, audio: !!pr.audio, notes, conform };
}

export const srcDir = (p: Project, s: Source) => path.join(dirOf(p.name), "src", s.id);

/** The file a render reads a source's picture from: the edit-ready copy when it needs one. */
export const pictureOf = (s: Source) => (s.ready ? { file: s.ready, demux: "mov" } : { file: s.file, demux: s.demux });
export const proxyOf = (s: Source) => (s.proxy ? { file: s.proxy, demux: "mov" } : pictureOf(s));

/** What ingest still has to make for a source. */
export function ingestTodo(p: Project, s: Source): string[] {
  const d = srcDir(p, s);
  const todo: string[] = [];
  if (s.kind === "video" && s.conform.length && !fs.existsSync(path.join(d, "ready.mp4"))) todo.push("ready");
  if (s.kind === "video" && !fs.existsSync(path.join(d, "proxy.mp4"))) todo.push("proxy");
  if ((s.kind === "video" && s.audio) || s.kind === "audio") if (!fs.existsSync(path.join(d, "audio.wav"))) todo.push("wav");
  return todo;
}

/** Makes what a source needs; on its own files only (the user's file is read, never changed). */
export async function ingestSource(p: Project, s: Source, step: (what: string) => void, onErr?: (s: string) => void) {
  const d = srcDir(p, s);
  fs.mkdirSync(d, { recursive: true });
  const F = fpsArg(p.fps);
  const tmp = (f: string) => `${f}.part.${process.pid}${path.extname(f)}`;
  for (const what of ingestTodo(p, s)) {
    if (what === "ready") {
      step(`Making an edit-ready copy of ${s.name}`);
      const out = path.join(d, "ready.mp4");
      const tone = s.conform.includes("hdr")
        ? "zscale=t=linear:npl=100,format=gbrpf32le,zscale=p=bt709,tonemap=tonemap=hable:desat=0,zscale=t=bt709:m=bt709:r=tv,"
        : "";
      await ffmpeg([...safeIn(s), "-map", "0:v:0", "-an", "-vf", `${tone}fps=${F}:start_time=0,scale=trunc(iw*sar/2)*2:trunc(ih/2)*2,setsar=1,format=yuv420p`,
        "-c:v", "libx264", "-preset", "veryfast", "-crf", "14", "-g", String(Math.round(p.fps)), "-threads", "4",
        "-color_primaries", "bt709", "-color_trc", "bt709", "-colorspace", "bt709", tmp(out)], `making an edit-ready copy of ${s.name}`, { onErr });
      fs.renameSync(tmp(out), out);
    }
    if (what === "proxy") {
      step(`Making a preview copy of ${s.name}`);
      const out = path.join(d, "proxy.mp4");
      const from = fs.existsSync(path.join(d, "ready.mp4")) ? { file: path.join(d, "ready.mp4"), demux: "mov" } : s;
      const scale = s.w >= s.h ? "scale=-2:'min(540,ih)'" : "scale='min(540,iw)':-2";
      await ffmpeg([...safeIn(from), "-map", "0:v:0", "-an", "-vf", `fps=${F}:start_time=0,scale=trunc(iw*sar/2)*2:trunc(ih/2)*2,setsar=1,${scale},format=yuv420p`,
        "-c:v", "libx264", "-preset", "veryfast", "-crf", "26", "-g", "15", "-threads", "4", tmp(out)], `making a preview copy of ${s.name}`, { onErr });
      fs.renameSync(tmp(out), out);
    }
    if (what === "wav") {
      step(`Reading the sound of ${s.name}`);
      const out = path.join(d, "audio.wav");
      await ffmpeg([...safeIn(s), "-map", "0:a:0", "-vn", "-af", "aresample=async=1:first_pts=0", "-ac", "2", "-ar", "48000", "-c:a", "pcm_s16le", "-rf64", "auto", tmp(out)],
        `reading the sound of ${s.name}`, { onErr });
      fs.renameSync(tmp(out), out);
    }
  }
  const has = (f: string) => fs.existsSync(path.join(d, f));
  if (has("ready.mp4")) s.ready = path.join(d, "ready.mp4");
  if (has("proxy.mp4")) s.proxy = path.join(d, "proxy.mp4");
  if (has("audio.wav")) s.wav = path.join(d, "audio.wav");
}

/** One line about a source, for the model. */
export function sourceLine(s: Source): string {
  if (s.kind === "card") return `${s.id}: title card "${s.card?.text ?? ""}"`;
  if (s.kind === "image") return `${s.id}: ${shown(s.file)}, a picture ${s.w}×${s.h}`;
  if (s.kind === "audio") return `${s.id}: ${shown(s.file)}, sound ${clock(s.dur)}`;
  const size = fs.existsSync(s.file) ? `, ${mb(fs.statSync(s.file).size)}` : "";
  return `${s.id}: ${shown(s.file)}, ${clock(s.dur)}, ${s.w}×${s.h}, ${Math.round(s.fps * 100) / 100} fps${size}${s.notes.length ? ` (${s.notes.join("; ")})` : ""}`;
}
