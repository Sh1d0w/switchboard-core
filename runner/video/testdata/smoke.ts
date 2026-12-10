// A run of the tool through its actions on generated media, against a fake control socket that
// answers PUT /blob and the video_deliver tool as the server does (2.3). Prints one JSON line.
// Env: SB_WORK_DIR, SB_SOCK_DIR, HOME (set by the Go test).
import crypto from "node:crypto";
import { execFileSync } from "node:child_process";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { video } from "../tool.ts";

const work = process.env.SB_WORK_DIR!;
const sock = process.env.SB_SOCK_DIR!;
const blobs = path.join(sock, "blobs");
fs.mkdirSync(blobs, { recursive: true });
const delivered: any[] = [];
const mimes = new Map<string, string>();
let working = 0;
const server = http.createServer((req, res) => {
  const u = new URL(req.url!, "http://x");
  if (req.method === "PUT" && u.pathname === "/blob") {
    const h = crypto.createHash("sha256");
    const tmp = path.join(blobs, `in-${Date.now()}-${Math.random()}`);
    const out = fs.createWriteStream(tmp);
    let size = 0;
    req.on("data", (c) => (h.update(c), (size += c.length)));
    req.pipe(out);
    out.on("finish", () => {
      const sha = h.digest("hex");
      fs.renameSync(tmp, path.join(blobs, sha));
      const name = u.searchParams.get("name") ?? "";
      // (as C1's server: a blob keeps the type of the first name it was stored under)
      const mime = mimes.get(sha) ?? (/\.mp4$/.test(name) ? "video/mp4" : /\.jpg$/.test(name) ? "image/jpeg" : /\.srt$/.test(name) ? "text/plain" : "application/octet-stream");
      mimes.set(sha, mime);
      if (Number(req.headers["content-length"]) !== size) return void res.writeHead(400).end(JSON.stringify({ error: "short body" }));
      res.writeHead(200, { "content-type": "application/json" }).end(JSON.stringify({ sha, mime, size, name }));
    });
    return;
  }
  if (req.method === "POST" && u.pathname === "/working") {
    working++;
    return void res.writeHead(204).end();
  }
  if (req.method === "GET" && u.pathname === "/pending") return void res.writeHead(200).end(JSON.stringify({ n: 0 }));
  if (req.method === "POST" && u.pathname === "/tool") {
    const chunks: Buffer[] = [];
    req.on("data", (c) => chunks.push(c));
    req.on("end", () => {
      const b = JSON.parse(Buffer.concat(chunks).toString());
      if (b.name !== "video_deliver") return void res.writeHead(200).end(JSON.stringify({ text: "unknown tool", is_error: true }));
      const m = b.args.manifest;
      for (const sha of [m.file.sha, m.review.sha, m.poster.sha, ...(m.captions ?? []).map((c: any) => c.sha)]) {
        if (!fs.existsSync(path.join(blobs, sha))) return void res.writeHead(200).end(JSON.stringify({ text: `manifest: ${sha} is no file of this project`, is_error: true }));
      }
      // (C1's stricter checks: these are required, and the file must be a video/mp4 blob)
      const bad = [
        !(m.poster?.w > 0 && m.poster?.h > 0) && "poster.w/h",
        !(m.poster?.at >= 0) && "poster.at",
        !(m.review?.width > 0 && m.review?.height > 0) && "review.width/height",
        !(m.fps > 0) && "fps",
        (m.changes ?? []).some((c: any) => !(Number.isInteger(c.n) && c.n >= 1)) && "changes[].n",
        mimes.get(m.file.sha) !== "video/mp4" && "file is not video/mp4",
      ].filter(Boolean);
      if (bad.length) return void res.writeHead(200).end(JSON.stringify({ text: `manifest: ${bad.join(", ")}`, is_error: true }));
      const id = b.args.artifact || "a_video1";
      const version = delivered.filter((d) => d.id === id).length + 1;
      delivered.push({ id, version, manifest: m, title: b.args.title });
      res.writeHead(200).end(JSON.stringify({ text: JSON.stringify({ id, version }) }));
    });
    return;
  }
  res.writeHead(404).end("{}");
});
fs.rmSync(path.join(sock, "ctl.sock"), { force: true });
await new Promise<void>((r) => server.listen(path.join(sock, "ctl.sock"), r));

const ff = (...a: string[]) => execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-y", ...a]);
// two clips: a test picture with a tone, a coloured one with another tone; and a logo
const A = path.join(work, "a.mp4");
const B = path.join(work, "b.mov");
// (A: a moving test picture in the middle of a plain grey frame, so a mark's colour can be counted around it)
ff("-f", "lavfi", "-i", "color=c=0x606060:s=1280x720:r=30:d=12", "-f", "lavfi", "-i", "testsrc2=s=480x270:r=30:d=12", "-f", "lavfi", "-i", "sine=f=440:r=48000:d=12",
  "-filter_complex", "[0][1]overlay=400:225[v]", "-map", "[v]", "-map", "2:a", "-af", "volume=0.3", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", A);
// (C: a clip with a black second in it)
const C = path.join(work, "c.mp4");
ff("-f", "lavfi", "-i", "testsrc2=s=640x360:r=30:d=4", "-f", "lavfi", "-i", "sine=f=500:r=48000:d=4", "-vf", "drawbox=c=black:t=fill:enable='between(t,1.5,2.6)'", "-af", "volume=0.3", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", C);
ff("-f", "lavfi", "-i", "testsrc=s=1280x720:r=25:d=6", "-f", "lavfi", "-i", "sine=f=660:r=44100:d=6", "-af", "volume=0.2", "-c:v", "libx264", "-pix_fmt", "yuv420p", "-c:a", "aac", "-shortest", B);
ff("-f", "lavfi", "-i", "color=c=0x2266ff:s=200x200", "-frames:v", "1", path.join(work, "logo.png"));

const out: any = {};
const t = (k: string, r: any) => (out[k] = { text: r.text, isError: r.isError, image: !!r.image });
t("new", await video({ action: "new", project: "demo", sources: ["/work/a.mp4", "/work/b.mov"], title: "Demo cut" }));
t("dup", await video({ action: "new", project: "demo", sources: ["/work/a.mp4"] }));
t("probe", await video({ action: "probe", file: "/work/b.mov" }));
t("badop", await video({ action: "edit", project: "demo", ops: [{ op: "cut", from: 2, to: 95.2 }] }));
t("typo", await video({ action: "edit", project: "demo", ops: [{ op: "callout", shape: "circle", box: [0.4, 0.4, 0.2, 0.2], form: 1 }] }));
t("atomic", await video({ action: "edit", project: "demo", ops: [{ op: "cut", from: 2, to: 3 }, { op: "zoom", from: 1, to: 2 }] }));
t("edit", await video({
  action: "edit", project: "demo", ops: [
    { op: "cut", from: 4, to: 6 },
    { op: "callout", shape: "circle", box: [0.06, 0.08, 0.16, 0.2], from: 1, to: 3, label: "Look" },
    { op: "text", style: "lower-third", text: "Mira Kovac", sub: "Editor", from: 0.5, to: 4 },
    { op: "zoom", box: [0.3, 0.3, 0.4, 0.4], from: 6, to: 8 },
    { op: "title-card", text: "Demo cut", sub: "A test", at: 0, for: 2 },
    { op: "image", file: "/work/logo.png", pos: "top-right", size: 0.08 },
    { op: "caption-add", from: 3, to: 5, text: "{\\an8}Nobody speaks here" },
    { op: "volume", from: 8, to: 9, mute: true },
  ],
}));
t("show", await video({ action: "show", project: "demo" }));
t("deliverEarly", await video({ action: "deliver", project: "demo", summary: "x" }));
process.env.SB_VIDEO_WAIT = "280";
t("render", await video({ action: "render", project: "demo" }));
const p = JSON.parse(fs.readFileSync(path.join(work, ".scratch/video/demo/project.json"), "utf8"));
out.render2 = p.render ? { file: p.render.file, frames: p.render.frames, checks: p.render.checks, secs: p.render.secs, parts: p.render.parts } : null;
// the circle's yellow inside its time and not outside (around the box, on the grey)
const count = (file: string, t: number, box: number[], pred: (r: number, g: number, b: number) => boolean) => {
  const [W, H] = [1280, 720];
  const crop = `crop=${Math.round(box[2] * W)}:${Math.round(box[3] * H)}:${Math.round(box[0] * W)}:${Math.round(box[1] * H)}`;
  const raw = execFileSync("ffmpeg", ["-hide_banner", "-loglevel", "error", "-ss", String(t), "-i", file, "-frames:v", "1", "-vf", crop, "-f", "rawvideo", "-pix_fmt", "rgb24", "-"], { maxBuffer: 64 << 20 });
  let n = 0;
  for (let i = 0; i + 2 < raw.length; i += 3) if (pred(raw[i], raw[i + 1], raw[i + 2])) n++;
  return n;
};
const yellow = (r: number, g: number, b: number) => r > 200 && g > 170 && b < 90;
const white = (r: number, g: number, b: number) => r > 220 && g > 220 && b > 220;
if (p.render) {
  const ring = [0, 0, 0.32, 0.42];
  // (the circle: 1–3 s, moved to 3–5 s by the 2 s title card; it has drawn on by 3.7 s)
  out.pixels = { inside: count(p.render.file, 4.2, ring, yellow), before: count(p.render.file, 2.5, ring, yellow), after: count(p.render.file, 5.6, ring, yellow),
    // the caption "{\an8}…" stays at the bottom (its braces are words, not a tag)
    capBottom: count(p.render.file, 4.5, [0.25, 0.45, 0.5, 0.28], white), capTop: count(p.render.file, 4.5, [0.25, 0, 0.5, 0.2], white) };
}
t("look", await video({ action: "look", project: "demo", at: [3.5, 7] }));
t("deliverNoSummary", await video({ action: "deliver", project: "demo" }));
t("deliver", await video({ action: "deliver", project: "demo", summary: "A demo cut with a title, a circle and a lower third." }));
out.delivered = delivered.map((d) => ({ id: d.id, version: d.version, dur: d.manifest.duration, review: d.manifest.review, poster: d.manifest.poster }));
// the user's notes on version 1, then version 2 (a format 1 file, as sent before marks: read all the same)
const notes = { sbnotes: 1, artifact: "a_video1", version: 1, title: "Demo cut", duration: p.render?.duration ?? 0, width: 1280, height: 720, fps: 30, notes: [{ n: 1, at: 3.2, to: null, shape: "circle", box: [0.1, 0.1, 0.2, 0.2], tail: null, tip: null, point: null, text: "Circle the corner too" }, { n: 2, at: 6.5, to: 7.5, shape: null, box: null, tail: null, tip: null, point: null, text: "Cut this bit" }] };
fs.writeFileSync(path.join(work, "notes.sbnotes.json"), JSON.stringify(notes));
t("notes", await video({ action: "notes", file: "/work/notes.sbnotes.json" }));
t("edit2", await video({ action: "edit", project: "demo", ops: [{ op: "callout", shape: "circle", at: "N1", box: "N1" }, { op: "cut", from: "N2" }] }));
t("render3", await video({ action: "render", project: "demo" }));
t("deliverNoChanges", await video({ action: "deliver", project: "demo", summary: "Round two." }));
t("look2", await video({ action: "look", project: "demo", at: [1, 4] }));
t("deliver2", await video({ action: "deliver", project: "demo", summary: "Round two.", changes: [{ n: 1, status: "done", text: "Circled the corner" }, { n: 2, status: "done", text: "Cut it" }] }));
out.delivered2 = delivered.map((d) => ({ id: d.id, version: d.version, changes: d.manifest.changes, from_notes: d.manifest.from_notes }));
t("undo", await video({ action: "undo", project: "demo" }));
// a black second the edit didn't ask for blocks deliver
t("blkNew", await video({ action: "new", project: "blk", sources: ["/work/c.mp4"] }));
t("blkRender", await video({ action: "render", project: "blk" }));
t("blkLook", await video({ action: "look", project: "blk", at: [1] }));
t("blkDeliver", await video({ action: "deliver", project: "blk", summary: "x" }));
out.working = working;
console.log(JSON.stringify(out));
server.close();
process.exit(0);
