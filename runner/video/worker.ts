// switchboard_video: a background job's process (jobs.ts starts it detached: node worker.ts
// <project> <kind>). It waits for the chat's turn, does the work, writes how far it is into its
// job file as it goes, and merges what it made into the project as stored then (an edit made
// meanwhile stays).

import { ctl } from "../ctl.ts";
import { bornOf, lock, readJob, writeJob, type JobKind, type JobState } from "./jobs.ts";
import { needSpace } from "./media.ts";
import { load, mergeSources, update } from "./project.ts";

const [, , project, kind] = process.argv as [string, string, string, JobKind];

async function main() {
  let j = readJob(project, kind);
  if (!j) return;
  const born = bornOf(process.pid);
  let over = false; // (failed: what still runs of it must not write it back to "running")
  const set = (x: Partial<JobState>) => {
    if (over) return;
    const cur = readJob(project, kind);
    // (a newer job of this kind took over: stop writing)
    if (cur && cur.pid !== process.pid) process.exit(0);
    j = { ...(cur ?? j!), ...x, pid: process.pid, born };
    writeJob(project, j);
  };
  set({ pid: process.pid });
  // the chat is working while this runs: idle stop must not take the container mid-job
  const beat = () => void ctl("POST", "/working", { seconds: 120 }).catch(() => undefined);
  beat();
  const heart = setInterval(beat, 30_000);
  heart.unref();
  const release = await lock(kind === "speech" ? "speech" : "work", () => set({ state: "queued", stage: j!.stage }));
  let last = 0;
  const progress = (stage: string, done: number, total: number) => {
    if (Date.now() - last < 400 && done < total) return;
    last = Date.now();
    set({ state: "running", stage, done, total });
  };
  try {
    set({ state: "running", started: Date.now() });
    if (kind === "ingest" || kind === "render") needSpace(kind === "render" ? "the render" : "getting the footage ready");
    if (kind === "ingest") {
      const { ingestAll } = await import("./renderjob.ts");
      const p = load(project);
      await ingestAll(p, progress);
      update(project, (q) => mergeSources(q, p.sources));
      set({ state: "done", stage: "Ready", result: { ok: true } });
    } else if (kind === "render") {
      const { render } = await import("./renderjob.ts");
      const p = load(project);
      const info = await render(p, j!.args?.preset ?? "auto", j!.args?.max_mb ?? null, progress);
      update(project, (q) => {
        mergeSources(q, p.sources);
        q.render = info;
      });
      set({ state: "done", stage: "Rendered", result: { rev: info.rev } });
    } else if (kind === "deliver") {
      const { deliverJob } = await import("./deliver.ts");
      const p = load(project);
      const r = await deliverJob(p, j!.args, progress);
      update(project, (q) => {
        q.artifact = r.id;
        q.delivered.push({ version: r.version, rev: p.render!.rev, at: Date.now() });
        if (q.notes && q.notes.version === p.notes?.version) q.notes.answered = true;
      });
      set({ state: "done", stage: "Delivered", result: r });
    } else if (kind === "speech") {
      const { speechJob } = await import("./speech.ts");
      await speechJob(project, progress);
      set({ state: "done", stage: "Transcribed", result: { ok: true } });
    }
  } catch (e: any) {
    set({ state: "failed", error: String(e?.message ?? e).slice(0, 2000) });
    over = true;
    process.exitCode = 1;
  } finally {
    clearInterval(heart);
    release();
  }
  // what it started and didn't wait for (another part's ffmpeg after one failed) ends with it: its
  // whole group (it leads one, jobs.ts), itself included
  if (over) {
    try {
      process.kill(-process.pid, "SIGTERM");
    } catch {}
    process.exit(1);
  }
}

process.on("SIGTERM", () => process.exit(143));
main();
