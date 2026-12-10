// switchboard_video: long work (getting the footage ready, speech to text, rendering, sending)
// runs as a process of its own, detached from the MCP server that started it: it goes on when
// the model's turn ends or the agent's session restarts. Its state is a file
// (jobs/<kind>.json in the project), which a later call reads to wait for it or to say how far it
// is. Jobs of a chat take turns: one renders or sends at a time, one transcribes at a time.

import { spawn } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { fileURLToPath } from "node:url";
import { readJSON, ROOT, writeAtomic } from "./media.ts";
import { dirOf } from "./project.ts";

const HERE = path.dirname(fileURLToPath(import.meta.url));
export const WAIT_SECONDS = Number(process.env.SB_VIDEO_WAIT) || 200; // (a call's wait, under the agent's 300 s timeout for a tool)

export type JobKind = "ingest" | "speech" | "render" | "deliver";
export type JobState = {
  kind: JobKind;
  key: string; // what it is for (a render: the project's rev and preset); the same key isn't started twice
  state: "queued" | "running" | "done" | "failed";
  pid: number;
  born?: string; // the process's start time (bornOf): a pid is used again after a restart
  started: number;
  updated: number;
  stage: string; // in words: "Rendering the video", "Transcribing A"
  done: number;
  total: number;
  error?: string;
  result?: any;
  args?: any;
};

const jobFile = (project: string, kind: JobKind) => path.join(dirOf(project), "jobs", `${kind}.json`);

/** When a process was started (clock ticks since boot, from /proc), "" when it isn't there or there is no /proc. */
export const bornOf = (pid: number): string => {
  try {
    // (after the name in brackets, which may hold spaces: state is field 3, the start time field 22)
    const stat = fs.readFileSync(`/proc/${pid}/stat`, "utf8");
    return stat.slice(stat.lastIndexOf(")") + 2).split(" ")[19] ?? "";
  } catch {
    return "";
  }
};

/**
 * Whether the process a job or a lock names still runs. A pid alone doesn't say: job files and
 * locks outlive the container, pids start low again after a restart and are taken by something
 * else (a job then read as running for ever, or a stop sent to a stranger). So the process's
 * start time is kept with its pid (born), and both must match.
 */
export const alive = (pid: number, born?: string) => {
  if (!pid) return false;
  try {
    process.kill(pid, 0);
  } catch (e: any) {
    if (e?.code !== "EPERM") return false;
  }
  if (!born) return true;
  const now = bornOf(pid);
  return !now || now === born;
};

export function readJob(project: string, kind: JobKind): JobState | null {
  const j = readJSON<JobState | null>(jobFile(project, kind), null);
  if (j && (j.state === "running" || j.state === "queued") && !alive(j.pid, j.born)) {
    // (its process is gone: the container restarted, or it was killed)
    j.state = "failed";
    j.error = j.error || "it stopped (the container restarted?)";
  }
  return j;
}

export function writeJob(project: string, j: JobState) {
  j.updated = Date.now();
  writeAtomic(jobFile(project, j.kind), JSON.stringify(j));
}

/** Starts a job unless one with the same key runs (or finished: then it's returned as it is). A running one with another key is stopped. */
export function startJob(project: string, kind: JobKind, key: string, args: any = {}, force = false): JobState {
  const cur = readJob(project, kind);
  if (cur && cur.key === key && !force && (cur.state === "running" || cur.state === "queued" || cur.state === "done")) return cur;
  if (cur && (cur.state === "running" || cur.state === "queued") && cur.born && alive(cur.pid, cur.born)) {
    try {
      process.kill(-cur.pid, "SIGTERM"); // (its group: the ffmpegs it started too)
    } catch {
      try {
        process.kill(cur.pid, "SIGTERM");
      } catch {}
    }
  }
  const logs = path.join(dirOf(project), "jobs");
  fs.mkdirSync(logs, { recursive: true });
  const log = fs.openSync(path.join(logs, `${kind}.log`), "a");
  const p = spawn(process.execPath, [path.join(HERE, "worker.ts"), project, kind], {
    detached: true,
    stdio: ["ignore", log, log],
    env: { ...process.env },
  });
  fs.closeSync(log);
  const j: JobState = { kind, key, state: "queued", pid: p.pid ?? 0, born: p.pid ? bornOf(p.pid) : "", started: Date.now(), updated: Date.now(), stage: "Waiting for its turn", done: 0, total: 0, args };
  // (no process could be started, out of memory or of pids: the job failed, the server goes on)
  p.on("error", (e) => {
    const cur = readJSON<JobState | null>(jobFile(project, kind), null);
    if (!cur || cur.key !== key || cur.pid !== j.pid) return;
    writeJob(project, { ...cur, state: "failed", error: `could not start it: ${String(e?.message ?? e).slice(0, 300)}` });
  });
  if (!p.pid) (j.state = "failed"), (j.error = "could not start it");
  writeJob(project, j);
  p.unref();
  return j;
}

/** Waits for a job until it ends, the call's time is up, or a message for the agent arrives. */
export async function waitJob(project: string, kind: JobKind, isMail: () => Promise<boolean>, seconds = WAIT_SECONDS): Promise<JobState | null> {
  const deadline = Date.now() + seconds * 1000;
  let lastMail = 0;
  for (;;) {
    const j = readJob(project, kind);
    if (!j || j.state === "done" || j.state === "failed") return j;
    if (Date.now() > deadline) return j;
    if (Date.now() - lastMail > 3000) {
      lastMail = Date.now();
      if (await isMail().catch(() => false)) return j;
    }
    await new Promise((r) => setTimeout(r, 500));
  }
}

/** How far a job is, in words. */
export function progressText(j: JobState): string {
  if (j.state === "queued") return `${j.stage}: waiting for another job of this chat to finish`;
  const pct = j.total ? Math.min(99, Math.floor((j.done / j.total) * 100)) : 0;
  const el = (Date.now() - j.started) / 1000;
  const left = j.total && j.done > 0 ? Math.round((el / j.done) * (j.total - j.done)) : 0;
  return `${j.stage}${j.total ? `: ${pct}%` : ""}${left > 5 ? `, about ${left < 90 ? `${left} s` : `${Math.round(left / 60)} min`} left` : ""}`;
}

// ---------------------------------------------------------------- the chat's turns

/** Waits for this chat's lock of a class ("work": ingest, render, deliver; "speech"), then holds it until release. */
export async function lock(cls: "work" | "speech", onWait?: () => void): Promise<() => void> {
  const d = path.join(ROOT(), `.lock-${cls}`);
  fs.mkdirSync(ROOT(), { recursive: true });
  let told = false;
  for (;;) {
    try {
      fs.mkdirSync(d);
      fs.writeFileSync(path.join(d, "pid"), `${process.pid} ${bornOf(process.pid)}`);
      let held = true;
      return () => {
        if (!held) return;
        held = false;
        fs.rmSync(d, { recursive: true, force: true });
      };
    } catch (e: any) {
      if (e?.code !== "EEXIST") throw e;
      const [pidText, born] = readFileOr(path.join(d, "pid"), "0").split(" ");
      const pid = Number(pidText);
      // (a holder that died, or a lock taken a moment ago whose pid isn't written yet)
      if (pid && !alive(pid, born)) {
        fs.rmSync(d, { recursive: true, force: true });
        continue;
      }
      if (!pid) {
        try {
          if (Date.now() - fs.statSync(d).mtimeMs > 10_000) fs.rmSync(d, { recursive: true, force: true });
        } catch {}
      }
      if (!told) (told = true), onWait?.();
      await new Promise((r) => setTimeout(r, 1000));
    }
  }
}

const readFileOr = (f: string, d: string) => {
  try {
    return fs.readFileSync(f, "utf8");
  } catch {
    return d;
  }
};
