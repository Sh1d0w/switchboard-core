// Visual test of the hand-drawn callouts: each mark drawn over a frame, caught at 0%, 30%, 60%
// and 100% of its draw-on, as one contact sheet. node effects.ts <frame.png> <out.png> [shapes json]
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { callout, DRAW_TIME, script, textEvents } from "../ass.ts";

const [frame, out, spec] = process.argv.slice(2);
const W = 1920;
const H = 1080;
const fps = 30;
const marks: any[] = spec
  ? JSON.parse(spec)
  : [
      { shape: "circle", box: [0.62, 0.42, 0.09, 0.25], label: "New plant" },
      { shape: "arrow", tip: [0.665, 0.47], label: "Look here" },
      { shape: "box", box: [0.66, 0.935, 0.155, 0.05] },
      { shape: "underline", box: [0.055, 0.935, 0.135, 0.05] },
      { shape: "highlight", box: [0.055, 0.935, 0.135, 0.05] },
      { shape: "check", box: [0.05, 0.3, 0.08, 0.14] },
      { shape: "cross", box: [0.2, 0.3, 0.08, 0.14] },
      { shape: "bracket", box: [0.66, 0.5, 0.2, 0.3] },
      { shape: "spotlight", box: [0.34, 0.27, 0.16, 0.36] },
    ];
const tmp = fs.mkdtempSync(path.join(os.tmpdir(), "fx-"));
const tiles: string[] = [];
const fr = [0, 0.3, 0.6, 1];
marks.forEach((m, i) => {
  const D = m.text ? (m.anim === "words" ? 1.2 : 0.6) : (DRAW_TIME[m.shape] ?? 0.5);
  const evs = m.text ? textEvents({ ...m, start: 0.5, end: 2.5 }, W, H, fps) : callout({ id: `fx${i}`, start: 0.5, end: 2.5, ...m }, W, H, fps);
  const ass = path.join(tmp, `${i}.ass`);
  fs.writeFileSync(ass, script(W, H, evs));
  fr.forEach((f, k) => {
    const t = 0.5 + Math.round(f * D * fps) / fps;
    const tile = path.join(tmp, `${i}-${k}.png`);
    execFileSync("ffmpeg", ["-v", "error", "-y", "-loop", "1", "-framerate", String(fps), "-t", "3", "-i", frame, "-vf",
      `scale=${W}:${H},ass=${ass},trim=start=${t.toFixed(4)},setpts=PTS-STARTPTS,scale=640:360,drawtext=fontfile=/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf:text='${m.shape ?? m.style + " " + (m.anim ?? "")} ${Math.round(f * 100)} pct':x=10:y=10:fontsize=22:fontcolor=white:box=1:boxcolor=black@0.6`,
      "-frames:v", "1", tile]);
    tiles.push(tile);
  });
});
const rows = marks.length;
const inputs = tiles.flatMap((t) => ["-i", t]);
const layout = tiles.map((_, k) => `${(k % 4) * 640}_${Math.floor(k / 4) * 360}`).join("|");
execFileSync("ffmpeg", ["-v", "error", "-y", ...inputs, "-filter_complex", `${tiles.map((_, k) => `[${k}]`).join("")}xstack=inputs=${tiles.length}:layout=${layout}`, "-frames:v", "1", out]);
fs.rmSync(tmp, { recursive: true, force: true });
console.log(`${rows} rows -> ${out}`);
