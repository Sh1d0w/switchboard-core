// Workspace git runs here, inside the container: mirrors and workspaces are
// agent-writable, so the host never runs git in them.
import { execFile } from "node:child_process";
import fs from "node:fs";
import path from "node:path";
import { ctl } from "./ctl.ts";

const BRANCH = process.env.SB_BRANCH ?? "";
const REPOS: { name: string; base?: string; upstream?: boolean }[] = JSON.parse(process.env.SB_REPOS || "[]");

function git(args: string[], cwd = "/work"): Promise<string> {
  return new Promise((resolve, reject) =>
    execFile("git", args, { cwd, timeout: 120_000, maxBuffer: 4 << 20 }, (err, stdout, stderr) =>
      err ? reject(new Error(`git ${args.join(" ")}: ${String(stderr || err.message).trim()}`)) : resolve(stdout.trim()),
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

// Clone missing repos from the project mirrors and put each on the chat's branch. Repos with
// a real remote also get it as the read-only `upstream` remote. A chat whose branch is already
// published (reopened after its workspace was freed) continues from it; a new helper starts
// from its parent's latest published branch, everyone else from upstream's default branch.
// The repositories are prepared at the same time, at most four at once (each a local copy of
// the server's mirror).
export async function prepareWorkspace(): Promise<string[]> {
  const problems: string[] = [];
  const started = Date.now();
  await eachRepo(async (r) => {
    const dir = path.join("/work", r.name);
    const t0 = Date.now();
    try {
      if (!fs.existsSync(path.join(dir, ".git"))) {
        await git(["clone", "-q", "--", `/sb/repos/${r.name}.git`, dir]);
        upstreamSet.delete(r.name); // (a new clone has no upstream remote yet)
        await ensureUpstreamRemote(r, dir);
        let start = "HEAD";
        if (BRANCH && (await verify(`origin/${BRANCH}`, dir))) start = `origin/${BRANCH}`;
        else if (r.base?.startsWith("upstream/") && (await verify(r.base, dir))) start = r.base; // (a pull-request helper's: the pinned branch)
        else if (r.base && (await verify(`origin/${r.base}`, dir))) start = `origin/${r.base}`;
        else if (r.upstream && (await verify("upstream/HEAD", dir))) start = "upstream/HEAD";
        await git(["checkout", "-q", "-B", BRANCH, start], dir);
        await git(["config", "user.name", `Switchboard agent ${process.env.SB_THREAD}`], dir);
        await git(["config", "user.email", `${process.env.SB_THREAD}@switchboard.local`], dir);
        console.error(`runner: ${r.name} checked out in ${Date.now() - t0} ms`);
      }
    } catch (e: any) {
      problems.push(`${r.name}: ${e.message}`);
    }
  });
  problems.sort(); // (by name: the same order whichever repository finished first)
  if (REPOS.length) console.error(`runner: workspace ready in ${Date.now() - started} ms (${REPOS.length} repositories)`);
  return problems;
}

// Adds (or repairs) the read-only `upstream` remote and fetches it, including which branch
// is the default (upstream/HEAD), so existing workspaces get it too.
// (the remote and its HEAD once per repository per runner: a fetch is all a turn needs)
const upstreamSet = new Set<string>();
async function ensureUpstreamRemote(r: { name: string; upstream?: boolean }, dir: string) {
  if (!r.upstream) return;
  const first = !upstreamSet.has(r.name);
  if (first) {
    const url = `/sb/upstream/${r.name}.git`;
    try {
      await git(["remote", "set-url", "upstream", url], dir);
    } catch {
      await git(["remote", "add", "upstream", url], dir);
    }
  }
  await git(["fetch", "-q", "--prune", "upstream"], dir);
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
    const dir = path.join("/work", r.name);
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
  return REPOS.map((r) => ({ name: r.name, dir: path.join("/work", r.name) }));
}

// The repositories with changes not yet committed: changed files, and new ones git doesn't
// ignore.
export async function uncommitted(): Promise<string[]> {
  const dirty: string[] = [];
  for (const r of REPOS) {
    const dir = path.join("/work", r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    try {
      if ((await git(["status", "--porcelain"], dir)) !== "") dirty.push(r.name);
    } catch {
      dirty.push(`${r.name} (git status failed)`); // (can't tell: not clean)
    }
  }
  return dirty;
}

// The files changed and not committed, as "repo/path" (a report left uncommitted on purpose:
// the proof check reads them with the branch's).
export async function uncommittedFiles(): Promise<string[]> {
  const out: string[] = [];
  for (const r of REPOS) {
    const dir = path.join("/work", r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    try {
      const status = await git(["status", "--porcelain", "--untracked-files=all", "--no-renames"], dir);
      for (const line of status.split("\n")) if (line.length > 3) out.push(`${r.name}/${line.slice(3).replace(/^"(.*)"$/, "$1")}`);
    } catch {}
  }
  return out;
}

// The files the chat's branch changed, as "repo/path", against where it started (its base,
// or the default branch): the report's proof check reads them (a UI change is shown on
// screen). A repository whose base can't be found is left out.
export async function changedFiles(): Promise<string[]> {
  const out: string[] = [];
  for (const r of REPOS) {
    const dir = path.join("/work", r.name);
    if (!fs.existsSync(path.join(dir, ".git"))) continue;
    const base = await baseOf(r, dir);
    if (!base) continue;
    try {
      const names = await git(["diff", "--name-only", "--no-renames", `${base}...HEAD`], dir);
      for (const n of names.split("\n")) if (n) out.push(`${r.name}/${n}`);
    } catch {}
  }
  return out;
}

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
    const dir = path.join("/work", r.name);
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
    const dir = path.join("/work", r.name);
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
// own branch, or a detached HEAD), and whether it holds commits this chat made (its committer
// address, set in prepareWorkspace) that the chat's branch doesn't (ahead). Publishing would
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
  const mine = `--committer=${process.env.SB_THREAD}@switchboard.local`;
  const range = (await verify(BRANCH, dir)) ? [`${BRANCH}..HEAD`] : ["HEAD"];
  const ahead = (await git(["rev-list", "--count", mine, ...range], dir)) !== "0";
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
    const dir = path.join("/work", r.name);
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
    for (let i = 0; i < 3; i++) {
      // (a machine's control plane away a moment: 502; again shortly)
      const r = await ctl("POST", "/published", { tips }).catch(() => null);
      if (r && r.status < 500) break;
      await new Promise((res) => setTimeout(res, 2000));
    }
  }
  return problems;
}
