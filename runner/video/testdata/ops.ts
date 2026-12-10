// The remaining ops on generated media, each proved by a probe of the output: a planted flash of
// three frames found by the glitch check and gone after repair; speed, freeze and move change the
// length by what they should; a dissolve and a dip; colour (mono has no colour); a blur that
// follows; a crop; stabilize; music, a voice-over and a separate recording lined up by its sound;
// chapters in the file; the exports; reframe to 9:16; a size limit. Prints one JSON line.
// Env: SB_WORK_DIR, SB_SOCK_DIR, HOME.
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { video } from "../tool.ts";
import { load } from "../project.ts";

const work = process.env.SB_WORK_DIR!;
process.env.SB_VIDEO_WAIT = "280";
const out: any = {};
const t = (k: string, r: any) => (out[k] = { text: r.text, isError: r.isError });
const ff = (args: string[]) => execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", ...args]);
const probeDur = (f: string) => Number(execFileSync("ffprobe", ["-v", "error", "-show_entries", "format=duration", "-of", "csv=p=0", f]).toString().trim());
const until = async (args: any) => {
  let r: any;
  for (let i = 0; i < 10; i++) {
    r = await video(args);
    if (r.isError || !/again to wait/i.test(r.text)) break;
  }
  return r;
};
// irregular bursts (so lining up by sound has one answer)
const bursts = (d: number) => `sin(2*PI*440*(t-${d}))*gt(sin(2*PI*0.7*(t-${d}))+sin(2*PI*1.9*(t-${d}))+sin(2*PI*0.23*(t-${d})),0.9)`;
const g = path.join(work, "g.mp4");
ff(["-f", "lavfi", "-i", "testsrc2=s=640x360:r=30:d=6", "-f", "lavfi", "-i", `aevalsrc='${bursts(0)}':s=48000:d=6`,
  "-vf", "drawbox=x=0:y=0:w=iw:h=ih:color=magenta:t=fill:enable='between(n,60,62)'", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", g]);
const s = path.join(work, "s.mp4");
ff(["-f", "lavfi", "-i", "testsrc2=s=704x400:r=30:d=4", "-f", "lavfi", "-i", "sine=f=330:d=4", "-vf", "crop=640:360:x='32+24*sin(n*1.7)':y='20+16*sin(n*2.3)'", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", s]);
ff(["-f", "lavfi", "-i", `aevalsrc='${bursts(0.5)}':s=48000:d=7`, "-c:a", "pcm_s16le", path.join(work, "mic.wav")]);
ff(["-f", "lavfi", "-i", "sine=f=220:d=20", "-f", "lavfi", "-i", "sine=f=277:d=20", "-filter_complex", "amix=inputs=2", "-c:a", "pcm_s16le", path.join(work, "music.wav")]);
ff(["-f", "lavfi", "-i", "sine=f=600:d=2", "-c:a", "pcm_s16le", path.join(work, "voice.wav")]);

const P = () => load("c4");
const rgbAt = (file: string, at: number, box = [0.45, 0.45, 0.1, 0.1]) => {
  const W = 640;
  const H = 360;
  const raw = execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-ss", String(at), "-i", file, "-frames:v", "1", "-vf", `scale=${W}:${H},crop=${Math.round(box[2] * W)}:${Math.round(box[3] * H)}:${Math.round(box[0] * W)}:${Math.round(box[1] * H)},scale=1:1:flags=area,format=rgb24`, "-f", "rawvideo", "-"]);
  return [raw[0], raw[1], raw[2]];
};
const magentaAt = (file: string, at: number) => {
  const [r, g2, b] = rgbAt(file, at, [0, 0, 1, 1]);
  return r > 180 && b > 180 && g2 < 90;
};

t("new", await video({ action: "new", project: "c4", sources: ["/work/g.mp4", "/work/s.mp4", "/work/mic.wav"] }));
t("render1", await until({ action: "render", project: "c4" }));
out.glitchBefore = P().render?.checks.find((c: any) => c.name === "Glitches");
out.magentaBefore = magentaAt(P().render!.file, 2.04);
t("repair", await video({ action: "edit", project: "c4", ops: [{ op: "repair", from: 2.0, to: 2.1 }] }));
t("render2", await until({ action: "render", project: "c4" }));
out.glitchAfter = P().render?.checks.find((c: any) => c.name === "Glitches");
out.magentaAfter = magentaAt(P().render!.file, 2.04);
out.lenBefore = probeDur(P().render!.file);

// time: speed (the last 2 s of s.mp4 at 2× = 1 s out), freeze 1 s (1 s longer), move 1 s to the front (same)
t("time", await video({ action: "edit", project: "c4", ops: [
  { op: "speed", from: 8, to: 10, rate: 2 },
  { op: "freeze", at: 1, for: 1 },
  { op: "move", from: 4, to: 5, before: "start" },
] }));
t("show1", await video({ action: "show", project: "c4" }));
// a dissolve at the cut into s.mp4 and a dip to black at the moved stretch's end
const pl = (await import("../project.ts")).place(P());
out.cuts = pl.map((x: any) => [x.src, x.t0]);
const cutS = pl.find((x: any) => x.src === "B")!.t0;
t("look", await video({ action: "edit", project: "c4", ops: [
  { op: "transition", at: cutS, kind: "dissolve", for: 0.6 },
  { op: "transition", at: pl[1].t0, kind: "dip-black", for: 0.6 },
  { op: "color", from: cutS, to: cutS + 2, look: "mono" },
  { op: "color", from: 0, to: 1, auto: true },
  { op: "blur", box: [0.3, 0.3, 0.2, 0.2], from: 3.2, to: 4.8, follow: true },
  { op: "cover", box: [0.02, 0.02, 0.1, 0.1], how: "color", color: "#00FF00", from: 0, to: 1 },
  { op: "stabilize", from: cutS + 0.7, to: cutS + 2.5, strength: "light" },
  { op: "music", file: "/work/music.wav", volume: 18 },
  { op: "voice", file: "/work/voice.wav", at: 1.5 },
  { op: "sync", source: "C", to: "A" },
  { op: "chapters", list: [{ at: 0, title: "Start" }, { at: cutS, title: "Second clip" }] },
  { op: "caption-add", from: 0.5, to: 2, text: "Hello there" },
  { op: "crop", box: [0.25, 0.25, 0.5, 0.5], from: 5.5, to: 6 },
] }));
t("sync", out.look);
t("render3", await until({ action: "render", project: "c4" }));
const f3 = P().render!.file;
out.len3 = probeDur(f3);
const d3 = P().render!.duration;
out.mono = rgbAt(f3, cutS + 1.2, [0.2, 0.2, 0.6, 0.6]);
out.green = rgbAt(f3, 0.5, [0.03, 0.03, 0.05, 0.05]);
out.dipLuma = rgbAt(f3, pl[1].t0, [0, 0, 1, 1]);
out.chapters = execFileSync("ffprobe", ["-v", "error", "-show_chapters", "-of", "json", f3]).toString();
out.checks3 = P().render!.checks.map((c: any) => `${c.ok ? "ok" : "FAIL"} ${c.name}: ${c.text}`);
for (const what of ["captions-srt", "captions-vtt", "chapters", "frame", "thumbnail", "audio"]) t(`export-${what}`, await video({ action: "export", project: "c4", what, at: 1 }));
out.exportFiles = fs.existsSync(path.join(work, "exports/c4")) ? fs.readdirSync(path.join(work, "exports/c4")) : [];
// a size limit
t("small", await until({ action: "render", project: "c4", preset: "small", max_mb: 1 }));
out.smallSize = fs.statSync(P().render!.file).size;
// 9:16, the window on the left third
t("reframe", await video({ action: "edit", project: "c4", ops: [{ op: "reframe", aspect: "9:16", focus: [0.1, 0.2, 0.3, 0.6] }] }));
out.reframed = { W: P().W, H: P().H, reframe: P().reframe };
t("render4", await until({ action: "render", project: "c4", preset: "shorts" }));
// the window is a crop on the left third, not the wide picture fitted over a blurred copy: the
// top rows are the picture (testsrc2's colours), not a dimmed blur
out.topRow = rgbAt(P().render!.file, 0.5, [0.1, 0.02, 0.8, 0.04]);
out.dims4 = execFileSync("ffprobe", ["-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height", "-of", "csv=p=0", P().render!.file]).toString().trim();
out.d3 = d3;
// a highlight on a dark picture glows (a multiplied marker wouldn't show there); on a light one it's a marker
ff(["-f", "lavfi", "-i", "color=c=0x101418:s=640x360:r=30:d=3", "-f", "lavfi", "-i", "sine=f=300:d=3", "-vf", "drawbox=x=320:y=0:w=320:h=360:color=white:t=fill", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", path.join(work, "dk.mp4")]);
t("new-dk", await video({ action: "new", project: "dk", sources: ["/work/dk.mp4"] }));
t("hi-dk", await video({ action: "edit", project: "dk", ops: [
  { op: "callout", shape: "highlight", box: [0.05, 0.4, 0.35, 0.08], from: 0.5, to: 2 },
  { op: "callout", shape: "highlight", box: [0.6, 0.4, 0.35, 0.08], from: 0.5, to: 2 },
] }));
out.hiStyles = load("dk").ops.map((o: any) => o.style ?? "marker");
// rendered: the glow screened onto the dark side (lighter, yellow), the marker multiplied onto the white side (yellow, still light)
t("render-dk", await until({ action: "render", project: "dk" }));
const dkf = load("dk").render!.file;
out.dkGlow = rgbAt(dkf, 1.5, [0.1, 0.42, 0.25, 0.04]);
out.dkDark = rgbAt(dkf, 1.5, [0.1, 0.7, 0.25, 0.04]);
out.dkMarker = rgbAt(dkf, 1.5, [0.65, 0.42, 0.25, 0.04]);
out.dkWhite = rgbAt(dkf, 1.5, [0.65, 0.7, 0.25, 0.04]);
console.log(JSON.stringify(out));
process.exit(0);
