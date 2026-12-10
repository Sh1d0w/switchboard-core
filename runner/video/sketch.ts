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

export type Stroke = { pts: P[]; width: number; taperIn?: number; taperOut?: number; pressure?: number; phase?: number; flat?: boolean };

const len = (a: P, b: P) => Math.hypot(b[0] - a[0], b[1] - a[1]);

/** Cumulative lengths along a polyline. */
function cumul(pts: P[]): number[] {
  const c = [0];
  for (let i = 1; i < pts.length; i++) c.push(c[i - 1] + len(pts[i - 1], pts[i]));
  return c;
}

/** The width of a stroke at u (0..1 along it): tapered at its ends, swelling with the pen's pressure. */
function widthAt(s: Stroke, u: number): number {
  const tin = s.taperIn ?? 0.12;
  const tout = s.taperOut ?? 0.2;
  const a = tin > 0 ? 0.45 + 0.55 * Math.min(1, u / tin) : 1;
  const b = tout > 0 ? 0.3 + 0.7 * Math.min(1, (1 - u) / tout) : 1;
  const ph = s.phase ?? 0;
  const pr = 1 + (s.pressure ?? 0.14) * (0.6 * Math.sin(2 * Math.PI * (u * 1.3 + ph)) + 0.4 * Math.sin(2 * Math.PI * (u * 3.1 + ph * 1.7)));
  return s.width * a * b * pr;
}

/** The outline of the first f (0..1) of a stroke, as libass drawing commands (in 1/8 px: \p4). */
export function ribbon(s: Stroke, f = 1, grow = 0): string {
  const pts = s.pts;
  if (pts.length < 2 || f <= 0) return "";
  const c = cumul(pts);
  const L = c[c.length - 1];
  const upto = Math.max(1e-3, Math.min(1, f)) * L;
  const cen: P[] = [];
  const us: number[] = [];
  for (let i = 0; i < pts.length; i++) {
    if (c[i] <= upto) {
      cen.push(pts[i]);
      us.push(c[i] / L);
    } else {
      const k = (upto - c[i - 1]) / Math.max(1e-9, c[i] - c[i - 1]);
      cen.push([pts[i - 1][0] + (pts[i][0] - pts[i - 1][0]) * k, pts[i - 1][1] + (pts[i][1] - pts[i - 1][1]) * k]);
      us.push(upto / L);
      break;
    }
  }
  if (cen.length < 2) return "";
  const left: P[] = [];
  const right: P[] = [];
  const ws: number[] = [];
  for (let i = 0; i < cen.length; i++) {
    const p0 = cen[Math.max(0, i - 1)];
    const p1 = cen[Math.min(cen.length - 1, i + 1)];
    let tx = p1[0] - p0[0];
    let ty = p1[1] - p0[1];
    const tl = Math.hypot(tx, ty) || 1;
    tx /= tl;
    ty /= tl;
    const w = (widthAt(s, us[i]) + grow) / 2;
    ws.push(w);
    left.push([cen[i][0] - ty * w, cen[i][1] + tx * w]);
    right.push([cen[i][0] + ty * w, cen[i][1] - tx * w]);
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
  const n = cen.length - 1;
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

export type Mark = { strokes: Stroke[]; draw: number[][] }; // draw[i]: the share of the draw-on time stroke i takes [from, to]

/** An open, overshooting loop around a box (x, y, w, h in pixels). */
export function circleMark(x: number, y: number, w: number, h: number, width: number, r: () => number): Mark {
  const cx = x + w / 2;
  const cy = y + h / 2;
  const rx = (w / 2) * 1.2 + width;
  const ry = (h / 2) * 1.25 + width;
  const tilt = ((r() - 0.5) * 14 * Math.PI) / 180;
  const start = -Math.PI * (0.55 + r() * 0.15);
  const sweep = Math.PI * 2 * (1.13 + r() * 0.07);
  const ph = r() * 6.28;
  const pts: P[] = [];
  const N = 120;
  for (let i = 0; i <= N; i++) {
    const t = i / N;
    const th = start + sweep * t;
    // a loop that grows a little as it goes round, so its end passes outside its start
    const k = 1 - 0.06 + 0.13 * t + 0.03 * Math.sin(2 * th + ph) + 0.012 * Math.sin(5 * th + ph * 2);
    const ex = Math.cos(th) * rx * k;
    const ey = Math.sin(th) * ry * k;
    pts.push([cx + ex * Math.cos(tilt) - ey * Math.sin(tilt), cy + ex * Math.sin(tilt) + ey * Math.cos(tilt)]);
  }
  return { strokes: [{ pts, width, taperIn: 0.06, taperOut: 0.14, phase: r() }], draw: [[0, 1]] };
}

/** A box drawn in one stroke, its corners a little rounded, its end running past its start. */
export function boxMark(x: number, y: number, w: number, h: number, width: number, r: () => number): Mark {
  const pad = width * 1.6;
  const j = () => (r() - 0.5) * width * 1.4;
  const c: P[] = [
    [x - pad + j(), y - pad + j()], [x + w + pad + j(), y - pad + j()], [x + w + pad + j(), y + h + pad + j()], [x - pad + j(), y + h + pad + j()],
  ];
  const pts: P[] = [];
  for (let i = 0; i < 4; i++) pts.push(...handLine(c[i], c[(i + 1) % 4], r, 0.02, 30).slice(i ? 1 : 0));
  // past the start along the top
  const over = handLine(c[0], [c[0][0] + (c[1][0] - c[0][0]) * 0.14, c[0][1] + (c[1][1] - c[0][1]) * 0.14 - width * 0.8], r, 0.02, 8);
  pts.push(...over.slice(1));
  return { strokes: [{ pts, width: width * 0.9, taperIn: 0.03, taperOut: 0.05, phase: r() }], draw: [[0, 1]] };
}

/** An underline under a box: a quick stroke, rising a touch at its end. */
export function underlineMark(x: number, y: number, w: number, h: number, width: number, r: () => number): Mark {
  const y0 = y + h + width * 1.4;
  const a: P = [x - w * 0.03, y0 + (r() - 0.5) * width];
  const b: P = [x + w * 1.04, y0 - w * 0.025 - r() * width];
  return { strokes: [{ pts: handLine(a, b, r, 0.025, 40), width, taperIn: 0.08, taperOut: 0.3, phase: r() }], draw: [[0, 1]] };
}

/** A marker swipe over a box (translucent, its ends a little ragged). */
export function highlightMark(x: number, y: number, w: number, h: number, r: () => number): Mark {
  const cy = y + h / 2;
  const slope = (r() - 0.5) * 0.02 * w;
  const a: P = [x - h * 0.2, cy + slope / 2];
  const b: P = [x + w + h * 0.15, cy - slope / 2];
  return { strokes: [{ pts: handLine(a, b, r, 0.006, 30), width: h * 1.08, taperIn: 0.015, taperOut: 0.02, pressure: 0.05, phase: r(), flat: true }], draw: [[0, 1]] };
}

/** An arrow from tail to tip: a curved shaft, then its head's two strokes landing last. */
export function arrowMark(tail: P, tip: P, width: number, r: () => number): Mark {
  const L = len(tail, tip);
  const nx = -(tip[1] - tail[1]) / (L || 1);
  const ny = (tip[0] - tail[0]) / (L || 1);
  const bend = (r() < 0.5 ? -1 : 1) * (0.12 + r() * 0.08) * L;
  const mid: P = [(tail[0] + tip[0]) / 2 + nx * bend, (tail[1] + tip[1]) / 2 + ny * bend];
  // the shaft stops just short of the tip (the head's strokes meet there)
  const end = bez2(tail, mid, tip, 0.985);
  const shaft: P[] = [];
  for (let i = 0; i <= 50; i++) shaft.push(bez2(tail, mid, end, i / 50));
  const tx = tip[0] - bez2(tail, mid, tip, 0.9)[0];
  const ty = tip[1] - bez2(tail, mid, tip, 0.9)[1];
  const ang = Math.atan2(ty, tx);
  const hl = Math.max(width * 4.5, Math.min(L * 0.3, width * 6.5));
  const wing = (s: number) => {
    const a = ang + Math.PI + s * (0.5 + r() * 0.08);
    const far: P = [tip[0] + Math.cos(a) * hl, tip[1] + Math.sin(a) * hl];
    return handLine(tip, far, r, 0.05, 12);
  };
  return {
    strokes: [
      { pts: shaft, width, taperIn: 0.25, taperOut: 0.04, phase: r() },
      { pts: wing(1), width: width * 0.95, taperIn: 0.04, taperOut: 0.5, phase: r() },
      { pts: wing(-1), width: width * 0.95, taperIn: 0.04, taperOut: 0.5, phase: r() },
    ],
    draw: [[0, 0.7], [0.68, 1], [0.74, 1]],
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
/** Ease-out with a small overshoot (an arrowhead landing). */
export const easeOutBack = (x: number) => {
  const c1 = 1.70158 * 0.6;
  const c3 = c1 + 1;
  const t = Math.max(0, Math.min(1, x));
  return 1 + c3 * Math.pow(t - 1, 3) + c1 * Math.pow(t - 1, 2);
};

/** The drawing of a mark at progress f (0..1 of its draw-on), each stroke as far as its share. */
export function markAt(m: Mark, f: number, grow = 0, headBack = false): string {
  const parts: string[] = [];
  m.strokes.forEach((s, i) => {
    const [a, b] = m.draw[i];
    const x = (f - a) / Math.max(1e-6, b - a);
    if (x <= 0) return;
    // an arrow's head strokes grow out from the tip with a small overshoot
    if (headBack && i > 0) {
      const g = easeOutBack(x);
      const tip = s.pts[0];
      const pts = s.pts.map((p) => [tip[0] + (p[0] - tip[0]) * g, tip[1] + (p[1] - tip[1]) * g] as P);
      parts.push(ribbon({ ...s, pts }, 1, grow));
    } else parts.push(ribbon(s, easeOut(x), grow));
  });
  return parts.filter(Boolean).join(" ");
}
