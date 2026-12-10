// Visual test of the hand-drawn callouts, as contact sheets to look at:
//   node effects.ts <frame.png> <out-prefix> [marks json]
// <out-prefix>-steps.png: each mark caught at 30% and 60% of its draw-on, as it lands, and held
// (its label in); <out-prefix>-hero[-group].png: the marks flagged "hero" (true or a group's
// name) together on one full-size frame.
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { callout, DRAW_TIME, script, textEvents, type Ev } from "../ass.ts";
import { grayFrame, roomOf } from "../room.ts";

const [frame, prefix, spec] = process.argv.slice(2);
const W = Number(process.env.FX_W || 1920);
const H = Number(process.env.FX_H || 1080);
const fps = 30;
const marks: any[] = spec
  ? JSON.parse(spec)
  : [
      { shape: "circle", box: [0.62, 0.42, 0.09, 0.25], label: "New plant", hero: true },
      { shape: "arrow", tip: [0.665, 0.47], label: "Look here" },
      { shape: "box", box: [0.66, 0.78, 0.155, 0.05] },
      { shape: "underline", box: [0.06, 0.62, 0.135, 0.05], hero: true },
      { shape: "highlight", box: [0.84, 0.62, 0.14, 0.05] },
      { shape: "check", box: [0.05, 0.3, 0.08, 0.14] },
      { shape: "cross", box: [0.2, 0.3, 0.08, 0.14] },
      { shape: "bracket", box: [0.66, 0.5, 0.2, 0.3] },
      { shape: "spotlight", box: [0.34, 0.27, 0.16, 0.36] },
    ];
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "fx-"));
const S = 0.5; // each mark starts here
const tw = 640;
const th = Math.round((tw * H) / W / 2) * 2;
// (as the edit does: each mark fitted to what the frame shows round its box, ops.ts)
const gray = process.env.FX_NO_ROOM ? null : await grayFrame(frame, 0);
const evsOf = (m: any, i: number): Ev[] =>
  m.text ? textEvents({ ...m, start: S, end: S + 2.5 }, W, H, fps) : callout({ id: m.id ?? `fx${i}`, start: S, end: S + 2.5, room: gray ? roomOf(gray, m.box ?? (m.tip ? null : undefined)) : null, ...m }, W, H, fps);
const drawTime = (m: any) => (m.text ? (m.anim === "words" ? 1.2 : 0.6) : (DRAW_TIME[m.shape] ?? 0.5));
// (as the render does: highlighters' ink blended first, "Hi" multiplied on white, "Lit" screened on black)
const frameAt = (evs: Ev[], t: number, out: string, vf = "") => {
  const name = path.join(tmp, path.basename(out));
  fs.writeFileSync(`${name}.ass`, script(W, H, evs.filter((e) => e.style !== "Hi" && e.style !== "Lit")));
  let graph = `[0:v]scale=${W}:${H}:force_original_aspect_ratio=increase,crop=${W}:${H}[b0];`;
  let cur = "[b0]";
  for (const [style, canvas, mode] of [["Hi", "white", "multiply"], ["Lit", "black", "screen"]]) {
    const list = evs.filter((e) => e.style === style);
    if (!list.length) continue;
    fs.writeFileSync(`${name}.${style}.ass`, script(W, H, list));
    graph += `color=c=${canvas}:s=${W}x${H}:r=${fps}:d=${(t + 0.3).toFixed(3)},format=rgb24,ass=${name}.${style}.ass,format=gbrp[h${style}];${cur}format=gbrp[v${style}];[v${style}][h${style}]blend=all_mode=${mode}:shortest=1,format=yuv420p[b${style}];`;
    cur = `[b${style}]`;
  }
  execFileSync("ffmpeg", ["-v", "error", "-y", "-loop", "1", "-framerate", String(fps), "-t", (t + 0.2).toFixed(3), "-i", frame, "-filter_complex",
    `${graph}${cur}ass=${name}.ass,trim=start=${t.toFixed(4)},setpts=PTS-STARTPTS${vf}`, "-frames:v", "1", out]);
};
const tiles: string[] = [];
const cols: [string, (D: number) => number][] = [
  ["30 pct", (D) => 0.3 * D],
  ["60 pct", (D) => 0.6 * D],
  ["landed", (D) => D],
  ["held", (D) => D + 0.45],
];
marks.forEach((m, i) => {
  const D = drawTime(m);
  const evs = evsOf(m, i);
  cols.forEach(([name, at], k) => {
    const t = S + Math.round(at(D) * fps) / fps;
    const tile = path.join(tmp, `${i}-${k}.png`);
    const tag = `${m.shape ?? m.style}${m.style && m.shape ? " " + m.style : ""} ${name}`;
    frameAt(evs, t, tile, `,scale=${tw}:${th},drawtext=fontfile=/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf:text='${tag}':x=8:y=8:fontsize=18:fontcolor=white:box=1:boxcolor=black@0.6`);
    tiles.push(tile);
  });
});
const sheet = (list: string[], out: string, per: number, w: number, h: number) => {
  const inputs = list.flatMap((t) => ["-i", t]);
  const layout = list.map((_, k) => `${(k % per) * w}_${Math.floor(k / per) * h}`).join("|");
  execFileSync("ffmpeg", ["-v", "error", "-y", ...inputs, "-filter_complex", `${list.map((_, k) => `[${k}]`).join("")}xstack=inputs=${list.length}:layout=${layout}:fill=black`, "-frames:v", "1", out]);
};
sheet(tiles, `${prefix}-steps.png`, cols.length, tw, th);
// the hero frames: the marks of each group ("hero": true, or a group's name) together, full size, held
const groups = new Map<string, number[]>();
marks.forEach((m, i) => m.hero && groups.set(m.hero === true ? "hero" : `hero-${m.hero}`, [...(groups.get(m.hero === true ? "hero" : `hero-${m.hero}`) ?? []), i]));
for (const [name, idx] of groups) {
  frameAt(idx.flatMap((i) => evsOf(marks[i], i)), S + Math.max(...idx.map((i) => drawTime(marks[i]))) + 0.5, `${prefix}-${name}.png`);
}
fs.rmSync(tmp, { recursive: true, force: true });
console.log(`${marks.length} marks -> ${prefix}-steps.png ${[...groups.keys()].map((g) => `${prefix}-${g}.png`).join(" ")}`);
