// sb-runner: runs inside each chat container. It hosts one agent harness (OpenCode over
// ACP), turns its updates into Switchboard events, and takes work from the server (swbctl serve)
// over the chat's control socket. The container has no network; the runner exposes the
// gateway and egress sockets on 127.0.0.1 so ordinary tools can use them.
import { spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import net from "node:net";
import path from "node:path";
import readline from "node:readline";
import { ctl, GUEST, saveFiles, sleep, SOCK_DIR, type PromptFile } from "./ctl.ts";
import { agentPath, cleanStale, guestCommand } from "./guests.ts";
import { commitHookEnv, fetchUpstream, prepareWorkspace, publishBranches, repoDirs, tellBranch, type RepoFailure } from "./git.ts";
import { checkConfigMounts } from "./mounts.ts";
import { holdAfterTurn } from "./held.ts";
import { containerNote, counters, ExitWatch, type Counters } from "./lost.ts";
import { recordOutput, shellResult } from "./toolcall.ts";
import { turnEnd } from "./turnend.ts";
import { mayTouchFiles, WorkTree } from "./tree.ts";
import { flushSock, Outbox } from "./outbox.ts";
import { syncTools, toolsSock } from "./toolsync.ts";
import { forwardDockerPorts } from "./dockerports.ts";
import { relayADB } from "./adbrelay.ts";
import { relayCDP } from "./cdprelay.ts";
import { relayWeb } from "./webrelay.ts";
import { listenTCP, portsSock, servePorts } from "./listeners.ts";
import { ensureScratch } from "./scratch.ts";

// (first: this runner's sockets, the work tree's temp dirs and the MCP env below resolve TMPDIR
// as they're built, and the start hook and the agent write under it)
ensureScratch();

// ---------- local forwarders ----------

function forward(port: number, sock: string) {
  const srv = net.createServer((c) => {
    const u = net.connect(sock);
    c.pipe(u);
    u.pipe(c);
    u.on("error", () => c.destroy());
    c.on("error", () => u.destroy());
  });
  listenTCP(srv, "switchboard", port, "127.0.0.1").catch((e) => process.stderr.write(`127.0.0.1:${port}: ${e?.code ?? e}\n`));
}
// A consult agent's runner (GUEST: guests.ts) uses its host's: its gateway is the host's, under
// /consult/<id> (its config's baseURL), and its network is the chat's. The host runner keeps the
// container's register of Switchboard's ports, which the chat's browser is refused (listeners.ts).
if (!GUEST) {
  servePorts();
  forward(4000, `${SOCK_DIR}/gw.sock`); // LLM gateway
  forward(3128, `${SOCK_DIR}/egress.sock`); // HTTP(S) proxy enforcing the network policy
  cleanStale(); // (consult agents' files left by a container that died under them)
}

// ---------- event batching ----------

// (outbox.ts: in order; a tool call waits for the work tree's fingerprint; the MCP server has
// it flushed before a report)
const outbox = new Outbox(async (batch) => {
  const r = await ctl("POST", "/events", batch);
  // (a machine's control plane away: 502 while it restarts; the events are kept and sent again.
  // A refusal, 400/404, is final)
  if (r.status >= 500 || r.status === 429) throw new Error(`events: ${r.status}`);
});
const emit = outbox.emit.bind(outbox);
const emitWith = outbox.emitWith.bind(outbox);
const flush = () => outbox.flush();
outbox.serveFlush();

const workTree = new WorkTree(repoDirs);

const clip = (s: string, n: number) => (s.length > n ? s.slice(0, n) + `\n…(${s.length - n} more chars)` : s);

// ---------- ACP client ----------

class Acp {
  proc!: ChildProcess;
  dead = false;
  stopping = false; // an intentional stop is not reported as a crash
  exited!: Promise<void>;
  private watch!: ExitWatch;
  private before?: Counters; // the container's, as the turn began
  private nextId = 0;
  private pending = new Map<number, { resolve: (v: any) => void; reject: (e: Error) => void }>();
  onUpdate: (u: any) => void = () => {};

  start() {
    // (every start and restart comes here: a swapped config never takes effect)
    const bad = checkConfigMounts();
    if (bad) {
      this.dead = true; // (each later message tries again, and says so again)
      this.exited = Promise.resolve();
      const e = new Error(`the agent was not started: ${bad}. Stop the chat, then send it a message: it starts in a fresh container`);
      e.name = "ConfigRefused";
      throw e;
    }
    // its working directory is the project's (OpenCode 2.x has no --cwd)
    // (PATH: the runner's git first, guests.ts; its git runs Switchboard's hooks, git.ts)
    this.proc = spawn("opencode", ["acp"], { stdio: ["pipe", "pipe", "pipe"], cwd: "/work", env: commitHookEnv({ ...process.env, PATH: agentPath() }) });
    const rl = readline.createInterface({ input: this.proc.stdout! });
    rl.on("line", (line) => this.onLine(line));
    this.watch = new ExitWatch(this.proc);
    this.proc.stdin!.on("error", () => {}); // writes after exit; handled via `dead`
    this.exited = new Promise((resolve) =>
      this.proc.on("exit", (code, signal) => {
        this.dead = true;
        const waiting = [...this.pending.values()];
        this.pending.clear();
        const told = () => `agent exited (${code ?? signal}): ${this.watch.tail(500)}`;
        if (this.stopping) for (const p of waiting) p.reject(new Error(told()));
        else if (waiting.length) void this.lost(async () => (await this.watch.settled(), told())).then((e) => waiting.forEach((p) => p.reject(e)));
        resolve();
      }),
    );
  }

  mark() {
    this.before = counters();
  }

  // (the container first: what it ran ends while the reason is waited for)
  private async lost(why: () => Promise<string>): Promise<Error> {
    const note = containerNote(this.before);
    const message = await why();
    return new Error(note ? `${message}\n${note}` : message);
  }

  private write(msg: unknown) {
    if (!this.dead) this.proc.stdin!.write(JSON.stringify(msg) + "\n");
  }

  request(method: string, params: unknown): Promise<any> {
    if (this.dead) return Promise.reject(new Error("agent is not running"));
    const id = ++this.nextId;
    return new Promise((resolve, reject) => {
      this.pending.set(id, { resolve, reject });
      this.write({ jsonrpc: "2.0", id, method, params });
    });
  }

  notify(method: string, params: unknown) {
    this.write({ jsonrpc: "2.0", method, params });
  }

  private onLine(line: string) {
    if (!line.trim()) return;
    let m: any;
    try {
      m = JSON.parse(line);
    } catch {
      return;
    }
    if (m.method === undefined && m.id !== undefined) {
      const p = this.pending.get(m.id);
      if (!p) return;
      this.pending.delete(m.id);
      if (!m.error) return p.resolve(m.result);
      const message = m.error.message ?? "ACP error";
      if (m.error.data?.errorName === "ServerUnavailable" && !this.stopping) void this.lost(async () => `${message}: ${await this.watch.reason()}`).then(p.reject);
      else p.reject(new Error(message));
      return;
    }
    if (m.method === "session/update") return this.onUpdate(m.params?.update);
    if (m.id !== undefined) void this.answer(m); // request from the agent
  }

  private async answer(m: any) {
    if (m.method === "session/request_permission" && prompting === 0) {
      // (a turn the agent began by itself: refused, see startedByItself)
      return this.write({ jsonrpc: "2.0", id: m.id, result: { outcome: { outcome: "cancelled" } } });
    }
    if (m.method === "session/request_permission") {
      // The daemon decides. If it can't be reached (restarting), keep asking for a minute,
      // then deny: a request is never allowed without its answer.
      let allow = false;
      for (let tries = 0; tries < 30; tries++) {
        try {
          const r = await ctl("POST", "/permission", { tool: m.params?.toolCall, options: m.params?.options });
          allow = r.status === 200 && !!r.json?.allow;
          break;
        } catch {
          await sleep(2000);
        }
      }
      if (!allow) cutShort = true;
      const opts: any[] = m.params?.options ?? [];
      const pick =
        opts.find((o) => o.kind === (allow ? "allow_once" : "reject_once")) ??
        opts.find((o) => String(o.kind).startsWith(allow ? "allow" : "reject"));
      return this.write({
        jsonrpc: "2.0",
        id: m.id,
        result: { outcome: pick ? { outcome: "selected", optionId: pick.optionId } : { outcome: "cancelled" } },
      });
    }
    this.write({ jsonrpc: "2.0", id: m.id, error: { code: -32601, message: `unsupported: ${m.method}` } });
  }

  async stop() {
    if (this.dead) return;
    this.stopping = true;
    this.proc.kill("SIGTERM");
    const timer = setTimeout(() => this.proc.kill("SIGKILL"), 5000);
    await this.exited;
    clearTimeout(timer);
  }
}

// ---------- update → event mapping ----------

type Buf = { id: string; kind: "assistant" | "reasoning"; text: string };
let buf: Buf | null = null;
const tools = new Map<string, any>();
let replaying = false; // ignore history replayed by session/load

// Every turn is one Switchboard starts (session/prompt): it carries Stop, the chat's status and
// the turn's accounting. OpenCode 2.x can start one of its own (a background shell that ended
// wakes the session); the agent's plugin keeps shell commands out of the background, and should
// a turn start anyway, nothing of it is passed on as the agent's work, its permission requests
// are refused, it is cancelled (again at each new call, and at most each second otherwise), and
// it is said once. A turn's last updates may trail its answer (after a Stop): for a few seconds
// they are its own.
let prompting = 0;
let promptEnded = 0; // ms
let cutShort = false; // this turn was cancelled from here, or a call of it refused
let strayTold = false;
let strayCancelled = 0; // ms
const TRAILING_MS = 3000;
const STRAY_UPDATES = new Set(["agent_message_chunk", "agent_thought_chunk", "tool_call", "plan"]);

async function sendPrompt(params: any): Promise<any> {
  prompting++;
  strayTold = false;
  cutShort = false;
  try {
    await syncTools(TOOLS_SOCK); // (a tool a /name skill brought, or one a clear took: there from the turn's first step)
    acp.mark();
    return await acp.request("session/prompt", params);
  } finally {
    prompting--;
    promptEnded = Date.now();
  }
}

function startedByItself(u: any): boolean {
  if (prompting > 0 || Date.now() - promptEnded < TRAILING_MS) return false;
  const kind = u.sessionUpdate;
  if (kind === "tool_call_update" ? tools.has(u.toolCallId) : !STRAY_UPDATES.has(kind)) return false;
  if (kind === "tool_call" || Date.now() - strayCancelled > 1000) {
    strayCancelled = Date.now();
    acp.notify("session/cancel", { sessionId });
  }
  if (!strayTold) {
    strayTold = true;
    emit("error", { message: "the agent began a turn of its own (not from a message): it was stopped" });
  }
  return true;
}

function closeBuf() {
  if (!buf) return;
  if (buf.text.trim()) emit(buf.kind === "assistant" ? "assistant_text" : "reasoning", { message_id: buf.id, text: buf.text });
  buf = null;
}

function chunk(kind: Buf["kind"], id: string, text: string) {
  if (buf && (buf.kind !== kind || buf.id !== id)) closeBuf();
  if (!buf) buf = { id, kind, text: "" };
  buf.text += text;
  emit(kind === "assistant" ? "assistant_delta" : "reasoning_delta", { message_id: id, text }, true);
}

function toolText(content: any[] | undefined): string {
  if (!Array.isArray(content)) return "";
  return content
    .map((c) => (c?.content?.type === "text" ? c.content.text : c?.type === "diff" ? `diff ${c.path}` : ""))
    .filter(Boolean)
    .join("\n");
}

function onUpdate(u: any) {
  if (!u || replaying || startedByItself(u)) return;
  switch (u.sessionUpdate) {
    case "agent_message_chunk":
      if (u.content?.type === "text") chunk("assistant", u.messageId ?? "m", u.content.text);
      return;
    case "agent_thought_chunk":
      if (u.content?.type === "text") chunk("reasoning", u.messageId ?? "r", u.content.text);
      return;
    case "tool_call":
    case "tool_call_update": {
      closeBuf();
      const t = { ...(tools.get(u.toolCallId) ?? {}), ...u };
      if (t.status === "in_progress") t.startedAt ??= Date.now();
      tools.set(u.toolCallId, t);
      const todos = t.rawInput?.todos;
      if (Array.isArray(todos) && /todo/i.test(String(t.title ?? ""))) {
        // (call: the server drops a list from a call it has had already: history replayed after a resume)
        emit("todo_update", { call: u.toolCallId, items: todos.map((x: any) => ({ content: x.content, status: x.status, priority: x.priority })) });
      }
      const done = t.status === "completed" || t.status === "failed";
      const payload = {
        id: u.toolCallId,
        title: String(t.title ?? ""),
        kind: t.kind ?? "other",
        status: t.status,
        input: clip(JSON.stringify(t.rawInput ?? {}), done && t.kind === "execute" ? 16000 : 2000), // (a command whole: the activity log)
        output: done ? recordOutput(toolText(t.content) || String(t.rawOutput?.output ?? ""), 4000) : undefined,
        ...(done && t.kind === "execute" ? shellResult(t.rawOutput) : {}), // exit, timed_out
        ...(done && t.startedAt ? { started: t.startedAt, ms: Date.now() - t.startedAt } : {}),
      };
      if (done) {
        // (after a call that may have changed files: the work tree's fingerprint, tree.ts)
        if (mayTouchFiles(payload.kind, payload.title)) emitWith("tool_call", payload, workTree.fingerprint());
        else emit("tool_call", payload);
        tools.delete(u.toolCallId);
      } else emit("tool_progress", payload, true);
      return;
    }
    case "plan":
      emit("todo_update", { items: (u.entries ?? []).map((x: any) => ({ content: x.content, status: x.status, priority: x.priority })) });
      return;
  }
}

// ---------- start hook ----------

// runStartHook runs the project's start script, if it has one (true: it ran).
async function runStartHook(): Promise<boolean> {
  const hook = "/sb/cfg/start.sh";
  const secDir = "/sb/secrets";
  const files = fs.existsSync(secDir) ? fs.readdirSync(secDir) : [];
  try {
    if (!fs.existsSync(hook)) return false;
    const env: Record<string, string> = { ...process.env } as any;
    // The hook sees start-only secrets. Programs it runs come from the image, not from
    // directories the agent can write (a shim left there would capture them).
    env.PATH = (env.PATH ?? "")
      .split(":")
      .filter((d) => d.startsWith("/") && !/^\/(home|work|tmp|sb)(\/|$)/.test(d))
      .join(":");
    delete env.BASH_ENV;
    delete env.ENV;
    // Nor do its programs read settings the agent could have left in its home (~/.npmrc,
    // ~/.gitconfig…): a fresh, empty home. SB_HOME is the chat's, to put files in.
    env.SB_HOME = env.HOME ?? "/home/sb";
    env.HOME = fs.mkdtempSync(path.join(process.env.TMPDIR || "/tmp", "hook-home-"));
    for (const f of files) env[f] = fs.readFileSync(path.join(secDir, f), "utf8");
    let out = "";
    const code: number = await new Promise((resolve) => {
      const p = spawn("bash", [hook], { env, cwd: "/work" });
      p.stdout.on("data", (d) => (out = (out + d).slice(-8000)));
      p.stderr.on("data", (d) => (out = (out + d).slice(-8000)));
      p.on("exit", (c) => resolve(c ?? 1));
    });
    emit("start_hook", { ok: code === 0, code, output: clip(out, 4000) });
    await flush();
    return true;
  } finally {
    // Start-only secrets never outlive the hook, whether or not there is one. The directory is
    // mounted read-only: the host empties it (removing them here covers a host that mounts it
    // writable, an older machine). Fail closed: the agent never starts while one is left.
    for (const f of files) {
      try {
        fs.rmSync(path.join(secDir, f), { force: true });
      } catch {}
    }
    const left = () => fs.existsSync(secDir) && fs.readdirSync(secDir).length > 0;
    for (let i = 0; left(); i++) {
      if (i === 60) throw new Error("the start secrets couldn't be removed, so the agent wasn't started");
      await ctl("POST", "/secrets-read").catch(() => {});
      if (left()) await sleep(1000);
    }
  }
}

// ---------- session lifecycle ----------

const TOOLS_SOCK = toolsSock();
const MCP = [
  {
    name: "switchboard",
    command: "node",
    args: ["/sb/runner/mcp.ts"],
    env: [
      { name: "SB_RUNNER_FLUSH", value: flushSock() },
      { name: "SB_RUNNER_TOOLS", value: TOOLS_SOCK }, // (the tool list brought up to date before each prompt: toolsync.ts)
      { name: "SB_RUNNER_PORTS", value: portsSock() }, // (its tools' ports are refused to the chat's browser: listeners.ts)
    ],
  },
];
let acp: Acp;
let sessionId = "";
let preface = "";

async function startAgent(resumeId: string, brief = "") {
  const a = new Acp();
  acp = a;
  a.onUpdate = onUpdate;
  a.start();
  void a.exited.then(() => {
    if (acp === a && !a.stopping) emit("runner", { state: "agent_exited" });
  });
  await acp.request("initialize", {
    protocolVersion: 1,
    clientCapabilities: { fs: { readTextFile: false, writeTextFile: false }, terminal: false },
  });
  if (resumeId) {
    try {
      replaying = true;
      await acp.request("session/load", { sessionId: resumeId, cwd: "/work", mcpServers: MCP });
      sessionId = resumeId;
      emit("runner", { state: "resumed" });
    } catch (e) {
      if (acp.dead) throw e; // (it says why; no session can be made on it)
      sessionId = "";
      if (!brief) {
        try {
          brief = (await ctl("GET", "/brief")).json?.brief ?? "";
        } catch {}
      }
      if (brief) preface = brief; // continue from the transcript summary instead of a blank slate
      emit("runner", { state: "fresh_session" });
    } finally {
      replaying = false;
    }
  }
  if (!sessionId) {
    const r = await acp.request("session/new", { cwd: "/work", mcpServers: MCP });
    sessionId = r.sessionId;
  }
  emit("session", { id: sessionId });
  await flush();
}

// A model switch starts a fresh session (with a handoff preface). A crash resumes
// the same session so the conversation context survives.
async function restartAgent(newPreface: string | null) {
  const resume = newPreface === null ? sessionId : "";
  await acp.stop();
  sessionId = "";
  if (newPreface !== null) preface = newPreface; // ("": nothing left over goes before the next prompt)
  try {
    await startAgent(resume);
  } catch (e) {
    if (!sessionId) sessionId = resume; // the next attempt resumes the same session
    throw e;
  }
}

async function runPrompt(text: string, mailIds: number[], files: PromptFile[] = []) {
  if (preface) {
    text = preface + "\n\n" + text;
    preface = "";
  }
  emitWith("run_started", { mail_ids: mailIds }, workTree.fingerprint()); // (where the turn's file changes start from)
  await flush();
  if (acp.dead) {
    // after run_started: its messages are confirmed, so a failed restart is this turn's error
    // (shown, and the turn ends) rather than messages taken and never handed over
    try {
      await restartAgent(null);
    } catch (e: any) {
      emit("error", { message: `agent didn't start again: ${e?.message ?? e}` });
      emit("run_finished", { stop_reason: "error" });
      await flush();
      return;
    }
  }
  if (!GUEST) await fetchUpstream(); // (a consult agent works in its host's checkout, as it is)
  // The user's attachments land in /work first; images also go to a model that can see.
  const images = new Map<string, Buffer>();
  text += await saveFiles(files, images);
  const prompt: any[] = [{ type: "text", text }];
  for (const f of files) {
    const data = f.image ? images.get(f.sha) : undefined;
    if (data) prompt.push({ type: "image", mimeType: f.mime, data: data.toString("base64"), uri: `file://${f.path}` });
  }
  const watch = watchControl();
  let stopReason = "error";
  let usage: unknown;
  try {
    const r = await sendPrompt({ sessionId, prompt });
    stopReason = turnEnd(r?.stopReason, cutShort);
    usage = r?.usage;
  } catch (e: any) {
    emit("error", { message: `agent error: ${e?.message ?? e}` });
  }
  await watch.stop();
  closeBuf();
  const unpublished = GUEST ? [] : await publishBranches(); // (a consult agent never commits or pushes)
  if (unpublished.length) emit("error", { message: `branch not published: ${unpublished.join("; ")}` });
  if (!GUEST) {
    await flush(); // (the turn's steps first: the list is of after them)
    await tellBranch();
  }
  emit("run_finished", { stop_reason: stopReason, usage });
  await flush();
  await watch.apply();
}

// Commands that arrived during a turn and wait for its end (the user's /compact, /clear),
// merged by holdAfterTurn.
const afterTurn: any[] = [];

// While a turn runs, keep polling for control commands: cancel and restart cut it short; new
// settings (reload), a compaction and a cleared context wait for its end (apply). A compaction
// is never cut short by one Stop (whole): OpenCode keeps a cancelled one pending and finishes
// it at the start of the next turn, in place of the answer to that turn's message. Stop then
// only marks the chat stopped (the server does), a restart waits for the summary, and a
// second Stop gives the compaction up (abandon: compactNow).
function watchControl(whole = false, abandon?: () => void) {
  const ac = new AbortController();
  let restartWith: string | null = null;
  let reload = false;
  let stops = 0;
  const loop = (async () => {
    while (!ac.signal.aborted) {
      try {
        const r = await ctl("GET", "/next?idle=0", undefined, ac.signal);
        goneIfEnded(r.status); // (ended mid-turn)
        if (r.status !== 200) {
          if (r.status !== 204) await sleep(1000); // (refused, e.g. the chat is gone: not in a tight loop)
          continue;
        }
        const cmd = r.json;
        if (cmd.type === "cancel" || cmd.type === "restart") {
          if (!whole) {
            cutShort = true;
            acp.notify("session/cancel", { sessionId });
          } else if (cmd.type === "cancel" && ++stops >= 2) abandon?.();
          if (cmd.type === "restart") restartWith = cmd.preface ?? "";
        } else if (cmd.type === "reload") reload = true;
        else if (guestCommand(cmd)) continue; // (a consult agent's runner: guests.ts)
        else if (cmd.type === "compact" || cmd.type === "clear") holdAfterTurn(afterTurn, cmd);
      } catch {
        if (!ac.signal.aborted) await sleep(500);
      }
    }
  })();
  return {
    async stop() {
      ac.abort();
      await loop;
    },
    async apply() {
      if (restartWith !== null) await restartAgent(restartWith);
      else if (acp.dead || reload) await restartAgent(null); // null: resume the same session
    },
  };
}

// /compact: OpenCode's ACP agent takes a prompt that is only "/compact" for its built-in
// command and summarises the session (session.summarize), as it does by itself when the
// context fills. It's a turn of its own, marked compact (the server does nothing else a turn
// does), so the apps show the chat working; it runs to its end (watchControl). The summary
// arrives as the agent's text; the gateway reports the compaction (context_compacted).
// It is given up past its deadline (seconds, from the server) or on a second Stop, so a
// summary that hangs never wedges the chat: the agent is stopped, and (a cancelled
// compaction stays pending in its session) continues in a fresh session from a summary of
// the chat, as when a session can't be restored.
async function compactNow(seconds = 600) {
  if (acp.dead) await restartAgent(null);
  emit("run_started", { mail_ids: [], compact: true });
  await flush();
  let abandoned = "";
  const giveUp = (why: string) => {
    if (abandoned) return;
    abandoned = why;
    void acp.stop(); // (the prompt below fails at once)
  };
  const watch = watchControl(true, () => giveUp("stopped twice"));
  const timer = setTimeout(() => giveUp(`it took over ${Math.round(seconds / 60)} min`), seconds * 1000);
  let stopReason = "error";
  try {
    // (never with a preface: the text must be the command alone; a pending preface waits)
    const r = await sendPrompt({ sessionId, prompt: [{ type: "text", text: "/compact" }] });
    stopReason = r?.stopReason ?? "end_turn";
  } catch (e: any) {
    if (!abandoned) emit("error", { message: `compaction failed: ${e?.message ?? e}` });
  }
  clearTimeout(timer);
  await watch.stop();
  closeBuf();
  emit("run_finished", { stop_reason: abandoned ? "cancelled" : stopReason, compact: true });
  await flush();
  if (!abandoned) return watch.apply();
  let brief = "";
  try {
    brief = (await ctl("GET", "/brief")).json?.brief ?? "";
  } catch {}
  emit("error", { message: `The compaction was given up (${abandoned}): the agent continues in a fresh session, from a summary of this chat.` });
  await flush();
  preface = "";
  await restartAgent(brief); // ("": a fresh session with nothing before it)
}

// /clear: the agent's next turn starts a fresh session (its system prompt, nothing of the
// conversation), and nothing left over is prepended to it. The server marks the transcript.
async function clearContext() {
  preface = "";
  try {
    await restartAgent("");
  } finally {
    emit("runner", { state: "cleared" }); // (a failed start starts fresh on the next prompt too)
    await flush();
  }
}

async function runControl(cmd: any) {
  if (cmd.type === "restart") await restartAgent(cmd.preface ?? "");
  else if (cmd.type === "reload") await restartAgent(null);
  else if (cmd.type === "compact") await compactNow(cmd.seconds || undefined);
  else if (cmd.type === "clear") await clearContext();
}

// A consult agent's runner whose consult the server no longer has (it ended, or its chat was
// deleted: 404) exits, and takes what it started with it: its process group (it leads it: the
// host's runner started it detached, guests.ts), and the rest the host's runner sweeps as it
// sees it exit. A chat's own runner asks again, whatever the answer.
function goneIfEnded(status: number) {
  if (!GUEST || status !== 410) return; // (410 Gone only: a proxy's 404 while the server restarts isn't its end)
  console.error(`consult agent ${GUEST}: the server has ended it; exiting`);
  try {
    process.kill(-process.pid, "SIGKILL");
  } catch {}
  process.exit(0);
}

// A repository without its checkout: the agent never starts (it would work around it: no
// branch, no upstream, nothing published). The server fails the start and stops this
// container, so the runner only waits.
async function setupFailed(failed: RepoFailure[], ok: number, total: number): Promise<never> {
  for (;;) {
    let heard = false;
    try {
      heard = (await ctl("POST", "/setup-failed", { failed, ok, total })).status < 500;
    } catch {}
    await sleep(heard ? 60_000 : 1000); // (said again: a server that stopped right after hearing it knows nothing of it)
  }
}

async function main() {
  let hello: any;
  for (;;) {
    try {
      const r = await ctl("GET", "/hello");
      if (r.status === 200) {
        hello = r.json;
        break;
      }
      goneIfEnded(r.status);
    } catch {}
    await sleep(1000);
  }
  if (!GUEST) void forwardDockerPorts().catch(() => {}); // (Docker for agents' published ports, on localhost)
  if (!GUEST) void relayADB().catch(() => {}); // (the chat's Android device, at 127.0.0.1:5555)
  if (!GUEST) void relayCDP().catch(() => {}); // (the chat's browser, at 127.0.0.1:9222)
  if (!GUEST) void relayWeb().catch(() => {}); // (the chat's browser's way to this localhost)
  // how long each step of the start took: one "ready" line in the chat (Switchboard adds its
  // own part, before this container ran)
  const took: Record<string, number> = { repos: JSON.parse(process.env.SB_REPOS || "[]").length };
  let t0 = Date.now();
  const { problems, failed, ok } = GUEST ? { problems: [], failed: [], ok: took.repos } : await prepareWorkspace(); // (a consult agent's is its host's, ready)
  if (failed.length) return setupFailed(failed, ok, took.repos);
  took.repos_ok = ok;
  took.workspace_ms = Date.now() - t0;
  // files the user sent before, for a fresh workspace (after a move, or a cleanup)
  const missing = (await saveFiles(hello.files ?? [])).trim();
  if (missing) problems.push(missing);
  if (problems.length) emit("error", { message: `workspace setup: ${problems.join("; ")}` });
  if (!GUEST) try { // checkouts from before this chat was lean, set aside by Switchboard with work not committed: said once
    const aside = fs.readFileSync("/sb/cfg/set-aside", "utf8").trim();
    const shown = path.join(process.env.HOME ?? "/home/sb", ".sb-set-aside-shown");
    if (aside && (!fs.existsSync(shown) || fs.readFileSync(shown, "utf8") !== aside)) {
      emit("error", { message: `This chat no longer has a checkout. Earlier checkouts with work not committed or not published were kept, not deleted: ${aside}` });
      await flush();
      fs.writeFileSync(shown, aside);
    }
  } catch {}
  t0 = Date.now();
  if (!GUEST && (await runStartHook())) took.hook_ms = Date.now() - t0; // (a consult's container ran it)
  t0 = Date.now();
  let started = true;
  try {
    await startAgent(hello.session_id ?? "", hello.brief ?? "");
  } catch (e: any) {
    if (e?.name !== "ConfigRefused") throw e;
    started = false;
    sessionId = hello.session_id ?? ""; // (the next prompt starts it again: resumed)
    emit("error", { message: `runner: ${e?.message ?? e}` });
    await flush();
  }
  if (started) {
    took.agent_ms = Date.now() - t0;
    took.runner_ms = Math.round(process.uptime() * 1000); // (this container's part, from Node's start)
    emit("runner", { state: "ready", ...took });
    await flush();
  }
  for (;;) {
    let cmd = afterTurn.shift(); // held during the last turn: before any new work
    if (!cmd) {
      let r;
      try {
        r = await ctl("GET", "/next?idle=1");
      } catch {
        await sleep(1000);
        continue;
      }
      goneIfEnded(r.status);
      if (r.status !== 200) {
        if (r.status !== 204) await sleep(1000); // (refused, e.g. the chat is gone: not in a tight loop)
        continue;
      }
      cmd = r.json;
    }
    if (guestCommand(cmd)) continue; // (a consult agent's runner: guests.ts)
    try {
      if (cmd.type === "prompt") await runPrompt(cmd.text, cmd.mail_ids ?? [], cmd.files ?? []);
      else await runControl(cmd);
    } catch (e: any) {
      emit("error", { message: `runner: ${e?.message ?? e}` });
      await flush();
      if (acp.dead) await restartAgent(null).catch(() => sleep(2000));
    }
  }
}

process.on("SIGTERM", () => {
  void (acp?.stop() ?? Promise.resolve()).finally(() => process.exit(0));
});

main().catch(async (e) => {
  emit("error", { message: `runner crashed: ${e?.message ?? e}` });
  await flush().catch(() => {});
  process.exit(1);
});
