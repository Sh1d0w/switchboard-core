// switchboard_video: the user's review notes (.sbnotes.json, 2.6): read strictly, each mapped
// from the version the user watched to the sources and the current edit, drawn on the frame the
// user marked (their mark: a point or an area), described in words, and registered as N1, N2 …
// so ops can name them. A mark says where a note is about, never what to draw: the note's words
// say what to do. Format 2 has marks (point, area); format 1's shapes are read as marks (a box
// or a circle is the area it covered, an arrow the point it pointed at), since files of it exist.

import fs from "node:fs";
import path from "node:path";
import { header } from "./ass.ts";
import { windowAt, type CamSeg } from "./camera.ts";
import { clock, ffmpeg, fail, inWork, readJSON, round3, shown } from "./media.ts";
import { dirOf, list, load, opRange, place, toEdit, type NoteRef, type Point, type Project } from "./project.ts";
import { FONT, sheet, type Tile } from "./look.ts";
import { phrasesOf } from "./transcript.ts";
import { ribbon, type P } from "./sketch.ts";

const MAX_BYTES = 256 * 1024;
const MAX_NOTES = 50;

/** A note as read: its mark, a point [x, y] or an area [x, y, w, h] in fractions of the frame, or none. */
export type RawNote = { n: number; at: number; to: number | null; mark: "point" | "area" | null; area: number[] | null; point: number[] | null; text: string };
export type NotesFile = { sbnotes: 1 | 2; artifact: string; version: number; title: string; duration: number; width: number; height: number; fps: number; notes: RawNote[] };

const frac = (v: unknown, n: number, what: string): number[] | null => {
  if (v === undefined || v === null) return null;
  if (!Array.isArray(v) || v.length !== n || v.some((x) => typeof x !== "number" || !isFinite(x) || x < -0.001 || x > 1.001)) fail(`${what} must be ${n} fractions of the frame (0–1)`);
  return (v as number[]).map((x) => round3(Math.max(0, Math.min(1, x))));
};

/** Reads and checks a notes file. */
export function readNotes(file: string): NotesFile {
  const real = inWork(file);
  const st = fs.statSync(real);
  if (st.size > MAX_BYTES) fail(`${shown(real)} is ${Math.round(st.size / 1024)} KB: a notes file is at most 256 KB`);
  let j: any;
  try {
    j = JSON.parse(fs.readFileSync(real, "utf8"));
  } catch (e: any) {
    fail(`${shown(real)} isn't JSON: ${e.message}`);
  }
  if (j?.sbnotes !== 1 && j?.sbnotes !== 2) fail(`${shown(real)} isn't a review notes file (sbnotes 1 or 2)`);
  const v1 = j.sbnotes === 1;
  if (typeof j.artifact !== "string" || !j.artifact) fail("the notes file names no artifact");
  if (!Number.isInteger(j.version) || j.version < 1) fail("the notes file names no version");
  if (!Array.isArray(j.notes) || !j.notes.length) fail("the notes file has no notes");
  if (j.notes.length > MAX_NOTES) fail(`${j.notes.length} notes: at most ${MAX_NOTES}`);
  const dur = Number(j.duration) || 0;
  const notes: RawNote[] = j.notes.map((x: any, i: number) => {
    const n = Number.isInteger(x?.n) && x.n > 0 ? x.n : i + 1;
    const at = Number(x?.at);
    if (!isFinite(at) || at < 0 || (dur && at > dur + 0.05)) fail(`note ${n}: at must be a time in the video`);
    const to = x?.to === undefined || x?.to === null ? null : Number(x.to);
    if (to !== null && (!isFinite(to) || to < at)) fail(`note ${n}: to must be after at`);
    const text = String(x?.text ?? "").trim();
    if (!text) fail(`note ${n} has no text`);
    let mark: RawNote["mark"] = null;
    let area: number[] | null = null;
    let point: number[] | null = null;
    if (v1) {
      // format 1 named the mark by a shape: a box or a circle covered an area, an arrow pointed at its tip
      const shape = x?.shape ?? null;
      if (shape !== null && !["box", "circle", "arrow", "point"].includes(shape)) fail(`note ${n}: shape ${JSON.stringify(shape)} isn't box, circle, arrow or point`);
      if (shape === "box" || shape === "circle") area = frac(x?.box, 4, `note ${n}'s box`);
      else if (shape === "arrow") point = frac(x?.tip, 2, `note ${n}'s tip`);
      else if (shape === "point") point = frac(x?.point, 2, `note ${n}'s point`);
    } else {
      const m = x?.mark ?? null;
      if (m !== null && m !== "point" && m !== "area") fail(`note ${n}: mark ${JSON.stringify(m)} isn't point or area`);
      if (m === "area") area = frac(x?.area, 4, `note ${n}'s area`);
      else if (m === "point") point = frac(x?.point, 2, `note ${n}'s point`);
    }
    if (area) {
      // (kept in the frame, and never a line: a hundredth of the frame each way at least)
      const w = Math.max(0.01, Math.min(area[2], 1 - area[0]));
      const h = Math.max(0.01, Math.min(area[3], 1 - area[1]));
      area = [Math.min(area[0], 1 - w), Math.min(area[1], 1 - h), w, h].map(round3);
      mark = "area";
    }
    else if (point) mark = "point";
    return { n, at, to, mark, area, point, text: text.slice(0, 2000) };
  });
  return { sbnotes: j.sbnotes, artifact: j.artifact, version: j.version, title: String(j.title ?? "").replace(/[\u0000-\u001f\u007f]/g, " ").slice(0, 200), duration: dur, width: Number(j.width) || 0, height: Number(j.height) || 0, fps: Number(j.fps) || 0, notes };
}

type Version = { version: number; artifact: string; duration: number; W: number; H: number; fps: number; timeline: { segs: { src: string; a: number; b: number; rate?: number; hold?: number; t0: number; t1: number }[]; camera?: CamSeg[] }; ops: any[]; review: string };

/**
 * The window a version showed at t, [scale, cx, cy] ([1, 0.5, 0.5]: the whole picture). From
 * the camera's path kept with the version (the one its render drew: glides, crops and all); a
 * version from before that was kept has none (null), and its marks are read as they always were.
 */
export function windowIn(v: { timeline: { camera?: CamSeg[]; [k: string]: unknown } }, t: number): number[] | null {
  if (!v.timeline.camera) return null;
  const w = windowAt(v.timeline.camera, t);
  return [w.scale, w.cx, w.cy].map((x) => Math.round(x * 1e5) / 1e5);
}

/** The project that made this artifact's version (in this chat's work directory), and that version's record. */
export function findVersion(artifact: string, version: number): { p: Project; v: Version } | null {
  for (const name of list()) {
    const p = load(name);
    if (p.artifact !== artifact) continue;
    const f = path.join(dirOf(name), "versions", `v${version}.json`);
    const v = readJSON<Version | null>(f, null);
    if (v) return { p, v };
  }
  return null;
}

/** A time in the version to the source point it showed. */
function toSourceIn(v: Version, t: number): Point | null {
  const segs = v.timeline.segs;
  const s = segs.find((x) => t >= x.t0 - 1e-6 && t < x.t1) ?? (t >= (segs[segs.length - 1]?.t1 ?? 0) - 0.05 ? segs[segs.length - 1] : undefined);
  if (!s) return null;
  return { src: s.src, t: round3(s.hold ? s.a : Math.min(s.b, s.a + (t - s.t0) * (s.rate || 1))) };
}

/** The user's mark as libass drawing commands (red, where they put it), for the frame they marked:
 * a point as a crosshair (a ring with four ticks), an area as its rectangle. */
function markScript(n: RawNote, W: number, H: number): string {
  const red = "&H5A2DFF&";
  const w = Math.max(3, Math.round(Math.min(W, H) / 160));
  const ev = (d: string) => `Dialogue: 5,0:00:00.00,0:00:10.00,Shape,,0,0,0,,{\\an7\\pos(0,0)\\1c${red}\\1a&H00&\\bord0\\shad0\\p4}${d}{\\p0}`;
  const line = (pts: P[]) => ribbon({ pts, width: w, taperIn: 0, taperOut: 0, pressure: 0 });
  const out: string[] = [];
  if (n.mark === "area" && n.area) {
    const [x, y, bw, bh] = [n.area[0] * W, n.area[1] * H, n.area[2] * W, n.area[3] * H];
    out.push(ev(line([[x, y], [x + bw, y], [x + bw, y + bh], [x, y + bh], [x, y]])));
  } else if (n.mark === "point" && n.point) {
    const c: P = [n.point[0] * W, n.point[1] * H];
    const r = w * 3;
    const pts: P[] = [];
    for (let i = 0; i <= 36; i++) pts.push([c[0] + Math.cos((i / 36) * Math.PI * 2) * r, c[1] + Math.sin((i / 36) * Math.PI * 2) * r]);
    out.push(ev(line(pts)));
    for (const [dx, dy] of [[1, 0], [-1, 0], [0, 1], [0, -1]]) out.push(ev(line([[c[0] + dx * r * 0.45, c[1] + dy * r * 0.45], [c[0] + dx * r * 1.9, c[1] + dy * r * 1.9]])));
  }
  return `${header(W, H)}\n${out.join("\n")}\n`;
}

/** What is on screen in the edit at t, in words: the ops that cover it. */
function onScreen(p: Project, t: number): string {
  const pl = place(p);
  const xs = p.ops.filter((o) => {
    const r = opRange(pl, o);
    return r && t >= r[0] - 0.05 && t <= r[1] + 0.05 && ["zoom", "callout", "text", "overlay", "caption"].includes(o.op);
  });
  return xs.map((o) => `${o.op === "overlay" ? o.as : o.op} ${o.id}${o.op === "zoom" ? ` (${o.scale}×)` : o.text ? ` "${String(o.text).slice(0, 30)}"` : o.shape ? ` (${o.shape})` : ""}`).join(", ");
}

// (as the apps write the message: thousandths of the frame, a whole percent half up)
const th = (v: number) => Math.round(v * 1000);
const pc = (m: number) => Math.floor((m + 5) / 10);

/** A note's mark in words, as the message says it: where, never a shape. */
export function markWords(n: Pick<RawNote, "mark" | "area" | "point">): string {
  if (n.mark === "area" && n.area) {
    const [x, y, w, h] = n.area.map(th);
    return `the user marked an area ${pc(x)}–${pc(Math.min(1000, x + w))}% from the left, ${pc(y)}–${pc(Math.min(1000, y + h))}% from the top`;
  }
  if (n.mark === "point" && n.point) return `the user pointed at ${pc(th(n.point[0]))}% from the left, ${pc(th(n.point[1]))}% from the top`;
  return "no mark on the picture (the moment only)";
}

/** Loads the notes, maps and registers them; returns the text and the sheets' paths (6 notes a sheet). */
export async function loadNotes(file: string, page: number): Promise<{ p: Project; text: string; image: string | null }> {
  const nf = readNotes(file);
  const found = findVersion(nf.artifact, nf.version);
  if (!found) {
    fail(
      `version ${nf.version} of this video wasn't made in this chat (no project here delivered it), so its timeline isn't here. ` +
        "Make a new project from the delivered video (download it to /work, then new) and apply the notes to it: earlier edits can't be undone there, only added to.",
    );
  }
  const { p, v } = found!;
  const pl = place(p);
  const phr = phrasesOf(p);
  const refs: NoteRef[] = [];
  const lines: string[] = [];
  for (const n of nf.notes) {
    const at = toSourceIn(v, n.at);
    const to = n.to !== null ? toSourceIn(v, n.to) : null;
    const now = at ? toEdit(pl, at, "after", 1) : null;
    refs.push({ n: n.n, text: n.text, mark: n.mark, box: n.area ?? (n.point ? boxAround(n.point) : null), point: n.point, at, to, vAt: n.at, vTo: n.to });
    const src = at ? p.sources.find((s) => s.id === at.src) : null;
    const ph = at ? phr.find((x) => x.src === at.src && at.t >= x.s - 0.1 && at.t <= x.e + 0.1) : null;
    const scr = now !== null ? onScreen(p, now) : "";
    lines.push(
      `N${n.n} · v${nf.version} ${clock(n.at)}${n.to !== null ? `–${clock(n.to)}` : ""} · ` +
        (src && at ? `${src.kind === "card" ? `title card ${src.id}` : `clip ${src.id} (${path.basename(src.file)} at ${clock(at.t)})`}` : "a moment no longer in the sources") +
        ` · now ${now === null ? "cut from the edit" : clock(now)}` +
        // (what is said there is context: the note's change still starts at its own moment)
        (ph ? ` · speech there: ${ph.id} "${ph.text.slice(0, 60)}"` : "") +
        (scr ? ` · on screen: ${scr}` : "") +
        ` · ${markWords(n)}\n   "${n.text}"`,
    );
  }
  // (the window each mark was made in, at the frame the user marked)
  for (const r of refs) {
    const on = windowIn(v, r.vTo !== null ? (r.vAt + r.vTo) / 2 : r.vAt);
    if (on) r.on = on;
  }
  p.notes = { artifact: nf.artifact, version: nf.version, file: inWork(file), list: refs, answered: false };
  // frames: the version's review copy at the note's time, the user's mark drawn on it
  const per = 6;
  const pages = Math.ceil(nf.notes.length / per);
  const pg = Math.max(1, Math.min(pages, page || 1));
  const tmp = path.join(dirOf(p.name), "look");
  fs.mkdirSync(tmp, { recursive: true });
  const tiles: Tile[] = [];
  let image: string | null = null;
  if (fs.existsSync(v.review)) {
    const W = 640;
    const H = Math.round((W * v.H) / v.W / 2) * 2;
    for (const n of nf.notes.slice((pg - 1) * per, pg * per)) {
      const png = path.join(tmp, `note-${n.n}.png`);
      const ass = path.join(tmp, `note-${n.n}.ass`);
      fs.writeFileSync(ass, markScript(n, W, H));
      const mid = n.to !== null ? (n.at + n.to) / 2 : n.at;
      await ffmpeg(["-ss", String(Math.max(0, mid)), "-i", v.review, "-frames:v", "1", "-vf", `scale=${W}:${H},ass=filename=${ass}`, "-update", "1", png], "drawing a note's frame");
      fs.rmSync(ass, { force: true });
      // (a range shows its middle: the label says that time, not the range's start)
      tiles.push({ png, label: n.to !== null ? `N${n.n} ${clock(mid)} (${clock(n.at)}–${clock(n.to)})` : `N${n.n} ${clock(n.at)}` });
    }
    image = await sheet(tiles, path.join(tmp, `notes-${pg}.png`));
    for (const t of tiles) fs.rmSync(t.png, { force: true });
  }
  void FONT;
  // the examples name this review's own notes (a model copies them as they are)
  const first = nf.notes[0].n;
  const last = nf.notes[nf.notes.length - 1].n;
  const ids = first === last ? `N${first}` : `N${first}…N${last}`;
  const area = nf.notes.find((n) => n.mark === "area");
  const pointed = nf.notes.find((n) => n.mark === "point");
  const range = nf.notes.find((n) => n.to !== null);
  const examples = [
    `at: "N${first}"`,
    ...(area ? [`box: "N${area.n}" (the area)`] : []),
    ...(pointed ? [`point: "N${pointed.n}" (the spot)`] : []),
    ...(range ? [`a range note as from: "N${range.n}" (its whole range)`] : []),
  ].join("; ");
  const text =
    `${nf.notes.length} note${nf.notes.length > 1 ? "s" : ""} on version ${nf.version} of "${nf.title || p.title}" (project ${p.name}).\n` +
    `Marks show where; the note's words say what to do. A mark (a point or an area) is only the place the note is about, never a shape to draw: ` +
    `put a callout in the video only when the words ask for one ("circle this"), fitted to the thing there (look at the frame), not to the mark.\n` +
    `Timing is exact: a note's change starts at its moment (at: "N${first}"), a range note's covers its range, unless the note's words name another moment ("when I say …"). ` +
    `Give the note's id, not a time you type, and don't move it onto a phrase or to fit something else.\n` +
    `Use ${ids} as a time or a place in edit ops (${examples}).\n\n${lines.join("\n")}` +
    (pages > 1 ? `\n\nPage ${pg} of ${pages} of the frames (page: ${pg < pages ? pg + 1 : 1} for more).` : "") +
    `\n\nWhen you deliver, answer every note in changes, one line each: ${nf.notes.map((n) => `{"n": ${n.n}, "status": "done" | "partly" | "skipped", "text": "…"}`).slice(0, 3).join(", ")}${nf.notes.length > 3 ? ", …" : ""}. "partly" and "skipped" say why and what you can do instead; a change you didn't start at its note's moment says why.`;
  return { p, text, image };
}

// (a tenth of the frame round the point, kept in the frame)
const boxAround = (pt: number[]) => [round3(Math.min(0.9, Math.max(0, pt[0] - 0.05))), round3(Math.min(0.9, Math.max(0, pt[1] - 0.05))), 0.1, 0.1];
