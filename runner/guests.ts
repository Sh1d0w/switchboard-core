// Consult agents' runners ("guests"), started by this chat's runner (the host) in its own
// container, on the same workspace: a second `node main.ts` per consult, with its own OpenCode
// config (/sb/cfg/consult/<id>/oc, written by Switchboard), its own OpenCode store
// (/home/sb/.sbg/<id>) and its own flush socket. It reaches its own control API and gateway
// through this chat's sockets, under /consult/<id> (ctl.ts; its config's baseURL). Its env
// carries SB_GUEST=<id>, which every process it starts keeps: what its leftovers are found by.
//
// Start: refused when the container is near its memory limit (under MIN_HEADROOM left of
// memory.max, counting the working set: memory.current less inactive_file). End: SIGTERM,
// then after 5 s SIGKILL to its process group, then every process whose environment has
// SB_GUEST=<id> (a job it left in the background) and every other one in its session (the
// guest runner leads its own: one started with a cleared environment), then its files. A
// guest runner that exits by itself (the server ended it: runner/main.ts) is swept the same
// way. The server hears each (POST /consult-state). The files of a guest whose container died
// under it go when the next host runner starts (cleanStale). Only a process that both left the
// session (setsid) and cleared its environment escapes (docs: access decisions).
import { spawn, spawnSync, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import { ctl } from "./ctl.ts";

export const MIN_HEADROOM = 1.5 * 1024 ** 3;
const ID = /^[A-Za-z0-9_-]{1,64}$/;
const HOME = process.env.HOME || "/home/sb";

type Guest = { proc: ChildProcess; ending: boolean };
const guests = new Map<string, Guest>();

export const guestDir = (id: string) => path.join(HOME, ".sbg", id);
export const guestFlush = (id: string) => path.join(os.tmpdir(), `sb-runner-flush-${id}.sock`);
export const guestTools = (id: string) => path.join(os.tmpdir(), `sb-runner-tools-${id}.sock`);

const BIN = path.join(path.dirname(new URL(import.meta.url).pathname), "bin");

// Docker for agents: the docker command, mounted when the project has it on (Switchboard's
// internal/chatvm): after the image's own, so a project's image may bring its own.
const DOCKER_BIN = "/sb/docker/bin";
// Android devices: adb, mounted when the project has them on (internal/chatdev)
const ANDROID_BIN = "/sb/android/bin";

// The PATH every agent process runs with: the runner's git first (bin/git: one writer at a
// time, and a consult agent's git refuses what would stage, commit or move the checkout),
// and Docker for agents' command and adb last when they're there.
export function agentPath(p = process.env.PATH ?? "", docker = fs.existsSync(DOCKER_BIN), android = fs.existsSync(ANDROID_BIN)): string {
  let out = p.split(":").includes(BIN) ? p : `${BIN}:${p}`;
  if (docker && !out.split(":").includes(DOCKER_BIN)) out = `${out}:${DOCKER_BIN}`;
  if (android && !out.split(":").includes(ANDROID_BIN)) out = `${out}:${ANDROID_BIN}`;
  return out;
}

// gitGuard: a consult's git guard (bin/git writes it: its system config, which refuses ref
// updates but a fetch's remote-tracking refs, and pushes, in the workspace's repositories, also
// included for them as a setting given on the command line, GIT_CONFIG_COUNT/KEY/VALUE, which
// outranks their own and the global config), in its own directory, and the environment that has
// every git of the consult read it: the real git a program of its runs too, from its first
// command (not only from its first bin/git).
export function gitGuard(dir: string, env: NodeJS.ProcessEnv): NodeJS.ProcessEnv {
  const guard = path.join(dir, "git");
  const out = { ...env, SB_GIT_GUARD: guard, GIT_CONFIG_SYSTEM: path.join(guard, "system.gitconfig") };
  delete out.GIT_CONFIG_NOSYSTEM;
  const w = env.SB_WORK_DIR || "/work";
  let work = path.resolve(w);
  try {
    work = fs.realpathSync(w);
  } catch {} // (as bin/git names it: realpath -m)
  const n = /^\d+$/.test(out.GIT_CONFIG_COUNT ?? "") ? Number(out.GIT_CONFIG_COUNT) : 0;
  out[`GIT_CONFIG_KEY_${n}`] = `includeIf.gitdir:${work}/.path`;
  out[`GIT_CONFIG_VALUE_${n}`] = path.join(guard, "work.gitconfig");
  out.GIT_CONFIG_COUNT = String(n + 1);
  spawnSync(path.join(BIN, "git"), ["--version"], { env: out, stdio: "ignore", timeout: 10_000 });
  return out;
}

// headroom: what the container may still use, in bytes (Infinity when it has no limit).
export function headroom(cg = "/sys/fs/cgroup"): number {
  try {
    const max = fs.readFileSync(path.join(cg, "memory.max"), "utf8").trim();
    const limit = max === "max" ? os.totalmem() : Number(max);
    const current = Number(fs.readFileSync(path.join(cg, "memory.current"), "utf8").trim());
    const inactive = Number(/^inactive_file (\d+)$/m.exec(fs.readFileSync(path.join(cg, "memory.stat"), "utf8"))?.[1] ?? 0);
    if (!Number.isFinite(limit) || !Number.isFinite(current)) return Infinity;
    return limit - (current - inactive);
  } catch {
    return Infinity; // (no cgroup v2 to read: not refused for it)
  }
}

const tell = (consult: string, state: string, more: Record<string, unknown> = {}) =>
  ctl("POST", "/consult-state", { consult, state, ...more }).catch(() => {});

// startGuest starts a consult's runner (once: a second start of a running one does nothing).
// A workflow's write block (writer) commits: no guard, the agent's commit hooks, its block and
// pass for their trailers (bin/git, git.ts COMMIT_HOOK).
export type GuestOpts = { writer?: boolean; block?: string; pass?: number };

export async function startGuest(id: string, opts: GuestOpts = {}): Promise<void> {
  if (!ID.test(id) || guests.has(id)) return;
  const room = headroom();
  if (room < MIN_HEADROOM) {
    const gib = (n: number) => (n / 1024 ** 3).toFixed(1);
    await tell(id, "refused", { error: `the container is close to its memory limit (${gib(Math.max(room, 0))} GiB left; a consult agent needs ${gib(MIN_HEADROOM)} GiB)` });
    return;
  }
  const dir = guestDir(id);
  fs.mkdirSync(path.join(dir, "data"), { recursive: true, mode: 0o700 });
  fs.mkdirSync(path.join(dir, "state"), { recursive: true, mode: 0o700 });
  const log = fs.openSync(path.join(dir, "runner.log"), "a");
  // (PATH as this runner's: its own git, for the work tree's fingerprints on a private index
  // (tree.ts), is the real one; the agent's processes get bin/git, main.ts)
  const base: NodeJS.ProcessEnv = {
    ...process.env,
    SB_GUEST: id,
    SB_RUNNER_FLUSH: guestFlush(id),
    SB_RUNNER_TOOLS: guestTools(id),
    OPENCODE_CONFIG_DIR: `/sb/cfg/consult/${id}/oc`,
    XDG_DATA_HOME: path.join(dir, "data"),
    XDG_STATE_HOME: path.join(dir, "state"),
  };
  delete base.SB_WRITER;
  delete base.SB_BLOCK;
  delete base.SB_PASS;
  if (opts.block && ID.test(opts.block)) {
    base.SB_BLOCK = opts.block;
    base.SB_PASS = String(Number.isInteger(opts.pass) && opts.pass! > 0 ? opts.pass : 1);
  }
  const env = opts.writer ? { ...base, SB_WRITER: "1" } : gitGuard(dir, base);
  let proc: ChildProcess;
  try {
    // detached: its own process group, so ending it never takes this runner down
    proc = spawn(process.execPath, [...process.execArgv, new URL("./main.ts", import.meta.url).pathname], {
      cwd: "/work", env, detached: true, stdio: ["ignore", log, log],
    });
  } catch (e: any) {
    fs.closeSync(log);
    await tell(id, "exited", { error: `couldn't start: ${e?.message ?? e}` });
    return;
  }
  fs.closeSync(log);
  const g: Guest = { proc, ending: false };
  guests.set(id, g);
  proc.on("exit", (code, signal) => {
    if (guests.get(id) !== g || g.ending) return;
    guests.delete(id);
    let tail = "";
    try {
      tail = fs.readFileSync(path.join(dir, "runner.log"), "utf8").slice(-600);
    } catch {}
    void (async () => {
      const left = sweep(id, "/proc", g.proc.pid ?? 0);
      cleanFiles(id);
      await tell(id, "exited", { error: `exit ${code ?? signal}${tail ? `: ${tail}` : ""}`, left });
    })();
  });
  proc.on("error", () => {});
}

// endGuest ends a consult's runner and everything of it; the server hears how many processes
// were left after the runner (killed by the sweep).
export async function endGuest(id: string): Promise<void> {
  if (!ID.test(id)) return;
  const g = guests.get(id);
  let leader = 0;
  if (g) {
    g.ending = true;
    const pid = (leader = g.proc.pid!);
    const gone = new Promise<void>((r) => (g.proc.exitCode !== null || g.proc.signalCode !== null ? r() : g.proc.once("exit", () => r())));
    try {
      process.kill(pid, "SIGTERM");
    } catch {}
    await Promise.race([gone, new Promise((r) => setTimeout(r, 5000))]);
    try {
      process.kill(-pid, "SIGKILL"); // (its group: OpenCode, its MCP server, their children)
    } catch {}
    guests.delete(id);
  }
  await new Promise((r) => setTimeout(r, 200));
  const left = sweep(id, "/proc", leader);
  cleanFiles(id);
  await tell(id, "ended", { left });
}

// tagged: the processes whose environment has SB_GUEST=<id>.
function tagged(id: string, proc = "/proc"): number[] {
  const tag = Buffer.from(`SB_GUEST=${id}\0`);
  const out: number[] = [];
  for (const p of fs.readdirSync(proc)) {
    if (!/^\d+$/.test(p) || Number(p) === process.pid) continue;
    try {
      if (fs.readFileSync(path.join(proc, p, "environ")).includes(tag)) out.push(Number(p));
    } catch {}
  }
  return out;
}

// session: a process's session id (in /proc/<pid>/stat, after the command's closing
// parenthesis: state ppid pgrp session); 0 when it can't be read, or it has exited (a zombie).
function session(pid: number | "self", proc = "/proc"): number {
  try {
    const s = fs.readFileSync(path.join(proc, String(pid), "stat"), "utf8");
    const f = s.slice(s.lastIndexOf(")") + 2).split(" ");
    return f[0] === "Z" ? 0 : Number(f[3]) || 0;
  } catch {
    return 0;
  }
}

// sweep kills every process of a guest's: those tagged SB_GUEST=<id> (what it left behind,
// reparented), and every other process in their sessions or in leader's (the guest runner's
// own: a child started with a cleared environment), never this runner's session; how many.
export function sweep(id: string, proc = "/proc", leader = 0): number {
  const own = session("self", proc);
  const killed = new Set<number>(); // (counted once: a killed process lingers until it's reaped)
  for (let round = 0; round < 3; round++) {
    const sids = new Set<number>(leader > 0 ? [leader] : []);
    const victims = new Set<number>();
    for (const p of tagged(id, proc)) {
      if (!killed.has(p)) victims.add(p);
      sids.add(session(p, proc));
    }
    sids.delete(own);
    sids.delete(0);
    if (sids.size) {
      for (const p of fs.readdirSync(proc)) {
        if (/^\d+$/.test(p) && Number(p) !== process.pid && sids.has(session(Number(p), proc)) && !killed.has(Number(p))) victims.add(Number(p));
      }
    }
    let found = 0;
    for (const p of victims) {
      try {
        process.kill(p, "SIGKILL");
        if (!killed.has(p)) found++;
        killed.add(p);
      } catch {}
    }
    if (!found) break;
  }
  return killed.size;
}

function cleanFiles(id: string) {
  for (const p of [guestDir(id), guestFlush(id), guestTools(id)]) {
    try {
      fs.rmSync(p, { recursive: true, force: true });
    } catch {}
  }
}

// cleanStale removes the files of guests no process runs any more: ones whose container was
// killed or restarted under them (home outlives the container; no runner was left to clean up).
// The host runner calls it as it starts; how many it removed.
export function cleanStale(proc = "/proc"): number {
  let names: string[];
  try {
    names = fs.readdirSync(path.join(HOME, ".sbg"));
  } catch {
    return 0;
  }
  let n = 0;
  for (const id of names) {
    if (!ID.test(id) || guests.has(id) || tagged(id, proc).length) continue;
    cleanFiles(id);
    n++;
  }
  return n;
}

// guestCommand: a control command about a guest (never waited for by the turn it comes in).
export function guestCommand(cmd: any): boolean {
  if (cmd?.type === "consult_start") void startGuest(String(cmd.consult ?? ""), { writer: cmd.writer === true, block: cmd.block, pass: cmd.pass });
  else if (cmd?.type === "consult_end") void endGuest(String(cmd.consult ?? ""));
  else return false;
  return true;
}
