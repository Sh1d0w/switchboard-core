// An OpenCode plugin (loaded from the agent config): after each tool call, the messages
// that arrived for this chat while it works (from the user, or other agents) are handed over
// with the tool's result, so a busy agent hears them now rather than when its turn ends.
// Shell commands are fixed up before they run (shellfix.ts), and a failed one says so.
//
// OpenCode 2.x's plugin API: setup(ctx), each hook given one mutable event (OpenCode loads
// plugins from directories only, so this is opencode-plugin/index.ts).
import crypto from "node:crypto";
import fs from "node:fs";
import http from "node:http";
import path from "node:path";

// The environment only a consult agent's runner and its OpenCode need (runner/main.ts).
const GUEST_ONLY = ["XDG_DATA_HOME", "XDG_STATE_HOME", "OPENCODE_CONFIG_DIR", "SB_RUNNER_FLUSH"];

// OpenCode 2.6.4 sets these for every shell command, over the project's own variables (create.before puts those back).
const SHELL_DEFAULTS = [
  "TERM", "NO_COLOR", "COLORTERM", "PAGER", "GIT_PAGER", "GH_PAGER", "GIT_TERMINAL_PROMPT", "DEBIAN_FRONTEND",
  "CARGO_TERM_PROGRESS_WHEN", "PIP_NO_INPUT", "PIP_PROGRESS_BAR",
];
// OpenCode's `false` for these would also win over EDITOR and git's core.editor: dropped when the project sets none.
const GIT_EDITORS = ["GIT_EDITOR", "GIT_SEQUENCE_EDITOR"];

// workspace: the advisor (asked by the loop guard) waits for the workspace's changes
type Interjection = { text: string; files: unknown[]; workspace: boolean };

// The server marks the messages delivered when it answers: once it has, the answer is
// read to the end (no timeout cuts it short), so a message is never lost on the way.
function interject(room: { bytes: number; lines: number }): Promise<Interjection> {
  const none = { text: "", files: [], workspace: false };
  return new Promise((resolve) => {
    // (a consult agent's runner reaches its own through its host's socket: runner/ctl.ts)
    const guest = /^[A-Za-z0-9_-]{1,64}$/.test(process.env.SB_GUEST ?? "") ? `/consult/${process.env.SB_GUEST}` : "";
    const sock = process.env.SB_SOCK_DIR || "/sb/sock";
    const path = `${guest}/interject?room=${Math.floor(room.bytes)}&lines=${Math.floor(room.lines)}`;
    const req = http.request({ socketPath: sock + "/ctl.sock", path, method: "POST", timeout: 5000 }, (res) => {
      req.setTimeout(0);
      const chunks: Buffer[] = [];
      res.on("data", (c: Buffer) => chunks.push(c));
      res.on("end", () => {
        try {
          const r = res.statusCode === 200 ? JSON.parse(Buffer.concat(chunks).toString()) : null;
          resolve({
            text: r?.text ? String(r.text) : "",
            files: r?.text && Array.isArray(r.files) ? r.files : [],
            workspace: r?.workspace === true,
          });
        } catch {
          resolve(none);
        }
      });
      res.on("error", () => resolve(none));
    });
    req.on("error", () => resolve(none));
    req.on("timeout", () => {
      req.destroy();
      resolve(none);
    });
    req.end();
  });
}

// The workspace's uncommitted changes, for the advisor (sent in the background: the agent
// isn't held up, and the advisor goes without them if this fails).
async function sendWorkspace(): Promise<void> {
  try {
    const { workspaceChanges } = await import("../git.ts");
    const { ctl } = await import("../ctl.ts");
    const text = await workspaceChanges().catch((e: any) => `(couldn't read: ${e?.message ?? e})`);
    await ctl("POST", "/workspace", { text });
  } catch {}
}

// The user's attachments land in /work before the agent reads about them. Saving them can
// fail; the messages still go through, with a note.
async function save(files: unknown[]): Promise<string> {
  if (files.length === 0) return "";
  try {
    const { saveFiles } = await import("../ctl.ts");
    return await saveFiles(files as any);
  } catch (e: any) {
    return `\n\n[The attached files could not be saved: ${e?.message ?? e}]`;
  }
}

// What the shell fixes changed (shellfix.ts), by call, said with that call's result.
const fixed = new Map<string, string[]>();

// beforeShell fixes a shell command before it runs; it returns the command to run instead,
// or undefined to leave it as written.
async function beforeShell(callID: unknown, command: string): Promise<string | undefined> {
  // (without a call id the note couldn't be said: then nothing is changed)
  if (typeof callID !== "string" || !callID) return;
  try {
    const { fixShell, checkSyntax } = await import("../shellfix.ts");
    const r = fixShell(command);
    if (r.command === command || !(await checkSyntax(r.command))) return; // (a rewrite bash doesn't read: the command as written)
    if (fixed.size > 200) fixed.clear(); // (calls whose result never came: denied, aborted)
    if (r.notes.length) fixed.set(callID, r.notes);
    return r.command;
  } catch {} // (a fix that fails leaves the command as the agent wrote it)
}

// OpenCode bounds a generic tool's result (tool_output: 51,200 B / 2,000 lines, pinned in
// the agent's config: internal/core/agentcfg.go, which a test ties to these) after
// execute.after, so with what the plugin appended; a result that bounds itself
// (metadata.truncated set: OpenCode 2.x's shell and grep) isn't bounded again. afterTool
// measures the room a result leaves and passes it to /interject, which hands over only what
// fits it, and always calls it: the loop guard's, the watchdog's and the advisor's notes go
// with the same answer (in what room there is), and the advisor's workspace request too.
const RESULT_MAX_BYTES = 51_200;
const RESULT_MAX_LINES = 2_000;

function resultText(content: unknown): string {
  if (typeof content === "string") return content;
  if (!Array.isArray(content)) return "";
  let out = "";
  for (const item of content) {
    if (!item || item.type !== "text" || typeof item.text !== "string") continue;
    out = out === "" || out.endsWith("\n") ? out + item.text : out + "\n" + item.text;
  }
  return out;
}

function countLines(text: string): number {
  if (text === "") return 0;
  let n = 1;
  for (let i = text.indexOf("\n"); i !== -1 && i < text.length - 1; i = text.indexOf("\n", i + 1)) n++;
  return n;
}

type Room = { bytes: number; lines: number };

// roomFor: bytes and lines the result leaves for what is appended (2 reserved for the join),
// never below 0; the whole cap for a result OpenCode won't bound again.
function roomFor(result: any): Room {
  if (result?.metadata?.truncated !== undefined) return { bytes: RESULT_MAX_BYTES, lines: RESULT_MAX_LINES };
  const text = resultText(result?.content);
  return {
    bytes: Math.max(0, RESULT_MAX_BYTES - Buffer.byteLength(text, "utf8") - 2),
    lines: Math.max(0, RESULT_MAX_LINES - countLines(text) - 2),
  };
}

// afterTool is what follows a tool's result for the model: the shell fixes' notes, a note
// (the timeout), and what /interject hands over in the room left (messages, Switchboard's
// notes). The notes are the plugin's own and short; they come whatever the room (they are
// for shell calls, whose results OpenCode doesn't bound again).
async function afterTool(callID: unknown, note: string, room: Room): Promise<string> {
  const notes = typeof callID === "string" ? fixed.get(callID) : undefined;
  if (typeof callID === "string") fixed.delete(callID);
  const base = (notes ? "\n\n" + notes.join("\n") : "") + note;
  const mailRoom = {
    bytes: Math.max(0, room.bytes - Buffer.byteLength(base, "utf8")),
    lines: Math.max(0, room.lines - countLines(base)),
  };
  let add = base;
  const { text, files, workspace } = await interject(mailRoom);
  if (workspace) void sendWorkspace();
  if (text) {
    add += text;
    const saved = await save(files);
    if (saved) {
      // (the server kept a little of the room free for this line: a long one is said shortly)
      const fits = Buffer.byteLength(text + saved, "utf8") <= mailRoom.bytes && countLines(text + saved) <= mailRoom.lines;
      add += fits ? saved : "\n\n[Some attached files could not be saved.]";
    }
  }
  return add;
}

// OpenCode 2.x moves a shell command still running at its timeout to the background, and
// when a background command ends it starts the agent's next turn by itself, outside
// Switchboard: no Stop, no status, no turn accounting, and a stopped chat could wake. So no
// command goes there. It runs in the foreground under coreutils' timeout at the model's own
// timeout (stopped then, as OpenCode 1.x did), with OpenCode's own timeout later than that; a
// call asking for the background is refused with what to do instead. (Should one get there
// anyway, the runner stops the turn it starts: main.ts.)
const SHELL_TIMEOUT = 120_000; // ms: OpenCode's default
const SHELL_GRACE = 30_000; // OpenCode's timeout is this much later: ours ends the command first
// A call's run, from execute.before (by call) to the shell's create.before (by command: it
// isn't told the call; the same command twice in a row takes its runs in order) to execute.after
type Run = { timeout: number; started: number; file?: string }; // (file: the command's script, wrapCommand)
const runs = new Map<string, Run>();
const waiting = new Map<string, Run[]>();
const NO_BACKGROUND =
  "Background shell commands aren't available here (nothing would wake you when one ends). Start it in the background yourself, " +
  "writing to a log in /work/.scratch (`cmd > /work/.scratch/x.log 2>&1 &`), then switchboard_wait_for its log line, port or pid.";
const SHELL_DESCRIPTION =
  "Execute a shell command and return its output. Commands run on Linux using bash. Quote file paths containing spaces or special characters. " +
  "Prefer dedicated tools over shell commands when possible. When output is large, the full result is saved to a file and a truncated preview is returned. " +
  "A command still running at its timeout (default 120000 ms) is stopped: for a long build, test run or server, start it in the background writing to a log " +
  "in /work/.scratch and wait for it with switchboard_wait_for.";
const SHELL_TIMEOUT_DESCRIPTION = "Optional timeout in milliseconds (default 120000). When it expires, the command is stopped.";

// OpenCode 2.6.5 answers a reply with no text and no call with this message, and fails the turn after three such
// replies. Agents are told to end some turns that way (after a report): the turn ends there (main.ts says how it ended).
const EMPTY_NUDGE = "Your previous response had no visible output. Continue and produce a visible response.";
const INTERRUPT_MS = 5000; // how long the interrupt gets to land before the model is asked after all

const CHECKPOINT = "<conversation-checkpoint>\n";
const NUDGE_LINE = `[Synthetic context]: ${EMPTY_NUDGE}`; // how a compaction's checkpoint keeps it

function isEmptyNudge(m: any): boolean {
  return m?.role === "user" && resultText(m.content) === EMPTY_NUDGE;
}

// lastSaid is the last message but for OpenCode's own system updates (changed instructions, the date), which can follow its nudge.
function lastSaid(messages: any[]): any {
  return messages.findLast((m) => m?.role !== "system");
}

function isCheckpoint(m: any): boolean {
  return m?.role === "user" && resultText(m.content).startsWith(CHECKPOINT);
}

// withoutNudges leaves OpenCode's message out of a request, a checkpoint's copy of it too.
function withoutNudges(messages: any[]): any[] {
  const strip = (text: string) => text.split("\n").filter((line) => line !== NUDGE_LINE).join("\n");
  return messages
    .filter((m) => !isEmptyNudge(m))
    .map((m) => {
      if (!isCheckpoint(m) || !resultText(m.content).includes(NUDGE_LINE)) return m;
      const content = typeof m.content === "string" ? strip(m.content) : m.content.map((c: any) => (c?.type === "text" ? { ...c, text: strip(c.text) } : c));
      return Object.assign(Object.create(Object.getPrototypeOf(m)), m, { content });
    });
}

// Sessions whose conversation ended in a reply with no text when OpenCode began to compact it.
const quiet = new Set<string>();

function shQuote(s: string): string {
  return "'" + s.replace(/'/g, "'\\''") + "'";
}

// wrapCommand is the line a shell call runs: timeout (so a Stop that ends the shell's process
// group ends it, and the timeout holds) running the command from a script file. Not
// `bash -c COMMAND`: that puts the command on the shell's (and timeout's) command line, so
// `pkill -f server` in it matched and killed the agent's own shell, and `pgrep -f x` found it
// (on 2026-12-07 still, after shellfix.ts's rewrite, which couldn't read every command:
// here-documents, redirects, the pattern used again later, $(pgrep …) in a loop). The file is
// opened as fd 9 and removed before anything runs, and bash reads it as /dev/fd/9: nothing is
// left behind (a syntax error, a Stop), no command line holds the command or a random name, and
// bash's own error lines are the same from call to call ("/dev/fd/9: line 1: …", which the loop
// guard compares). Without a file (none can be written): as before.
// (dir resolved at call time: TMPDIR follows the scratch fallback by then — an unwritable
// /tmp would lose the /dev/fd/9 protection to the bash -c fallback)
export function wrapCommand(command: string, shell: string, timeoutSecs: number, dir = process.env.TMPDIR || "/tmp", made?: (file: string) => void): string {
  const run = `exec timeout --kill-after=10 ${timeoutSecs} ${shQuote(shell)}`;
  const file = path.join(dir, `.sb-shell-${crypto.randomBytes(6).toString("hex")}`);
  try {
    fs.writeFileSync(file, command + "\n", { mode: 0o600, flag: "wx" });
  } catch {
    try {
      fs.rmSync(file, { force: true }); // (a partial write: the disk full)
    } catch {}
    return `${run} -c ${shQuote(command)}`;
  }
  made?.(file); // (removed after the call too, should it never start)
  const f = shQuote(file);
  // (only a failed open keeps the command from running: a failed rm leaves the file, no more)
  return `exec 9< ${f} && { rm -f -- ${f}; ${run} /dev/fd/9; }`;
}

// v2Append adds text to a tool result's content (a string, or text and other parts).
function v2Append(result: any, add: string): any {
  if (typeof result?.content === "string") return { ...result, content: result.content + add };
  if (Array.isArray(result?.content)) return { ...result, content: [...result.content, { type: "text", text: add }] };
  return undefined;
}

export default {
  id: "switchboard",
  async setup(ctx: any) {
    await ctx.tool.transform((editor: any) => {
      editor.update("shell", (tool: any) => {
        tool.description = SHELL_DESCRIPTION;
        // no background in its input, and a timeout that says what it does here (an Effect
        // schema; should that change, a call's background is still refused)
        try {
          tool.input = tool.input.mapFields(({ background, timeout, ...rest }: any) => ({
            ...rest,
            ...(timeout ? { timeout: timeout.annotate({ description: SHELL_TIMEOUT_DESCRIPTION }) } : {}),
          }));
        } catch {}
      });
    });
    await ctx.session.hook("context", async (event: any) => {
      const last = lastSaid(event.messages);
      const compacted = quiet.delete(event.sessionID) || resultText(last?.content).includes(`${NUDGE_LINE}\n</recent-context>`);
      event.messages = withoutNudges(event.messages);
      if (!isEmptyNudge(last) && !(compacted && isCheckpoint(last))) return;
      const r = await ctx.session.interrupt({ sessionID: event.sessionID });
      if (r?.interrupted) await new Promise((resolve) => setTimeout(resolve, INTERRUPT_MS).unref());
    });
    await ctx.session.hook("compaction", (event: any) => {
      // (OpenCode adds its ask after this hook; a prompt after a silent end is to be answered)
      if (isEmptyNudge(lastSaid(event.messages))) quiet.add(event.sessionID);
      else quiet.delete(event.sessionID);
      event.messages = withoutNudges(event.messages);
    });
    await ctx.tool.hook("execute.before", async (event: any) => {
      if (event.tool !== "shell" || typeof event.input?.command !== "string") return;
      if (event.input.background === true) throw new Error(NO_BACKGROUND);
      const cmd = (await beforeShell(event.id, event.input.command)) ?? event.input.command;
      const run: Run = { timeout: event.input.timeout > 0 ? event.input.timeout : SHELL_TIMEOUT, started: 0 };
      if (runs.size > 200) runs.clear(); // (calls that never ran: denied, aborted)
      if (waiting.size > 200) waiting.clear();
      if (typeof event.id === "string") runs.set(event.id, run);
      waiting.set(cmd, [...(waiting.get(cmd) ?? []), run]);
      event.input = { ...event.input, command: cmd, timeout: run.timeout + SHELL_GRACE };
    });
    await ctx.shell.hook("create.before", (event: any) => {
      // A consult agent's shells get the chat's usual environment: what moves its own runner and
      // OpenCode store goes (SB_GUEST stays: what its leftovers are found by when it ends)
      if (process.env.SB_GUEST && event.env) for (const k of GUEST_ONLY) delete event.env[k];
      if (event.env) {
        for (const k of [...SHELL_DEFAULTS, ...GIT_EDITORS]) if (process.env[k] !== undefined) event.env[k] = process.env[k];
        for (const k of GIT_EDITORS) if (process.env[k] === undefined) delete event.env[k];
      }
      const queue = waiting.get(event.command);
      const run = queue?.shift();
      if (!run) return; // (not a call of the shell tool's)
      if (queue!.length === 0) waiting.delete(event.command);
      run.started = Date.now();
      // (again: OpenCode 2.6 cuts the call's to 10 minutes, then backgrounds it; it reads this one after)
      event.timeout = run.timeout + SHELL_GRACE;
      // exec: timeout takes the shell's place, so a Stop that ends the shell's process group ends it
      event.command = wrapCommand(event.command, event.shell || "bash", Math.ceil(run.timeout / 1000), undefined, (f) => (run.file = f));
    });
    await ctx.tool.hook("execute.after", async (event: any) => {
      const run = typeof event.id === "string" ? runs.get(event.id) : undefined;
      if (typeof event.id === "string") runs.delete(event.id);
      if (run?.file) {
        try {
          fs.rmSync(run.file, { force: true }); // (gone already, unless the call never started)
        } catch {}
      }
      if (event.status !== "completed" || v2Append(event.result, "") === undefined) {
        if (typeof event.id === "string") fixed.delete(event.id);
        return;
      }
      let note = "";
      const code = event.result?.output?.exitCode;
      // timeout's exit (124, or 137 when it had to kill) from a command that ran its whole time
      // (not one that exits 124 itself, or was killed for its memory)
      if (run?.started && (code === 124 || code === 137) && Date.now() - run.started >= run.timeout - 1000) {
        note =
          `\n(It ran past its timeout of ${Math.round(run.timeout / 1000)} s and was stopped. For a long build, test run or server, ` +
          "start it in the background writing to a log in /work/.scratch, then switchboard_wait_for it.)";
        event.result = { ...event.result, metadata: { ...(event.result.metadata ?? {}), timed_out: true } };
      }
      const add = await afterTool(event.id, note, roomFor(event.result));
      if (add) event.result = v2Append(event.result, add);
    });
  },
};
