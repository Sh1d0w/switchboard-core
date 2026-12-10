// switchboard_video: the rest of edit's operations (3.3): order and time (move, transition, speed,
// freeze, repair), the picture (reframe, crop, stabilize, color, blur, cover), the sound (music,
// voice, sync), chapters and translated captions. The same rules as ops.ts: checked first, all of
// a call or none; the work some of them need (following a thing, a stabilised copy, rebuilt
// frames) is done here and kept in the project's folder.

import fs from "node:fs";
import path from "node:path";
import { clock, fail, ffmpeg, round3, run, runBytes, secs } from "./media.ts";
import { canvas, pictureOf, readSource } from "./ingest.ts";
import { dirOf, duration, nextId, place, removeRange, splitAt, toSource, toEdit, type Op, type Project, type Seg, type Source } from "./project.ts";
import { boxOf, pointOf, rangeOf, timeOf, type Ctx } from "./refs.ts";
import { cropAt, keysSeen, toPicture, windowAt } from "./camera.ts";
import { cameraOf } from "./overlays.ts";
import { anchored, colorOf, numIn, oneOf, slice, textOf, type Applied } from "./ops.ts";
import { byPhrase, envelope, mono16, snapRange } from "./speech.ts";
import { follow, type TrackKey } from "./track.ts";
import { phrasesOf } from "./transcript.ts";

export const MORE = new Set(["move", "transition", "speed", "freeze", "repair", "reframe", "crop", "stabilize", "color", "blur", "cover", "music", "voice", "sync", "chapters", "caption-translate"]);

const assets = (p: Project) => {
  const d = path.join(dirOf(p.name), "assets");
  fs.mkdirSync(d, { recursive: true });
  return d;
};

/** The video source and its time under edit time t (null: a card, a still, a held frame). */
function videoAt(p: Project, c: Ctx, t: number): { src: Source; at: number; seg: ReturnType<typeof toSource>["seg"] } | null {
  if (!c.pl.length) return null;
  const { seg, point } = toSource(c.pl, Math.min(t, duration(c.pl) - 1e-4));
  const src = p.sources.find((s) => s.id === seg.src);
  if (!src || src.kind !== "video" || seg.hold) return null;
  return { src, at: point.t, seg };
}

/** One frame of a source as a PNG (full size). */
async function frameOf(src: Source, t: number, out: string) {
  const f = pictureOf(src);
  await ffmpeg(["-ss", String(Math.max(0, t)), "-protocol_whitelist", "file,pipe", "-f", f.demux, "-i", f.file, "-frames:v", "1", "-update", "1", out], "reading a frame");
  if (!fs.existsSync(out)) fail(`no frame at ${clock(t)} of ${src.id}`);
}

/** A picture made here, laid over the edit for a range (a frozen frame, a held good frame). */
async function stillOver(p: Project, c: Ctx, png: string, r: [number, number], idPrefix: string, what: string): Promise<string> {
  const id = nextId(p, idPrefix);
  const s = await readSource(p, png, `F${id.replace(/\D/g, "")}${idPrefix.toUpperCase()}`);
  p.sources.push(s);
  p.ops.push({ id, op: "overlay", as: "cutaway", src: s.id, srcT: 0, box: [0, 0, 1, 1], fit: "fill", push: false, opacity: 1, made: what, ...anchored(c, r) });
  return id;
}

/** Mean colour of a box of a frame (0–255 each): for picking a mark's colour against its background. */
export async function meanColor(src: Source, t: number, box: number[]): Promise<[number, number, number] | null> {
  const f = pictureOf(src);
  const w = Math.max(2, Math.round(box[2] * src.w));
  const h = Math.max(2, Math.round(box[3] * src.h));
  const x = Math.max(0, Math.round(box[0] * src.w));
  const y = Math.max(0, Math.round(box[1] * src.h));
  // (the bytes as bytes: read as text, a channel of 128 or more came back as 253, so every light picture read as white)
  const b = await runBytes("ffmpeg", ["-hide_banner", "-nostdin", "-loglevel", "error", "-ss", String(Math.max(0, t)), "-protocol_whitelist", "file,pipe", "-f", f.demux, "-i", f.file, "-frames:v", "1", "-vf", `crop=${w}:${h}:${x}:${y},scale=1:1:flags=area,format=rgb24`, "-f", "rawvideo", "-"], { limit: 64 });
  if (!b || b.length < 3) return null;
  return [b[0], b[1], b[2]];
}

/** Picture statistics of a stretch of a source (5 frames): luma low/high/average, chroma averages, saturation. */
async function stats(src: Source, a: number, b: number): Promise<{ ylow: number; yhigh: number; yavg: number; u: number; v: number; sat: number } | null> {
  const f = pictureOf(src);
  const n = 5;
  const acc = { ylow: 0, yhigh: 0, yavg: 0, u: 0, v: 0, sat: 0 };
  let got = 0;
  for (let i = 0; i < n; i++) {
    const t = a + ((b - a) * (i + 0.5)) / n;
    const r = await run("ffmpeg", ["-hide_banner", "-loglevel", "info", "-ss", String(t), "-protocol_whitelist", "file,pipe", "-f", f.demux, "-i", f.file, "-frames:v", "1", "-vf", "scale=320:-2,signalstats,metadata=print:file=-", "-f", "null", "-"]);
    const g = (k: string) => Number(new RegExp(`lavfi\\.signalstats\\.${k}=([\\d.]+)`).exec(r.out + r.err)?.[1] ?? NaN);
    const s = { ylow: g("YLOW"), yhigh: g("YHIGH"), yavg: g("YAVG"), u: g("UAVG"), v: g("VAVG"), sat: g("SATAVG") };
    if (!isFinite(s.yavg)) continue;
    for (const k of Object.keys(acc) as (keyof typeof acc)[]) acc[k] += s[k];
    got++;
  }
  if (!got) return null;
  for (const k of Object.keys(acc) as (keyof typeof acc)[]) acc[k] /= got;
  return acc;
}

/**
 * followIn for a box given on the frame (a callout, a blur) or in the crop (a zoom). Under a zoom
 * or a crop the frame isn't the picture: the box is found on the picture through the window at
 * the op's start, and each place followed is read back through the window at its own time. With
 * no zoom or crop in the edit it is followIn as it is.
 */
export async function followSeen(p: Project, c: Ctx, r: [number, number], box: number[], space: "frame" | "crop"): Promise<{ keys: TrackKey[]; note: string }> {
  const cam = cameraOf(p, c.pl);
  if (!cam.length) return followIn(p, c, r, box);
  const win = (t: number) => (space === "crop" ? cropAt(cam, t) : windowAt(cam, t));
  const f = await followIn(p, c, r, toPicture(win(r[0] + 1e-4), box).map((x) => Math.max(0, Math.min(1, x))));
  return { ...f, keys: keysSeen(win, r[0], videoAt(p, c, r[0])?.seg.rate || 1, f.keys) };
}

/** Follows a box in the source under edit range r (one stretch: a cut ends what can be followed). */
export async function followIn(p: Project, c: Ctx, r: [number, number], box: number[]): Promise<{ keys: TrackKey[]; note: string }> {
  const v = videoAt(p, c, r[0]);
  if (!v) fail("there is no video under that time to follow (a card, a picture or a held frame)");
  const segEnd = v!.seg.t1;
  const end = Math.min(r[1], segEnd);
  const rate = v!.seg.rate || 1;
  const len = (end - r[0]) * rate;
  if (len > 600) fail("follow at most 10 minutes at a time: give a shorter range");
  const f = pictureOf(v!.src);
  const tr = await follow(v!.src, f.file, f.demux, v!.at, len, box);
  const notes: string[] = [];
  if (tr.lostAt !== null) notes.push(`lost it at ${clock(r[0] + tr.lostAt / rate)} (it left the frame or was covered): it holds its last place from there; end the op there or give a new box after`);
  if (end < r[1] - 0.05) notes.push(`followed to the cut at ${clock(end)} (no re-finding after a cut): it holds its last place after`);
  return { keys: tr.keys, note: notes.join("; ") };
}

export async function applyMore(p: Project, name: string, o: any, c: Ctx, out: Applied): Promise<string> {
  const before = duration(c.pl);
  const took = () => {
    const now = duration(place(p));
    const d = now - before;
    return `${d < 0 ? `${secs(-d)} out` : d > 0 ? `${secs(d)} longer` : "same length"}, now ${clock(now)}`;
  };
  switch (name) {
    case "move": {
      let r = rangeOf(c, o);
      if (byPhrase(o)) r = snapRange(p, c.pl, r, "keep");
      if (o.before === undefined) fail('give before: where it goes (a time or a phrase, e.g. "start" for a hook, or "P003")');
      const dest = timeOf(c, o.before, "at", "before");
      if (dest > r[0] + 1e-3 && dest < r[1] - 1e-3) fail(`before (${clock(dest)}) is inside the stretch that moves (${clock(r[0])}–${clock(r[1])})`);
      const moved = slice(p, c, r);
      removeRange(p, r[0], r[1]);
      const d2 = dest >= r[1] ? dest - (r[1] - r[0]) : dest;
      const k = splitAt(p, d2);
      p.segs.splice(k, 0, ...moved);
      return `moved ${clock(r[0])}–${clock(r[1])} (${secs(r[1] - r[0])}) to ${clock(d2)}`;
    }
    case "transition": {
      const kind = oneOf(o.kind, ["cut", "dissolve", "dip-black", "dip-white"], "kind", "dissolve");
      const at = timeOf(c, o.at, "at");
      // the cut nearest to at
      let best = -1;
      for (let i = 1; i < c.pl.length; i++) if (best < 0 || Math.abs(c.pl[i].t0 - at) < Math.abs(c.pl[best].t0 - at)) best = i;
      if (best < 0 || Math.abs(c.pl[best].t0 - at) > 0.35) {
        const near = c.pl.slice(1).map((s) => s.t0).filter((t) => Math.abs(t - at) < 20).slice(0, 5).map((t) => clock(t));
        fail(`${clock(at)} isn't at a cut${near.length ? `: the cuts near it are at ${near.join(", ")}` : " (show lists the clips)"}`);
      }
      const seg = c.pl[best];
      const id = nextId(p, "x");
      // a transition is anchored to the start of the stretch after the cut
      p.ops = p.ops.filter((x) => !(x.op === "transition" && x.from && x.from.src === seg.src && Math.abs(x.from.t - seg.a) < 1e-3));
      if (kind === "cut") return `the cut at ${clock(seg.t0)} stays a plain cut`;
      const len = o.for === undefined ? (kind === "dissolve" ? 0.3 : 0.6) : numIn(o.for, 0.1, 2, "for");
      const room = Math.min(seg.t1 - seg.t0, c.pl[best - 1].t1 - c.pl[best - 1].t0);
      const use = Math.min(len, room * 0.8);
      p.ops.push({ id, op: "transition", kind, for: round3(use), from: { src: seg.src, t: seg.a } });
      if (use < len - 0.01) out.warnings.push(`${id}: the clips each side are short: ${secs(use)} instead of ${secs(len)}`);
      return `${id} ${kind} at ${clock(seg.t0)} (${secs(use)})`;
    }
    case "speed": {
      const r = rangeOf(c, o);
      if (r[1] - r[0] < 0.2) fail("that range is too short to change its speed");
      const sound = oneOf(o.sound, ["keep-pitch", "mute"], "sound", "");
      let rates: number[];
      if (o.ramp !== undefined) {
        if (!Array.isArray(o.ramp) || o.ramp.length !== 2) fail("ramp is [rate at the start, rate at the end], e.g. [1, 4]");
        const a = numIn(o.ramp[0], 0.25, 8, "ramp's first rate");
        const b = numIn(o.ramp[1], 0.25, 8, "ramp's second rate");
        rates = Array.from({ length: 6 }, (_, i) => round3(a + ((b - a) * (i + 0.5)) / 6));
      } else rates = [numIn(o.rate, 0.25, 8, "rate")];
      // (on whole frames, as splitAt cuts: an off-frame time found no stretch to change)
      const fr = (t: number) => Math.round(t * p.fps) / p.fps;
      r[0] = fr(r[0]);
      r[1] = fr(r[1]);
      if (r[1] - r[0] < 1.5 / p.fps) fail("that range is empty");
      const cuts = rates.map((_, i) => fr(r[0] + ((r[1] - r[0]) * i) / rates.length));
      for (const t of [...cuts, r[1]]) splitAt(p, t);
      const pl = place(p);
      let changed = 0;
      let speech = false;
      const phs = phrasesOf(p);
      for (const s of pl) {
        if (s.t0 < r[0] - 1e-6 || s.t1 > r[1] + 1e-6 || s.hold) continue;
        const k = cuts.findIndex((t, i) => s.t0 >= t - 1e-6 && (i + 1 === cuts.length || s.t0 < cuts[i + 1] - 1e-6));
        const seg = p.segs.find((x) => x.id === s.id)!;
        seg.rate = rates[Math.max(0, k)];
        if (seg.rate === 1) delete seg.rate;
        const snd = sound || ((seg.rate ?? 1) > 2 ? "mute" : "keep-pitch");
        (seg as any).sound = snd;
        if (phs.some((ph) => ph.src === s.src && ph.s < s.b && ph.e > s.a)) speech = true;
        changed++;
      }
      if (!changed) fail("there is no footage in that range to change the speed of (cards and held frames have their own length)");
      const rateText = rates.length > 1 ? `${rates[0]}× → ${rates[rates.length - 1]}×` : `${rates[0]}×`;
      if (speech && rates.some((x) => Math.abs(x - 1) > 0.05)) out.warnings.push(`speech in ${clock(r[0])}–${clock(r[1])} now plays at ${rateText}${rates.some((x) => x > 2) && !sound ? " and is muted (over 2×)" : ""}: only when that was asked`);
      return `speed ${rateText} ${clock(r[0])}–${clock(r[1])}: ${took()}`;
    }
    case "freeze": {
      const at = timeOf(c, o.at, "at");
      const len = numIn(o.for, 0.2, 30, "for", 2);
      const how = oneOf(o.sound, ["hold", "continue"], "sound", "hold");
      const v = videoAt(p, c, at);
      if (!v) fail(`there is no video at ${clock(at)} to freeze`);
      if (how === "continue") {
        const png = path.join(assets(p), `freeze-${Date.now()}.png`);
        await frameOf(v!.src, v!.at, png);
        const r: [number, number] = [at, Math.min(before, at + len)];
        const id = await stillOver(p, c, png, r, "f", "freeze");
        return `${id} freeze at ${clock(at)} for ${secs(r[1] - r[0])} (the sound goes on)`;
      }
      const k = splitAt(p, at);
      p.segs.splice(k, 0, { id: nextId(p, "k"), src: v!.src.id, a: round3(v!.at), b: round3(v!.at), hold: len });
      return `freeze at ${clock(at)} for ${secs(len)}, the sound pauses: ${took()}`;
    }
    case "repair": {
      const r = rangeOf(c, o);
      const len = r[1] - r[0];
      if (len > 0.5 + 1e-6) fail(`repair is for a glitch of at most 0.5 s (this is ${secs(len)}): cut it, or cover it with a cutaway`);
      if (len < 0.5 / p.fps) fail("give the bad frames: from and to (at most 0.5 s), e.g. a time check gave");
      const how = oneOf(o.how, ["interpolate", "hold", "drop"], "how", "interpolate");
      if (how === "drop") {
        removeRange(p, r[0], r[1]);
        return `dropped the frames ${clock(r[0], 2)}–${clock(r[1], 2)} (the sound joined by a crossfade): ${took()}`;
      }
      const a = videoAt(p, c, r[0]);
      const b = videoAt(p, c, Math.min(before - 1e-3, r[1]));
      if (!a || !b || a.src.id !== b.src.id) fail("repair works inside one clip: these frames run across a cut or a card");
      const F = 1 / p.fps;
      const pa = path.join(assets(p), `fix-${Date.now()}-a.png`);
      await frameOf(a!.src, Math.max(0, a!.at - F), pa);
      if (how === "hold") {
        const id = await stillOver(p, c, pa, r, "f", "repair");
        return `${id} the frames ${clock(r[0], 2)}–${clock(r[1], 2)} show the last good frame before them`;
      }
      const pb = path.join(path.dirname(pa), path.basename(pa).replace("-a.png", "-b.png"));
      await frameOf(b!.src, b!.at + F * 0.5, pb);
      const n = Math.max(1, Math.round(len * p.fps));
      const clip = pa.replace("-a.png", ".mp4");
      // the good frames n+1 frame times apart, each twice (minterpolate needs frames either side of
      // a gap to fill it), the frames between them rebuilt by motion interpolation, then only
      // a, the n new ones and b kept
      const seq = pa.replace("-a.png", "-s%d.png");
      [pa, pa, pb, pb].forEach((f, i) => fs.copyFileSync(f, seq.replace("%d", String(i + 1))));
      try {
        await ffmpeg(["-framerate", `${p.fps}/${n + 1}`, "-start_number", "1", "-i", seq, "-vf",
          `minterpolate=fps=${p.fps}:mi_mode=mci:mc_mode=aobmc:me_mode=bidir:vsbmc=1,trim=start_frame=${n + 1}:end_frame=${2 * (n + 1) + 1},setpts=PTS-STARTPTS,format=yuv420p`,
          "-r", String(p.fps), "-c:v", "libx264", "-crf", "12", "-preset", "veryfast", "-an", clip], "rebuilding the frames");
      } finally {
        for (let i = 1; i <= 4; i++) fs.rmSync(seq.replace("%d", String(i)), { force: true });
        fs.rmSync(pb, { force: true });
        fs.rmSync(pa, { force: true });
      }
      if (!fs.existsSync(clip) || fs.statSync(clip).size < 1000) fail("the frames couldn't be rebuilt: use how \"hold\" or \"drop\"");
      const id = nextId(p, "f");
      const s = await readSource(p, clip, `R${id.slice(1)}`);
      p.sources.push(s);
      p.ops.push({ id, op: "overlay", as: "cutaway", src: s.id, srcT: round3(1 / p.fps), box: [0, 0, 1, 1], fit: "fill", push: false, opacity: 1, made: "repair", ...anchored(c, r) });
      return `${id} rebuilt ${n} frame${n > 1 ? "s" : ""} ${clock(r[0], 2)}–${clock(r[1], 2)} from the good frames each side (look at it: on fast motion "hold" or "drop" can be better)`;
    }
    case "reframe": {
      const aspect = oneOf(o.aspect, ["16:9", "9:16", "1:1", "4:5", "source"], "aspect");
      const first = p.sources.find((s) => s.kind === "video") ?? p.sources[0];
      const size = canvas(aspect, first?.w ?? p.W, first?.h ?? p.H);
      const focus = o.focus ?? "center";
      const rf: any = { aspect };
      let note = "";
      if (focus === "track") {
        if (o.box === undefined) fail('focus "track" needs box: what to keep in the frame at the start (a note "N2" or [x, y, w, h])');
        const box = boxOf(c, o.box, "box", "picture");
        // followed through each clip of the source from where it starts (re-seeded at every cut)
        const tracks: Record<string, TrackKey[]> = {};
        let lost = 0;
        for (const s of c.pl) {
          const src = p.sources.find((x) => x.id === s.src);
          if (!src || src.kind !== "video" || s.hold || (s.rate && s.rate !== 1)) continue;
          if (s.b - s.a > 600) fail("tracking for reframe takes at most 10 minutes a clip: reframe with a fixed focus, or cut first");
          const f = pictureOf(src);
          const tr = await follow(src, f.file, f.demux, s.a, s.b - s.a, box);
          if (tr.lostAt !== null) lost++;
          (tracks[src.id] ??= []).push(...tr.keys.map((k) => ({ t: round3(s.a + k.t), x: k.x, y: k.y })));
        }
        for (const k of Object.keys(tracks)) tracks[k].sort((a, b) => a.t - b.t);
        rf.tracks = tracks;
        rf.focus = [round3(box[0] + box[2] / 2), round3(box[1] + box[3] / 2)];
        if (lost) note = ` (lost the subject in ${lost} clip${lost > 1 ? "s" : ""}: it holds the last place there; look at those)`;
      } else if (focus === "center") rf.focus = [0.5, 0.5];
      else {
        const b = boxOf(c, focus, "focus", "picture");
        rf.focus = [round3(b[0] + b[2] / 2), round3(b[1] + b[3] / 2)];
      }
      p.aspect = aspect;
      p.W = size.W;
      p.H = size.H;
      if (aspect === "source") delete p.reframe;
      else p.reframe = rf;
      if (aspect === "9:16" && p.captions.mode !== "off") p.captions.style = "bold";
      return `reframed to ${aspect} (${p.W}×${p.H}), the window ${focus === "track" ? "following the subject" : `on ${rf.focus?.join(", ") ?? "the centre"}`}${note}. Render with preset shorts for a vertical upload`;
    }
    case "crop": {
      const tr: string[] = [];
      if (o.rotate !== undefined) {
        const rot = Number(o.rotate);
        if (![0, 90, 180, 270, -90].includes(rot)) fail("rotate is 90, 180 or 270 (clockwise)");
        const was = p.transform?.rotate ?? 0;
        p.transform = { ...p.transform, rotate: ((rot % 360) + 360) % 360 };
        if (p.aspect === "source" && ((was / 90) % 2 !== (p.transform.rotate / 90) % 2)) [p.W, p.H] = [p.H, p.W];
        tr.push(`rotated ${p.transform.rotate}°`);
      }
      if (o.flip !== undefined) {
        const f = oneOf(o.flip, ["none", "horizontal", "vertical"], "flip");
        p.transform = { ...p.transform, flip: f === "none" ? undefined : f };
        tr.push(f === "none" ? "not flipped" : `flipped ${f}`);
      }
      if (o.box === undefined) {
        if (!tr.length) fail("give box (what to keep: [x, y, w, h], a note or a place), rotate or flip");
        return `the whole video ${tr.join(", ")}`;
      }
      const box = boxOf(c, o.box, "box", "picture"); // (a note's mark: on the picture, refs.ts)
      const scale = Math.min(1 / box[2], 1 / box[3]);
      if (scale < 1.01) fail("that box is the whole frame: nothing to crop");
      if (scale > 8) fail(`that box is ${(100 / scale).toFixed(0)}% of the frame: a crop takes at least an eighth of it (a smaller one is a blur of pixels)`);
      const whole = o.from === undefined && o.to === undefined && o.at === undefined;
      const r = whole ? [0, before] as [number, number] : rangeOf(c, o);
      const id = nextId(p, "z");
      const cx = box[0] + box[2] / 2;
      const cy = box[1] + box[3] / 2;
      p.ops.push({ id, op: "zoom", crop: true, scale: round3(scale), center: [round3(cx), round3(cy)], ease: 0, ...(whole ? {} : anchored(c, r)) });
      const v = videoAt(p, c, r[0]);
      if (v && scale > 1.3 * Math.min(v.src.w, v.src.h) / Math.min(p.W, p.H)) out.warnings.push(`${id}: cropping ${scale.toFixed(2)}× in from this source will look soft`);
      return `${id} crop to ${box.map((x) => x.toFixed(2)).join(", ")} ${whole ? "(the whole video)" : `${clock(r[0])}–${clock(r[1])}`}${tr.length ? `; ${tr.join(", ")}` : ""}`;
    }
    case "stabilize": {
      const whole = o.from === undefined && o.to === undefined && o.at === undefined && o.phrases === undefined;
      const r = whole ? ([0, before] as [number, number]) : rangeOf(c, o);
      if (r[1] - r[0] > 600) fail("stabilize at most 10 minutes in one go: pick the shaky ranges (from, to)");
      const strength = oneOf(o.strength, ["light", "medium", "strong"], "strength", "medium");
      const set = { light: { sh: 4, sm: 10, z: 4 }, medium: { sh: 6, sm: 20, z: 6 }, strong: { sh: 8, sm: 40, z: 8 } }[strength as "light"];
      const made: string[] = [];
      for (const s of c.pl) {
        const a = Math.max(r[0], s.t0);
        const b = Math.min(r[1], s.t1);
        if (b - a < 0.3) continue;
        const src = p.sources.find((x) => x.id === s.src);
        if (!src || src.kind !== "video" || s.hold || (s.rate && s.rate !== 1)) continue;
        const sa = s.a + (a - s.t0);
        const f = pictureOf(src);
        const id = nextId(p, "s");
        const base = path.join(assets(p), `stab-${id}-${Date.now()}`);
        const trf = `${base}.trf`;
        if (!/^[\w./-]+$/.test(trf)) fail("the project's folder has characters stabilize can't use");
        await ffmpeg(["-ss", String(sa), "-t", String(b - a), "-protocol_whitelist", "file,pipe", "-f", f.demux, "-i", f.file, "-vf", `vidstabdetect=shakiness=${set.sh}:accuracy=12:result=${trf}`, "-f", "null", "-"], "measuring the shake");
        await ffmpeg(["-ss", String(sa), "-t", String(b - a), "-protocol_whitelist", "file,pipe", "-f", f.demux, "-i", f.file, "-vf", `vidstabtransform=input=${trf}:smoothing=${set.sm}:zoom=${set.z}:optzoom=0:interpol=bicubic,unsharp=5:5:0.6:3:3:0.3,format=yuv420p`, "-c:v", "libx264", "-crf", "15", "-preset", "veryfast", "-an", `${base}.mp4`], "stabilizing");
        fs.rmSync(trf, { force: true });
        const ns = await readSource(p, `${base}.mp4`, `S${id.slice(1)}`);
        p.sources.push(ns);
        p.ops.push({ id, op: "overlay", as: "cutaway", src: ns.id, srcT: 0, box: [0, 0, 1, 1], fit: "fill", push: false, opacity: 1, made: "stabilize", strength, ...anchored(c, [a, b]) });
        made.push(`${id} ${clock(a)}–${clock(b)}`);
      }
      if (!made.length) fail("there is no footage in that range to stabilize");
      return `stabilized (${strength}, ${set.z}% crop): ${made.join(", ")}`;
    }
    case "color": {
      const whole = o.from === undefined && o.to === undefined && o.at === undefined;
      const r = whole ? ([0, before] as [number, number]) : rangeOf(c, o);
      const eqs: string[] = [];
      const said: string[] = [];
      let br = 0;
      let ct = 1;
      let sat = 1;
      let gamma = 1;
      const bal = { rm: 0, bm: 0, gm: 0 };
      if (o.auto) {
        const v = videoAt(p, c, r[0]);
        if (!v) fail("auto needs footage under its start");
        const st = await stats(v!.src, v!.at, v!.at + Math.min(r[1] - r[0], (v!.seg.t1 - r[0]) * (v!.seg.rate || 1)));
        if (st) {
          // levels: stretch the luma's 10–90% toward 30–220 (gently), lift a dark picture's mids
          const lo = st.ylow;
          const hi = st.yhigh;
          const span = Math.max(40, hi - lo);
          ct = Math.max(0.85, Math.min(1.25, 190 / span));
          br = Math.max(-0.08, Math.min(0.08, (125 - ((lo + hi) / 2)) / 255 * 0.6));
          if (st.yavg < 80) gamma = Math.min(1.25, 1 + (80 - st.yavg) / 200);
          // white balance: grey-world, at most about ±300 K (±0.06)
          const du = (st.u - 128) / 128;
          const dv = (st.v - 128) / 128;
          bal.bm = Math.max(-0.06, Math.min(0.06, -du * 0.8));
          bal.rm = Math.max(-0.06, Math.min(0.06, -dv * 0.8));
          sat = 1.05;
          said.push(`auto (levels ${lo.toFixed(0)}–${hi.toFixed(0)} → contrast ${ct.toFixed(2)}, brightness ${br >= 0 ? "+" : ""}${br.toFixed(2)}${gamma > 1 ? `, mids lifted ${gamma.toFixed(2)}` : ""}${Math.abs(bal.bm) + Math.abs(bal.rm) > 0.01 ? ", white balance corrected" : ""})`);
        }
      }
      if (o.match !== undefined) {
        const ref = p.sources.find((s) => s.id === String(o.match).toUpperCase() && s.kind === "video") ?? fail(`match: no video source ${o.match} (the sources: ${p.sources.filter((s) => s.kind === "video").map((s) => s.id).join(", ")})`);
        const v = videoAt(p, c, r[0]);
        if (!v) fail("match needs footage under its start");
        const a = await stats(v!.src, v!.at, v!.at + Math.min(10, r[1] - r[0]));
        const b = await stats(ref!, Math.min(5, ref!.dur / 4), Math.min(ref!.dur, 15));
        if (a && b) {
          br += Math.max(-0.15, Math.min(0.15, (b.yavg - a.yavg) / 255));
          sat *= Math.max(0.7, Math.min(1.4, b.sat / Math.max(1, a.sat)));
          bal.bm += Math.max(-0.08, Math.min(0.08, (b.u - a.u) / 128));
          bal.rm += Math.max(-0.08, Math.min(0.08, (b.v - a.v) / 128));
          said.push(`matched to ${ref!.id}`);
        }
      }
      const pct = (k: string) => (o[k] === undefined ? 0 : numIn(o[k], -100, 100, k));
      const ex = pct("exposure");
      const co = pct("contrast");
      const sa = pct("saturation");
      const wa = pct("warmth");
      const ti = pct("tint");
      br += ex / 400;
      ct *= 1 + co / 200;
      sat *= 1 + sa / 100;
      bal.gm += -ti / 250;
      for (const [k, v] of [["exposure", ex], ["contrast", co], ["saturation", sa], ["warmth", wa], ["tint", ti]] as const) if (v) said.push(`${k} ${v > 0 ? "+" : ""}${v}`);
      const look = o.look === undefined ? null : oneOf(o.look, ["warm", "cool", "mono", "film", "none"], "look");
      const f3 = (x: number) => String(Math.round(x * 1000) / 1000);
      if (br || ct !== 1 || sat !== 1 || gamma !== 1) eqs.push(`eq=brightness=${f3(br)}:contrast=${f3(ct)}:saturation=${f3(sat)}:gamma=${f3(gamma)}`);
      if (bal.rm || bal.bm || bal.gm) eqs.push(`colorbalance=rm=${f3(bal.rm)}:bm=${f3(bal.bm)}:gm=${f3(bal.gm)}`);
      if (wa) eqs.push(`colortemperature=temperature=${Math.round(6500 - wa * 20)}:mix=0.6`);
      if (look === "warm") eqs.push("colortemperature=temperature=5400:mix=0.5");
      if (look === "cool") eqs.push("colortemperature=temperature=7800:mix=0.5");
      if (look === "mono") eqs.push("hue=s=0");
      if (look === "film") eqs.push("curves=all='0/0.04 0.25/0.22 0.75/0.8 1/0.96'", "eq=saturation=0.9");
      if (look && look !== "none") said.push(`look ${look}`);
      if (!eqs.length) fail("give what to change: auto: true, match, exposure, contrast, saturation, warmth, tint (−100…100) or look");
      const id = nextId(p, "k");
      p.ops.push({ id, op: "color", eqs, desc: said.join(", "), ...(whole ? {} : anchored(c, r)) });
      return `${id} colour ${said.join(", ")} ${whole ? "(the whole video)" : `${clock(r[0])}–${clock(r[1])}`}`;
    }
    case "blur":
    case "cover": {
      const r = rangeOf(c, o, { whole: true });
      if (o.box === undefined) fail(`give box: what to ${name === "blur" ? "blur" : "cover"} ([x, y, w, h], a note "N2" or a place)`);
      const box = boxOf(c, o.box, "box", "frame", r[0]);
      const how = name === "blur" ? oneOf(o.how, ["blur", "pixelate"], "how", "blur") : oneOf(o.how, ["patch", "color"], "how", "patch");
      const op: Op = { id: nextId(p, name === "blur" ? "b" : "v"), op: name, box, how, ...anchored(c, r) };
      if (name === "cover" && how === "color") op.color = colorOf(o.color) ?? "#000000";
      let note = "";
      if (o.follow) {
        if (how === "patch") fail('a patch can\'t follow: use how "color", or blur, for a thing that moves');
        const f = await followSeen(p, c, r, box, "frame");
        op.track = f.keys;
        note = f.note ? ` (${f.note})` : " (following it)";
      }
      if (name === "cover" && how === "patch") {
        if (box[2] * box[3] > 0.04) out.warnings.push(`${op.id}: a patch fills from the surroundings: on an area this large it smears; look at it, and use how "color" or crop if it shows`);
        const v = videoAt(p, c, r[0]);
        if (v) {
          const st = await stats(v.src, v.at, v.at + 0.5).catch(() => null);
          void st;
        }
      }
      p.ops.push(op);
      return `${op.id} ${name === "blur" ? how : `cover (${how})`} ${clock(r[0])}–${clock(r[1])}${note}`;
    }
    case "music": {
      if (!o.file) fail("give file: the music the user sent (under /work)");
      const id = nextId(p, "m");
      const s = await readSource(p, String(o.file), `M${id.slice(1)}`);
      if (!s.audio) fail(`${o.file} has no sound`);
      s.kind = "audio";
      p.sources.push(s);
      const whole = o.from === undefined && o.to === undefined && o.at === undefined;
      const r = whole ? ([0, before] as [number, number]) : rangeOf(c, o);
      const prev = p.ops.find((x) => x.op === "music");
      p.ops = p.ops.filter((x) => x.op !== "music");
      const op: Op = { id, op: "music", src: s.id, volume: o.volume === undefined ? 20 : numIn(Math.abs(Number(o.volume)), 6, 40, "volume (dB under the speech)"), duck: o.duck !== false, fade_in: o.fade_in === undefined ? 1.5 : numIn(o.fade_in, 0, 10, "fade_in"), fade_out: o.fade_out === undefined ? 2.5 : numIn(o.fade_out, 0, 10, "fade_out"), loop: o.loop !== false, ...(whole ? {} : anchored(c, r)) };
      p.ops.push(op);
      if (s.dur < r[1] - r[0] && !op.loop) out.warnings.push(`${id}: the music (${secs(s.dur)}) is shorter than the range (${secs(r[1] - r[0])}): it stops early (loop: true repeats it)`);
      return `${id} music ${path.basename(s.file)} ${whole ? "under the whole video" : `${clock(r[0])}–${clock(r[1])}`}, ${op.volume} dB under the speech${op.duck ? ", ducked while someone speaks" : ""}${prev ? ` (replaces ${prev.id})` : ""}`;
    }
    case "voice": {
      if (!o.file) fail("give file: the voice-over recording (under /work)");
      const id = nextId(p, "w");
      const s = await readSource(p, String(o.file), `W${id.slice(1)}`);
      if (!s.audio) fail(`${o.file} has no sound`);
      s.kind = "audio";
      p.sources.push(s);
      const at = o.at === undefined ? 0 : timeOf(c, o.at, "at");
      const end = Math.min(before, at + s.dur);
      p.ops.push({ id, op: "voice", src: s.id, replace: !!o.replace, ...anchored(c, [at, end]) });
      if (at + s.dur > before + 0.05) out.warnings.push(`${id}: the recording (${secs(s.dur)}) runs past the end of the video: its last ${secs(at + s.dur - before)} is cut`);
      return `${id} voice ${path.basename(s.file)} ${clock(at)}–${clock(end)}${o.replace ? " (the original sound muted under it)" : " (over the original sound)"}, levelled to the speech`;
    }
    case "sync": {
      const a = p.sources.find((s) => s.id === String(o.source ?? "").toUpperCase());
      const b = p.sources.find((s) => s.id === String(o.to ?? "").toUpperCase());
      if (!a || !b) fail(`give source (the separate recording, e.g. "B") and to (the clip it belongs to, e.g. "A"): the sources are ${p.sources.map((s) => s.id).join(", ")}`);
      if (!a!.audio || !b!.audio) fail("both need sound to be lined up by it");
      const off = await alignBySound(p, a!, b!);
      if (off.score < 0.3) fail(`their sound doesn't line up clearly (best match ${off.score.toFixed(2)}): are they the same moment? Line them up by hand with insert/cut`);
      b!.soundFrom = { src: a!.id, offset: round3(off.offset) };
      return `${b!.id}'s sound now comes from ${a!.id} (${off.offset >= 0 ? `${a!.id} is ${secs(off.offset)} ahead` : `${a!.id} starts ${secs(-off.offset)} later`}, match ${off.score.toFixed(2)})`;
    }
    case "chapters": {
      const list: { from: { src: string; t: number }; title: string }[] = [];
      if (o.auto) {
        for (const ch of autoChapters(p)) list.push(ch);
        if (!list.length) fail("no clear chapter points (title cards, or long pauses between topics): give list");
      } else {
        if (!Array.isArray(o.list) || !o.list.length) fail('give list: [{"at": "0:00", "title": "Intro"}, …], or auto: true');
        for (const x of o.list) {
          const t = timeOf(c, x?.at, "at", "a chapter's at");
          list.push({ from: toSource(c.pl, Math.min(t, before - 1e-3)).point, title: textOf(x?.title, "a chapter's title", 60) });
        }
      }
      p.ops = p.ops.filter((x) => x.op !== "chapters");
      p.ops.push({ id: "ch", op: "chapters", list });
      const pl = place(p);
      const times = list.map((x) => toEdit(pl, x.from) ?? 0).sort((a, b) => a - b);
      if (times[0] > 0.5) out.warnings.push("chapters: the first should start at 0:00 (YouTube needs it)");
      if (list.length < 3) out.warnings.push("chapters: YouTube shows them only with three or more");
      for (let i = 1; i < times.length; i++) if (times[i] - times[i - 1] < 10) out.warnings.push(`chapters: ${clock(times[i - 1])} and ${clock(times[i])} are under 10 s apart (YouTube needs 10 s)`);
      return `${list.length} chapters: ${list.map((x, i) => `${clock(times[i] ?? 0)} ${x.title}`).join(", ")}`;
    }
    case "caption-translate": {
      const lang = String(o.lang ?? "").trim().toLowerCase();
      if (!/^[a-z]{2,3}(-[a-z0-9]{2,8})?$/.test(lang)) fail('give lang: the language code, e.g. "de" or "pt-br"');
      if (!Array.isArray(o.lines) || !o.lines.length) fail('give lines: [{"id": "P001", "text": "…"}, …], one per phrase (transcript lists them)');
      const phs = new Map(phrasesOf(p).map((x) => [x.id, x]));
      const t: Record<string, string> = { ...(p.translations?.[lang] ?? {}) };
      const slow: string[] = [];
      for (const x of o.lines) {
        const id = String(x?.id ?? "");
        const ph = phs.get(id) ?? fail(`no phrase ${id}`);
        const text = textOf(x?.text, `${id}'s text`, 400);
        t[id] = text;
        const cps = text.length / Math.max(0.3, ph!.e - ph!.s);
        if (cps > 20) slow.push(`${id} (${Math.round(cps)} characters a second)`);
      }
      p.translations = { ...(p.translations ?? {}), [lang]: t };
      p.captions = { ...p.captions, lang, mode: p.captions.mode === "off" ? "burn" : p.captions.mode };
      const missing = [...phs.keys()].filter((k) => !t[k]).length;
      if (slow.length) out.warnings.push(`too fast to read (over 20 a second): ${slow.slice(0, 8).join(", ")}: shorten them`);
      if (missing) out.warnings.push(`${missing} phrase${missing > 1 ? "s have" : " has"} no ${lang} line yet (their captions stay in the original language)`);
      return `captions in ${lang}: ${o.lines.length} line${o.lines.length > 1 ? "s" : ""}`;
    }
  }
  fail(`no op ${name}`);
  return "";
}

/** Chapter points: title cards, title texts, and long pauses between kept phrases. */
function autoChapters(p: Project): { from: { src: string; t: number }; title: string }[] {
  const pl = place(p);
  const out: { at: number; from: { src: string; t: number }; title: string }[] = [];
  for (const s of pl) {
    const src = p.sources.find((x) => x.id === s.src);
    if (src?.kind === "card" && src.card) out.push({ at: s.t0, from: { src: s.src, t: s.a }, title: src.card.text.slice(0, 60) });
  }
  const phs = phrasesOf(p);
  let lastEnd = -1;
  for (const ph of phs) {
    const t = toEdit(pl, { src: ph.src, t: ph.s });
    if (t === null) continue;
    if (lastEnd >= 0 && ph.s - lastEnd > 2.5 && !out.some((x) => Math.abs(x.at - t) < 30)) out.push({ at: t, from: { src: ph.src, t: ph.s }, title: ph.text.split(" ").slice(0, 6).join(" ").replace(/[,.;:]$/, "") });
    lastEnd = ph.e;
  }
  out.sort((a, b) => a.at - b.at);
  if (out.length && out[0].at > 1 && pl.length) out.unshift({ at: 0, from: { src: pl[0].src, t: pl[0].a }, title: "Intro" });
  return out.filter((x, i) => i === 0 || x.at - out[i - 1].at >= 10).map(({ from, title }) => ({ from, title }));
}

/** The offset (seconds) that lines b's sound up with a's: a at t + offset sounds like b at t. */
async function alignBySound(p: Project, a: Source, b: Source): Promise<{ offset: number; score: number }> {
  const d = assets(p);
  const fa = path.join(d, `sync-${a.id}.wav`);
  const fb = path.join(d, `sync-${b.id}.wav`);
  await mono16(a.file, fa);
  await mono16(b.file, fb);
  const ea = envelope(fa).env;
  const eb = envelope(fb).env;
  fs.rmSync(fa, { force: true });
  fs.rmSync(fb, { force: true });
  // the envelopes' rises matter, not their level: differences, clipped, at 10 Hz then 100 Hz
  const prep = (e: Float32Array, step: number) => {
    const n = Math.floor(e.length / step);
    const o = new Float32Array(n);
    for (let i = 0; i < n; i++) {
      let m = -120;
      for (let k = 0; k < step; k++) m = Math.max(m, e[i * step + k]);
      o[i] = m;
    }
    const dd = new Float32Array(n);
    for (let i = 1; i < n; i++) dd[i] = Math.max(0, o[i] - o[i - 1]);
    const mean = dd.reduce((x, y) => x + y, 0) / Math.max(1, n);
    for (let i = 0; i < n; i++) dd[i] -= mean;
    return dd;
  };
  const corr = (x: Float32Array, y: Float32Array, lag: number) => {
    let s = 0;
    let sx = 0;
    let sy = 0;
    for (let i = 0; i < y.length; i++) {
      const j = i + lag;
      if (j < 0 || j >= x.length) continue;
      s += x[j] * y[i];
      sx += x[j] * x[j];
      sy += y[i] * y[i];
    }
    return sx > 0 && sy > 0 ? s / Math.sqrt(sx * sy) : 0;
  };
  const A10 = prep(ea, 10);
  const B10 = prep(eb, 10);
  const maxLag = Math.min(A10.length + B10.length, 20 * 60 * 10);
  let best = { lag: 0, s: -1 };
  for (let lag = -Math.min(B10.length, maxLag); lag <= Math.min(A10.length, maxLag); lag++) {
    const s = corr(A10, B10, lag);
    if (s > best.s) best = { lag, s };
  }
  const A = prep(ea, 1);
  const B = prep(eb, 1);
  let fine = { lag: best.lag * 10, s: -1 };
  for (let lag = best.lag * 10 - 20; lag <= best.lag * 10 + 20; lag++) {
    const s = corr(A, B, lag);
    if (s > fine.s) fine = { lag, s };
  }
  return { offset: fine.lag / 100, score: fine.s };
}

export type { Seg };
