// switchboard_video: side files for attach (3.2's export): the captions as SRT or WebVTT, the
// chapters as a description's lines, a frame or a thumbnail, the sound alone. Written to
// /work/exports/<project>/.

import fs from "node:fs";
import path from "node:path";
import { fileCues, srt } from "./captions.ts";
import { clock, fail, ffmpeg, shown, WORK, type Result } from "./media.ts";
import { duration, load, place, projectName } from "./project.ts";
import { timeOf, ctxOf } from "./refs.ts";
import { editFrame } from "./look.ts";
import { chaptersOf } from "./renderjob.ts";

const WHATS = ["captions-srt", "captions-vtt", "chapters", "frame", "thumbnail", "audio"];

const vttTime = (t: number) => {
  const ms = Math.max(0, Math.round(t * 1000));
  const h = Math.floor(ms / 3600000);
  const m = Math.floor((ms % 3600000) / 60000);
  const s = Math.floor((ms % 60000) / 1000);
  return `${String(h).padStart(2, "0")}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}.${String(ms % 1000).padStart(3, "0")}`;
};

/** A chapter list as a video description has it (0:00 Intro). */
export function chapterLines(ch: { t: number; title: string }[]): string {
  return ch.map((c) => `${clock(c.t, 0).replace(/\.\d$/, "")} ${c.title}`).join("\n");
}

export async function doExport(args: any): Promise<Result> {
  const name = projectName(args.project);
  const p = load(name);
  const what = String(args.what ?? "");
  if (!WHATS.includes(what)) fail(`what must be one of ${WHATS.join(", ")}`);
  const dir = path.join(WORK(), "exports", p.name);
  fs.mkdirSync(dir, { recursive: true });
  const pl = place(p);
  const fresh = p.render && p.render.rev === p.rev && fs.existsSync(p.render.file);
  const ok = (f: string, more = "") => ({ text: `${shown(f)}${more}\nSend it with switchboard_attach.`, isError: false });
  switch (what) {
    case "captions-srt":
    case "captions-vtt": {
      const cues = fileCues(p, pl);
      if (!cues.length) fail("there are no captions: the transcript is empty (or not made yet), and no caption-add");
      const f = path.join(dir, `${p.name}${p.captions.lang ? `.${p.captions.lang}` : ""}.${what === "captions-srt" ? "srt" : "vtt"}`);
      const body = what === "captions-srt" ? srt(cues) : "WEBVTT\n\n" + cues.map((c, i) => `${i + 1}\n${vttTime(c.a)} --> ${vttTime(c.b)}\n${c.lines.join("\n")}\n`).join("\n");
      fs.writeFileSync(f, body);
      return ok(f, ` (${cues.length} captions, in the edit's times)`);
    }
    case "chapters": {
      const ch = chaptersOf(p, pl);
      if (!ch.length) fail('there are no chapters: add them with the chapters op ({"op":"chapters","list":[…]} or auto: true)');
      const f = path.join(dir, `${p.name}.chapters.txt`);
      fs.writeFileSync(f, chapterLines(ch) + "\n");
      return ok(f, `:\n${chapterLines(ch)}`);
    }
    case "frame":
    case "thumbnail": {
      const total = duration(pl);
      const t = args.at !== undefined ? timeOf(ctxOf(p), args.at, "at") : what === "thumbnail" ? (p.render?.posterAt ?? Math.min(2, total / 3)) : 0;
      const f = path.join(dir, `${p.name}-${what}-${clock(t).replace(/[:.]/g, "-")}.${what === "frame" ? "png" : "jpg"}`);
      if (fresh) {
        const vf = what === "thumbnail" ? ["-vf", `scale=${p.render!.W >= p.render!.H ? "1280:-2" : "-2:1280"}`, "-q:v", "2"] : [];
        await ffmpeg(["-ss", String(t), "-i", p.render!.file, "-frames:v", "1", ...vf, "-update", "1", f], "reading a frame");
      } else {
        const png = what === "frame" ? f : `${f}.png`;
        await editFrame(p, t, png, { W: p.W, H: p.H }, true);
        if (what === "thumbnail") {
          await ffmpeg(["-i", png, "-vf", `scale=${p.W >= p.H ? "1280:-2" : "-2:1280"}`, "-q:v", "2", f], "making the thumbnail");
          fs.rmSync(png, { force: true });
        }
      }
      return ok(f, ` (${clock(t)}${fresh ? ", from the render" : ", drawn from the edit"})`);
    }
    case "audio": {
      if (!fresh) fail("render first: the sound is made by the render");
      const f = path.join(dir, `${p.name}.m4a`);
      await ffmpeg(["-i", p.render!.file, "-vn", "-c:a", "copy", "-movflags", "+faststart", f], "taking the sound out");
      return ok(f);
    }
  }
  return fail("unknown export");
}
