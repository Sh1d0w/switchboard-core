// switchboard_video: hand-drawn marks. A circle, an arrow, an underline is drawn the way an
// editor's marker draws it: an open loop that overshoots where it began, a curved shaft with a
// head that lands last, strokes that swell and taper with the pressure of a pen, a little
// unevenness seeded per mark so it is the same in every frame (no boiling).
//
// Each stroke is a ribbon: its centre line sampled densely, offset each side by half its width at
// that point, closed by round caps, filled. Drawing it on is drawing a longer piece of it each
// frame (one libass event per frame while it draws), so the reveal follows the path itself.

export type P = [number, number];

/** A small deterministic random source per mark (mulberry32 seeded from its id). */
export function rng(seed: string): () => number {
  let h = 1779033703 ^ seed.length;
  for (let i = 0; i < seed.length; i++) {
    h = Math.imul(h ^ seed.charCodeAt(i), 3432918353);
    h = (h << 13) | (h >>> 19);
  }
  let a = h >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) | 0;
    let t = Math.imul(a ^ (a >>> 15), 1 | a);
    t = (t + Math.imul(t ^ (t >>> 7), 61 | t)) ^ t;
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

export type Stroke = {
  pts: P[];
  width: number; // at its widest (mid-stroke, full pressure)
  taperIn?: number; // the share of its length over which it swells from the pen landing (0: blunt)
  taperOut?: number; // and thins as the pen lifts
  pressure?: number; // how much the width wanders along it
  belly?: number; // how much thicker its middle is than its ends (a marker pressed harder mid-stroke)
  phase?: number;
  flat?: boolean; // square ends (a chisel marker), not round
  skew?: number; // flat ends cut at a slant (a chisel's angle), in widths
  rough?: number; // the edges' unevenness, a share of the width
};

const len = (a: P, b: P) => Math.hypot(b[0] - a[0], b[1] - a[1]);

/** Cumulative lengths along a polyline. */
function cumul(pts: P[]): number[] {
  const c = [0];
  for (let i = 1; i < pts.length; i++) c.push(c[i - 1] + len(pts[i - 1], pts[i]));
  return c;
}

const swell = (x: number) => {
  const t = Math.max(0, Math.min(1, x));
  return t * (2 - t);
};

/** The width of a stroke at u (0..1 along it): tapered at its ends, fuller mid-stroke, wandering with the pen's pressure. */
function widthAt(s: Stroke, u: number): number {
  const tin = s.taperIn ?? 0.12;
  const tout = s.taperOut ?? 0.2;
  const a = tin > 0 ? 0.22 + 0.78 * swell(u / tin) : 1;
  const b = tout > 0 ? 0.12 + 0.88 * swell((1 - u) / tout) : 1;
  const bl = s.belly ?? 0.16;
  const belly = 1 - bl + bl * Math.sin(Math.PI * Math.max(0, Math.min(1, u)));
  const ph = s.phase ?? 0;
  const pr = 1 + (s.pressure ?? 0.1) * (0.6 * Math.sin(2 * Math.PI * (u * 1.3 + ph)) + 0.4 * Math.sin(2 * Math.PI * (u * 3.1 + ph * 1.7)));
  return s.width * a * b * belly * pr;
}

/** A marker's ragged edge: an offset (px) at arc length d along one side, the same in every frame. */
function edge(s: Stroke, side: number, d: number): number {
  const k = (s.rough ?? 0.07) * s.width;
  if (k <= 0) return 0;
  const W = Math.max(1, s.width);
  const ph = (s.phase ?? 0) * 6.283 + side * 2.1;
  return k * (0.55 * Math.sin(d / (W * 1.9) + ph) + 0.3 * Math.sin(d / (W * 0.73) + ph * 1.7) + 0.15 * Math.sin(d / (W * 0.31) + ph * 2.9));
}

/** The outline of the first f (0..1) of a stroke, as libass drawing commands (in 1/8 px: \p4). */
export function ribbon(s: Stroke, f = 1, grow = 0): string {
  const pts = s.pts;
  if (pts.length < 2 || f <= 0) return "";
  const c = cumul(pts);
  const L = c[c.length - 1];
  if (L <= 0) return "";
  const upto = Math.max(1e-3, Math.min(1, f)) * L;
  // the centre line up to there, resampled about every half width (so the ragged edge has room to show)
  const ds = Math.max(1.5, s.width * 0.5);
  const cen: P[] = [pts[0]];
  const ds_: number[] = [0];
  for (let i = 1; i < pts.length && c[i - 1] < upto; i++) {
    const segEnd = Math.min(c[i], upto);
    const seg = c[i] - c[i - 1];
    const n = Math.max(1, Math.ceil((segEnd - c[i - 1]) / ds));
    for (let k = 1; k <= n; k++) {
      const d = c[i - 1] + ((segEnd - c[i - 1]) * k) / n;
      const t = seg > 0 ? (d - c[i - 1]) / seg : 1;
      cen.push([pts[i - 1][0] + (pts[i][0] - pts[i - 1][0]) * t, pts[i - 1][1] + (pts[i][1] - pts[i - 1][1]) * t]);
      ds_.push(d);
    }
  }
  if (cen.length < 2) return "";
  const left: P[] = [];
  const right: P[] = [];
  const ws: number[] = [];
  const tans: P[] = [];
  for (let i = 0; i < cen.length; i++) {
    const p0 = cen[Math.max(0, i - 1)];
    const p1 = cen[Math.min(cen.length - 1, i + 1)];
    let tx = p1[0] - p0[0];
    let ty = p1[1] - p0[1];
    const tl = Math.hypot(tx, ty) || 1;
    tx /= tl;
    ty /= tl;
    tans.push([tx, ty]);
    const w = (widthAt(s, ds_[i] / L) + grow) / 2;
    ws.push(w);
    const wl = Math.max(0.3, w + edge(s, 1, ds_[i]));
    const wr = Math.max(0.3, w + edge(s, -1, ds_[i]));
    left.push([cen[i][0] - ty * wl, cen[i][1] + tx * wl]);
    right.push([cen[i][0] + ty * wr, cen[i][1] - tx * wr]);
  }
  const n = cen.length - 1;
  if (s.flat && s.skew) {
    // a chisel's ends: cut at a slant (the same slant in the picture whichever way the stroke runs)
    for (const i of [0, n]) {
      const k = s.skew * ws[i];
      left[i] = [left[i][0] + tans[i][0] * k, left[i][1] + tans[i][1] * k];
      right[i] = [right[i][0] - tans[i][0] * k, right[i][1] - tans[i][1] * k];
    }
  }
  // round caps: half circles around each end
  const cap = (c0: P, from: P, w: number): P[] => {
    const a0 = Math.atan2(from[1] - c0[1], from[0] - c0[0]);
    const out: P[] = [];
    for (let k = 1; k < 6; k++) {
      const a = a0 + (Math.PI * k) / 6;
      out.push([c0[0] + Math.cos(a) * w, c0[1] + Math.sin(a) * w]);
    }
    return out;
  };
  const ring: P[] = [...left, ...(s.flat ? [] : cap(cen[n], left[n], ws[n])), ...right.reverse(), ...(s.flat ? [] : cap(cen[0], right[right.length - 1], ws[0]))];
  const q = (x: number) => Math.round(x * 8);
  return `m ${q(ring[0][0])} ${q(ring[0][1])} l ${ring.slice(1).map((p) => `${q(p[0])} ${q(p[1])}`).join(" ")}`;
}

const bez2 = (a: P, c: P, b: P, t: number): P => [(1 - t) ** 2 * a[0] + 2 * (1 - t) * t * c[0] + t * t * b[0], (1 - t) ** 2 * a[1] + 2 * (1 - t) * t * c[1] + t * t * b[1]];

/** A line from a to b, bowed a little and wobbling, as dense points. */
export function handLine(a: P, b: P, r: () => number, bow = 0.03, n = 40): P[] {
  const L = len(a, b);
  const nx = -(b[1] - a[1]) / (L || 1);
  const ny = (b[0] - a[0]) / (L || 1);
  const k = (r() - 0.5) * 2 * bow * L;
  const ph = r() * 6.28;
  const out: P[] = [];
  for (let i = 0; i <= n; i++) {
    const t = i / n;
    const wob = Math.sin(t * Math.PI) * k + Math.sin(t * 9.4 + ph) * L * 0.0025;
    out.push([a[0] + (b[0] - a[0]) * t + nx * wob, a[1] + (b[1] - a[1]) * t + ny * wob]);
  }
  return out;
}

// ---------------------------------------------------------------- the marks

// draw[i]: the share of the draw-on time stroke i takes [from, to]; passes: each stroke is its own
// layer of translucent ink (a highlighter's second pass darkens where it overlaps the first)
export type Mark = { strokes: Stroke[]; draw: number[][]; passes?: boolean };

/** A fitted loop's room each side [top, right, bottom, left] from its room across the short way: more at its ends, so they come out round. */
export const loopPads = (w: number, h: number, py: number): number[] => {
  const px = Math.max(py * 1.5, Math.min(w, h) * 0.6);
  return w >= h ? [py, px, py, px] : [px, py, px, py];
};

/** How a mark is fitted to what it marks: `pad`, how far its line runs from each side of the box [top, right, bottom, left] (px); `strict`, the line never enters the box (words: a loop round them is squarer, not cut through their corners). */
export type Fit = { pad?: number[]; strict?: boolean };

/**
 * An open, overshooting loop around a box (x, y, w, h in pixels). Round a face it is a hand's
 * ellipse, passing near the box's corners. Round words (`strict`, or a box much wider than tall)
 * it is fitted: its line keeps `pad` from each side and never enters the box, squarer the less
 * room it has, starting on its roomiest side.
 */
export function circleMark(x: number, y: number, w: number, h: number, width: number, r: () => number, fit: Fit = {}): Mark {
  const cx = x + w / 2;
  const cy = y + h / 2;
  const long = Math.max(w, h);
  const short = Math.min(w, h);
  const strict = fit.strict ?? long >= short * 2.2;
  let pad = fit.pad;
  if (!pad) {
    if (strict) {
      const py = Math.max(1.3 * width, Math.min(3 * width, 0.38 * short)) + width / 2;
      pad = loopPads(w, h, py);
    } else pad = [h * 0.14 + width, w * 0.12 + width, h * 0.14 + width, w * 0.12 + width];
  }
  const rad = [h / 2 + pad[0], w / 2 + pad[1], h / 2 + pad[2], w / 2 + pad[3]];
  // how far the line may wander inward (a share of its radius) before it touches the box
  const room = strict ? Math.max(0, Math.min(1, ...pad.map((q, i) => (q - width / 2 - 1) / rad[i]))) : 1;
  const grow = Math.min(0.14, 0.55 * room);
  const wob = Math.min(1, (0.45 * room) / 0.16);
  const u1 = r();
  const u2 = r();
  const u3 = r();
  const ph = r() * 6.28;
  const phase = r();
  const tilt0 = ((u1 - 0.5) * 14 * Math.PI) / 180;
  let start = -Math.PI * (0.55 + u2 * 0.15);
  if (strict) {
    // from the roomiest side (left before right before top before bottom), a little before its middle
    const order = [3, 1, 0, 2];
    const side = order.reduce((a, b) => (pad![b] > pad![a] + 0.5 ? b : a), order[0]);
    start = [-Math.PI / 2, 0, Math.PI / 2, Math.PI][side] + 0.2 + (u2 - 0.5) * 0.3;
  }
  const sweep = Math.PI * 2 * (strict ? 1.07 + u3 * 0.05 : 1.13 + u3 * 0.07);
  const N = 160;
  const gen = (n: number, tilt: number): P[] => {
    const pts: P[] = [];
    const e = 2 / n;
    for (let i = 0; i <= N; i++) {
      const t = i / N;
      const th = start + sweep * t;
      // a loop that grows a little as it goes round, so its end passes outside its start
      // (and isn't a true ellipse: a hand's loop is egg-shaped, flatter on one side)
      const k = (1 - grow + grow * t + wob * (0.045 * Math.sin(2 * th + ph) + 0.025 * Math.sin(3 * th + ph * 1.3) + 0.01 * Math.sin(5 * th + ph * 2))) / (1 + wob * 0.08);
      const c = Math.cos(th);
      const s = Math.sin(th);
      const ex = Math.sign(c) * Math.pow(Math.abs(c), e) * (c >= 0 ? rad[1] : rad[3]) * k;
      const ey = Math.sign(s) * Math.pow(Math.abs(s), e) * (s >= 0 ? rad[2] : rad[0]) * k;
      pts.push([cx + ex * Math.cos(tilt) - ey * Math.sin(tilt), cy + ex * Math.sin(tilt) + ey * Math.cos(tilt)]);
    }
    return pts;
  };
  let pts = gen(2, tilt0);
  if (strict) {
    // squarer until the line clears the box (its corners first); with the least tilt a wide loop bears
    const tilt = tilt0 * Math.min(1, (1.2 * short) / long);
    const e = width / 2 + 1;
    // (the box's very corners are let go, a fifth of its short side: letters don't fill them)
    const cut = short * 0.2;
    const clears = (q: P[]) =>
      !q.some((p) => {
        const dx = Math.min(p[0] - (x - e), x + w + e - p[0]);
        const dy = Math.min(p[1] - (y - e), y + h + e - p[1]);
        return dx > 0 && dy > 0 && dx + dy > cut;
      });
    for (const [n, tl] of [[2, tilt], [2.4, tilt], [2.9, tilt], [3.5, tilt], [4.2, tilt], [5, tilt / 2], [6.5, 0], [9, 0]]) {
      pts = gen(n, tl);
      if (clears(pts)) break;
    }
  }
  return { strokes: [{ pts, width, taperIn: 0.06, taperOut: 0.14, phase }], draw: [[0, 1]] };
}

/** A box drawn in one stroke, its corners a little rounded, its end running past its start. */
export function boxMark(x: number, y: number, w: number, h: number, width: number, r: () => number, fit: Fit = {}): Mark {
  const pad = fit.pad ?? [width * 1.6, width * 1.6, width * 1.6, width * 1.6];
  // (uneven corners, but never nearer the box than half the room there)
  const j = (room: number) => (r() - 0.5) * Math.min(width * 1.4, Math.max(0, room - width / 2 - 1));
  const c: P[] = [
    [x - pad[3] + j(pad[3]), y - pad[0] + j(pad[0])], [x + w + pad[1] + j(pad[1]), y - pad[0] + j(pad[0])], [x + w + pad[1] + j(pad[1]), y + h + pad[2] + j(pad[2])], [x - pad[3] + j(pad[3]), y + h + pad[2] + j(pad[2])],
  ];
  const pts: P[] = [];
  const bow = Math.min(0.02, (Math.min(...pad) * 0.4) / Math.max(w, h, 1));
  for (let i = 0; i < 4; i++) pts.push(...handLine(c[i], c[(i + 1) % 4], r, bow, 30).slice(i ? 1 : 0));
  // past the start along the top
  const over = handLine(c[0], [c[0][0] + (c[1][0] - c[0][0]) * 0.14, c[0][1] + (c[1][1] - c[0][1]) * 0.14 - Math.min(width * 0.8, pad[0] * 0.3)], r, bow, 8);
  pts.push(...over.slice(1));
  return { strokes: [{ pts, width: width * 0.9, taperIn: 0.03, taperOut: 0.05, phase: r() }], draw: [[0, 1]] };
}

/** An underline under a box: a quick stroke, rising a touch at its end. `drop`: how far under the box its line runs (px). */
export function underlineMark(x: number, y: number, w: number, h: number, width: number, r: () => number, drop = width * 1.4): Mark {
  const y0 = y + h + drop;
  // (its wander and its rise never reach the words over it)
  const free = Math.max(0, drop - width / 2 - 1.5);
  const a: P = [x - w * 0.03, y0 + (r() - 0.5) * Math.min(width, free)];
  const b: P = [x + w * 1.04, y0 - Math.min(w * 0.025 + r() * width, free)];
  return { strokes: [{ pts: handLine(a, b, r, Math.min(0.025, (free * 0.5) / Math.max(1, w)), 40), width, taperIn: 0.08, taperOut: 0.3, phase: r() }], draw: [[0, 1]] };
}

/**
 * Keeps a mark inside a rectangle (x0, y0, x1, y1: the frame's safe area): what runs past a side
 * is pulled back toward the anchor (what the mark is about), that side only, so a loop round a
 * head at the top of the frame flattens there instead of being cut off by the edge.
 */
export function keepIn(m: Mark, anchor: P, rect: number[]): Mark {
  const pts = m.strokes.flatMap((s) => s.pts);
  if (!pts.length) return m;
  const e = Math.max(...m.strokes.map((s) => s.width)) * 0.6; // (half the line, and its unevenness)
  const lim = [rect[0] + e, rect[1] + e, rect[2] - e, rect[3] - e];
  if (lim[0] >= lim[2] || lim[1] >= lim[3]) return m;
  const lo = [Math.min(...pts.map((p) => p[0])), Math.min(...pts.map((p) => p[1]))];
  const hi = [Math.max(...pts.map((p) => p[0])), Math.max(...pts.map((p) => p[1]))];
  if (lo[0] >= lim[0] && lo[1] >= lim[1] && hi[0] <= lim[2] && hi[1] <= lim[3]) return m;
  const an = [Math.max(lim[0], Math.min(lim[2], anchor[0])), Math.max(lim[1], Math.min(lim[3], anchor[1]))];
  const fix = (v: number, k: 0 | 1): number => {
    const a = an[k];
    if (v < a && lo[k] < lim[k]) return a - ((a - v) * (a - lim[k])) / (a - lo[k]);
    if (v > a && hi[k] > lim[k + 2]) return a + ((v - a) * (lim[k + 2] - a)) / (hi[k] - a);
    return v;
  };
  return { ...m, strokes: m.strokes.map((s) => ({ ...s, pts: s.pts.map((p) => [fix(p[0], 0), fix(p[1], 1)] as P) })) };
}

/**
 * A label's backing: a strip of tape, its corners rounded, its edges a little uneven, centred on
 * 0,0 (w × h px). As libass drawing commands (\p4).
 */
export function tape(w: number, h: number, r: () => number): string {
  const a = w / 2;
  const b = h / 2;
  const rc = Math.min(b * 0.5, a * 0.5);
  const un = Math.min(2.2, h * 0.035); // the edges' unevenness (px)
  const ph = r() * 6.28;
  const lean = (r() - 0.5) * h * 0.05; // one end a touch taller than the other
  const pts: P[] = [];
  const arc = (ox: number, oy: number, a0: number) => {
    for (let k = 0; k <= 6; k++) {
      const t = a0 + (Math.PI / 2) * (k / 6);
      pts.push([ox + Math.cos(t) * rc, oy + Math.sin(t) * rc]);
    }
  };
  const edge = (p0: P, p1: P, n: number) => {
    const L = len(p0, p1) || 1;
    const nx = -(p1[1] - p0[1]) / L;
    const ny = (p1[0] - p0[0]) / L;
    for (let k = 1; k < n; k++) {
      const t = k / n;
      const d = un * Math.sin(Math.PI * t) * (0.6 * Math.sin(t * 5.1 + ph + p0[0] * 0.01) + 0.4 * Math.sin(t * 11.3 + ph * 1.7 + p0[1] * 0.01));
      pts.push([p0[0] + (p1[0] - p0[0]) * t + nx * d, p0[1] + (p1[1] - p0[1]) * t + ny * d]);
    }
  };
  const tl = -b - lean;
  const tr = -b + lean;
  const bl = b + lean * 0.6;
  const br = b - lean * 0.6;
  arc(-a + rc, tl + rc, Math.PI);
  edge([-a + rc, tl], [a - rc, tr], 10);
  arc(a - rc, tr + rc, -Math.PI / 2);
  edge([a, tr + rc], [a, br - rc], 4);
  arc(a - rc, br - rc, 0);
  edge([a - rc, br], [-a + rc, bl], 10);
  arc(-a + rc, bl - rc, Math.PI / 2);
  edge([-a, bl - rc], [-a, tl + rc], 4);
  const q = (v: number) => Math.round(v * 8);
  // (from 0,0 down and right: libass centres a drawing by its extent from its origin)
  const ox = -Math.min(...pts.map((p) => p[0]));
  const oy = -Math.min(...pts.map((p) => p[1]));
  return `m ${q(pts[0][0] + ox)} ${q(pts[0][1] + oy)} l ${pts.slice(1).map((p) => `${q(p[0] + ox)} ${q(p[1] + oy)}`).join(" ")}`;
}

/** The short stroke that ties a label to its mark: from a to b, bowed a little, thinning as it goes. */
export function tieMark(a: P, b: P, width: number, r: () => number): Mark {
  return { strokes: [{ pts: handLine(a, b, r, 0.12, 12), width, taperIn: 0.15, taperOut: 0.35, belly: 0.05, phase: r() }], draw: [[0, 1]] };
}

/** A highlighter swiped over a box: two overlapping passes (out and back), a chisel's slanted ends, edges a little ragged, rising a touch. */
export function highlightMark(x: number, y: number, w: number, h: number, r: () => number): Mark {
  const cy = y + h / 2;
  const rise = (0.006 + r() * 0.012) * w; // a hand drifts up as it goes right
  const j = () => (r() - 0.5) * h * 0.06;
  const p1a: P = [x - h * 0.22, cy - h * 0.1 + rise / 2 + j()];
  const p1b: P = [x + w + h * 0.18, cy - h * 0.12 - rise / 2 + j()];
  const p2a: P = [x + w + h * 0.06 + j(), cy + h * 0.15 - rise / 2 + j()];
  const p2b: P = [x - h * 0.12 + j(), cy + h * 0.17 + rise / 2 + j()];
  const pass = (a: P, b: P, width: number): Stroke => ({ pts: handLine(a, b, r, 0.006, 40), width, taperIn: 0, taperOut: 0, pressure: 0.05, belly: 0.04, phase: r(), flat: true, skew: 0.45, rough: 0.035 });
  return { strokes: [pass(p1a, p1b, h * 0.82), pass(p2a, p2b, h * 0.64)], draw: [[0, 0.6], [0.52, 1]], passes: true };
}

/**
 * An arrow from tail to tip: a shaft that arcs in (bowing up, or out to the side when it runs
 * steeply), stopping a few pixels short of what it points at, then a two-stroke head (its wings a
 * little different in angle and length, the way a hand draws them) that lands last with an overshoot.
 */
export function arrowMark(tail: P, target: P, width: number, r: () => number): Mark {
  const L0 = len(tail, target) || 1;
  const ux = (target[0] - tail[0]) / L0;
  const uy = (target[1] - tail[1]) / L0;
  const short = Math.min(L0 * 0.08, width * 1.2);
  const tip: P = [target[0] - ux * short, target[1] - uy * short];
  const L = len(tail, tip) || 1;
  // the left-hand normal; bow so the middle rises (a steep one bows to either side)
  const nx = -uy;
  const ny = ux;
  const sign = Math.abs(uy) < 0.8 ? (ny < 0 ? 1 : -1) : (r() < 0.5 ? 1 : -1);
  const bend = sign * (0.13 + r() * 0.06) * L;
  const ctl: P = [(tail[0] + tip[0]) / 2 + nx * bend, (tail[1] + tip[1]) / 2 + ny * bend];
  const shaft: P[] = [];
  const ph = r() * 6.28;
  for (let i = 0; i <= 60; i++) {
    const t = i / 60;
    const q = bez2(tail, ctl, tip, t);
    const wob = Math.sin(t * Math.PI) * Math.sin(t * 7.3 + ph) * L * 0.004;
    shaft.push([q[0] + nx * wob, q[1] + ny * wob]);
  }
  // the head points along the shaft's last stretch
  const ang = Math.atan2(tip[1] - ctl[1], tip[0] - ctl[0]);
  const hl = Math.max(width * 3.5, Math.min(L * 0.3, width * 5.5));
  const wing = (side: number, spread: number, k: number) => {
    const a = ang + Math.PI + side * spread;
    const far: P = [tip[0] + Math.cos(a) * hl * k, tip[1] + Math.sin(a) * hl * k];
    return handLine(tip, far, r, 0.07, 14);
  };
  const first = r() < 0.5 ? 1 : -1;
  return {
    strokes: [
      { pts: shaft, width, taperIn: 0.3, taperOut: 0.03, belly: 0.1, phase: r() },
      { pts: wing(first, 0.46 + r() * 0.05, 1), width: width * 0.95, taperIn: 0.02, taperOut: 0.45, phase: r() },
      { pts: wing(-first, 0.58 + r() * 0.06, 0.82 + r() * 0.06), width: width * 0.9, taperIn: 0.02, taperOut: 0.5, phase: r() },
    ],
    draw: [[0, 0.62], [0.6, 0.86], [0.72, 1]],
  };
}

/** A tick beside or over a box. */
export function checkMark(x: number, y: number, w: number, h: number, width: number, r: () => number): Mark {
  const s = Math.min(w, h);
  const ox = x + w / 2 - s / 2;
  const oy = y + h / 2 - s / 2;
  const a: P = [ox + s * 0.08, oy + s * 0.55];
  const b: P = [ox + s * 0.38, oy + s * 0.88];
  const c: P = [ox + s * 0.95, oy + s * 0.08];
  const pts = [...handLine(a, b, r, 0.03, 14), ...handLine(b, c, r, 0.04, 30).slice(1)];
  return { strokes: [{ pts, width: width * 1.1, taperIn: 0.1, taperOut: 0.35, phase: r() }], draw: [[0, 1]] };
}

/** A cross over a box: two strokes, one after the other. */
export function crossMark(x: number, y: number, w: number, h: number, width: number, r: () => number): Mark {
  const m = width;
  return {
    strokes: [
      { pts: handLine([x + m, y + m], [x + w - m, y + h - m], r, 0.04, 30), width: width * 1.1, taperIn: 0.1, taperOut: 0.3, phase: r() },
      { pts: handLine([x + w - m, y + m * 1.5], [x + m * 1.2, y + h - m], r, 0.04, 30), width: width * 1.1, taperIn: 0.1, taperOut: 0.3, phase: r() },
    ],
    draw: [[0, 0.5], [0.52, 1]],
  };
}

/** A bracket along a box's left edge (or right: side 1), grouping lines. */
export function bracketMark(x: number, y: number, w: number, h: number, width: number, r: () => number, side: 1 | -1 = -1): Mark {
  const gap = width * 2.5;
  const bx = side < 0 ? x - gap : x + w + gap;
  const hook = Math.min(w * 0.12, h * 0.15, width * 6) * -side;
  const pts: P[] = [
    ...handLine([bx - hook, y], [bx, y + width * 0.5], r, 0.05, 6),
    ...handLine([bx, y + width * 0.5], [bx, y + h - width * 0.5], r, 0.012, 40).slice(1),
    ...handLine([bx, y + h - width * 0.5], [bx - hook, y + h], r, 0.05, 6).slice(1),
  ];
  return { strokes: [{ pts, width, taperIn: 0.05, taperOut: 0.08, phase: r() }], draw: [[0, 1]] };
}

/** Ease-out (cubic): a pen that starts quick and slows as it lands. */
export const easeOut = (x: number) => 1 - Math.pow(1 - Math.max(0, Math.min(1, x)), 3);
/** The pen's own ease: off from rest (no jerk on the first frame), quickest a third of the way, slowing as it lands. */
export const penEase = (x: number) => 1 - Math.pow(1 - Math.pow(Math.max(0, Math.min(1, x)), 1.6), 3);
/** Ease-out with a small overshoot (an arrowhead landing). */
export const easeOutBack = (x: number) => {
  const c1 = 1.70158; // (about 10% past, then back)
  const c3 = c1 + 1;
  const t = Math.max(0, Math.min(1, x));
  return 1 + c3 * Math.pow(t - 1, 3) + c1 * Math.pow(t - 1, 2);
};

/** The drawing of each stroke of a mark at progress f (0..1 of its draw-on), each as far as its share. */
export function markParts(m: Mark, f: number, grow = 0, headBack = false): string[] {
  return m.strokes.map((s, i) => {
    const [a, b] = m.draw[i];
    const x = (f - a) / Math.max(1e-6, b - a);
    if (x <= 0) return "";
    // an arrow's head strokes grow out from the tip with an overshoot
    if (headBack && i > 0) {
      const g = easeOutBack(x);
      const tip = s.pts[0];
      const pts = s.pts.map((p) => [tip[0] + (p[0] - tip[0]) * g, tip[1] + (p[1] - tip[1]) * g] as P);
      return ribbon({ ...s, pts }, 1, grow);
    }
    return ribbon(s, penEase(x), grow);
  });
}

/** The drawing of a mark at progress f, all its strokes as one shape. */
export function markAt(m: Mark, f: number, grow = 0, headBack = false): string {
  return markParts(m, f, grow, headBack).filter(Boolean).join(" ");
}
