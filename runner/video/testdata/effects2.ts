// Visual test of the effects in a real render (not a drawn frame): an eased zoom with motion blur
// onto a face, callouts' entrances and exits (pop, fade, undraw), kinetic text, at 30, 60 and
// 23.976 fps and in 9:16. Each case is rendered with the tool, then frames at the moments that
// matter are laid out as one contact sheet per case. node effects2.ts <out dir>
// Env: SB_WORK_DIR (holds selfie.mp4), SB_SOCK_DIR, HOME.
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { video } from "../tool.ts";
import { load } from "../project.ts";

const work = process.env.SB_WORK_DIR!;
const outDir = process.argv[2];
fs.mkdirSync(outDir, { recursive: true });
process.env.SB_VIDEO_WAIT = "280";
const ff = (args: string[]) => execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", ...args]);
const until = async (args: any) => {
  let r: any;
  for (let i = 0; i < 12; i++) {
    r = await video(args);
    if (r.isError || !/again to wait/i.test(r.text)) break;
  }
  return r;
};
const log: any = {};
const must = (k: string, r: any) => {
  log[k] = r.text.slice(0, 600);
  if (r.isError) throw new Error(`${k}: ${r.text}`);
};

/** One sheet: a tile per [time, label], 4 a row, each 640 wide. */
function sheet(file: string, shots: [number, string][], name: string, vertical = false) {
  const tw = vertical ? 270 : 640;
  const th = vertical ? 480 : 360;
  const per = vertical ? 6 : 4;
  const tiles = shots.map(([t, label], k) => {
    const tile = path.join(outDir, `.${name}-${k}.png`);
    ff(["-ss", t.toFixed(3), "-i", file, "-frames:v", "1", "-vf",
      `scale=${tw}:${th},drawtext=fontfile=/usr/share/fonts/truetype/dejavu/DejaVuSans-Bold.ttf:text='${label.replace(/[':]/g, " ")} ${t.toFixed(2)}s':x=8:y=8:fontsize=${vertical ? 14 : 20}:fontcolor=white:box=1:boxcolor=black@0.6`, tile]);
    return tile;
  });
  const layout = tiles.map((_, k) => `${(k % per) * tw}_${Math.floor(k / per) * th}`).join("|");
  ff([...tiles.flatMap((t) => ["-i", t]), "-filter_complex", `${tiles.map((_, k) => `[${k}]`).join("")}xstack=inputs=${tiles.length}:layout=${layout}:fill=black`, "-frames:v", "1", path.join(outDir, `${name}.png`)]);
  for (const t of tiles) fs.rmSync(t, { force: true });
}

const face = [0.34, 0.08, 0.22, 0.55];
// 1: the selfie, 30 fps: a zoom with motion blur, marks with each entrance and exit, kinetic text
must("new1", await video({ action: "new", project: "fx30", sources: ["/work/selfie.mp4"] }));
must("edit1", await video({ action: "edit", project: "fx30", ops: [
  { op: "trim", start: 0, end: 12 },
  { op: "zoom", from: 1, to: 4, box: face, scale: 1.6, blur: true },
  { op: "callout", shape: "circle", box: [0.36, 0.12, 0.2, 0.5], from: 5, to: 7, label: "the speaker" },
  { op: "callout", shape: "arrow", tip: [0.55, 0.8], from: 5.3, to: 7, animate: "draw", exit: "undraw" },
  { op: "callout", shape: "box", box: [0.62, 0.1, 0.3, 0.3], from: 7.2, to: 8.6, animate: "pop", exit: "fade" },
  { op: "callout", shape: "spotlight", box: face, from: 8.8, to: 10, animate: "fade" },
  { op: "text", text: "Three things that matter", style: "title", anim: "words", from: 10, to: 12 },
] }));
must("render1", await until({ action: "render", project: "fx30" }));
const f1 = load("fx30").render!.file;
sheet(f1, [[0.9, "before zoom"], [1.25, "zoom easing in (blur)"], [1.6, "zoom in"], [3.5, "zoom held"], [3.8, "easing out"], [4.3, "after"],
  [5.1, "circle drawing"], [5.4, "circle + arrow"], [5.9, "drawn, label"], [6.85, "arrow undraw"], [7.25, "box pop"], [7.5, "box"],
  [8.5, "box fading"], [9.0, "spotlight"], [10.3, "words"], [11.0, "words"]], "real-30fps");

// 2 and 3: a moving test picture at 60 and at 23.976 fps: the same marks, the draw-on as smooth;
// a highlighter (multiplied onto the picture) and a glow arrow
for (const [name, rate] of [["fx60", "60"], ["fx24", "24000/1001"]] as const) {
  const f = path.join(work, `${name}.mp4`);
  ff(["-f", "lavfi", "-i", `testsrc2=s=1280x720:r=${rate}:d=6`, "-f", "lavfi", "-i", "sine=f=440:d=6", "-af", "volume=0.2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", f]);
  must(`new-${name}`, await video({ action: "new", project: name, sources: [`/work/${name}.mp4`] }));
  must(`edit-${name}`, await video({ action: "edit", project: name, ops: [
    { op: "zoom", from: 0.5, to: 2.5, point: [0.5, 0.5], scale: 1.4, blur: true },
    { op: "callout", shape: "circle", box: [0.3, 0.3, 0.4, 0.4], from: 3, to: 5, label: "here" },
    { op: "callout", shape: "underline", box: [0.2, 0.85, 0.6, 0.06], from: 3.3, to: 5, exit: "undraw" },
    { op: "callout", shape: "highlight", box: [0.05, 0.05, 0.45, 0.07], from: 3.6, to: 5.8 },
    { op: "callout", shape: "arrow", tip: [0.75, 0.4], style: "glow", label: "glow", from: 4.2, to: 5.9 },
  ] }));
  must(`render-${name}`, await until({ action: "render", project: name }));
  const fr = load(name).render!;
  log[`${name}-fps`] = fr.fps;
  sheet(fr.file, [[0.6, "zoom easing"], [0.8, "zoom easing"], [1.5, "zoom held"], [2.4, "easing out"], [3.05, "circle start"], [3.2, "circle drawing"], [3.5, "underline drawing"], [4.0, "both"], [4.8, "undraw"], [5.0, "highlight, glow arrow"], [5.5, "highlight, glow arrow"]], `test-${name}`);
}

// 4: the selfie in 9:16: the window on the face, a mark and text inside the safe area
must("new4", await video({ action: "new", project: "fxv", sources: ["/work/selfie.mp4"] }));
must("edit4", await video({ action: "edit", project: "fxv", ops: [
  { op: "trim", start: 0, end: 8 },
  { op: "reframe", aspect: "9:16", focus: face },
] }));
must("edit4b", await video({ action: "edit", project: "fxv", ops: [
  { op: "zoom", from: 1, to: 3, box: [0.2, 0.1, 0.6, 0.4], scale: 1.3, blur: true },
  { op: "callout", shape: "circle", box: [0.15, 0.15, 0.7, 0.35], from: 3.5, to: 5.5, label: "watch" },
  { op: "text", text: "Wait for it", style: "keyword", from: 5.5, to: 7.5 },
] }));
must("render4", await until({ action: "render", project: "fxv", preset: "shorts" }));
const f4 = load("fxv").render!.file;
sheet(f4, [[0.5, "start"], [1.3, "zoom easing"], [2.0, "zoom"], [3.7, "circle drawing"], [4.5, "circle"], [6.0, "keyword"]], "vertical", true);
console.log(JSON.stringify(log));
process.exit(0);
