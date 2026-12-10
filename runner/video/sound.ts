// switchboard_video: the sound, made in one pass over the whole timeline and muxed with the
// picture (in one graph with the video, ffmpeg ended with the video and dropped what the
// loudness and noise filters still held: the prototype lost its last 3 s).
//
// The timeline's sound is assembled here, sample by sample, from each source's PCM (made on the
// file's timestamps at ingest): each segment takes exactly the samples of its frames, so sound and
// picture are cut at the same instants however many cuts there are (the prototype drifted half a
// second). Joins between stretches that don't continue each other get a 12 ms equal-power
// crossfade (no click, no gap). Then the clean-up chain, the music under it, a limiter at
// −1.5 dBTP before the loudness pass (without it the prototype landed at −15.4 LUFS) and a
// two-pass loudnorm to −14 LUFS.

import fs from "node:fs";
import path from "node:path";
import { ffmpeg, run, lastLines, safeIn, fail } from "./media.ts";
import { opRange, type Placed, type Project, type Source } from "./project.ts";

export const RATE = 48000;
const CH = 2;
const BPS = CH * 2; // bytes a sample frame (s16 stereo)
const XFADE = 576; // 12 ms

// ---------------------------------------------------------------- WAV files

export type Wav = { fd: number; data: number; frames: number; file: string };

/** Opens a 16-bit stereo 48 kHz WAV (RIFF or RF64) for reading by sample. */
export function openWav(file: string): Wav {
  const fd = fs.openSync(file, "r");
  const head = Buffer.alloc(4096);
  const got = fs.readSync(fd, head, 0, head.length, 0);
  const id = head.toString("ascii", 0, 4);
  if ((id !== "RIFF" && id !== "RF64") || head.toString("ascii", 8, 12) !== "WAVE") {
    fs.closeSync(fd);
    throw new Error(`${file} isn't a WAV file`);
  }
  let pos = 12;
  let big = 0;
  let data = -1;
  let size = 0;
  while (pos + 8 <= got) {
    const cid = head.toString("ascii", pos, pos + 4);
    const len = head.readUInt32LE(pos + 4);
    if (cid === "ds64") big = Number(head.readBigUInt64LE(pos + 16));
    if (cid === "fmt ") {
      const ch = head.readUInt16LE(pos + 10);
      const rate = head.readUInt32LE(pos + 12);
      const bits = head.readUInt16LE(pos + 22);
      if (ch !== CH || rate !== RATE || bits !== 16) {
        fs.closeSync(fd);
        throw new Error(`${file} is ${ch} ch ${rate} Hz ${bits} bit, not 2 ch 48 kHz 16 bit`);
      }
    }
    if (cid === "data") {
      data = pos + 8;
      size = len === 0xffffffff && big ? big : len;
      break;
    }
    pos += 8 + len + (len & 1);
  }
  if (data < 0) {
    fs.closeSync(fd);
    throw new Error(`${file} has no sound data`);
  }
  const real = fs.fstatSync(fd).size - data;
  return { fd, data, frames: Math.floor(Math.min(size || real, real) / BPS), file };
}

/** n sample frames from sample frame at (silence outside the file), as Int16 interleaved. */
export function readFrames(w: Wav, at: number, n: number): Int16Array {
  const out = new Int16Array(n * CH);
  const a = Math.max(0, at);
  const b = Math.min(w.frames, at + n);
  if (b > a) {
    const buf = Buffer.alloc((b - a) * BPS);
    fs.readSync(w.fd, buf, 0, buf.length, w.data + a * BPS);
    const src = new Int16Array(buf.buffer, buf.byteOffset, buf.length / 2);
    out.set(src, (a - at) * CH);
  }
  return out;
}

function wavHeader(frames: number): Buffer {
  const bytes = frames * BPS;
  const h = Buffer.alloc(44);
  h.write("RIFF", 0, "ascii");
  h.writeUInt32LE(Math.min(0xffffffff, 36 + bytes), 4);
  h.write("WAVE", 8, "ascii");
  h.write("fmt ", 12, "ascii");
  h.writeUInt32LE(16, 16);
  h.writeUInt16LE(1, 20);
  h.writeUInt16LE(CH, 22);
  h.writeUInt32LE(RATE, 24);
  h.writeUInt32LE(RATE * BPS, 28);
  h.writeUInt16LE(BPS, 32);
  h.writeUInt16LE(16, 34);
  h.write("data", 36, "ascii");
  h.writeUInt32LE(Math.min(0xffffffff, bytes), 40);
  return h;
}

/** A WAV written in order, chunk by chunk (never the whole sound in memory). */
export class WavOut {
  fd: number;
  frames = 0;
  file: string;
  constructor(file: string) {
    this.file = file;
    fs.mkdirSync(path.dirname(file), { recursive: true });
    this.fd = fs.openSync(file, "w");
    fs.writeSync(this.fd, wavHeader(0));
  }
  write(s: Int16Array) {
    fs.writeSync(this.fd, Buffer.from(s.buffer, s.byteOffset, s.byteLength));
    this.frames += s.length / CH;
  }
  silence(n: number) {
    const chunk = new Int16Array(Math.min(n, RATE) * CH);
    while (n > 0) {
      const k = Math.min(n, RATE);
      this.write(k === chunk.length / CH ? chunk : chunk.subarray(0, k * CH));
      n -= k;
    }
  }
  close() {
    fs.writeSync(this.fd, wavHeader(this.frames), 0, 44, 0);
    fs.closeSync(this.fd);
  }
}

// ---------------------------------------------------------------- the timeline's sound

const sampleAt = (t: number) => Math.round(t * RATE);

/** Whether segment b plays on from where segment a stopped (no join to smooth). */
const continues = (a: Placed, b: Placed) => !a.hold && !b.hold && a.src === b.src && (a.rate || 1) === (b.rate || 1) && Math.abs(a.b - b.a) < 0.002;

type Gain = { a: number; b: number; gain: number; beep: boolean };

/** Gains over ranges of the edit (volume ops), as sample ranges, with 10 ms ramps. */
function gainsOf(p: Project, pl: Placed[]): Gain[] {
  const out: Gain[] = [];
  for (const o of p.ops) {
    if (o.op !== "volume" && !(o.op === "voice" && o.replace)) continue;
    const r = opRange(pl, o);
    if (!r) continue;
    out.push({ a: sampleAt(r[0]), b: sampleAt(r[1]), gain: o.op === "voice" || o.mute || o.beep ? 0 : Math.pow(10, (o.gain ?? 0) / 20), beep: !!o.beep });
  }
  return out;
}

/**
 * Writes the timeline's sound (before clean-up) to out, a second at a time (never a whole take in
 * memory): each segment's samples; sped-up stretches made by ffmpeg (pitch kept); every join
 * between stretches that don't continue each other an equal-power crossfade of 12 ms centred on
 * the cut (each side read 6 ms past its edge, so the length is exact); volume ops applied.
 * Returns its length in samples.
 */
export async function assemble(p: Project, pl: Placed[], out: string, tmp: string, range?: [number, number], onErr?: (s: string) => void): Promise<number> {
  const opened = new Map<string, Wav>();
  const temps: string[] = [];
  const wavOf = (file: string | undefined): Wav | null => {
    if (!file || !fs.existsSync(file)) return null;
    let w = opened.get(file);
    if (!w) opened.set(file, (w = openWav(file)));
    return w;
  };
  // a reader per segment: n samples from off (samples from the segment's start; may run past either end)
  type Reader = (off: number, n: number) => Int16Array;
  const readers = new Map<number, Reader>();
  const readerOf = async (i: number): Promise<Reader> => {
    let r = readers.get(i);
    if (r) return r;
    const s0 = pl[i];
    const own = p.sources.find((x) => x.id === s0.src);
    // a synced clip's sound comes from the other recording, at its offset
    const from = own?.soundFrom ? p.sources.find((x) => x.id === own.soundFrom!.src) : null;
    const src = from ?? own;
    const s = from ? { ...s0, a: s0.a + own!.soundFrom!.offset, b: s0.b + own!.soundFrom!.offset } : s0;
    const rate = s.rate || 1;
    if (s.hold || !src?.wav) r = (_o, n) => new Int16Array(n * CH);
    else if (rate !== 1) {
      const f = await stretched(s, src, tmp, onErr);
      if (f) temps.push(f);
      const w = f ? wavOf(f) : null;
      r = w ? (o, n) => readFrames(w, o, n) : (_o, n) => new Int16Array(n * CH);
    } else {
      const w = wavOf(src.wav);
      const at = sampleAt(s.a);
      r = w ? (o, n) => readFrames(w, at + o, n) : (_o, n) => new Int16Array(n * CH);
    }
    readers.set(i, r);
    return r;
  };
  const gains = gainsOf(p, pl);
  const w = new WavOut(out);
  const total = sampleAt(pl.length ? pl[pl.length - 1].t1 : 0);
  const start = range ? Math.max(0, sampleAt(range[0])) : 0;
  const end = range ? Math.min(total, sampleAt(range[1])) : total;
  /** Writes buf (timeline samples from t) clipped to the range, gains applied. */
  const emit = (buf: Int16Array, t: number) => {
    const n = buf.length / CH;
    const a = Math.max(t, start);
    const b = Math.min(t + n, end);
    if (b <= a) return;
    const part = a === t && b === t + n ? buf : buf.subarray((a - t) * CH, (b - t) * CH);
    applyGains(part, a, gains);
    w.write(part);
  };
  try {
    // the half-fade at each join (0: the segments continue each other)
    const half: number[] = pl.map((s, i) => {
      if (i === 0) return 0;
      const prev = pl[i - 1];
      if (continues(prev, s)) return 0;
      const np = sampleAt(prev.t1) - sampleAt(prev.t0);
      const nn = sampleAt(s.t1) - sampleAt(s.t0);
      return Math.max(0, Math.min(XFADE / 2, Math.floor(np / 2), Math.floor(nn / 2)));
    });
    for (let i = 0; i < pl.length; i++) {
      const s0 = sampleAt(pl[i].t0);
      const s1 = sampleAt(pl[i].t1);
      const hIn = half[i];
      const hOut = i + 1 < pl.length ? half[i + 1] : 0;
      if (s1 + hOut <= start || s0 - hIn >= end) continue;
      const rd = await readerOf(i);
      // the join into this segment: the previous one's tail fading out under this one's head
      if (hIn > 0) {
        const prd = await readerOf(i - 1);
        const pn = sampleAt(pl[i - 1].t1) - sampleAt(pl[i - 1].t0);
        const A = prd(pn - hIn, 2 * hIn);
        const B = rd(-hIn, 2 * hIn);
        for (let k = 0; k < 2 * hIn; k++) {
          const x = (k + 0.5) / (2 * hIn);
          const go = Math.cos((x * Math.PI) / 2);
          const gi = Math.sin((x * Math.PI) / 2);
          A[k * 2] = Math.max(-32768, Math.min(32767, Math.round(A[k * 2] * go + B[k * 2] * gi)));
          A[k * 2 + 1] = Math.max(-32768, Math.min(32767, Math.round(A[k * 2 + 1] * go + B[k * 2 + 1] * gi)));
        }
        emit(A, s0 - hIn);
      }
      // the body, a second at a time
      const body0 = hIn;
      const body1 = s1 - s0 - hOut;
      for (let o = Math.max(body0, start - s0); o < Math.min(body1, end - s0); o += RATE) {
        const n = Math.min(RATE, body1 - o, end - s0 - o);
        emit(rd(o, n), s0 + o);
      }
      if (readers.size > 3) for (const k of [...readers.keys()]) if (k < i - 1) readers.delete(k);
    }
  } finally {
    for (const x of opened.values()) fs.closeSync(x.fd);
    for (const f of temps) fs.rmSync(f, { force: true });
    w.close();
  }
  return w.frames;
}

function applyGains(buf: Int16Array, s0: number, gains: Gain[]) {
  const n = buf.length / CH;
  const RAMP = 480;
  for (const g of gains) {
    if (g.b <= s0 || g.a >= s0 + n) continue;
    for (let k = Math.max(0, g.a - s0 - RAMP); k < Math.min(n, g.b - s0 + RAMP); k++) {
      const t = s0 + k;
      const inside = Math.min(1, Math.max(0, Math.min(t - (g.a - RAMP), g.b + RAMP - t) / RAMP));
      const gain = 1 + (g.gain - 1) * inside;
      let l = buf[k * 2] * gain;
      let r = buf[k * 2 + 1] * gain;
      if (g.beep && t >= g.a && t < g.b) {
        const tone = 0.25 * 32767 * Math.sin((2 * Math.PI * 1000 * t) / RATE) * inside;
        l += tone;
        r += tone;
      }
      buf[k * 2] = Math.max(-32768, Math.min(32767, Math.round(l)));
      buf[k * 2 + 1] = Math.max(-32768, Math.min(32767, Math.round(r)));
    }
  }
}

/** A sped-up or slowed-down stretch as a WAV file, made by ffmpeg: pitch kept (rubberband) from 0.25× to 2×, muted beyond unless asked (null: silence). */
async function stretched(s: Placed, src: Source, tmp: string, onErr?: (s: string) => void): Promise<string | null> {
  const rate = s.rate || 1;
  const sound = (s as any).sound ?? (rate > 2 ? "mute" : "keep-pitch");
  if (sound === "mute") return null;
  fs.mkdirSync(tmp, { recursive: true });
  const f = path.join(tmp, `speed-${s.id}-${process.pid}.wav`);
  const tempo = rate <= 2 && rate >= 0.25 ? `rubberband=tempo=${rate}:pitchq=quality` : atempoChain(rate);
  await ffmpeg(["-ss", String(s.a), "-t", String(s.b - s.a), "-i", src.wav!, "-af", `${tempo},aresample=${RATE}`, "-ac", "2", "-ar", String(RATE), "-c:a", "pcm_s16le", f], "changing the speed of the sound", { onErr });
  return f;
}

const atempoChain = (r: number) => {
  const parts: string[] = [];
  let x = r;
  while (x > 2) (parts.push("atempo=2"), (x /= 2));
  while (x < 0.5) (parts.push("atempo=0.5"), (x /= 0.5));
  parts.push(`atempo=${x}`);
  return parts.join(",");
};

// ---------------------------------------------------------------- clean-up and loudness

/** The clean-up chain (3.6): full for speech, light otherwise. */
export function chain(p: Project): string {
  const a = p.audio;
  if (a.clean === "off") return "anull";
  if (a.clean === "light") return "highpass=f=60";
  const nr = Math.max(0, Math.min(12, a.denoise ?? 10));
  return [
    "highpass=f=90",
    nr > 0 ? `afftdn=nr=${nr}:nf=-45` : "",
    "deesser=i=0.3",
    "equalizer=f=300:t=q:w=1:g=-2.5",
    "equalizer=f=4000:t=q:w=1.2:g=2",
    "acompressor=threshold=-20dB:ratio=3:attack=12:release=120:makeup=4",
  ].filter(Boolean).join(",");
}

export type Loud = { I: number; TP: number; LRA: number; thresh: number; offset: number };

function parseLoudnorm(err: string): Loud {
  const j = JSON.parse(err.slice(err.lastIndexOf("{"), err.lastIndexOf("}") + 1));
  return { I: Number(j.input_i), TP: Number(j.input_tp), LRA: Number(j.input_lra), thresh: Number(j.input_thresh), offset: Number(j.target_offset) };
}

/**
 * The finished sound: clean-up, the music bed (ducked under speech), a limiter, two-pass loudnorm,
 * cut to exactly the picture's length.
 */
export async function finish(p: Project, raw: string, out: string, samples: number, music: string | null, onErr?: (s: string) => void): Promise<Loud> {
  const target = p.audio.loudness ?? -14;
  const pre = `${chain(p)},alimiter=limit=0.84:level=false`;
  const mix = music ? `[0:a]${pre}[v];[1:a]anull[m];[v][m]amix=inputs=2:duration=first:normalize=0,alimiter=limit=0.84:level=false` : `[0:a]${pre}`;
  const ins = ["-i", raw, ...(music ? ["-i", music] : [])];
  const meas = await run("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "info", ...ins, "-filter_complex", `${mix},loudnorm=I=${target}:TP=-1.5:LRA=8:print_format=json[a]`, "-map", "[a]", "-f", "null", "-"]);
  if (meas.code !== 0) throw new Error(`measuring the loudness failed: ${lastLines(meas.err)}`);
  let m: Loud;
  try {
    m = parseLoudnorm(meas.err);
  } catch {
    throw new Error("measuring the loudness failed: no measurement");
  }
  const silent = !isFinite(m.I) || m.I < -70;
  const ln = silent ? "anull" : `loudnorm=I=${target}:TP=-1.5:LRA=8:measured_I=${m.I}:measured_TP=${m.TP}:measured_LRA=${m.LRA}:measured_thresh=${m.thresh}:offset=${m.offset}:linear=true`;
  await ffmpeg([...ins, "-filter_complex", `${mix},${ln},aresample=${RATE},apad=whole_len=${samples},atrim=end_sample=${samples}[a]`, "-map", "[a]", "-ac", "2", "-ar", String(RATE), "-c:a", "pcm_s16le", "-rf64", "auto", out], "finishing the sound", { onErr });
  return m;
}

/** Measures a file's loudness (ebur128): integrated, range and true peak. */
export async function loudness(file: string, from?: number, to?: number): Promise<{ I: number; LRA: number; TP: number }> {
  const r = await run("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "info", ...(from !== undefined ? ["-ss", String(from)] : []), ...(to !== undefined ? ["-to", String(to)] : []), "-i", file, "-map", "0:a:0", "-af", "ebur128=peak=true", "-f", "null", "-"]);
  if (r.code !== 0) throw new Error(`measuring loudness failed: ${lastLines(r.err)}`);
  const sum = r.err.slice(r.err.lastIndexOf("Summary:"));
  const g = (re: RegExp) => Number(re.exec(sum)?.[1] ?? NaN);
  return { I: g(/I:\s+(-?[\d.]+) LUFS/), LRA: g(/LRA:\s+([\d.]+) LU/), TP: g(/Peak:\s+(-?[\d.inf]+) dBFS/) };
}

/** A music file decoded and laid under the timeline: looped or cut to its length, faded, at a level, ducked under speech. */
export async function musicBed(p: Project, pl: Placed[], out: string, speech: [number, number][], onErr?: (s: string) => void, speechI?: number): Promise<string | null> {
  const o = p.ops.find((x) => x.op === "music");
  if (!o) return null;
  const src = p.sources.find((x) => x.id === o.src);
  if (!src) fail("the music's file is gone from the project");
  const r = opRange(pl, o);
  if (!r) return null;
  const total = pl.length ? pl[pl.length - 1].t1 : 0;
  const [a, b] = r;
  const len = b - a;
  const raw = `${out}.raw.wav`;
  const fadeIn = Math.min(o.fade_in ?? 1.5, len / 3);
  const fadeOut = Math.min(o.fade_out ?? 2.5, len / 3);
  await ffmpeg([...(o.loop !== false ? ["-stream_loop", "-1"] : []), ...safeIn(src!), "-map", "0:a:0", "-t", String(len), "-af",
    `aresample=${RATE},aformat=channel_layouts=stereo,afade=in:d=${fadeIn},afade=out:st=${Math.max(0, len - fadeOut)}:d=${fadeOut},adelay=${Math.round(a * 1000)}:all=1,apad=whole_dur=${total}`,
    "-ac", "2", "-ar", String(RATE), "-c:a", "pcm_s16le", "-t", String(total), raw], "reading the music", { onErr });
  // the level: volume (dB under the speech, default 20) applied as a gain; ducked a further 10 dB
  // while someone speaks, with a 200 ms attack and 700 ms release
  // (measured: the music's own loudness against the speech's, so "20 dB under" is 20 dB under this speech)
  let base = Math.pow(10, -(Math.abs(o.volume ?? 20) - 8) / 20);
  const mI = await loudness(raw).then((x) => x.I).catch(() => NaN);
  const sI = speech.length && speechI !== undefined && isFinite(speechI) ? speechI : (p.audio.loudness ?? -14) + (speech.length ? 0 : Math.abs(o.volume ?? 20) - 6);
  if (isFinite(mI) && mI > -70) base = Math.pow(10, (sI - Math.abs(o.volume ?? 20) - mI) / 20);
  const duck = o.duck === false ? 1 : Math.pow(10, -10 / 20);
  const w = openWav(raw);
  const outW = new WavOut(out);
  try {
    const env = duckEnvelope(speech, w.frames, duck);
    const CHUNK = RATE;
    for (let at = 0; at < w.frames; at += CHUNK) {
      const n = Math.min(CHUNK, w.frames - at);
      const buf = readFrames(w, at, n);
      for (let k = 0; k < n; k++) {
        const g = base * env(at + k);
        buf[k * 2] = Math.round(buf[k * 2] * g);
        buf[k * 2 + 1] = Math.round(buf[k * 2 + 1] * g);
      }
      outW.write(buf);
    }
  } finally {
    fs.closeSync(w.fd);
    outW.close();
    fs.rmSync(raw, { force: true });
  }
  return out;
}

/** The music's gain over time: 1 away from speech, duck under it, eased in 200 ms and out over 700 ms. */
export function duckEnvelope(speech: [number, number][], frames: number, duck: number): (s: number) => number {
  if (duck >= 1 || !speech.length) return () => 1;
  const att = 0.2 * RATE;
  const rel = 0.7 * RATE;
  const sp = speech.map(([a, b]) => [Math.round(a * RATE), Math.round(b * RATE)]).sort((x, y) => x[0] - y[0]);
  let i = 0;
  return (s: number) => {
    while (i < sp.length - 1 && sp[i][1] + rel < s) i++;
    while (i > 0 && sp[i][0] - att > s) i--;
    let d = 0; // how far into the duck (0..1)
    for (let k = Math.max(0, i - 1); k < Math.min(sp.length, i + 2); k++) {
      const [a, b] = sp[k];
      let x = 0;
      if (s >= a && s <= b) x = 1;
      else if (s < a && s > a - att) x = 1 - (a - s) / att;
      else if (s > b && s < b + rel) x = 1 - (s - b) / rel;
      d = Math.max(d, x);
    }
    return 1 + (duck - 1) * d;
  };
  void frames;
}

/** The voice-over ops mixed into the timeline's sound (before the clean-up, so the chain levels them with the speech): each at the speech's loudness. */
export async function mixVoices(p: Project, pl: Placed[], raw: string, tmp: string, onErr?: (s: string) => void): Promise<void> {
  const ops = p.ops.filter((o) => o.op === "voice");
  if (!ops.length) return;
  const speechI = await loudness(raw).then((x) => x.I).catch(() => NaN);
  for (const o of ops) {
    const src = p.sources.find((x) => x.id === o.src);
    const r = opRange(pl, o);
    if (!src || !r) continue;
    const vw = path.join(tmp, `voice-${o.id}-${process.pid}.wav`);
    await ffmpeg([...safeIn(src), "-map", "0:a:0", "-t", String(r[1] - r[0]), "-af", `aresample=${RATE},aformat=channel_layouts=stereo`, "-ac", "2", "-ar", String(RATE), "-c:a", "pcm_s16le", vw], "reading the voice-over", { onErr });
    const vI = await loudness(vw).then((x) => x.I).catch(() => NaN);
    const target = isFinite(speechI) && speechI > -70 && !o.replace ? speechI : -20;
    const g = isFinite(vI) && vI > -70 ? Math.pow(10, (target - vI) / 20) : 1;
    const a = openWav(raw);
    const v = openWav(vw);
    const outF = `${raw}.mix.wav`;
    const w = new WavOut(outF);
    const at = sampleAt(r[0]);
    try {
      for (let k = 0; k < a.frames; k += RATE) {
        const n = Math.min(RATE, a.frames - k);
        const buf = readFrames(a, k, n);
        const vb = readFrames(v, k - at, n);
        for (let j = 0; j < n * CH; j++) buf[j] = Math.max(-32768, Math.min(32767, Math.round(buf[j] + vb[j] * g)));
        w.write(buf);
      }
    } finally {
      fs.closeSync(a.fd);
      fs.closeSync(v.fd);
      w.close();
      fs.rmSync(vw, { force: true });
    }
    fs.renameSync(outF, raw);
  }
}
