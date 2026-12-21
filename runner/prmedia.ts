// upload_media's files, read in the container: which ones a pull request takes, and a video over
// the hosts' cap made to fit by re-encoding it (ffmpeg, in the chat image). Never uploads more
// than the cap: a video that can't be made to fit is refused, saying how to make it smaller.
import { spawn, spawnSync } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { playsAsIs, probe } from "./record.ts";

export const MAX_MEDIA = 10 * 1024 * 1024; // (the server checks it again: prtools.go maxPRMedia)
const IMAGE_EXT = /\.(png|jpe?g|gif|webp)$/i;
const VIDEO_EXT = /\.(mp4|mov|webm)$/i;

const BUDGET = 9.5 * 1024 * 1024 * 8; // bits: under the cap with room for the container
const AUDIO = 64_000;
const MIN_VIDEO_BITRATE = 150_000; // below it a screen recording is mush
const DEADLINE_MS = 200_000; // (under the agent's 300 s timeout for a tool)
const TRIES = [
  { width: 1280, share: 0.9 }, // (x264 overshoots its target on noisy footage)
  { width: 960, share: 0.7 },
  { width: 640, share: 0.5 },
];

export function mediaKind(p: string): "image" | "video" | null {
  return IMAGE_EXT.test(p) ? "image" : VIDEO_EXT.test(p) ? "video" : null;
}

// playable: a browser plays the video as it is (an unreadable one is the look's to refuse).
export function playable(file: string): boolean {
  const p = probe(file);
  return !p || playsAsIs(p);
}

function hasAudio(file: string): boolean {
  const r = spawnSync("ffprobe", ["-v", "error", "-select_streams", "a", "-show_entries", "stream=index", "-of", "csv=p=0", file], { encoding: "utf8", timeout: 30_000 });
  return r.status === 0 && r.stdout.trim() !== "";
}

const smaller = "Make it smaller yourself (shorter: ffmpeg -ss/-t; or a smaller window), or attach it in the chat instead (switchboard_attach)";

// encode runs ffmpeg without holding up the runner's other calls: its exit code (null: killed at
// the deadline) and the end of what it said.
function encode(args: string[], timeoutMs: number): Promise<{ code: number | null; err: string }> {
  return new Promise((resolve) => {
    const c = spawn("nice", ["-n", "10", "ffmpeg", ...args], { stdio: ["ignore", "ignore", "pipe"] });
    let err = "";
    c.stderr.on("data", (d) => (err = (err + d).slice(-2000)));
    const timer = setTimeout(() => c.kill("SIGKILL"), timeoutMs);
    c.on("error", (e) => (err += String(e.message)));
    c.on("close", (code) => {
      clearTimeout(timer);
      resolve({ code, err });
    });
  });
}

// shrinkVideo re-encodes a video to an H.264 MP4 of at most MAX_MEDIA in dir, or throws why it can't.
export async function shrinkVideo(file: string, dir: string, deadlineMs = DEADLINE_MS): Promise<string> {
  const p = probe(file);
  const why = p && p.kind === "video" && !playsAsIs(p) && fs.statSync(file).size <= MAX_MEDIA ? `is in ${p.codec}, which browsers don't play,` : "is over 10 MB";
  if (spawnSync("ffmpeg", ["-version"], { timeout: 10_000 }).error) throw new Error(`the video ${why} and this chat has no ffmpeg to re-encode it. ${smaller}`);
  if (!p || p.kind !== "video" || !(p.duration > 0)) throw new Error(`the video ${why} and ffprobe can't read its length to re-encode it. ${smaller}`);
  const audio = hasAudio(file);
  const out = path.join(dir, path.basename(file).replace(/\.[^.]+$/, "") + ".mp4");
  const end = Date.now() + deadlineMs;
  for (const t of TRIES) {
    const rate = Math.floor((BUDGET / p.duration - (audio ? AUDIO : 0)) * t.share);
    if (rate < MIN_VIDEO_BITRATE)
      throw new Error(`the video ${why} and too long (${Math.round(p.duration)} s) to fit at a watchable quality. ${smaller}`);
    const left = end - Date.now();
    if (left < 5_000) break;
    const r = await encode(
      ["-hide_banner", "-loglevel", "error", "-nostdin", "-y", "-i", file,
        "-vf", `scale='trunc(min(${t.width},iw)/2)*2':-2`, "-c:v", "libx264", "-preset", "veryfast", "-pix_fmt", "yuv420p",
        "-b:v", String(rate), "-maxrate", String(rate), "-bufsize", String(2 * rate),
        ...(audio ? ["-c:a", "aac", "-b:a", String(AUDIO)] : ["-an"]), "-movflags", "+faststart", out],
      left,
    );
    if (r.code !== 0) {
      fs.rmSync(out, { force: true });
      if (r.code === null) break; // (out of time)
      throw new Error(`the video ${why} and re-encoding it failed (${r.err.trim().slice(-300) || `exit ${r.code}`}). ${smaller}`);
    }
    if (fs.statSync(out).size <= MAX_MEDIA) return out;
  }
  fs.rmSync(out, { force: true });
  throw new Error(`the video ${why} and re-encoding couldn't bring it under (or ran out of time). ${smaller}`);
}
