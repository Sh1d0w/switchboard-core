// switchboard_video: deliver. The gate first (at once, in the call); then, in the background, the
// files streamed to the server (ctl PUT /blob, never through memory), then the version written
// (the ctl tool video_deliver), then the version's timeline kept here so the user's notes on it
// can be mapped back to the sources.

import fs from "node:fs";
import http from "node:http";
import path from "node:path";
import { Transform } from "node:stream";
import { pipeline } from "node:stream/promises";
import { CTL_PREFIX, SOCK_DIR, ctl } from "../ctl.ts";
import { fail, mb, round3, run, writeAtomic } from "./media.ts";
import { dirOf, place, toEdit, type Project, type RenderInfo } from "./project.ts";

export type Change = { n: number; status: "done" | "partly" | "skipped"; at: number | null; text: string };
export type Blob = { sha: string; mime: string; size: number; name: string };

/** A file streamed to the server (ctl PUT /blob?name=); onBytes reports how much went. */
export function putBlob(file: string, name: string, onBytes?: (n: number) => void): Promise<Blob> {
  return new Promise((resolve, reject) => {
    let size: number;
    let src: fs.ReadStream;
    try {
      const fd = fs.openSync(file, "r");
      size = fs.fstatSync(fd).size;
      src = fs.createReadStream("", { fd, highWaterMark: 1 << 20 });
    } catch (e) {
      return reject(e);
    }
    let answered = false;
    const req = http.request(
      { socketPath: `${SOCK_DIR}/ctl.sock`, path: `${CTL_PREFIX}/blob?name=${encodeURIComponent(name)}`, method: "PUT", headers: { "content-type": "application/octet-stream", "content-length": size } },
      (res) => {
        answered = true;
        const chunks: Buffer[] = [];
        res.on("data", (c: Buffer) => chunks.push(c));
        res.on("end", () => {
          let j: any = null;
          try {
            j = JSON.parse(Buffer.concat(chunks).toString("utf8"));
          } catch {}
          if (res.statusCode === 200 && j?.sha) resolve(j);
          else reject(new Error(j?.error ?? `HTTP ${res.statusCode}${chunks.length ? `: ${Buffer.concat(chunks).toString("utf8").slice(0, 200)}` : ""}`));
        });
        res.on("error", reject);
      },
    );
    req.on("error", reject);
    let sent = 0;
    const count = new Transform({
      transform(chunk, _e, cb) {
        sent += chunk.length;
        onBytes?.(sent);
        cb(null, chunk);
      },
    });
    pipeline(src, count, req).catch((e) => {
      // (an early answer, a 413 or 507, closes the upload: its words are the error, not the broken pipe)
      if (answered) return;
      req.destroy();
      reject(e);
    });
  });
}

/**
 * A file sent with the runner's own ctlPutFile (runner/ctl.ts) when this runner has it, else
 * putBlob (the same PUT /blob). The name is the file's real name: the server keeps the type of
 * the first name a blob was stored under.
 */
async function send(file: string, name: string, onBytes?: (n: number) => void): Promise<Blob> {
  const m: any = await import("../ctl.ts");
  if (typeof m.ctlPutFile !== "function") return putBlob(file, name, onBytes);
  // (it reports no bytes as it goes: the progress moves a file at a time)
  const b = await m.ctlPutFile(file, name);
  onBytes?.(fs.statSync(file).size);
  return b as Blob;
}

async function putRetry(file: string, name: string, onBytes?: (n: number) => void): Promise<Blob> {
  let last: any;
  for (let i = 0; i < 3; i++) {
    try {
      return await send(file, name, onBytes);
    } catch (e: any) {
      last = e;
      // (the server's own refusals don't get better by trying again)
      if (/too large|disk space|not allowed|forbidden|HTTP 4\d\d/i.test(e?.message ?? "")) break;
      await new Promise((r) => setTimeout(r, 1500 * (i + 1)));
    }
  }
  throw new Error(`sending ${name} failed: ${last?.message ?? last}`);
}

async function sizeOf(file: string): Promise<[number, number]> {
  const q = await run("ffprobe", ["-v", "error", "-select_streams", "v:0", "-show_entries", "stream=width,height", "-of", "csv=p=0", file]);
  const [w, h] = q.out.trim().split(",").map(Number);
  if (!(w > 0 && h > 0)) throw new Error(`${path.basename(file)} has no picture ffprobe can read: render again`);
  return [w, h];
}

/** The poster's and the review copy's real sizes (the manifest needs both). */
async function posterSize(r: RenderInfo): Promise<{ w: number; h: number }> {
  const [w, h] = await sizeOf(r.poster);
  return { w, h };
}
async function reviewSize(r: RenderInfo): Promise<{ width: number; height: number }> {
  if (r.reviewW && r.reviewH) return { width: r.reviewW, height: r.reviewH };
  const [width, height] = await sizeOf(r.review);
  return { width, height };
}

export const slug = (t: string) =>
  t
    .toLowerCase()
    .normalize("NFKD")
    .replace(/[^\p{L}\p{N}]+/gu, "-")
    .replace(/^-+|-+$/g, "")
    .slice(0, 60) || "video";

/** Why deliver can't go yet (null: it can). */
export function gate(p: Project, a: { summary?: string; changes?: Change[]; accept?: string[] }, sees: boolean): string | null {
  const r = p.render;
  if (!r || !fs.existsSync(r.file)) return "there is no render: call render first";
  if (r.rev !== p.rev) return "the project changed after the last render: call render again (only the changed parts are made)";
  for (const f of [r.review, r.poster]) if (!fs.existsSync(f)) return "the render's files are gone: call render again";
  if (!String(a.summary ?? "").trim()) return "give summary: what you did, in a sentence or two (the user reads it under the video)";
  const accept = new Set((a.accept ?? []).map((x) => String(x).toLowerCase()));
  const blocking = r.checks.filter((c) => !c.ok && c.blocking && !accept.has(c.name.toLowerCase()));
  if (blocking.length) return `a check failed: ${blocking.map((c) => `${c.name} (${c.text})`).join("; ")}. Fix it and render again, or deliver with accept: [${blocking.map((c) => `"${c.name}"`).join(", ")}] and say why in summary`;
  if (sees && (p.looked ?? 0) < p.rev) return "you haven't looked at this render: call look (or preview) and check the frames first";
  const nb = p.notes;
  if (nb && !nb.answered) {
    const ch = a.changes ?? [];
    const missing = nb.list.filter((n) => !ch.some((c) => Number(c.n) === n.n)).map((n) => `N${n.n}`);
    if (missing.length) return `the user's notes need an answer each in changes: ${missing.join(", ")} have none ({"n": 1, "status": "done" | "partly" | "skipped", "text": "what you did"})`;
  }
  return null;
}

export function checkChanges(v: unknown): Change[] {
  if (v === undefined || v === null) return [];
  if (!Array.isArray(v)) fail('changes must be a list: [{"n": 1, "status": "done", "text": "Replaced the caption at 0:05.0 with Mehrdad"}]');
  return (v as any[]).slice(0, 100).map((c, i) => {
    const n = Number(c?.n);
    if (!Number.isInteger(n) || n < 1) fail(`changes[${i}].n must be the note's number`);
    const status = String(c?.status ?? "");
    if (!["done", "partly", "skipped"].includes(status)) fail(`changes[${i}].status must be done, partly or skipped`);
    const text = String(c?.text ?? "").trim();
    if (!text) fail(`changes[${i}] needs text: what you did (or why not), in one line`);
    const at = c?.at === undefined || c?.at === null ? null : Number(c.at);
    return { n, status: status as Change["status"], at: at !== null && isFinite(at) ? at : null, text: text.slice(0, 500) };
  });
}

/**
 * The changes' lines as the manifest has them: a note's line carries the note's time, its place
 * in this render (the viewer's chip jumps there): where it plays now, or for a note on a stretch
 * that was cut, where the cut is. The time the model gave counts only for a line no note's moment
 * maps to: a change is the note's, at its moment (a model's own time was 0.3 s off it once).
 */
export function changeTimes(p: Project, changes: Change[], dur: number): Change[] {
  const nb = p.notes && !p.notes.answered ? p.notes : null;
  const pl = place(p);
  const noteAt = (n: number): number | null => {
    const ref = nb?.list.find((x) => x.n === n);
    if (!ref?.at) return null;
    const t = toEdit(pl, ref.at, "after", 1) ?? toEdit(pl, ref.at, "before", 1) ?? toEdit(pl, ref.to, "before", 1);
    return t === null ? null : round3(t);
  };
  return changes.map((c) => {
    const at = noteAt(c.n) ?? c.at;
    return { ...c, at: at !== null && at <= dur ? at : null };
  });
}

export type DeliverArgs = { summary: string; changes: Change[]; title: string };

/** The background half: send the files, write the version, keep its timeline. */
export async function deliverJob(p: Project, a: DeliverArgs, progress: (stage: string, done: number, total: number) => void): Promise<{ id: string; version: number; text: string }> {
  const r = p.render as RenderInfo;
  const base = slug(p.title || p.name);
  const files: { key: string; file: string; name: string }[] = [
    { key: "file", file: r.file, name: `${base}.mp4` },
    { key: "review", file: r.review, name: `${base}.review.mp4` },
    { key: "poster", file: r.poster, name: `${base}.jpg` },
  ];
  if (r.captions && fs.existsSync(r.captions)) files.push({ key: "captions", file: r.captions, name: `${base}.srt` });
  const total = files.reduce((s, f) => s + fs.statSync(f.file).size, 0);
  let before = 0;
  let got: Record<string, Blob> = {};
  const sendAll = async () => {
    const out: Record<string, Blob> = {};
    before = 0;
    for (const f of files) {
      out[f.key] = await putRetry(f.file, f.name, (n) => progress(`Sending the video: ${mb(before + n)} of ${mb(total)}`, before + n, total));
      before += fs.statSync(f.file).size;
    }
    return out;
  };
  got = await sendAll();
  const nb = p.notes && !p.notes.answered ? p.notes : null;
  const manifest: any = {
    sbvideo: 1,
    duration: Math.round(r.duration * 1000) / 1000,
    width: r.W,
    height: r.H,
    fps: r.fps,
    file: { sha: got.file.sha, name: got.file.name, mime: "video/mp4", size: got.file.size },
    review: { sha: got.review.sha, size: got.review.size, ...(await reviewSize(r)) },
    poster: { sha: got.poster.sha, ...(await posterSize(r)), at: Math.min(r.posterAt, r.duration) },
    captions: got.captions ? [{ sha: got.captions.sha, name: got.captions.name, lang: p.captions.lang || undefined }] : [],
    chapters: r.chapters,
    summary: a.summary.slice(0, 2000),
    changes: changeTimes(p, a.changes, r.duration),
    checks: r.checks.map((c) => ({ name: c.name, ok: c.ok, text: c.text })),
    project: p.name,
  };
  if (nb) manifest.from_notes = { version: nb.version, count: nb.list.length };
  progress("Writing the version", total, total);
  let res = await ctl("POST", "/tool", { name: "video_deliver", args: { artifact: p.artifact ?? "", title: a.title, manifest } });
  let text = String(res.json?.text ?? "");
  // a chat holds a few files no call has named yet; past that the oldest go: sent again, once
  if (res.json?.is_error && /is no file of this project|no longer stored|send it again/i.test(text)) {
    got = await sendAll();
    manifest.file.sha = got.file.sha;
    manifest.review.sha = got.review.sha;
    manifest.poster.sha = got.poster.sha;
    if (got.captions) manifest.captions[0].sha = got.captions.sha;
    progress("Writing the version", total, total);
    res = await ctl("POST", "/tool", { name: "video_deliver", args: { artifact: p.artifact ?? "", title: a.title, manifest } });
    text = String(res.json?.text ?? "");
  }
  if (res.status !== 200 || res.json?.is_error) throw new Error(`the server refused the version: ${text || `HTTP ${res.status}`}`);
  let out: { id?: string; version?: number } = {};
  try {
    out = JSON.parse(text);
  } catch {
    out = { id: /"id"\s*:\s*"([^"]+)"/.exec(text)?.[1], version: Number(/"version"\s*:\s*(\d+)/.exec(text)?.[1]) };
  }
  if (!out.id || !out.version) throw new Error(`the server's answer has no version: ${text.slice(0, 200)}`);
  // the version's timeline and review copy, kept here for the notes on it
  const vd = path.join(dirOf(p.name), "versions");
  fs.mkdirSync(vd, { recursive: true });
  const rv = path.join(vd, `v${out.version}.review.mp4`);
  try {
    fs.rmSync(rv, { force: true });
    fs.linkSync(r.review, rv);
  } catch {
    fs.copyFileSync(r.review, rv);
  }
  writeAtomic(path.join(vd, `v${out.version}.json`), JSON.stringify({ version: out.version, artifact: out.id, rev: r.rev, duration: r.duration, W: r.W, H: r.H, fps: r.fps, timeline: JSON.parse(r.timeline), ops: p.ops, review: rv, manifest }));
  return { id: out.id, version: out.version, text };
}
