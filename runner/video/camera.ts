// switchboard_video: the camera. Every punch-in and crop of an edit is one path of the picture's
// window over the frame, worked out once for the whole timeline and then cut to each part:
//
// - The scale moves in log space (a zoom's speed looks even), on one curve for every move:
//   E(u) = 1 − (1 − u^2.5)^5. It starts from rest with no push (speed and acceleration both from
//   nothing), is fastest 44% of the way and settles long and soft (the last 30% of the time is
//   the last 7% of the way); no overshoot. In, out and from one
//   framing to the next alike: every move lands softly.
// - The window's centre moves with the scale so that one point of the picture stays where it is on
//   screen (the centre is linear in 1/scale): a pure zoom, no drift and no snap. Between two
//   framings of the same scale that is a straight pan on the same curve.
// - A move lasts as long as it is far (easeFor: 1.15× half a second, 1.5× a second), unless the zoom
//   says (`ease`; 0 is a cut).
// - A punch-in that follows another within GLIDE seconds isn't left and entered again: the window
//   glides from the one framing to the next (not over a cut to another shot: the framing was for
//   the shot before). One inside another (a zoom within a jump cut's
//   punch-in) glides from it and back to it.
// - A crop is the picture the zooms are in: they are composed with it.
//
// It is drawn by ffmpeg's perspective filter, which reads the picture between pixels (a 1/256-pixel
// table, cubic): scale + crop moved in whole (even) pixels, which is the stair-step a slow zoom
// showed. The filter knows frames, not seconds: `in` is the frame's number in the part, from 1.

import { trackAt, trackExpr } from "./track.ts";

export type Key = { t: number; x: number; y: number };
export type CamZoom = { id: string; a: number; b: number; scale: number; cx: number; cy: number; ease: number | null /* seconds; null: as long as the move is far */; crop?: boolean; blur?: boolean; track?: Key[] };
/** A framing: the log of its scale and its centre (fractions of the picture); followed, the centre is its track's. */
export type Framing = { L: number; cx: number; cy: number; track?: Key[] };
/** A stretch of the camera's path: held on `from`, or moving from it to `to`. crop: the picture it is in. */
export type CamSeg = { a: number; b: number; from: Framing; to: Framing | null; crop: Framing | null; blur: boolean; span?: [number, number] /* a move cut by a crop's edge: when the whole of it starts and ends */ };

export const GLIDE = 1.5;
export const EASE_MIN = 0.35;
export const EASE_MAX = 1.5;
const WIDE: Framing = { L: 0, cx: 0.5, cy: 0.5 };

/** The curve of every move, 0..1 → 0..1. */
export const curve = (u: number) => 1 - Math.pow(1 - Math.pow(Math.max(0, Math.min(1, u)), 2.5), 5);

/**
 * How long a move from one framing to another should last: 0.32 s and 1.6 s for each e-fold of
 * scale (1.15× 0.54 s, 1.3× 0.74 s, 1.5× 0.97 s, 2× 1.43 s), a pan counted by the screens it
 * crosses (half a screen at one scale: 1.28 s).
 */
export function easeFor(from: { L: number; cx: number; cy: number }, to: { L: number; cx: number; cy: number }): number {
  // (in screens of the wider framing; a zoom alone moves the centre up to half the change of the window: not a pan)
  const wide = Math.exp(Math.min(from.L, to.L));
  const pan = Math.max(0, Math.hypot(to.cx - from.cx, to.cy - from.cy) - 0.5 * Math.abs(Math.exp(-from.L) - Math.exp(-to.L))) * wide;
  const far = Math.abs(to.L - from.L) + 1.2 * pan;
  return Math.round(Math.max(EASE_MIN, Math.min(EASE_MAX, 0.32 + 1.6 * far)) * 1000) / 1000;
}

/** A zoom's framing, its window kept inside the picture (so is every window between two such). */
function framing(z: CamZoom): Framing {
  const L = Math.log(Math.max(1, z.scale));
  const half = 0.5 / Math.max(1, z.scale);
  const fit = (v: number) => Math.max(half, Math.min(1 - half, v));
  return { L, cx: fit(z.cx), cy: fit(z.cy), track: z.track?.length ? z.track.map((k) => ({ t: k.t, x: fit(k.x), y: fit(k.y) })) : undefined };
}

type Run = { a: number; b: number; z: CamZoom | null };

/** Which zoom has the picture when: the one that began last among those on (one inside another takes over, then gives it back). */
function runs(zs: CamZoom[]): Run[] {
  const ts = [...new Set(zs.flatMap((z) => [z.a, z.b]))].sort((x, y) => x - y);
  const out: Run[] = [];
  for (let i = 0; i + 1 < ts.length; i++) {
    const mid = (ts[i] + ts[i + 1]) / 2;
    let on: CamZoom | null = null;
    for (const z of zs) if (z.a <= mid && mid < z.b && (!on || z.a >= on.a)) on = z;
    const last = out[out.length - 1];
    if (last && last.z === on && Math.abs(last.b - ts[i]) < 1e-9) last.b = ts[i + 1];
    else out.push({ a: ts[i], b: ts[i + 1], z: on });
  }
  return out;
}

const cut = (z: CamZoom) => z.ease !== null && z.ease <= 0.001;

/**
 * The camera's path over the whole timeline: stretches in order, none overlapping; nothing where
 * the picture is whole. cuts: where the edit goes to another shot.
 */
export function cameraPath(zooms: CamZoom[], cuts: number[] = []): CamSeg[] {
  const zs = zooms.filter((z) => !z.crop && z.b > z.a);
  const rs = runs(zs);
  // back to back: the wide stretch between two eased punch-ins goes, each side holding to its middle
  for (let i = 1; i + 1 < rs.length; i++) {
    const [p, gap, q] = [rs[i - 1], rs[i], rs[i + 1]];
    if (gap.z || !p.z || !q.z || gap.b - gap.a > GLIDE || cut(p.z) || cut(q.z)) continue;
    if (cuts.some((c) => c > gap.a - 1e-6 && c < gap.b + 1e-6)) continue;
    const m = (gap.a + gap.b) / 2;
    p.b = m;
    q.a = m;
    rs.splice(i, 1);
    i--;
  }
  // each change of framing: when it starts and ends (inside the zoom for an in and an out, about
  // the change for a glide), no move taking more than its share of the stretch it is in
  type Move = { at: number; before: number; after: number; from: Framing; to: Framing; blur: boolean };
  const moves: Move[] = [];
  const frames = rs.map((r) => (r.z ? framing(r.z) : WIDE));
  for (let i = 0; i <= rs.length; i++) {
    const p = i > 0 ? rs[i - 1] : null;
    const q = i < rs.length ? rs[i] : null;
    if (!p?.z && !q?.z) continue;
    const at = p ? p.b : q!.a;
    // whose edge it is: the zoom that begins here, or else the one that ends here
    const begins = !!q?.z && Math.abs(q.z.a - at) < 1e-9;
    const ends = !!p?.z && Math.abs(p.z.b - at) < 1e-9;
    const own = begins ? q!.z! : ends ? p!.z! : (q?.z ?? p!.z!);
    // (one that ends in a cut where the next begins eased: cut to the whole picture, and in from there)
    const from = begins && ends && cut(p!.z!) && !cut(own) ? WIDE : p ? frames[i - 1] : WIDE;
    const to = q ? frames[i] : WIDE;
    const glide = from !== WIDE && to !== WIDE;
    const T = cut(own) ? 0 : Math.max(EASE_MIN, own.ease ?? easeFor(at0(from, at), at0(to, at)));
    moves.push({ at, before: glide ? T / 2 : from !== WIDE ? T : 0, after: glide ? T / 2 : from !== WIDE ? 0 : T, from, to, blur: !!own.blur });
  }
  // (a move's share: what its stretch has, split with the move at the stretch's other end, a tenth left to hold)
  for (let i = 0; i < rs.length; i++) {
    if (!rs[i].z) continue;
    const into = moves.find((m) => Math.abs(m.at - rs[i].a) < 1e-9 && m.after > 0);
    const out = moves.find((m) => Math.abs(m.at - rs[i].b) < 1e-9 && m.before > 0);
    const want = (into?.after ?? 0) + (out?.before ?? 0);
    const room = 0.9 * (rs[i].b - rs[i].a);
    if (want <= room) continue;
    if (into) into.after *= room / want;
    if (out) out.before *= room / want;
  }
  const segs: CamSeg[] = [];
  let t = rs.length ? rs[0].a : 0;
  let cur = WIDE;
  for (const m of moves) {
    const a = m.at - m.before;
    const b = m.at + m.after;
    if (a > t + 1e-9 && cur !== WIDE) segs.push({ a: t, b: a, from: cur, to: null, crop: null, blur: false });
    if (b > a + 1e-9) segs.push({ a, b, from: m.from, to: m.to, crop: null, blur: m.blur });
    cur = m.to;
    t = b;
  }
  return withCrops(segs, zooms.filter((z) => z.crop && z.b > z.a));
}

const at0 = (f: Framing, t: number) => (f.track ? { L: f.L, ...keyAt(f.track, t) } : f);
function keyAt(keys: Key[], t: number): { cx: number; cy: number } {
  const p = trackAt(keys, t);
  return { cx: p.x, cy: p.y };
}

/** The path with the crops it is in: cut at their edges, the crop's framing on each piece; a crop alone is a held piece. */
function withCrops(segs: CamSeg[], crops: CamZoom[]): CamSeg[] {
  if (!crops.length) return segs;
  const cr = runs(crops);
  const out: CamSeg[] = [];
  for (const r of [{ a: -Infinity, b: cr[0].a, z: null }, ...cr, { a: cr[cr.length - 1].b, b: Infinity, z: null }]) {
    const crop = r.z ? framing({ ...r.z, track: undefined }) : null;
    let t = r.a;
    for (const s of segs) {
      const a = Math.max(s.a, r.a);
      const b = Math.min(s.b, r.b);
      if (b <= a + 1e-9) continue;
      if (crop && a > t + 1e-9) out.push({ a: t, b: a, from: WIDE, to: null, crop, blur: false });
      out.push({ ...s, a, b, crop, ...(s.to ? { span: s.span ?? [s.a, s.b] } : {}) });
      t = b;
    }
    if (crop && r.b > t + 1e-9) out.push({ a: t, b: r.b, from: WIDE, to: null, crop, blur: false });
  }
  return out;
}

/** The window at time t: its scale and centre (for a check, a test, a drawing of the path). */
export function windowAt(segs: CamSeg[], t: number): { scale: number; cx: number; cy: number } {
  const s = segs.find((x) => t >= x.a - 1e-9 && t < x.b - 1e-9);
  if (!s) return { scale: 1, cx: 0.5, cy: 0.5 };
  const [a, b] = s.span ?? [s.a, s.b];
  const A = at0(s.from, t);
  let q = Math.exp(-A.L);
  let cx = A.cx;
  let cy = A.cy;
  if (s.to) {
    const B = at0(s.to, t);
    const e = curve((t - a) / (b - a));
    const dL = B.L - A.L;
    q = Math.exp(-(A.L + dL * e));
    const w = Math.abs(dL) < 1e-3 ? e : (Math.exp(-dL * e) - 1) / (Math.exp(-dL) - 1);
    cx = A.cx + (B.cx - A.cx) * w;
    cy = A.cy + (B.cy - A.cy) * w;
  }
  if (s.crop) {
    const qc = Math.exp(-s.crop.L);
    cx = s.crop.cx + (cx - 0.5) * qc;
    cy = s.crop.cy + (cy - 0.5) * qc;
    q *= qc;
  }
  return { scale: 1 / q, cx, cy };
}

export type Win = { scale: number; cx: number; cy: number };

/**
 * The window when it is one window all through a..b (held, or the whole picture), else null: it
 * moves there, follows something, or is another after a cut or a zoom inside. Looked at where
 * every stretch of the path in a..b starts and ends (a move goes one way: its ends say how far).
 */
export function steadyWindow(segs: CamSeg[], a: number, b: number): Win | null {
  const eps = 1e-4;
  const w = windowAt(segs, a + eps);
  const ts = [Math.max(a + eps, b - eps)];
  for (const s of segs) {
    if (s.b <= a + eps || s.a >= b - eps) continue;
    if ((s.from.track?.length ?? 0) > 1 || (s.to?.track?.length ?? 0) > 1) return null;
    ts.push(Math.max(a, s.a) + eps, Math.min(b, s.b) - eps);
    if (s.a - eps > a) ts.push(s.a - eps);
    if (s.b + eps < b) ts.push(s.b + eps);
  }
  for (const t of ts) {
    const v = windowAt(segs, t);
    if (Math.abs(v.scale / w.scale - 1) > 0.005 || Math.hypot(v.cx - w.cx, v.cy - w.cy) > 0.005) return null;
  }
  return w;
}
/** The crop alone at time t (a zoom's centre is given in it): its window on the picture. */
export function cropAt(segs: CamSeg[], t: number): Win {
  const c = segs.find((x) => t >= x.a - 1e-9 && t < x.b - 1e-9)?.crop;
  return c ? { scale: Math.exp(c.L), cx: c.cx, cy: c.cy } : { scale: 1, cx: 0.5, cy: 0.5 };
}
/** A box [x, y, w, h] or a point [x, y] on the frame a window showed, on the picture (fractions of each). */
export const toPicture = (w: Win, v: number[]): number[] => [w.cx + (v[0] - 0.5) / w.scale, w.cy + (v[1] - 0.5) / w.scale, ...(v.length === 4 ? [v[2] / w.scale, v[3] / w.scale] : [])].map(r4);
/** The other way: a box or a point on the picture, on the frame a window shows. */
export const fromPicture = (w: Win, v: number[]): number[] => [0.5 + (v[0] - w.cx) * w.scale, 0.5 + (v[1] - w.cy) * w.scale, ...(v.length === 4 ? [v[2] * w.scale, v[3] * w.scale] : [])].map(r4);
const r4 = (x: number) => Math.round(x * 1e4) / 1e4;
/**
 * A path followed on the picture (keys: seconds of the source after the op's start at t0, played
 * at rate) as the window shows it: each place through the window at its own time, so what is
 * drawn over the frame stays on the thing under a zoom or a crop, held or moving.
 */
export function keysSeen(win: (t: number) => Win, t0: number, rate: number, keys: Key[]): Key[] {
  return keys.map((k) => {
    const [x, y] = fromPicture(win(t0 + k.t / (rate || 1) + 1e-4), [k.x, k.y]);
    return { t: k.t, x, y };
  });
}

const num = (x: number) => String(Math.round(x * 1e6) / 1e6);

/**
 * The filter that draws the path over a part (t0..t1 of the timeline, n frames at F a second, Fa as
 * ffmpeg takes it; the picture W×H), or null when the part's picture is whole. On only while the
 * window isn't the whole picture. moving: the frames (from, to, of the part) of each move with
 * motion blur asked; blur: the same path a part of a frame earlier and later, on for those frames
 * only (what the shutter saw while it was open).
 */
export function cameraFilter(path: CamSeg[], W: number, H: number, F: number, Fa: string, t0: number, t1: number): { filter: string; moving: [number, number][]; blur: string[] } | null {
  const main = cameraAt(path, W, H, F, Fa, t0, t1, 0);
  if (!main) return null;
  // (only the moves that blur: the samples are on for their frames alone)
  const blur = main.moving.length ? SHUTTER.map((d) => cameraAt(path.filter((s) => s.to && s.blur), W, H, F, Fa, t0, t1, d)!.filter.replace(/:eval=\w+(:enable='[^']*')?$/, `:eval=frame:enable='${main.moving.map(([a, b]) => `between(n,${a},${b})`).join("+")}'`)) : [];
  return { ...main, blur };
}

/** Where the open shutter is sampled besides the frame's own moment, in frames (a 216° shutter, three samples). */
const SHUTTER = [-0.3, 0.3];

function cameraAt(path: CamSeg[], W: number, H: number, F: number, Fa: string, t0: number, t1: number, shift: number): { filter: string; moving: [number, number][] } | null {
  const IN = shift ? `(in${shift < 0 ? "" : "+"}${shift})` : "in";
  const n = Math.round((t1 - t0) * F);
  const fr = (t: number) => Math.round((t - t0) * F * 1000) / 1000;
  const segs = path.filter((s) => s.b > t0 + 0.5 / F && s.a < t1 - 0.5 / F);
  if (!segs.length) return null;
  const tv = `(${IN}/${Fa})`; // (a track's time: seconds of the part, a frame on, as `in` counts from 1)
  const trk = (f: Framing, axis: "x" | "y", s: CamSeg): string | null => {
    if (!f.track) return null;
    // the keys of this stretch of the part, with the one before it and the one after (the line into
    // it and out of it: keys are as far apart as the footage is slowed, 0.8 s at a quarter speed)
    const lo = Math.max(s.a, t0);
    const hi = Math.min(s.b, t1);
    const i0 = Math.max(0, f.track.findLastIndex((k) => k.t <= lo));
    const i1 = f.track.findIndex((k) => k.t >= hi);
    const keys = f.track.slice(i0, i1 < 0 ? f.track.length : i1 + 1).map((k) => ({ t: k.t - t0 + 1 / F, v: k[axis] }));
    return keys.length ? trackExpr(keys, tv) : null;
  };
  // one side of the window, in pixels of the picture: side −1 its left or top, +1 its right or bottom
  const edge = (s: CamSeg, axis: "x" | "y", side: -1 | 1): string => {
    const S = axis === "x" ? W : H;
    const qc = s.crop ? Math.exp(-s.crop.L) : 1;
    const base = S * (s.crop ? s.crop[axis === "x" ? "cx" : "cy"] - 0.5 * qc : 0) - 0.5; // + S·qc·c + k·qc·q
    const k = side < 0 ? -(S - 1) / 2 : (S + 1) / 2;
    const ca = axis === "x" ? s.from.cx : s.from.cy;
    const qa = Math.exp(-s.from.L);
    const ta = trk(s.from, axis, s);
    if (!s.to) return ta ? `${num(base + k * qc * qa)}+${num(S * qc)}*(${ta})` : num(base + S * qc * ca + k * qc * qa);
    const cb = axis === "x" ? s.to.cx : s.to.cy;
    const dL = s.to.L - s.from.L;
    const [a, b] = s.span ?? [s.a, s.b];
    const e = `(1-pow(1-pow(clip((${IN}-${num(fr(a) + 1)})/${num((b - a) * F)},0,1),2.5),5))`;
    const tb = trk(s.to, axis, s);
    const pan = Math.abs(dL) < 1e-3;
    if (!ta && !tb) {
      // the centre is linear in 1/scale, so the edge is too: A + B·exp(−dL·E) (a pan: A + B·E)
      if (pan) return `${num(base + S * qc * ca + k * qc * qa)}+${num(S * qc * (cb - ca))}*${e}`;
      const qb = Math.exp(-s.to.L);
      const slope = (S * qc * (cb - ca)) / (qb - qa);
      return `${num(base + S * qc * ca - slope * qa)}+${num((slope + k * qc) * qa)}*exp(${num(-dL)}*${e})`;
    }
    const A = ta ? `(${ta})` : num(ca);
    const B = tb ? `(${tb})` : num(cb);
    const w = pan ? e : `(exp(${num(-dL)}*${e})-1)*${num(1 / (Math.exp(-dL) - 1))}`;
    const q = pan ? num(k * qc * qa) : `${num(k * qc * qa)}*exp(${num(-dL)}*${e})`;
    return `${num(base)}+${q}+${num(S * qc)}*(${A}+(${B}-${A})*${w})`;
  };
  const whole = segs.length === 1 && segs[0].a <= t0 + 0.5 / F && segs[0].b >= t1 - 0.5 / F;
  const still = whole && !segs[0].to && !segs[0].from.track;
  // each side over the part: the stretches in order, by the frame each ends before
  const over = (axis: "x" | "y", side: -1 | 1): string => {
    let e = edge(segs[segs.length - 1], axis, side);
    for (let i = segs.length - 2; i >= 0; i--) e = `if(lt(${IN},${num(fr(segs[i].b) + 1)}),${edge(segs[i], axis, side)},${e})`;
    return e;
  };
  const [l, r, t, b] = [over("x", -1), over("x", 1), over("y", -1), over("y", 1)];
  // on for the frames the window isn't the whole picture (the stretches, joined where they touch)
  const on: [number, number][] = [];
  for (const s of segs) {
    const a = Math.max(0, Math.ceil(fr(s.a) - 1e-6));
    const z = Math.min(n, Math.ceil(fr(s.b) - 1e-6)) - 1;
    if (z < a) continue;
    const last = on[on.length - 1];
    if (last && a <= last[1] + 1) last[1] = Math.max(last[1], z);
    else on.push([a, z]);
  }
  if (!on.length) return null;
  const enable = on.length === 1 && on[0][0] <= 0 && on[0][1] >= n - 1 ? "" : `:enable='${on.map(([a, z]) => `between(n,${a},${z})`).join("+")}'`;
  const moving: [number, number][] = [];
  for (const s of segs) {
    if (!s.to || !s.blur) continue;
    const a = Math.max(0, Math.ceil(fr(s.a) - 1e-6));
    const z = Math.min(n, Math.ceil(fr(s.b) - 1e-6)) - 1;
    if (z > a) moving.push([a, z]);
  }
  return { filter: `perspective=x0='${l}':y0='${t}':x1='${r}':y1='${t}':x2='${l}':y2='${b}':x3='${r}':y3='${b}':interpolation=cubic:sense=source:eval=${still ? "init" : "frame"}${enable}`, moving };
}

/**
 * A slow push into a still or a cutaway (3.5% over its length, so it isn't dead), read between
 * pixels like the camera's moves: k0 frames of it are before this piece, it lasts n in all.
 */
export function pushFilter(k0: number, n: number): string {
  const q = `(1/(1+0.035*(${k0}+in-1)/${n}))`;
  const side = (S: "W" | "H", sign: "-" | "+") => `${S}/2-0.5${sign}(${S}${sign}1)/2*${q}`;
  return `perspective=x0='${side("W", "-")}':y0='${side("H", "-")}':x1='${side("W", "+")}':y1='${side("H", "-")}':x2='${side("W", "-")}':y2='${side("H", "+")}':x3='${side("W", "+")}':y3='${side("H", "+")}':interpolation=cubic:sense=source:eval=frame`;
}
