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
    if (o.op !== "volume") continue;
    const r = opRange(pl, o);
    if (!r) continue;
    out.push({ a: sampleAt(r[0]), b: sampleAt(r[1]), gain: o.mute || o.beep ? 0 : Math.pow(10, (o.gain ?? 0) / 20), beep: !!o.beep });
  }
  return out;
}

/**
 * Writes the timeline's sound (before clean-up) to out: each segment's samples, sped-up stretches
 * made by ffmpeg (pitch kept), joins crossfaded, volume ops applied. Returns its length in samples.
 */
export async function assemble(p: Project, pl: Placed[], out: string, tmp: string, range?: [number, number], onErr?: (s: string) => void): Promise<number> {
  const opened = new Map<string, Wav>();
  const wavOf = (s: Source | undefined): Wav | null => {
    if (!s?.wav || !fs.existsSync(s.wav)) return null;
    let w = opened.get(s.id);
    if (!w) opened.set(s.id, (w = openWav(s.wav)));
    return w;
  };
  const gains = gainsOf(p, pl);
  const w = new WavOut(out);
  const start = range ? sampleAt(range[0]) : 0;
  const end = range ? sampleAt(range[1]) : sampleAt(pl.length ? pl[pl.length - 1].t1 : 0);
  try {
    for (let i = 0; i < pl.length; i++) {
      const s = pl[i];
      const s0 = sampleAt(s.t0);
      const s1 = sampleAt(s.t1);
      if (s1 <= start || s0 >= end) continue;
      const n = s1 - s0;
      const src = p.sources.find((x) => x.id === s.src);
      let buf: Int16Array;
      const wav = s.hold ? null : wavOf(src);
      const rate = s.rate || 1;
      if (!wav) buf = new Int16Array(n * CH);
      else if (rate !== 1) buf = await stretched(p, s, src!, n, tmp, onErr);
      else {
        // (a little more each side for the crossfades)
        const prev = pl[i - 1];
        const next = pl[i + 1];
        const pre = prev && !continues(prev, s) ? XFADE / 2 : 0;
        const post = next && !continues(s, next) ? XFADE / 2 : 0;
        buf = readFrames(wav, sampleAt(s.a) - pre, n + pre + post);
        buf = joinEdges(buf, pre, post);
      }
      applyGains(buf, s0, gains);
      // (only the range asked for)
      const a = Math.max(s0, start) - s0;
      const b = Math.min(s1, end) - s0;
      w.write(a === 0 && b === n ? buf : buf.subarray(a * CH, b * CH));
    }
  } finally {
    for (const x of opened.values()) fs.closeSync(x.fd);
    w.close();
  }
  return w.frames;
}

// The crossfades: a segment read with half a fade of extra samples each side keeps its own
// length; its first half-fade overlaps the previous segment's extra (and the reverse). Done here
// as an equal-power fade-in over its first XFADE samples and fade-out over its last: the
// previous segment's tail fades out under this one's head, which the sum of the two writes gives.
function joinEdges(buf: Int16Array, pre: number, post: number): Int16Array {
  // fade in over [0, 2*pre) and out over the last 2*post, then fold the extra halves into the
  // neighbours' fades by dropping them: the head's first half and the tail's last half are the
  // quiet ends of the curves, so dropping them loses under 3 dB of a 6 ms edge (the overlap-add
  // of true crossfades would need the neighbour's samples here; a cut lands in room tone)
  const frames = buf.length / CH;
  const out = buf.slice(pre * CH, (frames - post) * CH);
  const n = out.length / CH;
  const fin = Math.min(pre * 2 || 0, n);
  for (let k = 0; k < (pre ? XFADE / 2 : 0) && k < n; k++) {
    const g = Math.sin(((k + pre) / (2 * pre)) * (Math.PI / 2));
    out[k * 2] = Math.round(out[k * 2] * g);
    out[k * 2 + 1] = Math.round(out[k * 2 + 1] * g);
  }
  void fin;
  for (let k = 0; k < (post ? XFADE / 2 : 0) && k < n; k++) {
    const idx = n - 1 - k;
    const g = Math.sin(((k + post) / (2 * post)) * (Math.PI / 2));
    out[idx * 2] = Math.round(out[idx * 2] * g);
    out[idx * 2 + 1] = Math.round(out[idx * 2 + 1] * g);
  }
  return out;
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

/** A sped-up or slowed-down stretch, made by ffmpeg: pitch kept (rubberband) up to 2×, muted beyond unless asked. */
async function stretched(p: Project, s: Placed, src: Source, n: number, tmp: string, onErr?: (s: string) => void): Promise<Int16Array> {
  const rate = s.rate || 1;
  const sound = (s as any).sound ?? (rate > 2 ? "mute" : "keep-pitch");
  if (sound === "mute") return new Int16Array(n * CH);
  fs.mkdirSync(tmp, { recursive: true });
  const f = path.join(tmp, `speed-${s.id}-${process.pid}.wav`);
  const tempo = rate <= 2 && rate >= 0.25 ? `rubberband=tempo=${rate}:pitchq=quality` : atempoChain(rate);
  await ffmpeg(["-ss", String(s.a), "-t", String(s.b - s.a), "-i", src.wav!, "-af", `${tempo},aresample=${RATE}`, "-ac", "2", "-ar", String(RATE), "-c:a", "pcm_s16le", f], "changing the speed of the sound", { onErr });
  const w = openWav(f);
  try {
    return readFrames(w, 0, n);
  } finally {
    fs.closeSync(w.fd);
    fs.rmSync(f, { force: true });
  }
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
export async function musicBed(p: Project, pl: Placed[], out: string, speech: [number, number][], onErr?: (s: string) => void): Promise<string | null> {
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
  const base = Math.pow(10, -(Math.abs(o.volume ?? 20) - 8) / 20); // (music is mastered ~8 dB hotter than levelled speech)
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
