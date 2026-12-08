// audio: what a piece of music does over time, for a video cut to it. Beats and bars (where
// cuts, entrances and accents land), onsets (hits between beats), energy and its bass, mid and
// treble (what visuals pulse with), and sections and drops (where the video's chapters change).
// In-house, no dependencies: ffmpeg decodes, the rest is a small FFT, spectral flux, tempo by
// autocorrelation and beat tracking by dynamic programming (Ellis 2007, as librosa does it).
//
// The model can't hear: these numbers are how it knows the music. The same decoded file serves
// the analysis and the final video's sound, so the times line up (an MP3's encoder delay is the
// same in both).

import { spawn } from "node:child_process";
import fs from "node:fs";

export const SR = 22050; // analysis sample rate
const N = 2048; // FFT frame (93 ms)
const HOP = 512; // 23.2 ms: ~43 analysis frames a second

export type Section = { start: number; end: number; energy: number; level: "low" | "mid" | "high" };
export type Analysis = {
  duration: number;
  bpm: number;
  beatInterval: number;
  beats: number[]; // seconds
  downbeats: number[]; // the first beat of each bar (4/4 assumed)
  onsets: { t: number; strength: number }[]; // hits, strongest first in strength (0-1)
  envelope: { hop: number; energy: number[]; low: number[]; mid: number[]; high: number[] }; // 0-1, every `hop` s
  spectrum: { hop: number; bands: number; data: number[] }; // BANDS log-spaced bands (40 Hz-11 kHz), 0-1, frame after frame
  sections: Section[];
  drops: number[]; // where the energy jumps up (a drop, a chorus coming in), on a downbeat
  confidence: number; // 0-1: how clearly the music has a steady beat
};

// (at most this much of a file is decoded: a video's music is up to 10 minutes)
const MAX_DECODE = 900;

/** Decoded mono samples at SR (the first 15 minutes at most). */
export function decode(file: string): Promise<Float32Array> {
  return new Promise((resolve, reject) => {
    const ff = spawn("ffmpeg", ["-hide_banner", "-loglevel", "error", "-i", file, "-t", String(MAX_DECODE), "-ac", "1", "-ar", String(SR), "-f", "f32le", "-"], { stdio: ["ignore", "pipe", "pipe"] });
    const chunks: Buffer[] = [];
    let err = "";
    ff.stdout!.on("data", (d: Buffer) => chunks.push(d));
    ff.stderr!.on("data", (d) => (err += d));
    ff.on("error", reject);
    ff.on("close", (code) => {
      if (code !== 0) return reject(new Error(`ffmpeg couldn't decode ${file}: ${err.trim().slice(-300)}`));
      // (one copy into a fresh, aligned buffer; the platform is little-endian like f32le)
      const b = Buffer.concat(chunks);
      const out = new Float32Array(b.length >> 2);
      new Uint8Array(out.buffer).set(b.subarray(0, out.length * 4));
      resolve(out);
    });
  });
}

// ---- spectrum ----

function fft(re: Float64Array, im: Float64Array) {
  const n = re.length;
  for (let i = 1, j = 0; i < n; i++) {
    let bit = n >> 1;
    for (; j & bit; bit >>= 1) j ^= bit;
    j ^= bit;
    if (i < j) {
      [re[i], re[j]] = [re[j], re[i]];
      [im[i], im[j]] = [im[j], im[i]];
    }
  }
  for (let len = 2; len <= n; len <<= 1) {
    const ang = (-2 * Math.PI) / len;
    const wr = Math.cos(ang);
    const wi = Math.sin(ang);
    for (let i = 0; i < n; i += len) {
      let cr = 1;
      let ci = 0;
      for (let k = 0; k < len / 2; k++) {
        const a = i + k;
        const b = a + len / 2;
        const tr = re[b] * cr - im[b] * ci;
        const ti = re[b] * ci + im[b] * cr;
        re[b] = re[a] - tr;
        im[b] = im[a] - ti;
        re[a] += tr;
        im[a] += ti;
        const nr = cr * wr - ci * wi;
        ci = cr * wi + ci * wr;
        cr = nr;
      }
    }
  }
}

type Frames = { flux: Float64Array; rms: Float64Array; low: Float64Array; mid: Float64Array; high: Float64Array; bands: Float64Array[] };
export const BANDS = 24;

function spectralFrames(x: Float32Array): Frames {
  const count = Math.max(1, Math.floor((x.length - N) / HOP) + 1);
  const win = new Float64Array(N).map((_, i) => 0.5 - 0.5 * Math.cos((2 * Math.PI * i) / N));
  const bins = N / 2;
  const hz = SR / N;
  const lowTo = Math.round(150 / hz);
  const midTo = Math.round(2000 / hz);
  const highTo = Math.round(8000 / hz);
  const f: Frames = { flux: new Float64Array(count), rms: new Float64Array(count), low: new Float64Array(count), mid: new Float64Array(count), high: new Float64Array(count), bands: [] };
  // band edges, log-spaced
  const edges = Array.from({ length: BANDS + 1 }, (_, i) => Math.max(1, Math.round((40 * Math.pow(11000 / 40, i / BANDS)) / hz)));
  for (let i = 1; i < edges.length; i++) if (edges[i] <= edges[i - 1]) edges[i] = edges[i - 1] + 1;
  for (let b = 0; b < BANDS; b++) f.bands.push(new Float64Array(count));
  let prev = new Float64Array(bins);
  const re = new Float64Array(N);
  const im = new Float64Array(N);
  for (let k = 0; k < count; k++) {
    const o = k * HOP;
    let sq = 0;
    for (let i = 0; i < N; i++) {
      const v = x[o + i] ?? 0;
      re[i] = v * win[i];
      im[i] = 0;
      sq += v * v;
    }
    f.rms[k] = Math.sqrt(sq / N);
    fft(re, im);
    const mag = new Float64Array(bins);
    let flux = 0;
    let lo = 0;
    let mi = 0;
    let hi = 0;
    for (let b = 1; b < bins; b++) {
      const m = Math.log1p(1000 * Math.hypot(re[b], im[b]) / N);
      mag[b] = m;
      if (b <= highTo) {
        const d = m - prev[b];
        if (d > 0) flux += d * (b <= lowTo ? 1.5 : 1); // (kicks weigh a little more)
      }
      if (b <= lowTo) lo += m;
      else if (b <= midTo) mi += m;
      else if (b <= highTo) hi += m;
    }
    for (let b = 0; b < BANDS; b++) {
      let sum = 0;
      for (let i = edges[b]; i < edges[b + 1] && i < bins; i++) sum += mag[i];
      f.bands[b][k] = sum / (edges[b + 1] - edges[b]);
    }
    f.flux[k] = flux;
    f.low[k] = lo / lowTo;
    f.mid[k] = mi / (midTo - lowTo);
    f.high[k] = hi / (highTo - midTo);
    prev = mag;
  }
  return f;
}

// ---- helpers ----

function movingAvg(a: Float64Array, half: number): Float64Array {
  const out = new Float64Array(a.length);
  let s = 0;
  let l = 0;
  let r = -1;
  for (let i = 0; i < a.length; i++) {
    const want0 = Math.max(0, i - half);
    const want1 = Math.min(a.length - 1, i + half);
    while (r < want1) s += a[++r];
    while (l < want0) s -= a[l++];
    out[i] = s / (r - l + 1);
  }
  return out;
}

function normalize(a: Float64Array, pct = 0.98): Float64Array {
  const sorted = Float64Array.from(a).sort();
  const top = sorted[Math.floor((sorted.length - 1) * pct)] || 1;
  const lo = sorted[Math.floor((sorted.length - 1) * 0.02)] || 0;
  return a.map((v) => Math.max(0, Math.min(1, (v - lo) / (top - lo || 1))));
}

const r3 = (v: number) => Math.round(v * 1000) / 1000;

// ---- tempo and beats ----

/** The onset strength envelope: flux above its local mean, so a loud passage isn't all onsets. */
function onsetEnvelope(fr: Frames): Float64Array {
  const local = movingAvg(fr.flux, 8);
  const env = fr.flux.map((v, i) => Math.max(0, v - local[i]));
  const sorted = Float64Array.from(env).sort();
  const scale = sorted[Math.floor(sorted.length * 0.99)] || 1;
  return env.map((v) => v / scale);
}

/** The beat period in analysis frames: autocorrelation, weighted toward 120 BPM (log-Gaussian, one octave). */
function tempo(env: Float64Array): { period: number; confidence: number } {
  const fps = SR / HOP;
  const minLag = Math.floor((60 / 200) * fps);
  const maxLag = Math.ceil((60 / 55) * fps);
  const acLen = maxLag * 2 + 2;
  const n = env.length;
  const mean = env.reduce((s, v) => s + v, 0) / n;
  const x = env.map((v) => v - mean);
  const ac = new Float64Array(acLen + 1);
  for (let lag = minLag - 1; lag <= acLen; lag++) {
    let s = 0;
    for (let i = lag; i < n; i++) s += x[i] * x[i - lag];
    ac[lag] = s / (n - lag);
  }
  let best = minLag;
  let bestScore = -Infinity;
  let total = 0;
  for (let lag = minLag; lag <= maxLag; lag++) {
    const bpm = (60 * fps) / lag;
    const prior = Math.exp(-0.5 * Math.log2(bpm / 120) ** 2);
    const score = ac[lag] * prior;
    if (ac[lag] > 0) total += ac[lag];
    if (score > bestScore) {
      bestScore = score;
      best = lag;
    }
  }
  // Off-beat hats make double time look as likely: past 145 BPM, the slower tempo wins when the
  // period twice as long is about as strong (most music people cut videos to is 70-145 BPM).
  if ((60 * fps) / best > 145 && best * 2 <= acLen - 1 && ac[best * 2] >= 0.6 * ac[best]) {
    let b2 = best * 2;
    for (const l of [b2 - 1, b2 + 1]) if (ac[l] > ac[b2]) b2 = l;
    best = b2;
  }
  // sub-frame period: a parabola through the peak
  const a = ac[best - 1];
  const b = ac[best];
  const c = ac[best + 1];
  const shift = a - 2 * b + c !== 0 ? (0.5 * (a - c)) / (a - 2 * b + c) : 0;
  const peakShare = total > 0 ? Math.max(0, ac[best]) / (total / ((maxLag - minLag) / 4)) : 0;
  return { period: best + Math.max(-0.5, Math.min(0.5, shift)), confidence: Math.max(0, Math.min(1, peakShare)) };
}

/** Beats: the frames that best fit both the onsets and a steady period (dynamic programming). */
function trackBeats(env: Float64Array, period: number, tightness = 100): number[] {
  const n = env.length;
  const score = new Float64Array(n);
  const back = new Int32Array(n).fill(-1);
  const lo = Math.round(period / 2);
  const hi = Math.round(period * 2);
  for (let i = 0; i < n; i++) {
    let best = 0;
    let arg = -1;
    for (let p = i - hi; p <= i - lo; p++) {
      if (p < 0) continue;
      const d = Math.log((i - p) / period);
      const s = score[p] - tightness * d * d;
      if (arg < 0 || s > best) {
        best = s;
        arg = p;
      }
    }
    // (a chain only through predecessors that help: one that costs more than it brings starts afresh)
    if (arg >= 0 && best <= 0) arg = -1;
    score[i] = env[i] + (arg >= 0 ? best : 0);
    back[i] = arg;
  }
  // end on the best-scoring frame among the last period's
  let end = n - 1;
  for (let i = Math.max(0, n - Math.round(period)); i < n; i++) if (score[i] > score[end]) end = i;
  let beats: number[] = [];
  for (let i = end; i >= 0; i = back[i]) beats.push(i);
  beats.reverse();
  // each beat on its onset's peak, between frames (a parabola): ~5 ms, not half a frame
  beats = beats.map((b) => {
    let m = b;
    for (let k = Math.max(1, b - 2); k <= Math.min(n - 2, b + 2); k++) if (env[k] > env[m]) m = k;
    if (m <= 0 || m >= n - 1) return m;
    const a = env[m - 1];
    const c = env[m + 1];
    const d = a - 2 * env[m] + c;
    return d !== 0 ? m + Math.max(-0.5, Math.min(0.5, (0.5 * (a - c)) / d)) : m;
  });
  // drop weak beats at the edges (silence before the music starts, a fade at the end)
  const strengths = beats.map((b) => localMax(env, Math.round(b), 2));
  const med = [...strengths].sort((x, y) => x - y)[Math.floor(strengths.length / 2)] || 0;
  let s = 0;
  let e = beats.length;
  while (s < e && strengths[s] < med * 0.2) s++;
  while (e > s && strengths[e - 1] < med * 0.2) e--;
  return beats.slice(s, e);
}

function localMax(a: Float64Array, i: number, r: number): number {
  let m = 0;
  for (let k = Math.max(0, i - r); k <= Math.min(a.length - 1, i + r); k++) m = Math.max(m, a[k]);
  return m;
}

/** How much the bass and the loudness rise across each beat (the beat after it against the one before). */
function rises(beats: number[], low: Float64Array, rms: Float64Array, period: number): number[] {
  const lowN = normalize(movingAvg(low, 2));
  const rmsN = normalize(movingAvg(rms, 2));
  const w = Math.max(2, Math.round(period)); // (one beat: where the change starts, not where it peaks)
  const mean = (a: Float64Array, i0: number, i1: number) => {
    let s = 0;
    let n = 0;
    for (let i = Math.max(0, i0); i < Math.min(a.length, i1); i++) (s += a[i]), n++;
    return n ? s / n : 0;
  };
  return beats.map((b, k) => {
    const i = Math.round(b);
    // (whole windows only, and not the first or last beats: the music starting or stopping isn't a rise)
    if (k < 1 || k > beats.length - 3 || i - w < 0 || i + w > lowN.length) return 0;
    const lo = mean(lowN, i, i + w) - mean(lowN, i - w, i);
    const en = mean(rmsN, i, i + w) - mean(rmsN, i - w, i);
    return (lo + en) / 2;
  });
}

/** The bar's first beat: the phase (of 4) where the music's rises land (a new part, a drop: on a
 * downbeat, a pickup aside), else the one where the bass and the onsets are strongest. */
function downbeatPhase(beats: number[], env: Float64Array, low: Float64Array, rise: number[]): number {
  const byPhase = [0, 0, 0, 0];
  for (let i = 0; i < rise.length; i++) byPhase[i % 4] += Math.max(0, rise[i] - 0.12); // (clear rises only: a new part, not a louder hit)
  const order = [0, 1, 2, 3].sort((a, b) => byPhase[b] - byPhase[a]);
  if (byPhase[order[0]] > 0.12 && byPhase[order[0]] >= 1.5 * byPhase[order[1]]) return order[0];
  const lowN = normalize(low);
  let best = 0;
  let bestS = -Infinity;
  for (let ph = 0; ph < 4; ph++) {
    let s = 0;
    let c = 0;
    for (let i = ph; i < beats.length; i += 4) {
      s += localMax(env, Math.round(beats[i]), 1) + 1.5 * localMax(lowN, Math.round(beats[i]), 1);
      c++;
    }
    if (c && s / c > bestS) {
      bestS = s / c;
      best = ph;
    }
  }
  return best;
}

function peakPick(env: Float64Array, fps: number): { t: number; strength: number }[] {
  const out: { t: number; strength: number }[] = [];
  const avg = movingAvg(env, 10);
  for (let i = 2; i < env.length - 2; i++) {
    const v = env[i];
    if (v < 0.15 || v < avg[i] + 0.08) continue;
    if (v >= env[i - 1] && v > env[i + 1] && v >= env[i - 2] && v >= env[i + 2]) {
      if (out.length && i / fps - out[out.length - 1].t < 0.07) continue;
      out.push({ t: r3(i / fps), strength: r3(Math.min(1, v)) });
    }
  }
  return out;
}

/** Sections: where the smoothed energy changes level for long, snapped to downbeats; drops: downbeats
 * where the bass and the loudness jump. */
function sections(energy: Float64Array, fps: number, downbeats: number[], duration: number, dropAt: number[]): { sections: Section[]; drops: number[] } {
  const smooth = movingAvg(energy, Math.round(fps * 1.5));
  const at = (t: number) => smooth[Math.min(smooth.length - 1, Math.max(0, Math.round(t * fps)))] ?? 0;
  const cuts: number[] = [];
  const drops: number[] = [];
  // candidates: downbeats where the next 2 s differ from the last 2 s by a lot
  const diffs = downbeats.map((d) => {
    let before = 0;
    let after = 0;
    let n = 0;
    for (let k = 1; k <= 8; k++) {
      before += at(d - k * 0.25);
      after += at(d + k * 0.25);
      n++;
    }
    return { t: d, d: (after - before) / n };
  });
  const strongest = [...diffs].sort((a, b) => Math.abs(b.d) - Math.abs(a.d));
  for (const c of strongest) {
    if (Math.abs(c.d) < 0.12) break;
    if (cuts.some((t) => Math.abs(t - c.t) < 6)) continue;
    if (c.t < 2 || c.t > duration - 2) continue;
    cuts.push(c.t);
  }
  for (const d of dropAt) {
    if (d < 1.5 || d > duration - 2 || drops.some((x) => Math.abs(x - d) < 6)) continue;
    drops.push(r3(d));
    // (a drop starts a section)
    if (!cuts.some((t) => Math.abs(t - d) < 0.05)) {
      const near = cuts.findIndex((t) => Math.abs(t - d) < 3);
      if (near >= 0) cuts[near] = d;
      else cuts.push(d);
    }
  }
  cuts.sort((a, b) => a - b);
  const bounds = [0, ...cuts, duration];
  const out: Section[] = [];
  for (let i = 0; i + 1 < bounds.length; i++) {
    const s = bounds[i];
    const e = bounds[i + 1];
    let sum = 0;
    let c = 0;
    for (let t = s; t < e; t += 0.1) {
      sum += at(t);
      c++;
    }
    const en = c ? sum / c : 0;
    out.push({ start: r3(s), end: r3(e), energy: r3(en), level: en > 0.6 ? "high" : en > 0.35 ? "mid" : "low" });
  }
  return { sections: out, drops: drops.sort((a, b) => a - b) };
}

export function analyzeSamples(x: Float32Array): Analysis {
  const fps = SR / HOP;
  const duration = x.length / SR;
  // (too short to hear a beat in: a click, a sting)
  if (duration < 3) throw new Error(`the audio is ${duration.toFixed(1)} s long: too short to find its beat (3 s at least)`);
  const fr = spectralFrames(x);
  const env = onsetEnvelope(fr);
  const { period, confidence } = tempo(env);
  const beatFrames = trackBeats(env, period);
  // (a frame's time is its window's centre)
  const centre = N / 2 / SR;
  const beats = beatFrames.map((b) => r3(b / fps + centre));
  const rise = rises(beatFrames, fr.low, fr.rms, period);
  const phase = downbeatPhase(beatFrames, env, fr.low, rise);
  const downbeats = beats.filter((_, i) => i % 4 === phase);
  // drops: downbeats with a big rise, the biggest first
  const dropAt = beats.map((b, i) => ({ b, r: rise[i], i })).filter((x) => x.i % 4 === phase && x.r > 0.18).sort((a, b) => b.r - a.r).map((x) => x.b);
  const energy = normalize(movingAvg(fr.rms, 2));
  const low = normalize(movingAvg(fr.low, 2));
  const mid = normalize(movingAvg(fr.mid, 2));
  const high = normalize(movingAvg(fr.high, 2));
  const { sections: secs, drops } = sections(energy, fps, downbeats, duration, dropAt);
  const onsets = peakPick(env, fps).map((o) => ({ t: r3(o.t + centre), strength: o.strength }));
  // the envelope, at 1/30 s: what visuals read (shifted to window centres)
  const hop = 1 / 30;
  const sample = (a: Float64Array) => {
    const out: number[] = [];
    for (let t = 0; t < duration; t += hop) out.push(r3(a[Math.min(a.length - 1, Math.max(0, Math.round((t - centre) * fps)))] ?? 0));
    return out;
  };
  const bpm = (60 * fps) / period;
  const bandsN = fr.bands.map((b) => normalize(movingAvg(b, 1), 0.995));
  const spec: number[] = [];
  for (let t = 0; t < duration; t += hop) {
    const k = Math.min(fr.rms.length - 1, Math.max(0, Math.round((t - centre) * fps)));
    for (let b = 0; b < BANDS; b++) spec.push(Math.round(bandsN[b][k] * 100) / 100);
  }
  return {
    duration: r3(duration),
    bpm: Math.round(bpm * 10) / 10,
    beatInterval: r3(60 / bpm),
    beats,
    downbeats,
    onsets,
    envelope: { hop: r3(hop), energy: sample(energy), low: sample(low), mid: sample(mid), high: sample(high) },
    spectrum: { hop: r3(hop), bands: BANDS, data: spec },
    sections: secs,
    drops,
    confidence: r3(confidence),
  };
}

export async function analyze(file: string): Promise<Analysis> {
  return analyzeSamples(await decode(file));
}

/** A short summary a model reads: tempo, bars, sections, drops, the first beats. */
export function summary(a: Analysis): string {
  const t = (s: number) => `${s.toFixed(2)} s`;
  const bar = (s: number) => {
    const i = a.downbeats.findIndex((d) => Math.abs(d - s) < 0.05);
    return i >= 0 ? ` (bar ${i + 1})` : "";
  };
  const lines = [
    `${a.duration.toFixed(1)} s, ${a.bpm} BPM (a beat every ${a.beatInterval.toFixed(3)} s, a bar of 4 every ${(a.beatInterval * 4).toFixed(2)} s), beat confidence ${a.confidence.toFixed(2)}${a.confidence < 0.25 ? " (weak: the music has no clear steady beat; cut on onsets and sections instead)" : ""}.`,
    `${a.beats.length} beats from ${t(a.beats[0] ?? 0)}, ${a.downbeats.length} bars; downbeats: ${a.downbeats.slice(0, 12).map((d) => d.toFixed(2)).join(", ")}${a.downbeats.length > 12 ? ", …" : ""}.`,
    `Sections: ${a.sections.map((s) => `${t(s.start)}–${t(s.end)} ${s.level}${bar(s.start)}`).join("; ")}.`,
    a.drops.length ? `Drops (energy jumps up): ${a.drops.map((d) => t(d) + bar(d)).join(", ")}.` : "No drop: the energy doesn't jump.",
    `Strongest hits: ${[...a.onsets].sort((x, y) => y.strength - x.strength).slice(0, 8).sort((x, y) => x.t - y.t).map((o) => o.t.toFixed(2)).join(", ")}.`,
  ];
  return lines.join("\n");
}

// (the CLI's own: node audio.ts file.mp3 prints the summary and writes file.beats.json)
if (import.meta.url === `file://${process.argv[1]}`) {
  const f = process.argv[2];
  const a = await analyze(f);
  fs.writeFileSync(f.replace(/\.[^.]+$/, "") + ".beats.json", JSON.stringify(a));
  console.log(summary(a));
}
