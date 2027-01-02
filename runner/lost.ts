// Why the agent was lost, for its turn's error: OpenCode's own last line, which it prints just
// after it has failed the request, and the container's state then.
import type { ChildProcess } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { stripVTControlCharacters } from "node:util";

export const EXIT_WAIT_MS = 1000;
const DRAIN_MS = 200; // after the exit: a process it left may hold its stderr open for good

const clean = (s: string) => stripVTControlCharacters(s).replace(/\r+\n?/g, "\n").replace(/(?![\n\t])[\p{Cc}\p{Cf}]/gu, "");

function within(p: Promise<void>, ms: number): Promise<void> {
  return new Promise((resolve) => {
    const timer = setTimeout(resolve, ms);
    void p.then(() => {
      clearTimeout(timer);
      resolve();
    });
  });
}

// ExitWatch keeps the end of a process's stderr and how it exited.
export class ExitWatch {
  private err = "";
  private seen = 0; // characters of stderr so far
  private exit: string | null = null;
  private exited: Promise<void>;
  private closed: Promise<void>;

  constructor(proc: Pick<ChildProcess, "stderr" | "once">) {
    proc.stderr!.setEncoding("utf8");
    proc.stderr!.on("data", (d: string) => {
      this.err = (this.err + d).slice(-4000);
      this.seen += d.length;
    });
    this.exited = new Promise((resolve) =>
      proc.once("exit", (code, signal) => {
        this.exit = String(code ?? signal);
        resolve();
      }),
    );
    this.closed = new Promise((resolve) => proc.once("close", () => resolve()));
  }

  tail(n: number): string {
    return clean(this.err.slice(-n)).trim();
  }

  // settled: the process has exited and its stderr is read, or ms have passed.
  async settled(ms = EXIT_WAIT_MS): Promise<void> {
    await within(this.exited, ms);
    if (this.exit !== null) await within(this.closed, Math.min(DRAIN_MS, ms));
  }

  // reason is whether and how it exited, and the last line it wrote (not a stack trace's: those
  // are indented). OpenCode also gives its server up when that is alive but silent for too long:
  // of one still running, only a line written during the wait counts.
  async reason(ms = EXIT_WAIT_MS): Promise<string> {
    const before = this.seen;
    await this.settled(ms);
    const text = this.exit !== null ? this.err : this.seen > before ? this.err.slice(before - this.seen) : "";
    const last = clean(text).split("\n").findLast((l) => /^\S.*[\p{L}\p{N}]/u.test(l))?.trimEnd().slice(0, 500);
    return (this.exit !== null ? `opencode exited (${this.exit})` : "opencode is still running") + (last ? `; its last line: ${last}` : "");
  }
}

// ---------- the container ----------

export interface Counters {
  pidsHit: number; // times a process or thread was refused
  oom: number; // times the container reached its own memory limit for good
  oomKill: number; // its processes the kernel killed for memory, whoever ran out
}

interface Proc {
  name: string;
  rss: number; // bytes
  threads: number;
}

const read = (...p: string[]): string => {
  try {
    return fs.readFileSync(path.join(...p), "utf8").trim();
  } catch {
    return "";
  }
};

const field = (text: string, key: string): number | undefined => {
  const m = new RegExp(`^${key}:?\\s+(\\d+)`, "m").exec(text);
  return m ? Number(m[1]) : undefined;
};

// counters: undefined when there is no cgroup v2 to read.
export function counters(cg = "/sys/fs/cgroup"): Counters | undefined {
  const mem = read(cg, "memory.events");
  const [pidsHit, oom, oomKill] = [field(read(cg, "pids.events"), "max"), field(mem, "oom"), field(mem, "oom_kill")];
  return pidsHit === undefined || oom === undefined || oomKill === undefined ? undefined : { pidsHit, oom, oomKill };
}

// (synchronous reads only, and no ps: at the process limit nothing can start, a thread neither)
function processes(proc: string): Proc[] {
  const out: Proc[] = [];
  for (const pid of fs.readdirSync(proc)) {
    if (!/^\d+$/.test(pid)) continue;
    const st = read(proc, pid, "status");
    if (!st) continue; // (it ended meanwhile)
    let name = /^Name:\s*(.*)$/m.exec(st)?.[1] ?? "?";
    try {
      name = path.basename(fs.readlinkSync(path.join(proc, pid, "exe")).replace(/ \(deleted\)$/, "")); // (Node's own name is "MainThread")
    } catch {}
    out.push({ name: name.replace(/[^\w.+-]/g, "_").slice(0, 32), rss: (field(st, "VmRSS") ?? 0) * 1024, threads: field(st, "Threads") ?? 1 });
  }
  return out;
}

const size = (n: number) => (n >= 1024 ** 3 ? `${(n / 1024 ** 3).toFixed(1)} GiB` : `${Math.round(n / 1024 ** 2)} MiB`);
const count = (n: number, one: string, many = one + "s") => `${n.toLocaleString("en-US")} ${n === 1 ? one : many}`;
const of = (now: string, max: string, show: (n: number) => string) => (/^\d+$/.test(max) ? `${show(Number(now))} of ${show(Number(max))}` : show(Number(now)));

// containerNote says how the container stands, in a line or two: enough to tell a full process
// limit from a kill for memory, a stall, or none of them (something killed it). before: the counters as the
// turn began, so that an earlier trouble isn't taken for this one. What can't be read is left
// out; it never throws.
export function containerNote(before?: Counters, cg = "/sys/fs/cgroup", proc = "/proc"): string {
  try {
    const parts: string[] = [];
    const now = counters(cg);
    const since = before ? "this turn" : "since the container started";
    const hits = now && now.pidsHit - (before?.pidsHit ?? 0);
    const kills = now && now.oomKill - (before?.oomKill ?? 0);

    const pids = read(cg, "pids.current");
    if (pids) {
      const hit = hits === undefined ? "" : hits ? ` (limit hit ${count(hits, "time")} ${since})` : ` (limit not hit ${since})`;
      parts.push(`${of(pids, read(cg, "pids.max"), (n) => n.toLocaleString("en-US"))} processes and threads${hit}`);
    }
    if (kills !== undefined) {
      const own = now!.oom > (before?.oom ?? 0);
      parts.push(kills ? `${count(kills, "process", "processes")} killed for memory ${since}${own ? "" : ", by a limit outside the container"}` : `none killed for memory ${since}`);
    }
    const mem = read(cg, "memory.current");
    if (mem) {
      const stat = read(cg, "memory.stat");
      const more = [`${size((field(stat, "inactive_file") ?? 0) + (field(stat, "active_file") ?? 0))} of it file cache`];
      const swap = read(cg, "memory.swap.current");
      if (swap) more.push(`swap ${of(swap, read(cg, "memory.swap.max"), size)}`);
      parts.push(`memory ${of(mem, read(cg, "memory.max"), size)} (${more.join(", ")})`);
    }
    const waited = [["disk", "io"], ["memory", "memory"], ["CPU", "cpu"]].flatMap(([what, file]) => {
      const m = /^some .*avg60=([\d.]+)/m.exec(read(cg, `${file}.pressure`));
      return m ? [`${what} ${Math.round(Number(m[1]))}%`] : [];
    });
    if (waited.length) parts.push(`time some work waited in the last minute: ${waited.join(", ")}`);

    let ps: Proc[] = [];
    try {
      ps = processes(proc);
    } catch {}
    const lines = parts.length ? [`Container: ${parts.join("; ")}.`] : [];
    if (ps.length) {
      const top = ps.sort((a, b) => b.rss - a.rss).slice(0, 5);
      lines.push(`Biggest of ${count(ps.length, "process", "processes")}: ${top.map((p) => `${p.name} ${size(p.rss)} (${count(p.threads, "thread")})`).join(", ")}.`);
      const by = new Map<string, { procs: number; threads: number }>();
      for (const p of ps) {
        const g = by.get(p.name) ?? { procs: 0, threads: 0 };
        by.set(p.name, { procs: g.procs + 1, threads: g.threads + p.threads });
      }
      const [name, most] = [...by].sort((a, b) => b[1].threads - a[1].threads)[0];
      lines.push(`Most threads: ${name}, ${most.threads.toLocaleString("en-US")} in ${count(most.procs, "process", "processes")}.`);
    }
    return lines.join("\n");
  } catch {
    return "";
  }
}
