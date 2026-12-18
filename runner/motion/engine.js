// Switchboard motion: a video as a pure function of time. A composition (video.js) describes
// scenes, a theme and the music; build() turns it into a page that seek(t) sets to any moment,
// so every frame is rendered exactly, whatever the machine's speed. Nothing animates on its own:
// CSS animations in custom scenes are paused and set to the frame's time too.
//
// Times are music times: "bar 6", "beat 12", "drop", "section 3", "end", seconds, sums like
// "drop - 1 beat", and "+2 beats" (after the scene's start). The music's analysis (audio.ts)
// says where the beats are; without music, a 120 BPM grid stands in.

// ---------------------------------------------------------------- small math

const clamp = (v, a = 0, b = 1) => Math.min(b, Math.max(a, v));
const lerp = (a, b, q) => a + (b - a) * q;
const E = {
  linear: (q) => q,
  in: (q) => q * q * q,
  out: (q) => 1 - Math.pow(1 - q, 3),
  inOut: (q) => (q < 0.5 ? 4 * q * q * q : 1 - Math.pow(-2 * q + 2, 3) / 2),
  outExpo: (q) => (q >= 1 ? 1 : 1 - Math.pow(2, -10 * q)),
  inExpo: (q) => (q <= 0 ? 0 : Math.pow(2, 10 * q - 10)),
  back: (q) => {
    const c = 1.70158;
    return 1 + (c + 1) * Math.pow(q - 1, 3) + c * Math.pow(q - 1, 2);
  },
  elastic: (q) => (q <= 0 ? 0 : q >= 1 ? 1 : Math.pow(2, -10 * q) * Math.sin((q * 10 - 0.75) * ((2 * Math.PI) / 3)) + 1),
};
export const ease = E;

function rng(seed) {
  let a = typeof seed === "string" ? [...seed].reduce((h, c) => (Math.imul(h ^ c.charCodeAt(0), 2654435761) >>> 0), 7) : seed >>> 0;
  return () => {
    a = (a + 0x6d2b79f5) >>> 0;
    let t = a;
    t = Math.imul(t ^ (t >>> 15), t | 1);
    t ^= t + Math.imul(t ^ (t >>> 7), t | 61);
    return ((t ^ (t >>> 14)) >>> 0) / 4294967296;
  };
}

function h(tag, cls, parent, text) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  // (text that's read, not a style sheet's)
  if (text != null) tag === "style" ? (e.textContent = text) : fill(e, String(text));
  if (parent) parent.append(e);
  return e;
}
// An emoji asked for with U+FE0F (⚠️ ✔️ ☁️) or a keycap (1️⃣ #️⃣): its base is a text symbol that
// the text faces have (Inter's ⚠, DejaVu's ☁), so the whole sequence is set in the emoji face.
const EMOJI_SEQ = /(?:\P{M}\uFE0F\u20E3?|[#*0-9]\u20E3)(?:\u200D\P{M}\uFE0F?)*/gu;
// (set once the faces are loaded: whether the emoji face is there; an image without it shows the
// sequence in the text's own face, not the browser's default at another weight)
let emojiFace = false;
function fill(e, text) {
  if (!emojiFace || (!text.includes("\uFE0F") && !text.includes("\u20E3"))) {
    e.textContent = text;
    return;
  }
  let at = 0;
  for (const m of text.matchAll(EMOJI_SEQ)) {
    if (m.index > at) e.append(document.createTextNode(text.slice(at, m.index)));
    const x = document.createElement("span");
    x.className = "emo";
    x.textContent = m[0];
    e.append(x);
    at = m.index + m[0].length;
  }
  if (at < text.length) e.append(document.createTextNode(text.slice(at)));
}
// (the accent markup's stars, not a keycap's *️⃣)
const unstar = (s) => String(s).replace(/\*(?![\uFE0F\u20E3])/g, "");
// (one character as the reader sees it: an emoji sequence, a letter and its accent)
let segmenter;
const graphemes = (w) => [...(segmenter ??= new Intl.Segmenter(undefined, { granularity: "grapheme" })).segment(w)].map((x) => x.segment);
const svgNS = "http://www.w3.org/2000/svg";
function s(tag, attrs, parent) {
  const e = document.createElementNS(svgNS, tag);
  for (const k in attrs) e.setAttribute(k, attrs[k]);
  if (parent) parent.append(e);
  return e;
}

// ---------------------------------------------------------------- themes

// Font stacks: colour emoji first (an alias of Noto Color Emoji for the emoji code points only, so
// ⚡ ✅ ⭐ aren't taken by a text face's black-and-white glyph while ✓ → • — stay text), then the
// face, then a face of its kind for the scripts it lacks (Cyrillic, Greek), then the URW and DejaVu
// faces every image has (a project image on an older base renders with those), then the generic.
const EMOJI = '"SB Emoji"';
const TAIL = '"Nimbus Sans", "Liberation Sans", "DejaVu Sans", "Noto Color Emoji", sans-serif';
const SANS = `${EMOJI}, ${TAIL}`; // Helvetica (Nimbus Sans)
// (Chromium doesn't find Nimbus Sans Narrow by its family name: it's aliased by its face's name in CSS)
const NARROW_TAIL = '"SB Narrow", "Nimbus Sans", "DejaVu Sans Condensed", "Noto Color Emoji", sans-serif';
const INTER = `${EMOJI}, "Inter", ${TAIL}`;
const INTER_DISPLAY = `${EMOJI}, "Inter Display", "Inter", ${TAIL}`;
// (condensed capitals, no lower case; Greek from Open Sans Condensed)
const BEBAS = `${EMOJI}, "Bebas Neue", "Open Sans Condensed", ${NARROW_TAIL}`;
// (no Cyrillic or Greek: Montserrat's geometric capitals for Cyrillic, Inter for Greek)
const SPARTAN = `${EMOJI}, "League Spartan", "Montserrat", "Inter", ${TAIL}`;
// (no Greek: Manrope's)
const MONTSERRAT = `${EMOJI}, "Montserrat", "Manrope", ${TAIL}`;
// (sunset's capitals: Nimbus Sans Narrow where Montserrat isn't installed, as it was before it)
const MONTSERRAT_CAPS = `${EMOJI}, "Montserrat", "Manrope", ${NARROW_TAIL}`;
const MANROPE = `${EMOJI}, "Manrope", ${TAIL}`;
// (no Cyrillic or Greek: Manrope's)
const SORA = `${EMOJI}, "Sora", "Manrope", ${TAIL}`;
const LATO = `${EMOJI}, "Lato", ${TAIL}`;
const GOTHIC = `"URW Gothic", ${TAIL}`;
const COMFORTAA = `${EMOJI}, "Comfortaa", ${GOTHIC}`;
const SERIF = `${EMOJI}, "P052", "C059", "DejaVu Serif", "Noto Color Emoji", serif`;
const MONO = `${EMOJI}, "JetBrains Mono", "DejaVu Sans Mono", "Liberation Mono", "Noto Color Emoji", monospace`;

// display: the big type's face (weight, tracking, upper: all capitals); font: everything else's
export const THEMES = {
  neon: { bg: "#07060d", bg2: "#1a0b2e", fg: "#f7f4ff", muted: "#a79fc4", accent: "#ff2e88", accent2: "#22d3ee", accent3: "#facc15", display: BEBAS, font: INTER, upper: true, tracking: "0em", weight: 700, background: "mesh" },
  sunset: { bg: "#1b0a24", bg2: "#5b1a3a", fg: "#fff7ed", muted: "#f5c9a9", accent: "#ff7a3d", accent2: "#ffd166", accent3: "#ef476f", display: MONTSERRAT_CAPS, font: MONTSERRAT, upper: true, tracking: "-0.02em", weight: 800, background: "gradient" },
  retro: { bg: "#0d0221", bg2: "#2a0a4a", fg: "#fdf4ff", muted: "#c4b5fd", accent: "#ff3cac", accent2: "#00f0ff", accent3: "#ffe14d", display: BEBAS, font: INTER, upper: true, tracking: "0.04em", weight: 700, background: "grid" },
  mono: { bg: "#0a0a0a", bg2: "#1c1c1c", fg: "#fafafa", muted: "#8a8a8a", accent: "#ff3b30", accent2: "#fafafa", accent3: "#ff3b30", display: INTER_DISPLAY, font: INTER, upper: false, tracking: "-0.04em", weight: 700, background: "solid" },
  swiss: { bg: "#f2f0eb", bg2: "#e4e0d6", fg: "#111111", muted: "#6b6b6b", accent: "#e3262f", accent2: "#111111", accent3: "#1f4bd8", display: SANS, font: SANS, upper: false, tracking: "-0.045em", weight: 700, background: "solid" },
  editorial: { bg: "#f4efe6", bg2: "#e9dfcf", fg: "#1a1714", muted: "#7a6f63", accent: "#c8461b", accent2: "#1f3a5f", accent3: "#d4a017", display: SERIF, font: LATO, upper: false, tracking: "-0.02em", weight: 400, italicDisplay: true, background: "solid" },
  pastel: { bg: "#fdf2f8", bg2: "#ede9fe", fg: "#1e1b4b", muted: "#6b6894", accent: "#8b5cf6", accent2: "#ec4899", accent3: "#14b8a6", display: COMFORTAA, font: MANROPE, upper: false, tracking: "-0.02em", weight: 700, background: "mesh" },
  ocean: { bg: "#021526", bg2: "#03346e", fg: "#e0f2fe", muted: "#7fa7c9", accent: "#38bdf8", accent2: "#a3e635", accent3: "#f472b6", display: MANROPE, font: MANROPE, upper: false, tracking: "-0.03em", weight: 800, background: "mesh" },
  clean: { bg: "#ffffff", bg2: "#f1f5f9", fg: "#0f172a", muted: "#64748b", accent: "#2563eb", accent2: "#10b981", accent3: "#f59e0b", display: INTER_DISPLAY, font: INTER, upper: false, tracking: "-0.03em", weight: 700, background: "solid" },
  midnight: { bg: "#0b1020", bg2: "#151c36", fg: "#e8ecff", muted: "#8b93b8", accent: "#7c9cff", accent2: "#5eead4", accent3: "#fbbf24", display: SORA, font: INTER, upper: false, tracking: "-0.03em", weight: 700, background: "aurora" },
  poster: { bg: "#ffd60a", bg2: "#f5c400", fg: "#111111", muted: "#5c4d00", accent: "#e5383b", accent2: "#111111", accent3: "#1d4ed8", display: SPARTAN, font: INTER, upper: true, tracking: "-0.01em", weight: 800, background: "solid", card: "rgba(0,0,0,.06)" },
  terminal: { bg: "#0a0f0b", bg2: "#122016", fg: "#dcffe4", muted: "#7c9a84", accent: "#3dff7a", accent2: "#ffd166", accent3: "#5ad1ff", display: MONO, font: MONO, upper: false, tracking: "-0.03em", weight: 800, background: "dots" },
};

// A theme of the composition's own: what it doesn't give comes from its own colours, not the
// base's (a base's second background or muted grey with someone else's colours shows as a seam)
function ownTheme(t) {
  const base = THEMES[t.base ?? "neon"];
  if (!base) return null;
  const out = { ...base, ...t };
  // (a composition's own faces keep emoji in colour: the emoji alias goes in front of them)
  for (const k of ["display", "font", "mono"]) if (typeof t[k] === "string" && !t[k].includes(EMOJI)) out[k] = `${EMOJI}, ${t[k]}`;
  const bg = out.bg;
  const fg = out.fg;
  if (t.bg != null && t.bg2 == null) out.bg2 = mix(bg, out.accent, 0.14);
  if ((t.bg != null || t.fg != null) && t.muted == null) out.muted = mix(fg, bg, 0.45);
  if (t.accent != null && t.accent3 == null) out.accent3 = mix(out.accent, "#ffffff", 0.25);
  if (t.accent != null && t.accent2 == null) out.accent2 = fg;
  return out;
}

// a, b mixed (t of b); colours as #rgb or #rrggbb, else CSS's color-mix
function mix(a, b, t) {
  const hx = (c) => {
    const m = /^#([0-9a-f]{3}|[0-9a-f]{6})$/i.exec(String(c).trim());
    if (!m) return null;
    const v = m[1].length === 3 ? m[1].replace(/./g, "$&$&") : m[1];
    return [0, 2, 4].map((i) => parseInt(v.slice(i, i + 2), 16));
  };
  const x = hx(a);
  const y = hx(b);
  if (!x || !y) return `color-mix(in srgb, ${a} ${Math.round((1 - t) * 100)}%, ${b})`;
  return "#" + x.map((v, i) => Math.round(v + (y[i] - v) * t).toString(16).padStart(2, "0")).join("");
}

// ---------------------------------------------------------------- music and time

const SIZES = { vertical: [1080, 1920], wide: [1920, 1080], square: [1080, 1080], portrait: [1080, 1350], story: [1080, 1920], landscape: [1920, 1080] };

export function frameSize(size) {
  if (Array.isArray(size)) return size.map(Number);
  if (typeof size === "string") {
    if (SIZES[size]) return SIZES[size];
    const m = size.match(/^(\d+)\s*[x×]\s*(\d+)$/);
    if (m) return [Number(m[1]), Number(m[2])];
  }
  return SIZES.wide;
}

/** The music's grid: beats, bars and marks, extended past the analysis's ends at its tempo. */
export function musicGrid(music, duration) {
  const bi = music?.beatInterval > 0 ? music.beatInterval : 0.5;
  const beats = music?.beats?.length ? music.beats.slice() : [];
  if (!beats.length) for (let t = 0; t < duration + 1; t += bi) beats.push(+t.toFixed(3));
  let downs = music?.downbeats?.length ? music.downbeats.slice() : beats.filter((_, i) => i % 4 === 0);
  const beatAt = (n) => {
    // 1-based, fractional; before the first or after the last: at the tempo
    const i = n - 1;
    if (i < 0) return beats[0] + i * bi;
    if (i >= beats.length - 1) return beats[beats.length - 1] + (i - (beats.length - 1)) * bi;
    const k = Math.floor(i);
    return lerp(beats[k], beats[k + 1], i - k);
  };
  const barAt = (n) => {
    const i = n - 1;
    const bar = bi * 4;
    if (i < 0) return downs[0] + i * bar;
    if (i >= downs.length - 1) return downs[downs.length - 1] + (i - (downs.length - 1)) * bar;
    const k = Math.floor(i);
    return lerp(downs[k], downs[k + 1], i - k);
  };
  return { bi, beats, downs, beatAt, barAt, drops: music?.drops ?? [], sections: music?.sections ?? [], onsets: music?.onsets ?? [] };
}

/**
 * A time from an expression: 12.5, "12.5s", "bar 6", "beat 12", "drop", "drop 2", "section 3",
 * "start", "end", and sums of them with durations: "drop - 1 beat", "bar 4 + 2 beats", "1.5 bars".
 * "+…" is after `rel` (a scene's start).
 */
export function timeOf(x, g, duration, rel = 0) {
  if (x == null || x === "") return undefined;
  if (typeof x === "number") return x;
  let str = String(x).trim().toLowerCase();
  let base = 0;
  if (/^\+/.test(str)) {
    base = rel;
    str = str.slice(1);
  }
  const tokens = str.replace(/([+-])/g, " $1 ").split(/\s+/).filter(Boolean);
  let total = 0;
  let sign = 1;
  let i = 0;
  const num = (w) => (w != null && /^-?\d*\.?\d+$/.test(w) ? Number(w) : NaN);
  const unit = (n, w) => {
    if (/^(beats?|b)$/.test(w)) return n * g.bi;
    if (/^(bars?)$/.test(w)) return n * g.bi * 4;
    if (/^(ms)$/.test(w)) return n / 1000;
    if (/^(s|sec|secs|seconds?)$/.test(w)) return n;
    return NaN;
  };
  while (i < tokens.length) {
    const w = tokens[i];
    if (w === "+") {
      sign = 1;
      i++;
      continue;
    }
    if (w === "-") {
      sign = -1;
      i++;
      continue;
    }
    let v = NaN;
    const m = w.match(/^(\d*\.?\d+)(s|ms|b)$/);
    if (m) {
      v = unit(Number(m[1]), m[2]);
      i++;
    } else if (!isNaN(num(w))) {
      const n = num(w);
      const u = tokens[i + 1];
      if (u && !isNaN(unit(n, u))) {
        v = unit(n, u);
        i += 2;
      } else {
        v = n;
        i++;
      }
    } else {
      const n = num(tokens[i + 1]);
      const has = !isNaN(n);
      if (w === "start") v = 0;
      else if (w === "end") v = duration;
      else if (w === "bar" && has) v = g.barAt(n);
      else if (w === "beat" && has) v = g.beatAt(n);
      else if (w === "drop") v = g.drops[(has ? n : 1) - 1] ?? g.drops[g.drops.length - 1] ?? g.barAt(5);
      else if (w === "section" && has) v = g.sections[n - 1]?.start ?? (n <= 1 ? 0 : duration);
      else throw new Error(`can't read the time "${x}": "${w}" isn't a time (use seconds, "bar N", "beat N", "drop", "section N", "start", "end", "N beats", "N bars")`);
      i += has && w !== "start" && w !== "end" ? 2 : 1;
    }
    if (isNaN(v)) throw new Error(`can't read the time "${x}"`);
    total += sign * v;
    sign = 1;
  }
  return base + total;
}

/** The times of `every` ("beat", "2 beats", "half beat", "bar", "onset", "downbeat", seconds) in [a, b). */
export function everyTimes(every, a, b, g) {
  const out = [];
  const e = String(every ?? "beat").trim().toLowerCase();
  if (e === "onset" || e === "onsets" || e === "hit" || e === "hits") {
    for (const o of g.onsets) if (o.t >= a - 0.02 && o.t < b && o.strength > 0.3 && (!out.length || o.t - out[out.length - 1] > g.bi * 0.4)) out.push(o.t);
    return out;
  }
  if (e === "bar" || e === "bars" || e === "downbeat" || e === "downbeats") {
    for (const d of g.downs) if (d >= a - 0.02 && d < b) out.push(d);
    if (!out.length || g.downs[g.downs.length - 1] < b) for (let t = (out[out.length - 1] ?? a) + (out.length ? g.bi * 4 : 0); t < b; t += g.bi * 4) out.push(t);
    return dedupe(out);
  }
  let step = 0;
  const m = e.match(/^(half|quarter|double|\d*\.?\d+)?\s*(beats?|bars?|s|sec|seconds?)?$/);
  if (m) {
    const n = m[1] === "half" ? 0.5 : m[1] === "quarter" ? 0.25 : m[1] === "double" ? 2 : m[1] ? Number(m[1]) : 1;
    // (nothing every 0 beats: it would be forever)
    if (!(n >= 0.05)) throw new Error(`every: "${every}" is too short (at least 0.05: "half beat", "2 beats", "bar", 0.5)`);
    const u = m[2] ?? "beat";
    if (/^beat/.test(u)) {
      // on the beat grid itself (not a fixed step: the tempo may drift)
      const stride = n;
      const first = g.beats.findIndex((t) => t >= a - 0.02);
      if (first >= 0) {
        for (let k = first; k < g.beats.length; k += 1) {
          const rel = (k - first) / stride;
          if (Math.abs(rel - Math.round(rel)) > 1e-6 && stride >= 1) continue;
          if (g.beats[k] >= b) break;
          out.push(g.beats[k]);
          if (stride < 1) for (let f = stride; f < 1 - 1e-6; f += stride) out.push(lerp(g.beats[k], g.beats[k + 1] ?? g.beats[k] + g.bi, f));
        }
      }
      const last = out.length ? out[out.length - 1] : a - g.bi * stride;
      for (let t = last + g.bi * stride; t < b; t += g.bi * stride) out.push(t);
      return dedupe(out.filter((t) => t < b));
    }
    step = /^bar/.test(u) ? n * g.bi * 4 : n;
  } else step = g.bi;
  if (!(step >= 0.02)) throw new Error(`every: "${every}" is too short`);
  for (let t = a; t < b - 1e-6 && out.length < 10000; t += step) out.push(t);
  return out;
}
function dedupe(a) {
  a.sort((x, y) => x - y);
  return a.filter((t, i) => i === 0 || t - a[i - 1] > 0.03);
}

/** A hit that's over: 1 on its time, gone len seconds after (an effect that doesn't linger). */
function hitAt(t, times, len) {
  let v = 0;
  for (const x of times) {
    const dt = t - x;
    if (dt >= 0 && dt < len) v = Math.max(v, Math.pow(1 - dt / len, 3));
  }
  return v;
}

/** How strongly a beat just hit: 1 on the beat, decaying after it (an exponential). */
function pulseAt(t, times, decay = 0.18) {
  let lo = 0;
  let hi = times.length - 1;
  let last = -1;
  while (lo <= hi) {
    const m = (lo + hi) >> 1;
    if (times[m] <= t + 1e-4) {
      last = m;
      lo = m + 1;
    } else hi = m - 1;
  }
  if (last < 0) return 0;
  const dt = t - times[last];
  return Math.exp(-dt / decay);
}

function envAt(music, band, t) {
  const env = music?.envelope;
  if (!env) return 0;
  const a = env[band] ?? env.energy;
  if (!a?.length) return 0;
  const k = t / env.hop;
  const i = Math.floor(k);
  return lerp(a[clamp(i, 0, a.length - 1)] ?? 0, a[clamp(i + 1, 0, a.length - 1)] ?? 0, k - i);
}

function bandsAt(music, t, n) {
  const sp = music?.spectrum;
  const out = new Array(n).fill(0);
  if (!sp?.data?.length) {
    for (let i = 0; i < n; i++) out[i] = 0.3 + 0.2 * Math.sin(t * 3 + i);
    return out;
  }
  const k = clamp(Math.round(t / sp.hop), 0, sp.data.length / sp.bands - 1);
  for (let i = 0; i < n; i++) {
    const b = Math.floor((i / n) * sp.bands);
    out[i] = sp.data[k * sp.bands + b] ?? 0;
  }
  return out;
}

// ---------------------------------------------------------------- entrances

// An entrance's look at progress q (0 hidden, 1 in place). Lengths in em of the element.
const ENTER = {
  none: () => ({}),
  fade: (q) => ({ o: q }),
  rise: (q) => ({ o: clamp(q * 1.6), y: (1 - E.outExpo(q)) * 0.7 }),
  drop: (q) => ({ o: clamp(q * 1.6), y: -(1 - E.outExpo(q)) * 0.7 }),
  left: (q) => ({ o: clamp(q * 1.6), x: (1 - E.outExpo(q)) * 1.2 }),
  right: (q) => ({ o: clamp(q * 1.6), x: -(1 - E.outExpo(q)) * 1.2 }),
  // (hidden until it starts: glyph tops stand above the line box, so the slide alone leaves a sliver)
  // (on a node without the mask's box, a list row, a card: the rise it reads as)
  mask: (q) => ({ maskY: (1 - E.outExpo(q)) * 1.05, hide: q <= 0, alt: { o: clamp(q * 1.6), y: (1 - E.outExpo(q)) * 0.7 } }),
  // (opaque from its first frame, accelerating in: at rest size a quarter of the way, on its beat,
  // then a small recoil)
  slam: (q) => (q <= 0 ? { o: 0 } : q < 0.25 ? { o: 1, s: lerp(1.7, 0.95, E.in(q / 0.25)) } : { o: 1, s: lerp(0.95, 1, E.outExpo((q - 0.25) / 0.75)) }),
  pop: (q) => ({ o: clamp(q * 4), s: lerp(0.82, 1, E.back(q)) }),
  zoom: (q) => ({ o: clamp(q * 2), s: lerp(0.4, 1, E.outExpo(q)) }),
  blur: (q) => ({ o: clamp(q * 1.4), blur: (1 - E.out(q)) * 28, s: lerp(1.08, 1, E.out(q)) }),
  flip: (q) => ({ o: clamp(q * 2), rx: (1 - E.outExpo(q)) * 90 }),
  skew: (q) => ({ o: clamp(q * 2), x: (1 - E.outExpo(q)) * 0.8, sk: (1 - E.outExpo(q)) * -25 }),
  stretch: (q) => ({ o: clamp(q * 3), sy: E.back(q), origin: "50% 100%" }),
  spin: (q) => ({ o: clamp(q * 2), r: (1 - E.outExpo(q)) * -90, s: lerp(0.5, 1, E.outExpo(q)) }),
  glitch: (q, rnd) => (q >= 1 ? { o: 1 } : { o: q > 0 ? (rnd() > 0.25 ? 1 : 0.2) : 0, x: (rnd() - 0.5) * (1 - q) * 0.6, chroma: (1 - q) * 0.12 }),
  type: (q) => ({ o: q > 0 ? 1 : 0 }),
  tracking: (q) => ({ o: clamp(q * 2), ls: (1 - E.outExpo(q)) * 0.6 }),
};
const ENTER_NAMES = Object.keys(ENTER);
// an entrance's length, where it isn't the usual 0.55 s (the slam's impact is 0.25 of it: its lead)
const DUR = { slam: 0.4, pop: 0.3, type: 0.001 };
// how far ahead of its time an entrance starts, so its impact (opaque, in place) lands on the beat
const LEAD = { slam: 0.1, pop: 0.06, zoom: 0.08, stretch: 0.06, spin: 0.08, glitch: 0.03 };

function applyLook(el, k, base = {}) {
  if (k.alt && !el.classList?.contains("mk")) return applyLook(el, k.alt, base);
  const tr = [];
  if (k.x || k.y) tr.push(`translate(${(k.x ?? 0).toFixed(4)}em, ${(k.y ?? 0).toFixed(4)}em)`);
  if (k.rx) tr.push(`perspective(8em) rotateX(${k.rx.toFixed(2)}deg)`);
  if (k.r) tr.push(`rotate(${k.r.toFixed(2)}deg)`);
  if (k.sk) tr.push(`skewX(${k.sk.toFixed(2)}deg)`);
  const sc = (k.s ?? 1) * (base.s ?? 1);
  if (sc !== 1) tr.push(`scale(${sc.toFixed(4)})`);
  if (k.sy != null && k.sy !== 1) tr.push(`scaleY(${k.sy.toFixed(4)})`);
  el.style.transform = tr.join(" ");
  if (k.origin) el.style.transformOrigin = k.origin;
  el.style.opacity = k.o == null ? "" : String(clamp(k.o));
  el.style.filter = k.blur > 0.05 ? `blur(${k.blur.toFixed(2)}px)` : "";
  el.style.letterSpacing = k.ls ? `${k.ls.toFixed(3)}em` : "";
  el.style.textShadow = k.chroma ? `${k.chroma}em 0 0 rgba(255,0,90,.85), ${-k.chroma}em 0 0 rgba(0,220,255,.85)` : "";
  if (k.maskY != null) {
    const inner = el.firstElementChild;
    if (inner) {
      inner.style.transform = `translateY(${(k.maskY * 100).toFixed(2)}%)`;
      inner.style.visibility = k.hide ? "hidden" : "";
    }
  }
}

// ---------------------------------------------------------------- text

// "the *best* tool" → spans; *word* gets the accent, **word** the second accent; "\n" breaks a line.
function richText(parent, text, by, theme) {
  const parts = [];
  const lines = String(text ?? "").split(/\n/);
  lines.forEach((line, li) => {
    const lineEl = h("span", "ln", parent);
    // (a star before U+FE0F or U+20E3 is a keycap's, *️⃣: text, not markup)
    const re = /(\*\*[^*]+\*\*|\*(?![\uFE0F\u20E3])(?:[^*]|\*(?=[\uFE0F\u20E3]))+\*|(?:[^*]|\*(?=[\uFE0F\u20E3]))+)/g;
    let m;
    while ((m = re.exec(line))) {
      let chunk = m[1];
      let color = "";
      if (chunk.startsWith("**")) {
        chunk = chunk.slice(2, -2);
        color = theme.accent2;
      } else if (chunk.startsWith("*")) {
        chunk = chunk.slice(1, -1);
        color = theme.accent;
      }
      const words = chunk.split(/(\s+)/);
      for (const w of words) {
        if (!w) continue;
        if (/^\s+$/.test(w)) {
          lineEl.append(document.createTextNode(" "));
          continue;
        }
        if (by === "char") {
          const wordEl = h("span", "w", lineEl);
          for (const ch of graphemes(w)) {
            const c = h("span", "u", wordEl, ch);
            if (color) c.style.color = color;
            parts.push(c);
          }
        } else {
          const wrap = by === "mask" ? h("span", "mk", lineEl) : null;
          const u = h("span", "u", wrap ?? lineEl, w);
          if (color) u.style.color = color;
          parts.push(wrap ?? u);
        }
      }
    }
    if (by === "line") {
      lineEl.classList.add("u");
      parts.splice(parts.length - lineEl.querySelectorAll(".u:not(.ln)").length);
      parts.push(lineEl);
    }
    if (li < lines.length - 1) h("br", "", parent);
  });
  return parts;
}

let measureCtx = null;

// How far a piece of text's ink reaches above and below its baseline, in em of the element's font
// (as it's shown: in capitals where the element sets them).
function inkOf(el) {
  measureCtx ??= document.createElement("canvas").getContext("2d");
  const cs = getComputedStyle(el);
  const font = `${cs.fontStyle} ${cs.fontWeight} 100px ${cs.fontFamily}`;
  const up = cs.textTransform === "uppercase";
  return (s) => {
    measureCtx.font = font;
    let a = 0;
    let d = 0;
    for (const c of graphemes(up ? unstar(s).toUpperCase() : unstar(s))) {
      if (/\s/.test(c)) continue;
      // (an emoji sequence is drawn in the emoji face, taller than a text face's symbol)
      measureCtx.font = emojiFace && /[\uFE0F\u20E3]/.test(c) ? '100px "Noto Color Emoji"' : font;
      const m = measureCtx.measureText(c);
      a = Math.max(a, m.actualBoundingBoxAscent / 100);
      d = Math.max(d, m.actualBoundingBoxDescent / 100);
    }
    measureCtx.font = font;
    return [a, d];
  };
}

// The line height lines of display type need so none touches the next: at least `base` (the tight
// leading, which capitals alone clear), more where one line's descenders would reach the next
// one's capitals or accents. lines: each line's ink, [above, below].
function leadingFor(lines, base) {
  let lh = base;
  for (let i = 0; i + 1 < lines.length; i++) lh = Math.max(lh, lines[i][1] + lines[i + 1][0] + 0.02);
  return lh;
}

// The ways to break a display text into lines (1 to 4) for a maxW × maxH box, fewest lines first,
// each with the font size it allows (raw) and that size less a little for each line more, so a break
// has to earn its place (size, to rank them by): [{ size, raw, text }] (text with "\n"). A text with its own line
// breaks, one word or more than 14 has only the one way.
function lineChoices(text, el, maxW, maxH, maxLines = 4) {
  const raw = String(text ?? "");
  const fixed = raw.includes("\n");
  const words = fixed ? raw.split("\n") : raw.split(/\s+/).filter(Boolean);
  measureCtx ??= document.createElement("canvas").getContext("2d");
  const cs = getComputedStyle(el);
  measureCtx.font = `${cs.fontStyle} ${cs.fontWeight} 100px ${cs.fontFamily}`;
  measureCtx.letterSpacing = cs.letterSpacing === "normal" ? "0px" : `${(parseFloat(cs.letterSpacing) / parseFloat(cs.fontSize)) * 100}px`;
  const up = cs.textTransform === "uppercase";
  const w = words.map((x) => measureCtx.measureText(up ? unstar(x).toUpperCase() : unstar(x)).width);
  const sp = measureCtx.measureText(" ").width;
  const lh = (parseFloat(cs.lineHeight) || parseFloat(cs.fontSize) * 1.02) / parseFloat(cs.fontSize);
  // (each word's ink, for the line height each way of breaking needs)
  const ink = inkOf(el);
  const wi = words.map((x) => ink(x));
  const lineInk = (i, j) => wi.slice(i, j).reduce((m, x) => [Math.max(m[0], x[0]), Math.max(m[1], x[1])], [0, 0]);
  const lineW = (i, j) => {
    let t = 0;
    for (let k = i; k < j; k++) t += w[k] + (k > i ? sp : 0);
    return t;
  };
  const n = words.length;
  // the size lines ending at these words allow (widths are at 100 px; the height with the ink past
  // the first and last lines, as Txt pads it)
  const fm = measureCtx.measureText("H");
  const A = fm.fontBoundingBoxAscent / 100;
  const D = fm.fontBoundingBoxDescent / 100;
  const choice = (ends, text) => {
    const k = ends.length;
    const widest = Math.max(...ends.map((e, x) => lineW(x ? ends[x - 1] : 0, e)));
    const li = ends.map((e, x) => lineInk(x ? ends[x - 1] : 0, e));
    const lhK = leadingFor(li, lh);
    const above = (A - D + lhK) / 2;
    const pads = Math.max(0, li[0][0] - above) + Math.max(0, li[k - 1][1] - (lhK - above));
    const raw = Math.min((maxW / widest) * 100, maxH / (k * lhK + pads));
    return { size: raw * (1 - 0.06 * (k - 1)), raw, text };
  };
  if (fixed || n < 2 || n > 14) return [choice(fixed ? words.map((_, x) => x + 1) : [n], raw)];
  const out = [];
  for (let k = 1; k <= Math.min(maxLines, n); k++) {
    // the partition into k lines with the narrowest widest line (all of them: at most 14 words)
    const memo = new Map();
    const go = (i, left) => {
      if (left === 1) return { m: lineW(i, n), b: [] };
      const key = i * 10 + left;
      if (memo.has(key)) return memo.get(key);
      let r = { m: Infinity, b: [] };
      for (let j = i + 1; j <= n - left + 1; j++) {
        const rest = go(j, left - 1);
        const m = Math.max(lineW(i, j), rest.m);
        if (m < r.m) r = { m, b: [j, ...rest.b] };
      }
      memo.set(key, r);
      return r;
    };
    const ends = [...go(0, k).b, n];
    out.push(choice(ends, ends.map((e, x) => words.slice(x ? ends[x - 1] : 0, e).join(" ")).join("\n")));
  }
  return out;
}

// Where to break a display line so the text can be as big as possible in its box: a title in a
// tall frame takes two or three lines, not one small one. With `atLeast` (a size the text needn't
// beat, as in a stack whose items share one size), the fewest lines that reach it.
function breakLines(text, el, maxW, maxH, atLeast = 0, maxLines = 4) {
  const ch = lineChoices(text, el, maxW, maxH, maxLines);
  const enough = atLeast > 0 && ch.find((c) => c.raw >= atLeast * 0.999);
  return (enough || ch.reduce((a, b) => (b.size > a.size ? b : a))).text;
}

// Shrinks the element's font until it fits its box (width, and height when given).
function fit(el, maxW, maxH, max, min = 8) {
  let lo = min;
  let hi = max;
  el.style.fontSize = hi + "px";
  if (el.scrollWidth <= maxW + 1 && (!maxH || el.scrollHeight <= maxH + 1)) return hi;
  for (let k = 0; k < 18; k++) {
    const mid = (lo + hi) / 2;
    el.style.fontSize = mid + "px";
    if (el.scrollWidth <= maxW + 1 && (!maxH || el.scrollHeight <= maxH + 1)) lo = mid;
    else hi = mid;
  }
  el.style.fontSize = lo + "px";
  return lo;
}

/** A layout's heading at `size` px: on one line, or on two where one would be under 70% of that
 * size (a long title), and smaller still only where two lines don't fit the frame's width. */
function heading(el, title, ctx, size, maxH = ctx.innerH * 0.3) {
  const tt = new Txt(el, title, { enter: ctx.enter, cls: "display", box: [ctx.innerW, Math.min(size * 2.2, maxH)], atLeast: size * 0.7, maxLines: 2 }, ctx.theme, ctx.seed);
  tt.el.style.fontSize = size + "px";
  // (and no taller than maxH: the layout's own content has the rest of the frame)
  ctx.fitLater(() => fit(tt.el, ctx.innerW, maxH, size));
  return tt;
}

// (capitals with accents above them)
const ACCENTED = /[À-ÝĀ-ſ]/;

/** A text block that comes in piece by piece: words (default), chars, lines or as a whole. */
class Txt {
  constructor(parent, text, opts, theme, seed) {
    // (composed: an accent measured with its letter, as it's drawn)
    text = String(text ?? "").normalize("NFC");
    this.el = h("div", "txt " + (opts.cls ?? ""), parent);
    // (a layout's own face, case or leading, before anything is measured)
    if (opts.css) Object.assign(this.el.style, opts.css);
    // (accented capitals need the room above them that tight leading takes)
    if (ACCENTED.test(String(text).toUpperCase())) this.el.classList.add("acc");
    // (display text is revealed by line by default; a soft rise reads as floaty at that size)
    this.enter = ENTER[opts.enter] ? opts.enter : /\bdisplay\b/.test(opts.cls ?? "") ? "mask" : "rise";
    this.by = opts.by ?? (this.enter === "type" ? "char" : this.enter === "mask" ? "mask" : "word");
    // (display text breaks into balanced lines for its box: opts.box = [maxW, maxH])
    if (opts.box && opts.balance !== false) text = breakLines(text, this.el, opts.box[0], opts.box[1], opts.atLeast, opts.maxLines);
    // (display lines as close as they go without one's descenders or the next one's accents touching;
    // and for display and masked text, the font's own metrics, for the room its ink needs)
    this.display = /\bdisplay\b/.test(opts.cls ?? "");
    if (this.display || this.enter === "mask") {
      const ink = inkOf(this.el);
      // (text that wraps by itself: its lines aren't known, so each is taken as the whole)
      this.ink = (opts.wrap ? [String(text ?? "").replace(/\n/g, " ")] : String(text ?? "").split("\n")).map((l) => ink(l));
      const m = measureCtx.measureText("H");
      this.A = m.fontBoundingBoxAscent / 100;
      this.D = m.fontBoundingBoxDescent / 100;
      const cs = getComputedStyle(this.el);
      const base = parseFloat(cs.lineHeight) / parseFloat(cs.fontSize);
      this.base = base;
      // (a composition's line-height: normal stays: the font's own height, as Chromium lays it;
      // text that wraps by itself: any of its lines may sit on any other, so it's spaced for the
      // worst, the text over itself; ends: the padding outside the first and last lines)
      if (!Number.isFinite(base)) this.room(this.A + this.D, opts.ends);
      else if (this.display) this.setLeading(leadingFor(opts.wrap ? [this.ink[0], this.ink[0]] : this.ink, base), base, opts.ends);
      else this.room(base, opts.ends);
    }
    this.parts = richText(this.el, text, this.by, theme);
    // (a mask by line: the line rises whole from behind its own edge, its words in one inner box)
    if (this.enter === "mask" && this.by === "line") {
      for (const ln of this.parts) {
        const inner = h("span", "u");
        inner.append(...ln.childNodes);
        ln.append(inner);
        ln.className = "ln mk";
      }
    }
    if (this.parts.length === 0) this.parts = [this.el];
    this.stagger = opts.stagger;
    this.dur = opts.dur ?? DUR[this.enter] ?? 0.55;
    this.at = 0;
    this.seedN = typeof seed === "string" ? [...seed].reduce((h, c) => Math.imul(h ^ c.charCodeAt(0), 2654435761) >>> 0, 7) : seed >>> 0;
    this.exit = opts.exit;
  }
  /** Display lines `lh` apart (em), set where it's more than the stylesheet's `base`. */
  setLeading(lh, base = 0, ends = {}) {
    if (lh > base + 0.001) this.el.style.lineHeight = lh.toFixed(3);
    this.room(Math.max(lh, base), ends);
  }
  /** The room the ink needs around lines `lh` apart: the block's padding above its first line and
   * below its last (accents and descenders past the line box: layout and fit() count them, so
   * they don't cross the next block or the frame's edge), the mask's edge under the lowest
   * descender, and the mask's slide, long enough to hide even an accent on its first frame.
   * ends.top / ends.bottom false: no padding there (a stack's items are spaced as lines). */
  room(lh, ends) {
    ends ??= {};
    this.lh = lh;
    const above = (this.A - this.D + lh) / 2;
    const below = lh - above;
    const first = this.ink[0];
    const last = this.ink[this.ink.length - 1];
    if (this.display) {
      const top = ends.top === false ? 0 : Math.max(0, first[0] - above);
      const bottom = ends.bottom === false ? 0 : Math.max(0, last[1] - below);
      this.el.style.paddingTop = top > 0.001 ? (top + 0.02).toFixed(3) + "em" : "";
      this.el.style.paddingBottom = bottom > 0.001 ? (bottom + 0.02).toFixed(3) + "em" : "";
    }
    if (this.enter === "mask") {
      const desc = Math.max(...this.ink.map((x) => x[1]));
      const edge = Math.max(0.14, desc - below + 0.04);
      this.el.style.setProperty("--mkb", (edge - 0.08).toFixed(3) + "em");
      const over = Math.max(0, ...this.ink.map((x) => x[0] - above));
      this.maskScale = Math.max(1.05, (lh + edge + over + 0.06) / lh);
    }
  }
  /** Each piece's start: from `at`, `stagger` apart (default: spread over at most 0.6 s), or at the given times. An
   * entrance with an impact (slam, pop, zoom) starts a little ahead, so it lands on its time. */
  schedule(at, times) {
    this.at = at;
    const n = this.parts.length;
    const st = this.stagger ?? Math.min(this.enter === "type" ? 0.045 : 0.08, n > 1 ? 0.6 / (n - 1) : 0);
    const lead = LEAD[this.enter] ?? 0;
    this.starts = (times && times.length ? this.parts.map((_, i) => times[Math.min(i, times.length - 1)]) : this.parts.map((_, i) => at + i * st)).map((t) => t - lead);
    return this;
  }
  update(t, exitAt) {
    const d = this.dur;
    for (let i = 0; i < this.parts.length; i++) {
      const q = clamp((t - this.starts[i]) / d);
      // (a random draw of this part at this frame: the same however the frames are visited)
      const rnd = rng(this.seedN + i * 7919 + Math.floor(t * 30) * 104729);
      let k = ENTER[this.enter](q, rnd);
      if (exitAt != null && this.exit && t > exitAt) {
        const xq = clamp((t - exitAt) / 0.35);
        const back = ENTER[this.exit] ?? ENTER.fade;
        const xk = back(1 - E.in(xq), rnd);
        k = { ...xk, o: (xk.o ?? 1) * (k.o ?? 1) };
      }
      // (the mask's slide in lines of this text: far enough that nothing shows before it rises)
      if (k.maskY != null && this.maskScale) k = { ...k, maskY: (k.maskY / 1.05) * this.maskScale };
      applyLook(this.parts[i], k);
    }
  }
}

// ---------------------------------------------------------------- styles

// The code points shown as emoji by default (Unicode's Emoji_Presentation), and the joiners and
// selectors of emoji sequences, and ❤ ☀ ✈ ❄ (text by default, but a video wants them in colour):
// the "SB Emoji" alias covers only these.
const EMOJI_RANGE = "U+200D,U+20E3,U+FE0F,U+231A-231B,U+23E9-23EC,U+23F0,U+23F3,U+25FD-25FE,U+2614-2615,U+2648-2653,U+267F,U+2693,U+26A1,U+26AA-26AB,U+26BD-26BE,U+26C4-26C5,U+26CE,U+26D4,U+26EA,U+26F2-26F3,U+26F5,U+26FA,U+26FD,U+2705,U+270A-270B,U+2728,U+274C,U+274E,U+2753-2755,U+2757,U+2795-2797,U+27B0,U+27BF,U+2B1B-2B1C,U+2B50,U+2B55,U+2600,U+2708,U+2744,U+2764,U+1F004,U+1F0CF,U+1F18E,U+1F191-1F19A,U+1F1E6-1F1FF,U+1F201,U+1F21A,U+1F22F,U+1F232-1F236,U+1F238-1F23A,U+1F250-1F251,U+1F300-1F64F,U+1F680-1F6FF,U+1F7E0-1F7EB,U+1F90C-1F9FF,U+1FA70-1FAFF";

const CSS = `
@font-face{font-family:"SB Narrow";src:local("NimbusSansNarrow-Bold"),local("Nimbus Sans Narrow Bold");font-weight:700}
@font-face{font-family:"SB Narrow";src:local("NimbusSansNarrow-Regular"),local("Nimbus Sans Narrow Regular");font-weight:400}
@font-face{font-family:"SB Emoji";src:local("Noto Color Emoji"),local("NotoColorEmoji");unicode-range:${EMOJI_RANGE}}
*{box-sizing:border-box;margin:0;padding:0}
html,body{background:#000;overflow:hidden}
#stage{position:relative;overflow:hidden;color:var(--fg);font-family:var(--font);-webkit-font-smoothing:antialiased;text-rendering:geometricPrecision}
#stage>.layer,#cam>.scene{position:absolute;inset:0}
#cam{position:absolute;inset:0;transform-origin:50% 50%}
.scene{display:flex;flex-direction:column;justify-content:center;align-items:center;padding:var(--pad);gap:calc(var(--u)*2.4);text-align:center}
.scene.al-left{align-items:flex-start;text-align:left}
.scene.al-right{align-items:flex-end;text-align:right}
.scene.va-top{justify-content:flex-start}
.scene.va-bottom{justify-content:flex-end}
.txt{max-width:100%;line-height:1.02}
.txt .u,.txt .w{display:inline-block;white-space:pre}
.emo{font-family:"Noto Color Emoji",${EMOJI};font-style:normal;font-weight:400;letter-spacing:0}
/* the mask: only its bottom edge hides (the word rises from behind it), so it clips nowhere else:
   caps and accents stand above the tight line box, italics lean past the sides, a serif's
   descenders reach below it. A clip-path, not overflow, so the layout and fit() don't change */
.txt .mk{display:inline-block;vertical-align:bottom;padding:0 .02em .08em;margin-bottom:-.08em;clip-path:inset(-1em -1em calc(-1 * var(--mkb, .06em)))}
.txt .mk>.u{display:inline-block}
.txt .ln{white-space:nowrap}
.display{font-family:var(--display);font-weight:var(--dweight);letter-spacing:var(--tracking);text-transform:var(--upper);line-height:.86}
.display.acc{line-height:.94}
.display.it{font-style:var(--dstyle)}
.kicker{font-family:var(--font);font-weight:700;letter-spacing:.22em;text-transform:uppercase;color:var(--accent);font-size:calc(var(--u)*3.2);display:flex;align-items:center;gap:calc(var(--u)*1.6)}
.kicker::before{content:"";width:calc(var(--u)*6);height:calc(var(--u)*.4);background:var(--accent);flex:none}
.sub{font-family:var(--font);color:var(--muted);font-size:calc(var(--u)*4.2);line-height:1.25;font-weight:400}
.body{font-family:var(--font);font-size:calc(var(--u)*3.6);line-height:1.3;font-weight:400}
.card{background:var(--card);border-radius:calc(var(--u)*2);padding:calc(var(--u)*3)}
.mono{font-family:var(--mono)}
.chip{display:inline-block;padding:.35em .8em;border-radius:999px;background:var(--accent);color:var(--bg);font-weight:700}
.bar-track{background:color-mix(in srgb,var(--fg) 10%,transparent);border-radius:calc(var(--u)*.8);overflow:hidden}
`;

// ---------------------------------------------------------------- backgrounds

function luminance(hex) {
  const m = String(hex).match(/^#?([0-9a-f]{2})([0-9a-f]{2})([0-9a-f]{2})/i);
  if (!m) return 0;
  const [r, g, b] = m.slice(1).map((x) => parseInt(x, 16) / 255);
  return 0.2126 * r + 0.7152 * g + 0.0722 * b;
}

function background(kind, layer, theme, W, H, music, opts) {
  const u = Math.min(W, H) / 100;
  const react = opts.react === false ? 0 : opts.react === true || opts.react == null ? 1 : Number(opts.react) || 0;
  layer.style.background = theme.bg;
  if (kind === "solid" || !kind) return () => {};
  if (kind === "gradient") {
    return (t) => {
      const a = 160 + Math.sin(t * 0.25) * 25;
      const lo = envAt(music, "low", t) * react;
      layer.style.background = `linear-gradient(${a}deg, ${theme.bg} 0%, ${theme.bg2} ${55 - lo * 10}%, color-mix(in srgb, ${theme.accent} ${18 + lo * 22}%, ${theme.bg2}) 100%)`;
    };
  }
  if (kind === "mesh" || kind === "aurora") {
    const dark = luminance(theme.bg) < 0.4;
    layer.style.background = `radial-gradient(ellipse at 50% 120%, ${theme.bg2} 0%, ${theme.bg} 70%)`;
    // (the colour drifts round the edges, the accent strongest; the middle, where the type is,
    // stays the background's: two accents meeting behind the words mix into mud)
    const blobs = [theme.accent, theme.accent2, theme.accent, theme.accent2].map((c, i) => {
      const b = h("div", "", layer);
      const size = Math.max(W, H) * (kind === "aurora" ? 1.1 : i < 2 ? 1.0 : 0.6);
      const amt = (c === theme.accent ? (kind === "aurora" ? 58 : 50) : 24) - (i >= 2 ? 12 : 0);
      b.style.cssText = `position:absolute;width:${size}px;height:${size}px;left:${-size / 2}px;top:${-size / 2}px;border-radius:50%;background:radial-gradient(circle, color-mix(in srgb, ${c} ${amt}%, transparent) 0%, color-mix(in srgb, ${c} ${amt / 3}%, transparent) 35%, transparent 65%);mix-blend-mode:${dark ? "screen" : "multiply"}`;
      return { b, i };
    });
    const plate = h("div", "", layer);
    plate.style.cssText = `position:absolute;inset:0;background:radial-gradient(70% 45% at 50% 46%, color-mix(in srgb, ${theme.bg} 60%, transparent), transparent)`;
    // each blob's home on the edge: corners and sides, round the frame
    const homes = [[-0.05, 0.05], [1.05, 0.95], [1.05, 0.1], [-0.05, 0.9]];
    return (t) => {
      const lo = envAt(music, "low", t) * react;
      for (const { b, i } of blobs) {
        const x = W * (homes[i][0] + 0.15 * Math.sin(t * (0.17 + i * 0.05) + i * 2.1));
        const y = H * (homes[i][1] + 0.15 * Math.cos(t * (0.13 + i * 0.04) + i * 1.3));
        b.style.transform = `translate(${x.toFixed(1)}px, ${y.toFixed(1)}px) scale(${(1 + lo * 0.18 + 0.08 * Math.sin(t * 0.5 + i)).toFixed(3)})`;
      }
    };
  }
  if (kind === "grid") {
    // a synthwave floor: its lines move one cell a beat
    // (the horizon low, so centred type sits in clear sky, not on the sun)
    const hy = Math.round(H * (opts.horizon ?? 0.66));
    const sun = h("div", "", layer);
    sun.style.cssText = `position:absolute;left:50%;top:${hy}px;width:${u * 34}px;height:${u * 34}px;margin:${-u * 17}px 0 0 ${-u * 17}px;border-radius:50%;background:linear-gradient(${theme.accent3 ?? theme.accent}, ${theme.accent});box-shadow:0 0 ${u * 12}px ${theme.accent};-webkit-mask:repeating-linear-gradient(to bottom,#000 0 ${u * 2.6}px,transparent ${u * 2.6}px ${u * 3.4}px);opacity:.6`;
    // the floor, drawn in perspective: rows come toward the camera, one row a beat
    const fc = h("canvas", "", layer);
    fc.width = W;
    fc.height = H - hy;
    fc.style.cssText = `position:absolute;left:0;top:${hy}px`;
    const fx = fc.getContext("2d");
    const D = H - hy;
    layer.style.background = `linear-gradient(${theme.bg}, ${theme.bg2})`;
    const g = musicGrid(music, 9999);
    return (t) => {
      // position in beats, so the lines step with the music
      let k = 0;
      const i = g.beats.findIndex((b) => b > t);
      if (i > 0) k = i - 1 + (t - g.beats[i - 1]) / (g.beats[i] - g.beats[i - 1]);
      else k = t / g.bi;
      const ph = k - Math.floor(k);
      fx.clearRect(0, 0, W, D);
      const grad = fx.createLinearGradient(0, 0, 0, D);
      grad.addColorStop(0, theme.bg2);
      grad.addColorStop(1, theme.bg);
      fx.fillStyle = grad;
      fx.fillRect(0, 0, W, D);
      fx.strokeStyle = theme.accent2;
      fx.shadowColor = theme.accent2;
      fx.shadowBlur = u * 1.2;
      // rows at depth z = 1, 2, 3… (moving toward the camera as the beat goes)
      for (let r = 0; r < 40; r++) {
        const z = r + 1 - ph;
        if (z < 0.6) continue;
        const y = D / z;
        fx.globalAlpha = Math.min(1, 1.4 / Math.sqrt(z)) * 0.9;
        fx.lineWidth = Math.max(1, (u * 0.5) / z);
        fx.beginPath();
        fx.moveTo(0, y);
        fx.lineTo(W, y);
        fx.stroke();
      }
      // columns, converging on the vanishing point
      fx.globalAlpha = 0.8;
      fx.lineWidth = Math.max(1, u * 0.25);
      const step = W * 0.11;
      for (let c = -24; c <= 24; c++) {
        fx.beginPath();
        fx.moveTo(W / 2, 0);
        fx.lineTo(W / 2 + c * step * 1.6, D * 1.6);
        fx.stroke();
      }
      fx.globalAlpha = 1;
      fx.shadowBlur = 0;
      // the horizon's haze
      const hz = fx.createLinearGradient(0, 0, 0, D * 0.35);
      hz.addColorStop(0, theme.bg2);
      hz.addColorStop(1, "transparent");
      fx.fillStyle = hz;
      fx.fillRect(0, 0, W, D * 0.35);
      sun.style.transform = `scale(${(1 + envAt(music, "low", t) * 0.06 * react).toFixed(3)})`;
    };
  }
  if (kind === "dots") {
    layer.style.backgroundImage = `radial-gradient(color-mix(in srgb, ${theme.fg} 16%, transparent) ${u * 0.22}px, transparent ${u * 0.26}px)`;
    layer.style.backgroundSize = `${u * 4}px ${u * 4}px`;
    layer.style.backgroundColor = theme.bg;
    return (t) => {
      layer.style.backgroundPosition = `${(t * u * 1.2).toFixed(1)}px ${(t * u * 0.6).toFixed(1)}px`;
    };
  }
  if (kind === "rays") {
    const r = h("div", "", layer);
    const size = Math.hypot(W, H) * 1.2;
    r.style.cssText = `position:absolute;left:50%;top:50%;width:${size}px;height:${size}px;margin:${-size / 2}px 0 0 ${-size / 2}px;background:repeating-conic-gradient(from 0deg, color-mix(in srgb, ${theme.accent} 22%, transparent) 0deg 8deg, transparent 8deg 20deg);-webkit-mask:radial-gradient(circle, #000 0%, transparent 70%)`;
    return (t) => {
      r.style.transform = `rotate(${(t * 8).toFixed(2)}deg) scale(${(1 + envAt(music, "low", t) * 0.08 * react).toFixed(3)})`;
    };
  }
  if (kind === "particles") {
    const c = h("canvas", "", layer);
    c.width = W;
    c.height = H;
    const g = c.getContext("2d");
    const rnd = rng(42);
    const ps = Array.from({ length: 90 }, () => ({ x: rnd(), y: rnd(), r: 0.5 + rnd() * 2.5, v: 0.01 + rnd() * 0.04, c: rnd() < 0.5 ? theme.accent : theme.accent2, ph: rnd() * 6 }));
    return (t) => {
      g.clearRect(0, 0, W, H);
      const lo = envAt(music, "low", t) * react;
      for (const p of ps) {
        const y = (((p.y - t * p.v) % 1) + 1) % 1;
        const x = p.x + 0.02 * Math.sin(t * 0.7 + p.ph);
        g.globalAlpha = 0.35 + 0.5 * Math.abs(Math.sin(t + p.ph));
        g.fillStyle = p.c;
        g.beginPath();
        g.arc(x * W, y * H, p.r * u * 0.4 * (1 + lo * 0.6), 0, Math.PI * 2);
        g.fill();
      }
    };
  }
  if (kind === "waves") {
    const svg = s("svg", { width: W, height: H, viewBox: `0 0 ${W} ${H}` }, layer);
    const paths = [theme.accent, theme.accent2, theme.accent3 ?? theme.accent].map((c, i) => s("path", { fill: "none", stroke: c, "stroke-width": u * (0.5 - i * 0.12), opacity: 0.55 - i * 0.12 }, svg));
    return (t) => {
      const lo = envAt(music, "energy", t) * react;
      paths.forEach((p, i) => {
        let d = "";
        for (let x = 0; x <= W; x += W / 60) {
          const y = H * (0.62 + i * 0.05) + Math.sin(x / (W / (2.2 + i)) + t * (1.1 + i * 0.3)) * u * (6 + lo * 10) * (1 - i * 0.2);
          d += (x ? "L" : "M") + x.toFixed(1) + " " + y.toFixed(1);
        }
        p.setAttribute("d", d);
      });
    };
  }
  if (kind === "image" && opts.src) {
    const img = h("img", "", layer);
    img.src = opts.src;
    img.style.cssText = "position:absolute;inset:0;width:100%;height:100%;object-fit:cover";
    const dim = h("div", "", layer);
    dim.style.cssText = `position:absolute;inset:0;background:${theme.bg};opacity:${opts.dim ?? 0.55}`;
    return (t) => {
      img.style.transform = `scale(${(1.05 + t * 0.004).toFixed(4)})`;
    };
  }
  throw new Error(`background "${kind}" doesn't exist: use solid, gradient, mesh, aurora, grid, dots, rays, particles, waves or image`);
}

// ---------------------------------------------------------------- overlays

function grainURL(seed) {
  const c = document.createElement("canvas");
  c.width = c.height = 256;
  const g = c.getContext("2d");
  const d = g.createImageData(256, 256);
  const r = rng(seed);
  // (dark and light specks with alpha, drawn normally: an overlay blend does nothing on near-black)
  for (let i = 0; i < d.data.length; i += 4) {
    const v = Math.floor(r() * 255);
    d.data[i] = d.data[i + 1] = d.data[i + 2] = v < 128 ? 0 : 255;
    d.data[i + 3] = Math.abs(v - 128) * 2;
  }
  g.putImageData(d, 0, 0);
  return c.toDataURL();
}

function overlays(list, stage, theme, W, H, dur, music) {
  const u = Math.min(W, H) / 100;
  const ups = [];
  for (const o0 of list ?? []) {
    const o = typeof o0 === "string" ? { type: o0 } : o0;
    const l = h("div", "layer", stage);
    l.style.pointerEvents = "none";
    if (o.type === "grain") {
      l.style.backgroundImage = `url(${grainURL(7)})`;
      l.style.opacity = String(o.amount ?? 0.1);
      ups.push((t) => {
        const r = rng(Math.floor(t * 12) + 1);
        l.style.backgroundPosition = `${Math.floor(r() * 256)}px ${Math.floor(r() * 256)}px`;
      });
    } else if (o.type === "vignette") {
      l.style.background = `radial-gradient(120% 90% at 50% 50%, transparent 62%, rgba(0,0,0,${o.amount ?? 0.35}) 100%)`;
    } else if (o.type === "scanlines") {
      l.style.background = `repeating-linear-gradient(to bottom, rgba(0,0,0,${o.amount ?? 0.18}) 0 2px, transparent 2px 4px)`;
    } else if (o.type === "letterbox") {
      const bh = H * (o.amount ?? 0.1);
      l.style.boxShadow = `inset 0 ${bh}px 0 #000, inset 0 ${-bh}px 0 #000`;
    } else if (o.type === "progress") {
      const b = h("div", "", l);
      b.style.cssText = `position:absolute;left:0;bottom:0;height:${u * 0.7}px;background:${o.color ?? theme.accent};transform-origin:0 50%;width:100%`;
      ups.push((t) => (b.style.transform = `scaleX(${clamp(t / dur).toFixed(4)})`));
    } else if (o.type === "frame") {
      l.style.border = `${u * (o.amount ?? 1.2)}px solid ${o.color ?? theme.fg}`;
    } else if (o.type === "handle" || o.type === "watermark") {
      const t = h("div", "", l, o.text ?? "");
      t.style.cssText = `position:absolute;${(o.corner ?? "bottom-right").includes("top") ? "top" : "bottom"}:${u * 4}px;${(o.corner ?? "bottom-right").includes("left") ? "left" : "right"}:${u * 4}px;font:700 ${u * 2.2}px ${theme.font};letter-spacing:.08em;color:${theme.fg};opacity:.8`;
    } else if (o.type === "hud") {
      // a designer's frame: small mono text in the corners (a title, the bar and beat, the time, the tempo) and corner marks
      const g = musicGrid(music, dur);
      const m = u * 4.2;
      // (in a tall frame, inside the app's own buttons and captions: top 8%, bottom 16%, right 12%)
      const tall = H > W * 1.5;
      const [mt, mb, mr] = tall ? [H * 0.08, H * 0.16, W * 0.12] : [m, m, m];
      const css = `position:absolute;font:700 ${u * 2.1}px ${theme.font};letter-spacing:.16em;text-transform:uppercase;color:${theme.fg};opacity:.85;white-space:nowrap`;
      const tl = h("div", "", l, o.text ?? "");
      tl.style.cssText = css + `;left:${m}px;top:${mt}px`;
      const tr = h("div", "", l);
      tr.style.cssText = css + `;right:${mr}px;top:${mt}px`;
      const bl = h("div", "", l);
      bl.style.cssText = css + `;left:${m}px;bottom:${mb}px`;
      const br = h("div", "", l, o.right ?? (music?.bpm ? `${Math.round(music.bpm)} BPM` : ""));
      br.style.cssText = css + `;right:${mr}px;bottom:${mb}px`;
      for (const [x, y] of [[0, 0], [1, 0], [0, 1], [1, 1]]) {
        const c = h("div", "", l);
        const L = u * 2.4;
        c.style.cssText = `position:absolute;${x ? "right" : "left"}:${u * 2.4}px;${y ? "bottom" : "top"}:${u * 2.4}px;width:${L}px;height:${L}px;border-${y ? "bottom" : "top"}:${u * 0.25}px solid ${theme.fg};border-${x ? "right" : "left"}:${u * 0.25}px solid ${theme.fg};opacity:.5`;
      }
      const dot = h("span", "", tr);
      dot.style.cssText = `display:inline-block;width:${u * 1.2}px;height:${u * 1.2}px;border-radius:50%;background:${theme.accent};margin-right:${u * 0.8}px;vertical-align:middle`;
      const trText = h("span", "", tr);
      ups.push((t) => {
        let bar = 0;
        for (let i = 0; i < g.downs.length; i++) if (g.downs[i] <= t + 0.01) bar = i + 1;
        const beat = bar ? Math.min(4, Math.floor((t - g.downs[bar - 1]) / g.bi + 0.02) + 1) : 0;
        trText.textContent = bar ? `BAR ${String(bar).padStart(2, "0")} · ${beat}/4` : "INTRO";
        dot.style.opacity = (0.25 + 0.75 * pulseAt(t, g.beats, 0.12)).toFixed(3);
        const mm = Math.floor(t / 60);
        bl.textContent = `${String(mm).padStart(2, "0")}:${(t - mm * 60).toFixed(2).padStart(5, "0")}`;
      });
    } else if (o.type === "beats") {
      // a dot that flashes on every beat (a check that the cut is on the music)
      const d = h("div", "", l);
      d.style.cssText = `position:absolute;right:${u * 3}px;top:${u * 3}px;width:${u * 2}px;height:${u * 2}px;border-radius:50%;background:${theme.accent}`;
      const g = musicGrid(music, dur);
      ups.push((t) => (d.style.opacity = pulseAt(t, g.beats, 0.08).toFixed(3)));
    } else throw new Error(`overlay "${o.type}" doesn't exist: use grain, vignette, scanlines, letterbox, progress, frame, hud, handle or beats`);
  }
  return (t) => ups.forEach((f) => f(t));
}

// ---------------------------------------------------------------- annotations

// Drawn over a scene: arrow, circle, box, underline, label, highlight, spotlight, number. Their
// coordinates are the frame's pixels, or the picture's own pixels in an image or video scene.
function annotations(list, layer, ctx, map) {
  const { theme, u, W, H } = ctx;
  const svg = s("svg", { width: W, height: H, viewBox: `0 0 ${W} ${H}`, style: "position:absolute;inset:0;overflow:visible;pointer-events:none" }, layer);
  const items = [];
  (list ?? []).forEach((a, i) => {
    const color = a.color ?? theme.accent;
    const at = ctx.time(a.at ?? `+${0.4 + i * 0.5}s`);
    const until = a.until != null ? ctx.time(a.until) : Infinity;
    const P = (x, y) => map(Number(x), Number(y));
    const sw = (a.width ?? 0.7) * u;
    const draw = (el) => {
      el.setAttribute("pathLength", "1");
      el.setAttribute("stroke-dasharray", "1");
      return el;
    };
    if (a.type === "arrow") {
      const [x1, y1] = P(a.from[0], a.from[1]);
      const [x2, y2] = P(a.to[0], a.to[1]);
      const mx = (x1 + x2) / 2 + (y2 - y1) * (a.curve ?? 0.2);
      const my = (y1 + y2) / 2 - (x2 - x1) * (a.curve ?? 0.2);
      const path = draw(s("path", { d: `M${x1} ${y1} Q${mx} ${my} ${x2} ${y2}`, fill: "none", stroke: color, "stroke-width": sw, "stroke-linecap": "round" }, svg));
      const ang = Math.atan2(y2 - my, x2 - mx);
      const L = u * 3;
      const head = s("path", { d: `M${x2 - L * Math.cos(ang - 0.45)} ${y2 - L * Math.sin(ang - 0.45)} L${x2} ${y2} L${x2 - L * Math.cos(ang + 0.45)} ${y2 - L * Math.sin(ang + 0.45)}`, fill: "none", stroke: color, "stroke-width": sw, "stroke-linecap": "round", "stroke-linejoin": "round" }, svg);
      items.push((t) => {
        const q = E.inOut(clamp((t - at) / 0.5));
        path.setAttribute("stroke-dashoffset", String(1 - q));
        head.style.opacity = q >= 0.95 && t < until ? "1" : "0";
        path.style.opacity = t < until ? "1" : "0";
      });
      if (a.text) labelAt(a.text, x1, y1, a, at, until);
    } else if (a.type === "circle" || a.type === "box" || a.type === "highlight" || a.type === "underline") {
      const [x, y] = P(a.x, a.y);
      const [x2, y2] = P(Number(a.x) + Number(a.w ?? 0), Number(a.y) + Number(a.h ?? 0));
      const w = Math.max(u, x2 - x);
      const hh = Math.max(u, y2 - y);
      const pad = (a.pad ?? 1.2) * u;
      let el;
      if (a.type === "circle") el = draw(s("ellipse", { cx: x + w / 2, cy: y + hh / 2, rx: w / 2 + pad * 1.6, ry: hh / 2 + pad * 1.6, fill: "none", stroke: color, "stroke-width": sw }, svg));
      else if (a.type === "box") el = draw(s("rect", { x: x - pad, y: y - pad, width: w + pad * 2, height: hh + pad * 2, rx: u * 1.2, fill: "none", stroke: color, "stroke-width": sw }, svg));
      else if (a.type === "underline") el = draw(s("path", { d: `M${x} ${y + hh + pad * 0.6} Q${x + w / 2} ${y + hh + pad * 1.4} ${x + w} ${y + hh + pad * 0.4}`, fill: "none", stroke: color, "stroke-width": sw, "stroke-linecap": "round" }, svg));
      else {
        el = s("rect", { x: x - pad * 0.4, y: y - pad * 0.2, width: w + pad * 0.8, height: hh + pad * 0.4, fill: color, opacity: 0.35, rx: u * 0.4 }, svg);
        el.style.mixBlendMode = "multiply";
      }
      items.push((t) => {
        const q = E.inOut(clamp((t - at) / 0.55));
        if (a.type === "highlight") {
          el.setAttribute("width", String(Math.max(0, (w + pad * 0.8) * q)));
        } else el.setAttribute("stroke-dashoffset", String(1 - q));
        el.style.opacity = t < until ? (a.type === "highlight" ? "0.35" : "1") : "0";
      });
      if (a.text) labelAt(a.text, x + w / 2, a.type === "underline" ? y + hh + pad * 3 : y - pad * 2, { ...a, place: a.place ?? (a.type === "underline" ? "below" : "above") }, at + 0.25, until);
    } else if (a.type === "spotlight") {
      const [x, y] = P(a.x, a.y);
      const [x2, y2] = P(Number(a.x) + Number(a.w ?? 0), Number(a.y) + Number(a.h ?? 0));
      const dim = h("div", "", layer);
      const r = Math.max(x2 - x, y2 - y) / 2 + u * 3;
      dim.style.cssText = `position:absolute;inset:0;background:radial-gradient(circle ${r}px at ${(x + x2) / 2}px ${(y + y2) / 2}px, transparent 96%, rgba(0,0,0,${a.amount ?? 0.65}) 100%)`;
      items.push((t) => (dim.style.opacity = t < until ? E.out(clamp((t - at) / 0.4)).toFixed(3) : "0"));
      if (a.text) labelAt(a.text, (x + x2) / 2, y - u * 4, a, at + 0.2, until);
    } else if (a.type === "label") {
      const [x, y] = P(a.x, a.y);
      labelAt(a.text ?? "", x, y, { ...a, place: a.place ?? "center" }, at, until);
    } else if (a.type === "number") {
      const [x, y] = P(a.x, a.y);
      const b = h("div", "", layer, String(a.text ?? i + 1));
      b.style.cssText = `position:absolute;left:${x}px;top:${y}px;width:${u * 5}px;height:${u * 5}px;margin:${-u * 2.5}px 0 0 ${-u * 2.5}px;border-radius:50%;background:${color};color:${theme.bg};font:700 ${u * 2.6}px ${theme.font};display:flex;align-items:center;justify-content:center`;
      items.push((t) => applyLook(b, t < until ? ENTER.pop(clamp((t - at) / 0.4)) : { o: 0 }));
    } else throw new Error(`annotation "${a.type}" doesn't exist: use arrow, circle, box, underline, highlight, spotlight, label or number`);
  });
  function labelAt(text, x, y, a, at, until) {
    const b = h("div", "", layer, text);
    const place = a.place ?? "above";
    b.style.cssText = `position:absolute;left:${x}px;top:${y}px;white-space:nowrap;padding:${u * 0.8}px ${u * 1.6}px;border-radius:${u * 1}px;background:${a.color ?? theme.accent};color:${a.textColor ?? theme.bg};font:700 ${u * (a.size ?? 2.6)}px ${theme.font};transform-origin:50% 100%`;
    const tx = place === "left" ? "-100%" : place === "right" ? "0" : "-50%";
    const ty = place === "below" ? "0" : place === "center" ? "-50%" : "-100%";
    b.style.translate = `${tx} ${ty}`;
    items.push((t) => applyLook(b, t < until ? ENTER.pop(clamp((t - at) / 0.4)) : { o: 0 }));
  }
  return (t) => items.forEach((f) => f(t));
}

// ---------------------------------------------------------------- scenes

// Each layout builds its elements in `el` and returns update(t) (t the video's time).
const LAYOUTS = {
  title(sc, el, ctx) {
    const { u, theme } = ctx;
    const parts = [];
    if (sc.kicker) parts.push(["kicker", new Txt(el, sc.kicker, { enter: "tracking", cls: "kicker", by: "line" }, theme, ctx.seed + "k")]);
    const tH = ctx.innerH * (sc.subtitle || sc.kicker ? 0.62 : 0.85);
    const title = new Txt(el, sc.title ?? sc.text ?? "", { enter: sc.enter ?? ctx.enter, cls: "display" + (theme.italicDisplay ? " it" : ""), stagger: sc.stagger, box: [ctx.innerW, Math.min(tH, ctx.innerW * 1.1)], balance: sc.balance }, theme, ctx.seed);
    title.el.style.color = sc.color ?? "";
    parts.push(["title", title]);
    if (sc.subtitle) parts.push(["sub", new Txt(el, sc.subtitle, { enter: "fade", cls: "sub", by: "line" }, theme, ctx.seed + "s")]);
    ctx.fitLater(() => {
      fit(title.el, ctx.innerW, Math.min(tH, ctx.innerW * 1.1), u * (sc.size ?? 40));
    });
    const at = ctx.from + (sc.delay != null ? ctx.dur(sc.delay) : 0.05);
    title.schedule(at, sc.every ? ctx.every(sc.every) : null);
    const kick = parts.find((p) => p[0] === "kicker")?.[1];
    kick?.schedule(at - 0.05);
    const sub = parts.find((p) => p[0] === "sub")?.[1];
    sub?.schedule(sc.subtitleAt != null ? ctx.time(sc.subtitleAt) : Math.max(...title.starts) + 0.35);
    return (t) => parts.forEach(([, p]) => p.update(t, ctx.exitAt));
  },

  words(sc, el, ctx) {
    // kinetic type: one word (or phrase) at a time on the music, big
    const { u, theme } = ctx;
    // (composed, as Txt measures them, so the probe below measures what's shown)
    const words = (Array.isArray(sc.words) ? sc.words : String(sc.text ?? "").split(/\s+/).filter(Boolean)).map((w) => String(w).normalize("NFC"));
    const times = ctx.every(sc.every ?? "beat");
    const mode = sc.mode ?? "replace";
    const enter = sc.enter ?? ctx.enter ?? "slam";
    // invert: the frame fills with the accent and the word goes dark, on these words ("bars": the
    // ones on a downbeat; or their numbers, from 1)
    const inv = h("div", "", el);
    inv.style.cssText = `position:absolute;inset:-6%;background:${sc.invertColor ?? theme.accent};visibility:hidden`;
    const box = h("div", "", el);
    box.style.cssText = "position:relative;width:100%;height:100%;display:flex;flex-direction:column;align-items:inherit;justify-content:center";
    const style = sc.style ?? (mode === "replace" ? "echo" : "plain");
    const wBox = [ctx.innerW, mode === "replace" ? Math.min(ctx.innerH * 0.5, ctx.innerW * 0.9) : (ctx.innerH / Math.max(1, words.length)) * 0.95];
    const echoes = [];
    // (stacked at one size, the smallest item's: the others take no more lines than that size needs,
    // not a break of their own to be bigger than they'll be shown)
    let atLeast = 0;
    if (mode !== "replace" && sc.sameSize !== false && sc.balance !== false) {
      const probe = h("div", "txt display" + (theme.italicDisplay ? " it" : ""), box);
      // (each item at the size its best way of breaking gives, as Txt will pick it)
      const shown = (w) => {
        probe.classList.toggle("acc", ACCENTED.test(String(w).toUpperCase()));
        return lineChoices(w, probe, wBox[0], wBox[1]).reduce((a, b) => (b.size > a.size ? b : a)).raw;
      };
      atLeast = Math.min(u * (sc.size ?? 18), ...words.map(shown));
      probe.remove();
    }
    const items = words.map((w, i) => {
      // (one at a time, centred: no padding, which would move it off the centre)
      const t = new Txt(box, w, { enter, cls: "display" + (theme.italicDisplay ? " it" : ""), by: "line", box: wBox, atLeast, balance: sc.balance, ends: mode === "replace" ? { top: false, bottom: false } : null }, theme, ctx.seed + i);
      if (mode === "replace") t.el.style.cssText += ";position:absolute;left:0;right:0;top:50%;translate:0 -50%";
      if (sc.colors) t.el.style.color = sc.colors[i % sc.colors.length];
      else if (sc.alternate !== false && mode === "replace" && i % 2 === 1) t.el.style.color = theme.accent;
      // (the word itself is solid unless an outline is asked for: its echoes are the outlines)
      if (style === "outline") {
        t.el.style.color = "transparent";
        t.el.style.webkitTextStroke = `${Math.max(2, u * 0.35)}px ${theme.fg}`;
      }
      if (style === "box") {
        t.el.style.cssText += `;background:${theme.fg};color:${theme.bg};padding-left:.12em;padding-right:.12em;width:fit-content;justify-self:center;margin:0 auto`;
      }
      if (style === "echo" && mode === "replace") {
        // outlined copies above and below, fainter away from the word
        for (const k of [-3, -2, -1, 1, 2, 3]) {
          const e = h("div", "txt display" + (theme.italicDisplay ? " it" : ""), box);
          e.textContent = unstar(w).split(/\s+/).length > 1 ? "" : unstar(w);
          e.style.cssText = `position:absolute;left:0;right:0;top:50%;white-space:nowrap;color:transparent;-webkit-text-stroke:${Math.max(2, u * 0.3)}px ${theme.fg};opacity:0;visibility:hidden`;
          echoes.push({ e, k, i, t });
        }
      }
      return t;
    });
    // (stacked, one item's last line sits on the next one's first: they're spaced as lines too)
    // (their padding only above the first and below the last: between them the leading has room;
    // not for items at sizes of their own, in boxes (the ink stays in its box) or at a leading of
    // the composition's css (line-height: normal): each keeps its own padding)
    if (mode !== "replace" && sc.sameSize !== false && style !== "box" && items.every((t) => t.ink && Number.isFinite(t.base))) {
      const lh = leadingFor(items.flatMap((t) => t.ink), Math.max(...items.map((t) => t.lh)));
      items.forEach((t, i) => t.setLeading(lh, t.base, { top: i === 0, bottom: i === items.length - 1 }));
    }
    ctx.fitLater(() => {
      for (const t of items) fit(t.el, wBox[0], wBox[1], u * (sc.size ?? (mode === "replace" ? 90 : 18)));
      if (sc.sameSize !== false && mode !== "replace") {
        const min = Math.min(...items.map((t) => parseFloat(t.el.style.fontSize)));
        for (const t of items) t.el.style.fontSize = min + "px";
      }
      // (the echoes padded as their word is, so they centre on the same line)
      for (const x of echoes) {
        x.e.style.fontSize = x.t.el.style.fontSize;
        x.e.style.paddingTop = x.t.el.style.paddingTop;
        x.e.style.paddingBottom = x.t.el.style.paddingBottom;
      }
    });
    items.forEach((t, i) => t.schedule(times[Math.min(i, times.length - 1)] ?? ctx.from + i * ctx.g.bi));
    const inverted = (i) => {
      const v = sc.invert;
      if (!v) return false;
      if (v === "bars" || v === "downbeats") return ctx.g.downs.some((d) => Math.abs(d - items[i].starts[0] - (LEAD[enter] ?? 0)) < 0.05);
      if (Array.isArray(v)) return v.includes(i + 1);
      if (v === "all") return true;
      if (v === "alternate") return i % 2 === 1;
      return false;
    };
    const invs = items.map((_, i) => inverted(i));
    const colors = items.map((it) => it.el.style.color);
    return (t) => {
      let cur = -1;
      items.forEach((it, i) => {
        if (mode === "replace") {
          const next = items[i + 1];
          const gone = next && t >= next.starts[0];
          const on = t >= it.starts[0] && !gone;
          it.el.style.visibility = on ? "visible" : "hidden";
          if (on) cur = i;
        } else if (t >= it.starts[0]) cur = i;
        it.update(t, ctx.exitAt);
      });
      const iv = cur >= 0 && invs[cur];
      inv.style.visibility = iv ? "visible" : "hidden";
      items.forEach((it, i) => {
        if (it.el.style.webkitTextStroke && it.el.style.color === "transparent") return;
        it.el.style.color = iv && i === cur ? theme.bg : colors[i];
      });
      for (const x of echoes) {
        const on = x.i === cur && mode === "replace";
        x.e.style.visibility = on ? "visible" : "hidden";
        if (!on) continue;
        // (they spread from 60% of their place as the word lands, already showing)
        const q = E.outExpo(clamp((t - items[x.i].starts[0] - (LEAD[enter] ?? 0) - 0.03 * Math.abs(x.k)) / 0.4));
        const lh = parseFloat(x.e.style.fontSize) * 0.88;
        x.e.style.transform = `translateY(-50%) translateY(${(x.k * lh * (0.6 + 0.4 * q)).toFixed(1)}px)`;
        x.e.style.opacity = ((0.4 + 0.6 * q) * [0.5, 0.28, 0.12][Math.abs(x.k) - 1]).toFixed(3);
        x.e.style.webkitTextStrokeColor = iv ? theme.bg : theme.fg;
      }
    };
  },

  text(sc, el, ctx) {
    const { u, theme } = ctx;
    const box = [ctx.innerW, Math.min(ctx.innerH * 0.8, ctx.innerW * 1.25)];
    const tx = new Txt(el, sc.text ?? "", { enter: sc.enter ?? ctx.enter, cls: sc.big === false ? "body" : "display" + (theme.italicDisplay ? " it" : ""), stagger: sc.stagger, box: sc.big === false ? null : box, balance: sc.balance, css: sc.upper === false ? { textTransform: "none" } : null }, theme, ctx.seed);
    ctx.fitLater(() => fit(tx.el, box[0], box[1], u * (sc.size ?? 40)));
    tx.schedule(ctx.from + 0.05, sc.every ? ctx.every(sc.every) : null);
    return (t) => tx.update(t, ctx.exitAt);
  },

  list(sc, el, ctx) {
    const { u, theme } = ctx;
    el.classList.add(sc.align === "center" ? "al-center" : "al-left");
    const ups = [];
    let tt;
    if (sc.title) {
      tt = heading(el, sc.title, ctx, u * (sc.titleSize ?? (ctx.H > ctx.W ? 11 : 8)), ctx.innerH * 0.4);
      tt.el.style.marginBottom = u * 2 + "px";
      tt.schedule(ctx.from + 0.05);
      ups.push((t) => tt.update(t, ctx.exitAt));
    }
    // (the first item a beat after the title)
    const times = ctx.slots((sc.items ?? []).length, sc.every ?? "bar", sc.title ? ctx.g.bi * 0.9 : 0);
    // (big in a tall frame: a phone shows it small)
    let size = u * (sc.size ?? (ctx.H > ctx.W ? 6.2 : 3.8));
    const ul = h("div", "", el);
    ul.style.cssText = `display:flex;flex-direction:column;gap:${u * 2.2}px;width:100%`;
    (sc.items ?? []).forEach((it, i) => {
      const row = h("div", "", ul);
      row.style.cssText = `display:flex;align-items:center;gap:.6em`;
      const mark = h("div", "", row, sc.numbered === false ? "" : String(i + 1).padStart(2, "0"));
      mark.style.cssText = `flex:none;font:700 .62em ${theme.mono};color:${theme.bg};background:${theme.accent};border-radius:.42em;min-width:2.5em;height:2.5em;display:flex;align-items:center;justify-content:center`;
      const label = h("div", "body", row);
      richText(label, String(it), "line", theme);
      label.style.fontSize = "1em";
      label.style.fontWeight = "600";
      const at = times[i] ?? times[times.length - 1] + (i - times.length + 1) * ctx.g.bi;
      ups.push((t) => {
        applyLook(row, { ...ENTER[sc.enter ?? "left"](clamp((t - at) / 0.5)) }, {});
        row.style.fontSize = size + "px";
      });
    });
    ctx.fitLater(() => {
      // the list fits the frame: rows shrink together
      const rows = [...ul.children];
      const set = () => rows.forEach((r) => (r.style.fontSize = size + "px"));
      set();
      // (in the height the title leaves: its own, its margin and the gap under it)
      const room = ctx.innerH * 0.97 - (tt ? tt.el.offsetHeight + u * 2 + u * 2.4 : 0);
      while ((ul.scrollHeight > room || ul.scrollWidth > ctx.innerW + 1) && size > u * 1.6) {
        size *= 0.92;
        set();
      }
    });
    return (t) => ups.forEach((f) => f(t));
  },

  stat(sc, el, ctx) {
    const { u, theme } = ctx;
    const stats = sc.stats ?? [{ value: sc.value, label: sc.label, prefix: sc.prefix, suffix: sc.suffix, decimals: sc.decimals }];
    const row = h("div", "", el);
    row.style.cssText = `display:flex;gap:${u * 6}px;align-items:flex-end;justify-content:center;flex-wrap:wrap;width:100%`;
    const times = ctx.every(sc.every ?? "bar");
    const ups = stats.map((st, i) => {
      const col = h("div", "", row);
      col.style.cssText = "display:flex;flex-direction:column;align-items:center";
      const num = h("div", "display", col);
      num.style.cssText = `font-size:${u * (sc.size ?? (stats.length > 1 ? 13 : 24))}px;color:${i % 2 ? theme.accent2 : theme.accent};font-variant-numeric:tabular-nums;line-height:1`;
      const lab = h("div", "sub", col, st.label ?? "");
      lab.style.marginTop = u * 1.4 + "px";
      const at = times[i] ?? ctx.from;
      const count = ctx.dur(sc.count ?? "2 beats");
      const fmt = new Intl.NumberFormat(sc.locale ?? "en-US", { maximumFractionDigits: st.decimals ?? 0, minimumFractionDigits: st.decimals ?? 0 });
      const v = Number(st.value ?? 0);
      return (t) => {
        const q = E.outExpo(clamp((t - at) / count));
        num.textContent = (st.prefix ?? "") + fmt.format(v * q) + (st.suffix ?? "");
        applyLook(col, ENTER.rise(clamp((t - at) / 0.5)));
      };
    });
    ctx.fitLater(() => {
      ups.forEach((f) => f(1e9));
      for (const n of row.querySelectorAll(".display")) fit(n, ctx.innerW / stats.length, ctx.innerH * 0.6, parseFloat(n.style.fontSize));
    });
    let tt;
    if (sc.title) {
      tt = new Txt(el, sc.title, { enter: "fade", cls: "sub", by: "line" }, theme, ctx.seed);
      el.insertBefore(tt.el, row);
      tt.schedule(ctx.from);
    }
    return (t) => {
      ups.forEach((f) => f(t));
      tt?.update(t, ctx.exitAt);
    };
  },

  chart(sc, el, ctx) {
    const { u, theme } = ctx;
    const data = sc.data ?? [];
    const max = Math.max(...data.map((d) => Number(d.value) || 0), 1);
    const type = sc.type ?? "bar";
    let tt;
    if (sc.title) {
      // (in the height the chart leaves it: its box is 62% of the frame's)
      tt = heading(el, sc.title, ctx, u * (sc.titleSize ?? 6.5), ctx.innerH * 0.38 - u * 2.4 - u);
      tt.schedule(ctx.from + 0.05);
    }
    const times = ctx.every(sc.every ?? "beat", sc.title ? 1 : 0);
    const box = h("div", "", el);
    const bw = ctx.innerW;
    const bh = ctx.innerH * (sc.title ? 0.62 : 0.8);
    box.style.cssText = `position:relative;width:${bw}px;height:${bh}px`;
    const colors = sc.colors ?? [theme.accent, theme.accent2, theme.accent3, theme.fg];
    const ups = [];
    const fmt = (v) => (sc.prefix ?? "") + new Intl.NumberFormat("en-US", { maximumFractionDigits: sc.decimals ?? 0 }).format(v) + (sc.suffix ?? "");
    if (type === "bar") {
      const n = data.length;
      const gap = bw * 0.04;
      const w = (bw - gap * (n - 1)) / n;
      data.forEach((d, i) => {
        const col = h("div", "", box);
        col.style.cssText = `position:absolute;bottom:${u * 5}px;left:${i * (w + gap)}px;width:${w}px;height:${bh - u * 12}px;display:flex;flex-direction:column;justify-content:flex-end;align-items:center`;
        const val = h("div", "", col);
        val.style.cssText = `font:700 ${u * 3.2}px ${theme.font};margin-bottom:${u}px;color:${theme.fg}`;
        const bar = h("div", "", col);
        bar.style.cssText = `width:100%;border-radius:${u}px ${u}px 0 0;background:${d.color ?? colors[i % colors.length]};transform-origin:50% 100%`;
        const lab = h("div", "", box, d.label ?? "");
        lab.style.cssText = `position:absolute;bottom:0;left:${i * (w + gap)}px;width:${w}px;text-align:center;font:600 ${u * 2.4}px ${theme.font};color:${theme.muted}`;
        const at = times[i] ?? ctx.from;
        const full = ((Number(d.value) || 0) / max) * (bh - u * 18);
        ups.push((t) => {
          const q = E.outExpo(clamp((t - at) / 0.7));
          bar.style.height = full + "px";
          bar.style.transform = `scaleY(${q.toFixed(4)})`;
          val.textContent = fmt((Number(d.value) || 0) * q);
          val.style.opacity = q > 0 ? "1" : "0";
          lab.style.opacity = clamp((t - at) / 0.3).toFixed(2);
        });
      });
    } else if (type === "line") {
      const svg = s("svg", { width: bw, height: bh, viewBox: `0 0 ${bw} ${bh}` }, box);
      const pts = data.map((d, i) => [u * 4 + (i / Math.max(1, data.length - 1)) * (bw - u * 8), bh - u * 8 - ((Number(d.value) || 0) / max) * (bh - u * 16)]);
      const dpath = pts.map((p, i) => (i ? "L" : "M") + p[0].toFixed(1) + " " + p[1].toFixed(1)).join("");
      const area = s("path", { d: dpath + `L${pts[pts.length - 1][0]} ${bh - u * 8}L${pts[0][0]} ${bh - u * 8}Z`, fill: colors[0], opacity: 0.15 }, svg);
      const line = s("path", { d: dpath, fill: "none", stroke: colors[0], "stroke-width": u * 0.8, "stroke-linecap": "round", "stroke-linejoin": "round", pathLength: 1, "stroke-dasharray": 1 }, svg);
      const dots = pts.map((p, i) => {
        const c = s("circle", { cx: p[0], cy: p[1], r: u * 1.2, fill: theme.bg, stroke: colors[0], "stroke-width": u * 0.6 }, svg);
        const lab = s("text", { x: p[0], y: bh - u * 2, "text-anchor": "middle", fill: theme.muted, "font-size": u * 2.3, "font-family": theme.font }, svg);
        lab.textContent = data[i].label ?? "";
        const val = s("text", { x: p[0], y: p[1] - u * 2.5, "text-anchor": "middle", fill: theme.fg, "font-size": u * 2.8, "font-weight": 700, "font-family": theme.font }, svg);
        val.textContent = fmt(Number(data[i].value) || 0);
        return { c, lab, val };
      });
      const a = times[0] ?? ctx.from;
      const b = times[Math.max(0, data.length - 1)] ?? a + 2;
      ups.push((t) => {
        const q = clamp((t - a) / Math.max(0.3, b - a + 0.3));
        line.setAttribute("stroke-dashoffset", String(1 - q));
        area.style.opacity = String(0.15 * q);
        dots.forEach((d, i) => {
          const on = q >= i / Math.max(1, data.length - 1) - 0.001;
          d.c.style.opacity = d.val.style.opacity = d.lab.style.opacity = on ? "1" : "0";
        });
      });
    } else if (type === "donut" || type === "pie") {
      const total = data.reduce((s2, d) => s2 + (Number(d.value) || 0), 0) || 1;
      const R = Math.min(bw, bh) * 0.36;
      const ring = h("div", "", box);
      ring.style.cssText = `position:absolute;left:${bw / 2 - R}px;top:${bh / 2 - R}px;width:${R * 2}px;height:${R * 2}px;border-radius:50%`;
      const hole = h("div", "", box);
      hole.style.cssText = `position:absolute;left:${bw / 2 - R * 0.62}px;top:${bh / 2 - R * 0.62}px;width:${R * 1.24}px;height:${R * 1.24}px;border-radius:50%;background:${type === "pie" ? "transparent" : theme.bg};display:flex;align-items:center;justify-content:center;font:700 ${u * 6}px ${theme.display};color:${theme.fg}`;
      hole.textContent = sc.center ?? "";
      const legend = h("div", "", box);
      legend.style.cssText = `position:absolute;left:0;right:0;bottom:${-u * 2}px;display:flex;gap:${u * 3}px;justify-content:center;flex-wrap:wrap;font:600 ${u * 2.4}px ${theme.font};color:${theme.muted}`;
      data.forEach((d, i) => {
        const l = h("span", "", legend, `■ ${d.label ?? ""} ${Math.round(((Number(d.value) || 0) / total) * 100)}%`);
        l.style.color = d.color ?? colors[i % colors.length];
      });
      const a = times[0] ?? ctx.from;
      ups.push((t) => {
        const q = E.inOut(clamp((t - a) / ctx.dur(sc.count ?? "2 beats")));
        let acc = 0;
        const stops = [];
        data.forEach((d, i) => {
          const sweep = ((Number(d.value) || 0) / total) * 360 * q;
          stops.push(`${d.color ?? colors[i % colors.length]} ${acc}deg ${acc + sweep}deg`);
          acc += sweep;
        });
        stops.push(`color-mix(in srgb, ${theme.fg} 8%, transparent) ${acc}deg 360deg`);
        ring.style.background = `conic-gradient(${stops.join(",")})`;
        legend.style.opacity = q.toFixed(2);
      });
    } else throw new Error(`chart type "${type}" doesn't exist: use bar, line, donut or pie`);
    return (t) => {
      tt?.update(t, ctx.exitAt);
      ups.forEach((f) => f(t));
    };
  },

  quote(sc, el, ctx) {
    const { u, theme } = ctx;
    const mark = h("div", "display", el, "“");
    mark.style.cssText = `font-family:${SERIF};font-size:${u * 22}px;line-height:.6;color:${theme.accent};height:${u * 9}px`;
    const q = new Txt(el, sc.text ?? "", { enter: sc.enter ?? "fade", cls: "display it", wrap: true, css: { fontFamily: sc.serif === false ? "" : SERIF, fontStyle: "italic", textTransform: "none", lineHeight: "1.12", letterSpacing: "-0.01em", whiteSpace: "normal" } }, theme, ctx.seed);
    q.el.querySelectorAll(".ln").forEach((l) => (l.style.whiteSpace = "normal"));
    const by = sc.author ? new Txt(el, "— " + sc.author, { enter: "fade", cls: "sub", by: "line" }, theme, ctx.seed + "a") : null;
    ctx.fitLater(() => fit(q.el, ctx.innerW, ctx.innerH * 0.6, u * (sc.size ?? 7.5)));
    q.schedule(ctx.from + 0.2, sc.every ? ctx.every(sc.every) : null);
    by?.schedule(Math.max(...q.starts) + 0.6);
    return (t) => {
      applyLook(mark, ENTER.pop(clamp((t - ctx.from) / 0.5)));
      q.update(t, ctx.exitAt);
      by?.update(t, ctx.exitAt);
    };
  },

  image(sc, el, ctx) {
    return media(sc, el, ctx, false);
  },
  video(sc, el, ctx) {
    return media(sc, el, ctx, true);
  },

  split(sc, el, ctx) {
    const { u, theme, W, H } = ctx;
    const wide = W >= H;
    el.style.flexDirection = wide ? (sc.flip ? "row-reverse" : "row") : "column";
    el.style.alignItems = "center";
    const pic = h("div", "", el);
    pic.style.cssText = `flex:none;${wide ? `width:${ctx.innerW * 0.5}px;height:${ctx.innerH}px` : `width:${ctx.innerW}px;height:${ctx.innerH * 0.48}px`};border-radius:${u * 2}px;overflow:hidden;position:relative;background:${theme.bg2}`;
    const img = h("img", "", pic);
    img.src = sc.image ?? sc.src ?? "";
    img.style.cssText = `width:100%;height:100%;object-fit:${sc.fit ?? "cover"}`;
    const col = h("div", "", el);
    col.style.cssText = `display:flex;flex-direction:column;gap:${u * 2}px;align-items:flex-start;text-align:left;flex:1;min-width:0`;
    const ups = [];
    if (sc.kicker) {
      const k = new Txt(col, sc.kicker, { enter: "tracking", cls: "kicker", by: "line" }, theme, ctx.seed + "k").schedule(ctx.from + 0.2);
      ups.push((t) => k.update(t, ctx.exitAt));
    }
    const tt = new Txt(col, sc.title ?? "", { enter: ctx.enter, cls: "display", wrap: true, css: { whiteSpace: "normal" } }, theme, ctx.seed);
    tt.el.querySelectorAll(".ln").forEach((l) => (l.style.whiteSpace = "normal"));
    tt.schedule(ctx.from + 0.3);
    ups.push((t) => tt.update(t, ctx.exitAt));
    if (sc.text) {
      const b = new Txt(col, sc.text, { enter: "fade", cls: "body", by: "line" }, theme, ctx.seed + "b");
      b.el.style.color = theme.muted;
      b.el.querySelectorAll(".ln").forEach((l) => (l.style.whiteSpace = "normal"));
      b.schedule(ctx.from + 0.8);
      ups.push((t) => b.update(t, ctx.exitAt));
    }
    ctx.fitLater(() => fit(tt.el, wide ? ctx.innerW * 0.45 : ctx.innerW, ctx.innerH * 0.3, u * (sc.size ?? 8)));
    const imgAt = ctx.from;
    return (t) => {
      const q = E.outExpo(clamp((t - imgAt) / 0.8));
      pic.style.clipPath = `inset(0 ${((1 - q) * 100).toFixed(2)}% 0 0 round ${u * 2}px)`;
      img.style.transform = `scale(${(1.15 - 0.15 * q + (t - imgAt) * 0.01).toFixed(4)})`;
      ups.forEach((f) => f(t));
    };
  },

  code(sc, el, ctx) {
    const { u, theme } = ctx;
    el.classList.add("al-left");
    let tt;
    if (sc.title) {
      tt = heading(el, sc.title, ctx, u * 6);
      tt.schedule(ctx.from + 0.05);
    }
    const win = h("div", "card", el);
    win.style.cssText += `;width:100%;background:#0d1117;color:#e6edf3;text-align:left;box-shadow:0 ${u * 2}px ${u * 6}px rgba(0,0,0,.4)`;
    const dots = h("div", "", win);
    dots.style.cssText = `display:flex;gap:${u * 1}px;margin-bottom:${u * 2}px`;
    for (const c of ["#ff5f57", "#febc2e", "#28c840"]) h("span", "", dots).style.cssText = `width:${u * 1.4}px;height:${u * 1.4}px;border-radius:50%;background:${c}`;
    const pre = h("pre", "mono", win);
    pre.style.cssText = `font-size:${u * (sc.size ?? 2.6)}px;line-height:1.5;white-space:pre-wrap`;
    const code = String(sc.code ?? "");
    // a small highlighter: strings, comments, keywords, numbers
    const KW = /\b(const|let|var|function|return|if|else|for|while|import|from|export|default|class|new|async|await|def|fn|pub|struct|impl|type|interface|package|func|go|true|false|null|nil|None|self|this)\b/;
    const spans = [];
    const re = /(\/\/[^\n]*|#[^\n]*|"(?:[^"\\]|\\.)*"|'(?:[^'\\]|\\.)*'|`[^`]*`|\b\d+(?:\.\d+)?\b|\b\w+\b|\s+|.)/g;
    let m;
    while ((m = re.exec(code))) {
      const tok = m[1];
      const sp = h("span", "", pre, tok);
      sp.style.color = /^(\/\/|#)/.test(tok) ? "#8b949e" : /^["'`]/.test(tok) ? "#a5d6ff" : /^\d/.test(tok) ? "#79c0ff" : KW.test(tok) && /^\w+$/.test(tok) ? theme.accent : "";
      spans.push([sp, tok]);
    }
    const total = code.length;
    const a = ctx.from + 0.4;
    const cps = sc.speed ?? Math.max(30, total / Math.max(0.5, ctx.dur(sc.typeFor ?? "4 bars")));
    const caret = h("span", "", pre, "▍");
    caret.style.color = theme.accent;
    return (t) => {
      tt?.update(t, ctx.exitAt);
      applyLook(win, ENTER.rise(clamp((t - ctx.from) / 0.5)));
      let n = Math.floor((t - a) * cps);
      for (const [sp, tok] of spans) {
        if (n >= tok.length) {
          sp.textContent = tok;
          n -= tok.length;
        } else {
          sp.textContent = n > 0 ? tok.slice(0, n) : "";
          n = 0;
        }
      }
      caret.style.opacity = Math.floor(t * 2) % 2 === 0 || (t - a) * cps < total ? "1" : "0";
      spans.length && pre.append(caret);
    };
  },

  cards(sc, el, ctx) {
    const { u, theme, W, H } = ctx;
    let tt;
    if (sc.title) {
      tt = heading(el, sc.title, ctx, u * (sc.titleSize ?? 7));
      tt.schedule(ctx.from + 0.05);
    }
    const items = sc.items ?? [];
    const cols = sc.columns ?? (W >= H ? Math.min(items.length, 3) : Math.min(items.length, 2) > 2 ? 2 : 1);
    const grid = h("div", "", el);
    grid.style.cssText = `display:grid;grid-template-columns:repeat(${cols},1fr);gap:${u * 2.4}px;width:100%`;
    const times = ctx.every(sc.every ?? "beat", sc.title ? 1 : 0);
    const ups = items.map((it, i) => {
      const c = h("div", "card", grid);
      c.style.textAlign = "left";
      c.style.background = `color-mix(in srgb, ${theme.fg} 7%, transparent)`;
      c.style.borderTop = `${u * 0.6}px solid ${[theme.accent, theme.accent2, theme.accent3][i % 3]}`;
      const ti = h("div", "", c, typeof it === "string" ? it : it.title ?? "");
      ti.style.cssText = `font:700 ${u * 3.4}px ${theme.font};margin-bottom:${u}px;letter-spacing:-.01em`;
      if (it.text) {
        const tx = h("div", "", c, it.text);
        tx.style.cssText = `font:400 ${u * 2.5}px/1.35 ${theme.font};color:${theme.muted}`;
      }
      const at = times[i] ?? ctx.from + i * 0.15;
      return (t) => applyLook(c, ENTER[sc.enter ?? "pop"](clamp((t - at) / 0.5)));
    });
    return (t) => {
      tt?.update(t, ctx.exitAt);
      ups.forEach((f) => f(t));
    };
  },

  captions(sc, el, ctx) {
    // timed lines (lyrics, a voice-over's words): each from its `at` to the next; its words light up in turn
    const { u, theme } = ctx;
    el.classList.add(sc.position === "center" ? "va-center" : "va-bottom");
    const lines = (sc.lines ?? []).map((l) => (typeof l === "string" ? { text: l } : l));
    const beatsT = ctx.every(sc.every ?? "bar");
    const box = h("div", "", el);
    box.style.cssText = `position:relative;width:100%;min-height:${u * 20}px`;
    const items = lines.map((l, i) => {
      const at = l.at != null ? ctx.time(l.at) : beatsT[i] ?? ctx.from + i * 2;
      const wrap = h("div", "", box);
      wrap.style.cssText = `position:absolute;left:0;right:0;bottom:0;display:flex;justify-content:center`;
      const pill = h("div", "", wrap);
      pill.style.cssText = `padding:${u * 1.2}px ${u * 2.4}px;border-radius:${u * 1.4}px;background:${sc.box === false ? "transparent" : "rgba(0,0,0,.55)"};font:800 ${u * (sc.size ?? 5)}px/1.15 ${theme.font};color:#fff;max-width:100%`;
      const words = String(l.text).split(/\s+/).map((w) => h("span", "", pill, w + " "));
      return { at, wrap, words };
    });
    return (t) => {
      items.forEach((it, i) => {
        const end = items[i + 1]?.at ?? ctx.to;
        const on = t >= it.at && t < end;
        it.wrap.style.visibility = on ? "visible" : "hidden";
        if (!on) return;
        applyLook(it.wrap, ENTER.pop(clamp((t - it.at) / 0.25)));
        const per = (end - it.at) / Math.max(1, it.words.length) / 1.2;
        it.words.forEach((w, k) => (w.style.color = t >= it.at + k * per ? sc.highlight ?? theme.accent3 ?? theme.accent : "#fff"));
      });
    };
  },

  visualizer(sc, el, ctx) {
    const { u, theme, music } = ctx;
    const n = sc.bars ?? 32;
    const style = sc.style ?? "mirror";
    let tt;
    if (sc.title) {
      const vBox = [ctx.innerW, ctx.innerH * 0.28];
      tt = new Txt(el, sc.title, { enter: ctx.enter ?? "slam", cls: "display", box: vBox }, theme, ctx.seed);
      ctx.fitLater(() => fit(tt.el, vBox[0], vBox[1], u * (sc.size ?? 18)));
      tt.schedule(ctx.from + 0.05);
    }
    const box = h("div", "", el);
    const bw = ctx.innerW;
    const bh = ctx.innerH * (sc.title ? 0.45 : 0.7);
    box.style.cssText = `position:relative;width:${bw}px;height:${bh}px`;
    let draw;
    if (style === "circle") {
      const R = Math.min(bw, bh) * 0.28;
      const bars = Array.from({ length: n }, (_, i) => {
        const b = h("div", "", box);
        b.style.cssText = `position:absolute;left:${bw / 2 - u * 0.5}px;top:${bh / 2}px;width:${u}px;border-radius:${u}px;background:${i % 2 ? theme.accent2 : theme.accent};transform-origin:50% 0`;
        return b;
      });
      draw = (t) => {
        const v = bandsAt(music, t, n);
        bars.forEach((b, i) => {
          const len = u * 2 + v[i] * R * 0.9;
          b.style.height = len + "px";
          b.style.transform = `rotate(${(i / n) * 360 + 180}deg) translateY(${R}px)`;
        });
      };
    } else {
      // (thin bars, the foreground's colour with the accent at their tips: two accents in a
      // gradient read as a rainbow)
      const pitch = bw / n;
      const w = pitch * 0.42;
      const gap = pitch - w;
      const bars = Array.from({ length: n }, (_, i) => {
        const b = h("div", "", box);
        b.style.cssText = `position:absolute;bottom:${style === "mirror" ? bh / 2 : 0}px;left:${i * pitch + gap / 2}px;width:${w}px;border-radius:${Math.min(w / 2, u * 0.4)}px;background:linear-gradient(to top, ${theme.fg} 0%, ${theme.fg} 82%, ${theme.accent} 88%)`;
        return b;
      });
      draw = (t) => {
        const v = bandsAt(music, t, n);
        bars.forEach((b, i) => {
          const hh = Math.max(w, v[i] * (style === "mirror" ? bh / 2 : bh));
          b.style.height = hh + "px";
          if (style === "mirror") b.style.transform = `translateY(${hh / 2}px)`;
        });
      };
    }
    return (t) => {
      tt?.update(t, ctx.exitAt);
      draw(t);
    };
  },

  countdown(sc, el, ctx) {
    const { u, theme } = ctx;
    const from = sc.count ?? 3;
    const times = ctx.every(sc.every ?? "beat");
    const num = h("div", "display", el);
    num.style.fontSize = u * (sc.size ?? 40) + "px";
    num.style.lineHeight = "1";
    return (t) => {
      let k = -1;
      for (let i = 0; i < times.length && i <= from; i++) if (t >= times[i]) k = i;
      if (k < 0) return (num.style.opacity = "0");
      num.textContent = k < from ? String(from - k) : sc.go ?? "GO";
      num.style.color = k % 2 ? theme.accent : theme.fg;
      applyLook(num, ENTER.slam(clamp((t - times[k]) / 0.3)));
    };
  },

  outro(sc, el, ctx) {
    const { u, theme } = ctx;
    const ups = [];
    const oBox = [ctx.innerW, Math.min(ctx.innerH * 0.45, ctx.innerW * 0.9)];
    const tt = new Txt(el, sc.title ?? "", { enter: sc.enter ?? ctx.enter ?? "mask", cls: "display" + (theme.italicDisplay ? " it" : ""), box: oBox }, theme, ctx.seed).schedule(ctx.from + 0.05);
    ctx.fitLater(() => fit(tt.el, oBox[0], oBox[1], u * (sc.size ?? 32)));
    ups.push((t) => tt.update(t, null));
    if (sc.subtitle) {
      const sub = new Txt(el, sc.subtitle, { enter: "fade", cls: "sub", by: "line" }, theme, ctx.seed + "s").schedule(ctx.from + 0.6);
      // (read on a phone: bigger in a tall frame)
      if (ctx.H > ctx.W) sub.el.style.fontSize = u * 5.4 + "px";
      ups.push((t) => sub.update(t, null));
    }
    if (sc.cta) {
      const c = h("div", "chip", el, sc.cta);
      c.style.fontSize = u * (ctx.H > ctx.W ? 5.2 : 3.4) + "px";
      c.style.padding = ".45em 1.3em";
      c.style.marginTop = u * 3 + "px";
      ups.push((t) => applyLook(c, ENTER.pop(clamp((t - ctx.from - 1) / 0.45))));
    }
    if (sc.handle) {
      const hd = h("div", "sub", el, sc.handle);
      ups.push((t) => applyLook(hd, ENTER.fade(clamp((t - ctx.from - 1.3) / 0.5))));
    }
    return (t) => ups.forEach((f) => f(t));
  },

  html(sc, el, ctx) {
    // the escape hatch: your own HTML and CSS; update(ctx) sets it for each frame; CSS
    // animations in it run on the video's time (from the scene's start)
    el.innerHTML = sc.html ?? "";
    if (sc.css) h("style", "", el, sc.css);
    if (typeof sc.setup === "function") sc.setup(helpers(ctx, el, ctx.from));
    return (t) => {
      if (typeof sc.update === "function") sc.update(helpers(ctx, el, t));
    };
  },
};

function helpers(ctx, el, t) {
  const lt = t - ctx.from;
  return {
    el,
    t,
    lt,
    p: clamp(lt / Math.max(0.001, ctx.to - ctx.from)),
    dur: ctx.to - ctx.from,
    W: ctx.W,
    H: ctx.H,
    u: ctx.u,
    theme: ctx.theme,
    ease: E,
    clamp,
    lerp,
    $: (sel) => el.querySelector(sel),
    $$: (sel) => [...el.querySelectorAll(sel)],
    beat: (decay) => pulseAt(t, ctx.g.beats, decay ?? 0.18),
    bar: (decay) => pulseAt(t, ctx.g.downs, decay ?? 0.3),
    level: (band) => envAt(ctx.music, band ?? "energy", t),
    bands: (n) => bandsAt(ctx.music, t, n ?? 16),
    time: (x) => ctx.time(x),
    every: (x) => ctx.every(x),
    since: (x) => t - ctx.time(x),
    enter: (node, name, at, d = 0.5) => applyLook(node, (ENTER[name] ?? ENTER.rise)(clamp((t - ctx.time(at)) / d))),
  };
}

// a video scene's frames: a set per clip and trim (the runner extracts them under this key)
export const clipKey = (sc) => `${sc.src}#${(sc.trim ?? []).join(",")}`;

function media(sc, el, ctx, isVideo) {
  const { u, theme, W, H } = ctx;
  const device = sc.device && sc.device !== "none" ? String(sc.device) : null;
  if (device && !["browser", "phone", "window"].includes(device)) throw new Error(`device "${device}" doesn't exist: use browser, phone or window`);
  el.style.padding = sc.full === false || device ? "" : "0";
  // a device: the picture in a window (a browser's bar, a phone's bezel) floating on the background
  const dev = device ? h("div", "", el) : null;
  const frame = h("div", "", dev ?? el);
  const inset = sc.full === false ? ctx.pad : 0;
  frame.style.cssText = `position:absolute;left:${inset}px;top:${inset}px;right:${inset}px;bottom:${inset}px;overflow:hidden;${sc.full === false ? `border-radius:${u * 2}px;box-shadow:0 ${u * 2}px ${u * 6}px rgba(0,0,0,.35)` : ""}`;
  const img = h("img", "", frame);
  img.style.cssText = `position:absolute;left:0;top:0;transform-origin:0 0;background:${theme.bg2}`;
  let fw = W - inset * 2;
  let fh = H - inset * 2;
  const heading = device && sc.title ? new Txt(el, sc.title, { enter: ctx.enter, cls: "display" + (theme.italicDisplay ? " it" : "") }, theme, ctx.seed + "t") : null;
  if (heading) {
    heading.el.style.cssText += `;position:absolute;left:${ctx.pad}px;right:${ctx.pad}px;top:${H > W ? H * 0.1 : ctx.pad}px`;
    heading.schedule(ctx.from + 0.05);
    ctx.ups.push((t) => heading.update(t, ctx.exitAt));
    ctx.fitLater(() => fit(heading.el, W - ctx.pad * 2, u * 18, u * (sc.titleSize ?? 13)));
  }
  // where the device goes, once the picture's size is known
  const placeDevice = (rw, rh) => {
    const bar = device === "browser" ? u * 4.6 : device === "window" ? u * 3.4 : 0;
    const bez = device === "phone" ? u * 1.6 : 0;
    const top = heading ? (H > W ? H * 0.1 : ctx.pad) + u * 22 : ctx.pad;
    const bottom = sc.caption ? u * 16 : ctx.pad;
    const aw = W - ctx.pad * 2 * (H > W ? 0.6 : 1) - bez * 2;
    const ah = H - top - bottom - bar - bez * 2;
    const k = Math.min(aw / rw, ah / rh);
    fw = rw * k;
    fh = rh * k;
    const ow = fw + bez * 2;
    const oh = fh + bar + bez * 2;
    const ox = (W - ow) / 2;
    const oy = top + (H - top - bottom - oh) / 2;
    const r = device === "phone" ? u * 6 : u * 1.6;
    dev.style.cssText = `position:absolute;left:${ox}px;top:${oy}px;width:${ow}px;height:${oh}px;border-radius:${r}px;background:${device === "phone" ? "#0b0b0e" : luminance(theme.bg) < 0.4 ? "#1d1d24" : "#ffffff"};box-shadow:0 ${u * 3}px ${u * 9}px rgba(0,0,0,.35),0 0 0 1px rgba(127,127,127,.18);transform-origin:50% 60%;will-change:transform`;
    frame.style.cssText = `position:absolute;left:${bez}px;top:${bar + bez}px;width:${fw}px;height:${fh}px;overflow:hidden;border-radius:${device === "phone" ? r - bez : 0}px ${device === "phone" ? r - bez : 0}px ${r - bez}px ${r - bez}px`;
    if (bar) {
      const b = h("div", "", dev);
      b.style.cssText = `position:absolute;left:0;right:0;top:0;height:${bar}px;display:flex;align-items:center;gap:${u * 0.9}px;padding:0 ${u * 1.8}px`;
      for (const c of ["#ff5f57", "#febc2e", "#28c840"]) {
        const d = h("div", "", b);
        d.style.cssText = `width:${u * 1.2}px;height:${u * 1.2}px;border-radius:50%;background:${c}`;
      }
      if (device === "browser") {
        const url = h("div", "", b, sc.url ?? "");
        url.style.cssText = `flex:1;margin:0 ${u * 6}px 0 ${u * 2}px;height:${bar * 0.58}px;border-radius:${bar}px;background:rgba(127,127,127,.16);font:500 ${u * 1.7}px ${theme.font};color:${luminance(theme.bg) < 0.4 ? "#c8c8d0" : "#555"};display:flex;align-items:center;justify-content:center;white-space:nowrap;overflow:hidden`;
      }
    }
  };
  let nw = sc.width ?? 0;
  let nh = sc.height ?? 0;
  const motion = sc.motion ?? (isVideo ? "none" : "in");
  const fitMode = sc.fit ?? "cover";
  const layer = h("div", "", frame);
  layer.style.cssText = "position:absolute;inset:0;transform-origin:0 0";
  const caption = sc.caption ? h("div", "", el) : null;
  if (caption) {
    caption.style.cssText = `position:absolute;left:${ctx.pad}px;right:${ctx.pad}px;bottom:${ctx.pad}px;text-align:${sc.captionAlign ?? "left"}`;
    const cap = new Txt(caption, sc.caption, { enter: "rise", cls: "display" }, theme, ctx.seed);
    cap.el.style.cssText += `;font-size:${u * (sc.captionSize ?? 6)}px;text-shadow:0 ${u * 0.3}px ${u * 2}px rgba(0,0,0,.6);color:#fff`;
    ctx.fitLater(() => fit(cap.el, W - ctx.pad * 2, 0, u * (sc.captionSize ?? 6)));
    cap.schedule(ctx.from + 0.3);
    ctx.ups.push((t) => cap.update(t, ctx.exitAt));
  }
  // the picture's pixels to the frame's, at the current pan and zoom
  let view = { s: 1, x: 0, y: 0 };
  // (the region shown: crop, in the picture's own pixels, else all of it)
  const region = () => {
    const c = sc.crop;
    if (!c) return { x: 0, y: 0, w: nw, h: nh };
    const x = clamp(Number(c.x ?? 0), 0, nw - 1);
    const y = clamp(Number(c.y ?? 0), 0, nh - 1);
    return { x, y, w: clamp(Number(c.w ?? nw - x), 1, nw - x), h: clamp(Number(c.h ?? nh - y), 1, nh - y) };
  };
  const base = () => {
    const R = region();
    const s0 = fitMode === "contain" ? Math.min(fw / R.w, fh / R.h) : Math.max(fw / R.w, fh / R.h);
    return { s: s0, x: (fw - R.w * s0) / 2 - R.x * s0, y: (fh - R.h * s0) / 2 - R.y * s0 };
  };
  // (the annotations are placed on the picture at rest, then moved with it: see update)
  const map = (x, y) => [view.x + x * view.s, view.y + y * view.s];
  let rest = null;
  let ann = null;
  const zooms = (sc.zoom ? (Array.isArray(sc.zoom) ? sc.zoom : [sc.zoom]) : []).map((z) => ({ ...z, at: ctx.time(z.at ?? "+0.5s"), until: z.until != null ? ctx.time(z.until) : Infinity }));
  ctx.ready.push(
    (async () => {
      if (isVideo) {
        // its frames, extracted ahead by the renderer (setFrames): a frame per video frame
        const src = ctx.frames?.[clipKey(sc)];
        if (!src) throw new Error(`video "${sc.src}": its frames weren't extracted (is the path right?)`);
        nw = src.width;
        nh = src.height;
        // (its frames may be smaller than the clip: shown at the clip's size, so x/y are its pixels)
        img.style.width = `${nw}px`;
        img.style.height = `${nh}px`;
        img.src = src.url(1);
      } else {
        img.src = sc.src;
        try {
          await img.decode();
        } catch {
          throw new Error(`image "${sc.src}" didn't load: give its full path under /work`);
        }
        nw = img.naturalWidth;
        nh = img.naturalHeight;
      }
      img.style.width = nw + "px";
      img.style.height = nh + "px";
      if (device) {
        const R = region();
        placeDevice(R.w, R.h);
      }
      view = rest = base();
      ann = annotations(sc.annotations, layer, ctx, map);
    })(),
  );
  const trim0 = sc.trim?.[0] ?? 0;
  const speed = sc.speed ?? 1;
  return (t) => {
    if (!nw) return;
    const b = base();
    const q = clamp((t - ctx.from) / Math.max(0.5, ctx.to - ctx.from));
    let k = 1;
    let dx = 0;
    let dy = 0;
    if (motion === "in") k = 1 + 0.12 * q;
    else if (motion === "out") k = 1.12 - 0.12 * q;
    else if (motion === "left") (k = 1.12), (dx = (0.5 - q) * fw * 0.08);
    else if (motion === "right") (k = 1.12), (dx = (q - 0.5) * fw * 0.08);
    else if (motion === "up") (k = 1.12), (dy = (0.5 - q) * fh * 0.08);
    else if (motion === "down") (k = 1.12), (dy = (q - 0.5) * fh * 0.08);
    // zoom to a region (picture pixels) and back
    let zk = 1;
    let zx = 0;
    let zy = 0;
    for (const z of zooms) {
      const zi = E.inOut(clamp((t - z.at) / 0.6)) * (t < z.until ? 1 : 1 - E.inOut(clamp((t - z.until) / 0.6)));
      if (zi <= 0) continue;
      // (in, never out: a region about as wide as the frame stays at the picture's size)
      const target = Math.max(1, Math.min(fw / ((z.w ?? nw / 2) * b.s), fh / ((z.h ?? nh / 2) * b.s)) * 0.8);
      zk = lerp(1, target, zi);
      const cx = b.x + ((z.x ?? 0) + (z.w ?? 0) / 2) * b.s;
      const cy = b.y + ((z.y ?? 0) + (z.h ?? 0) / 2) * b.s;
      zx = lerp(0, fw / 2 - cx, zi);
      zy = lerp(0, fh / 2 - cy, zi);
    }
    const S = b.s * k * zk;
    // (the picture's centre, moved, then scaled about the frame's centre)
    const cx = fw / 2 + (b.x + (nw * b.s) / 2 - fw / 2 + dx + zx) * k * zk;
    const cy = fh / 2 + (b.y + (nh * b.s) / 2 - fh / 2 + dy + zy) * k * zk;
    view = { s: S, x: cx - (nw * S) / 2, y: cy - (nh * S) / 2 };
    // (a picture that covers the frame keeps covering it: a pan never shows past its edge)
    if (fitMode === "cover" || device) {
      if (nw * S >= fw) view.x = clamp(view.x, fw - nw * S, 0);
      if (nh * S >= fh) view.y = clamp(view.y, fh - nh * S, 0);
    }
    // the device comes up tilted and settles, then drifts
    if (dev) {
      const q = E.outExpo(clamp((t - ctx.from) / 0.9));
      const p = clamp((t - ctx.from) / Math.max(0.5, ctx.to - ctx.from));
      const tilt = sc.tilt === false ? 0 : Number(sc.tilt === true || sc.tilt == null ? 1 : sc.tilt);
      const rx = tilt * lerp(22, 5, q);
      const ry = tilt * lerp(-12, 6, p);
      dev.style.transform = `perspective(${u * 260}px) translateY(${((1 - q) * u * 18).toFixed(1)}px) rotateX(${rx.toFixed(2)}deg) rotateY(${ry.toFixed(2)}deg) scale(${(0.94 + 0.06 * q).toFixed(4)})`;
    }
    img.style.transform = `translate(${view.x.toFixed(2)}px, ${view.y.toFixed(2)}px) scale(${S.toFixed(5)})`;
    // the annotations, drawn on the picture at rest, follow its pan and zoom
    if (rest) {
      const r = view.s / rest.s;
      layer.style.transform = `translate(${(view.x - rest.x * r).toFixed(2)}px, ${(view.y - rest.y * r).toFixed(2)}px) scale(${r.toFixed(5)})`;
    }
    if (isVideo) {
      const src = ctx.frames[clipKey(sc)];
      const vt = trim0 + Math.max(0, t - ctx.from) * speed;
      const idx = clamp(Math.floor((vt - src.start) * src.fps) + 1, 1, src.count);
      const url = src.url(idx);
      if (img.getAttribute("src") !== url) {
        img.src = url;
        ctx.pending.push(img.decode().catch(() => {}));
      }
    }
    ann?.(t);
  };
}

// ---------------------------------------------------------------- transitions

const TRANS = {
  cut: null,
  fade: (el, q) => (el.style.opacity = String(q)),
  "slide-up": (el, q) => (el.style.transform = `translateY(${((1 - E.outExpo(q)) * 100).toFixed(3)}%)`),
  "slide-down": (el, q) => (el.style.transform = `translateY(${(-(1 - E.outExpo(q)) * 100).toFixed(3)}%)`),
  "slide-left": (el, q) => (el.style.transform = `translateX(${((1 - E.outExpo(q)) * 100).toFixed(3)}%)`),
  "slide-right": (el, q) => (el.style.transform = `translateX(${(-(1 - E.outExpo(q)) * 100).toFixed(3)}%)`),
  zoom: (el, q) => {
    el.style.transform = `scale(${lerp(1.6, 1, E.outExpo(q)).toFixed(4)})`;
    el.style.opacity = String(clamp(q * 2));
  },
  "zoom-out": (el, q) => {
    el.style.transform = `scale(${lerp(0.6, 1, E.outExpo(q)).toFixed(4)})`;
    el.style.opacity = String(clamp(q * 2));
  },
  wipe: (el, q) => (el.style.clipPath = `inset(0 ${((1 - E.inOut(q)) * 100).toFixed(3)}% 0 0)`),
  "wipe-up": (el, q) => (el.style.clipPath = `inset(${((1 - E.inOut(q)) * 100).toFixed(3)}% 0 0 0)`),
  circle: (el, q) => (el.style.clipPath = `circle(${(E.inOut(q) * 75).toFixed(3)}% at 50% 50%)`),
  blur: (el, q) => {
    el.style.filter = q < 1 ? `blur(${((1 - E.out(q)) * 30).toFixed(2)}px)` : "";
    el.style.opacity = String(clamp(q * 1.5));
  },
  spin: (el, q) => {
    el.style.transform = `rotate(${((1 - E.outExpo(q)) * -25).toFixed(3)}deg) scale(${lerp(1.4, 1, E.outExpo(q)).toFixed(4)})`;
    el.style.opacity = String(clamp(q * 2));
  },
  flash: null, // a cut with a white flash (the camera's)
  panel: null, // a panel in the accent sweeps across: it covers the frame on the cut and uncovers the new scene
  "panel-up": null,
  glitch: null, // a cut with a glitch (the camera's)
  whip: (el, q) => {
    // (stretched and skewed with its speed: a full-frame blur is slow to draw and smears)
    const r = 1 - E.outExpo(q);
    el.style.transform = q < 1 ? `translateX(${(r * 100).toFixed(3)}%) scaleX(${(1 + 0.35 * r).toFixed(4)}) skewX(${(-8 * r).toFixed(2)}deg)` : "";
  },
};

// ---------------------------------------------------------------- build

/**
 * Builds the composition in `stage` and returns its timeline and seek(t). `music` is the
 * analysis of its audio (audio.ts) or null; `frames` the video clips' frames (renderer's).
 */
export async function build(spec, music, stage, frames = {}) {
  const [W, H] = frameSize(spec.size);
  const theme0 = typeof spec.theme === "object" ? ownTheme(spec.theme) : THEMES[spec.theme ?? "neon"];
  if (!theme0) throw new Error(`theme "${spec.theme}" doesn't exist: use ${Object.keys(THEMES).join(", ")}, or { base, bg, fg, accent, ... }`);
  const theme = { mono: MONO, card: "rgba(255,255,255,.06)", ...theme0 };
  const u = Math.min(W, H) / 100;
  const pad = u * (spec.padding ?? 8);
  const audioLen = music?.duration ?? 0;
  const g0 = musicGrid(music, 600);
  // the duration: given, else the audio's, else the last scene's end
  let duration = spec.duration != null ? timeOf(spec.duration, g0, audioLen || 600) : audioLen;
  const scenes0 = spec.scenes ?? [];
  if (!scenes0.length) throw new Error("the composition has no scenes");
  if (!duration) {
    const last = scenes0[scenes0.length - 1];
    duration = last.to != null ? timeOf(last.to, g0, 600) : (timeOf(last.from, g0, 600) ?? 0) + 4;
  }
  const g = musicGrid(music, duration);
  const T = (x, rel) => timeOf(x, g, duration, rel);

  // scene times: from (given, else the end of the one before), to (given, else the next one's
  // from); scenes with neither share the time up to the next given one, cut on beats
  const sc = scenes0.map((s0) => ({ ...s0 }));
  const froms = sc.map((x) => (x.from != null ? T(x.from) : undefined));
  for (let i = 0; i < sc.length; i++) {
    if (froms[i] == null) {
      // the run of unanchored scenes from here
      let j = i;
      while (j < sc.length && froms[j] == null) j++;
      const a = i === 0 ? 0 : sc[i - 1].to != null ? T(sc[i - 1].to, froms[i - 1]) : undefined;
      const start = a ?? froms[i - 1] ?? 0;
      const end = j < sc.length ? froms[j] : duration;
      const n = j - i + (i > 0 && sc[i - 1].to == null ? 1 : 0);
      const first = i > 0 && sc[i - 1].to == null ? froms[i - 1] : start;
      const span = (end - first) / n;
      for (let k = i; k < j; k++) {
        const raw = first + span * (k - i + (i > 0 && sc[i - 1].to == null ? 1 : 0));
        froms[k] = snap(raw, g);
      }
      i = j - 1;
    }
  }
  const timeline = sc.map((x, i) => {
    const from = froms[i];
    let to = x.to != null ? T(x.to, from) : x.length != null ? from + T(x.length) : froms[i + 1] ?? duration;
    if (!(to > from)) throw new Error(`scene ${i + 1} (${x.layout ?? "title"}) ends (${to?.toFixed?.(2)} s) before it starts (${from.toFixed(2)} s)`);
    return { i, from, to };
  });

  // the stage
  stage.innerHTML = "";
  stage.id = "stage";
  stage.style.width = W + "px";
  stage.style.height = H + "px";
  const vars = {
    "--fg": theme.fg,
    "--bg": theme.bg,
    "--muted": theme.muted,
    "--accent": theme.accent,
    "--accent2": theme.accent2,
    "--font": theme.font,
    "--display": theme.display,
    "--mono": theme.mono,
    "--dweight": theme.weight ?? 700,
    "--tracking": theme.tracking ?? "0",
    "--upper": theme.upper ? "uppercase" : "none",
    "--dstyle": theme.italicDisplay ? "italic" : "normal",
    "--card": theme.card,
    "--u": u + "px",
    "--pad": pad + "px",
  };
  for (const k in vars) stage.style.setProperty(k, String(vars[k]));
  h("style", "", document.head, CSS + (spec.css ?? ""));
  // the fonts, before any text is measured for its line breaks
  // (every face in use: a composition's @font-face loads only when asked for, and text measured
  // before it has loaded is measured in its fallback)
  const dw = theme.weight ?? 700;
  const faces = [`${dw} 100px ${theme.display}`, `italic ${dw} 100px ${theme.display}`, `400 100px ${theme.font}`, `600 100px ${theme.font}`, `700 100px ${theme.font}`, `800 100px ${theme.font}`, `400 100px ${theme.mono}`, `700 100px ${theme.mono}`, '700 100px "SB Narrow"', '400 100px "SB Narrow"'];
  // (the composition's own text, so a face in parts by unicode-range loads the parts it uses; and
  // at most 4 s each: a font file that doesn't come is a fallback, not a stalled build)
  const said = [...new Set(JSON.stringify(spec.scenes ?? []).replace(/\\u[0-9a-fA-F]{4}|\\.|[{}[\]":,]/g, ""))].join("") + "AÉgy";
  const fontsBy = Date.now() + 4000;
  const load = (f, t) => Promise.race([document.fonts.load(f, t).catch(() => {}), new Promise((r) => setTimeout(r, 4000))]);
  await Promise.all([...faces.map((f) => load(f, said)), load('100px "SB Emoji"', "⚡✅"), load('100px "Noto Color Emoji"', "⚠️")]);
  emojiFace = [...document.fonts].some((f) => f.family.replace(/"/g, "") === "SB Emoji" && f.status === "loaded");
  const bgLayer = h("div", "layer", stage);
  const bgOpts = typeof spec.background === "object" ? spec.background : { type: spec.background };
  const bgUpdate = background(bgOpts.type ?? theme.background ?? "solid", bgLayer, theme, W, H, music, bgOpts);
  const cam = h("div", "", stage);
  cam.id = "cam";
  const panel = h("div", "layer", stage);
  panel.style.cssText = `background:${theme.accent};pointer-events:none;visibility:hidden`;
  const flash = h("div", "layer", stage);
  flash.style.cssText = "background:#fff;opacity:0;pointer-events:none;mix-blend-mode:normal";
  // (texture by default: grain, and on a dark theme a soft vignette; overlay: [] for none)
  const ovUpdate = overlays(spec.overlay ?? spec.overlays ?? (luminance(theme.bg) < 0.3 ? ["grain", "vignette"] : ["grain"]), stage, theme, W, H, duration, music);

  const ready = [];
  const fitters = [];
  const pending = [];
  const scenes = timeline.map(({ i, from, to }) => {
    const x = sc[i];
    const layout = x.layout ?? (x.words ? "words" : x.items ? "list" : x.src ? "image" : x.code ? "code" : x.data ? "chart" : "title");
    const make = LAYOUTS[layout];
    if (!make) throw new Error(`scene ${i + 1}: layout "${layout}" doesn't exist: use ${Object.keys(LAYOUTS).join(", ")}`);
    const el = h("div", "scene", cam);
    if (x.align === "left") el.classList.add("al-left");
    if (x.align === "right") el.classList.add("al-right");
    if (x.valign === "top") el.classList.add("va-top");
    if (x.valign === "bottom") el.classList.add("va-bottom");
    if (x.color) el.style.color = x.color;
    if (x.background || x.bg) {
      el.style.background = x.background ?? x.bg;
    }
    if (x.enter && !ENTER[x.enter]) throw new Error(`scene ${i + 1}: enter "${x.enter}" doesn't exist: use ${ENTER_NAMES.join(", ")}`);
    const tr = typeof x.transition === "object" ? x.transition : { type: x.transition ?? (i === 0 ? "cut" : spec.transition ?? "cut") };
    if (!(tr.type in TRANS)) throw new Error(`scene ${i + 1}: transition "${tr.type}" doesn't exist: use ${Object.keys(TRANS).join(", ")}`);
    const td = tr.type === "cut" || tr.type === "flash" || tr.type === "glitch" || tr.type.startsWith("panel") ? 0 : (tr.duration ?? spec.transitionDuration ? T(tr.duration ?? spec.transitionDuration) : Math.min(g.bi / 2, 0.3));
    const ctx = {
      W,
      H,
      u,
      pad,
      theme,
      music,
      g,
      from,
      to,
      seed: `${i}:${layout}`,
      enter: spec.enter,
      innerW: W - pad * 2,
      innerH: H - pad * 2,
      exitAt: x.exit ? to - 0.35 : null,
      time: (v) => T(v, from),
      dur: (v) => (typeof v === "number" ? v : T(v)),
      every: (v, skip = 0) => everyTimes(v, from + (x.delay != null ? T(x.delay) : 0), to, g).slice(skip),
      // n moments for n items on that rhythm; where they don't all fit in the scene (the last
      // must still show a while), its beats, spread out, instead
      slots: (n, v, after = 0) => {
        const last = to - Math.max(0.8, g.bi * 1.5);
        const t0 = from + (x.delay != null ? T(x.delay) : 0);
        if (n <= 0) return [];
        // from the first beat after `after`, a step of the rhythm apart
        const first = g.beats.find((b) => b >= t0 + after - 0.02) ?? t0 + after;
        const step = Math.max(0.1, typeof v === "number" ? v : T(/^(\d|half|quarter|double)/.test(String(v)) ? v : `1 ${v}`));
        const want = Array.from({ length: n }, (_, i) => first + i * step);
        if (want[n - 1] <= last) return want;
        const start = first;
        const beats = g.beats.filter((b) => b >= start - 0.01 && b <= last);
        if (beats.length >= n) return Array.from({ length: n }, (_, i) => beats[n === 1 ? 0 : Math.round((i * (beats.length - 1)) / (n - 1))]);
        const spread = Math.max(0.15, (last - start) / Math.max(1, n - 1));
        return Array.from({ length: n }, (_, i) => start + i * spread);
      },
      fitLater: (f) => fitters.push(f),
      ready,
      frames,
      pending,
      ups: [],
    };
    const upd = make(x, el, ctx);
    const ann = x.annotations && layout !== "image" && layout !== "video" ? annotations(x.annotations, h("div", "layer", el), ctx, (a, b) => [a, b]) : null;
    if (ann) {
      el.lastChild.style.position = "absolute";
      el.lastChild.style.inset = "0";
    }
    return { el, from, to, tr, td, upd, ups: ctx.ups, ann, x, layout, i };
  });
  await Promise.all(ready);
  // (every picture decoded before the first frame: a background's, a split's, a clip's first)
  await Promise.all([...stage.querySelectorAll("img")].map((i) => (i.getAttribute("src") ? i.decode().catch(() => {}) : null)));
  // (the faces the page uses, loaded by the same time; one that hasn't come, a font file that doesn't
  // answer, is dropped, so its fallback is measured and drawn, and nothing swaps in later)
  const settle = (ms) => Promise.race([document.fonts.ready, new Promise((r) => setTimeout(r, ms))]);
  void stage.offsetHeight;
  await settle(Math.max(0, fontsBy - Date.now()) + 300);
  dropLateFonts();
  await settle(300);
  for (const f of fitters) f();
  // (a face first used by a fitted size: loaded, or dropped, then fitted again with it)
  void stage.offsetHeight;
  if ([...document.fonts].some((f) => f.status === "loading")) {
    await settle(1000);
    dropLateFonts();
    await settle(300);
    for (const f of fitters) f();
  }

  // the camera: a punch on the beats, a flash and a shake on the drops
  const bt = spec.beat === false ? {} : { pulse: 0.018, flash: "drops", shake: "drops", ...(spec.beat ?? {}) };
  const pulseTimes = bt.on === "downbeat" || bt.on === "bar" ? g.downs : bt.on === "onset" ? g.onsets.filter((o) => o.strength > 0.4).map((o) => o.t) : g.beats;
  const marks = (k) => (k === "drops" ? g.drops : k === "bars" || k === "downbeats" ? g.downs : k === "beats" ? g.beats : Array.isArray(k) ? k.map((v) => T(v)) : []);
  // (a drop's own flash is left out where the scene cutting in on it has a transition of its own
  // or an inverted word: that's its hit; three effects on one frame are a mess)
  const busy = (d) => scenes.some((x) => Math.abs(x.from - d) < 0.12 && ((x.tr.type !== "cut" && x.tr.type !== "fade" && x.tr.type !== "flash") || x.x.invert));
  const dropFlash = spec.beat?.flash == null ? g.drops.filter((d) => !busy(d)) : marks(bt.flash);
  const flashTimes = [...dropFlash, ...scenes.filter((x) => x.tr.type === "flash").map((x) => x.from)].sort((a, b) => a - b);
  const shakeTimes = marks(bt.shake);
  const panels = scenes.filter((x) => x.tr.type.startsWith("panel")).map((x) => ({ at: x.from, up: x.tr.type === "panel-up", d: x.tr.duration != null ? T(x.tr.duration) : Math.min(g.bi, 0.5), color: x.tr.color }));
  const glitchTimes = [...marks(bt.glitch), ...scenes.filter((x) => x.tr.type === "glitch").map((x) => x.from)].sort((a, b) => a - b);

  async function seek(t) {
    pending.length = 0;
    bgUpdate(t);
    let sx = 0;
    let sy = 0;
    let rot = 0;
    // (a smooth shake, over in 0.35 s)
    const sh = hitAt(t, shakeTimes, 0.35);
    if (sh > 0.01) {
      sx = Math.sin(t * 61) * Math.sin(t * 37) * u * 2.2 * sh;
      sy = Math.sin(t * 53 + 1) * Math.sin(t * 29) * u * 2.2 * sh;
      rot = Math.sin(t * 43) * 0.8 * sh;
    }
    const k = 1 + (bt.pulse ?? 0) * pulseAt(t, pulseTimes, 0.16);
    cam.style.transform = `translate(${sx.toFixed(2)}px, ${sy.toFixed(2)}px) rotate(${rot.toFixed(3)}deg) scale(${k.toFixed(4)})`;
    const gl = pulseAt(t, glitchTimes, 0.12);
    cam.style.filter = gl > 0.05 ? `drop-shadow(${(u * 0.8 * gl).toFixed(1)}px 0 0 rgba(255,0,80,.8)) drop-shadow(${(-u * 0.8 * gl).toFixed(1)}px 0 0 rgba(0,230,255,.8))` : "";
    flash.style.opacity = (hitAt(t, flashTimes, 0.14) * (bt.flashAmount ?? 0.7)).toFixed(3);
    panel.style.visibility = "hidden";
    for (const pn of panels) {
      // in over half the transition before the cut, out over the half after it
      const q = (t - (pn.at - pn.d / 2)) / pn.d;
      if (q < 0 || q > 1) continue;
      const k = q < 0.5 ? E.inOut(q * 2) : 1 - E.inOut((q - 0.5) * 2);
      const dir = q < 0.5 ? 1 : -1;
      panel.style.visibility = "visible";
      panel.style.background = pn.color ?? theme.accent;
      panel.style.transform = pn.up ? `translateY(${(dir * (1 - k) * 100).toFixed(2)}%)` : `translateX(${(-dir * (1 - k) * 100).toFixed(2)}%)`;
    }
    for (let n = 0; n < scenes.length; n++) {
      const x = scenes[n];
      const next = scenes[n + 1];
      const outEnd = next && next.from === x.to ? x.to + next.td : x.to;
      const on = t >= x.from && t < outEnd + 1e-6 && !(n === scenes.length - 1 && t > x.to + 1);
      x.el.style.display = on || (n === scenes.length - 1 && t >= x.to) ? "" : "none";
      if (!(on || (n === scenes.length - 1 && t >= x.to))) continue;
      x.el.style.zIndex = String(n);
      // its transition in
      x.el.style.opacity = "";
      x.el.style.transform = "";
      x.el.style.clipPath = "";
      x.el.style.filter = "";
      const f = TRANS[x.tr.type];
      if (f && x.td > 0 && t < x.from + x.td) f(x.el, clamp((t - x.from) / x.td));
      x.upd(t);
      x.ups.forEach((u2) => u2(t));
      x.ann?.(t);
    }
    // CSS animations (custom scenes): paused, at the video's time from their scene's start
    for (const a of document.getAnimations()) {
      a.pause();
      const sceneEl = a.effect?.target?.closest?.(".scene");
      const x = scenes.find((y) => y.el === sceneEl);
      a.currentTime = Math.max(0, (t - (x ? x.from : 0)) * 1000);
    }
    ovUpdate(t);
    if (pending.length) await Promise.all(pending);
  }

  return {
    width: W,
    height: H,
    fps: spec.fps ?? 30,
    duration,
    timeline: scenes.map((x) => ({ scene: x.i + 1, layout: x.layout, from: +x.from.toFixed(3), to: +x.to.toFixed(3), transition: x.tr.type, title: String(x.x.title ?? x.x.text ?? (x.x.words ? [].concat(x.x.words).join(" ") : "") ?? "").slice(0, 60) })),
    seek,
    grid: g,
  };
}

// Faces still loading: out of the page (an @font-face rule is removed from its sheet: CSS faces
// can't be deleted from document.fonts), each with a note among the page's errors.
function dropLateFonts() {
  // (and faces that failed: the renderer is offline, so a face from the network never loads)
  const failed = new Set([...document.fonts].filter((f) => f.status === "error").map((f) => f.family.replace(/^["']|["']$/g, "")));
  for (const fam of failed) console.error(`font "${fam}" didn't load (fonts come from this machine: installed, or a file under /work; never from the network): its fallback is used`);
  const late = [...document.fonts].filter((f) => f.status === "loading");
  for (const f of late) {
    const fam = f.family.replace(/^["']|["']$/g, "");
    console.error(`font "${fam}" didn't load in 4 s: its fallback is used`);
    if (!document.fonts.delete(f)) {
      for (const sh of document.styleSheets) {
        const rules = [...sh.cssRules];
        for (let i = rules.length - 1; i >= 0; i--) {
          if (rules[i] instanceof CSSFontFaceRule && rules[i].style.getPropertyValue("font-family").replace(/^["']|["']$/g, "") === fam) sh.deleteRule(i);
        }
      }
    }
  }
}

function snap(t, g) {
  // to the nearest beat (a downbeat when one is near)
  let best = t;
  let d = Infinity;
  for (const b of g.downs) if (Math.abs(b - t) < d && Math.abs(b - t) < g.bi * 1.2) (d = Math.abs(b - t)), (best = b);
  if (d === Infinity) for (const b of g.beats) if (Math.abs(b - t) < d) (d = Math.abs(b - t)), (best = b);
  return best;
}
