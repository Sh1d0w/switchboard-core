// Workspace git runs here, inside the container: mirrors and workspaces are
// agent-writable, so the host never runs git in them.
import { execFile } from "node:child_process";
import { createHash } from "node:crypto";
import fs from "node:fs";
import path from "node:path";
import { ctl } from "./ctl.ts";

const BRANCH = process.env.SB_BRANCH ?? "";
// the pause before what was published is told again (tests set it lower: they have no control socket)
const PUBLISHED_RETRY_MS = Number(process.env.SB_PUBLISHED_RETRY_MS) || 2000;
// git_name/git_email: who the agent's commits there are by (Switchboard decides: a repository
// reached through a GitHub App commits as the app's bot; empty, the chat's own identity below)
const REPOS: { name: string; base?: string; upstream?: boolean; git_name?: string; git_email?: string }[] = JSON.parse(process.env.SB_REPOS || "[]");

// where the workspace and the mirrors are (tests point them elsewhere, as guests.ts)
const WORK = process.env.SB_WORK_DIR || "/work";
const MIRRORS = process.env.SB_REPOS_DIR || "/sb/repos";
const UPSTREAMS = process.env.SB_UPSTREAM_DIR || "/sb/upstream";
// What one repository's first checkout may take, clone and retry included. A clone copies the
// whole history: several chats starting together on a slow disk took over the 2 minutes other
// commands get, and git killed that way says nothing (2026-12-22).
const CHECKOUT_MS = Number(process.env.SB_CHECKOUT_MS) || 20 * 60_000;
const RETRY_MS = Number(process.env.SB_CHECKOUT_RETRY_MS) || 2000;

// GitError says how git ended, not only what it printed: killed, it prints nothing.
export class GitError extends Error {
  code: number | null;
  signal: string;
  timedOut: boolean;
  stderr: string;
  constructor(args: string[], err: any, stderr: string, ms: number, limit: number) {
    const code = typeof err.code === "number" ? err.code : null;
    const signal = String(err.signal ?? "");
    const timedOut = Boolean(err.killed) && ms >= limit;
    const how = timedOut
      ? `stopped after ${Math.round(ms / 1000)} s (its time limit)`
      : signal
        ? `killed by ${signal} after ${Math.round(ms / 1000)} s`
        : code !== null
          ? `exit code ${code}`
          : String(err.message);
    super(`git ${args.join(" ")}: ${how}${stderr ? `: ${stderr}` : ""}`);
    this.code = code;
    this.signal = signal;
    this.timedOut = timedOut;
    this.stderr = stderr;
  }
}

async function git(args: string[], cwd = WORK, timeout = 120_000): Promise<string> {
  return (await gitRaw(args, cwd, timeout)).trim();
}

function gitRaw(args: string[], cwd = WORK, timeout = 120_000, maxBuffer = 4 << 20, encoding: BufferEncoding = "utf8"): Promise<string> {
  const t0 = Date.now();
  return new Promise((resolve, reject) =>
    execFile("git", args, { cwd, timeout, maxBuffer, encoding }, (err, stdout, stderr) =>
      err ? reject(new GitError(args, err, String(stderr).trim(), Date.now() - t0, timeout)) : resolve(stdout),
    ),
  );
}

async function verify(ref: string, dir: string): Promise<boolean> {
  try {
    await git(["rev-parse", "-q", "--verify", ref], dir);
    return true;
  } catch {
    return false;
  }
}

// A repository that has no checkout: the chat doesn't start without it (main.ts).
export interface RepoFailure {
  name: string;
  source: string; // the mirror it's cloned from
  message: string;
  code: number | null; // git's exit code (null: killed, or not git's failure)
  signal: string;
  timed_out: boolean;
  stderr: string;
}

export interface Workspace {
  problems: string[]; // worth a warning: every repository is there
  failed: RepoFailure[]; // no checkout, by name
  ok: number; // repositories checked out
}

// Clone missing repos from the project mirrors and put each on the chat's branch. Repos with
// a real remote also get it as the read-only `upstream` remote. A chat whose branch is already
// published (reopened after its workspace was freed) continues from it; a new helper starts
// from its parent's latest published branch, everyone else from the repository's branch upstream (the project's, else the default one).
// The repositories are prepared at the same time, at most four at once (each a local copy of
// the server's mirror).
export async function prepareWorkspace(): Promise<Workspace> {
  const problems: string[] = [];
  const failed: RepoFailure[] = [];
  const started = Date.now();
  try {
    installCommitHooks();
  } catch (e: any) {
    problems.push(`the agent's git hooks (the Switchboard-Chat trailer): ${e.message}`);
  }
  fs.rmSync(cloning(), { recursive: true, force: true }); // (a start cut short)
  await eachRepo(async (r) => {
    const dir = path.join(WORK, r.name);
    const t0 = Date.now();
    if (!fs.existsSync(path.join(dir, ".git"))) {
      try {
        await checkout(r, dir, t0 + CHECKOUT_MS, problems);
        console.error(`runner: ${r.name} checked out in ${Date.now() - t0} ms`);
      } catch (e: any) {
        const g = e instanceof GitError ? e : null;
        const f = { name: r.name, source: mirrorOf(r), message: String(e.message), code: g?.code ?? null, signal: g?.signal ?? "", timed_out: g?.timedOut ?? false, stderr: g?.stderr ?? "" };
        failed.push(f);
        console.error(`runner: ${r.name} not checked out from ${f.source}: ${f.message}`);
        return;
      }
    }
    try {
      // (every start, not only a new clone's: a workspace from before gets the identity now
      // decided, e.g. the GitHub App's bot once Switchboard knows its account)
      const who = commitIdentity(r);
      await git(["config", "user.name", who.name], dir);
      await git(["config", "user.email", who.email], dir);
    } catch (e: any) {
      problems.push(`${r.name}: ${e.message}`);
    }
  });
  fs.rmSync(cloning(), { recursive: true, force: true });
  problems.sort(); // (by name: the same order whichever repository finished first)
  failed.sort((a, b) => (a.name < b.name ? -1 : 1));
  const ok = REPOS.length - failed.length;
  if (REPOS.length) console.error(`runner: workspace prepared in ${Date.now() - started} ms (${ok} of ${REPOS.length} repositories)`);
  return { problems, failed, ok };
}

const mirrorOf = (r: { name: string }) => `${MIRRORS}/${r.name}.git`;
const cloning = () => path.join(WORK, ".sb-cloning"); // (on /work's file system, to rename from; core/done.go doesn't take one left behind for unsaved work)

// checkout makes one repository's checkout beside its place and moves it there whole, so one
// cut short is never taken for a checkout. A failure is tried once more (another chat may have
// been writing the mirror), except one that ran out of time.
async function checkout(r: (typeof REPOS)[number], dir: string, deadline: number, problems: string[]) {
  const tmp = path.join(cloning(), r.name);
  for (let last = false; ; last = true) {
    try {
      await cloneInto(r, tmp, deadline, problems);
      break;
    } catch (e: any) {
      fs.rmSync(tmp, { recursive: true, force: true });
      upstreamSet.delete(r.name);
      if (last || e.timedOut || Date.now() + RETRY_MS >= deadline) throw e;
      console.error(`runner: ${r.name}: ${e.message}; trying once more`);
      await new Promise((res) => setTimeout(res, RETRY_MS));
    }
  }
  if (fs.existsSync(dir) && fs.readdirSync(dir).length) {
    // (files, but no .git: the agent's, so they're kept)
    const aside = `${dir}.not-a-checkout-${Date.now()}`;
    fs.renameSync(dir, aside);
    problems.push(`${r.name}: ${dir} was no longer a git checkout: its files were moved to ${aside}, and it was checked out again`);
  }
  fs.renameSync(tmp, dir);
}

async function cloneInto(r: (typeof REPOS)[number], tmp: string, deadline: number, problems: string[]) {
  const left = () => Math.max(1, deadline - Date.now());
  fs.mkdirSync(cloning(), { recursive: true });
  await git(["clone", "-q", "--no-checkout", "--", mirrorOf(r), tmp], WORK, left());
  upstreamSet.delete(r.name); // (a new clone has no upstream remote yet)
  let stale = false;
  try {
    await ensureUpstreamRemote(r, tmp, left());
  } catch (e) {
    // (not there, after a restore from a backup with the remote out of reach: the mirror will do)
    if (fs.existsSync(path.join(UPSTREAMS, `${r.name}.git`, "HEAD"))) throw e;
    stale = true;
    problems.push(`${r.name}: the server has no copy of its remote now, so this chat starts from what the project had`);
  }
  let start = "HEAD";
  if (BRANCH && (await verify(`origin/${BRANCH}`, tmp))) start = `origin/${BRANCH}`;
  else if (r.base?.startsWith("upstream/") && (await verify(r.base, tmp))) start = r.base; // (the repository's branch as the project sets it, or a pull-request helper's)
  else if (stale && r.base?.startsWith("upstream/")) start = `origin/${r.base.slice("upstream/".length)}`;
  else if (r.base && (await verify(`origin/${r.base}`, tmp))) start = `origin/${r.base}`;
  else if (r.upstream && (await verify("upstream/HEAD", tmp))) start = "upstream/HEAD";
  else if (!(await verify("HEAD", tmp))) {
    const others = (await git(["for-each-ref", "--format=%(refname)", "refs/remotes/origin"], tmp)).split("\n");
    if (others.includes("refs/remotes/origin/sb/main")) start = "origin/sb/main"; // (the project's base)
    else if (others.some((b) => b && b !== "refs/remotes/origin/HEAD" && !b.startsWith("refs/remotes/origin/sb/"))) throw new Error(`${mirrorOf(r)}: its HEAD names a branch it doesn't have`);
    else {
      await git(["symbolic-ref", "HEAD", `refs/heads/${BRANCH}`], tmp); // (no commits yet, but chats': this one's branch starts empty)
      return;
    }
  }
  await git(["checkout", "-q", "-B", BRANCH, start], tmp, left());
}

// commitIdentity is who the agent's commits in repository r are by, as author and committer:
// the one Switchboard sent (the GitHub App's bot, `<slug>[bot]` with its noreply address, so
// GitHub links the commits to the app and shows its icon), else the chat's own, an address
// that belongs to no account (a token's or GitLab's repositories, a local one). Which chat
// made a commit is in its message either way: the Switchboard-Chat trailer (COMMIT_HOOK).
export function commitIdentity(r: { git_name?: string; git_email?: string }): { name: string; email: string } {
  if (r.git_name && r.git_email) return { name: r.git_name, email: r.git_email };
  return { name: `Switchboard agent ${process.env.SB_THREAD}`, email: `${process.env.SB_THREAD}@switchboard.local` };
}

// The agent's git runs the hooks in hooksDir() (core.hooksPath given in its environment:
// commitHookEnv), each a copy of COMMIT_HOOK. A setting given that way outranks the
// repository's own and the global config, so a project's own hooks path (husky's) doesn't
// replace it; each hook first runs the one git would have run without it (the repository's
// core.hooksPath, else .git/hooks), with the same arguments and input, and answers as it did.
// The two that see a commit's message then end it with the chat's trailer,
// `Switchboard-Chat: <chat id>`, exactly once: any such line already in the message (an
// amend, a rebase, a squash of the chat's own commits; a commit made by another chat) is
// taken out first, so the commit names the chat that made it last, as its committer did
// before. prepare-commit-msg runs for every commit, `--no-verify` and merges, cherry-picks and
// rebases too; commit-msg, after an editor, adds it to a message written there (an empty one
// stays empty, and git still refuses it). A trailer that can't be added never stops the
// commit. Only the agent's processes get it (not the runner's own git, the start hook, or a
// consult agent, whose git refuses a hooks path: guests.ts), and a git started without the
// agent's environment doesn't run it. No other trailer is added (no Co-Authored-By).
// (resolved at call time: TMPDIR follows the scratch fallback by then, and /tmp itself may be
// unwritable — the 2026-12-16 incident)
export function hooksDir(): string {
  return process.env.SB_HOOKS_DIR || path.join(process.env.TMPDIR || "/tmp", "sb-githooks");
}
// (the hooks git runs for the agent's own commands; those of the receiving side run in the
// repository pushed to, with its own settings, as git gives a local push none of these)
const HOOK_NAMES = [
  "applypatch-msg", "pre-applypatch", "post-applypatch", "pre-commit", "pre-merge-commit", "prepare-commit-msg", "commit-msg",
  "post-commit", "pre-rebase", "post-checkout", "post-merge", "pre-push", "reference-transaction", "pre-auto-gc", "post-rewrite",
  "sendemail-validate", "post-index-change", "p4-changelist", "p4-prepare-changelist", "p4-post-changelist", "p4-pre-submit",
];
export const COMMIT_HOOK = [
  "#!/bin/sh",
  "# Switchboard's git hooks for an agent's commits (runner/git.ts: COMMIT_HOOK)",
  'name=${0##*/}',
  "# the hook git would have run: the last core.hooksPath not given for this command (this one), else .git/hooks",
  "own=$(git config --type=path --show-scope --get-all core.hooksPath 2>/dev/null | grep -v '^command\t' | tail -n 1 | cut -f2-)",
  '[ -n "$own" ] || own=$(git rev-parse --git-common-dir 2>/dev/null)/hooks',
  'hook=$own/$name',
  'if [ -d "$own" ] && [ "$(cd "$own" && pwd -P)" = "$(cd "${0%/*}" && pwd -P)" ]; then hook=; fi',
  'case $name in',
  "prepare-commit-msg|commit-msg) ;;",
  '*) if [ -n "$hook" ] && [ -f "$hook" ] && [ -x "$hook" ]; then exec "$hook" "$@"; fi; exit 0 ;;',
  "esac",
  'if [ -n "$hook" ] && [ -f "$hook" ] && [ -x "$hook" ]; then "$hook" "$@" || exit $?; fi',
  'case $SB_THREAD in ""|*[!A-Za-z0-9_-]*) exit 0 ;; esac',
  "# (no message yet, an editor's to come: commit-msg adds it after)",
  "grep -v '^#' \"$1\" | grep -q '[^[:space:]]' || exit 0",
  'tmp="$1.sb-chat"',
  "if grep -v '^Switchboard-Chat:' \"$1\" > \"$tmp\" && git interpret-trailers --in-place --if-exists replace --trailer \"Switchboard-Chat: $SB_THREAD\" \"$tmp\" && mv -f \"$tmp\" \"$1\"; then :; else rm -f \"$tmp\"; fi",
  "exit 0",
  "",
].join("\n");

// installCommitHooks writes hooksDir() (each start: the runner's version of the hook).
export function installCommitHooks(dir = hooksDir()): void {
  fs.mkdirSync(dir, { recursive: true, mode: 0o755 });
  for (const n of HOOK_NAMES) {
    const f = path.join(dir, n);
    const tmp = `${f}.${process.pid}`;
    fs.writeFileSync(tmp, COMMIT_HOOK, { mode: 0o755 });
    fs.chmodSync(tmp, 0o755); // (whatever the umask)
    fs.renameSync(tmp, f);
  }
}

// commitHookEnv is env with core.hooksPath = dir given as a command-line setting
// (GIT_CONFIG_COUNT/KEY/VALUE, after any already there), for the agent's processes. A consult
// agent's is left as it is: its git refuses a hooks path (bin/git), and it never commits.
export function commitHookEnv(env: NodeJS.ProcessEnv, dir = hooksDir()): NodeJS.ProcessEnv {
  if (env.SB_GUEST || !fs.existsSync(path.join(dir, "prepare-commit-msg"))) return env;
  const out = { ...env };
  const n = /^\d{1,9}$/.test(out.GIT_CONFIG_COUNT ?? "") ? Number(out.GIT_CONFIG_COUNT) : 0;
  for (let i = 0; i < n; i++) if (out[`GIT_CONFIG_KEY_${i}`] === "core.hooksPath" && out[`GIT_CONFIG_VALUE_${i}`] === dir) return out;
  out[`GIT_CONFIG_KEY_${n}`] = "core.hooksPath";
  out[`GIT_CONFIG_VALUE_${n}`] = dir;
  out.GIT_CONFIG_COUNT = String(n + 1);
  return out;
}

// Adds (or repairs) the read-only `upstream` remote and fetches it, including which branch
// is the default (upstream/HEAD), so existing workspaces get it too.
// (the remote and its HEAD once per repository per runner: a fetch is all a turn needs)
const upstreamSet = new Set<string>();
async function ensureUpstreamRemote(r: { name: string; upstream?: boolean }, dir: string, timeout?: number) {
  if (!r.upstream) return;
  const first = !upstreamSet.has(r.name);
  if (first) {
    const url = `${UPSTREAMS}/${r.name}.git`;
    try {
      await git(["remote", "set-url", "upstream", url], dir);
    } catch {
      await git(["remote", "add", "upstream", url], dir);
    }
  }
  await git(["fetch", "-q", "--prune", "upstream"], dir, timeout);
  if (first) {
    try {
      await git(["remote", "set-head", "upstream", "-a"], dir);
    } catch {}
    upstreamSet.add(r.name);
  }
}

// Bring the read-only upstream copy up to date in each workspace (fast, local).
export async function fetchUpstream(): Promise<void> {
  await eachRepo(async (r) => {
    const dir = path.join(WORK, r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) return;
    try {
      await ensureUpstreamRemote(r, dir);
    } catch {}
  });
}

// eachRepo runs fn for every repository, at most four at once (a container's memory is
// limited, and each clone or fetch unpacks objects).
async function eachRepo(fn: (r: (typeof REPOS)[number]) => Promise<void>): Promise<void> {
  let next = 0;
  const worker = async () => {
    while (next < REPOS.length) await fn(REPOS[next++]);
  };
  await Promise.all(Array.from({ length: Math.min(4, REPOS.length) }, worker));
}

// The chat's repositories, where they're checked out (the work tree's fingerprint: tree.ts).
export function repoDirs(): { name: string; dir: string }[] {
  return REPOS.map((r) => ({ name: r.name, dir: path.join(WORK, r.name) }));
}

// The repositories with changes not yet committed: changed files, and new ones git doesn't
// ignore.
export async function uncommitted(): Promise<string[]> {
  const dirty: string[] = [];
  for (const r of REPOS) {
    const dir = path.join(WORK, r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    try {
      if ((await git(["status", "--porcelain"], dir)) !== "") dirty.push(r.name);
    } catch {
      dirty.push(`${r.name} (git status failed)`); // (can't tell: not clean)
    }
  }
  return dirty;
}

// BranchFiles: what the chat's branch changed.
export type BranchFiles = {
  files: Record<string, string>; // "repo/path" → an id of its change ("" deleted)
  unread: string[]; // the repositories git couldn't tell of: their files may be missing
};

// The files the chat's branch changed, against where it started (its base, or the default
// branch), and with uncommitted those not committed yet: a report's proof check and the
// project's stages read them. What publishBranches would push, whatever is checked out.
export async function branchFiles(withUncommitted: boolean): Promise<BranchFiles> {
  const files: Record<string, string> = {};
  const unread: string[] = [];
  let repos = 0;
  for (const r of REPOS) {
    const dir = path.join(WORK, r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    repos++;
    try {
      const { tip, sure } = await ownTip(dir);
      const base = await baseOf(r, dir);
      if (!sure || !base || (r.base && base !== r.base && base !== `origin/${r.base}`)) unread.push(r.name);
      const from = await git(["merge-base", base || "HEAD", tip], dir);
      const found = await changesFrom(from, [tip], dir);
      if (withUncommitted) await addUncommitted(found, from, dir);
      for (const [name, id] of found) files[`${r.name}/${name}`] = id;
    } catch {
      if (!unread.includes(r.name)) unread.push(r.name);
    }
  }
  if (!repos) unread.push(WORK); // (nothing git could say anything of)
  return { files, unread };
}

// branchList is branchFiles as the server takes it. branch_left: work not committed isn't in it;
// branch_committed: it is, and this is the list without it.
export async function branchList(withUncommitted: boolean) {
  const { files, unread } = await branchFiles(withUncommitted);
  const left = (await uncommitted()).length > 0;
  const committed = withUncommitted && left ? await branchFiles(false) : null;
  return { branch_files: files, branch_unread: unread, branch_left: !withUncommitted && left, branch_committed: committed && !committed.unread.length ? committed.files : undefined };
}

// Tells the server what the branch holds as a turn ends, for the project's stages: a turn that
// only answered a question may call none of the tools that carry it. Best effort: the next one does.
export async function tellBranch(): Promise<void> {
  try {
    await tell("/branch", await branchList(false), 10_000);
  } catch {}
}

// The commit publishBranches would leave the chat's branch at: its own branch, or a detached
// HEAD with commits past it. Not sure: it has no branch, or HEAD went another way.
async function ownTip(dir: string): Promise<{ tip: string; sure: boolean }> {
  const mine = `refs/heads/${BRANCH}`;
  if (!BRANCH || !(await verify(mine, dir))) return { tip: "HEAD", sure: false };
  const ok = (args: string[]) => git(args, dir).then(() => true, () => false);
  if ((await ok(["symbolic-ref", "-q", "HEAD"])) || (await ok(["merge-base", "--is-ancestor", "HEAD", mine]))) return { tip: mine, sure: true };
  return { tip: "HEAD", sure: await ok(["merge-base", "--is-ancestor", mine, "HEAD"]) };
}

const DIFF = ["--no-optional-locks", "--literal-pathspecs", "diff", "-z", "--no-abbrev", "--no-renames", "--no-color", "--no-ext-diff", "--no-textconv", "--full-index", "--submodule=short"];
const DIFF_MAX = 64 << 20;

// The files that differ from a commit, in another (to) or in the work tree (to empty), each with
// an id. A changed file's names its change, as git patch-id does (without line numbers): merging
// the base in, where it changed other parts of the file, leaves it as it was.
async function changesFrom(from: string, to: string[], dir: string, names: string[] = []): Promise<Map<string, string>> {
  const out = new Map<string, string>();
  const only = names.length ? ["--", ...names] : ["--"];
  const text = (s: string) => Buffer.from(s, "latin1").toString();
  const added: string[] = [];
  const raw = (await gitRaw([...DIFF, "--raw", "--diff-filter=ADT", from, ...to, ...only], dir, undefined, DIFF_MAX)).split("\0");
  for (let i = 0; i + 1 < raw.length; i += 2) {
    if (raw[i].endsWith(" D")) out.set(raw[i + 1], "");
    else if (to.length) out.set(raw[i + 1], `${raw[i].split(" ")[1]} ${raw[i].split(" ")[3]}`);
    else added.push(raw[i + 1]);
  }
  for (const [n, id] of await contentIds(added, dir)) out.set(n, id);
  // (latin1: every byte counts, in a file that isn't UTF-8 too)
  const both = await gitRaw([...DIFF, "--patch-with-raw", "-U3", "--diff-filter=M", from, ...to, ...only], dir, undefined, DIFF_MAX, "latin1");
  const changed: string[] = [];
  const ids: string[] = []; // (of the new content; zeros in the work tree)
  let at = 0;
  while (both[at] === ":") {
    const name = both.indexOf("\0", at) + 1;
    const end = both.indexOf("\0", name);
    changed.push(text(both.slice(name, end)));
    ids.push(both.slice(at, name).split(" ")[3]);
    at = end + 1;
  }
  const patches = changed.length ? both.slice(both.indexOf("diff --git ", at)).split("\ndiff --git ") : [];
  if (patches.length !== changed.length) throw new Error("git's list of changed files and its patches differ");
  for (const [i, n] of changed.entries()) {
    const p = patches[i];
    const hunks = p.indexOf("\n@@ ");
    const head = (hunks < 0 ? p : p.slice(0, hunks)).split("\n").filter((l) => /^(old|new) mode /.test(l));
    // (no hunks: binary, or its mode alone)
    const body = hunks < 0 ? [to.length ? ids[i] : (await contentIds([n], dir))[0][1].split(" ")[1]] : p.slice(hunks + 1).replace(/\n$/, "").split("\n").map((l) => (l.startsWith("@@ ") ? "@@" : l));
    out.set(n, createHash("sha1").update([...head, ...body].join("\n"), "latin1").digest("hex"));
  }
  return out;
}

// Puts what isn't committed over what is, each file with the id it has once committed as it is.
async function addUncommitted(files: Map<string, string>, from: string, dir: string): Promise<void> {
  // (untrimmed: the first line can start with a space)
  const status = (await gitRaw(["status", "--porcelain", "-z", "--untracked-files=all", "--no-renames"], dir)).split("\0").filter((l) => l.length > 3);
  const names = status.map((l) => l.slice(3));
  if (names.some((n) => n.includes("\ufffd"))) throw new Error("a file name git can't be asked about (not UTF-8)");
  for (const n of names) files.delete(n);
  for (let i = 0; i < names.length; i += 200) for (const [n, id] of await changesFrom(from, [], dir, names.slice(i, i + 200))) files.set(n, id);
  const untracked = status.filter((l) => l.startsWith("??")).map((l) => l.slice(3));
  for (const [n, id] of await contentIds(untracked, dir)) files.set(n, id);
}

// Files of the work tree with their mode and their content's git id, as git has them once added.
async function contentIds(names: string[], dir: string): Promise<[string, string][]> {
  const ids: [string, string][] = [];
  const regular: string[] = [];
  const modes = new Map<string, string>();
  for (const n of names) {
    const st = fs.lstatSync(path.join(dir, n), { throwIfNoEntry: false });
    const mode = st?.isSymbolicLink() ? "120000" : st?.isDirectory() ? "160000" : st && st.mode & 0o100 ? "100755" : "100644";
    modes.set(n, mode);
    if (st?.isFile()) regular.push(n);
    else if (!st) ids.push([n, ""]);
    else if (st.isDirectory()) ids.push([n, `${mode} ${await git(["rev-parse", "HEAD"], path.join(dir, n)).catch(() => "")}`]); // (a repository in it)
    else ids.push([n, `${mode} ${st.isSymbolicLink() ? blobId(fs.readlinkSync(path.join(dir, n))) : ""}`]);
  }
  for (let i = 0; i < regular.length; i += 200) {
    const some = regular.slice(i, i + 200);
    const out = (await git(["hash-object", "--", ...some], dir)).split("\n");
    some.forEach((n, j) => ids.push([n, `${modes.get(n)} ${out[j]}`]));
  }
  return ids;
}

const blobId = (s: string) => createHash("sha1").update(`blob ${Buffer.byteLength(s)}\0${s}`).digest("hex");

// Where the chat's branch started (its base, or the default branch); "" when none is found.
async function baseOf(r: (typeof REPOS)[number], dir: string): Promise<string> {
  const bases = [r.base?.startsWith("upstream/") ? r.base : "", r.base ? `origin/${r.base}` : "", "upstream/HEAD", "origin/sb/main", "origin/HEAD"];
  for (const base of bases) if (base && (await verify(base, dir))) return base;
  return "";
}

// The repositories in which the chat's branch has commits of its own: a pull request's tools
// take the one, when the agent names no repository (the server decides).
export async function branchRepos(): Promise<string[]> {
  const out: string[] = [];
  for (const r of REPOS) {
    const dir = path.join(WORK, r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    const base = await baseOf(r, dir);
    try {
      if (base && Number(await git(["rev-list", "--count", `${base}..HEAD`], dir)) > 0) out.push(r.name);
    } catch {}
  }
  return out;
}

// What the advisor sees of the workspace (switchboard_advise): per repository with changes,
// git status, the diff's summary and the diff itself, cut to a budget so one large change
// doesn't crowd out the rest. Read here: the control plane can't see inside the container.
export async function workspaceChanges(budget = 14_000): Promise<string> {
  const parts: string[] = [];
  for (const r of REPOS) {
    const dir = path.join(WORK, r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    try {
      // (--no-optional-locks: sent in the background for the loop guard, while the agent may run git itself)
      const status = await git(["--no-optional-locks", "status", "--short", "--untracked-files=all"], dir);
      if (status === "") continue;
      const stat = await git(["diff", "HEAD", "--stat"], dir).catch(() => "");
      const diff = await git(["diff", "HEAD", "--no-color", "--no-ext-diff"], dir).catch(() => "");
      parts.push(`### ${r.name}\n\n$ git status --short\n${status}\n\n$ git diff HEAD --stat\n${stat}\n\n$ git diff HEAD\n${diff}${newFiles(dir, status)}`);
    } catch (e: any) {
      parts.push(`### ${r.name}\n\n(git failed: ${e?.message ?? e})`);
    }
  }
  if (!parts.length) return "No uncommitted changes in the repositories.";
  const each = Math.max(2_000, Math.floor(budget / parts.length));
  return parts.map((p) => (p.length > each ? p.slice(0, each) + `\n…(${p.length - each} more characters)` : p)).join("\n\n");
}

// New (untracked) files aren't in git's diff, yet they are often the whole change: the first
// few small text ones, as they are.
function newFiles(dir: string, status: string): string {
  let out = "";
  let shown = 0;
  for (const line of status.split("\n")) {
    if (!line.startsWith("?? ") || shown >= 6) continue;
    const rel = line.slice(3).replace(/^"(.*)"$/, "$1");
    try {
      const file = fs.realpathSync(path.join(dir, rel));
      if (!file.startsWith(dir + "/")) continue; // (a link out of the repository)
      const st = fs.statSync(file);
      if (!st.isFile() || st.size > 6_000) continue;
      const text = fs.readFileSync(file, "utf8");
      if (text.includes("\u0000")) continue; // binary
      out += `\n\n$ cat ${rel}  (new file)\n${text}`;
      shown++;
    } catch {
      continue;
    }
  }
  return out;
}

// offBranch: a named branch other than the chat's own that's checked out in dir (null on its
// own branch, or a detached HEAD), and whether it holds commits this chat made (its
// Switchboard-Chat trailer: COMMIT_HOOK; or, made before it, its committer address) that the
// chat's branch doesn't (ahead). Publishing would
// put them on the chat's branch, and in its pull request. A checkout only to read (another
// branch, a request checked out to review) has none of its own.
export async function offBranch(dir: string): Promise<{ branch: string; ahead: boolean } | null> {
  let cur = "";
  try {
    cur = await git(["symbolic-ref", "-q", "--short", "HEAD"], dir);
  } catch {
    return null; // detached
  }
  if (!cur || !BRANCH || cur === BRANCH) return null;
  const range = (await verify(BRANCH, dir)) ? [`${BRANCH}..HEAD`] : ["HEAD"];
  const thread = process.env.SB_THREAD ?? "";
  let ahead = false;
  if (/^[A-Za-z0-9_-]+$/.test(thread)) {
    // (two lookups: git ands --grep with --committer. The trailer, since the chat's commits may
    // share their author with every other chat's, the GitHub App's bot; the committer address,
    // for commits made before the trailer)
    for (const mine of [[`--grep=^Switchboard-Chat: ${thread}$`], [`--committer=<${thread}@switchboard.local>`, "--fixed-strings"]]) {
      if ((await git(["rev-list", "-n", "1", ...mine, ...range], dir)) !== "") {
        ahead = true;
        break;
      }
    }
  }
  return { branch: cur, ahead };
}

// Push the chat's committed work to its branch on the mirror, so other chats and helpers
// can fetch it. Uncommitted changes stay private to the chat. Never forced: a published
// branch only moves forward (a rewrite, or a stale copy of the chat, would lose commits
// others may have built on). Returns what couldn't be published, and why.
export async function publishBranches(): Promise<string[]> {
  const problems: string[] = [];
  const tips: Record<string, string> = {};
  for (const r of REPOS) {
    const dir = path.join(WORK, r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    try {
      await git(["rev-parse", "-q", "--verify", "HEAD"], dir);
    } catch {
      continue; // nothing committed yet
    }
    const other = await offBranch(dir);
    if (other && !other.ahead) continue; // (checked out to read: nothing of the chat's to publish there)
    if (other) {
      problems.push(
        `${r.name}: you're on branch ${other.branch}, which has commits your own branch ${BRANCH} doesn't. Switchboard publishes only ${BRANCH}: one pull request per repository. ` +
          `Commits that belong to your task go on ${BRANCH} (git checkout ${BRANCH} && git merge ${other.branch}); work that needs a pull request of its own goes to another agent ` +
          `(an agent asks the one that started it, with switchboard_send_message)`,
      );
      continue;
    }
    try {
      await git(["push", "-q", "origin", `HEAD:refs/heads/${BRANCH}`], dir);
      tips[r.name] = await git(["rev-parse", "HEAD"], dir);
    } catch (e: any) {
      problems.push(
        /rejected|non-fast-forward|fetch first/.test(e.message)
          ? `${r.name}: origin/${BRANCH} has commits your branch doesn't (rewritten history?). Merge them (git fetch origin && git merge origin/${BRANCH}) rather than rewriting published commits`
          : `${r.name}: ${e.message}`,
      );
    }
  }
  if (Object.keys(tips).length) {
    // Switchboard keeps what was published, and puts it back if another chat rewrites it
    await tell("/published", { tips });
  }
  return problems;
}

async function tell(path: string, body: unknown, timeoutMs?: number): Promise<void> {
  for (let i = 0; i < 3; i++) {
    // (a machine's control plane away a moment: 502; again shortly)
    if (i) await new Promise((res) => setTimeout(res, PUBLISHED_RETRY_MS));
    const r = await ctl("POST", path, body, timeoutMs ? AbortSignal.timeout(timeoutMs) : undefined).catch(() => null);
    if (r && r.status < 500) return;
  }
}
