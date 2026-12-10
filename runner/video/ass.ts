// switchboard_video: everything drawn over the picture (captions, titles, lower thirds, labels,
// callouts, highlights, the spotlight, title cards' text) is an ASS script drawn by ffmpeg's
// libass: vector shapes with \p, animation with \t and \fad, the image's fonts. No browser.
//
// Text from the user or the model goes through esc() only: a backslash is followed by an
// invisible word joiner and braces are escaped, so "{\an8}" or "\N" in a caption is shown as
// typed and can't become an override tag or a line break.

import { arrowMark, boxMark, bracketMark, checkMark, circleMark, crossMark, highlightMark, markAt, rng, underlineMark, type Mark, type P } from "./sketch.ts";

export const ACCENT = "#FFD400";

/** Text as it is shown, never as tags. */
export function esc(t: string): string {
  return String(t ?? "")
    .replace(/[\u0000-\u0008\u000b-\u001f\u007f]/g, "")
    .replace(/\\/g, "\\⁠")
    .replace(/\{/g, "\\{")
    .replace(/\}/g, "\\}")
    .replace(/\r?\n/g, " ");
}

/** Lines the tool broke itself (a title's two lines), each escaped. */
export const escLines = (lines: string[]) => lines.map(esc).join("\\N");

/** #RRGGBB (and an alpha 0..1, 1 opaque) as ASS &HAABBGGRR. */
export function col(hex: string, alpha = 1): string {
  const m = /^#?([0-9a-f]{6})$/i.exec(String(hex ?? "").trim());
  const h = m ? m[1] : "FFD400";
  const a = Math.round((1 - Math.max(0, Math.min(1, alpha))) * 255);
  return `&H${a.toString(16).padStart(2, "0").toUpperCase()}${h.slice(4, 6)}${h.slice(2, 4)}${h.slice(0, 2)}`.toUpperCase();
}
/** The colour part of an override tag (\1c&HBBGGRR&). */
const tagCol = (hex: string) => `&H${col(hex).slice(4)}&`;
const tagAlpha = (alpha: number) => `&H${Math.round((1 - Math.max(0, Math.min(1, alpha))) * 255).toString(16).padStart(2, "0").toUpperCase()}&`;

export function assTime(t: number): string {
  const cs = Math.max(0, Math.round(t * 100));
  const h = Math.floor(cs / 360000);
  const m = Math.floor((cs % 360000) / 6000);
  const s = Math.floor((cs % 6000) / 100);
  return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}.${String(cs % 100).padStart(2, "0")}`;
}

export type Ev = { layer: number; start: number; end: number; style: string; text: string };

/** The frame's measures for text and shapes (a vertical frame scales from its width). */
export function metrics(W: number, H: number) {
  const unit = Math.min(W, H) / 1080; // 1 at 1080p
  return { W, H, unit, mx: Math.round(W * 0.05), my: Math.round(H * 0.05), stroke: Math.max(2, Math.round(6 * unit)) };
}

export function header(W: number, H: number): string {
  const m = metrics(W, H);
  const u = m.unit;
  const sz = (pct: number) => Math.round((Math.min(W, H) * pct) / 100);
  const S = (name: string, font: string, size: number, prim: string, outline: string, back: string, bold: number, border: number, out: number, shadow: number, align: number, ml: number, mr: number, mv: number) =>
    `Style: ${name},${font},${size},${prim},&H000000FF,${outline},${back},${bold},0,0,0,100,100,0,0,${border},${out},${shadow},${align},${ml},${mr},${mv},1`;
  const white = "&H00FFFFFF";
  const black = "&H00000000";
  return [
    "[Script Info]",
    "ScriptType: v4.00+",
    `PlayResX: ${W}`,
    `PlayResY: ${H}`,
    "ScaledBorderAndShadow: yes",
    "WrapStyle: 0",
    "YCbCr Matrix: TV.709",
    "",
    "[V4+ Styles]",
    "Format: Name, Fontname, Fontsize, PrimaryColour, SecondaryColour, OutlineColour, BackColour, Bold, Italic, Underline, StrikeOut, ScaleX, ScaleY, Spacing, Angle, BorderStyle, Outline, Shadow, Alignment, MarginL, MarginR, MarginV, Encoding",
    // captions: clean (on a plate), bold (heavy, stroked), keywords (big)
    S("Cap", "Inter SemiBold", sz(4.6), white, "&H50101010", "&H50101010", 0, 3, Math.round(10 * u), 0, 2, m.mx, m.mx, Math.round(H * 0.07)),
    S("CapBold", "Montserrat ExtraBold", sz(6.2), white, black, "&H80000000", 0, 1, Math.round(7 * u), Math.round(2 * u), 2, m.mx, m.mx, Math.round(H * 0.3)),
    S("Key", "Montserrat ExtraBold", sz(8), white, "&H00101010", "&H80000000", 0, 1, Math.round(6 * u), Math.round(2 * u), 5, m.mx, m.mx, 0),
    // titles and text
    S("Title", "Inter Display ExtraBold", sz(7.8), white, "&H60000000", "&H60000000", 0, 1, Math.round(7 * u), 0, 5, m.mx, m.mx, 0),
    S("Sub", "Inter Display SemiBold", sz(3.8), "&H00F0F0F0", "&H60000000", "&H60000000", 0, 1, Math.round(6 * u), 0, 5, m.mx, m.mx, 0),
    S("L3a", "Inter Display ExtraBold", sz(5.0), white, "&H60000000", "&H60000000", 0, 1, Math.round(6 * u), 0, 1, m.mx, m.mx, m.my),
    S("L3b", "Inter Display SemiBold", sz(3.3), "&H00F0F0F0", "&H60000000", "&H60000000", 0, 1, Math.round(5 * u), 0, 1, m.mx, m.mx, m.my),
    S("Label", "Inter Display Bold", sz(4.0), white, "&H30141414", "&H30141414", 0, 3, Math.round(14 * u), 0, 5, m.mx, m.mx, 0),
    S("Sticker", "Montserrat ExtraBold", sz(4.0), "&H00141414", col(ACCENT), "&H90000000", 0, 3, Math.round(12 * u), Math.round(3 * u), 5, 0, 0, 0),
    S("Shape", "Inter", 20, "&HFF000000", col(ACCENT), "&H80000000", 0, 1, m.stroke, 0, 7, 0, 0, 0),
    "",
    "[Events]",
    "Format: Layer, Start, End, Style, Name, MarginL, MarginR, MarginV, Effect, Text",
  ].join("\n");
}

/** The script for the events that fall in [t0, t1) of the edit, their times made relative to t0. */
export function script(W: number, H: number, evs: Ev[], t0 = 0, t1 = Infinity): string {
  const lines = evs
    .filter((e) => e.end > t0 + 0.0005 && e.start < t1 - 0.0005)
    .sort((a, b) => a.layer - b.layer || a.start - b.start)
    .map((e) => `Dialogue: ${e.layer},${assTime(Math.max(0, e.start - t0))},${assTime(Math.min(t1, e.end) - t0)},${e.style},,0,0,0,,${shiftAnim(e, t0, t1)}`);
  return header(W, H) + "\n" + lines.join("\n") + "\n";
}

// An event cut by the part's start: its animations (\t, \fad, \move) run in its own time, so an
// event that began before the part starts its animations as if it had (the part's frames match
// the whole video's). One cut by the part's end doesn't fade out there: its fade-out is in a later part.
export function shiftAnim(e: Ev, t0: number, t1 = Infinity): string {
  let text = e.text;
  if (e.end > t1 + 0.0005) text = text.replace(/\\fad\((\d+),(\d+)\)/g, (_, a) => `\\fad(${a},0)`);
  if (e.start >= t0) return text;
  const skip = Math.round((t0 - e.start) * 1000);
  return text
    .replace(/\\fad\((\d+),(\d+)\)/g, (_, a, b) => (skip >= Number(a) ? `\\fad(0,${b})` : `\\fad(${Number(a) - skip},${b})`))
    .replace(/\\t\((-?\d+),(-?\d+),/g, (_, a, b) => `\\t(${Number(a) - skip},${Number(b) - skip},`)
    .replace(/\\move\(([^,()]+),([^,()]+),([^,()]+),([^,()]+),(-?\d+),(-?\d+)\)/g, (_, x1, y1, x2, y2, a, b) => `\\move(${x1},${y1},${x2},${y2},${Number(a) - skip},${Number(b) - skip})`);
}

// ---------------------------------------------------------------- marks

const R = (x: number) => Math.round(x * 10) / 10;

export type Callout = {
  id: string; // (seeds its hand-drawn unevenness: the same mark in every frame and every render)
  shape: "circle" | "box" | "arrow" | "underline" | "highlight" | "spotlight" | "check" | "cross" | "bracket";
  box?: number[]; // fractions x, y, w, h
  tail?: number[];
  tip?: number[];
  color?: string;
  label?: string;
  animate?: "draw" | "pop" | "fade";
  exit?: "fade" | "undraw" | "cut";
  start: number;
  end: number;
};

/** How long a mark takes to draw on (s): about a pen's speed, between 0.35 and 0.6 s. */
export const DRAW_TIME: Record<string, number> = { circle: 0.55, box: 0.6, arrow: 0.5, underline: 0.35, highlight: 0.4, check: 0.35, cross: 0.45, bracket: 0.4, spotlight: 0.3 };

/**
 * A callout's events: a hand-drawn mark (sketch.ts) in its colour over a soft dark shadow, so it
 * reads on any picture. "draw" (the default) reveals the stroke along its path, one event a frame,
 * the arrowhead landing last with a small overshoot; then it holds, and leaves by fading (or
 * un-drawing). A label goes beside it.
 */
export function callout(c: Callout, W: number, H: number, fps = 30): Ev[] {
  const m = metrics(W, H);
  const color = c.color || ACCENT;
  const out: Ev[] = [];
  const r = rng(`${c.id}:${c.shape}`);
  const width = Math.max(4, 11 * m.unit);
  const px = (b: number[]) => ({ x: b[0] * W, y: b[1] * H, w: Math.max(4, b[2] * W), h: Math.max(4, b[3] * H) });
  const b = px(c.box ?? [0.4, 0.4, 0.2, 0.2]);
  if (c.shape === "spotlight") {
    // the frame dimmed around a soft-edged hole (an ellipse a little larger than the box)
    const outer = `m ${-W * 4} ${-H * 4} l ${W * 12} ${-H * 4} l ${W * 12} ${H * 12} l ${-W * 4} ${H * 12}`; // (past the edges, so the blur never lightens them)
    const cx = (b.x + b.w / 2) * 8;
    const cy = (b.y + b.h / 2) * 8;
    const a = ((b.w * 1.3) / 2) * 8;
    const bb = ((b.h * 1.3) / 2) * 8;
    const k = 0.5523;
    const R8 = Math.round;
    const hole = `m ${R8(cx)} ${R8(cy - bb)} b ${R8(cx - k * a)} ${R8(cy - bb)} ${R8(cx - a)} ${R8(cy - k * bb)} ${R8(cx - a)} ${R8(cy)} b ${R8(cx - a)} ${R8(cy + k * bb)} ${R8(cx - k * a)} ${R8(cy + bb)} ${R8(cx)} ${R8(cy + bb)} b ${R8(cx + k * a)} ${R8(cy + bb)} ${R8(cx + a)} ${R8(cy + k * bb)} ${R8(cx + a)} ${R8(cy)} b ${R8(cx + a)} ${R8(cy - k * bb)} ${R8(cx + k * a)} ${R8(cy - bb)} ${R8(cx)} ${R8(cy - bb)}`;
    const dur = Math.round((c.end - c.start) * 1000);
    out.push({ layer: 9, start: c.start, end: c.end, style: "Shape", text: `{\\an7\\pos(0,0)\\fad(350,${Math.max(0, Math.min(350, dur - 360))})\\1c&H000000&\\1a\\1a&H58&H48&\\bord0\\shad0\\blur${Math.round(18 * m.unit)}\\p4}${outer} ${hole}{\\p0}` });
    if (c.label) out.push(labelEv(c.label, b.x + b.w / 2, b.y + b.h * 1.2, W, H, c, "below"));
    return out;
  }
  let mark: Mark;
  let head = false;
  if (c.shape === "circle") mark = circleMark(b.x, b.y, b.w, b.h, width, r);
  else if (c.shape === "box") mark = boxMark(b.x, b.y, b.w, b.h, width, r);
  else if (c.shape === "underline") mark = underlineMark(b.x, b.y, b.w, b.h, width, r);
  else if (c.shape === "highlight") mark = highlightMark(b.x, b.y, b.w, b.h, r);
  else if (c.shape === "check") mark = checkMark(b.x, b.y, b.w, b.h, width, r);
  else if (c.shape === "cross") mark = crossMark(b.x, b.y, b.w, b.h, width, r);
  else if (c.shape === "bracket") mark = bracketMark(b.x, b.y, b.w, b.h, width, r);
  else {
    const tip: P = c.tip ? [c.tip[0] * W, c.tip[1] * H] : [b.x + b.w / 2, b.y + b.h / 2];
    let tail: P;
    if (c.tail) tail = [c.tail[0] * W, c.tail[1] * H];
    else {
      // from the side with more room, about a fifth of the frame long
      const L = Math.min(W, H) * 0.24;
      // from outside in (toward the nearer edge, where a talking head usually isn't), kept in frame
      let sx = tip[0] > W / 2 ? 1 : -1;
      let sy = tip[1] > H / 2 ? 1 : -1;
      if (tip[0] + sx * L * 0.85 > W - m.mx || tip[0] + sx * L * 0.85 < m.mx) sx = -sx;
      if (tip[1] + sy * L * 0.55 > H - m.my || tip[1] + sy * L * 0.55 < m.my) sy = -sy;
      tail = [tip[0] + sx * L * 0.85, tip[1] + sy * L * 0.55];
    }
    mark = arrowMark(tail, tip, width * 1.05, r);
    head = true;
  }
  const hi = c.shape === "highlight";
  const shadowTag = `\\1c&H000000&\\1a&H${hi ? "C8" : "60"}&\\bord0\\shad0\\blur${Math.max(2, Math.round(6 * m.unit))}`;
  const inkTag = hi ? `\\1c${tagCol(color)}\\1a&H8C&\\bord0\\shad0\\blur${Math.max(1, Math.round(1.5 * m.unit))}` : `\\1c${tagCol(color)}\\1a&H00&\\bord0\\shad0\\blur0.7`;
  const grow = hi ? 0 : Math.max(3, 5 * m.unit);
  const pair = (start: number, end: number, f: number, extra = "") => {
    if (end - start < 0.001) return;
    const ink = markAt(mark, f, 0, head);
    if (!ink) return;
    out.push({ layer: 10, start, end, style: "Shape", text: `{\\an7\\pos(0,0)${extra}${shadowTag}\\p4}${markAt(mark, f, grow, head)}{\\p0}` });
    out.push({ layer: 11, start, end, style: "Shape", text: `{\\an7\\pos(0,0)${extra}${inkTag}\\p4}${ink}{\\p0}` });
  };
  const total = c.end - c.start;
  const exitT = c.exit === "cut" ? 0 : Math.min(0.25, total / 4);
  const anim = c.animate ?? "draw";
  const half = 0.5 / fps; // (events change between frames, never on one)
  const frameT = (k: number) => c.start + k / fps - half;
  if (anim === "draw") {
    const D = Math.min(DRAW_TIME[c.shape] ?? 0.5, Math.max(0.15, total - exitT - 0.2));
    const K = Math.max(1, Math.round(D * fps));
    for (let k = 0; k < K; k++) pair(Math.max(c.start, frameT(k)), frameT(k + 1), (k + 1) / K);
    const holdEnd = c.exit === "undraw" ? c.end - exitT : c.end;
    pair(frameT(K), holdEnd, 1, c.exit === "fade" || !c.exit ? `\\fad(0,${Math.round(exitT * 1000)})` : "");
    if (c.exit === "undraw") {
      const U = Math.max(1, Math.round(exitT * fps));
      const t0 = c.end - exitT;
      for (let k = 0; k < U; k++) pair(t0 + k / fps, t0 + (k + 1) / fps, 1 - (k + 1) / (U + 1));
    }
  } else {
    const fadeIn = anim === "fade" ? 220 : 120;
    const pop = anim === "pop" ? `\\org(${Math.round(b.x + b.w / 2)},${Math.round(b.y + b.h / 2)})\\fscx85\\fscy85\\t(0,180,0.5,\\fscx100\\fscy100)` : "";
    pair(c.start, c.end, 1, `\\fad(${fadeIn},${Math.round(exitT * 1000)})${pop}`);
  }
  if (c.label) {
    const t0 = head ? mark.strokes[0].pts[0] : null;
    const tipY = head ? mark.strokes[1].pts[0][1] : 0;
    const where = t0 ? (t0[1] < tipY ? "above" : "below") : "below";
    const lx = t0 ? t0[0] : b.x + b.w / 2;
    const ly = t0 ? t0[1] : b.y + b.h * 1.25 + width * 2;
    out.push(labelEv(c.label, lx, ly, W, H, { ...c, start: c.start + (anim === "draw" ? (DRAW_TIME[c.shape] ?? 0.5) * 0.6 : 0) }, where));
  }
  return out;
}

function labelEv(text: string, x: number, y: number, W: number, H: number, c: Callout, where: "above" | "below"): Ev {
  // a sticker: the words on a pill of the mark's colour, tilted a touch, popping in
  const m = metrics(W, H);
  const cx = Math.max(m.mx + W * 0.08, Math.min(W - m.mx - W * 0.08, x));
  const cy = Math.max(m.my + H * 0.03, Math.min(H - m.my - H * 0.03, where === "above" ? y - H * 0.045 : y + H * 0.045));
  const color = c.color || ACCENT;
  const ink = dark(color) ? "&HFFFFFF&" : "&H141414&";
  const tilt = (rng(c.id + ":label")() - 0.5) * 6;
  return { layer: 12, start: c.start, end: c.end, style: "Sticker", text: `{\\an5\\pos(${R(cx)},${R(cy)})\\frz${tilt.toFixed(1)}\\1c${ink}\\3c${tagCol(color)}\\4c&H000000&\\4a&H90&\\fad(120,180)\\fscx60\\fscy60\\t(0,140,\\fscx108\\fscy108)\\t(140,240,\\fscx100\\fscy100)}${esc(text)}` };
}

/** Whether a colour is dark (white words read on it). */
export function dark(hex: string): boolean {
  const m = /^#?([0-9a-f]{6})$/i.exec(hex ?? "");
  if (!m) return false;
  const n = parseInt(m[1], 16);
  const lum = 0.2126 * ((n >> 16) & 255) + 0.7152 * ((n >> 8) & 255) + 0.0722 * (n & 255);
  return lum < 140;
}

// ---------------------------------------------------------------- text

export type TextAnim = "pop" | "rise" | "slide" | "wipe" | "words" | "fade";
export type TextOp = { text: string; sub?: string; style: "title" | "lower-third" | "label" | "keyword" | "end-card"; pos?: number[] | null; start: number; end: number; plate?: boolean; anim?: TextAnim; color?: string };
/** Each style's entrance when none is asked for. */
export const TEXT_ANIM: Record<TextOp["style"], TextAnim> = { title: "rise", "end-card": "rise", "lower-third": "wipe", label: "pop", keyword: "pop" };

/** Breaks a line into at most n lines of about equal length (never inside a word). */
export function balance(text: string, n: number, maxChars: number): string[] {
  const words = text.trim().split(/\s+/).filter(Boolean);
  if (!words.length) return [];
  const total = text.trim().length;
  if (total <= maxChars || n <= 1) return [words.join(" ")];
  const lines = Math.min(n, Math.ceil(total / maxChars));
  const target = total / lines;
  const out: string[] = [];
  let cur = "";
  for (const w of words) {
    if (cur && (cur + " " + w).length > target * 1.15 && out.length < lines - 1) {
      out.push(cur);
      cur = w;
    } else cur = cur ? `${cur} ${w}` : w;
  }
  if (cur) out.push(cur);
  return out;
}

/**
 * Kinetic entrances (all eased, none linear): pop (scales past 100% and settles), rise (comes up
 * 3% of the frame while its letters close in), slide (in from the left, frame by frame, ease-out),
 * wipe (revealed left to right behind an accent bar, the lower-third look), words (word by word,
 * each flashing the accent as it lands), fade.
 */
export function textEvents(o: TextOp, W: number, H: number, fps = 30): Ev[] {
  const m = metrics(W, H);
  const dur = Math.round((o.end - o.start) * 1000);
  const fade = (a: number, b: number) => `\\fad(${Math.min(a, dur / 3) | 0},${Math.min(b, dur / 3) | 0})`;
  const vertical = H > W;
  const plate = o.plate ? `\\4c&H141414&\\4a&H50&\\shad${Math.round(18 * m.unit)}\\xshad0\\yshad0` : "";
  const accent = tagCol(o.color || ACCENT);
  const anim = o.anim ?? TEXT_ANIM[o.style];
  const out: Ev[] = [];
  const u = m.unit;
  /** The entrance's tags (an5/an7 text at x, y), and any extra events (slide's frames). */
  const enter = (layer: number, style: string, an: number, x: number, y: number, body: string, startAt = o.start, extra = ""): void => {
    const t0 = startAt;
    const pos = `\\an${an}\\pos(${R(x)},${R(y)})`;
    if (style !== "Label" && style !== "Key") extra += `\\blur${Math.round(5 * u)}`;
    if (anim === "slide") {
      const n = Math.max(1, Math.round(0.4 * fps));
      const dx = Math.min(W, H) * 0.06;
      for (let k = 0; k < n; k++) {
        const e = 1 - Math.pow(1 - (k + 1) / n, 3);
        const a = Math.round(255 * (1 - e));
        out.push({ layer, start: t0 + k / fps, end: t0 + (k + 1) / fps, style, text: `{\\an${an}\\pos(${R(x - dx * (1 - e))},${R(y)})\\alpha&H${a.toString(16).padStart(2, "0").toUpperCase()}&${extra}${plate}}${body}` });
      }
      out.push({ layer, start: t0 + n / fps, end: o.end, style, text: `{${pos}\\fad(0,${Math.min(250, dur / 3) | 0})${extra}${plate}}${body}` });
      return;
    }
    let tags = "";
    if (anim === "pop") tags = `\\fad(90,${Math.min(180, dur / 3) | 0})\\fscx70\\fscy70\\t(0,140,0.7,\\fscx110\\fscy110)\\t(140,260,1.4,\\fscx100\\fscy100)`;
    else if (anim === "rise") tags = `\\move(${R(x)},${R(y + H * 0.03)},${R(x)},${R(y)},0,450)\\fsp${Math.round(14 * u)}\\t(0,600,0.45,\\fsp0)${fade(300, 300)}`;
    else if (anim === "wipe") {
      // a clip opening left to right, ease-out
      const w = W;
      tags = `\\clip(${R(x - 4)},${R(y - H * 0.2)},${R(x - 4)},${R(y + H * 0.2)})\\t(80,480,0.45,\\clip(${R(x - 4)},${R(y - H * 0.2)},${R(w)},${R(y + H * 0.2)}))${fade(0, 250)}`;
    } else if (anim === "words") {
      // every word hidden, then landing one after another in the accent, settling to white
      const words = body.split(" ");
      const step = Math.min(220, Math.max(90, (Math.min(dur, 2400) * 0.5) / Math.max(1, words.length)));
      const b = words.map((w, i) => `{\\alpha&HFF&\\t(${Math.round(i * step)},${Math.round(i * step + 90)},\\alpha&H00&\\1c${accent})\\t(${Math.round(i * step + 220)},${Math.round(i * step + 420)},\\1c&HFFFFFF&)}${w}`).join(" ");
      out.push({ layer, start: t0, end: o.end, style, text: `{${pos}\\fad(0,${Math.min(250, dur / 3) | 0})${extra}${plate}}${b}` });
      return;
    } else tags = fade(220, 250);
    // (libass takes the first of \pos and \move: a moving entrance gives only its \move)
    out.push({ layer, start: t0, end: o.end, style, text: `{${tags.includes("\\move(") ? `\\an${an}` : pos}${tags}${extra}${plate}}${body}` });
  };
  if (o.style === "title" || o.style === "end-card") {
    const max = vertical ? 16 : 26;
    const lines = balance(o.text, 3, max);
    const cx = o.pos ? o.pos[0] * W : W / 2;
    const cy = o.pos ? o.pos[1] * H : o.style === "end-card" ? H * 0.42 : H * (o.sub ? 0.45 : 0.5);
    enter(20, "Title", 5, cx, cy, escLines(lines), o.start, o.plate ? `\\bord${Math.round(3 * u)}` : "");
    if (o.sub) {
      const subY = cy + (Math.min(W, H) * 0.075 * lines.length) / 2 + Math.min(W, H) * 0.05;
      // the accent rule between title and sub, drawn out from the middle
      const half = Math.min(W, H) * 0.06;
      const rule = `m ${R(-half)} 0 l ${R(half)} 0 l ${R(half)} ${R(5 * u)} l ${R(-half)} ${R(5 * u)}`;
      out.push({ layer: 20, start: o.start + 0.2, end: o.end, style: "Shape", text: `{\\an5\\pos(${R(cx)},${R(subY - Math.min(W, H) * 0.035)})\\1c${accent}\\1a&H00&\\bord0\\shad0\\fscx0\\t(0,400,0.45,\\fscx100)${fade(0, 250)}\\p1}${rule}{\\p0}` });
      out.push({ layer: 20, start: o.start + 0.3, end: o.end, style: "Sub", text: `{\\an5\\blur${Math.round(4 * u)}${fade(300, 250)}\\move(${R(cx)},${R(subY + 12 * u)},${R(cx)},${R(subY)},0,400)${plate}}${esc(o.sub)}` });
    }
  } else if (o.style === "lower-third") {
    // name over role at the bottom left, clear of the caption zone (captions move up); an accent
    // bar wipes in first and the name is revealed from it
    const x = o.pos ? o.pos[0] * W : m.mx;
    const y = o.pos ? o.pos[1] * H : H * (vertical ? 0.66 : 0.73);
    const nameSize = Math.round(Math.min(W, H) * 0.05);
    const barH = nameSize * (o.sub ? 2.75 : 1.35);
    const bw = Math.max(4, Math.round(7 * u));
    out.push({ layer: 21, start: o.start, end: o.end, style: "Shape", text: `{\\an7\\pos(${R(x)},${R(y - nameSize * 0.1)})\\1c${accent}\\1a&H00&\\bord0\\shad0\\fscy0\\t(0,260,0.5,\\fscy100)${fade(0, 250)}\\p1}m 0 0 l ${bw} 0 l ${bw} ${R(barH)} l 0 ${R(barH)}{\\p0}` });
    const tx = x + bw + Math.round(16 * u);
    enter(21, "L3a", 7, tx, y, esc(o.text), o.start + 0.1);
    if (o.sub) out.push({ layer: 21, start: o.start + 0.25, end: o.end, style: "L3b", text: `{\\an7\\pos(${R(tx)},${R(y + nameSize * 1.45)})\\blur${Math.round(4 * u)}${fade(300, 250)}\\clip(${R(tx - 4)},0,${R(tx - 4)},${H})\\t(0,420,0.45,\\clip(${R(tx - 4)},0,${W},${H}))}${esc(o.sub)}` });
  } else if (o.style === "label") {
    const x = o.pos ? o.pos[0] * W : W / 2;
    const y = o.pos ? o.pos[1] * H : H * 0.15;
    enter(21, "Label", 5, x, y, esc(o.text));
  } else if (o.style === "keyword") {
    const x = o.pos ? o.pos[0] * W : W / 2;
    const y = o.pos ? o.pos[1] * H : H * (vertical ? 0.4 : 0.32);
    enter(22, "Key", 5, x, y, esc(o.text.toUpperCase()));
  }
  return out;
}

/** The longest line a text style takes (warns past it). */
export const TEXT_LIMITS: Record<string, number> = { title: 60, "end-card": 80, "lower-third": 40, label: 48, keyword: 18 };
export const tag = { col: tagCol, alpha: tagAlpha };
