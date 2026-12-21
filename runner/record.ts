// record: a video of a flow, and the look at proof before it's shown (attach).
//
// `switchboard_record` runs the agent's driver command on a screen of its own (Xvfb) while
// ffmpeg records it, stops the recording when the command ends, and makes an MP4 every client
// plays (H.264, yuv420p, faststart, even size). It answers with a sheet of frames from the
// moments the screen changed, as a picture the model sees, and with checks a model can't skip:
// a blank screen, nothing moving, a command that failed. Agents sent screenshots of broken pages
// they never looked at (the user, 2026-12-08: "it makes screenshots and sends it without
// checking it, and they're broken"): `attach` shows the agent a picture or a video's frames
// first (lookAt) and sends it only when called again.
//
// Pacing: a flow a script drives runs faster than anyone can follow. The finished video holds each
// settled state (0.7 s after a step, 1.5 s before the next window) and cuts the empty screen between two windows (pace, below), unless
// the agent asks for real time (pace: false).
//
// Speed: ffmpeg captures with x264's ultrafast preset at a low priority (nice 10, 2 threads) into
// Matroska, which stays readable if anything is killed midway; the finished MP4 is encoded once,
// at the end, with veryfast. A screen of 1280×800 at 25 fps costs about one core while recording.

import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { attachBrowser, type CDP } from "./browser.ts";
import { listenUnix } from "./listeners.ts";

export type Result = { text: string; isError: boolean; image?: string };

const WORK = () => process.env.SB_WORK_DIR || "/work";
const FONT = "/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf";
const MAX_SECONDS = 200; // (with stopping, encoding and the look after it, under the agent's 300 s timeout for a tool)
const MAX_BYTES = 45 * 1024 * 1024; // (attach takes 50 MB)
const STRIP = 26; // the frame sheet's time strip, px

const sleep = (ms: number) => new Promise((r) => setTimeout(r, ms));

function run(cmd: string, args: string[], timeoutMs = 60_000): { code: number; out: string; err: string } {
  const r = spawnSync(cmd, args, { encoding: "utf8", timeout: timeoutMs, maxBuffer: 64 << 20 });
  return { code: r.status ?? -1, out: r.stdout ?? "", err: r.stderr ?? "" };
}

// ---- media facts ----

export type Probe = { kind: "image" | "video"; width: number; height: number; duration: number; fps: number; codec: string; pix: string };

export function probe(file: string): Probe | null {
  const r = run("ffprobe", ["-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height,codec_name,pix_fmt,avg_frame_rate,nb_frames:format=duration,format_name", "-of", "json", file]);
  if (r.code !== 0) return null;
  try {
    const j = JSON.parse(r.out);
    const s = j.streams?.[0];
    if (!s?.width) return null;
    const [n, d] = String(s.avg_frame_rate ?? "0/1").split("/").map(Number);
    const fmt = String(j.format?.format_name ?? "");
    const image = /png|jpeg|jpg|webp|gif|bmp|image2|tiff/.test(fmt) || /^(png|mjpeg|webp|bmp|tiff)$/.test(s.codec_name);
    const dur = Number(j.format?.duration ?? 0);
    // (an animated GIF too: the apps show GIFs as pictures)
    return { kind: image ? "image" : "video", width: s.width, height: s.height, duration: dur, fps: d ? n / d : 0, codec: s.codec_name, pix: s.pix_fmt ?? "" };
  } catch {
    return null;
  }
}

// activity: for each frame, how much of it shows something (the share of pixels away from the
// screen's commonest shade: an empty screen with the pointer on it is ~0.0006, a page with a line
// of text more) and how much of it changed since the frame before (a checkbox's tick counts, a
// blinking text cursor doesn't). Small grey frames, streamed from ffmpeg.
type Frame = { t: number; drawn: number; changed: number; avg: number; mode: number };

const AW = 640;
const AH = 400;

export function activity(file: string, fps: number): Promise<Frame[]> {
  return new Promise((resolve) => {
    const ff = spawn("nice", ["-n", "10", "ffmpeg", "-hide_banner", "-loglevel", "error", "-i", file, "-vf", `scale=${AW}:${AH}:flags=area,format=gray`, "-f", "rawvideo", "-pix_fmt", "gray", "-"], {
      stdio: ["ignore", "pipe", "ignore"],
    });
    const size = AW * AH;
    const frames: Frame[] = [];
    let prev: Buffer | null = null;
    let pending = Buffer.alloc(0);
    const hist = new Uint32Array(64);
    const one = (f: Buffer) => {
      hist.fill(0);
      let sum = 0;
      for (let i = 0; i < size; i++) {
        hist[f[i] >> 2]++;
        sum += f[i];
      }
      let mode = 0;
      for (let b = 1; b < 64; b++) if (hist[b] > hist[mode]) mode = b;
      const m = mode * 4 + 2;
      let away = 0;
      let moved = 0;
      for (let i = 0; i < size; i++) {
        if (Math.abs(f[i] - m) > 12) away++;
        if (prev && Math.abs(f[i] - prev[i]) > 24) moved++;
      }
      frames.push({ t: fps > 0 ? frames.length / fps : 0, drawn: away / size, changed: prev ? moved / size : 0, avg: sum / size, mode: m });
      prev = f;
    };
    ff.stdout!.on("data", (d: Buffer) => {
      pending = pending.length ? Buffer.concat([pending, d]) : d;
      while (pending.length >= size) {
        one(Buffer.from(pending.subarray(0, size)));
        pending = pending.subarray(size);
      }
    });
    const t = setTimeout(() => ff.kill("SIGKILL"), 180_000);
    ff.on("close", () => {
      clearTimeout(t);
      resolve(frames);
    });
    ff.on("error", () => resolve(frames));
  });
}

// share of pixels away from the background: the frame shows something. The pointer alone on an
// empty screen is ~0.00018, one word of text on a blank page ~0.0005.
const DRAWN = 0.00035;
const CHANGED = 0.00006; // share of pixels changed since the last frame: ~15 of 256,000 (a typed letter ~24, a blinking text cursor ~8)

// The frames to show. For each burst of change (changes less than 0.35 s apart: typing, a
// slide, scrolling): the state it settles into, the state just before it and just before its
// last change (a field's text just before Enter), and the state before its biggest change; and
// the start and the end. Candidates closer than 0.2 s merge, keeping the more important; past
// `max`, the least important go first, then those crowded closest to a neighbour.
function pickTimes(frames: Frame[], dur: number, max = 12): number[] {
  // (the last frame starts one frame before the end: seeking past it gives nothing at low fps)
  const step = frames.length > 1 ? frames[1].t - frames[0].t : 0.04;
  const end = Math.max(0, dur - 1.5 * step);
  const c: { t: number; rank: number }[] = [
    { t: Math.min(0.05, end), rank: 4 },
    { t: end, rank: 4 },
  ];
  const bursts: number[][] = [];
  for (let i = 1; i < frames.length; i++) {
    if (frames[i].changed < CHANGED) continue;
    const b = bursts.at(-1);
    if (b && frames[i].t - frames[b.at(-1)!].t < 0.35) b.push(i);
    else bursts.push([i]);
  }
  for (const b of bursts) {
    const before = (i: number) => frames[i - 1].t;
    c.push({ t: Math.min(frames[b.at(-1)!].t + 0.3, end), rank: 3 }); // settled
    c.push({ t: before(b[0]), rank: 2 });
    if (b.length > 1) c.push({ t: before(b.at(-1)!), rank: 2 });
    const big = b.reduce((m, i) => (frames[i].changed > frames[m].changed ? i : m), b[0]);
    c.push({ t: before(big), rank: 1 });
  }
  c.sort((a, b) => a.t - b.t);
  let picked: { t: number; rank: number }[] = [];
  for (const x of c) {
    const prev = picked.at(-1);
    if (prev && x.t - prev.t < 0.2) {
      if (x.rank > prev.rank) picked[picked.length - 1] = x;
    } else picked.push(x);
  }
  while (picked.length > max) {
    let drop = -1;
    for (let i = 1; i < picked.length - 1; i++) {
      const gap = (j: number) => Math.min(picked[j].t - picked[j - 1].t, picked[j + 1].t - picked[j].t);
      if (drop < 0 || picked[i].rank < picked[drop].rank || (picked[i].rank === picked[drop].rank && gap(i) < gap(drop))) drop = i;
    }
    picked.splice(drop, 1);
  }
  const ts = picked.map((x) => Math.round(x.t * 100) / 100);
  if (ts.length < 4 && dur > 1) for (let i = 1; i < 4; i++) ts.push(Math.round(((dur * i) / 4) * 100) / 100);
  return [...new Set(ts)].sort((a, b) => a - b);
}

// A sheet of frames (time in the corner), as one PNG: what the model looks at for a video.
function sheet(file: string, times: number[], p: Probe, out: string): boolean {
  const cols = times.length <= 4 ? 2 : times.length <= 9 ? 3 : 4;
  const rows = Math.ceil(times.length / cols);
  const w = cols === 4 ? 480 : 560;
  const parts: string[] = [];
  const inputs: string[] = [];
  times.forEach((t, i) => {
    inputs.push("-ss", t.toFixed(3), "-i", file);
    const label = `${t.toFixed(1)} s`;
    // (the time in a strip above the frame: over it, it would hide the app's corner)
    parts.push(
      `[${i}:v]scale=${w}:-2,pad=iw:ih+${STRIP}:0:${STRIP}:color=0x202020,drawbox=x=0:y=${STRIP}:w=iw:h=ih-${STRIP}:color=0x888888@0.9:t=1,` +
        `drawtext=fontfile=${FONT}:text='${label}':x=8:y=4:fontsize=17:fontcolor=white[f${i}]`,
    );
  });
  const h = Math.round(((p.height / p.width) * w) / 2) * 2 + STRIP;
  // pad the grid with blank cells, then stack
  const cells = times.map((_, i) => `[f${i}]`);
  for (let i = times.length; i < cols * rows; i++) {
    parts.push(`color=c=0x202020:s=${w}x${h}:d=1[e${i}]`);
    cells.push(`[e${i}]`);
  }
  const layout = cells.map((_, i) => `${(i % cols) * w}_${Math.floor(i / cols) * h}`).join("|");
  parts.push(`${cells.join("")}xstack=inputs=${cells.length}:layout=${layout}:fill=0x202020[out]`);
  fs.rmSync(out, { force: true }); // (never an earlier video's sheet)
  const r = run("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", ...inputs, "-filter_complex", parts.join(";"), "-map", "[out]", "-frames:v", "1", out], 120_000);
  return r.code === 0 && fs.existsSync(out) && fs.statSync(out).size > 0;
}

// A picture small enough to look at (the longest side ≤ 1600 px), as PNG.
function fit(file: string, p: Probe, out: string): string | undefined {
  if (Math.max(p.width, p.height) <= 1600 && /\.png$/i.test(file)) return file;
  const scale = p.width >= p.height ? "min(1600\\,iw):-2" : "-2:min(1600\\,ih)";
  fs.rmSync(out, { force: true });
  const r = run("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-i", file, "-vf", `scale=${scale}`, "-frames:v", "1", out]);
  return r.code === 0 && fs.existsSync(out) ? out : undefined; // (always a PNG: it's sent as image/png)
}

// ---- the poster ----

const POSTER_SIDE = 960; // px: the poster's longest side (the apps show the inline player at most 560 wide)
const POSTER_LOOK = 10; // s: how far into the video a first drawn frame is looked for

/**
 * posterFor makes a video's poster: a JPEG of an early frame that shows something (a black or
 * empty start skipped: the first frame drawn, half a second on, so a window has finished
 * painting), for the apps' inline player before it plays. null when it isn't a video or nothing
 * was drawn in its first seconds (then its first frame).
 */
export function posterFor(file: string, out: string): string | null {
  const p = probe(file);
  if (!p || p.kind !== "video" || p.duration <= 0) return null;
  const rate = 4;
  const r = spawnSync("nice", ["-n", "10", "ffmpeg", "-hide_banner", "-loglevel", "error", "-t", String(POSTER_LOOK), "-i", file,
    "-vf", `fps=${rate},scale=${AW}:${AH}:flags=area,format=gray`, "-f", "rawvideo", "-pix_fmt", "gray", "-"], { timeout: 60_000, maxBuffer: 64 << 20 });
  const size = AW * AH;
  const buf = r.stdout ?? Buffer.alloc(0);
  let first = -1;
  for (let i = 0; (i + 1) * size <= buf.length; i++)
    if (drawnShare(buf.subarray(i * size, (i + 1) * size)) >= DRAWN) {
      first = i;
      break;
    }
  const at = first < 0 ? 0 : Math.max(0, Math.min(first / rate + 0.5, p.duration - 0.1));
  const scale = p.width >= p.height ? `min(${POSTER_SIDE}\\,iw):-2` : `-2:min(${POSTER_SIDE}\\,ih)`;
  fs.mkdirSync(path.dirname(out), { recursive: true });
  fs.rmSync(out, { force: true });
  const enc = run("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-ss", at.toFixed(3), "-i", file, "-frames:v", "1", "-update", "1", "-vf", `scale=${scale}`, "-q:v", "4", out]);
  // (-update: one picture under this very name, whatever it holds: a % in a video's name isn't a sequence's pattern)
  return enc.code === 0 && fs.existsSync(out) && fs.statSync(out).size > 0 ? out : null;
}

// The share of a grey frame's pixels away from its commonest shade (activity's `drawn`).
function drawnShare(f: Uint8Array): number {
  const hist = new Uint32Array(64);
  for (let i = 0; i < f.length; i++) hist[f[i] >> 2]++;
  let mode = 0;
  for (let b = 1; b < 64; b++) if (hist[b] > hist[mode]) mode = b;
  const m = mode * 4 + 2;
  let away = 0;
  for (let i = 0; i < f.length; i++) if (Math.abs(f[i] - m) > 12) away++;
  return away / f.length;
}

// problems: what's wrong with it for the user (blank, tiny, too short, a codec the apps may not
// play); hard: unreadable, nothing to send at all.
// playsAsIs: a video in a codec browsers (the apps, GitHub's player) play.
export const playsAsIs = (p: Probe) => /^(h264|vp8|vp9|av1)$/.test(p.codec) && (p.codec !== "h264" || p.pix === "yuv420p");
const NOT_PLAYED = /which the Switchboard apps may not play/;

export type Look = { ok: boolean; hard?: boolean; problems: string[]; notes: string[]; facts: string; image?: string; probe?: Probe };

// lookAt checks a picture or video the user will see and makes what the model looks at: the
// picture itself, or a sheet of a video's frames. Hard problems (unreadable, blank, too short,
// a format the apps can't play) make ok false.
export async function lookAt(file: string, tmpDir: string, known?: Frame[]): Promise<Look> {
  const problems: string[] = [];
  const notes: string[] = [];
  const st = fs.statSync(file);
  const p = probe(file);
  if (!p) return { ok: false, hard: true, problems: [`${path.basename(file)} isn't a picture or video ffmpeg can read (an empty or broken file?)`], notes, facts: "" };
  fs.mkdirSync(tmpDir, { recursive: true });
  const base = path.join(tmpDir, crypto.createHash("sha1").update(file).digest("hex").slice(0, 10));
  if (p.kind === "image") {
    const facts = `${p.width}×${p.height} ${p.codec.toUpperCase()}, ${kb(st.size)}`;
    if (p.width < 32 || p.height < 32) problems.push(`it's only ${p.width}×${p.height} pixels`);
    const s = (await activity(file, 0))[0];
    if (s && s.drawn < DRAWN) problems.push(`it's an empty ${shade(s.avg)} screen: nothing was drawn. The app wasn't on screen yet, or the page didn't load (wait for it, then take it again)`);
    return { ok: problems.length === 0, problems, notes, facts, image: fit(file, p, base + ".png"), probe: p };
  }
  const facts = `${p.duration.toFixed(1)} s, ${p.width}×${p.height}, ${Math.round(p.fps)} fps, ${p.codec}, ${mb(st.size)}`;
  if (p.duration < 0.5) problems.push(`it's only ${p.duration.toFixed(2)} s long`);
  if (!playsAsIs(p))
    problems.push(`it's ${p.codec} ${p.pix}, which the Switchboard apps may not play: make it H.264 yuv420p (switchboard_record does), e.g. ffmpeg -i in -c:v libx264 -pix_fmt yuv420p -movflags +faststart out.mp4`);
  const frames = known ?? (await activity(file, p.fps)); // (record's own pass, when it has one: no second decode)
  const changed = frames.filter((f) => f.changed >= CHANGED).map((f) => f.t);
  const times = pickTimes(frames, p.duration);
  const near = (t: number) => frames.reduce((b, f) => (Math.abs(f.t - t) < Math.abs(b.t - t) ? f : b), frames[0]);
  const stats = frames.length ? times.map(near) : [];
  if (stats.length && frames.every((s) => s.drawn < DRAWN)) problems.push(`every frame is an empty ${shade(stats[0].avg)} screen: nothing was drawn on the recorded screen. Did the app start on DISPLAY, and wait until it shows`);
  else if (changed.length === 0) notes.push("Nothing on screen changed during the whole video: it shows one still picture. A screenshot says that better; for a flow, check the script really clicks and types.");
  const drawn = frames.find((f) => f.drawn >= DRAWN);
  if (drawn && drawn.t > 2) notes.push(`The first ${drawn.t.toFixed(1)} s are blank.`);
  const blank = stats.filter((s) => s.drawn < DRAWN).length;
  if (blank && drawn) notes.push(`${blank} of the frames below show an empty screen.`);
  const img = base + ".png";
  const okSheet = sheet(file, times, p, img);
  if (changed.length) notes.push(`The screen changed at ${summarizeTimes(changed)}.`);
  return { ok: problems.length === 0, problems, notes, facts, image: okSheet ? img : undefined, probe: p };
}

function summarizeTimes(ts: number[]): string {
  const bursts: string[] = [];
  let start = ts[0];
  let prev = ts[0];
  for (const t of [...ts.slice(1), Infinity]) {
    if (t - prev >= 0.35) {
      bursts.push(prev - start < 0.05 ? `${start.toFixed(1)} s` : `${start.toFixed(1)}–${prev.toFixed(1)} s`);
      start = t;
    }
    prev = t;
  }
  return bursts.slice(0, 15).join(", ") + (bursts.length > 15 ? ` and ${bursts.length - 15} more` : "");
}

// ---- pacing ----
//
// A flow driven by a script or a test runs at machine speed: each click's result is replaced by
// the next within milliseconds, and between two tests the window closes, so the empty screen
// flashes before the next one opens (the user, 2026-12-11: "it is too fast and jumpy … a small
// delay between the different tests so the reviewer can see what's happening"). The paced video
// holds the state after every step for at least STEP_HOLD (SECTION_HOLD before the screen changes
// over to the next window, and at the end), plays the changes themselves at their own speed,
// and cuts the empty stretches between two windows. One ffmpeg pass: frames dropped by number
// (select), retimed with each hold's offset (setpts), the gaps filled by repeating the held frame
// (fps), the end held (tpad). Constant memory: nothing is buffered beyond a frame.

// (the user, 2026-12-11: "not too much but at least I can see what's happening")
export const STEP_HOLD = 0.7; // s: the least time the state after each step (a click, a key, a typed word) stays on screen
export const SECTION_HOLD = 1.5; // s: the same before the screen changes over (one test's window closing, the next opening), and at the end
const STEP_GAP = 0.25; // s: changes closer than this are one step (typing, a glide, an animation); a still this long ends it
const BLANK_CUT = 2.0; // s: an empty stretch up to this long (a window closing, the next opening) is cut out
const BLANK_KEEP = 1.0; // s: what's left of a longer one (a blank screen that lasts may be the bug)
const MAX_ADDED = 90; // s: the holds add at most this much

export type PacePlan = {
  drop: [number, number][]; // frame ranges (inclusive) left out, by the frame's number in the input
  holds: { at: number; frames: number }[]; // after kept frame `at` (its number among the kept), repeat it this many more frames
  end: number; // frames the last one is repeated
  frames: Frame[]; // the paced video's frames, on its own timeline (for the look: no second decode)
  cut: number; // empty stretches cut
  added: number; // s added by the holds, net of what was cut
  from: number; // s: the video before pacing
};

/**
 * pace plans a paced video from a recording's frames (null: nothing to change, or nothing drawn).
 * empty: the empty screen's shade (a frame's mode) when it is known: a frame with little drawn on
 * another background is the app (a sparse page, a splash), kept, as encodeFlow's trim keeps it.
 */
export function pace(frames: Frame[], fps: number, step = STEP_HOLD, section = SECTION_HOLD, empty?: number): PacePlan | null {
  const n = frames.length;
  if (n < fps / 2 || fps <= 0) return null;
  const blank = (f: Frame) => f.drawn < DRAWN && (empty === undefined || Math.abs(f.mode - empty) < 4);
  if (frames.every(blank)) return null; // (an empty recording stays as it is: the look says so)
  // the empty stretches: cut out, or (a long one, which may be the point) cut to BLANK_KEEP
  const drop: [number, number][] = [];
  const cutBefore = new Set<number>(); // input frames right after a cut: the next state appears
  let cut = 0;
  for (let i = 0; i < n; ) {
    if (!blank(frames[i])) {
      i++;
      continue;
    }
    let j = i;
    while (j + 1 < n && blank(frames[j + 1])) j++;
    const len = j - i + 1;
    const keep = len / fps > BLANK_CUT ? Math.round(BLANK_KEEP * fps) : 0;
    if (keep < len) {
      drop.push([i + keep, j]);
      if (j + 1 < n) cutBefore.add(j + 1);
      cut++;
    }
    i = j + 1;
  }
  const kept: number[] = [];
  for (let i = 0, d = 0; i < n; i++) {
    while (d < drop.length && drop[d][1] < i) d++;
    if (d < drop.length && i >= drop[d][0]) continue;
    kept.push(i);
  }
  if (kept.length < 2) return null;
  // steps: changes on the kept timeline, split by a still of STEP_GAP and at every cut. The first
  // frame counts as a change (the app appeared), so the start state is held like any other.
  const isChange = (k: number) => k === 0 || cutBefore.has(kept[k]) || frames[kept[k]].changed >= CHANGED;
  const steps: [number, number][] = []; // [first change, last change], kept numbers
  for (let k = 0; k < kept.length; k++) {
    if (!isChange(k)) continue;
    const s = steps.at(-1);
    if (s && !cutBefore.has(kept[k]) && (k - s[1]) / fps < STEP_GAP) s[1] = k;
    else steps.push([k, k]);
  }
  // each state from a step's last change to the next step's first is on screen at least `step`,
  // `section` before a cut and at the end: topped up, never added to (a script that already
  // waits gets nothing more)
  const stepFrames = Math.round(step * fps);
  const need = Math.round(section * fps);
  const holds: { at: number; frames: number }[] = [];
  let budget = Math.round(MAX_ADDED * fps);
  for (let s = 0; s + 1 < steps.length && budget > 0; s++) {
    const shown = steps[s + 1][0] - steps[s][1];
    const want = cutBefore.has(kept[steps[s + 1][0]]) ? need : stepFrames;
    if (shown < want) {
      const f = Math.min(want - shown, budget);
      holds.push({ at: steps[s + 1][0] - 1, frames: f });
      budget -= f;
    }
  }
  const end = Math.max(0, Math.min(need - (kept.length - steps.at(-1)![1]), budget));
  if (!drop.length && !holds.length && !end) return null;
  // the paced timeline's frames: a repeated frame changes nothing; a frame after a cut changed all
  const out: Frame[] = [];
  const push = (f: Frame, changed: number) => out.push({ ...f, t: out.length / fps, changed });
  let h = 0;
  kept.forEach((i, k) => {
    push(frames[i], k > 0 && cutBefore.has(i) ? Math.max(frames[i].changed, 0.5) : k === 0 ? 0 : frames[i].changed);
    if (h < holds.length && holds[h].at === k) {
      for (let r = 0; r < holds[h].frames; r++) push(frames[i], 0);
      h++;
    }
  });
  for (let r = 0; r < end; r++) push(frames[kept.at(-1)!], 0);
  const added = (out.length - n) / fps;
  return { drop, holds, end, frames: out, cut, added, from: n / fps };
}

// A sum ffmpeg's expressions can parse: a flat chain of a hundred terms is too deep for them
// (measured, ffmpeg 7–9: 90 parse, 100 don't), so groups of at most 32, nested.
function sum(terms: string[]): string {
  if (terms.length <= 32) return `(${terms.join("+") || "0"})`;
  const groups: string[] = [];
  for (let i = 0; i < terms.length; i += 32) groups.push(sum(terms.slice(i, i + 32)));
  return sum(groups);
}

// The plan as filters, after the trim (frame numbers count from the trim's first).
export function paceFilter(p: PacePlan, fps: number): string {
  const parts: string[] = [];
  if (p.drop.length) parts.push(`select='not${sum(p.drop.map(([a, b]) => `between(n,${a},${b})`))}'`);
  // (N: the frame's number among the kept; each hold shifts every later frame)
  parts.push(`setpts='(N+${sum(p.holds.map((x) => `gte(N,${x.at + 1})*${x.frames}`))})/(${fps}*TB)'`, `fps=${fps}`);
  if (p.end) parts.push(`tpad=stop_mode=clone:stop=${p.end}`);
  return parts.join(",") + ",";
}

export type Encoded = { ok: boolean; err: string; frames: Frame[]; plan: PacePlan | null };

// encodeFlow makes the finished MP4 from a raw capture and its frames: from the moment the
// screen first shows something to the last (the app closed at the end leaves an empty screen),
// paced unless asked for real time, encoded once for size.
export function encodeFlow(raw: string, out: string, frames: Frame[], fps: number, paced = true): Encoded {
  // (a frame shows the app when something is drawn, or when its background isn't the empty
  // screen's: a white page covering the grey root is the app, however little it shows yet)
  const shows = (f: Frame) => f.drawn >= DRAWN || (frames.length > 0 && Math.abs(f.mode - frames[0].mode) >= 4);
  const first = frames.findIndex(shows);
  let last = -1;
  for (let i = frames.length - 1; i >= 0; i--) if (shows(frames[i])) { last = i; break; }
  // (by frame number: a capture's timestamps can drift from index ÷ fps)
  const trimmed = first >= 0 && last - first >= fps / 2;
  const trim = trimmed ? `trim=start_frame=${first}:end_frame=${last + 1},setpts=PTS-STARTPTS,` : "";
  const kept = trimmed ? frames.slice(first, last + 1).map((f, i) => ({ ...f, t: i / fps })) : frames;
  // (the empty screen's shade: the capture's first frame, taken before the command starts, when
  // nothing is drawn on it, the shade the trim above goes by; else any frame with nothing drawn is empty)
  const empty = frames.length > 0 && frames[0].drawn < DRAWN ? frames[0].mode : undefined;
  let plan = paced ? pace(kept, fps, STEP_HOLD, SECTION_HOLD, empty) : null;
  if (plan && paceFilter(plan, fps).length > 100_000) plan = null; // (a screen flickering for minutes: an argument's at most 128 KB)
  const enc = run(
    "nice",
    ["-n", "10", "ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-i", raw, "-vf", `${trim}${plan ? paceFilter(plan, fps) : ""}format=yuv420p`,
      "-c:v", "libx264", "-preset", "veryfast", "-crf", "22", "-profile:v", "high", "-threads", "2",
      "-movflags", "+faststart", "-an", out],
    240_000,
  );
  return { ok: enc.code === 0, err: enc.err.trim().slice(-500), frames: plan ? plan.frames : kept, plan };
}

// What pacing did, for the agent (its timeline isn't the command's).
function paceNote(p: PacePlan): string {
  const what = [
    ...(p.holds.length || p.end ? [`the state after each step held at least ${STEP_HOLD} s, ${SECTION_HOLD} s before the next window and at the end`] : []),
    ...(p.cut ? [`${p.cut} empty ${p.cut === 1 ? "stretch" : "stretches"} between windows cut`] : []),
  ];
  return `Paced for viewing (${what.join(", ")}; ${p.from.toFixed(1)} s in real time). Pass pace: false for real time.`;
}

const kb = (n: number) => `${Math.max(1, Math.round(n / 1024))} KB`;
const mb = (n: number) => (n >= 1 << 20 ? `${(n / (1 << 20)).toFixed(1)} MB` : kb(n));
const shade = (avg: number) => (avg < 30 ? "black" : avg > 225 ? "white" : "grey");

// ---- recording ----

type Args = { command?: unknown; name?: unknown; size?: unknown; fps?: unknown; timeout_seconds?: unknown; show_pointer?: unknown; window_manager?: unknown; pace?: unknown; device?: unknown };
// (show_pointer false: leave the pointer out of the video; pace false: real time, nothing held or cut)

// Qt Test's delays for simulated events while recording, ms, unless the environment or the
// command sets any of them: each mouse event (a click is a press and a release) waits 300, so a
// click's result shows before the next; each key event 40, so typing runs ~12 letters a second
// (two events a letter: under STEP_GAP, a typed word stays one step, not a hold per letter).
// Qt 6 waits these before each event sent to a widget (keys) and each mouse event of a QML
// TestCase; to a QWindow (QTest::mouseClick(&view…) on a QQuickView) it only spaces the
// events' timestamps: a test like that pauses itself while SB_RECORDING is set.
// Only for a paced recording: real time (pace: false) is the flow at its own speed.
export function qtDelays(command: string, paced = true): Record<string, string> {
  if (!paced) return {};
  const set = (k: string) => !!process.env[k] || new RegExp(`\\b${k}=`).test(command);
  if (["QTEST_EVENT_DELAY", "QTEST_MOUSEEVENT_DELAY", "QTEST_KEYEVENT_DELAY"].some(set)) return {};
  return { QTEST_MOUSEEVENT_DELAY: "300", QTEST_KEYEVENT_DELAY: "40" };
}

// A display no X server holds: a lock left by a dead one (its pid gone) doesn't count.
function freeDisplay(from = 90): number {
  const held = (n: number) => {
    try {
      const pid = Number(fs.readFileSync(`/tmp/.X${n}-lock`, "utf8").trim());
      if (pid > 0) process.kill(pid, 0);
      return true;
    } catch (e: any) {
      if (e?.code === "ENOENT") return fs.existsSync(`/tmp/.X11-unix/X${n}`);
      if (e?.code === "ESRCH") {
        for (const f of [`/tmp/.X${n}-lock`, `/tmp/.X11-unix/X${n}`]) fs.rmSync(f, { force: true });
        return false;
      }
      return true;
    }
  };
  for (let n = from; n < 140; n++) if (!held(n)) return n;
  throw new Error("no free X display between :90 and :139");
}

async function until(test: () => boolean, ms: number): Promise<boolean> {
  const end = Date.now() + ms;
  while (Date.now() < end) {
    if (test()) return true;
    await sleep(50);
  }
  return test();
}

// Its whole process group, even once the leader has exited: `npm run dev & …; exit` leaves the
// server running in the group. (No such group: ESRCH, ignored.)
function stopProc(p: ChildProcess, sig: NodeJS.Signals = "SIGTERM") {
  if (!p.pid) return;
  try {
    process.kill(-p.pid, sig);
  } catch {
    if (!exited(p))
      try {
        p.kill(sig);
      } catch {}
  }
}

// Every group a recording started, killed when the runner exits (the MCP's stdin closed mid-record:
// the `finally` below never runs, and Xvfb, ffmpeg and the job would live on).
const live = new Set<number>();
process.on("exit", () => {
  for (const pid of live)
    try {
      process.kill(-pid, "SIGKILL");
    } catch {}
});
// (tracked until the recording's end, not the leader's exit: the group may outlive it)
function track<T extends ChildProcess>(p: T): T {
  if (p.pid) live.add(p.pid);
  return p;
}

// Xvfb stopped cleanly: its lock and socket removed, so the display number is free again.
async function stopX(x: ChildProcess, n: number) {
  stopProc(x, "SIGTERM");
  if (!(await until(() => exited(x), 2000))) stopProc(x, "SIGKILL");
  for (const f of [`/tmp/.X${n}-lock`, `/tmp/.X11-unix/X${n}`]) fs.rmSync(f, { force: true });
  if (x.pid) live.delete(x.pid);
}

const exited = (p: ChildProcess) => p.exitCode !== null || p.signalCode !== null;

// ---- web pages: the chat's browser's own frames ----

// A web page is filmed by the chat's browser itself (it has no screen here: browser-sidecar plan
// §3.5): a page browser.ts opens under switchboard_record tells the recorder its target over
// SB_RECORD_SOCK, and the recorder casts it on a DevTools session of its own, feeding the newest
// frame to ffmpeg at a constant rate (the last one repeated while nothing changes). Spike S4: 30 s
// at 25 fps, 750 frames, the largest gap between the browser's frames 56 ms. Screencast frames are
// CSS pixels, so a page at device scale above 1 is filmed by screenshots at a fixed rate instead
// (about 10 a second at scale 2, every gap under 160 ms: sharp, not smooth). The page newest opened
// is filmed; when it closes, the one before it, if one is still open. Every frame is fitted into
// the recording's size (never enlarged) on the screen's background.
type WebPage = { targetId: string; scale: number; sessionId?: string; off?: () => void };
const PIPE_AHEAD = 48 << 20; // (frames waiting for the encoder: a second or two of a large page's)

class WebSource {
  readonly raw: string;
  started = false;
  err = "";
  frames = 0; // (frames the browser gave)
  ff: ChildProcess | null = null;
  fferr = "";
  private cdp: CDP | null = null;
  private pages: WebPage[] = [];
  private current: WebPage | null = null;
  private latest: Buffer | null = null;
  private t0 = 0;
  private written = 0;
  private timer: ReturnType<typeof setInterval> | null = null;
  private starting: Promise<void> | null = null;
  private stopped = false;
  private w: number;
  private h: number;
  private fps: number;
  private maxSeconds: number;
  constructor(raw: string, w: number, h: number, fps: number, maxSeconds: number) {
    this.raw = raw;
    this.w = w;
    this.h = h;
    this.fps = fps;
    this.maxSeconds = maxSeconds;
  }

  /** A page to film (browser.ts's word): it is filmed from now on, until it closes. */
  async add(targetId: string, scale: number): Promise<void> {
    if (this.stopped) throw new Error("the recording has ended");
    if (!this.starting) this.starting = this.start();
    await this.starting;
    const p: WebPage = { targetId, scale };
    this.pages.push(p);
    await this.film(p);
  }

  /** The page closed: the one opened before it, if still open, is filmed again. */
  async remove(targetId: string) {
    const p = this.pages.find((x) => x.targetId === targetId);
    if (!p) return;
    this.pages = this.pages.filter((x) => x !== p);
    if (this.current === p) {
      this.current = null;
      await this.unfilm(p);
      const back = this.pages.at(-1);
      if (back && !this.stopped) await this.film(back).catch(() => {});
    } else await this.unfilm(p);
  }

  private async start() {
    this.cdp = await attachBrowser();
    const { w, h, fps } = this;
    // (shrunk to fit, never enlarged; centred on the screen's background)
    // (JPEG's full range made the video's limited one: a full-range H.264 reads as yuvj420p, which the apps may not play)
    const fit = `scale=w='if(gt(iw/ih,${w}/${h}),min(iw,${w}),-2)':h='if(gt(iw/ih,${w}/${h}),-2,min(ih,${h}))':out_range=tv,pad=${w}:${h}:(ow-iw)/2:(oh-ih)/2:color=0xf2f2f2,format=yuv420p`;
    const ff = spawn(
      "nice",
      ["-n", "10", "ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y",
        "-f", "image2pipe", "-framerate", String(fps), "-c:v", "mjpeg", "-i", "-",
        "-vf", fit, "-t", String(this.maxSeconds + 15), "-fs", String(MAX_BYTES + (8 << 20)),
        "-c:v", "libx264", "-preset", "ultrafast", "-crf", "17", "-pix_fmt", "yuv420p", "-color_range", "tv", "-threads", "2", "-g", String(fps * 2), "-r", String(fps), this.raw],
      { stdio: ["pipe", "ignore", "pipe"], detached: true },
    );
    track(ff);
    this.ff = ff;
    ff.stderr!.on("data", (d) => (this.fferr = (this.fferr + d).slice(-3000)));
    ff.stdin!.on("error", () => {}); // (ffmpeg gone: its exit says why)
    this.started = true;
    // the pacer: frame n goes out at t0 + n/fps, the newest one there is (a late tick catches up)
    this.timer = setInterval(() => this.pace(), Math.max(5, Math.floor(1000 / fps / 2)));
  }

  private pace() {
    if (!this.latest || !this.ff || exited(this.ff)) return;
    if (!this.t0) this.t0 = Date.now();
    const due = Math.floor(((Date.now() - this.t0) * this.fps) / 1000) + 1;
    // (an encoder that falls behind isn't fed faster than it reads: the frames it missed are
    // written when it has caught up, the newest one then, so the video keeps its length and
    // this process its memory)
    while (this.written < due && this.ff.stdin!.writableLength < PIPE_AHEAD) {
      this.ff.stdin!.write(this.latest);
      this.written++;
    }
  }

  private async film(p: WebPage) {
    const cdp = this.cdp!;
    if (this.current && this.current !== p) await this.unfilm(this.current);
    this.current = p;
    const { sessionId } = await cdp.send("Target.attachToTarget", { targetId: p.targetId, flatten: true });
    p.sessionId = sessionId;
    const s = cdp.session(sessionId);
    await s.send("Page.enable").catch(() => {});
    if (p.scale > 1) {
      // sharp: the page's own pixels, by screenshots as fast as they come
      let on = true;
      p.off = () => (on = false);
      void (async () => {
        while (on && this.current === p && !this.stopped) {
          // (a shot asked for as the page goes to another document is never answered, and one
          // between two documents fails: either way, try again)
          const r = await Promise.race([s.send("Page.captureScreenshot", { format: "jpeg", quality: 92, optimizeForSpeed: true }).catch(() => null), sleep(1500).then(() => null)]);
          if (!r) {
            if (this.cdp?.isClosed) break;
            await sleep(50);
            continue;
          }
          if (on && this.current === p) {
            this.latest = Buffer.from(r.data, "base64");
            this.frames++;
          }
        }
      })();
      return;
    }
    p.off = s.on((m, params) => {
      if (m !== "Page.screencastFrame") return;
      void s.send("Page.screencastFrameAck", { sessionId: params.sessionId }).catch(() => {});
      if (this.current !== p) return;
      this.latest = Buffer.from(params.data, "base64");
      this.frames++;
    });
    await s.send("Page.startScreencast", { format: "jpeg", quality: 90, maxWidth: this.w, maxHeight: this.h, everyNthFrame: 1 });
  }

  private async unfilm(p: WebPage) {
    p.off?.();
    p.off = undefined;
    if (!p.sessionId || !this.cdp) return;
    const s = this.cdp.session(p.sessionId);
    if (p.scale <= 1) await s.send("Page.stopScreencast").catch(() => {});
    await this.cdp.send("Target.detachFromTarget", { sessionId: p.sessionId }).catch(() => {});
    p.sessionId = undefined;
  }

  /** The recording's end: the last frame written, ffmpeg finishes its file. */
  async stop() {
    this.stopped = true;
    if (this.starting) await this.starting.catch(() => {});
    this.pace();
    if (this.timer) clearInterval(this.timer);
    for (const p of this.pages) p.off?.();
    this.cdp?.close();
    const ff = this.ff;
    if (!ff) return;
    ff.stdin!.end();
    if (!(await until(() => exited(ff), 15_000))) stopProc(ff, "SIGKILL");
    if (ff.pid) live.delete(ff.pid);
  }
}

// The recorder's door for browser.ts: "PAGE <target> <scale>\n", answered "OK\n" once the page is
// filmed (or "ERR <why>\n"); the connection's end is the page's.
function serveWeb(sock: string, web: WebSource): net.Server {
  const srv = net.createServer((c) => {
    let buf = "";
    let target = "";
    let gone = false;
    c.setEncoding("latin1");
    c.on("data", (d: string) => {
      if (target) return;
      buf += d;
      const nl = buf.indexOf("\n");
      if (nl < 0) {
        if (buf.length > 200) c.destroy();
        return;
      }
      const m = /^PAGE ([A-Za-z0-9]{8,64}) (\d+(?:\.\d+)?)$/.exec(buf.slice(0, nl));
      if (!m) return void c.destroy();
      target = m[1];
      web.add(target, Number(m[2])).then(
        // (a page that gave up waiting, or closed, before it was filmed: not filmed on)
        () => {
          if (!gone) return void c.write("OK\n");
          web.err ||= "a page stopped waiting for the recorder before it was filmed";
          void web.remove(target);
        },
        (e) => {
          web.err ||= String(e?.message ?? e);
          c.end(`ERR ${String(e?.message ?? e).replace(/\s+/g, " ")}\n`);
        },
      );
    });
    const end = () => {
      gone = true;
      if (target) void web.remove(target);
    };
    c.on("close", end);
    c.on("error", () => {});
  });
  srv.on("error", () => {});
  return listenUnix(srv, sock, () => {
    try {
      fs.chmodSync(sock, 0o600);
    } catch {}
  });
}

let busy = false;

export async function record(a: Args, isMail: () => Promise<boolean> = async () => false): Promise<Result> {
  const command = String(a.command ?? "").trim();
  if (!command)
    return { text: "command is required: the shell command that starts the app on the recorded screen and drives it (for a web app, a script using /sb/runner/browser.ts: the page it opens in the chat's browser is filmed). It runs with DISPLAY set; the recording ends when it ends.", isError: true };
  if (busy) return { text: "a recording is already running in this chat: wait for it to finish", isError: true };
  if (a.device === true || a.device === "true") return await recordDevice(a, command, isMail);
  const m = /^(\d{3,4})x(\d{3,4})$/.exec(String(a.size ?? "1280x800").trim());
  if (!m) return { text: `size must be WIDTHxHEIGHT, e.g. 1280x800 (got ${a.size})`, isError: true };
  const w = Math.min(2560, Math.max(320, Number(m[1]))) & ~1;
  const h = Math.min(2560, Math.max(320, Number(m[2]))) & ~1;
  const fps = Math.min(30, Math.max(10, Math.round(Number(a.fps ?? 25)) || 25));
  const timeout = Math.min(MAX_SECONDS, Math.max(5, Math.round(Number(a.timeout_seconds ?? 120)) || 120));
  const name = (String(a.name ?? "").trim().replace(/\.(mp4|mkv|webm)$/i, "").replace(/[^A-Za-z0-9._-]+/g, "-").replace(/^-+|-+$/g, "") || `flow-${new Date().toISOString().slice(11, 19).replace(/:/g, "")}`).slice(0, 60);
  const dir = path.join(WORK(), ".scratch", "recordings");
  fs.mkdirSync(dir, { recursive: true });
  const raw = path.join(dir, `.${name}.raw.mkv`);
  const out = path.join(dir, `${name}.mp4`);
  const log = path.join(dir, `${name}.log`);
  busy = true;
  // a web page opened by the command is filmed by the chat's browser (WebSource, above)
  const web = new WebSource(path.join(dir, `.${name}.web.mkv`), w, h, fps, timeout);
  const webSock = path.join(os.tmpdir(), `sb-record-${process.pid}-${crypto.randomBytes(4).toString("hex")}.sock`);
  const webSrv = serveWeb(webSock, web);
  let screenStopped = false;
  let xvfb: ChildProcess | null = null;
  let wm: ChildProcess | null = null;
  let ff: ChildProcess | null = null;
  let job: ChildProcess | null = null;
  let n = -1;
  try {
    // Another recording in this container (a consult agent's, alongside) can take the same free
    // display at the same moment: the one whose Xvfb doesn't hold the lock tries the next.
    const ours = (x: ChildProcess, k: number) => {
      try {
        return Number(fs.readFileSync(`/tmp/.X${k}-lock`, "utf8").trim()) === x.pid && fs.existsSync(`/tmp/.X11-unix/X${k}`);
      } catch {
        return false;
      }
    };
    for (let tries = 0, from = 90; ; tries++) {
      n = freeDisplay(from);
      // (GLX and Mesa's software OpenGL: Qt Quick, game engines and emulator windows draw here too)
      const x = track(spawn("Xvfb", [`:${n}`, "-screen", "0", `${w}x${h}x24`, "-nolisten", "tcp", "-noreset", "-dpi", "96", "+extension", "GLX", "+extension", "RANDR"], { stdio: "ignore", detached: true }));
      xvfb = x;
      if ((await until(() => ours(x, n) || exited(x), 5000)) && !exited(x) && ours(x, n)) break;
      stopProc(x, "SIGKILL");
      if (x.pid) live.delete(x.pid);
      xvfb = null;
      if (tries >= 4) return { text: "Xvfb didn't start (is it installed? `command -v Xvfb`)", isError: true };
      from = n + 1;
    }
    const disp = `:${n}`;
    // a plain background and an arrow (Xvfb's are black and an X), the pointer out of the way
    spawnSync("xsetroot", ["-display", disp, "-solid", "#f2f2f2", "-cursor_name", "left_ptr"], { timeout: 3000 });
    spawnSync("xdotool", ["mousemove", String(w - 60), String(h - 60)], { env: { ...process.env, DISPLAY: disp }, timeout: 3000 });
    // a window manager: it activates and focuses windows (a Qt app takes no keys without it) and
    // fills the screen with each app window, without a title bar
    if (a.window_manager !== false && fs.existsSync("/usr/bin/matchbox-window-manager"))
      wm = track(spawn("matchbox-window-manager", ["-display", disp, "-use_titlebar", "no", "-use_cursor", "yes"], { stdio: "ignore", detached: true }));
    // (-t and -fs: ffmpeg stops by itself even if nothing is left to stop it)
    ff = track(spawn(
      "nice",
      ["-n", "10", "ffmpeg", "-hide_banner", "-loglevel", "error", "-nostdin", "-y",
        "-f", "x11grab", "-draw_mouse", a.show_pointer === false ? "0" : "1", "-framerate", String(fps), "-video_size", `${w}x${h}`, "-i", `${disp}.0`,
        "-t", String(timeout + 15), "-fs", String(MAX_BYTES + (8 << 20)),
        "-c:v", "libx264", "-preset", "ultrafast", "-crf", "17", "-pix_fmt", "yuv420p", "-threads", "2", "-g", String(fps * 2), raw],
      { stdio: ["ignore", "ignore", "pipe"], detached: true },
    ));
    let fferr = "";
    ff.stderr!.on("data", (d) => (fferr = (fferr + d).slice(-3000)));
    // (the file is there once ffmpeg opened the screen; a still screen fills its 32 KB buffer slowly)
    if (!(await until(() => fs.existsSync(raw) || exited(ff!), 5000)) || (await sleep(400), exited(ff)))
      return { text: `ffmpeg couldn't record the screen: ${fferr.trim() || (exited(ff) ? `it stopped (${ff.exitCode ?? ff.signalCode})` : "it wrote nothing in 5 s")}`, isError: true };
    await sleep(300); // (a few frames of the empty screen before the app: the video starts calm)
    const logFd = fs.openSync(log, "w");
    const started = Date.now();
    job = track(spawn("bash", ["-c", command], {
      cwd: WORK(),
      stdio: ["ignore", logFd, logFd],
      detached: true,
      // on this screen, whatever the project's environment says (offscreen Qt, Wayland)
      env: {
        ...process.env, DISPLAY: disp, SB_RECORD_SIZE: `${w}x${h}`, SB_RECORDING: "1",
        QT_QPA_PLATFORM: "xcb", GDK_BACKEND: "x11", SDL_VIDEODRIVER: "x11", ELECTRON_OZONE_PLATFORM_HINT: "x11", WAYLAND_DISPLAY: "",
        ...qtDelays(command, a.pace !== false),
        ...(a.pace === false ? { SB_RECORD_PACE: "0" } : {}), // (browser.ts: no pacing pauses either)
        SB_RECORD_SOCK: webSock, // (browser.ts: the page it opens is filmed)
        ...(a.show_pointer === false ? { SB_RECORD_POINTER: "0" } : {}),
      },
    }));
    fs.closeSync(logFd);
    let why = "";
    const done = new Promise<void>((r) => job!.once("exit", () => r()));
    const deadline = started + timeout * 1000;
    let mailCheck = 0;
    while (!exited(job)) {
      await Promise.race([done, sleep(500)]);
      if (exited(job)) break;
      // a web page is filmed by the browser: the screen's recording stops (one or the other)
      if (web.started && !screenStopped) {
        screenStopped = true;
        stopProc(ff, "SIGINT");
      }
      const enc = web.started ? web.ff : ff;
      const out_ = web.started ? web.raw : raw;
      if (Date.now() > deadline) {
        why = `stopped after ${timeout} s (timeout_seconds): the command was still running. A server the app needs belongs in the background before you record; the command should end when the flow is done`;
        break;
      }
      if (fs.existsSync(out_) && fs.statSync(out_).size > MAX_BYTES) {
        why = "stopped: the recording reached 45 MB. Record a shorter flow, or a smaller size";
        break;
      }
      if (++mailCheck % 10 === 0 && (await isMail().catch(() => false))) {
        why = "stopped: a message arrived for you (it's below). The recording so far is kept";
        break;
      }
      if (enc && exited(enc)) {
        why = `ffmpeg stopped recording: ${(web.started ? web.fferr : fferr).trim() || "no reason given"}`;
        break;
      }
    }
    const code = job.exitCode;
    const secs = ((Date.now() - started) / 1000).toFixed(1);
    stopProc(job);
    await sleep(700); // (the last state stays on screen a moment: the video doesn't end mid-change)
    // stop: SIGINT lets ffmpeg finish its file; Matroska stays readable even if it doesn't
    stopProc(ff, "SIGINT");
    if (!(await until(() => exited(ff!), 8000))) stopProc(ff, "SIGKILL");
    stopProc(job, "SIGKILL");
    if (wm) stopProc(wm, "SIGKILL");
    await stopX(xvfb, n);
    xvfb = null;
    await web.stop();
    const tail = fs.existsSync(log) ? fs.readFileSync(log, "utf8").trim().split("\n").slice(-25).join("\n") : "";
    // what the browser couldn't do, in the tool's own words (the script's error is in its output)
    const noWeb = /no browser on this machine/.test(tail)
      ? " Web recordings need the chat's browser, which this chat doesn't have: apps that open a window can still be recorded; for a web page, say you couldn't record it, and why."
      : web.err
        ? ` The chat's browser couldn't film the page: ${web.err}.`
        : "";
    const filmed = web.started ? web.raw : raw;
    if (web.started) fs.rmSync(raw, { force: true });
    if (!fs.existsSync(filmed) || fs.statSync(filmed).size === 0)
      return { text: `Nothing was recorded. ${why || `The command ended (exit ${code}) after ${secs} s.`}${noWeb}${tail ? `\nIts output (${log}):\n${tail}` : ""}`, isError: true };
    const res = await finish({ raw: filmed, out, dir, name, fps, paced: a.pace !== false, code, secs, why, tail, log, w, h, coords: web.started ? "the page as filmed, fitted into the video: a page of the recording's size at scale 1 is in its own CSS pixels, for page.click({x, y})" : "the screen's own coordinates" });
    return noWeb ? { ...res, text: res.text + "\n" + noWeb.trim() } : res;
  } catch (e: any) {
    return { text: `record failed: ${e?.message ?? e}`, isError: true };
  } finally {
    for (const p of [job, ff, wm]) if (p) stopProc(p, "SIGKILL");
    if (xvfb) await stopX(xvfb, n);
    for (const p of [job, ff, wm, xvfb]) if (p?.pid) live.delete(p.pid);
    await web.stop().catch(() => {});
    webSrv.close();
    fs.rmSync(webSock, { force: true });
    fs.rmSync(web.raw, { force: true });
    busy = false;
  }
}

// ---- the Android device's screen ----

// screenrecord stops by itself at 180 s: longer flows are recorded in parts (tests set it shorter)
const DEVICE_PART_SECONDS = Math.min(170, Math.max(2, Number(process.env.SB_RECORD_DEVICE_PART_S) || 170));
const DEVICE_BITRATE = 4_000_000;

// recordDevice records the chat's Android device (switchboard_device_start) while the command
// drives it (adb shell input, an instrumentation test…): `adb shell screenrecord` on the
// device, pulled when the command ends, then the same MP4, pacing and look as a screen's.
async function recordDevice(a: Args, command: string, isMail: () => Promise<boolean>): Promise<Result> {
  // (a fresh adb server shows the device offline, or not at all, for a moment)
  let st = run("adb", ["get-state"], 15_000);
  for (let i = 0; i < 16 && (st.code !== 0 || st.out.trim() !== "device"); i++) {
    await sleep(500);
    st = run("adb", ["get-state"], 15_000);
  }
  if (st.code !== 0 || st.out.trim() !== "device")
    return { text: `your Android device isn't running (adb get-state: ${(st.out + st.err).trim() || st.code}). Start it with switchboard_device_start, then record.`, isError: true };
  const timeout = Math.min(MAX_SECONDS, Math.max(5, Math.round(Number(a.timeout_seconds ?? 120)) || 120));
  const name = (String(a.name ?? "").trim().replace(/\.(mp4|mkv|webm)$/i, "").replace(/[^A-Za-z0-9._-]+/g, "-").replace(/^-+|-+$/g, "") || `device-${new Date().toISOString().slice(11, 19).replace(/:/g, "")}`).slice(0, 60);
  const dir = path.join(WORK(), ".scratch", "recordings");
  fs.mkdirSync(dir, { recursive: true });
  const raw = path.join(dir, `.${name}.raw.mp4`);
  const out = path.join(dir, `${name}.mp4`);
  const log = path.join(dir, `${name}.log`);
  const stem = `/sdcard/sb-record-${process.pid}-${Date.now()}`;
  const parts: string[] = []; // (the device's files: screenrecord stops at 180 s, so a longer flow is recorded in parts and joined)
  const local: string[] = [];
  busy = true;
  let rec: ChildProcess | null = null;
  let job: ChildProcess | null = null;
  let recErr = "";
  const startPart = async (): Promise<string> => {
    const f = `${stem}-${parts.length}.mp4`;
    parts.push(f);
    recErr = "";
    const p = track(spawn("adb", ["shell", "screenrecord", "--bit-rate", String(DEVICE_BITRATE), "--time-limit", String(DEVICE_PART_SECONDS), f], { stdio: ["ignore", "ignore", "pipe"], detached: true }));
    p.stderr!.on("data", (d) => (recErr = (recErr + d).slice(-2000)));
    rec = p;
    // (it records once the device's encoder is up: the file appears)
    const up = await until(() => exited(p) || run("adb", ["shell", "ls", f], 5000).code === 0, 6000);
    if (!up || exited(p)) return recErr.trim() || (exited(p) ? `screenrecord stopped (${p.exitCode ?? p.signalCode})` : "screenrecord wrote nothing in 6 s");
    return "";
  };
  const remoteSize = () => {
    const r = run("adb", ["shell", "stat", "-c", "%s", parts[parts.length - 1]], 5000);
    return r.code === 0 ? Number(r.out.trim()) || 0 : 0;
  };
  try {
    const err = await startPart();
    if (err) return { text: `the device's screen couldn't be recorded: ${err}`, isError: true };
    await sleep(300);
    const logFd = fs.openSync(log, "w");
    const started = Date.now();
    job = track(spawn("bash", ["-c", command], { cwd: WORK(), stdio: ["ignore", logFd, logFd], detached: true, env: { ...process.env, SB_RECORDING: "1", ...(a.pace === false ? { SB_RECORD_PACE: "0" } : {}) } }));
    fs.closeSync(logFd);
    let why = "";
    let done_ = 0; // (bytes of the finished parts)
    const done = new Promise<void>((r) => job!.once("exit", () => r()));
    const deadline = started + timeout * 1000;
    let tick = 0;
    while (!exited(job)) {
      await Promise.race([done, sleep(500)]);
      if (exited(job)) break;
      tick++;
      if (Date.now() > deadline) {
        why = `stopped after ${timeout} s (timeout_seconds): the command was still running`;
        break;
      }
      if (tick % 10 === 0 && (await isMail().catch(() => false))) {
        why = "stopped: a message arrived for you (it's below). The recording so far is kept";
        break;
      }
      if (tick % 6 === 0 && done_ + remoteSize() > MAX_BYTES) {
        why = "stopped: the recording reached 45 MB. Record a shorter flow";
        break;
      }
      if (exited(rec!)) {
        // a part ended at screenrecord's limit: the next one goes on
        done_ += remoteSize();
        const e = await startPart();
        if (e) {
          parts.pop();
          why = `the device stopped recording: ${e}`;
          break;
        }
      }
    }
    const code = job.exitCode;
    const secs = ((Date.now() - started) / 1000).toFixed(1);
    stopProc(job);
    await sleep(700); // (the last state stays a moment)
    // SIGINT: screenrecord finishes its file (an MP4 needs its index)
    run("adb", ["shell", "pkill", "-INT", "screenrecord"], 10_000);
    if (!(await until(() => exited(rec!), 10_000))) stopProc(rec!, "SIGKILL");
    stopProc(job, "SIGKILL");
    let pullErr = "";
    for (const [i, f] of parts.entries()) {
      const l = path.join(dir, `.${name}.part${i}.mp4`);
      const r = run("adb", ["pull", f, l], 60_000);
      if (r.code === 0 && fs.existsSync(l) && fs.statSync(l).size > 0) local.push(l);
      else pullErr = (r.err || r.out).trim() || "no file";
    }
    const tail = fs.existsSync(log) ? fs.readFileSync(log, "utf8").trim().split("\n").slice(-25).join("\n") : "";
    if (!local.length)
      return { text: `Nothing was recorded on the device (${pullErr || "no file"}). ${why || `The command ended (exit ${code}) after ${secs} s.`}${tail ? `\nIts output (${log}):\n${tail}` : ""}`, isError: true };
    if (local.length === 1) fs.renameSync(local[0], raw);
    else {
      // joined without encoding again (the same encoder and size each time)
      const list = path.join(dir, `.${name}.parts.txt`);
      fs.writeFileSync(list, local.map((l) => `file '${l.replace(/'/g, "'\\''")}'`).join("\n") + "\n");
      const j = run("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-f", "concat", "-safe", "0", "-i", list, "-c", "copy", raw], 120_000);
      fs.rmSync(list, { force: true });
      if (j.code !== 0) return { text: `couldn't join the device's recording parts: ${j.err.trim()}`, isError: true };
    }
    const p = probe(raw);
    if (!p) return { text: `the device's recording can't be read (${raw})`, isError: true };
    return await finish({ raw, out, dir, name, fps: 25, paced: a.pace !== false, code, secs, why, tail, log, w: p.width, h: p.height, coords: "the device's own pixels, for adb shell input" });
  } catch (e: any) {
    return { text: `record failed: ${e?.message ?? e}`, isError: true };
  } finally {
    for (const p of [job, rec] as (ChildProcess | null)[]) if (p) stopProc(p, "SIGKILL");
    for (const p of [job, rec] as (ChildProcess | null)[]) if (p?.pid) live.delete(p.pid);
    if (parts.length) run("adb", ["shell", "rm", "-f", ...parts], 10_000);
    for (const l of local) fs.rmSync(l, { force: true });
    busy = false;
  }
}

type Finish = { raw: string; out: string; dir: string; name: string; fps: number; paced: boolean; code: number | null; secs: string; why: string; tail: string; log: string; w: number; h: number; coords: string };

// finish makes the MP4 of a raw recording (the screen's or the device's), looks at it and words
// the answer.
async function finish(f: Finish): Promise<Result> {
  const { raw, out, dir, name, fps, code, secs, why, tail, log, w, h } = f;
  // the finished MP4: trimmed to the app, paced (unless real time was asked for), encoded once
  const frames = await activity(raw, fps);
  const enc = encodeFlow(raw, out, frames, fps, f.paced);
  if (!enc.ok) return { text: `couldn't encode the MP4: ${enc.err}`, isError: true };
  fs.rmSync(raw, { force: true });
  // the last frame at full size: where things are on screen (coordinates for xdotool), the end state
  const lastPng = path.join(dir, `${name}.last.png`);
  const lastOk = run("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-sseof", "-0.2", "-i", out, "-frames:v", "1", "-update", "1", lastPng]).code === 0;
  // (this pass's frames, trimmed and paced: the look doesn't decode the video again)
  const look = await lookAt(out, path.join(dir, ".look"), enc.frames.length ? enc.frames : undefined);
  if (look.ok && look.image) seen.add(sha(out)); // (shown, and fine: attach sends it at once)
  const failed = code !== 0 && code !== null;
  const lines = [
    `Recorded ${out} (${look.facts}; the command ran ${secs} s${failed ? `, exit ${code}` : ""}).` +
      (lastOk ? ` Its last frame at full size (${w}×${h}, ${f.coords}): ${lastPng}.` : ""),
    ...(enc.plan ? [paceNote(enc.plan)] : []),
    ...(why ? [`Recording ${why}.`] : []),
    ...(failed ? [`Your command failed (exit ${code}): the video may show the failure, not the flow. Its output (${log}):\n${tail}`] : []),
    ...(!failed && /Page errors \(/.test(tail) ? [`The page logged errors while recording (${log}):\n${tail.slice(tail.indexOf("Page errors ("))}`] : []),
    ...look.problems.map((p) => `Problem: ${p}.`),
    ...look.notes,
  ];
  if (look.image)
    lines.push(
      "The picture below is a sheet of frames from this video (its time in each corner): the start, each change and the end. " +
        "Look at every frame: does it show the whole flow the user asked about, start to end, each step readable, with nothing broken " +
        "(a blank or error page, cut-off or overlapping layout, the wrong state, a stuck spinner)? If not, fix the script or the app and record again. " +
        "If it does, attach the video (switchboard_attach) with a caption of the steps it shows.",
    );
  return { text: lines.join("\n"), isError: !look.ok || failed, image: look.image };
}

// ---- the look before attach ----

// Pictures and videos the agent has seen in this session (by content): attach sends those at once.
const seen = new Set<string>();
// Pictures and videos refused once for a problem that may be intended (tiny, plain, an unusual
// codec): attached again, they go.
const warned = new Set<string>();

/** The agent has seen this file (shown to it by the tool that made it): attach sends it at once. */
export function markSeen(file: string) {
  seen.add(sha(file));
}

export function sha(file: string): string {
  return crypto.createHash("sha256").update(fs.readFileSync(file)).digest("hex");
}

const MEDIA = /\.(png|jpe?g|webp|gif|bmp|mp4|webm|mov|mkv)$/i;

// The chat's model sees pictures (its OpenCode config gives it image input).
export function modelSees(): boolean {
  try {
    const home = process.env.HOME || "/home/sb";
    const cfg = JSON.parse(fs.readFileSync(path.join(home, ".config/opencode/opencode.json"), "utf8"));
    const name = String(cfg.model ?? "").split("/").slice(1).join("/");
    const m = cfg.provider?.sb?.models?.[name];
    return Array.isArray(m?.modalities?.input) && m.modalities.input.includes("image");
  } catch {
    return false;
  }
}

// beforeAttach: null to send the file; otherwise the answer instead of sending (a refusal for a
// broken picture or video, or the look at one the agent hasn't seen yet). reencoded: the caller
// makes a video in a codec browsers don't play into one they do (upload_media), so that's no problem.
export async function beforeAttach(real: string, sees = modelSees(), reencoded = false): Promise<Result | null> {
  if (!MEDIA.test(real)) return null;
  const id = sha(real);
  if (seen.has(id)) return null;
  let look: Look;
  try {
    look = await lookAt(real, path.join(WORK(), ".scratch", "recordings", ".look"));
  } catch {
    return null; // (no ffmpeg in this image, say: the file goes as it is)
  }
  if (reencoded && !look.hard) {
    look.problems = look.problems.filter((p) => !NOT_PLAYED.test(p));
    look.ok = look.problems.length === 0;
  }
  if (!look.probe && !run("ffprobe", ["-version"]).out) return null; // (the same, found by the probe)
  const isVideo = look.probe?.kind === "video";
  const said = look.problems.map((p) => p[0].toUpperCase() + p.slice(1) + ".").join(" ");
  if (look.hard)
    return { text: `Not sent: ${path.basename(real)} is broken (${look.facts || "unreadable"}). ${said} Fix it and make it again, then attach the new one.`, isError: true };
  if (!look.ok && !warned.has(id)) {
    warned.add(id);
    return {
      text: `Not sent: ${path.basename(real)} (${look.facts}) looks wrong. ${said} Fix it and make it again, then attach the new one. ` +
        `If it really is what you mean to send (an icon, a plain picture), attach it again: then it's sent.`,
      isError: true,
      image: sees ? look.image : undefined,
    };
  }
  if (!look.ok) return null; // (refused once, attached again on purpose)
  if (!sees) return null; // (it can't look: the checks above are all it gets)
  seen.add(id);
  return {
    text:
      `Not sent yet: look first. ${isVideo ? "Below are frames from" : "Below is"} ${path.basename(real)} (${look.facts}), as the user would see it. ${look.notes.join(" ")}\n` +
      `Check it: does it show ${isVideo ? "the whole flow, each step readable" : "the change"} the user asked about, with nothing broken (a blank or error page, ` +
      `cut-off or overlapping layout, missing icons or fonts, the wrong state)? If it does, call attach again with the same path: then it's sent. ` +
      `If not, fix it and make a new one${isVideo ? " (switchboard_record)" : ""}.`,
    isError: false,
    image: look.image,
  };
}
