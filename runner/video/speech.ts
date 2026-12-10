// switchboard_video: speech to text and what is built on it. The engine (whisper.cpp, in the chat
// image) is behind one function, transcribe(). The rest is ported from the prototype (sbcut.py),
// which holds the measured fixes: the envelope of the recording decides where speech is (its
// thresholds set between this recording's room tone and its speech, fixed ones fail on quiet
// phone audio); word times are moved off silences onto the side their sound is on; a word far
// longer than its letters allow is decoded again on its own (whisper merges a repeated phrase
// into one long word); phrases split at real pauses and sentence ends; flags for fillers,
// stutters, retakes and unfinished phrases. Then auto (3.6) and the listen-back check.

import fs from "node:fs";
import path from "node:path";
import { spawn } from "node:child_process";
import { srcDir } from "./ingest.ts";
import { readJob, startJob, waitJob, progressText } from "./jobs.ts";
import { clock, err, fail, ffmpeg, round3, run, secs, writeAtomic, type Result } from "./media.ts";
import { duration, load, place, projectName, snapshot, update, type Placed, type Project, type Seg, type Source, type Check } from "./project.ts";
import { phrasesOf, speechFile, speechOf, type Phrase, type SpeechFile, type Word } from "./transcript.ts";
import { rng } from "./sketch.ts";
import { zoomCap } from "./render.ts";

export const WHISPER = process.env.SB_WHISPER || "/usr/local/bin/whisper-cli";
const MODELS = process.env.SB_WHISPER_MODELS || "/opt/whisper/models";
export const MODEL_FILES = { turbo: "ggml-large-v3-turbo-q5_0.bin", small: "ggml-small-q5_1.bin", vad: "ggml-silero-v5.1.2.bin" };
const FPS_ENV = 100; // envelope frames a second (10 ms)
const FILLERS = new Set(["um", "uh", "umm", "uhm", "erm", "er", "ah", "hmm", "mm", "eh"]);
const PROMPT = "Hello, and welcome. Today I'll show you something.";

export const installed = () => fs.existsSync(WHISPER) && fs.existsSync(path.join(MODELS, MODEL_FILES.turbo));

// ---------------------------------------------------------------- the engine

export type Heard = { lang: string; words: Word[] };

/**
 * Speech to text of a 16 kHz mono WAV: words with times in the file (seconds) and a probability.
 * model: turbo (default) or small; vad: skip silences first (without it whisper stretches words
 * over pauses); lang: a code or "auto". The one place the engine is named.
 */
export async function transcribe(wav: string, o: TranscribeOpts = {}): Promise<Heard> {
  return (await transcribeMany([wav], o))[0];
}

type TranscribeOpts = { model?: "turbo" | "small"; vad?: boolean; lang?: string; prompt?: string; threads?: number; onProgress?: (pct: number) => void; signal?: AbortSignal };

/** The engine's audio window for pieces of at most `secs` (50 a second, 1500 = its full 30 s), with 6 s of quiet after them (with less the engine runs on past the last word and repeats itself); 0: the full window. */
export function audioCtx(secs: number): number {
  const n = Math.ceil(secs * 50) + 300;
  return n >= 1500 ? 0 : Math.max(640, n);
}

/** A 16 kHz mono 16-bit WAV's length in seconds, from its size. */
const wavSecs = (f: string) => {
  try {
    return Math.max(0, fs.statSync(f).size - 44) / 32000;
  } catch {
    return 30;
  }
};

/**
 * Several files decoded one after another by one run of the engine (the model loaded once).
 * Pieces decoded whole (vad: false) get an audio window their own size: the engine otherwise
 * encodes 30 s for each, however short (measured on 4 CPUs, turbo: 20 s a piece, 5 s for a piece
 * of 8 s with its window at 512, the same words). Short pieces (10 s and under) run apart from
 * longer ones, so one long piece doesn't set the window for all.
 */
export async function transcribeMany(wavs: string[], o: TranscribeOpts = {}): Promise<Heard[]> {
  if (!wavs.length) return [];
  if (o.vad !== false) return decode(wavs, o, 0);
  const lens = wavs.map(wavSecs);
  const out: Heard[] = new Array(wavs.length);
  for (const pick of [(l: number) => l <= 10, (l: number) => l > 10]) {
    const idx = lens.map((l, i) => (pick(l) ? i : -1)).filter((i) => i >= 0);
    if (!idx.length) continue;
    const got = await decode(idx.map((i) => wavs[i]), o, audioCtx(Math.max(...idx.map((i) => lens[i]))));
    idx.forEach((i, k) => (out[i] = got[k]));
  }
  return out;
}

async function decode(wavs: string[], o: TranscribeOpts, ac: number): Promise<Heard[]> {
  const model = path.join(MODELS, MODEL_FILES[o.model ?? "turbo"]);
  const bases = wavs.map((w, i) => `${w}.${process.pid}.${Date.now()}.${i}`);
  const args = ["-m", model, ...wavs.flatMap((w) => ["-f", w]), ...bases.flatMap((b) => ["-of", b]), "-l", o.lang || "auto", "-ml", "1", "-sow", "-ojf", "-t", String(o.threads ?? 4), "-mc", "0", "-pp", "-np"];
  if (o.vad !== false) args.push("--vad", "-vm", path.join(MODELS, MODEL_FILES.vad), "-vt", "0.35", "-vsd", "250", "-vp", "80");
  if (ac > 0) args.push("-ac", String(ac));
  args.push("--prompt", o.prompt || PROMPT);
  try {
    await new Promise<void>((resolve, reject) => {
      const p = spawn(WHISPER, args, { stdio: ["ignore", "ignore", "pipe"], signal: o.signal });
      let tail = "";
      p.stderr.on("data", (c: Buffer) => {
        const s = c.toString();
        tail = (tail + s).slice(-4000);
        for (const m of s.matchAll(/progress =\s+(\d+)%/g)) o.onProgress?.(Number(m[1]));
      });
      p.on("error", reject);
      p.on("close", (code) => (code === 0 ? resolve() : reject(new Error(`speech to text failed (${code}): ${tail.trim().split("\n").slice(-3).join(" | ")}`))));
    });
    return bases.map((base) => {
      const j = JSON.parse(fs.readFileSync(`${base}.json`, "utf8"));
      const words: Word[] = [];
      // (with -ml 1 -sow each segment is a word; its offsets are in the file's time, its tokens' in
      // VAD-compressed time: the times come from the segment)
      for (const s of j.transcription ?? []) {
        const text = String(s.text ?? "").trim();
        if (!text || /^\[.*\]$/.test(text)) continue;
        const toks = (s.tokens ?? []).filter((t: any) => !String(t.text).startsWith("[_"));
        const p = toks.length ? toks.reduce((a: number, t: any) => a + Number(t.p ?? 0), 0) / toks.length : 0;
        words.push({ w: text, s: round2(s.offsets.from / 1000), e: round2(s.offsets.to / 1000), p: round2(p) });
      }
      return { lang: String(j.result?.language ?? o.lang ?? ""), words: joinPieces(words) };
    });
  } finally {
    for (const b of bases) fs.rmSync(`${b}.json`, { force: true });
  }
}

const round2 = (x: number) => Math.round(x * 100) / 100;

/** Whisper splits some words at a token boundary with no space ("Wiki" "media"): joined back when they touch. */
function joinPieces(ws: Word[]): Word[] {
  const out: Word[] = [];
  for (const w of ws) {
    const prev = out[out.length - 1];
    if (prev && /^[^\s\p{L}\p{N}]/u.test(w.w) && /^[.,!?;:%)'’"]+$/.test(w.w)) {
      prev.w += w.w;
      prev.e = Math.max(prev.e, w.e);
      continue;
    }
    out.push({ ...w });
  }
  return out;
}

/** A source's (or any file's) sound as 16 kHz mono, for the engine and the envelope. */
export async function mono16(input: string, out: string, from?: number, len?: number) {
  await ffmpeg([...(from !== undefined ? ["-ss", String(Math.max(0, from))] : []), ...(len !== undefined ? ["-t", String(len)] : []), "-protocol_whitelist", "file,pipe", "-i", input, "-vn", "-af", "aresample=async=1:first_pts=0", "-ac", "1", "-ar", "16000", "-c:a", "pcm_s16le", out], "reading the sound for speech to text");
}

// ---------------------------------------------------------------- the envelope

export type Env = { env: Float32Array; floor: number; speech: number };

/** RMS in dBFS per 10 ms of a 16 kHz mono WAV, read in chunks; room tone and speech levels from it. */
export function envelope(wav16: string): Env {
  const fd = fs.openSync(wav16, "r");
  try {
    const size = fs.fstatSync(fd).size;
    const hop = 16000 / FPS_ENV;
    const n = Math.floor((size - 44) / 2 / hop);
    const env = new Float32Array(Math.max(0, n));
    const buf = Buffer.alloc(hop * 2 * 1000);
    let k = 0;
    for (let pos = 44; k < n; pos += buf.length) {
      const got = fs.readSync(fd, buf, 0, buf.length, pos);
      if (got <= 0) break;
      for (let i = 0; i + hop * 2 <= got && k < n; i += hop * 2) {
        let s = 0;
        for (let j = 0; j < hop; j++) {
          const x = buf.readInt16LE(i + j * 2);
          s += x * x;
        }
        const r = Math.sqrt(s / hop) / 32768;
        env[k++] = r > 1e-6 ? 20 * Math.log10(r) : -120;
      }
    }
    const sorted = Array.from(env).filter((x) => x > -90).sort((a, b) => a - b);
    const q = (f: number) => (sorted.length ? sorted[Math.min(sorted.length - 1, Math.floor(sorted.length * f))] : -90);
    return { env, floor: round2(q(0.1)), speech: round2(q(0.9)) };
  } finally {
    fs.closeSync(fd);
  }
}

/** Speech/silence line: well clear of the room tone (phone room tone wobbles 4–5 dB over its 10th percentile). */
export const thrOf = (E: { floor: number; speech: number }) => E.floor + Math.max(8, 0.35 * (E.speech - E.floor));

/** Silent runs [a, b] (seconds): frames under the line, a click or breath between two runs bridged. */
export function silences(E: Env, minLen = 0.25, bridge = 0.12): [number, number][] {
  const thr = thrOf(E);
  const env = E.env;
  const runs: [number, number][] = [];
  for (let i = 0; i < env.length; ) {
    if (env[i] <= thr) {
      let j = i;
      while (j < env.length && env[j] <= thr) j++;
      runs.push([i, j]);
      i = j;
    } else i++;
  }
  const merged: [number, number][] = [];
  for (const r of runs) {
    const last = merged[merged.length - 1];
    const blip = last ? (r[0] - last[1]) / FPS_ENV : 9;
    let peak = -200;
    if (last) for (let k = last[1]; k < r[0]; k++) peak = Math.max(peak, env[k]);
    if (last && (blip <= 0.08 || (blip <= 0.2 && peak < thr + 6))) last[1] = r[1];
    else merged.push([r[0], r[1]]);
  }
  return merged.filter((r) => (r[1] - r[0]) / FPS_ENV >= Math.max(minLen, bridge)).map(([a, b]) => [a / FPS_ENV, b / FPS_ENV]);
}

/**
 * Moves each word off a silence its span covers: whisper (with VAD) starts the first words after
 * a pause inside the pause, and runs the last word before one on into it. A word with under 0.1 s
 * of its span before the silence (or more after it than before) belongs after it, else before it.
 */
export function fixWords(words: Word[], sil: [number, number][]): Word[] {
  for (let k = 0; k < words.length; k++) {
    const w = words[k];
    for (const [a, b] of sil) {
      if (b <= w.s || a >= w.e) continue;
      const pre = Math.max(0, a - w.s);
      const post = Math.max(0, w.e - b);
      if (pre < 0.1 || post > pre) {
        const s = Math.max(b, k ? words[k - 1].e : 0);
        let e: number;
        if (post > 0.05) e = w.e;
        else {
          const nxt = words.slice(k + 1).find((x) => x.s > s + 0.05);
          e = s + Math.min(Math.max(0.12, w.e - w.s), 0.35);
          if (nxt) e = Math.min(e, nxt.s);
        }
        w.s = round2(s);
        w.e = round2(Math.max(s + 0.05, e));
      } else {
        w.s = round2(Math.min(w.s, a - 0.05));
        w.e = round2(a);
      }
    }
  }
  return words;
}

/**
 * Words kept in the order they were said (whisper's order: its times can be off by a second, and
 * sorting by them scrambles the text), their times made to run forward.
 */
export function ordered(words: Word[]): Word[] {
  const out = words.filter((w) => w.w.trim());
  for (let i = 1; i < out.length; i++) {
    if (out[i].s < out[i - 1].s) out[i].s = out[i - 1].s;
    if (out[i].e < out[i].s + 0.02) out[i].e = round2(out[i].s + 0.02);
  }
  return out;
}

/**
 * words[lo, hi) replaced by a second listen's words, without the words it heard again from either
 * side (a window reaches into its neighbours: "and the streams" heard twice).
 */
export function spliceIn(words: Word[], lo: number, hi: number, nw: Word[], wide = true): Word[] {
  const same = (x: Word, y: Word, near = 1.2) => !!y && norm(x.w) === norm(y.w) && Math.abs(x.s - y.s) < near;
  let a = 0;
  // the longest run at the new words' start that repeats the words just before lo; two or more
  // words may follow one misheard word ("with months of" after "months of") and lie up to 2.5 s
  // off (the first decode's times bunch up where it ran words together)
  // (not for a restart's re-decode, wide false: its lead-in is the restart itself, said again)
  find: for (const j of wide ? [0, 1] : [0]) {
    for (let m = Math.min(nw.length - j, lo, 6); m > (j ? 1 : 0); m--) {
      if (nw.slice(j, j + m).every((x, i) => same(x, words[lo - m + i], wide && m >= 2 ? 2.5 : 1.2))) {
        a = j + m;
        break find;
      }
    }
  }
  let b = nw.length;
  for (let m = Math.min(nw.length - a, words.length - hi, 6); m > 0; m--) {
    if (nw.slice(nw.length - m).every((x, i) => same(x, words[hi + i]))) {
      b = nw.length - m;
      break;
    }
  }
  return [...words.slice(0, lo), ...nw.slice(a, b), ...words.slice(hi)];
}

/** Stretches of speech (over the line) at least 0.3 s long that no word's time covers (gaps under 0.15 s bridged). */
export function uncovered(E: Env, words: Word[]): [number, number][] {
  const thr = thrOf(E);
  const n = E.env.length;
  const cov = new Uint8Array(n);
  for (const w of words) for (let i = Math.max(0, Math.floor((w.s - 0.05) * FPS_ENV)); i < Math.min(n, Math.ceil((w.e + 0.05) * FPS_ENV)); i++) cov[i] = 1;
  const out: [number, number][] = [];
  let start = -1;
  let lastOn = -1;
  for (let i = 0; i <= n; i++) {
    const on = i < n && !cov[i] && E.env[i] > thr;
    if (on) {
      if (start < 0) start = i;
      lastOn = i;
    } else if (start >= 0 && (i === n || i - lastOn > 0.15 * FPS_ENV)) {
      if ((lastOn + 1 - start) / FPS_ENV >= 0.3) out.push([start / FPS_ENV, (lastOn + 1) / FPS_ENV]);
      start = -1;
    }
  }
  // (near ones together: one decode)
  const merged: [number, number][] = [];
  for (const r of out) {
    const m = merged[merged.length - 1];
    if (m && r[0] - m[1] < 1.5) m[1] = r[1];
    else merged.push([r[0], r[1]]);
  }
  return merged.slice(0, 40);
}

const envAt = (E: Env, t: number) => E.env[Math.max(0, Math.min(E.env.length - 1, Math.floor(t * FPS_ENV)))] ?? -120;

/** A start moved back to where speech energy begins (or forward out of silence), with a 60 ms lead-in. */
export function snapStart(E: Env, t: number, lim = 0.6): number {
  const thr = thrOf(E) - 4;
  const i = Math.floor(t * FPS_ENV);
  let j = i;
  while (j > 0 && i - j < lim * FPS_ENV && E.env[j - 1] > thr) j--;
  let k = j;
  while (k < E.env.length - 1 && E.env[k] <= thr && k - j < 0.4 * FPS_ENV) k++;
  return Math.max(0, k / FPS_ENV - 0.06);
}

/** An end where the energy falls to the room tone (whisper's ends run into pauses), plus a 140 ms tail. */
export function snapEnd(E: Env, t: number, lim = 0.6): number {
  const thr = thrOf(E) - 4;
  const i = Math.floor(t * FPS_ENV);
  let j = i;
  while (j > 0 && E.env[j] <= thr && i - j < lim * FPS_ENV) j--;
  while (j < E.env.length - 1 && E.env[j] > thr && j - i < lim * FPS_ENV) j++;
  return j / FPS_ENV + 0.14;
}

const onset = (E: Env, t: number) => snapStart(E, t) + 0.06;

export const norm = (w: string) => w.toLowerCase().replace(/[^\p{L}\p{N}']/gu, "");

// ---------------------------------------------------------------- phrases

/** Ratio of matching items (difflib's SequenceMatcher on short lists: longest common subsequence). */
function similar(a: string[], b: string[]): number {
  const n = a.length;
  const m = b.length;
  const dp = Array.from({ length: n + 1 }, () => new Array(m + 1).fill(0));
  for (let i = 1; i <= n; i++) for (let j = 1; j <= m; j++) dp[i][j] = a[i - 1] === b[j - 1] ? dp[i - 1][j - 1] + 1 : Math.max(dp[i - 1][j], dp[i][j - 1]);
  return (2 * dp[n][m]) / Math.max(1, n + m);
}

/** Words grouped into phrases (split at real pauses and sentence ends), with flags. */
export function buildPhrases(W: Word[], E: Env): SpeechFile["phrases"] {
  const sil = silences(E, 0.12);
  W.forEach((w, i) => {
    if (!i) return void (w.gap = 0);
    const a = (W[i - 1].s + W[i - 1].e) / 2;
    const b = (w.s + w.e) / 2;
    let g = 0;
    for (const [x, y] of sil) if (x < b && y > a) g = Math.max(g, Math.min(b, y) - Math.max(a, x));
    w.gap = round2(g);
  });
  const groups: Word[][] = [];
  let cur: Word[] = [];
  for (const w of W) {
    if (cur.length) {
      const last = cur[cur.length - 1].w.slice(-1);
      if ((w.gap ?? 0) >= 0.3 || (".?!".includes(last) && cur.length >= 4) || (",;:".includes(last) && cur.length >= 10 && (w.gap ?? 0) >= 0.12)) {
        groups.push(cur);
        cur = [];
      }
    }
    cur.push(w);
    if (cur.length >= 22) {
      let k = 6;
      let best = -1;
      for (let j = 6; j < cur.length - 4; j++) {
        const sc = (cur[j].gap ?? 0) + (",;:".includes(cur[j - 1].w.slice(-1)) ? 0.05 : 0);
        if (sc > best) (best = sc), (k = j);
      }
      groups.push(cur.slice(0, k));
      cur = cur.slice(k);
    }
  }
  if (cur.length) groups.push(cur);
  const out = groups.map((ws) => {
    const toks = ws.map((x) => norm(x.w));
    const flags: string[] = [];
    if (toks.some((t) => FILLERS.has(t))) flags.push("filler");
    for (let k = 2; k < toks.length - 1; k++) {
      if (toks[k] && toks[k] === toks[k - 2] && toks[k + 1] === toks[k - 1]) {
        flags.push("stutter");
        break;
      }
    }
    let loud = -120;
    for (const x of ws) loud = Math.max(loud, envAt(E, (x.s + x.e) / 2));
    return { s: ws[0].s, e: ws[ws.length - 1].e, text: ws.map((x) => x.w).join(" "), words: ws, flags, loud: round2(loud) };
  });
  // retakes: a run of phrases (i up to j) said again from j within 25 s: all of the run is found,
  // in order, in the opening of what follows (a false start "I wanted / to share" before "I wanted
  // to share this brief"; a half sentence started over). The later, complete take wins.
  const taken = new Set<number>();
  out.forEach((p, i) => {
    if (taken.has(i)) return;
    let A: string[] = [];
    for (let j = i + 1; j < Math.min(out.length, i + 7); j++) {
      A = A.concat(out[j - 1].words.map((x) => norm(x.w)).filter(Boolean));
      const q = out[j];
      if (q.s - p.e > 25 || A.length > 30) break;
      if (A.length < 3) continue;
      const B: string[] = [];
      for (let k = j; k < out.length && B.length < A.length + 2; k++) B.push(...out[k].words.map((x) => norm(x.w)).filter(Boolean));
      const n = Math.min(A.length, B.length);
      if (A[0] === B[0] && similar(A, B.slice(0, n)) >= 0.7) {
        for (let k = i; k < j; k++) {
          out[k].flags.push(`retake->${j}`);
          taken.add(k);
        }
        q.flags.push(`retake-of ${i}`);
        break;
      }
    }
  });
  out.forEach((p, i) => {
    if (!/[.?!]$/.test(p.text.trim()) && !p.flags.some((f) => f.startsWith("retake"))) {
      const nxt = out[i + 1];
      if (nxt && nxt.s - p.e > 1.2) p.flags.push("unfinished");
    }
  });
  return out;
}

/** The flags as the model reads them, with phrase ids (retake->3 → "false start, retaken in P012"). */
function flagText(f: string, base: number): string {
  const m = /^retake->(\d+)$/.exec(f);
  if (m) return `false start: retaken in P${String(base + Number(m[1]) + 1).padStart(3, "0")}`;
  const n = /^retake-of (\d+)$/.exec(f);
  if (n) return `retake of P${String(base + Number(n[1]) + 1).padStart(3, "0")}`;
  if (f === "unfinished") return "trails off";
  return f;
}

// ---------------------------------------------------------------- cut edges on the sound

const isRef = (v: unknown) => typeof v === "string" && /^P\d{3,}/.test(v.trim());
const isNote = (v: unknown) => typeof v === "string" && /^N\d+$/.test(v.trim());
/**
 * Whether an op names its range by phrases or words (those edges are snapped to the sound unless
 * exact). Not when one of its edges is the user's note: a note's moment is exact, and snapping
 * moves both edges.
 */
export const byPhrase = (o: any) => !o.exact && !isNote(o.from) && !isNote(o.to) && !isNote(o.at) && (o.phrases !== undefined || o.words !== undefined || isRef(o.from) || isRef(o.to));

/**
 * A range named by phrases, moved onto the sound: a kept word keeps its lead-in and its tail plus
 * a short natural pause, a dropped word goes from its first sound to its last. kind "cut": the
 * range is removed (its start ends the kept words before it); "keep": the range stays.
 */
export function snapRange(p: Project, pl: Placed[], r: [number, number], kind: "cut" | "keep"): [number, number] {
  const words = new Map<string, Word[]>();
  for (const ph of phrasesOf(p)) (words.get(ph.src) ?? words.set(ph.src, []).get(ph.src)!).push(...ph.words);
  const edge = (t: number, isStart: boolean): number => {
    const seg = pl.find((s) => !s.hold && (isStart ? t >= s.t0 - 1e-6 && t < s.t1 - 1e-6 : t > s.t0 + 1e-6 && t <= s.t1 + 1e-6));
    if (!seg || (seg.rate && seg.rate !== 1)) return t;
    const src = p.sources.find((x) => x.id === seg.src);
    const ws = words.get(seg.src);
    const E = src && envOf(p, src);
    if (!ws || !E) return t;
    const st = seg.a + (t - seg.t0);
    // the word this edge is at: one starting here (a start), or ending here (an end)
    const k = ws.findIndex((w) => Math.abs((isStart ? w.s : w.e) - st) < 0.02);
    if (k < 0) return t;
    // (a cut's start and a keep's end are the same edge: kept words before, dropped after)
    const out = (kind === "cut") === isStart;
    let nt: number;
    if (out) {
      const kept = isStart ? ws[k - 1] : ws[k];
      const dropped = isStart ? ws[k] : ws[k + 1];
      const tail = kept ? Math.min(snapEnd(E, kept.e) - 0.14 + 0.2, kept.e + 0.6) : -Infinity;
      const before = dropped ? onset(E, dropped.s) - 0.03 : Infinity;
      nt = Math.min(tail === -Infinity ? before : tail, before);
      if (kept) nt = Math.max(nt, kept.e);
      if (!isFinite(nt)) return t;
    } else {
      const dropped = isStart ? ws[k - 1] : ws[k];
      const kept = isStart ? ws[k] : ws[k + 1];
      const lead = kept ? snapStart(E, kept.s) : Infinity;
      const after = dropped ? snapEnd(E, dropped.e) - 0.14 + 0.02 : -Infinity;
      nt = Math.max(lead === Infinity ? after : lead, after);
      if (kept) nt = Math.min(nt, kept.s);
      if (!isFinite(nt)) return t;
    }
    nt = Math.max(seg.a, Math.min(seg.b, nt));
    return seg.t0 + (nt - seg.a);
  };
  const a = edge(r[0], true);
  const b = edge(r[1], false);
  return b - a >= 0.1 ? [round3(a), round3(b)] : r;
}

// ---------------------------------------------------------------- the job

/** Queues speech to text for the project's sources that have sound and none yet. */
export function startSpeech(p: Project) {
  if (!installed()) return;
  const todo = p.sources.filter((s) => (s.kind === "video" || s.kind === "audio") && s.audio && !speechOf(p, s));
  if (!todo.length) return;
  update(p.name, (q) => {
    for (const s of q.sources) if (todo.some((t) => t.id === s.id)) s.speech = "queued";
  });
  startJob(p.name, "speech", `speech:${todo.map((s) => s.id).join(",")}:${Date.now()}`);
}

/** The background half: each queued source transcribed, repaired, grouped. */
export async function speechJob(name: string, progress: (stage: string, done: number, total: number) => void) {
  const p = load(name);
  const todo = p.sources.filter((s) => s.speech === "queued" || ((s.kind === "video" || s.kind === "audio") && s.audio && !speechOf(p, s) && s.speech !== "failed"));
  const total = todo.reduce((a, s) => a + Math.max(1, s.dur), 0);
  let before = 0;
  for (const s of todo) {
    try {
      const sp = await transcribeSource(p, s, (pct, what) => progress(`${what} ${s.id}`, before + (pct / 100) * Math.max(1, s.dur), total));
      writeAtomic(speechFile(p, s), JSON.stringify(sp));
      update(name, (q) => void (q.sources.find((x) => x.id === s.id)!.speech = "done"));
    } catch (e) {
      update(name, (q) => void (q.sources.find((x) => x.id === s.id)!.speech = "failed"));
      throw e;
    }
    before += Math.max(1, s.dur);
  }
}

async function transcribeSource(p: Project, s: Source, prog: (pct: number, what: string) => void): Promise<SpeechFile> {
  const t0 = Date.now();
  const d = srcDir(p, s);
  fs.mkdirSync(d, { recursive: true });
  const wav16 = path.join(d, "speech16.wav");
  if (!fs.existsSync(wav16)) {
    const tmp = `${wav16}.${process.pid}.wav`;
    await mono16(s.file, tmp);
    fs.renameSync(tmp, wav16);
  }
  const E = envelope(wav16);
  // the model: turbo, or small for a long English recording (as good there, three times faster)
  let model: "turbo" | "small" = "turbo";
  let lang = "auto";
  if (s.dur > 600) {
    const probe = path.join(d, `lang-${process.pid}.wav`);
    await mono16(wav16, probe, Math.min(60, s.dur / 4), 30);
    try {
      const h = await transcribe(probe, { model: "small" });
      lang = h.lang || "auto";
      if (lang === "en") model = "small";
    } finally {
      fs.rmSync(probe, { force: true });
    }
  }
  const prompt = p.speechHint ? `${PROMPT} ${p.speechHint}` : PROMPT;
  const heard = await transcribe(wav16, { model, lang, prompt, onProgress: (x) => prog(x * 0.9, "Transcribing") });
  const sil = silences(E);
  let words = fixWords(ordered(heard.words), sil);
  // the second listen: a word far longer than its letters allow, decoded again alone
  let relistened = 0;
  {
    // (one run of the engine for all of them; the words replaced from the last back, so the indexes before stay put)
    const long = words.map((w, k) => ({ w, k })).filter(({ w }) => w.e - w.s > Math.max(0.9, 0.09 * w.w.length + 0.45)).slice(-60);
    const wins = long.map(({ w }) => [Math.max(0, w.s - 0.05), Math.min(s.dur, w.e + 0.2)] as [number, number]);
    const pieces = long.map((_, i) => path.join(d, `relisten-${process.pid}-${i}.wav`));
    try {
      for (let i = 0; i < pieces.length; i++) await mono16(wav16, pieces[i], wins[i][0], wins[i][1] - wins[i][0]);
      const again = await transcribeMany(pieces, { model, lang: heard.lang || lang, vad: false, prompt }).catch(() => [] as Heard[]);
      for (let i = again.length - 1; i >= 0; i--) {
        const { w, k } = long[i];
        const a = wins[i][0];
        const nw = again[i].words.map((x) => ({ ...x, s: round2(a + x.s), e: round2(a + x.e), relisten: 1 }));
        if (nw.length >= 2 && norm(nw[nw.length - 1].w) === norm(w.w)) {
          words = spliceIn(words, k, k + 1, fixWords(nw, sil));
          relistened++;
        }
      }
    } finally {
      for (const f of pieces) fs.rmSync(f, { force: true });
    }
  }
  // a stretch between pauses with too few words for its speech: whisper drops a phrase said
  // twice in one window ("I wanted to share … I wanted to share this brief" comes out once) and
  // spreads the rest over it. Each such stretch is decoded again on its own (one run for all), and
  // its words taken when there are more of them.
  {
    const pauses = silences(E, 0.6);
    const thr = thrOf(E);
    const chunks: [number, number][] = [];
    let at = 0;
    for (const [a, b] of [...pauses, [s.dur, s.dur] as [number, number]]) {
      if (a - at >= 0.5 && a - at <= 28) chunks.push([at, a]);
      at = b;
    }
    const sus = chunks.filter(([a, b]) => {
      let on = 0;
      for (let i = Math.floor(a * FPS_ENV); i < Math.min(E.env.length, Math.ceil(b * FPS_ENV)); i++) if (E.env[i] > thr) on++;
      const active = on / FPS_ENV;
      const n = words.filter((w) => (w.s + w.e) / 2 > a && (w.s + w.e) / 2 < b).length;
      return active >= 0.6 && n / active < 2.0;
    }).slice(0, 60);
    const pieces = sus.map((_, i) => path.join(d, `rate-${process.pid}-${i}.wav`));
    try {
      for (let i = 0; i < sus.length; i++) await mono16(wav16, pieces[i], Math.max(0, sus[i][0] - 0.15), sus[i][1] - sus[i][0] + 0.3);
      const heardAgain = await transcribeMany(pieces, { model, lang: heard.lang || lang, vad: false, prompt }).catch(() => [] as Heard[]);
      heardAgain.forEach((h, i) => {
        const [a, b] = sus[i];
        const off = Math.max(0, a - 0.15);
        const nw = h.words.map((x) => ({ ...x, s: round2(off + x.s), e: round2(off + x.e), relisten: 1 })).filter((x) => x.e > a - 0.1 && x.s < b + 0.1);
        let lo = words.findIndex((w) => (w.s + w.e) / 2 > a);
        if (lo < 0) lo = words.length;
        let hi = lo;
        while (hi < words.length && (words[hi].s + words[hi].e) / 2 < b) hi++;
        const conf = nw.length ? nw.reduce((x, y) => x + (y.p ?? 0), 0) / nw.length : 0;
        if (nw.length > hi - lo && conf >= 0.4) {
          words = spliceIn(words, lo, hi, fixWords(nw, sil));
          relistened++;
        }
      });
    } finally {
      for (const f of pieces) fs.rmSync(f, { force: true });
    }
  }
  // speech no word covers: whisper drops a phrase said twice ("I wanted to share this … I wanted to
  // share this brief" comes out once); each such stretch is decoded again on its own, with the
  // words around it, and its words taken when there are more of them
  for (const [a0, b0] of uncovered(E, words)) {
    const inside = (w: Word) => w.e > a0 - 0.05 && w.s < b0 + 0.05;
    let k0 = words.findIndex(inside);
    if (k0 < 0) k0 = words.findIndex((w) => w.s >= b0);
    if (k0 < 0) k0 = words.length;
    let k1 = k0;
    while (k1 < words.length && words[k1].s < b0 + 0.05) k1++;
    // (one word each side as an anchor)
    const lo = Math.max(0, k0 - 1);
    const hi = Math.min(words.length, k1 + 1);
    const a = Math.max(0, Math.min(a0, lo < words.length ? words[lo].s : a0) - 0.1);
    const b = Math.min(s.dur, Math.max(b0, hi > 0 ? words[hi - 1].e : b0) + 0.15);
    const piece = path.join(d, `relisten-${process.pid}.wav`);
    try {
      await mono16(wav16, piece, a, b - a);
      const h = await transcribe(piece, { model, lang: heard.lang || lang, vad: false });
      const nw = h.words.map((x) => ({ ...x, s: round2(a + x.s), e: round2(a + x.e), relisten: 1 })).filter((x) => x.e > a && x.s < b);
      const conf = nw.length ? nw.reduce((x, y) => x + (y.p ?? 0), 0) / nw.length : 0;
      const got = spliceIn(words, lo, hi, fixWords(nw, sil));
      if (got.length > words.length && conf >= 0.35) {
        words = got;
        relistened++;
      }
    } catch {
      // (the first decode stays)
    } finally {
      fs.rmSync(piece, { force: true });
    }
  }
  words = ordered(words);
  // a restart: after a phrase that stops short and a pause, the speaker says it again, and whisper,
  // with the first try in the same window, leaves the second one's opening out ("I wanted / to
  // share … this brief video"). What follows each such stop (up to 10 s, to the next long pause)
  // is decoded again on its own, one run for all, and taken when it has more words.
  {
    const ph = buildPhrases(words, E);
    const wins: [number, number][] = [];
    ph.forEach((x, i) => {
      const nx = ph[i + 1];
      // (a restart comes after a real stop: a pause of a second or more; a shorter one is a breath inside the take)
      if (!nx || /[.?!]$/.test(x.text.trim()) || nx.s - x.e < 1.0) return;
      let b = nx.e;
      for (let k = i + 2; k < ph.length && ph[k].s - b < 1.5 && ph[k].e - nx.s <= 10; k++) b = ph[k].e;
      if (!wins.some(([a0, b0]) => nx.s < b0 && b > a0)) wins.push([nx.s, b]);
    });
    const pieces = wins.slice(0, 40).map((_, i) => path.join(d, `restart-${process.pid}-${i}.wav`));
    try {
      for (let i = 0; i < pieces.length; i++) await mono16(wav16, pieces[i], Math.max(0, wins[i][0] - 0.4), wins[i][1] - wins[i][0] + 0.6);
      const again = await transcribeMany(pieces, { model, lang: heard.lang || lang, vad: false, prompt }).catch(() => [] as Heard[]);
      // (later windows first: the indexes before them stay put)
      for (let i = again.length - 1; i >= 0; i--) {
        const [a, b] = wins[i];
        const off = Math.max(0, a - 0.4);
        const nw = again[i].words.map((x) => ({ ...x, s: round2(off + x.s), e: round2(off + x.e), relisten: 1 })).filter((x) => x.e > a - 0.35 && x.s < b + 0.1);
        if (!nw.length) continue;
        // (compared, and replaced, over the stretch the new words cover: a decode can stop short of the
        // window's end, its last word then stretched to the end, so that word counts for at most 0.8 s)
        const last = nw[nw.length - 1];
        const A = Math.max(a - 0.35, nw[0].s - 0.3);
        const B = Math.min(b + 0.1, Math.min(last.e, last.s + 0.8) + 0.1);
        let lo = words.findIndex((w) => (w.s + w.e) / 2 > A);
        if (lo < 0) lo = words.length;
        let hi = lo;
        while (hi < words.length && (words[hi].s + words[hi].e) / 2 < B) hi++;
        const conf = nw.reduce((x, y) => x + (y.p ?? 0), 0) / nw.length;
        if (nw.length >= hi - lo + 2 && conf >= 0.4) {
          last.e = Math.max(last.s + 0.05, Math.min(last.e, last.s + 0.8, hi < words.length ? words[hi].s : Infinity));
          words = ordered(spliceIn(words, lo, hi, fixWords(nw, sil), false));
          relistened++;
        }
      }
    } finally {
      for (const f of pieces) fs.rmSync(f, { force: true });
    }
  }
  prog(100, "Grouping");
  return { lang: heard.lang, model, secs: Math.round((Date.now() - t0) / 100) / 10, dur: s.dur, words, phrases: buildPhrases(words, E), floor: E.floor, speech: E.speech, relistened };
}

const envCache = new Map<string, Env>();
export function envOf(p: Project, s: Source): Env | null {
  const f = path.join(srcDir(p, s), "speech16.wav");
  if (!fs.existsSync(f)) return null;
  const key = `${f}:${fs.statSync(f).mtimeMs}`;
  let E = envCache.get(key);
  if (!E) envCache.set(key, (E = envelope(f)));
  return E;
}

/** Waits for the project's speech to text (at most the call's wait). null: done; else the answer to give now. */
async function speechReady(name: string, isMail: () => Promise<boolean>): Promise<Result | null> {
  const p = load(name);
  if (!p.sources.some((s) => s.audio)) return err("the sources have no sound: there is nothing to transcribe");
  if (!installed()) return err("speech to text isn't installed in this chat's image: no transcript, phrase ids or auto; cut by time (look and preview to find the moments)");
  if (p.sources.some((s) => s.audio && !s.speech)) startSpeech(p);
  if (!p.sources.some((s) => s.speech === "queued")) return null;
  const j = await waitJob(name, "speech", isMail);
  if (!j) return err("speech to text didn't start");
  if (j.state === "failed") return err(`speech to text failed: ${j.error}`);
  if (j.state !== "done") return { text: `${progressText(j)}. Call transcript again to wait (it goes on in the background).`, isError: false };
  return null;
}

// ---------------------------------------------------------------- transcript

export async function doTranscript(args: any, isMail: () => Promise<boolean>): Promise<Result> {
  const name = projectName(args.project);
  const wait = await speechReady(name, isMail);
  if (wait) return wait;
  const p = load(name);
  let phs = phrasesOf(p);
  if (args.source) phs = phs.filter((x) => x.src === String(args.source).toUpperCase());
  if (args.from !== undefined || args.to !== undefined) {
    const num = (v: any) => (typeof v === "number" ? v : /^P\d+/.test(String(v)) ? phs.find((x) => x.id === String(v))?.s ?? 0 : Number(String(v).replace(/^(\d+):(\d+(\.\d+)?)$/, (_m, a, b) => String(Number(a) * 60 + Number(b)))));
    const a = args.from !== undefined ? num(args.from) : -1;
    const b = args.to !== undefined ? num(args.to) : Infinity;
    phs = phs.filter((x) => x.e >= a && x.s <= b);
  }
  if (args.find) {
    const want = String(args.find).toLowerCase().split(/\s+/).map(norm).filter(Boolean);
    phs = phs.filter((x) => {
      const t = x.words.map((w) => norm(w.w));
      return want.every((w) => t.includes(w));
    });
  }
  const pl = place(p);
  const lines: string[] = [];
  let curSrc = "";
  let prevEnd = -1;
  const all = phrasesOf(p);
  for (const ph of phs) {
    if (ph.src !== curSrc) {
      const s = p.sources.find((x) => x.id === ph.src)!;
      const sp = speechOf(p, s)!;
      lines.push(`# ${s.id} ${path.basename(s.file)} ${clock(s.dur)}: ${sp.lang}, ${sp.words.length} words, room tone ${Math.round(sp.floor)} dB, speech ${Math.round(sp.speech)} dB${sp.relistened ? `, ${sp.relistened} places heard again` : ""}`);
      curSrc = ph.src;
      prevEnd = -1;
    }
    if (prevEnd >= 0 && ph.s - prevEnd > 1) lines.push(`   -- ${(ph.s - prevEnd).toFixed(1)} s pause --`);
    const base = all.findIndex((x) => x.src === ph.src);
    const flags = ph.flags.map((f) => flagText(f, base)).join(", ");
    const inEdit = pl.some((s) => s.src === ph.src && !s.hold && s.a < ph.e - 0.05 && s.b > ph.s + 0.05);
    lines.push(`${ph.id} ${clock(ph.s)} ${(ph.e - ph.s).toFixed(1)}s ${ph.text}${flags ? `  [${flags}]` : ""}${inEdit ? "" : "  (cut)"}`);
    prevEnd = ph.e;
  }
  if (!phs.length) lines.push(args.find ? `no phrase has "${args.find}"` : "no speech found");
  return { text: `Times are in the source (use phrase ids in ops: they follow the edit).\n${lines.join("\n")}`, isError: false };
}

// ---------------------------------------------------------------- auto

const PAUSES = {
  // (inside a sentence, between sentences, at a change of topic: ranges, the value varies within)
  clean: { in: [0.15, 0.25], sent: [0.3, 0.45], topic: [0.55, 0.85] },
  tight: { in: [0.1, 0.18], sent: [0.22, 0.32], topic: [0.45, 0.7] },
} as const;

type Span = { src: string; s: number; e: number; hi: number; pause: number; ids: string[]; words: Word[] };

/**
 * The standard first edit (3.6), from the sources: dead air at the ends removed, pauses capped,
 * false starts and earlier takes dropped (the last complete take wins), fillers with a clear
 * valley each side removed, punch-ins alternating on jump cuts. Returns the lines of what it did.
 */
export function autoEdit(p: Project, goal: "clean" | "tight" | "as-is"): { lines: string[]; unsure: string[] } {
  const phs = phrasesOf(p);
  const lines: string[] = [];
  const unsure: string[] = [];
  const r = rng(`${p.name}:auto`);
  const range = (x: readonly number[]) => x[0] + (x[1] - x[0]) * r();
  const P = goal === "tight" ? PAUSES.tight : PAUSES.clean;
  const segs: Seg[] = [];
  const before = duration(place(p));
  let dropped = 0;
  for (const s of p.sources) {
    if (s.kind !== "video" && s.kind !== "audio") continue;
    if (s.kind === "audio") continue;
    const mine = phs.filter((x) => x.src === s.id);
    const E = envOf(p, s);
    if (!mine.length || !E) {
      segs.push({ id: `k${segs.length + 1}`, src: s.id, a: 0, b: round3(s.dur) });
      continue;
    }
    // which phrases stay
    const base = phs.indexOf(mine[0]);
    const keep = mine.filter((ph) => {
      if (goal === "as-is") return true;
      const rt = ph.flags.find((f) => f.startsWith("retake->"));
      if (rt) {
        const later = mine[Number(rt.slice(8))];
        lines.push(`dropped ${ph.id} "${short(ph.text)}" (${clock(ph.s)}): a false start, retaken in ${later?.id ?? "a later phrase"}`);
        dropped++;
        return false;
      }
      if (ph.flags.includes("unfinished") && ph.e - ph.s < 2.5 && ph.words.length <= 6) unsure.push(`${ph.id} "${short(ph.text)}" trails off before a long pause: kept (cut it if it's a false start)`);
      return true;
    });
    void base;
    // each kept phrase's span: snapped to the sound, never into a cut word, pauses capped
    const all = mine.flatMap((ph) => ph.words);
    const idx = new Map(all.map((w, i) => [w, i]));
    const spans: Span[] = [];
    keep.forEach((ph, k) => {
      const ws = ph.words;
      const prevKept = keep[k - 1];
      const nextKept = keep[k + 1];
      const i0 = idx.get(ws[0])!;
      const i1 = idx.get(ws[ws.length - 1])!;
      const beforeW = i0 > 0 ? all[i0 - 1] : null;
      const afterW = i1 + 1 < all.length ? all[i1 + 1] : null;
      const contPrev = !!prevKept && !!beforeW && prevKept.words[prevKept.words.length - 1] === beforeW;
      const contNext = !!nextKept && !!afterW && nextKept.words[0] === afterW;
      let st = snapStart(E, ws[0].s);
      let en = snapEnd(E, ws[ws.length - 1].e);
      if (beforeW && !contPrev) st = Math.min(Math.max(st, Math.min(snapEnd(E, beforeW.e) - 0.14, beforeW.e + 0.05) + 0.02), ws[0].s);
      let hi = E.env.length / FPS_ENV;
      const sentEnd = /[.?!]$/.test(ws[ws.length - 1].w);
      if (afterW) {
        hi = Math.max(onset(E, afterW.s), afterW.s - 0.05) - 0.03;
        if (contNext) {
          const nst = snapStart(E, afterW.s);
          const cap = sentEnd ? P.sent[1] : P.in[1];
          if (nst - en <= cap) en = hi = nst;
        }
        en = Math.min(en, hi);
      }
      // a gap over 2 s between kept phrases reads as a change of topic
      const gapNext = nextKept ? nextKept.s - ph.e : 0;
      const pause = goal === "as-is" ? Infinity : gapNext > 2 ? range(P.topic) : sentEnd ? range(P.sent) : range(P.in);
      spans.push({ src: s.id, s: Math.max(0, st), e: Math.max(en, st + 0.1), hi, pause, ids: [ph.id], words: [...ws] });
    });
    // spans that touch run on
    const merged: Span[] = [];
    for (const sp of spans) {
      const m = merged[merged.length - 1];
      if (m && Math.abs(m.e - sp.s) < 0.02) {
        m.e = sp.e;
        m.hi = sp.hi;
        m.pause = sp.pause;
        m.ids.push(...sp.ids);
        m.words.push(...sp.words);
      } else merged.push(sp);
    }
    // fillers with a clear valley each side come out
    const out: Span[] = [];
    for (const m of merged) {
      let cur = { ...m };
      if (goal !== "as-is") {
        for (const w of m.words) {
          if (!FILLERS.has(norm(w.w))) continue;
          const thr = thrOf(E);
          const quiet = (a: number, b: number) => {
            let n = 0;
            for (let t = a; t < b; t += 1 / FPS_ENV) if (envAt(E, t) <= thr) n++;
            return n / FPS_ENV >= 0.05;
          };
          if (quiet(w.s - 0.12, w.s) && quiet(w.e, w.e + 0.12) && w.s > cur.s + 0.1 && w.e < cur.e - 0.1) {
            const a = w.s - 0.03;
            const b = w.e + 0.03;
            out.push({ ...cur, e: a, hi: a, pause: 0 });
            cur = { ...cur, s: b };
            lines.push(`removed the filler "${w.w}" at ${clock(w.s)} (${s.id})`);
          }
        }
      }
      out.push(cur);
    }
    // the pause after each span: into the room tone up to the budget, never into the next word
    for (const m of out) {
      // (at least 0.1 s past the snapped end: a word's quiet last sound, an "s", sits under the line)
      const e = m.pause === Infinity ? m.hi : Math.min(m.e + Math.max(0.1, m.pause - 0.14), m.hi);
      m.e = Math.max(m.s + 3 / p.fps, Math.min(e, s.dur));
      segs.push({ id: `k${segs.length + 1}`, src: s.id, a: round3(m.s), b: round3(m.e) });
    }
  }
  const pauses = goal === "as-is" ? 0 : segs.length;
  p.segs = segs;
  p.counters.k = segs.length;
  // punch-ins on jump cuts: alternate 1.0 and 1.15 (anchored high: the head is never cropped)
  p.ops = p.ops.filter((o) => !(o.op === "zoom" && o.auto));
  if (goal !== "as-is") {
    let level = 0;
    const pl = place(p);
    let n = 0;
    for (let i = 1; i < pl.length; i++) {
      const a = pl[i - 1];
      const b = pl[i];
      if (a.src !== b.src || b.a - a.b < 0.5) {
        level = 0;
        continue;
      }
      level = 1 - level;
      if (!level) continue;
      const src = p.sources.find((x) => x.id === b.src)!;
      const scale = Math.min(1.15, zoomCap(Math.min(src.w, src.h), Math.min(p.W, p.H)));
      p.ops.push({ id: `z${(p.counters.z = (p.counters.z ?? 0) + 1)}`, op: "zoom", from: { src: b.src, t: b.a }, to: { src: b.src, t: round3(b.b - 0.001) }, scale, center: [0.5, round3(0.5 / scale)], ease: 0, auto: true });
      n++;
    }
    if (n) lines.push(`${n} punch-in${n > 1 ? "s" : ""} (1.15×) on jump cuts, every other one, so a cut reads as a change of shot`);
  }
  const after = duration(place(p));
  lines.unshift(`${goal === "as-is" ? "Trimmed the ends" : `Kept ${pauses} stretch${pauses > 1 ? "es" : ""}`}: ${clock(before)} → ${clock(after)} (${secs(before - after)} out${dropped ? `, ${dropped} false start${dropped > 1 ? "s" : ""}` : ""}).`);
  return { lines, unsure };
}

const short = (t: string) => (t.length > 48 ? `${t.slice(0, 45)}…` : t);

export async function doAuto(args: any, isMail: () => Promise<boolean>): Promise<Result> {
  const name = projectName(args.project);
  const goal = String(args.goal ?? "clean");
  if (!["clean", "tight", "as-is"].includes(goal)) fail('goal must be "clean", "tight" or "as-is"');
  const wait = await speechReady(name, isMail);
  if (wait) return wait;
  const p = load(name);
  snapshot(p, `auto ${goal}`);
  const work: Project = structuredClone(p);
  const hadCuts = p.segs.length !== p.sources.filter((s) => s.kind === "video").length;
  const lostCards = p.segs.filter((sg) => p.sources.find((x) => x.id === sg.src)?.kind !== "video").map((sg) => sg.src);
  const res = autoEdit(work, goal as any);
  if (args.captions) {
    const style = String(args.captions);
    if (!["clean", "bold", "keywords"].includes(style)) fail('captions must be "clean", "bold" or "keywords"');
    work.captions = { ...work.captions, mode: work.captions.mode === "off" ? "burn" : work.captions.mode, style: style as any };
    res.lines.push(`captions: ${style}, burned in`);
  }
  work.rev++;
  update(name, (q) => {
    for (const k of ["segs", "ops", "counters", "captions", "rev"] as const) (q as any)[k] = (work as any)[k];
  });
  return {
    text:
      res.lines.join("\n") +
      (res.unsure.length ? `\nNot sure:\n${res.unsure.map((x) => `- ${x}`).join("\n")}` : "") +
      (hadCuts ? "\n(auto starts from the sources: earlier cuts were replaced; your graphics and other ops stay where they were in the footage. undo brings the earlier edit back.)" : "") +
      (lostCards.length ? `\n${[...new Set(lostCards)].join(", ")} (title cards, pictures, inserted clips) left the timeline with it: add them again (auto goes first, then edit).` : "") +
      "\nLook at the joins (look at a few cut points, or preview) before you render.",
    isError: false,
  };
}

// ---------------------------------------------------------------- the listen-back check

/** The same word as two decodes spell it: equal, an ending more or less ("discussion"/"discussions"), or one letter apart in a long word. */
export function sameWord(a: string, b: string): boolean {
  if (a === b) return true;
  const n = Math.min(a.length, b.length);
  if (n >= 4 && Math.abs(a.length - b.length) <= 2 && (a.startsWith(b) || b.startsWith(a))) return true;
  if (n < 5 || Math.abs(a.length - b.length) > 1) return false;
  // (one edit apart)
  let i = 0;
  while (i < n && a[i] === b[i]) i++;
  if (a.length === b.length) return a.slice(i + 1) === b.slice(i + 1);
  return a.length > b.length ? a.slice(i + 1) === b.slice(i) : a.slice(i) === b.slice(i + 1);
}

/**
 * No clipped words: the render's sound transcribed again (small, with VAD) and compared with the
 * words the edit keeps. A kept stretch whose first or last word isn't heard is a clipped cut:
 * a warning; blocking when a second decode of just that stretch (no VAD) misses it too.
 */
export async function listenBack(p: Project, pl: Placed[], file: string, tmp: string): Promise<Check | null> {
  if (!installed()) return null;
  const { spokenWords } = await import("./captions.ts");
  const kept = spokenWords(p, pl);
  if (kept.length < 3) return null;
  const wav = path.join(tmp, `listen-${process.pid}.wav`);
  await mono16(file, wav);
  let heard: Heard;
  try {
    heard = await transcribe(wav, { model: "small", lang: speechLang(p) });
  } catch (e: any) {
    fs.rmSync(wav, { force: true });
    return { name: "Clipped words", ok: true, blocking: false, text: `not checked: ${e.message}` };
  }
  // the edges of kept stretches: where a cut joins two places of a source
  const edges: { w: string; t: number; at: "start" | "end" }[] = [];
  for (let i = 0; i < kept.length; i++) {
    const w = kept[i];
    const prev = kept[i - 1];
    const next = kept[i + 1];
    const seg = pl.find((s) => w.a >= s.t0 - 1e-6 && w.a < s.t1);
    if (!seg) continue;
    if (!prev || prev.b < seg.t0 - 1e-6 || !(prev.a >= seg.t0 - 1e-6)) edges.push({ w: w.w, t: w.a, at: "start" });
    if (!next || next.a >= seg.t1 - 1e-6) edges.push({ w: w.w, t: w.b, at: "end" });
  }
  const near = (h: Heard, w: string, t: number, off = 0) => h.words.some((x) => sameWord(norm(x.w), norm(w)) && Math.abs(off + (x.s + x.e) / 2 - t) < 1.2);
  const missing = edges.filter((e) => norm(e.w).length > 0 && !near(heard, e.w, e.t));
  const confirmed: typeof missing = [];
  for (const m of missing.slice(0, 12)) {
    const a = Math.max(0, m.t - 2);
    const piece = path.join(tmp, `listen2-${process.pid}.wav`);
    try {
      await mono16(wav, piece, a, 4);
      const h2 = await transcribe(piece, { model: "small", lang: speechLang(p), vad: false });
      if (!near(h2, m.w, m.t, a)) confirmed.push(m);
    } catch {
      // (unconfirmed)
    } finally {
      fs.rmSync(piece, { force: true });
    }
  }
  fs.rmSync(wav, { force: true });
  const list = (l: typeof missing) => l.slice(0, 6).map((m) => `"${m.w}" at ${clock(m.t)} (${m.at === "start" ? "a stretch's first word" : "its last word"})`).join(", ");
  if (confirmed.length) return { name: "Clipped words", ok: false, blocking: true, text: `not heard in the render, twice: ${list(confirmed)}. Move the cut (a phrase id ends at its word; exact: true is off by default)`, at: confirmed.map((m) => m.t) };
  if (missing.length) return { name: "Clipped words", ok: false, blocking: false, text: `heard only on a second listen: ${list(missing)} (likely fine; look and listen with preview)`, at: missing.map((m) => m.t) };
  return { name: "Clipped words", ok: true, blocking: false, text: `all ${edges.length} cut edges' words heard in the render` };
}

const speechLang = (p: Project) => {
  for (const s of p.sources) {
    const sp = speechOf(p, s);
    if (sp?.lang) return sp.lang;
  }
  return "auto";
};

void readJob;
void run;
export type { Phrase };
