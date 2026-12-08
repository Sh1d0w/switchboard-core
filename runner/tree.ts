// The work tree's fingerprint: what Switchboard reads to tell which tool calls changed the
// repositories' files (the report's run line, the progress watchdog). Guessing it from shell
// commands misread them both ways (a quoted ">" taken for a redirect, sys.stdout.write for a
// file write, a git merge run with -C missed), so after a tool call that may touch files the
// runner asks git: per repository, `git add -A` into an index of the runner's own (outside the
// work tree; a copy of the repository's index the first time, for its stat cache) and `git
// write-tree`. That is the exact content of tracked and untracked files git doesn't ignore:
// a commit doesn't change it, a file under /tmp, /work/.scratch or in .gitignore isn't in it,
// and only files whose stat changed are read again. When it changed, the paths that did come
// with it (git diff-tree), so the server can leave out documentation and build output; past
// MAX_PATHS they're grouped by directory ("app/coverage/": something under it).
//
// The objects `git add` writes (a blob per new contents of a file) go to an object directory
// of the runner's own, beside the index, with the repository's as an alternate to read from:
// never into the agent's .git (a 30 MB file rewritten three times added 91 MB there, a 60,000
// file directory 60,000 loose objects, inviting an auto-gc in the middle of its work). That
// directory only grows, so after a fingerprint, once it holds more than PRUNE_MIN_MB and twice
// what it kept the last time, it keeps the latest tree's objects alone (TestWorkTreeOwnObjects;
// TestWorkTreeBench times it).
//
// Submodules and repositories nested in a repository are a gitlink to git (their commit, not
// their files): an edit inside one would leave the fingerprint as it was. Each one that is
// checked out is fingerprinted too, as a repository of its own ("app/vendor/lib"; at most
// MAX_NESTED, two levels), so their edits are measured like any other; past that the call
// gets `tree_skipped` and the server reads the call instead.
//
// `head` is each repository's HEAD commit, hashed like the tree: with it the server tells
// moving the checkout to other commits (git checkout <branch>, git pull) from putting a file
// back (git checkout <file>), which a command alone can't. It's sent even when the tree is
// skipped (it costs a rev-parse).
//
// It is capped (CAP_MS for all repositories): past that the call gets `tree_skipped` with
// the reason instead, and after OFF_AFTER of those in a row the runner stops fingerprinting
// for the session (`tree_skipped` on every call says so); the server then falls back to
// reading the commands. A `git add` that fails for more than a file it couldn't read (the
// object directory unwritable, the disk full) skips the call too: its tree would be the old
// one, and every later change would read as none. Measured (TestWorkTreeBench): on a clone of
// Switchboard (~800 files) 7 ms with nothing changed, 10 ms after an edit; on 30,000 files 24
// and 41 ms.
import { execFile } from "node:child_process";
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";

export const CAP_MS = 1000;
const OFF_AFTER = 2;
const MAX_PATHS = 100;
const MAX_NESTED = 16;
export const PRUNE_MIN_MB = 64;
const MAX_PRUNE_KEEP = 20_000; // tree entries a prune keeps the objects of, one by one

export type Repo = { name: string; dir: string };
export type TreeState = { tree?: string; head?: string; tree_changed?: string[]; tree_more?: number; tree_skipped?: string };

type Env = Record<string, string>;

function git(args: string[], cwd: string, timeout: number, env?: Env): Promise<string> {
  return new Promise((resolve, reject) => {
    const c = execFile(
      "git",
      // (core.splitIndex=false: a split index would write its shared part into the agent's .git)
      ["-c", "core.fsmonitor=false", "-c", "core.splitIndex=false", "-c", "advice.addEmbeddedRepo=false", "-c", "gc.auto=0", ...args],
      { cwd, env: env ? { ...process.env, ...env } : process.env, timeout: Math.max(1, timeout), maxBuffer: 16 << 20 },
      (err, stdout, stderr) => {
        // (a git stopped by the timeout can end without an error, and without its output)
        const killed = (err as any)?.killed || c.killed || !!c.signalCode;
        if (err || killed) reject(Object.assign(new Error(String(stderr || err?.message || "killed").trim()), { killed, stderr: String(stderr ?? "") }));
        else resolve(stdout.trim());
      },
    );
  });
}

// perFile: `git add --ignore-errors` failed only on files it couldn't read (gone meanwhile,
// unreadable, a nested repository with no commit yet): those are left out, the rest is
// added. Anything else (it couldn't write an object, the index) is a failure of the whole.
const PER_FILE = /^error: (open\(|unable to index file |'[^']*' does not have a commit checked out|readlink\(|read error|short read|cannot stat )/;
export function addFailedPerFile(stderr: string): boolean {
  const errs = stderr.split("\n").filter((l) => /^(error|fatal):/.test(l));
  if (!errs.length) return false;
  if (/insufficient permission|failed to insert into database|unable to (write|create)|No space left/.test(stderr)) return false;
  return errs.every((l) => PER_FILE.test(l));
}

// grouped: changed paths, at most MAX_PATHS: past that, by their directories, as deep as
// still fits ("app/coverage/" for whatever changed under it); more: what didn't fit at all.
export function grouped(paths: string[], max = MAX_PATHS): { paths: string[]; more: number } {
  if (paths.length <= max) return { paths, more: 0 };
  let best: string[] | null = null;
  for (let depth = 1; ; depth++) {
    const set = new Set<string>();
    let deeper = false;
    for (const p of paths) {
      const parts = p.split("/");
      if (parts.length > depth) {
        set.add(parts.slice(0, depth).join("/") + "/");
        deeper = true;
      } else set.add(p);
    }
    if (set.size > max) break;
    best = [...set].sort();
    if (!deeper) break;
  }
  if (best) return { paths: best, more: 0 };
  return { paths: paths.slice(0, max), more: paths.length - max };
}

type RepoState = {
  tree: string; // its last tree
  links: string[]; // the gitlinks in it (submodules, nested repositories)
  objects: string; // the repository's own object directory (read through the alternate)
  index: string; // the repository's own index
  kept: number; // bytes in the private object directory after its last rebuild (-1: not measured yet)
  grew: boolean; // objects were written since the last prune's look
};

export class WorkTree {
  private state = new Map<string, RepoState>(); // repository → what's known of it
  private slow = 0; // fingerprints over the cap in a row
  private off = ""; // why fingerprinting stopped for the session
  private queue: Promise<unknown> = Promise.resolve();
  private repos: () => Repo[];
  private tmp: string;
  private cap: number;
  private pruneOver: number; // bytes
  pruneKeep = MAX_PRUNE_KEEP; // (tests set it lower)

  constructor(repos: () => Repo[], tmp = path.join(os.tmpdir(), `sb-tree-${process.pid}`), cap = CAP_MS, pruneMinMB = PRUNE_MIN_MB) {
    this.repos = repos;
    this.tmp = tmp;
    this.cap = cap;
    this.pruneOver = pruneMinMB * 1048576;
    if (tmp === path.join(os.tmpdir(), `sb-tree-${process.pid}`)) cleanStale();
  }

  // fingerprint, one at a time (calls that finish together would share the indexes)
  fingerprint(): Promise<TreeState> {
    const p = this.queue.then(() => this.compute());
    this.queue = p.catch(() => {}).then(() => this.prune()).catch(() => {}); // (after the event has its fingerprint)
    return p;
  }

  private files(name: string) {
    const base = path.join(this.tmp, crypto.createHash("sha256").update(name).digest("hex").slice(0, 16));
    return { index: base + ".index", objects: base + ".objects" };
  }

  // env: git's environment for a repository's private index and object directory.
  private env(name: string, st: { objects: string }): Env {
    const f = this.files(name);
    return { GIT_INDEX_FILE: f.index, GIT_OBJECT_DIRECTORY: f.objects, GIT_ALTERNATE_OBJECT_DIRECTORIES: st.objects };
  }

  // heads: each repository's HEAD, hashed (unborn: empty); "" when there's none.
  private async heads(repos: Repo[], timeout: number): Promise<string> {
    const lines: string[] = [];
    for (const r of repos) {
      if (!fs.existsSync(path.join(r.dir, ".git"))) continue;
      const h = await git(["rev-parse", "-q", "--verify", "HEAD"], r.dir, timeout).catch(() => "");
      lines.push(`${r.name} ${h}`);
    }
    return lines.length ? hash(lines) : "";
  }

  private async compute(): Promise<TreeState> {
    if (this.off) return { tree_skipped: this.off, ...(await this.headOnly()) };
    const start = Date.now();
    const left = () => this.cap - (Date.now() - start);
    const lines: string[] = [];
    const heads: string[] = [];
    const changed: string[] = [];
    let more = 0;
    try {
      fs.mkdirSync(this.tmp, { recursive: true, mode: 0o700 });
      const todo: (Repo & { depth: number })[] = this.repos().map((r) => ({ ...r, depth: 0 }));
      let nested = 0;
      while (todo.length) {
        const r = todo.shift()!;
        if (!fs.existsSync(path.join(r.dir, ".git"))) continue;
        let st = this.state.get(r.name);
        const known = !!st; // (fingerprinted before: a tree of "" now means it started afresh)
        if (!st) {
          // (a worktree's or submodule's .git is a file: git says where its objects and index are)
          const [objects, index] = (await git(["rev-parse", "--git-path", "objects", "--git-path", "index"], r.dir, left())).split("\n");
          st = { tree: "", links: [], objects: path.resolve(r.dir, objects), index: path.resolve(r.dir, index), kept: -1, grew: false };
        }
        const f = this.files(r.name);
        const env = this.env(r.name, st);
        fs.mkdirSync(f.objects, { recursive: true, mode: 0o700 });
        fs.rmSync(f.index + ".lock", { force: true }); // (left by a run that was cut off)
        if (!fs.existsSync(f.index)) {
          try {
            fs.copyFileSync(st.index, f.index);
          } catch {} // (none yet: everything is read once)
        }
        await git(["add", "-A", "--ignore-errors", "--", "."], r.dir, left(), env).catch((e) => {
          if (e.killed || !addFailedPerFile(e.stderr)) throw e; // (an unreadable file is left out, the rest goes on)
        });
        const tree = await git(["write-tree"], r.dir, left(), env);
        heads.push(`${r.name} ${await git(["rev-parse", "-q", "--verify", "HEAD"], r.dir, left()).catch((e) => {
          if (e.killed) throw e;
          return ""; // (no commit yet)
        })}`);
        const before = st.tree;
        if (before && before !== tree) {
          const names = await git(["diff-tree", "-r", "--name-only", "--no-renames", before, tree], r.dir, left(), env).catch((e) => {
            if (e.killed) throw e;
            return "";
          });
          for (const n of names.split("\n")) if (n) changed.push(`${r.name}/${n}`);
          if (!names) more++; // (couldn't tell which: counts as a change of code)
        } else if (known && !before) {
          more++; // (it started afresh, a prune's or a failure's: what changed in it is unknown)
        }
        if (before !== tree) {
          st.grew = true;
          // the gitlinks (submodules, nested repositories) only change with the tree
          const ls = await git(["ls-files", "-s"], r.dir, left(), env);
          st.links = ls.split("\n").filter((l) => l.startsWith("160000 ")).map((l) => l.slice(l.indexOf("\t") + 1));
        }
        st.tree = tree;
        this.state.set(r.name, st);
        lines.push(`${r.name} ${tree}`);
        if (r.depth < 2) {
          for (const l of st.links) {
            if (++nested > MAX_NESTED) throw Object.assign(new Error(`more than ${MAX_NESTED} nested repositories`), { nested: true });
            todo.push({ name: `${r.name}/${l}`, dir: path.join(r.dir, l), depth: r.depth + 1 });
          }
        }
      }
    } catch (e: any) {
      for (const st of this.state.values()) st.tree = ""; // (what's known may be stale now: the next one can't say what changed, tree_more)
      if (!e?.killed) {
        // (a private index or object directory gone bad would fail every call: the next starts afresh)
        try {
          fs.rmSync(this.tmp, { recursive: true, force: true });
        } catch {}
      }
      const why = e?.killed
        ? `the work tree's fingerprint took over ${this.cap} ms`
        : e?.nested
          ? e.message
          : `git failed: ${String(e?.message ?? e).slice(0, 200)}`;
      if (e?.killed && ++this.slow >= OFF_AFTER) this.off = `${why} ${OFF_AFTER} times; off for this session`;
      return { tree_skipped: why, ...(await this.headOnly()) };
    }
    this.slow = 0;
    if (!lines.length) return {};
    const out: TreeState = { tree: hash(lines), head: hash(heads) };
    const g = grouped(changed);
    if (g.paths.length) out.tree_changed = g.paths;
    if (more + g.more) out.tree_more = more + g.more;
    return out;
  }

  // headOnly: HEAD of the same repositories a fingerprint covers (the nested ones it found too,
  // in its order), so a skipped call's head compares with a fingerprinted one's.
  private async headOnly(): Promise<{ head?: string }> {
    const repos = this.repos();
    for (const name of this.state.keys()) {
      const dir = this.dirOf(name);
      if (dir && !repos.some((r) => r.name === name)) repos.push({ name, dir });
    }
    const h = await this.heads(repos, 300);
    return h ? { head: h } : {};
  }

  // prune: a private object directory past its limit keeps only the objects of its latest
  // tree (what the next diff-tree and the private index need); the rest go. Nothing is read
  // again, so a file the agent changes meanwhile can't get in the way.
  private async prune() {
    for (const [name, st] of this.state) {
      if (!st.tree || !st.grew) continue;
      st.grew = false;
      const f = this.files(name);
      const size = dirBytes(f.objects);
      if (st.kept < 0) {
        st.kept = size; // (its first: all it holds is the tree's)
        continue;
      }
      if (size <= Math.max(this.pruneOver, 2 * st.kept)) continue;
      const fresh = f.objects + ".new";
      try {
        const dir = this.dirOf(name);
        if (!dir) throw new Error("gone");
        const ls = await git(["ls-tree", "-r", "-t", st.tree], dir, 30_000, this.env(name, st));
        // (a tree of very many files: moving its objects one by one takes longer than reading
        // them again would; it starts afresh instead)
        if (ls.split("\n").length > this.pruneKeep) throw new Error("too many to keep");
        fs.rmSync(fresh, { recursive: true, force: true });
        fs.mkdirSync(fresh, { mode: 0o700 });
        for (const id of [st.tree, ...ls.split("\n").map((l) => l.split(/\s+/)[2])]) {
          if (!id || id.length < 40) continue;
          const from = path.join(f.objects, id.slice(0, 2), id.slice(2));
          if (!fs.existsSync(from)) continue; // (the repository's own: read through the alternate)
          fs.mkdirSync(path.join(fresh, id.slice(0, 2)), { recursive: true });
          fs.renameSync(from, path.join(fresh, id.slice(0, 2), id.slice(2)));
        }
        if (fs.existsSync(path.join(f.objects, "pack"))) fs.renameSync(path.join(f.objects, "pack"), path.join(fresh, "pack"));
        fs.rmSync(f.objects, { recursive: true, force: true });
        fs.renameSync(fresh, f.objects);
        st.kept = dirBytes(f.objects);
      } catch {
        // (this one starts afresh: its index and objects go, the next fingerprint reads it all)
        fs.rmSync(fresh, { recursive: true, force: true });
        fs.rmSync(f.objects, { recursive: true, force: true });
        fs.rmSync(f.index, { force: true });
        st.tree = "";
        st.kept = -1;
      }
    }
  }

  private dirOf(name: string): string {
    for (const r of this.repos()) {
      if (name === r.name) return r.dir;
      if (name.startsWith(r.name + "/")) return path.join(r.dir, name.slice(r.name.length + 1));
    }
    return "";
  }
}

function hash(lines: string[]): string {
  return crypto.createHash("sha256").update(lines.join("\n")).digest("hex").slice(0, 24);
}

// dirBytes: the size of the files under a directory.
export function dirBytes(d: string): number {
  let n = 0;
  let ents: fs.Dirent[];
  try {
    ents = fs.readdirSync(d, { withFileTypes: true });
  } catch {
    return 0;
  }
  for (const e of ents) {
    const p = path.join(d, e.name);
    if (e.isDirectory()) n += dirBytes(p);
    else
      try {
        n += fs.statSync(p).size;
      } catch {}
  }
  return n;
}

// cleanStale: the private indexes and objects of runners no longer running (a restarted
// container keeps its /tmp).
function cleanStale() {
  try {
    for (const d of fs.readdirSync(os.tmpdir())) {
      const m = /^sb-tree-(\d+)$/.exec(d);
      if (!m || Number(m[1]) === process.pid) continue;
      try {
        process.kill(Number(m[1]), 0);
        continue; // (still running)
      } catch {}
      fs.rmSync(path.join(os.tmpdir(), d), { recursive: true, force: true });
    }
  } catch {}
}

// Tool calls that can't change files (OpenCode's kinds; Switchboard's own tools work on the
// server): no fingerprint after them.
const NO_FILES = new Set(["read", "search", "fetch", "think"]);
export function mayTouchFiles(kind: unknown, title: unknown): boolean {
  return !NO_FILES.has(String(kind ?? "")) && !/^switchboard_/.test(String(title ?? ""));
}
