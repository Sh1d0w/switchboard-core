// switchboard_video: paths, processes and ffprobe. Every program runs from an argument array (no
// shell); ffmpeg reads a file the tool didn't make only through the demuxer its probe named and
// only from a file (protocol whitelist), so a playlist or a script can't make it read elsewhere.

import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

export const WORK = () => process.env.SB_WORK_DIR || "/work";
export const ROOT = () => path.join(WORK(), ".scratch", "video");

export type Result = { text: string; isError: boolean; image?: string };
export const err = (text: string): Result => ({ text: `Error: ${text}`, isError: true });
export class UserError extends Error {}
export const fail = (text: string): never => {
  throw new UserError(text);
};

// ---------------------------------------------------------------- paths

/** Where a path really is (links followed; a file not made yet: its folder's real place). */
export function realOf(f: string): string {
  try {
    return fs.realpathSync(f);
  } catch {
    try {
      return path.join(fs.realpathSync(path.dirname(f)), path.basename(f));
    } catch {
      return path.resolve(f);
    }
  }
}

const under = (f: string, root: string) => f === root || f.startsWith(root + path.sep);

/** A path the agent gave, as a real path under /work (or an error saying so). */
export function inWork(p: string, base = WORK()): string {
  const w = WORK();
  const s = String(p ?? "").trim();
  if (!s) fail("give a file path");
  const abs = path.isAbsolute(s) ? (s === "/work" || s.startsWith("/work/") ? path.join(w, s.slice(5)) : s) : path.resolve(base, s);
  const resolved = path.resolve(abs);
  const real = realOf(resolved);
  if (!under(resolved, w) || !under(real, realOf(w))) fail(`${s} isn't in your workspace (under /work)`);
  return real;
}

/** A path as the agent sees it (/work/…). */
export function shown(f: string): string {
  const w = WORK();
  return f.startsWith(w + "/") ? "/work/" + f.slice(w.length + 1) : f;
}

/** The user's attachments (videos, pictures, sound), to name when a path is wrong. */
export function attachments(re = /\.(mp4|mov|m4v|mkv|webm|avi|mts|m2ts|3gp|png|jpe?g|webp|gif|mp3|wav|m4a|aac|flac|ogg|opus)$/i): string[] {
  const dir = path.join(WORK(), ".attachments");
  const out: string[] = [];
  try {
    for (const d of fs.readdirSync(dir)) for (const f of fs.readdirSync(path.join(dir, d))) if (re.test(f)) out.push(shown(path.join(dir, d, f)));
  } catch {}
  return out;
}

/** Writes a file whole or not at all (a crash mid-write leaves the old one). */
export function writeAtomic(f: string, data: string | Buffer) {
  fs.mkdirSync(path.dirname(f), { recursive: true });
  const tmp = `${f}.${process.pid}.${Math.random().toString(36).slice(2, 8)}.tmp`;
  fs.writeFileSync(tmp, data);
  fs.renameSync(tmp, f);
}

export function readJSON<T>(f: string, dflt: T): T {
  try {
    return JSON.parse(fs.readFileSync(f, "utf8")) as T;
  } catch {
    return dflt;
  }
}

// ---------------------------------------------------------------- processes

export type Run = { code: number; out: string; err: string };

/** Runs a program; stdout and stderr kept up to a limit (their ends). onErr sees stderr as it comes. */
export function run(cmd: string, args: string[], o: { timeoutMs?: number; onErr?: (s: string) => void; limit?: number; signal?: AbortSignal } = {}): Promise<Run> {
  const limit = o.limit ?? 4 << 20;
  return new Promise((resolve) => {
    let p;
    try {
      p = spawn(cmd, args, { stdio: ["ignore", "pipe", "pipe"], signal: o.signal });
    } catch (e: any) {
      return resolve({ code: -1, out: "", err: String(e?.message ?? e) });
    }
    let out = "";
    let e = "";
    const keep = (s: string, d: string) => (s.length + d.length > limit ? (s + d).slice(-limit) : s + d);
    const timer = o.timeoutMs ? setTimeout(() => ((e += `\n(stopped after ${Math.round(o.timeoutMs! / 1000)} s)`), p.kill("SIGKILL")), o.timeoutMs) : null;
    p.stdout!.on("data", (d) => (out = keep(out, String(d))));
    p.stderr!.on("data", (d) => {
      e = keep(e, String(d));
      o.onErr?.(String(d));
    });
    p.on("error", (x) => resolve({ code: -1, out, err: String(x) }));
    p.on("close", (code) => {
      if (timer) clearTimeout(timer);
      resolve({ code: code ?? -1, out, err: e });
    });
  });
}

/** Runs a program for the bytes it writes (a raw frame: run() keeps text, which mangles bytes). Null when it fails, runs over its time or writes more than limit. */
export function runBytes(cmd: string, args: string[], o: { timeoutMs?: number; limit?: number } = {}): Promise<Buffer | null> {
  const limit = o.limit ?? 64 << 20;
  return new Promise((resolve) => {
    let p;
    try {
      p = spawn(cmd, args, { stdio: ["ignore", "pipe", "ignore"] });
    } catch {
      return resolve(null);
    }
    const chunks: Buffer[] = [];
    let size = 0;
    let over = false;
    const timer = setTimeout(() => ((over = true), p.kill("SIGKILL")), o.timeoutMs ?? 20000);
    p.stdout!.on("data", (d: Buffer) => {
      size += d.length;
      if (size > limit) return void ((over = true), p.kill("SIGKILL"));
      chunks.push(d);
    });
    p.on("error", () => (clearTimeout(timer), resolve(null)));
    p.on("close", (code) => {
      clearTimeout(timer);
      resolve(code === 0 && !over ? Buffer.concat(chunks) : null);
    });
  });
}

/** Refuses work that writes much when the workspace is nearly full (under 1 GB free): a render that dies of a full disk leaves halves behind and says nothing useful. */
export function needSpace(what: string) {
  let free = Infinity;
  try {
    const st = fs.statfsSync(WORK());
    free = Number(st.bavail) * Number(st.bsize);
  } catch {
    return; // (no answer: go on, the work itself will say)
  }
  if (free < 1e9) fail(`not enough disk space for ${what}: ${mb(free)} free in the chat's workspace, it needs 1 GB and more. Remove files under /work that aren't needed (old renders, exports) and try again`);
}

export const FF = ["-hide_banner", "-nostdin", "-loglevel", "error", "-y"];

/** ffmpeg, failing with its last error lines. */
export async function ffmpeg(args: string[], what: string, o: { timeoutMs?: number; onErr?: (s: string) => void } = {}): Promise<Run> {
  // (three hours at most: a hung ffmpeg would hold the chat's turn for ever)
  const r = await run("ffmpeg", [...FF, ...args], { ...o, timeoutMs: o.timeoutMs ?? 3 * 3600_000 });
  if (r.code !== 0) throw new Error(`ffmpeg failed ${what}: ${lastLines(r.err)}`);
  return r;
}

export const lastLines = (s: string, n = 4) =>
  s
    .trim()
    .split("\n")
    .filter((l) => l.trim())
    .slice(-n)
    .join(" | ")
    .slice(-600);

// ---------------------------------------------------------------- probe

// Demuxers a source may be read with (what ffprobe names them): video and picture files, never a
// playlist, a script or a network description.
const DEMUXERS = new Set([
  "mov,mp4,m4a,3gp,3g2,mj2", "matroska,webm", "avi", "mpegts", "flv", "ogg", "wav", "mp3", "flac", "aac", "mpeg", "asf", "mxf", "w64", "aiff", "caf",
  "png_pipe", "jpeg_pipe", "webp_pipe", "gif", "bmp_pipe", "tiff_pipe", "image2", "apng", "jpegxl_pipe", "avif",
  "mpegvideo", "m4v", "h264", "hevc", "dv", "nut", "ivf", "rm", "wtv", "amr", "ac3", "eac3", "oga", "opus", "ape", "wv", "tta", "dsf",
]);
const REFUSED_EXT = /\.(m3u8?|ffconcat|concat|sdp|avs|vpy|txt|xspf|pls|asx)$/i;

export type Probe = {
  file: string;
  demux: string; // the -f to read it with
  format: string;
  dur: number;
  size: number;
  video: null | {
    codec: string;
    w: number; // as displayed (rotation applied)
    h: number;
    fps: number; // nominal (r_frame_rate)
    avgFps: number;
    pix: string;
    rotate: number;
    transfer: string;
    primaries: string;
    frames: number;
    still: boolean; // a picture
    sar: number;
  };
  audio: null | { codec: string; rate: number; channels: number };
};

const frac = (s: string | undefined) => {
  const [n, d] = String(s ?? "0/1").split("/").map(Number);
  return d ? n / d : n || 0;
};

/** ffprobe of a file the tool didn't make (any demuxer but a playlist's), or null when unreadable. */
export async function probe(file: string): Promise<Probe | null> {
  if (REFUSED_EXT.test(file)) fail(`${shown(file)} is a playlist or script, not a video: give the video file itself`);
  const r = await run("ffprobe", [
    "-v", "error", "-protocol_whitelist", "file,pipe",
    "-show_entries", "format=format_name,duration,size:stream=codec_type,codec_name,width,height,r_frame_rate,avg_frame_rate,pix_fmt,color_transfer,color_primaries,sample_rate,channels,nb_frames,duration,sample_aspect_ratio:stream_side_data=rotation:stream_tags=rotate",
    "-of", "json", file,
  ], { timeoutMs: 60_000 });
  if (r.code !== 0) return null;
  let j: any;
  try {
    j = JSON.parse(r.out);
  } catch {
    return null;
  }
  const format = String(j.format?.format_name ?? "");
  // (only what is listed: a format not known here may read other files or the network)
  if (!DEMUXERS.has(format)) return null;
  const demux = format.split(",")[0];
  const vs = (j.streams ?? []).find((s: any) => s.codec_type === "video");
  const as = (j.streams ?? []).find((s: any) => s.codec_type === "audio");
  let video: Probe["video"] = null;
  if (vs) {
    const sd = (vs.side_data_list ?? []).find((x: any) => x.rotation !== undefined);
    const rot = ((Math.round(Number(sd?.rotation ?? vs.tags?.rotate ?? 0)) % 360) + 360) % 360;
    const still = /_pipe$|^image2$|^gif$/.test(demux) && !(Number(vs.nb_frames) > 1);
    const [sn, sdn] = String(vs.sample_aspect_ratio ?? "1:1").split(":").map(Number);
    const w = Number(vs.width) || 0;
    const h = Number(vs.height) || 0;
    video = {
      codec: String(vs.codec_name ?? ""),
      w: rot === 90 || rot === 270 ? h : w,
      h: rot === 90 || rot === 270 ? w : h,
      fps: frac(vs.r_frame_rate),
      avgFps: frac(vs.avg_frame_rate),
      pix: String(vs.pix_fmt ?? ""),
      rotate: rot,
      transfer: String(vs.color_transfer ?? ""),
      primaries: String(vs.color_primaries ?? ""),
      frames: Number(vs.nb_frames) || 0,
      still,
      sar: sn && sdn ? sn / sdn : 1,
    };
  }
  const audio = as ? { codec: String(as.codec_name ?? ""), rate: Number(as.sample_rate) || 0, channels: Number(as.channels) || 0 } : null;
  if (!video && !audio) return null;
  const dur = Number(j.format?.duration) || Number(vs?.duration) || 0;
  return { file, demux, format, dur, size: Number(j.format?.size) || fs.statSync(file).size, video, audio };
}

/** ffmpeg input arguments for a file the tool didn't make: its own demuxer, files only. */
export const safeIn = (p: Probe | { file: string; demux: string }, pre: string[] = []) => [...pre, "-protocol_whitelist", "file,pipe", "-f", p.demux, "-i", p.file];

export const isHDR = (v: NonNullable<Probe["video"]>) => /smpte2084|arib-std-b67/.test(v.transfer) || /bt2020/.test(v.primaries);

// ---------------------------------------------------------------- times

/** 0:34.6, 1:02:03.5 */
export function clock(t: number, places = 1): string {
  if (!isFinite(t)) return "?";
  const neg = t < 0;
  t = Math.abs(t);
  const h = Math.floor(t / 3600);
  const m = Math.floor((t % 3600) / 60);
  const s = t % 60;
  const ss = s.toFixed(places).padStart(places ? places + 3 : 2, "0");
  return `${neg ? "-" : ""}${h ? `${h}:${String(m).padStart(2, "0")}` : m}:${ss === "60.0" ? "59.9" : ss}`;
}

export const mb = (n: number) => (n >= 1e9 ? `${(n / 1e9).toFixed(2)} GB` : `${(n / 1e6).toFixed(1)} MB`);
export const secs = (t: number) => `${t < 10 ? t.toFixed(2) : t.toFixed(1)} s`;
export const round3 = (x: number) => Math.round(x * 1000) / 1000;
