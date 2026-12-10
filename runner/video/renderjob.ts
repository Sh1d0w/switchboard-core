// switchboard_video: the render (run by the worker, in the background). Parts whose inputs
// didn't change come from the cache; the sound is made in its own pass over the whole timeline;
// then the mux, the review copy (the same frames, smaller), the poster, the captions file, the
// checks and a sheet of eight frames.

import crypto from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { blackFrozen, captionCheck, formatCheck, glitchCheck, lengthCheck, loudCheck, opsCheck, reviewCheck, streams } from "./checks.ts";
import { fileCues, srt } from "./captions.ts";
import { ingestSource, ingestTodo } from "./ingest.ts";
import { editLabel, sheet, spread } from "./look.ts";
import { ffmpeg, mb, run, writeAtomic } from "./media.ts";
import { build, cameraOf } from "./overlays.ts";
import { duration, place, timelineOf, toEdit, type Check, type Project, type RenderInfo } from "./project.ts";
import { compilePart, encArgs, encFor, paths, planParts, renderPart, reviewEnc, timescale, type Enc, type Preset } from "./render.ts";
import { fpsArg } from "./ingest.ts";
import { assemble, finish, loudness, mixVoices, musicBed, RATE } from "./sound.ts";
import { phrasesOf } from "./transcript.ts";

export type Progress = (stage: string, done: number, total: number) => void;

const hashOf = (x: unknown) => crypto.createHash("sha1").update(JSON.stringify(x)).digest("hex").slice(0, 12);

/** Runs up to n of the tasks at a time. */
async function pool<T>(items: T[], n: number, fn: (x: T, i: number) => Promise<void>) {
  let next = 0;
  let failed = false; // (after one fails no other starts)
  const workers = Array.from({ length: Math.min(n, items.length) }, async () => {
    while (next < items.length && !failed) {
      const i = next++;
      try {
        await fn(items[i], i);
      } catch (e) {
        failed = true;
        throw e;
      }
    }
  });
  await Promise.all(workers);
}

/** Makes every source edit-ready that isn't yet (the copies ingest makes). */
export async function ingestAll(p: Project, progress: Progress, onErr?: (s: string) => void) {
  const todo = p.sources.filter((s) => ingestTodo(p, s).length);
  let k = 0;
  for (const s of todo) {
    await ingestSource(p, s, (what) => progress(`Getting ${s.id} ready: ${what}`, k, todo.length), onErr);
    k++;
  }
}

/** The chapters the video carries (the chapters op, C4; none otherwise). */
export function chaptersOf(p: Project, pl = place(p)): { t: number; title: string }[] {
  const o = p.ops.find((x) => x.op === "chapters");
  if (!o?.list) return [];
  const out: { t: number; title: string }[] = [];
  for (const x of o.list) {
    const t = x.from ? toEdit(pl, x.from) : typeof x.t === "number" ? x.t : null;
    if (t !== null && !out.some((y) => Math.abs(y.t - t) < 0.5)) out.push({ t: Math.round(t * 1000) / 1000, title: x.title });
  }
  out.sort((a, b) => a.t - b.t);
  if (out.length && out[0].t > 0) out[0].t = 0; // (the first starts the video)
  return out;
}

/** Times where someone speaks in the edit (for the music's ducking). */
function speechSpans(p: Project, pl: ReturnType<typeof place>): [number, number][] {
  const out: [number, number][] = [];
  for (const ph of phrasesOf(p)) {
    for (const s of pl) {
      if (s.src !== ph.src || s.hold) continue;
      const a = Math.max(ph.s, s.a);
      const b = Math.min(ph.e, s.b);
      if (b > a) out.push([s.t0 + (a - s.a) / (s.rate || 1), s.t0 + (b - s.a) / (s.rate || 1)]);
    }
  }
  return out;
}

export async function render(p: Project, preset: Preset, maxMb: number | null, progress: Progress): Promise<RenderInfo> {
  const t0 = Date.now();
  const log: string[] = [];
  const onErr = (s: string) => void log.push(s);
  await ingestAll(p, progress, onErr);
  const pl = place(p);
  const total = duration(pl);
  if (total <= 0) throw new Error("the timeline is empty");
  const frames = Math.round(total * p.fps);
  const e = encFor(p, preset, maxMb, total);
  const re = reviewEnc(e, total);
  const P = paths(p);
  for (const d of [P.parts, P.rparts, P.out, P.tmp]) fs.mkdirSync(d, { recursive: true });
  const g = build(p, pl, e.W, e.H);
  const parts = planParts(p, pl);
  const encKey = hashOf({ e, a: encArgs(e) });
  const rKey = hashOf({ re, a: encArgs(re, re.gop) });
  const compiled = parts.map((part) => compilePart(p, part, g, e.W, e.H, false, path.join(P.tmp, "graphics.ass")));
  const files = compiled.map((c) => path.join(P.parts, `${c.key}-${encKey}.mp4`));
  const rfiles = compiled.map((c) => path.join(P.rparts, `${c.key}-${rKey}.mp4`));
  const units = parts.length * 2 + 4;
  let done = 0;
  const cached = files.filter((f) => fs.existsSync(f)).length;
  progress(`Rendering ${parts.length} part${parts.length > 1 ? "s" : ""}${cached ? ` (${cached} unchanged)` : ""}`, done, units);
  await pool(compiled, 2, async (c, i) => {
    await renderPart(c, e, files[i], P.tmp, onErr);
    done++;
    progress(`Rendering the picture: part ${Math.min(done, parts.length)} of ${parts.length}`, done, units);
    // its review copy: the same frames at the review size
    if (!fs.existsSync(rfiles[i])) {
      const tmp = `${rfiles[i]}.${process.pid}.part.mp4`;
      try {
        await ffmpeg(["-i", files[i], "-vf", `scale=${re.W}:${re.H}:flags=bicubic`, ...encArgs(re, re.gop), "-fps_mode", "cfr", "-r", fpsArg(p.fps), "-video_track_timescale", String(timescale(p.fps)), tmp], "making the review copy", { onErr });
        fs.renameSync(tmp, rfiles[i]);
      } finally {
        fs.rmSync(tmp, { force: true });
      }
    }
    done++;
  });
  // the sound, in its own pass
  progress("Making the sound", done, units);
  const raw = path.join(P.tmp, "sound-raw.wav");
  const wav = path.join(P.tmp, "sound.wav");
  const samples = Math.round((frames / p.fps) * RATE);
  await assemble(p, pl, raw, P.tmp, undefined, onErr);
  await mixVoices(p, pl, raw, P.tmp, onErr);
  const spans = speechSpans(p, pl);
  const speechI = p.ops.some((o) => o.op === "music") && spans.length ? await loudness(raw).then((x) => x.I).catch(() => undefined) : undefined;
  const music = await musicBed(p, pl, path.join(P.tmp, "music.wav"), spans, onErr, speechI);
  const hasSound = p.sources.some((s) => s.audio) || !!music;
  await finish(p, raw, wav, samples, music, onErr);
  fs.rmSync(raw, { force: true });
  if (music) fs.rmSync(music, { force: true });
  done++;
  // join the parts, mux with the sound and the chapters
  progress("Putting it together", done, units);
  const name = p.name;
  const out = path.join(P.out, `${name}.mp4`);
  const review = path.join(P.out, `${name}.review.mp4`);
  const chapters = chaptersOf(p);
  const meta = path.join(P.tmp, "chapters.txt");
  if (chapters.length) {
    const lines = [";FFMETADATA1"];
    chapters.forEach((c, i) => {
      const end = i + 1 < chapters.length ? chapters[i + 1].t : total;
      lines.push("[CHAPTER]", "TIMEBASE=1/1000", `START=${Math.round(c.t * 1000)}`, `END=${Math.round(end * 1000)}`, `title=${c.title.replace(/[=;#\\\n]/g, " ")}`);
    });
    fs.writeFileSync(meta, lines.join("\n") + "\n");
  }
  const join = async (list: string[], audioK: number, dest: string) => {
    const lf = path.join(P.tmp, `concat-${process.pid}.txt`);
    fs.writeFileSync(lf, list.map((f) => `file '${f.replace(/'/g, "'\\''")}'`).join("\n") + "\n");
    const tmp = `${dest}.${process.pid}.part.mp4`;
    try {
      await ffmpeg(["-f", "concat", "-safe", "0", "-i", lf, "-i", wav, ...(chapters.length ? ["-i", meta, "-map_metadata", "2", "-map_chapters", "2"] : []), "-map", "0:v", "-map", "1:a", "-c:v", "copy", "-c:a", "aac", "-b:a", `${audioK}k`, "-ar", String(RATE), "-ac", "2", "-movflags", "+faststart", "-metadata", `title=${p.title}`, tmp], "joining the parts", { onErr });
      fs.renameSync(tmp, dest);
    } finally {
      fs.rmSync(tmp, { force: true });
      fs.rmSync(lf, { force: true });
    }
  };
  await join(files, e.audioK, out);
  done++;
  await join(rfiles, re.audioK, review);
  done++;
  // the poster: the first frame after the title that isn't black, 1280 wide
  const poster = path.join(P.out, `${name}.poster.jpg`);
  const posterAt = await posterTime(p, pl, review);
  const pw = e.W >= e.H ? 1280 : Math.round((1280 * e.W) / e.H / 2) * 2;
  await ffmpeg(["-ss", String(posterAt), "-i", out, "-frames:v", "1", "-vf", `scale=${pw}:-2`, "-q:v", "3", poster], "making the poster", { onErr });
  // the captions file
  let captions: string | undefined;
  if (p.captions.mode === "file" || p.captions.mode === "both") {
    captions = path.join(P.out, `${name}.srt`);
    writeAtomic(captions, srt(fileCues(p, pl)));
  }
  progress("Checking it", done, units);
  const checks: Check[] = [];
  const fmt = await formatCheck(out, p.fps);
  checks.push(fmt.check);
  checks.push(lengthCheck(fmt.s, p.fps, frames));
  checks.push(reviewCheck(fmt.s, await streams(review)));
  const speech = p.sources.some((s) => s.audio && s.kind === "video");
  if (hasSound) checks.push(await loudCheck(out, p.audio.loudness ?? -14, speech));
  checks.push(...(await blackFrozen(p, review)));
  checks.push(await glitchCheck(p, review));
  checks.push(opsCheck(p));
  const cc = captionCheck(p);
  if (cc) checks.push(cc);
  // no clipped words: the render heard again (when the sources were transcribed)
  if (hasSound && p.sources.some((s) => s.speech === "done")) {
    progress("Listening to it", done, units);
    const sp = await import("./speech.ts");
    const lb = await sp.listenBack(p, pl, out, P.tmp);
    if (lb) checks.push(lb);
  }
  done++;
  // eight frames of the result, from the review copy
  const sheetFile = path.join(P.out, `${name}.sheet.png`);
  const times = spread(0, total, 8);
  const tiles = [];
  for (const [i, t] of times.entries()) {
    const f = path.join(P.tmp, `sheet-${i}.png`);
    await ffmpeg(["-ss", String(t), "-i", review, "-frames:v", "1", "-update", "1", f], "reading a frame");
    tiles.push({ png: f, label: editLabel(p, t) });
  }
  await sheet(tiles, sheetFile);
  for (const t of tiles) fs.rmSync(t.png, { force: true });
  fs.rmSync(wav, { force: true });
  prune(p, new Set([...files, ...rfiles]));
  const size = fs.statSync(out).size;
  const info: RenderInfo = {
    rev: p.rev, file: out, review, poster, captions, preset, duration: frames / p.fps, frames, size, checks, at: Date.now(), posterAt,
    W: e.W, H: e.H, fps: p.fps, chapters, timeline: JSON.stringify({ ...timelineOf(p), camera: cameraOf(p, place(p)) }), // (camera: the window's path as rendered, for the notes' marks)
  };
  (info as any).secs = Math.round((Date.now() - t0) / 100) / 10;
  (info as any).sheet = sheetFile;
  (info as any).cachedParts = cached;
  (info as any).parts = parts.length;
  (info as any).reviewSize = fs.statSync(review).size;
  info.reviewW = re.W;
  info.reviewH = re.H;
  void mb;
  return info;
}

/** The poster's time: the first frame after any opening card that isn't black. */
async function posterTime(p: Project, pl: ReturnType<typeof place>, review: string): Promise<number> {
  const total = duration(pl);
  const first = pl.find((s) => p.sources.find((x) => x.id === s.src)?.kind !== "card") ?? pl[0];
  const cands = [first.t0 + Math.min(0.5, (first.t1 - first.t0) / 2), ...spread(first.t0, total, 6)];
  for (const t of cands) {
    const r = await run("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "info", "-ss", String(t), "-i", review, "-frames:v", "1", "-vf", "signalstats,metadata=print:key=lavfi.signalstats.YAVG", "-f", "null", "-"]);
    const y = Number(/YAVG=([\d.]+)/.exec(r.err)?.[1] ?? 0);
    if (y > 28) return Math.round(t * 1000) / 1000;
  }
  return Math.round(cands[0] * 1000) / 1000;
}

/** Keeps the part caches under 3× the sources' size + 2 GB, oldest unused parts first. */
function prune(p: Project, used: Set<string>) {
  const P = paths(p);
  let srcBytes = 0;
  for (const s of p.sources) {
    try {
      srcBytes += fs.statSync(s.file).size;
    } catch {}
  }
  const cap = srcBytes * 3 + 2e9;
  const all: { f: string; size: number; t: number }[] = [];
  for (const d of [P.parts, P.rparts]) {
    for (const n of fs.readdirSync(d)) {
      const f = path.join(d, n);
      try {
        const st = fs.statSync(f);
        if (n.includes(".part.")) {
          if (Date.now() - st.mtimeMs > 3600e3) fs.rmSync(f, { force: true });
          continue;
        }
        all.push({ f, size: st.size, t: st.mtimeMs });
      } catch {}
    }
  }
  let sum = all.reduce((a, x) => a + x.size, 0);
  for (const x of all.filter((y) => !used.has(y.f)).sort((a, b) => a.t - b.t)) {
    if (sum <= cap) break;
    fs.rmSync(x.f, { force: true });
    sum -= x.size;
  }
}

export type { Enc };
