// Switchboard MCP server (stdio), started by the agent harness for each session.
// Tool definitions and execution live in the server (swbctl serve); this only bridges them,
// plus reads files for `attach` (the server cannot see inside the container).
import crypto from "node:crypto";
import fs from "node:fs";
import os from "node:os";
import path from "node:path";
import readline from "node:readline";
import { ctl, ctlPutFile, saveFiles } from "./ctl.ts";
import { branchList, branchRepos, publishBranches, uncommitted, workspaceChanges } from "./git.ts";
import { flushRunner } from "./outbox.ts";
import { STARTS, Starts } from "./starts.ts";
import { unswallow } from "./toolargs.ts";
import { ToolSync, toolsSock } from "./toolsync.ts";
import { GUEST } from "./ctl.ts";

// A consult agent's (runner/main.ts): what its tools start (a recording, a browser, a video)
// gets the chat's usual environment; this process keeps where its runner's flush is.
const FLUSH = process.env.SB_RUNNER_FLUSH;
const TOOLS_SOCK = toolsSock();
if (process.env.SB_GUEST) for (const k of ["XDG_DATA_HOME", "XDG_STATE_HOME", "OPENCODE_CONFIG_DIR", "SB_RUNNER_FLUSH", "SB_RUNNER_TOOLS"]) delete process.env[k];

// Tools on the chat's own work in a repository (pull requests, pushes): see branch_repos below.
const REPO_TOOLS = new Set([
  "push_branch", "open_pull_request", "update_pull_request", "upload_media", "set_pull_request_state",
  "read_pull_request", "list_pull_requests", "comment_pull_request", "merge_pull_request",
]);

const READS_CALLS = new Set(["report", "advise", "request_consult", "open_pull_request", "push_branch"]);

const starts = new Starts();
const waiting = new Map<unknown, AbortController>(); // (the waits not answered yet, by their call)

const send = (msg: unknown) => process.stdout.write(JSON.stringify(msg) + "\n");
const reply = (id: unknown, result: unknown) => send({ jsonrpc: "2.0", id, result });
const fail = (id: unknown, code: number, message: string) => send({ jsonrpc: "2.0", id, error: { code, message } });

// (a tool comes with a skill: OpenCode is told when the list changes, toolsync.ts)
const toolSync = new ToolSync(
  async () => {
    const r = await ctl("GET", "/tools");
    return r.status === 200 ? (r.json ?? []) : null;
  },
  () => send({ jsonrpc: "2.0", method: "notifications/tools/list_changed" }),
);

// What the chat's branch changed, for the server's checks: the paths (changed_files), and with
// the files' ids what the project's stages go by (branchList).
async function addWorkFiles(args: any, withUncommitted: boolean): Promise<void> {
  Object.assign(args, await branchList(withUncommitted));
  args.changed_files = Object.keys(args.branch_files);
}

function attachable(p: string): string {
  // (the agent's paths say /work; tests point the workspace elsewhere with SB_WORK_DIR)
  const root = fs.realpathSync(process.env.SB_WORK_DIR || "/work");
  const asked = path.resolve("/work", p);
  const real = fs.realpathSync(asked === "/work" || asked.startsWith("/work/") ? path.join(root, asked.slice("/work".length)) : asked);
  if (real !== root && !real.startsWith(root + "/")) throw new Error("attach only works for files under /work");
  const st = fs.statSync(real);
  if (!st.isFile()) throw new Error(`${p} is not a file`);
  return real;
}

// saveArtifact writes what artifact_read hands over to a file of its own and gives its path: the
// same content is written once, and a file edited since is never overwritten (the next gets -2).
function saveArtifact(name: string, content: string): string {
  const rel = path.join(".scratch", "artifacts"), dir = path.join(process.env.SB_WORK_DIR || "/work", rel);
  const { name: base, ext } = path.parse(path.basename(name));
  fs.mkdirSync(dir, { recursive: true });
  // (written aside, then linked under its name: never half a file there)
  const tmp = path.join(dir, `.${crypto.randomUUID()}.tmp`);
  try {
    fs.writeFileSync(tmp, content, { flag: "wx" });
    for (let i = 1; ; i++) {
      const file = `${base}${i > 1 ? `-${i}` : ""}${ext}`, f = path.join(dir, file);
      try {
        fs.linkSync(tmp, f);
      } catch (e: any) {
        if (e?.code !== "EEXIST") throw e;
        if (!fs.lstatSync(f).isFile() || fs.readFileSync(f, "utf8") !== content) continue;
      }
      return path.join("/work", rel, file);
    }
  } finally {
    fs.rmSync(tmp, { force: true });
  }
}

// A tool's answer, with a picture the model sees when there is one (OpenCode hands it over).
function withImage(id: unknown, r: { text: string; isError: boolean; image?: string }) {
  const content: any[] = [{ type: "text", text: r.text }];
  if (r.image) {
    try {
      content.push({ type: "image", data: fs.readFileSync(r.image).toString("base64"), mimeType: "image/png" });
    } catch {}
  }
  return reply(id, { content, isError: r.isError });
}

async function handle(msg: any) {
  const { id, method, params } = msg;
  if (id === undefined) {
    if (method === "notifications/cancelled") waiting.get(params?.requestId)?.abort(); // (the server takes its messages back)
    return;
  }
  let mediaOut = "", mediaTmp = ""; // (upload_media: the file streamed, and a re-encoded copy's folder)
  try {
    switch (method) {
      case "initialize":
        return reply(id, {
          protocolVersion: params?.protocolVersion ?? "2025-06-18",
          capabilities: { tools: { listChanged: true } },
          serverInfo: { name: "switchboard", version: "0.1.0" },
        });
      case "ping":
        return reply(id, {});
      case "tools/list": {
        return reply(id, { tools: await toolSync.list() });
      }
      case "tools/call": {
        const name: string = params?.name;
        const args: Record<string, unknown> = { ...(params?.arguments ?? {}) };
        // Helpers start from, pushes/PRs carry, a report points to and marking done checks, our latest commits.
        const refuse = (text: string) => reply(id, { content: [{ type: "text", text: `Error: ${text}` }], isError: true });
        delete args.changed_files, delete args.branch_files, delete args.branch_unread, delete args.branch_left, delete args.branch_committed; // (only the runner fills them in: addWorkFiles)
        if (name === "wait_for") {
          // answered here, in the container (waitfor.ts); a message for the agent ends the wait
          const { waitFor } = await import("./waitfor.ts");
          const r = await waitFor(args, async () => Number((await ctl("GET", "/pending", undefined, AbortSignal.timeout(3000))).json?.n ?? 0) > 0);
          return reply(id, { content: [{ type: "text", text: r.text }], isError: r.isError });
        }
        if (name === "design_kit") {
          // answered here, in the container (designkit.ts): it reads the repository
          const { designKit } = await import("./designkit.ts");
          const r = await designKit(args).catch((e: any) => ({ text: `design_kit failed: ${e?.message ?? e}`, isError: true }));
          return reply(id, { content: [{ type: "text", text: r.text }], isError: r.isError });
        }
        if (name === "record") {
          // answered here, in the container (record.ts); a message for the agent ends the recording
          const { record } = await import("./record.ts");
          const r = await record(args, async () => Number((await ctl("GET", "/pending", undefined, AbortSignal.timeout(3000))).json?.n ?? 0) > 0);
          return withImage(id, r);
        }
        if (name === "motion") {
          // answered here, in the container (motion/tool.ts); a message for the agent ends the wait for a render (it goes on)
          const { motion } = await import("./motion/tool.ts");
          const r = await motion(args, async () => Number((await ctl("GET", "/pending", undefined, AbortSignal.timeout(3000))).json?.n ?? 0) > 0);
          return withImage(id, r);
        }
        if (name === "video") {
          // answered here, in the container (video/tool.ts); a message for the agent ends a wait for a job (it goes on)
          const { video } = await import("./video/tool.ts");
          const r = await video(args, async () => Number((await ctl("GET", "/pending", undefined, AbortSignal.timeout(3000))).json?.n ?? 0) > 0);
          return withImage(id, r);
        }
        if (name === "graphic") {
          // answered here, in the container (graphic/tool.ts)
          const { graphic } = await import("./graphic/tool.ts");
          return withImage(id, await graphic(args));
        }
        const swallowed = unswallow(name, args);
        if (swallowed.error) return refuse(swallowed.error);
        let fromFile = ""; // (the file an artifact was saved from)
        // a long page or script from a file: its text is the content (a model need not copy it
        // into the call): an artifact's content, a bootstrap script's script
        const fileField = name === "artifact_create" || name === "artifact_update" ? "content" : name === "project_bootstrap_save" ? "script" : "";
        if (fileField && typeof args.file === "string" && args.file.trim()) {
          if (fileField === "content") fromFile = args.file.trim();
          const work = process.env.SB_WORK_DIR || "/work"; // (tests point it elsewhere)
          const f = path.resolve(work, args.file.trim().replace(/^\/work(\/|$)/, ""));
          if (!f.startsWith(work + "/")) return refuse(`file must be in your workspace (under /work): ${args.file}`);
          try {
            // (a regular file under the workspace once links are resolved: a link can't lead out,
            // and a pipe would block the read)
            // (the workspace, or a repository linked into it)
            const real = fs.realpathSync(f);
            const { linkedRepos } = await import("./designkit.ts");
            const bases = [work, ...linkedRepos(work)].flatMap((d) => {
              try {
                return [fs.realpathSync(d)];
              } catch {
                return [];
              }
            });
            if (!bases.some((b) => real.startsWith(b + path.sep))) return refuse(`file must be in your workspace (under /work): ${args.file}`);
            const st = fs.statSync(real);
            if (!st.isFile()) return refuse(`${f} isn't a file`);
            if (st.size > 4 << 20) return refuse(`${f} is over 4 MB`);
            args[fileField] = fs.readFileSync(real, "utf8");
          } catch {
            return refuse(`can't read ${f}`);
          }
          delete args.file;
        }
        if (name === "report" && GUEST) {
          // a consult agent leaves its changes uncommitted, always (the chat that asked it keeps
          // them): no commit check, nothing published; the server lists what it changed
          delete args.workspace_changes, delete args.uncommitted;
          await addWorkFiles(args, true); // (a stage's verdict is about the work as it is now)
          delete args.changed_files;
        } else if (name === "report") {
          // what's merged is what's committed: work left uncommitted would be lost
          const dirty = await uncommitted();
          delete args.workspace_changes; // (only the runner fills it in)
          if (typeof args.uncommitted !== "string") delete args.uncommitted; // (a reason, in words)
          if (dirty.length && !String(args.uncommitted ?? "").trim())
            return refuse(
              `uncommitted changes in ${dirty.join(", ")}. Commit them (your branch is what gets merged), or delete or ignore files that shouldn't be kept, then report. ` +
                `If your task says not to commit, don't: call report again with uncommitted saying so, and your changes go to the agent that started you with your report.`,
            );
          // left uncommitted on purpose (a task that says not to commit): the changes go with the report
          if (dirty.length) args.workspace_changes = await workspaceChanges(12_000).catch((e: any) => `(couldn't read: ${e?.message ?? e})`);
          else delete args.uncommitted;
          await addWorkFiles(args, dirty.length > 0); // (the server checks a UI change was shown, and the project's stages)
        }
        // marking a request ready: an agent's own goes to review as committed and checked (the
        // server reads the tool calls, refuses uncommitted work and pushes the branch)
        if (name === "request_consult" && args.stage) await addWorkFiles(args, true);
        if (name === "push_branch" || name === "open_pull_request") await addWorkFiles(args, false);
        const ready = name === "set_pull_request_state" && String(args.state ?? "").trim() === "ready"; // (as the server reads it)
        if (name === "set_pull_request_state") delete args.uncommitted_files; // (only the runner fills it in)
        if (ready) {
          await addWorkFiles(args, false);
          args.uncommitted_files = await uncommitted().catch(() => []);
        }
        if (!GUEST && (ready || ["spawn_agent", "push_branch", "open_pull_request", "report", "mark_done"].includes(name))) {
          const problems = await publishBranches();
          // (a helper started now just doesn't see the unpublished commits)
          if (problems.length && name !== "spawn_agent") return refuse(`your branch couldn't be published: ${problems.join("; ")}`);
        }
        // no repository named: the server takes the one the branch has commits in (prRepoTools)
        if (REPO_TOOLS.has(name) && !String(args.repo ?? "").trim()) args.branch_repos = await branchRepos().catch(() => []);
        if (name === "advise") args.workspace = await workspaceChanges().catch((e) => `(couldn't read: ${e?.message ?? e})`);
        if (name === "upload_media") {
          delete args.sha, delete args.data_b64, delete args.upload_name; // (only the runner fills them in)
          try {
            const real = attachable(String(args.path ?? ""));
            const { mediaKind, shrinkVideo, playable, MAX_MEDIA } = await import("./prmedia.ts");
            const kind = mediaKind(real);
            if (!kind) return refuse("only png, jpg, gif and webp images and mp4, mov and webm videos can be uploaded");
            const size = fs.statSync(real).size;
            if (kind === "image" && size > MAX_MEDIA) return refuse("image too large (max 10 MB): make it smaller (a smaller window, or crop it)");
            // looked at before it goes, as attach does (record.ts): both count as proof
            const { beforeAttach } = await import("./record.ts");
            const reencode = kind === "video" && (size > MAX_MEDIA || !playable(real));
            const look = await beforeAttach(real, undefined, reencode);
            if (look) return withImage(id, { ...look, text: look.text.replace(/\battach\b/g, "upload_media") }); // (record.ts words it for attach)
            mediaOut = real;
            // over the cap, or in a codec browsers don't play (HEVC, ProRes…): an H.264 MP4 under it
            if (reencode) {
              mediaTmp = fs.mkdtempSync(path.join(os.tmpdir(), "sb-media-"));
              mediaOut = await shrinkVideo(real, mediaTmp);
            }
            args.upload_name = path.basename(mediaOut);
            args.sha = (await ctlPutFile(mediaOut, path.basename(mediaOut))).sha; // (streamed: PUT /blob)
            args.path = path.resolve("/work", String(args.path ?? ""));
          } catch (e: any) {
            return refuse(e.message);
          }
        }
        if (name === "attach") {
          delete args.preview_b64, delete args.preview_pages, delete args.sha, delete args.data_b64, delete args.poster_sha; // (only the runner fills them in)
          try {
            const real = attachable(String(args.path ?? ""));
            // a picture or video is looked at before it's sent, and a broken one isn't sent
            // (record.ts); a document the same, as a sheet of its pages (document.ts)
            const { beforeAttach } = await import("./record.ts");
            const look = (await beforeAttach(real)) ?? (await (await import("./document.ts")).beforeAttachDocument(real));
            if (look) return withImage(id, look);
            args.sha = (await ctlPutFile(real, path.basename(real))).sha; // (streamed: PUT /blob, any size the server takes)
            // where it is (absolute, the name as the agent gave it): the user's comments on a
            // document's pages name it for the agent's sbdoc
            args.path = path.resolve("/work", String(args.path ?? ""));
            // a document's pages, as the look drew them (the apps show them: core/previews.go)
            const pv = (await import("./document.ts")).previewFor(real);
            if (pv?.pdf) args.preview_b64 = fs.readFileSync(pv.pdf).toString("base64");
            if (pv) args.preview_pages = pv.pages;
            // a video's poster: the apps show it in the player before it plays (never fatal)
            if (/\.(mp4|webm|mov|mkv)$/i.test(real)) {
              const tmp = path.join(process.env.SB_WORK_DIR || "/work", ".scratch", "recordings", ".look", path.basename(real) + ".poster.jpg");
              try {
                const { posterFor } = await import("./record.ts");
                const jpg = posterFor(real, tmp);
                if (jpg) args.poster_sha = (await ctlPutFile(jpg, path.basename(real).replace(/\.[^.]+$/, "") + "-poster.jpg")).sha;
              } catch {}
              fs.rmSync(tmp, { force: true }); // (the server has it: nothing of it stays in the workspace)
            }
          } catch (e: any) {
            return reply(id, { content: [{ type: "text", text: `Error: ${e.message}` }], isError: true });
          }
        }
        // the server reads the agent's tool calls for these (report: its run line and check;
        // advise: the work so far): the runner sends the latest first (outbox.ts)
        if (ready || READS_CALLS.has(name)) await flushRunner(FLUSH || undefined);
        const post = (a: Record<string, unknown>, signal?: AbortSignal) => ctl("POST", "/tool", { name, args: a }, signal);
        let r;
        if (name === "wait_for_messages") {
          const w = new AbortController();
          waiting.set(id, w);
          r = await starts.wait(args, (a) => post(a, w.signal), w.signal).finally(() => waiting.delete(id));
        } else r = await post(args);
        // a chat holds a few files no call has named yet, the oldest going past that: a file that
        // went is streamed again, once
        if ((name === "attach" || name === "upload_media") && args.sha && r.status === 200 && r.json?.is_error && /send it again/i.test(String(r.json?.text ?? ""))) {
          try {
            const f = name === "upload_media" ? mediaOut : attachable(String(args.path));
            args.sha = (await ctlPutFile(f, path.basename(f))).sha;
            r = await ctl("POST", "/tool", { name, args });
          } catch (e: any) {
            return reply(id, { content: [{ type: "text", text: `Error: ${e.message}` }], isError: true });
          }
        }
        let text = r.status === 200 ? String(r.json?.text ?? "") : `Error: HTTP ${r.status}`;
        // the project's bootstrap script as a file to edit (the image's copy, /sb/bootstrap.sh, is
        // root's): a change is proposed with project_bootstrap_save's file, not copied by hand
        if (name === "project_bootstrap" && r.status === 200 && typeof r.json?.bootstrap === "string" && r.json.bootstrap.trim()) {
          const work = process.env.SB_WORK_DIR || "/work";
          try {
            fs.mkdirSync(path.join(work, ".scratch"), { recursive: true });
            const f = path.join(work, ".scratch", "bootstrap.sh");
            fs.rmSync(f, { force: true }); // (a link left there is replaced, never followed)
            fs.writeFileSync(f, r.json.bootstrap, { flag: "wx" });
            text += `\nThe script above is also in /work/.scratch/bootstrap.sh, exactly as saved. To change it, edit that file and propose it with project_bootstrap_save(file: "/work/.scratch/bootstrap.sh", reason): don't copy it into the call.`;
          } catch {}
        }
        // artifact_read with save: the server's own text says no file was written (what an older
        // runner passes on), so only a file that is there changes it
        const save = name === "artifact_read" && r.status === 200 && !r.json?.is_error ? r.json?.save : null;
        if (typeof save?.content === "string" && typeof save.name === "string") {
          try {
            const f = saveArtifact(save.name, save.content);
            text = `${save.head}saved to a file: ${f} (${(Buffer.byteLength(save.content) / 1024).toFixed(1)} KB)\n\n${save.note}`;
          } catch (e: any) {
            return refuse(`nothing was saved: couldn't write the file (${e?.message ?? e})`);
          }
        }
        if (r.status === 200) text += await saveFiles(r.json?.files); // files in messages it hands over
        const ok = r.status === 200 && !r.json?.is_error;
        // (the tools a skill brings, or a /name the wait handed over, are there from the agent's next step)
        if (ok && (name === "skill" || name === "wait_for_messages")) await toolSync.sync();
        // two copies now: agents edited the file (a PLAN.md) and the artifact the user reads went stale
        if (ok && fromFile) text += ` The user sees the artifact, not ${fromFile}: a later change reaches them only through artifact_update on this artifact.`;
        if (ok) text += swallowed.note ?? "";
        return reply(id, { content: [{ type: "text", text }], isError: !ok });
      }
      default:
        return fail(id, -32601, `method not found: ${method}`);
    }
  } catch (e: any) {
    return fail(id, -32603, e?.message ?? String(e));
  } finally {
    if (mediaTmp) fs.rmSync(mediaTmp, { recursive: true, force: true });
  }
}

toolSync.serve(TOOLS_SOCK);

const rl = readline.createInterface({ input: process.stdin });
rl.on("line", (line) => {
  if (!line.trim()) return;
  let msg: any;
  try {
    msg = JSON.parse(line);
  } catch {
    return;
  }
  const call = handle(msg);
  if (msg?.method === "tools/call" && STARTS.has(msg.params?.name)) starts.track(call);
});
rl.on("close", () => process.exit(0));
