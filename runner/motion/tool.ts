// switchboard_motion: motion graphics videos, rendered in the container. A composition is a
// video.js (engine.js reads it: scenes, a theme, the music); this tool analyses the music, starts
// a composition from a template fitted to it, renders stills to look at, and renders the video
// frame by frame in the image's renderer (render.ts, two at a time), with the music, into an MP4.
//
// Rendering runs on in this process when the call returns before it's done: the next render call
// for the same video waits for it (it isn't started again).

import { spawn } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import os from "node:os";
import path from "node:path";
import { fileURLToPath, pathToFileURL } from "node:url";
import { analyze, summary, type Analysis } from "./audio.ts";
import { listenTCP } from "../listeners.ts";
import { clipKey, frameSize, musicGrid, timeOf, THEMES } from "./engine.js";

export type Result = { text: string; isError: boolean; image?: string };

const WORK = () => process.env.SB_WORK_DIR || "/work";
const HERE = path.dirname(fileURLToPath(import.meta.url));
const WAIT_SECONDS = 200; // (a call's wait, under the agent's 300 s timeout for a tool)
const MAX_SECONDS = 600; // a video's length
const AUDIO_EXT = /\.(mp3|wav|m4a|aac|ogg|oga|opus|flac|webm|mp4)$/i;

type Args = {
  action?: unknown;
  name?: unknown;
  file?: unknown;
  audio?: unknown;
  template?: unknown;
  size?: unknown;
  theme?: unknown;
  title?: unknown;
  lines?: unknown;
  times?: unknown;
  quality?: unknown;
};

const err = (text: string): Result => ({ text: `Error: ${text}`, isError: true });

export async function motion(a: Args, isMail: () => Promise<boolean> = async () => false): Promise<Result> {
  const action = String(a.action ?? "").trim();
  try {
    if (action === "analyze") return await doAnalyze(a);
    if (action === "new") return await doNew(a);
    if (action === "stills") return await doStills(a);
    if (action === "render") return await doRender(a, isMail);
    return err(`action must be analyze, new, stills or render (got "${action}")`);
  } catch (e: any) {
    return err(String(e?.message ?? e));
  }
}

// ---------------------------------------------------------------- paths

/** Where a path really is (symlinks followed; a file not made yet: its folder's real place). */
function realOf(f: string): string {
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

function inWork(p: string, base = WORK()): string {
  const w = WORK();
  const abs = path.isAbsolute(p) ? (p === "/work" || p.startsWith("/work/") ? path.join(w, p.slice(5)) : p) : path.resolve(base, p);
  const resolved = path.resolve(abs);
  if (!under(resolved, w) || !under(realOf(resolved), realOf(w))) throw new Error(`${p} isn't in your workspace (under /work)`);
  return resolved;
}

function compFile(a: Args): string {
  if (typeof a.file === "string" && a.file.trim()) {
    const f = inWork(a.file.trim());
    return f.endsWith(".js") || f.endsWith(".mjs") ? f : path.join(f, "video.js");
  }
  const name = String(a.name ?? "").trim();
  if (!/^[\w.-]{1,60}$/.test(name)) throw new Error("give the video a name (letters, digits, - and _; it's its folder: /work/.scratch/motion/<name>/) or the file of its composition");
  return path.join(WORK(), ".scratch", "motion", name, "video.js");
}

const shown = (f: string) => {
  const w = WORK();
  return f.startsWith(w + "/") ? "/work/" + f.slice(w.length + 1) : f;
};

function attachments(): string[] {
  const dir = path.join(WORK(), ".attachments");
  const out: string[] = [];
  try {
    for (const d of fs.readdirSync(dir)) for (const f of fs.readdirSync(path.join(dir, d))) if (AUDIO_EXT.test(f)) out.push(shown(path.join(dir, d, f)));
  } catch {}
  return out;
}

function findAudio(src: string, base: string): string {
  const f = inWork(src, base);
  if (fs.existsSync(f) && fs.statSync(f).isFile()) return f;
  const have = attachments();
  throw new Error(`no audio file at ${shown(f)}${have.length ? `. The user's audio files: ${have.join(", ")}` : ""}`);
}

// ---------------------------------------------------------------- music

type AudioSpec = { src: string; from?: number; to?: number; fadeIn?: number; fadeOut?: number; volume?: number };

function audioSpec(spec: any): AudioSpec | null {
  const a = spec?.audio ?? spec?.music;
  if (!a) return null;
  if (typeof a === "string") return { src: a };
  if (typeof a === "object" && typeof a.src === "string") return a;
  throw new Error('audio must be a path ("/work/…/song.mp3") or { src, from, to, fadeIn, fadeOut, volume }');
}

function run(cmd: string, args: string[], timeoutMs = 0): Promise<{ code: number; out: string; err: string }> {
  return new Promise((resolve) => {
    const p = spawn(cmd, args, { stdio: ["ignore", "pipe", "pipe"] });
    let out = "";
    let e = "";
    const timer = timeoutMs ? setTimeout(() => ((e += `\n(stopped after ${timeoutMs / 1000} s)`), p.kill("SIGKILL")), timeoutMs) : null;
    p.stdout!.on("data", (d) => (out += d));
    p.stderr!.on("data", (d) => (e += d));
    p.on("error", (x) => resolve({ code: -1, out, err: String(x) }));
    p.on("close", (code) => {
      if (timer) clearTimeout(timer);
      resolve({ code: code ?? -1, out, err: e });
    });
  });
}

// work made once though two calls ask for it at the same time (a cache file, a clip's frames)
const inFlight = new Map<string, Promise<unknown>>();
function once<T>(key: string, make: () => Promise<T>): Promise<T> {
  let p = inFlight.get(key) as Promise<T> | undefined;
  if (!p) {
    p = make().finally(() => inFlight.delete(key));
    inFlight.set(key, p);
  }
  return p;
}

/** The music, cut to the video (from, to) as a WAV, and its analysis; cached by the file and the cut. */
async function music(file: string, as: AudioSpec | null, cache: string): Promise<{ wav: string; json: string; analysis: Analysis } | null> {
  if (!as) return null;
  const src = findAudio(as.src, path.dirname(file));
  const st = fs.statSync(src);
  const key = crypto.createHash("sha1").update(`${src}:${st.size}:${st.mtimeMs}:${as.from ?? 0}:${as.to ?? ""}:2`).digest("hex").slice(0, 12);
  const wav = path.join(cache, `music-${key}.wav`);
  const json = path.join(cache, `music-${key}.json`);
  if (fs.existsSync(json) && fs.existsSync(wav)) return { wav, json, analysis: JSON.parse(fs.readFileSync(json, "utf8")) };
  return once(wav, async () => {
    fs.mkdirSync(cache, { recursive: true });
    // (an older cut of this video's music goes: one is kept)
    for (const f of fs.readdirSync(cache)) if (/^music-/.test(f) && !f.startsWith(`music-${key}.`) && cache !== sharedCache()) fs.rmSync(path.join(cache, f), { force: true });
    // (at most a video's length of it: a long mix isn't decoded whole)
    const cut = [...(as.from ? ["-ss", String(as.from)] : []), ...(as.to ? ["-to", String(as.to)] : []), "-t", String(MAX_SECONDS)];
    const part = `${wav}.${process.pid}.part.wav`;
    const r = await run("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", ...cut, "-i", src, "-vn", "-ac", "2", "-ar", "48000", "-c:a", "pcm_s16le", part]);
    if (r.code !== 0) {
      fs.rmSync(part, { force: true });
      throw new Error(`couldn't read the audio ${shown(src)}: ${r.err.trim().slice(-300)}`);
    }
    const analysis = await analyze(part);
    fs.renameSync(part, wav);
    fs.writeFileSync(json, JSON.stringify(analysis));
    return { wav, json, analysis };
  });
}

const sharedCache = () => path.join(WORK(), ".scratch", "motion", ".cache");

async function doAnalyze(a: Args): Promise<Result> {
  const src = String(a.audio ?? "").trim();
  if (!src) {
    const have = attachments();
    return err(`give the audio file's path (audio)${have.length ? `. The user's audio files: ${have.join(", ")}` : ""}`);
  }
  const f = findAudio(src, WORK());
  const m = await music(path.join(WORK(), "x"), { src: f }, sharedCache());
  return {
    text:
      `${shown(f)}:\n${summary(m!.analysis)}\n\n` +
      `In a composition, times can be music times: "bar 6" (its first beat), "beat 12", "drop", "section 3", "end", and sums: "drop - 1 beat", "bar 4 + 2 beats". ` +
      `The full analysis (beats, onsets, energy) is ${shown(m!.json)}.`,
    isError: false,
  };
}

// ---------------------------------------------------------------- the composition

// The composition's data (its size, music, clips), read in a Node of its own: its code is the
// agent's, so a loop or an exit in it can't take this process (and every tool) down, and a module
// it imports is read fresh each time, as the page reads it. Functions (a scene's update) aren't
// data: the page has them.
async function loadSpec(file: string): Promise<any> {
  if (!fs.existsSync(file)) throw new Error(`no composition at ${shown(file)}: start one with action "new"`);
  const code =
    `const m = await import(${JSON.stringify(pathToFileURL(file).href)});` +
    `process.stdout.write(JSON.stringify(m.default ?? null, (k, v) => (typeof v === "function" ? undefined : v)));`;
  const r = await run(process.execPath, ["--input-type=module", "-e", code], 20_000);
  if (r.code !== 0) {
    const lines = r.err.split("\n").map((l) => l.trim()).filter(Boolean);
    const where = lines.find((l) => l.startsWith("file://"))?.replace(/^file:\/\//, "") ?? "";
    const what = lines.find((l) => /^[A-Z]\w*(Error|Exception)\b|^Error\b|stopped after/.test(l)) ?? lines.slice(-1)[0] ?? "";
    throw new Error(`${shown(file)} doesn't load: ${what}${where ? ` (${shown(where)})` : ""}`);
  }
  let spec: any;
  try {
    spec = JSON.parse(r.out);
  } catch {
    spec = null;
  }
  if (!spec || typeof spec !== "object") throw new Error(`${shown(file)} must export default { size, audio, theme, scenes: [...] }`);
  return spec;
}

// ---------------------------------------------------------------- the server the pages load from

// (pages: the HTML it serves by name; page: its first one's URL)
type Served = { url: string; port: number; page: string; pages: Map<string, string>; close: () => void };

const MIME: Record<string, string> = {
  ".html": "text/html; charset=utf-8",
  ".js": "text/javascript; charset=utf-8",
  ".mjs": "text/javascript; charset=utf-8",
  ".json": "application/json",
  ".css": "text/css",
  ".png": "image/png",
  ".jpg": "image/jpeg",
  ".jpeg": "image/jpeg",
  ".webp": "image/webp",
  ".gif": "image/gif",
  ".svg": "image/svg+xml",
  ".mp3": "audio/mpeg",
  ".wav": "audio/wav",
  ".woff": "font/woff",
  ".woff2": "font/woff2",
  ".ttf": "font/ttf",
  ".otf": "font/otf",
};

// The server the render's pages load from, on 127.0.0.1. Only its own pages can read from it: a
// page it serves sets a cookie only those pages send (another page in the container, a site the
// agent is testing, gets nothing), and it serves the workspace, the engine and its own temp files.
function serve(html: string): Promise<Served> {
  const w = WORK();
  const token = crypto.randomBytes(16).toString("hex");
  const pages = new Map<string, string>();
  const page = `/__page-${crypto.randomBytes(6).toString("hex")}.html`;
  pages.set(page, html);
  const engineFiles = new Set(["engine.js"]);
  const server = http.createServer((req, res) => {
    try {
      const u = new URL(req.url ?? "/", "http://x");
      const p = decodeURIComponent(u.pathname);
      if (pages.has(p)) {
        res.writeHead(200, { "content-type": "text/html; charset=utf-8", "cache-control": "no-store", "set-cookie": `sbm=${token}; Path=/; HttpOnly; SameSite=Strict` });
        return res.end(pages.get(p));
      }
      if (!(req.headers.cookie ?? "").split(/;\s*/).includes(`sbm=${token}`)) {
        res.writeHead(403);
        return res.end();
      }
      let f = "";
      if (p.startsWith("/__motion/") && engineFiles.has(path.basename(p))) f = path.join(HERE, path.basename(p));
      else if (p === "/work" || p.startsWith("/work/")) f = path.join(w, p.slice(5));
      else if (p.startsWith(w + "/") || p.startsWith(os.tmpdir() + "/sb-motion-")) f = p;
      const real = f ? realOf(path.resolve(f)) : "";
      const ok = real && (under(real, realOf(w)) || real === realOf(path.join(HERE, "engine.js")) || real.startsWith(realOf(os.tmpdir()) + "/sb-motion-"));
      if (!ok || !fs.existsSync(real) || !fs.statSync(real).isFile()) {
        res.writeHead(404);
        return res.end("not found: " + p);
      }
      res.writeHead(200, { "content-type": MIME[path.extname(real).toLowerCase()] ?? "application/octet-stream", "cache-control": "no-store" });
      fs.createReadStream(real)
        .on("error", () => res.destroy())
        .pipe(res);
    } catch {
      // (a path that isn't one: %-encoding gone wrong)
      if (!res.headersSent) res.writeHead(400);
      res.end();
    }
  });
  // (Switchboard's own: the chat's browser is refused it, D9 (c), listeners.ts; the image's
  // renderer loads it, the one loopback port its offline launch lets it reach: render.ts)
  return listenTCP(server, "switchboard", 0, "127.0.0.1").then((port) => ({ url: `http://127.0.0.1:${port}`, port, page, pages, close: () => server.close() }));
}

// a file's URL path on the server (/work/…, each part %-encoded: a name with # or ? in it)
const urlOf = (f: string) => shown(f).split("/").map(encodeURIComponent).join("/");

function pageHTML(file: string, musicJSON: string | null, frames: Record<string, any>): string {
  const specURL = urlOf(file) + "?v=" + fs.statSync(file).mtimeMs;
  const attr = (x: string) => x.replace(/&/g, "&amp;").replace(/"/g, "&quot;");
  return `<!doctype html><html><head><meta charset="utf-8"><base href="${attr(urlOf(path.dirname(file)))}/">
<link rel="icon" href="data:,"><style>html,body{margin:0;background:#000;overflow:hidden}</style></head><body><div id="stage"></div>
<script type="module">
import { build } from "/__motion/engine.js";
try {
  const spec = (await import(${JSON.stringify(specURL)})).default;
  const music = ${musicJSON ? `await (await fetch(${JSON.stringify(urlOf(musicJSON))})).json()` : "null"};
  const frames = ${JSON.stringify(frames)};
  for (const k in frames) { const f = frames[k]; f.url = (i) => f.base + String(i).padStart(5, "0") + ".jpg"; }
  window.__m = await build(spec, music, document.getElementById("stage"), frames);
  window.__ok = true;
} catch (e) { window.__err = String((e && (e.stack || e.message)) || e); }
</script></body></html>`;
}

// Video clips in the composition: their frames, extracted ahead at the video's frame rate, a set
// per clip and trim (several scenes can cut one recording). A clip without a trim's end: its
// first minute at most (frames add up: trim it).
const CLIP_MAX = 60;

async function clipFrames(spec: any, file: string, cache: string, W: number, H: number, fps: number) {
  const out: Record<string, any> = {};
  const keep = new Set<string>();
  for (const sc of spec.scenes ?? []) {
    if ((sc.layout ?? "") !== "video") continue;
    if (typeof sc.src !== "string") throw new Error("a video scene needs src: the clip's path");
    const src = inWork(sc.src, path.dirname(file));
    if (!fs.existsSync(src)) throw new Error(`video ${sc.src}: no such file (${shown(src)})`);
    const t0 = Math.max(0, Number(sc.trim?.[0] ?? 0) || 0);
    const t1 = sc.trim?.[1] != null ? Math.min(Number(sc.trim[1]), t0 + MAX_SECONDS) : t0 + CLIP_MAX;
    if (!(t1 > t0)) throw new Error(`video ${sc.src}: trim [${sc.trim}] ends before it starts`);
    const st = fs.statSync(src);
    const at = (f: number) => crypto.createHash("sha1").update(`${src}:${st.size}:${st.mtimeMs}:${t0}:${t1}:${f}`).digest("hex").slice(0, 12);
    const key = at(fps);
    // (kept: this clip's frames at this rate and at the other one, draft or final)
    keep.add("clip-" + at(15)).add("clip-" + at(Math.min(60, Math.max(12, Number(spec.fps ?? 30) || 30))));
    const dir = path.join(cache, "clip-" + key);
    if (!fs.existsSync(path.join(dir, ".done")))
      await once(dir, async () => {
        if (fs.existsSync(path.join(dir, ".done"))) return;
        fs.rmSync(dir, { recursive: true, force: true });
        fs.mkdirSync(dir, { recursive: true });
        // (at the clip's own size, at most 2560 px on its long side: zooms want its pixels, and an
        // annotation's x/y are the clip's own pixels, which the page maps the frames back to)
        const r = await run("nice", ["-n", "5", "ffmpeg", "-hide_banner", "-loglevel", "error", "-ss", String(t0), "-to", String(t1), "-i", src, "-an", "-vf", `fps=${fps},scale='min(iw,2560*iw/max(iw,ih))':-2:flags=lanczos`, "-q:v", "3", path.join(dir, "%05d.jpg")]);
        if (r.code !== 0) {
          fs.rmSync(dir, { recursive: true, force: true });
          throw new Error(`couldn't read the video ${sc.src}: ${r.err.trim().slice(-300)}`);
        }
        fs.writeFileSync(path.join(dir, ".done"), "");
      });
    const count = fs.readdirSync(dir).filter((f) => f.endsWith(".jpg")).length;
    if (!count) throw new Error(`video ${sc.src}: no frames between ${t0} s and ${t1} s`);
    // the clip's own size (its display size, rotation applied)
    const pr = await run("ffprobe", ["-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height:stream_side_data=rotation", "-of", "json", src]);
    let w = W;
    let h = H;
    try {
      const st0 = JSON.parse(pr.out).streams[0];
      const rot = Math.abs(Number(st0.side_data_list?.find((d: any) => d.rotation != null)?.rotation ?? 0));
      [w, h] = rot === 90 || rot === 270 ? [st0.height, st0.width] : [st0.width, st0.height];
    } catch {}
    out[clipKey(sc)] = { base: urlOf(dir) + "/", count, fps, start: t0, width: w, height: h };
  }
  // the frames of clips and trims this video doesn't use any more
  try {
    for (const d of fs.readdirSync(cache)) if (d.startsWith("clip-") && !keep.has(d) && !inFlight.has(path.join(cache, d))) fs.rmSync(path.join(cache, d), { recursive: true, force: true });
  } catch {}
  return out;
}

// ---------------------------------------------------------------- pages

type Prepared = { file: string; spec: any; W: number; H: number; fps: number; cache: string; music: Awaited<ReturnType<typeof music>>; frames: Record<string, any>; html: string };

async function prepare(file: string, fpsOverride?: number): Promise<Prepared> {
  const spec = await loadSpec(file);
  const [W, H] = frameSize(spec.size);
  if (!(W >= 64 && H >= 64 && W <= 3840 && H <= 3840)) throw new Error(`size ${W}×${H}: use vertical, wide, square, portrait or "WxH" (64 to 3840)`);
  const fps = fpsOverride ?? Math.min(60, Math.max(12, Number(spec.fps ?? 30) || 30));
  const cache = path.join(path.dirname(file), ".cache");
  const m = await music(file, audioSpec(spec), cache);
  const frames = await clipFrames(spec, file, cache, W, H, fps);
  return { file, spec, W, H, fps, cache, music: m, frames, html: pageHTML(file, m?.json ?? null, frames) };
}

type Meta = { width: number; height: number; fps: number; duration: number; timeline: { scene: number; layout: string; from: number; to: number; transition: string; title: string }[] };

// A page's answer, or the page ended: one that doesn't answer is stuck in a loop (its own scene's
// code, an `every` of 0) and would hang the call and keep its renderer spinning.
const PAGE_WAIT = Number(process.env.SB_MOTION_PAGE_WAIT) || 30_000; // (tests: shorter)
async function timed<T>(page: any, work: Promise<T>, what: string, ms = PAGE_WAIT): Promise<T> {
  let timer: NodeJS.Timeout | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => {
      page.kill();
      reject(new Error(`${what}: the page didn't answer in ${ms / 1000} s (a loop in it? your own scene's code, or an every of 0)`));
    }, ms);
  });
  try {
    return await Promise.race([work, late]);
  } finally {
    clearTimeout(timer);
  }
}

async function openPage(p: Prepared, srv: Served, scale = 1) {
  const { openRender } = await import("../render.ts");
  // (the image's renderer, offline but for this render's own server: render.ts)
  const page = await openRender(srv.url + srv.page, { width: p.W, height: p.H, scale, allowPort: srv.port });
  try {
    const t0 = Date.now();
    for (;;) {
      const st = await timed(page, page.eval("({ ok: !!window.__ok, err: window.__err || null })"), "building the composition");
      if (st.ok) break;
      if (st.err) throw new Error(`the composition doesn't build: ${cleanStack(st.err)}`);
      if (Date.now() - t0 > PAGE_WAIT) {
        const errs = page.errors.slice(0, 5).join("; ");
        throw new Error(`the composition didn't build in 30 s${errs ? `: ${errs}` : ""}`);
      }
      await new Promise((r) => setTimeout(r, 100));
    }
    const meta: Meta = await timed(page, page.eval("({ width: __m.width, height: __m.height, duration: __m.duration, timeline: __m.timeline })"), "building the composition");
    return { page, meta };
  } catch (e) {
    await page.close().catch(() => {});
    throw e;
  }
}

function cleanStack(s: string): string {
  return s
    .split("\n")
    .slice(0, 3)
    .map((l) => l.replace(/https?:\/\/127\.0\.0\.1:\d+/g, "").trim())
    .join(" ");
}

async function seek(page: any, t: number) {
  const r = await timed(page, page.eval(`__m.seek(${t.toFixed(4)}).then(() => null, (e) => String((e && (e.stack || e.message)) || e))`), `at ${t.toFixed(2)} s`);
  if (r) throw new Error(`at ${t.toFixed(2)} s: ${cleanStack(r)}`);
}

async function frameAt(page: any, t: number, format: "png" | "jpeg", quality?: number): Promise<Buffer> {
  await seek(page, t);
  return timed(page, page.capture(format, quality), `at ${t.toFixed(2)} s`);
}

// Heavy work, one at a time: a render (two renderers and their encoders) and stills (one) each
// wait for the one before of their kind, so calls at the same time don't fill the container.
function queue() {
  let last: Promise<unknown> = Promise.resolve();
  return <T>(f: () => Promise<T>): Promise<T> => {
    const p = last.then(f, f);
    last = p.catch(() => {});
    return p;
  };
}
const renderQueue = queue();
const stillsQueue = queue();

// ---------------------------------------------------------------- new

async function doNew(a: Args): Promise<Result> {
  const file = compFile(a);
  if (fs.existsSync(file)) return err(`${shown(file)} exists already: edit it, or give another name`);
  const template = String(a.template ?? "music").trim();
  const audio = typeof a.audio === "string" && a.audio.trim() ? findAudio(a.audio.trim(), WORK()) : null;
  if (template === "music" && !audio) {
    const have = attachments();
    return err(`the music template needs the audio file (audio)${have.length ? `: the user's audio files: ${have.join(", ")}` : ""}; without music, use template "presentation" or "promo"`);
  }
  const size = String(a.size ?? (template === "presentation" ? "wide" : "vertical"));
  const theme = String(a.theme ?? (template === "presentation" ? "clean" : template === "promo" ? "midnight" : "neon"));
  if (!THEMES[theme as keyof typeof THEMES]) return err(`theme "${theme}" doesn't exist: ${Object.keys(THEMES).join(", ")}`);
  const title = String(a.title ?? "").trim();
  const lines = Array.isArray(a.lines) ? a.lines.map((l) => String(l).trim()).filter(Boolean) : typeof a.lines === "string" ? a.lines.split(/\n|\|/).map((l) => l.trim()).filter(Boolean) : [];
  fs.mkdirSync(path.dirname(file), { recursive: true });
  const cache = path.join(path.dirname(file), ".cache");
  const m = audio ? await music(file, { src: audio }, cache) : null;
  const src = template === "music" ? musicTemplate(m!.analysis, shown(audio!), size, theme, title, lines) : template === "presentation" ? presentationTemplate(size, theme, title, lines, audio && m ? { src: shown(audio), a: m.analysis } : null) : template === "promo" ? promoTemplate(size, theme, title, lines, audio && m ? { src: shown(audio), a: m.analysis } : null) : null;
  if (!src) return err(`template must be music, presentation or promo (got "${template}")`);
  fs.writeFileSync(file, src);
  return {
    text:
      `Started ${shown(file)} from the ${template} template${m ? `, fitted to the music:\n${summary(m.analysis)}` : ""}.\n\n` +
      `Next: read it, put the user's content in (every "EDIT ME"), adjust the scenes, then look with action "stills" and render (action "render"). The file:\n\n` +
      src,
    isError: false,
  };
}

const q = (s: string) => JSON.stringify(s);
const EDIT = (what: string) => `EDIT ME: ${what}`;

function musicTemplate(an: Analysis, audio: string, size: string, theme: string, title: string, lines: string[]): string {
  const g = musicGrid(an, an.duration);
  const bars = g.downs.filter((d) => d < an.duration - 0.5).length;
  const drop = an.drops[0];
  // (the drop's bar: the downbeat nearest it, within half a bar)
  let dropBar = 0;
  if (drop != null) for (let i = 0; i < g.downs.length; i++) if (Math.abs(g.downs[i] - drop) < g.bi * 2 && (!dropBar || Math.abs(g.downs[i] - drop) < Math.abs(g.downs[dropBar - 1] - drop))) dropBar = i + 1;
  const endBar = Math.max(3, bars - 1); // the outro's bar: the last full one
  const words = lines.length ? lines : [];
  let li = 0;
  const next = (what: string) => (li < words.length ? words[li++] : EDIT(what));
  const scenes: string[] = [];
  const firstBar = g.downs[0] > 0.3 ? 1 : 2; // (music from the start: the title holds the first bar)
  const titleTo = Math.min(firstBar + 2, endBar);
  scenes.push(`    // the opening: the title, until bar ${titleTo}
    { layout: "title", from: "start", to: "bar ${titleTo}", kicker: ${q(next("a small line above the title"))}, title: ${q(title || EDIT("the title"))}, enter: "mask" },`);
  let bar = titleTo;
  const block = 2; // bars a scene
  const pattern = (high: boolean, k: number) =>
    high
      ? [
          (b: number, n: number) => `    { layout: "words", from: "bar ${b}", words: ${q(phrase(next("3-5 punchy words, one per beat")))}, every: "beat", enter: "slam" },`,
          (b: number) => `    { layout: "visualizer", from: "bar ${b}", title: ${q(next("a short line"))}, style: "bars", transition: "zoom" },`,
          (b: number) => `    { layout: "text", from: "bar ${b}", text: ${q(next("a statement, *one word* in the accent"))}, enter: "rise", every: "half beat", transition: "panel" },`,
          (b: number) => `    { layout: "words", from: "bar ${b}", words: ${q(phrase(next("2-4 words, one per bar half")))}, every: "2 beats", enter: "zoom", transition: "glitch" },`,
        ][k % 4]
      : [
          (b: number) => `    { layout: "text", from: "bar ${b}", text: ${q(next("a line that sets the mood"))}, enter: "blur", transition: "fade" },`,
          (b: number) => `    { layout: "words", from: "bar ${b}", words: ${q(phrase(next("2-4 words, one per bar")))}, every: "bar", enter: "mask", mode: "stack" },`,
        ][k % 2];
  let k = 0;
  while (bar < endBar) {
    const t = g.downs[bar - 1] ?? 0;
    const sec = an.sections.find((s) => t >= s.start - 0.05 && t < s.end) ?? an.sections[0];
    const high = sec ? sec.level !== "low" && (drop == null || t >= drop - 0.05) : true;
    if (dropBar && bar < dropBar && bar + block > dropBar) {
      // the bar before the drop: a build, on the beats
      if (dropBar - 1 > bar) {
        scenes.push(pattern(false, k++)(bar, 0));
      }
      scenes.push(`    // the build into the drop: one word a beat
    { layout: "words", from: "bar ${dropBar - 1}", words: ${q(phrase(next("4 words that build up")))}, every: "beat", enter: "pop" },`);
      bar = dropBar;
      continue;
    }
    if (bar === dropBar) {
      scenes.push(`    // THE DROP (${drop!.toFixed(2)} s): a flash and the biggest words
    { layout: "words", from: "drop", words: ${q(phrase(next("the hook: 4-8 words, one per beat")))}, every: "beat", enter: "slam", invert: "bars", transition: "flash" },`);
      bar += block;
      continue;
    }
    scenes.push(pattern(high, k++)(bar, 0));
    bar += block;
  }
  scenes.push(`    // the end
    { layout: "outro", from: "bar ${endBar}", to: "end", title: ${q(title || EDIT("the title again, or a last line"))}, subtitle: ${q(next("who or what it's from"))} },`);
  return `// A video cut to the music. Times are music times: "bar 6" is bar 6's first beat, "drop" the
// drop, "+2 beats" after a scene's start; a scene lasts until the next one's "from".
// The music: ${an.duration.toFixed(1)} s, ${an.bpm} BPM, ${an.downbeats.length} bars${drop != null ? `, the drop at ${drop.toFixed(2)} s${dropBar ? ` (bar ${dropBar})` : ""}` : ""}.
export default {
  size: ${q(size)}, // vertical (1080×1920: TikTok, Reels, Shorts), wide (1920×1080), square, portrait
  fps: 30,
  audio: { src: ${q(audio)}, fadeOut: 1.5 },
  theme: ${q(theme)}, // ${Object.keys(THEMES).join(", ")}; or { base: "neon", accent: "#…" }
  background: { type: ${q((THEMES as any)[theme].background)}, react: true }, // solid, gradient, mesh, aurora, grid, dots, rays, particles, waves; react: it moves with the bass
  overlay: ["grain", "vignette", { type: "hud", text: ${q(title || "")} }], // hud: corner marks, the bar and beat, the time
  beat: { pulse: 0.02, flash: "drops", shake: "drops" }, // the camera: a punch on each beat, a flash and a shake on the drops
  scenes: [
${scenes.join("\n")}
  ],
};
`;
}

function phrase(s: string): string[] | string {
  if (s.startsWith("EDIT ME")) return s;
  return s.split(/\s+/).filter(Boolean) as any;
}

function presentationTemplate(size: string, theme: string, title: string, lines: string[], m: { src: string; a: Analysis } | null): string {
  let li = 0;
  const next = (what: string) => (li < lines.length ? lines[li++] : EDIT(what));
  const at = (bar: number) => (m ? `"bar ${bar}"` : `${((bar - 1) * 4).toFixed(0)}`);
  return `// A presentation as a video: a slide a scene. ${m ? "Times are music times (\"bar 5\")." : "Times are seconds (add audio and they can be music times: \"bar 5\")."}
export default {
  size: ${q(size)},
  fps: 30,
  ${m ? `audio: { src: ${q(m.src)}, fadeOut: 2 },` : "// audio: { src: \"/work/…/music.mp3\", fadeOut: 2 },"}
  ${m ? "" : "duration: 46,\n  "}theme: ${q(theme)},
  background: { type: "solid" },
  transition: "slide-left", // between slides: cut, fade, slide-left, slide-up, zoom, wipe, circle, blur, whip, flash, glitch
  beat: false, // no camera punch: a calm talk
  overlay: ["progress"],
  scenes: [
    { layout: "title", from: ${at(1)}, kicker: ${q(next("the kicker: a topic or date"))}, title: ${q(title || EDIT("the talk's title"))}, subtitle: ${q(next("the subtitle"))}, enter: "mask", transition: "cut" },
    { layout: "list", from: ${at(3)}, title: ${q(next("the agenda's title"))}, items: [${q(next("point one"))}, ${q(next("point two"))}, ${q(next("point three"))}], every: "beat" },
    { layout: "stat", from: ${at(5)}, value: 42, suffix: "%", label: ${q(EDIT("what the number means"))} },
    { layout: "chart", from: ${at(7)}, type: "bar", title: ${q(EDIT("the chart's title"))}, data: [{ label: "Q1", value: 12 }, { label: "Q2", value: 19 }, { label: "Q3", value: 27 }, { label: "Q4", value: 41 }] },
    { layout: "quote", from: ${at(9)}, text: ${q(EDIT("a quote"))}, author: ${q(EDIT("who said it"))}, transition: "fade" },
    { layout: "outro", from: ${at(11)}, to: "end", title: ${q(EDIT("thank you / the call to action"))}, subtitle: ${q(EDIT("a link or a name"))} },
  ],
};
`;
}

function promoTemplate(size: string, theme: string, title: string, lines: string[], m: { src: string; a: Analysis } | null): string {
  let li = 0;
  const next = (what: string) => (li < lines.length ? lines[li++] : EDIT(what));
  const at = (bar: number) => (m ? `"bar ${bar}"` : `${((bar - 1) * 2.4).toFixed(1)}`);
  return `// A product promo: a hook, the product, its features, proof, the call to action.
export default {
  size: ${q(size)},
  fps: 30,
  ${m ? `audio: { src: ${q(m.src)}, fadeOut: 1.5 },` : "// audio: { src: \"/work/…/music.mp3\", fadeOut: 1.5 },"}
  ${m ? "" : "duration: 24,\n  "}theme: ${q(theme)},
  background: { type: "aurora", react: true },
  overlay: ["grain"],
  beat: { pulse: 0.015, flash: "drops" },
  scenes: [
    { layout: "words", from: ${at(1)}, words: ${q(phrase(next("the hook, 3-5 words")))}, every: "beat", enter: "slam" },
    { layout: "title", from: ${at(3)}, kicker: ${q(next("the product's category"))}, title: ${q(title || EDIT("the product's name"))}, subtitle: ${q(next("its promise, in one line"))}, transition: "zoom" },
    // a picture of it: { layout: "split", image: "/work/…/screenshot.png", title: "…", text: "…" }
    { layout: "cards", from: ${at(5)}, title: ${q(EDIT("why it's good"))}, items: [{ title: ${q(EDIT("feature"))}, text: ${q(EDIT("what it does for you"))} }, { title: ${q(EDIT("feature"))}, text: ${q(EDIT("…"))} }, { title: ${q(EDIT("feature"))}, text: ${q(EDIT("…"))} }], transition: "slide-up" },
    { layout: "stat", from: ${at(7)}, stats: [{ value: 10000, suffix: "+", label: ${q(EDIT("users"))} }, { value: 4.9, decimals: 1, label: ${q(EDIT("rating"))} }] },
    { layout: "outro", from: ${at(9)}, to: "end", title: ${q(EDIT("the call to action"))}, cta: ${q(EDIT("a button's words"))}, handle: ${q(EDIT("the site or handle"))} },
  ],
};
`;
}

// ---------------------------------------------------------------- stills

function mmss(t: number) {
  const m = Math.floor(t / 60);
  const s = t - m * 60;
  return `${m}:${s.toFixed(1).padStart(4, "0")}`;
}

function where(t: number, an: Analysis | null | undefined, meta: Meta): string {
  const parts = [mmss(t)];
  if (an?.downbeats?.length) {
    const g = musicGrid(an, meta.duration);
    let bar = 0;
    for (let i = 0; i < g.downs.length; i++) if (g.downs[i] <= t + 0.02) bar = i + 1;
    if (bar) {
      const beat = Math.floor((t - g.downs[bar - 1]) / g.bi + 0.02) + 1;
      parts.push(`bar ${bar}${beat > 1 ? "." + Math.min(beat, 4) : ""}`);
    }
    if (an.drops.some((d) => Math.abs(d - t) < 0.4)) parts.push("drop");
  }
  const sc = meta.timeline.find((s) => t >= s.from && t < s.to) ?? meta.timeline[meta.timeline.length - 1];
  if (sc) parts.push(`scene ${sc.scene} ${sc.layout}`);
  return parts.join(" · ");
}

/** Moments worth a look: each scene once it has come in, and each drop just after it hits. */
function lookTimes(meta: Meta, an: Analysis | null | undefined, max = 12): number[] {
  const ts: number[] = [];
  for (const s of meta.timeline) {
    const len = s.to - s.from;
    ts.push(s.from + Math.min(len * 0.7, Math.max(len * 0.45, 1.6)));
  }
  for (const d of an?.drops ?? []) if (d < meta.duration) ts.push(d + 0.12);
  ts.sort((x, y) => x - y);
  let out = ts.filter((t, i) => t < meta.duration && (i === 0 || t - ts[i - 1] > 0.35));
  while (out.length > max) {
    // drop the one nearest its neighbour
    let k = 1;
    for (let i = 1; i < out.length; i++) if (out[i] - out[i - 1] < out[k] - out[k - 1]) k = i;
    out.splice(k, 1);
  }
  return out.map((t) => Math.round(t * 1000) / 1000);
}

function sheetSize(n: number, W: number, H: number) {
  const vertical = H > W;
  const cols = Math.max(1, vertical ? Math.min(6, n) : Math.min(4, n));
  const tw = vertical ? 260 : 400;
  const th = Math.round((tw * H) / W);
  return { cols, tw, th, pw: cols * (tw + 12) + 12, ph: Math.ceil(n / cols) * (th + 40) + 52 };
}

/** A sheet of the shots (files the server serves), labelled, as a PNG at out; null for none. */
async function makeSheet(srv: Served, shots: { file: string; label: string }[], W: number, H: number, out: string, title: string): Promise<string | null> {
  if (!shots.length) return null;
  const { cols, tw, th, pw, ph } = sheetSize(shots.length, W, H);
  const esc = (x: string) => x.replace(/&/g, "&amp;").replace(/</g, "&lt;").replace(/"/g, "&quot;");
  const html = `<!doctype html><html><head><link rel="icon" href="data:,"></head><body style="margin:0;background:#16161c;font:600 14px 'Nimbus Sans',sans-serif;color:#ddd;width:${pw}px;height:${ph}px">
<div style="padding:14px 12px 4px;font-size:15px;color:#fff">${esc(title)}</div>
<div style="display:grid;grid-template-columns:repeat(${cols},${tw}px);gap:12px;padding:8px 12px 12px">
${shots.map((s) => `<div><img src="${esc(urlOf(s.file))}" style="width:${tw}px;height:${th}px;display:block;border-radius:4px;background:#000"><div style="padding-top:5px;white-space:nowrap;overflow:hidden;text-overflow:ellipsis;font-size:13px">${esc(s.label)}</div></div>`).join("")}
</div></body></html>`;
  const name = "/__sheet-" + crypto.randomBytes(6).toString("hex") + ".html";
  srv.pages.set(name, html);
  const { openRender } = await import("../render.ts");
  const page = await openRender("about:blank", { width: pw, height: ph, allowPort: srv.port });
  try {
    await timed(page, page.goto(srv.url + name), "the sheet");
    await timed(page, page.eval(`Promise.all([...document.images].map((i) => i.decode().catch(() => {})))`), "the sheet");
    fs.writeFileSync(out, await timed(page, page.capture("png"), "the sheet"));
    return out;
  } finally {
    await page.close().catch(() => {});
  }
}

function doStills(a: Args): Promise<Result> {
  return stillsQueue(() => stills(a));
}

async function stills(a: Args): Promise<Result> {
  const file = compFile(a);
  const p = await prepare(file);
  const srv = await serve(p.html);
  let page: any;
  try {
    const o = await openPage(p, srv);
    page = o.page;
    const meta = o.meta;
    const an = p.music?.analysis;
    const g = musicGrid(an ?? null, meta.duration);
    let times: number[];
    const given = Array.isArray(a.times) ? a.times : typeof a.times === "string" || typeof a.times === "number" ? String(a.times).split(",") : [];
    if (given.length) {
      times = given.slice(0, 16).map((x: any) => {
        const v = typeof x === "number" ? x : String(x).trim();
        const t = timeOf(v as any, g, meta.duration);
        if (t == null || isNaN(t)) throw new Error(`can't read the time ${JSON.stringify(x)}`);
        return clampT(t, meta.duration);
      });
    } else times = lookTimes(meta, an);
    const shots: { file: string; label: string }[] = [];
    const dir = path.join(path.dirname(file), "stills");
    fs.mkdirSync(dir, { recursive: true });
    for (const f of fs.readdirSync(dir)) if (f.endsWith(".png")) fs.rmSync(path.join(dir, f), { force: true });
    for (const t of times) {
      const f = path.join(dir, `at-${t.toFixed(2)}.png`);
      fs.writeFileSync(f, await frameAt(page, t, "png"));
      shots.push({ file: f, label: where(t, an, meta) });
    }
    const errors = page.errors.slice(0, 5);
    await page.close();
    page = null;
    const keep = await makeSheet(srv, shots, p.W, p.H, path.join(dir, "sheet.png"), `${path.basename(path.dirname(file))}: stills (${meta.width}×${meta.height}, ${meta.duration.toFixed(1)} s)`);
    return {
      text:
        `Stills of ${shown(file)} at ${times.map((t) => t.toFixed(2)).join(", ")} s (full size in ${shown(dir)}/at-<time>.png).\n` +
        timelineText(meta) +
        placeholders(file) +
        (errors.length ? `\nPage errors: ${errors.join("; ")}` : "") +
        `\nLook at each: is the text readable and inside the frame, nothing overlapping or cut off, the colours and sizes good, the scene right for its moment in the music? Fix video.js and look again; render when it's right.`,
      isError: false,
      ...(keep ? { image: keep } : {}),
    };
  } finally {
    await page?.close().catch(() => {});
    srv.close();
  }
}

const clampT = (t: number, d: number) => Math.max(0, Math.min(d - 0.001, t));

function timelineText(meta: Meta): string {
  return (
    `Timeline (${meta.duration.toFixed(2)} s): ` +
    meta.timeline.map((s) => `${s.scene} ${s.layout} ${s.from.toFixed(2)}–${s.to.toFixed(2)}${s.transition !== "cut" ? ` (${s.transition} in)` : ""}${s.title ? ` "${s.title}"` : ""}`).join("; ") +
    "."
  );
}

function placeholders(file: string): string {
  const src = fs.readFileSync(file, "utf8");
  const n = (src.match(/EDIT ME/g) ?? []).length;
  return n ? `\nStill ${n} "EDIT ME" placeholder${n > 1 ? "s" : ""} in ${shown(file)}: put the real content in before you send it.` : "";
}

// ---------------------------------------------------------------- render

type Job = {
  draft: boolean;
  version: number; // video.js's mtime when it started
  out: string; // the MP4 it makes
  started: number;
  running: boolean; // (false: waiting for another render)
  total: number;
  done: number;
  stopped: boolean;
  promise: Promise<Result>; // (always a result: a failure is one too)
};
const jobs = new Map<string, Job>();

async function doRender(a: Args, isMail: () => Promise<boolean>): Promise<Result> {
  const file = compFile(a);
  if (!fs.existsSync(file)) return err(`no composition at ${shown(file)}: start one with action "new"`);
  const draft = String(a.quality ?? "final") === "draft";
  // (a final video with a template's placeholder in it would be sent as it is)
  const left = draft ? [] : [...new Set((fs.readFileSync(file, "utf8").match(/EDIT ME[^"'`\n]*/g) ?? []).map((x) => x.trim()))];
  if (left.length) return err(`${shown(file)} still has ${left.length === 1 ? "a placeholder" : "placeholders"} from the template: ${left.map((x) => `"${x}"`).join(", ")}. Put the real content in (or drop that scene), then render. (quality "draft" renders it as it is.)`);
  const key = `${file}:${draft}`;
  const version = fs.statSync(file).mtimeMs;
  let job = jobs.get(key);
  if (job && job.version !== version) {
    // the composition changed since: that render is stale
    job.stopped = true;
    jobs.delete(key);
    job = undefined;
  }
  if (!job) {
    const name = path.basename(path.dirname(file));
    const j: Job = { draft, version, out: path.join(path.dirname(file), "out", `${name}${draft ? ".draft" : ""}.mp4`), started: Date.now(), running: false, total: 0, done: 0, stopped: false, promise: null as any };
    j.promise = renderQueue(() => {
      j.running = true;
      j.started = Date.now();
      return render(file, draft, j);
    })
      .catch((e: any) => err(String(e?.message ?? e)))
      .finally(() => setTimeout(() => jobs.get(key) === j && jobs.delete(key), 10 * 60_000).unref());
    jobs.set(key, j);
    job = j;
  }
  const deadline = Date.now() + WAIT_SECONDS * 1000;
  for (;;) {
    const r = await Promise.race([job.promise, new Promise<null>((res) => setTimeout(() => res(null), 2000))]);
    if (r) {
      if (jobs.get(key) === job) jobs.delete(key);
      // (looked at: the agent has its frames now, so attach sends it)
      if (!r.isError && !draft) (await import("../record.ts")).markSeen(job.out);
      return r;
    }
    if (Date.now() > deadline || (await isMail().catch(() => false))) {
      if (!job.running)
        return { text: `Waiting to render ${shown(file)}: another render is going first. Call switchboard_motion render again (same file, same quality) to wait for it.`, isError: false };
      const pct = job.total ? Math.floor((job.done / job.total) * 100) : 0;
      const el = (Date.now() - job.started) / 1000;
      const togo = job.done > 0 ? Math.round((el / job.done) * (job.total - job.done)) : 0;
      return {
        text: `Still rendering ${shown(file)}: ${job.done} of ${job.total || "?"} frames (${pct}%)${togo ? `, about ${togo} s left` : ""}. It carries on: call switchboard_motion render again (same file, same quality) to wait for it; it isn't started again unless you change video.js.`,
        isError: false,
      };
    }
  }
}

const WORKERS = 2; // (renderers drawing at once: 4 was slower than 2 on 4 cores, and twice the memory)

async function render(file: string, draft: boolean, job: Job): Promise<Result> {
  const t0 = Date.now();
  const p = await prepare(file, draft ? 15 : undefined);
  const out = job.out;
  const outDir = path.dirname(out);
  fs.mkdirSync(outDir, { recursive: true });
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-motion-"));
  const srv = await serve(p.html);
  const opened: any[] = [];
  try {
    const scale = draft ? 0.5 : 1;
    const first = await openPage(p, srv, scale);
    opened.push(first.page);
    const meta = first.meta;
    if (meta.duration > MAX_SECONDS) throw new Error(`the video is ${meta.duration.toFixed(0)} s long: at most ${MAX_SECONDS} s`);
    const fps = p.fps;
    const total = Math.max(1, Math.round(meta.duration * fps));
    job.total = total;
    const n = Math.min(WORKERS, Math.max(1, Math.floor(total / 30)));
    for (let i = 1; i < n; i++) opened.push((await openPage(p, srv, scale)).page);
    const per = Math.ceil(total / n);
    const ow = Math.round(p.W * scale) & ~1;
    const oh = Math.round(p.H * scale) & ~1;
    // the bitrate: about 0.1 bit a pixel, and the whole video under ~40 MB (attach takes 50 MB;
    // past ~7 minutes that's too few bits, and the result says it's too big to send)
    const kbps = Math.max(600, Math.min((ow * oh * fps * 0.1) / 1000, (40e6 * 8) / meta.duration / 1000 - 220));
    const rate = draft ? ["-maxrate", "3M", "-bufsize", "6M"] : ["-maxrate", `${Math.round(kbps)}k`, "-bufsize", `${Math.round(kbps * 2)}k`];
    const segs: string[] = [];
    let failed = false;
    await Promise.all(
      opened.map(async (page, w) => {
        const a0 = w * per;
        const a1 = Math.min(total, a0 + per);
        if (a1 <= a0) return;
        const seg = path.join(tmp, `seg-${w}.mp4`);
        segs[w] = seg;
        const ff = spawn("nice", ["-n", "5", "ffmpeg", "-hide_banner", "-loglevel", "error", "-y", "-f", "image2pipe", "-framerate", String(fps), "-c:v", "mjpeg", "-i", "-", "-vf", `scale=${ow}:${oh}:flags=lanczos,format=yuv420p`, "-c:v", "libx264", "-preset", draft ? "ultrafast" : "veryfast", "-crf", draft ? "26" : "19", ...rate, "-r", String(fps), seg], { stdio: ["pipe", "ignore", "pipe"] });
        let ferr = "";
        ff.stderr!.on("data", (d) => (ferr += d));
        const closed = new Promise<number>((r) => {
          ff.on("close", (c) => r(c ?? -1));
          ff.on("error", (e) => ((ferr += String(e)), r(-1)));
        });
        ff.stdin!.on("error", () => {}); // (ffmpeg gone: its exit says why)
        try {
          for (let i = a0; i < a1; i++) {
            if (job.stopped) throw new Error("stopped: the composition changed");
            if (failed) throw new Error("stopped: another part failed");
            const buf = await frameAt(page, i / fps, "jpeg", draft ? 80 : 93);
            if (ff.exitCode !== null) break;
            if (!ff.stdin!.write(buf)) await Promise.race([new Promise((r) => ff.stdin!.once("drain", r)), closed]);
            job.done++;
          }
          ff.stdin!.end();
        } catch (e) {
          failed = true;
          ff.kill("SIGKILL");
          throw e;
        }
        if ((await closed) !== 0) {
          failed = true;
          throw new Error(`encoding failed: ${ferr.trim().slice(-300)}`);
        }
      }),
    );
    const errors = opened.flatMap((pg) => pg.errors).slice(0, 5);
    for (const pg of opened.splice(0)) await pg.close().catch(() => {});
    // the segments, joined, with the music
    const list = path.join(tmp, "list.txt");
    fs.writeFileSync(list, segs.filter(Boolean).map((s) => `file '${s}'`).join("\n"));
    const as = audioSpec(p.spec);
    const af: string[] = [];
    if (as?.volume != null) af.push(`volume=${Number(as.volume)}`);
    if (as?.fadeIn) af.push(`afade=t=in:st=0:d=${Number(as.fadeIn)}`);
    if (as?.fadeOut) af.push(`afade=t=out:st=${Math.max(0, meta.duration - Number(as.fadeOut)).toFixed(3)}:d=${Number(as.fadeOut)}`);
    af.push("apad");
    const args = ["-hide_banner", "-loglevel", "error", "-y", "-f", "concat", "-safe", "0", "-i", list];
    if (p.music) args.push("-i", p.music.wav, "-map", "0:v", "-map", "1:a", "-af", af.join(","), "-c:a", "aac", "-b:a", "192k");
    args.push("-c:v", "copy", "-t", meta.duration.toFixed(3), "-movflags", "+faststart", out + ".part.mp4");
    const mux = await run("ffmpeg", args);
    if (mux.code !== 0) throw new Error(`joining the video failed: ${mux.err.trim().slice(-300)}`);
    fs.renameSync(out + ".part.mp4", out);
    const took = (Date.now() - t0) / 1000;
    // the look: frames from the video itself, and how its changes sit on the music
    const an = p.music?.analysis;
    const shots: { file: string; label: string }[] = [];
    for (const t of lookTimes(meta, an)) {
      const f = path.join(tmp, `look-${t.toFixed(2)}.jpg`);
      await run("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", "-ss", t.toFixed(3), "-i", out, "-frames:v", "1", "-q:v", "3", f]);
      if (fs.existsSync(f)) shots.push({ file: f, label: where(t, an, meta) });
    }
    const size = fs.statSync(out).size;
    const tooBig = size > 50 * 1048576 ? ` It's over 50 MB: attach takes at most 50 MB; make it shorter.` : "";
    const img = await makeSheet(srv, shots, p.W, p.H, path.join(outDir, `${path.basename(out, ".mp4")}.sheet.png`), `${path.basename(out)}: ${meta.duration.toFixed(1)} s, ${ow}×${oh}, ${fps} fps${p.music ? ", with its music" : ", silent"}`);
    const sync = an ? await syncCheck(out, fps, an, meta) : "";
    return {
      text:
        `Rendered ${shown(out)} (${meta.duration.toFixed(1)} s, ${ow}×${oh}, ${fps} fps, H.264${p.music ? " + AAC" : ""}, ${(size / 1048576).toFixed(1)} MB) in ${took.toFixed(0)} s` +
        (draft ? " — a DRAFT (half size, 15 fps): to check the timing; render final (quality omitted) before you send it." : ".") +
        tooBig +
        `\n${timelineText(meta)}` +
        (sync ? `\n${sync}` : "") +
        placeholders(file) +
        (errors.length ? `\nPage errors: ${errors.join("; ")}` : "") +
        `\nBelow: frames from the video at each scene and drop. Look at each: readable text inside the frame, nothing overlapping or cut off, the right scene at its moment in the music, nothing blank. ` +
        (draft ? "" : `If it's right, send it with switchboard_attach (path ${shown(out)}): it plays in the chat with its sound. If not, fix video.js and render again.`),
      isError: false,
      ...(img ? { image: img } : {}),
    };
  } finally {
    for (const pg of opened) await pg.close().catch(() => {});
    srv.close();
    fs.rmSync(tmp, { recursive: true, force: true });
  }
}

/** Where the video's big visual changes fall against the beats, and where nothing moves. */
async function syncCheck(out: string, fps: number, an: Analysis, meta: Meta): Promise<string> {
  const { activity } = await import("../record.ts");
  const fr = await activity(out, fps);
  if (fr.length < 3) return "";
  const ch = fr.map((f) => f.changed);
  const sorted = [...ch].sort((x, y) => x - y);
  const med = sorted[Math.floor(sorted.length / 2)];
  // a hit: a frame that changes far more than those around it
  const hits: number[] = [];
  for (let i = 1; i < ch.length - 1; i++) {
    let around = 0;
    let n = 0;
    for (let k = Math.max(1, i - 6); k <= Math.min(ch.length - 1, i + 6); k++) if (Math.abs(k - i) > 1) (around += ch[k]), n++;
    around = n ? around / n : 0;
    if (ch[i] > 0.04 && ch[i] >= ch[i - 1] && ch[i] >= ch[i + 1] && ch[i] > Math.max(around * 2.5, med * 3)) hits.push(fr[i].t);
  }
  const g = musicGrid(an, meta.duration);
  const grid = [...g.beats];
  for (let i = 0; i + 1 < g.beats.length; i++) grid.push((g.beats[i] + g.beats[i + 1]) / 2); // (half beats count too)
  const tol = 1.5 / fps + 0.02;
  const off = hits.filter((t) => !grid.some((b) => Math.abs(b - t) <= tol));
  // still: the longest stretch with (almost) nothing moving
  let best = [0, 0];
  let s0 = -1;
  for (let i = 0; i <= ch.length; i++) {
    const still = i < ch.length && ch[i] < 0.0004;
    if (still && s0 < 0) s0 = i;
    if (!still && s0 >= 0) {
      if (i - s0 > best[1] - best[0]) best = [s0, i];
      s0 = -1;
    }
  }
  const stillFor = (best[1] - best[0]) / fps;
  const lines = [
    `Sync: ${hits.length} big visual changes (cuts, words landing, flashes); ${hits.length - off.length} on a beat or half beat (±${Math.round(tol * 1000)} ms)` +
      (off.length ? `, ${off.length} off it: at ${off.slice(0, 8).map((t) => t.toFixed(2)).join(", ")} s` : "") +
      ".",
  ];
  if (stillFor >= 2.5) lines.push(`Nothing moves from ${(best[0] / fps).toFixed(1)} to ${(best[1] / fps).toFixed(1)} s (${stillFor.toFixed(1)} s): a still stretch in a music video feels dead; give it motion (a background that moves, words on the beats).`);
  return lines.join("\n");
}

// (the CLI's own, for tests: node tool.ts '<json args>')
if (import.meta.url === `file://${process.argv[1]}`) {
  const r = await motion(JSON.parse(process.argv[2] ?? "{}"));
  console.log(JSON.stringify(r));
  process.exit(0);
}
