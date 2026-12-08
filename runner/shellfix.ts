// Shell mistakes agents keep making, fixed before the command runs (the plugin's
// tool.execute.before), each said in the result so the agent and the user know what ran.
// The notes are the shell tool's own text (not Switchboard's keyed notes): what ran, and why.
//
// 1. `cd dir && build > log 2>&1 &`: the whole list goes to the background as a subshell,
//    which waits for the build with the shell tool's output still open, so the call doesn't
//    return until the build ends (setsid and nohup inside don't help); past the tool's
//    timeout it's killed, the build with it. In the live server's logs agents lost about 70
//    minutes to it and then retried the same form. Such a job (a list whose last command
//    sends its output to a file: it was meant to run detached) is run as
//    `( list ) > /dev/null 2>&1 < /dev/null &`, which returns at once.
// 2. (`pkill -f pattern` matching the shell that runs it: the plugin runs every command from a
//    file instead, so no command line holds it: wrapCommand in opencode-plugin/index.ts.)
//
// 3. `go test ./... 2>&1 | tail -20`: the line's exit is tail's, so a failing check reads as
//    passing (the exit line says nothing, the run ledger says "piped: its own result unknown").
//    About half of all shell calls pipe, and agents rarely set pipefail. When every pipeline
//    in the command ends in tail, tee or cat (they read all their input: no SIGPIPE, and they
//    pass whatever came) and no && or || follows one (there pipefail would change what runs
//    next: `grep x f | tail && build` would skip the build when grep finds nothing),
//    `set -o pipefail; ` goes first, which changes only the exit a failing command reports.
//    No note: it's in the command as shown, and a note on so many calls would cost more than
//    it says.
//
// A wrong rewrite would silently change what an agent's command does, so all stay narrow:
// anything this can't read for sure is left as it is (here-documents, nested quotes in
// "$(…)", shell keywords, unusual options), and a rewrite that `bash -n` doesn't take as
// valid is dropped (checkSyntax, from the plugin).

export type ShellFix = { command: string; notes: string[] };

type Piece = { op?: string; text: string };

// split: top-level tokens, operators (&&, ||, |, |&, ;, &, newline) and the text between
// them, with quotes, $(…), backquotes and groups kept whole. null when the command can't be
// read for sure.
function split(cmd: string): Piece[] | null {
  if (/<<(?!<)/.test(cmd)) return null; // (a here-document: its body isn't shell)
  if (/"[^"]*(\$\(|`)/.test(cmd)) return null; // (a command substitution inside double quotes may hold quotes of its own)
  const out: Piece[] = [];
  let cur = "";
  let depth = 0;
  let i = 0;
  const push = (op: string) => {
    out.push({ text: cur });
    out.push({ op, text: op });
    cur = "";
  };
  while (i < cmd.length) {
    const c = cmd[i];
    if (c === "\\") {
      cur += cmd.slice(i, i + 2);
      i += 2;
      continue;
    }
    if (c === "'" || c === '"' || c === "`") {
      let j = i + 1;
      while (j < cmd.length && cmd[j] !== c) j += c !== "'" && cmd[j] === "\\" ? 2 : 1;
      if (j >= cmd.length) return null;
      cur += cmd.slice(i, j + 1);
      i = j + 1;
      continue;
    }
    if (c === "#" && (cur === "" || /\s$/.test(cur)) && depth === 0) {
      while (i < cmd.length && cmd[i] !== "\n") cur += cmd[i++]; // (a comment)
      continue;
    }
    if (c === "(" || c === "{") depth++;
    if ((c === ")" || c === "}") && depth > 0) depth--;
    if (depth > 0) {
      cur += c;
      i++;
      continue;
    }
    const two = cmd.slice(i, i + 2);
    if (two === "&&" || two === "||" || two === "|&") {
      push(two);
      i += 2;
      continue;
    }
    if (c === "&") {
      const prev = cur.replace(/\s+$/, "").slice(-1);
      if (prev === ">" || prev === "<" || cmd[i + 1] === ">") {
        cur += c; // (a redirection: 2>&1, >&2, &>)
        i++;
        continue;
      }
      push("&");
      i++;
      continue;
    }
    if (c === ";" || c === "\n" || c === "|") {
      push(c);
      i++;
      continue;
    }
    cur += c;
    i++;
  }
  out.push({ text: cur });
  return depth === 0 ? out : null;
}

// unquoted: the text with quoted strings blanked (for looking at its words).
const unquoted = (s: string) => s.replace(/'[^']*'|"(\\.|[^"\\])*"/g, "''");

// stdoutToFile: a simple command that sends its standard output to a file of its own
// (`> log`, `>> log`, `1> log`, `&> log`; not a /dev/ path other than /dev/null, not >(…)).
function stdoutToFile(simple: string): boolean {
  const m = unquoted(simple).match(/(?:^|[\s;])(?:1?>>?|&>>?)\s*([^\s&>]+)/);
  if (!m) return false;
  return !m[1].startsWith("(") && (!m[1].startsWith("/dev/") || m[1] === "/dev/null");
}

// stderrRedirected: a simple command that sends its error output somewhere of its own (2>&1,
// 2> f, &> f, >& f).
function stderrRedirected(simple: string): boolean {
  return /(^|[\s;])(2>>?|&>>?|>&\s*[^\s\d-])/.test(unquoted(simple));
}

const keywords = /(^|[\s;&|(])(do|done|then|else|elif|fi|case|esac|in|while|until|for|if|select|function)(?=$|[\s;&|)])/;

function detachLists(pieces: Piece[], notes: string[]): void {
  const all = unquoted(pieces.map((p) => p.text).join(""));
  if (/(^|[\s;&|(])wait(\s|$|;)/.test(all)) return; // (it waits for its jobs: they're meant to be waited for)
  if (keywords.test(all) || all.includes(";;")) return; // (loops, conditions, case: not read here)
  for (let k = 0; k < pieces.length; k++) {
    if (pieces[k].op !== "&") continue;
    // the job: back to the previous ;, newline or & (operators && and || stay inside it)
    let s = k - 1;
    while (s > 0 && !(pieces[s - 1].op && [";", "\n", "&"].includes(pieces[s - 1].op!))) s--;
    const job = pieces.slice(s, k);
    if (!job.some((p) => p.op === "&&" || p.op === "||")) continue; // (a single command: fine as it is)
    if (job.some((p) => p.op === "|" || p.op === "|&")) continue; // (a pipeline)
    const text = job.map((p) => p.text).join("");
    if (/^\s*[({]/.test(text)) continue; // (already grouped)
    if (!stdoutToFile(job[job.length - 1].text)) continue; // (its output is meant for the result)
    // (its error output went to the call's output; the group's goes nowhere: it joins the log)
    const last = job[job.length - 1].text;
    const toLog = stderrRedirected(last) ? "" : " 2>&1";
    const lead = text.match(/^\s*/)![0];
    pieces.splice(s, k - s, { text: `${lead}( ${text.trim()}${toLog} ) > /dev/null 2>&1 < /dev/null ` });
    k = s + 1;
    notes.push(
      `(Note: \`${text.trim()} &\` was run as \`( … ) > /dev/null 2>&1 < /dev/null &\`, because a backgrounded \`a && b > log &\` keeps the shell tool ` +
        `waiting until the job ends, and its timeout kills the job. The job runs on; read its log${toLog ? " (its error output was added to it with 2>&1)" : ""}. Errors from before its own redirect, like a failed cd, aren't shown.)`,
    );
  }
}

// pipefail: whether the command's pipelines all end in tail, tee or cat, so pipefail can
// only make a failing command's exit its own (see 3 above). Not when it sets pipefail
// already, or has a pipe this can't see whole (in a group or $(…), which inherit it), or
// loops and conditions.
function pipefail(pieces: Piece[]): boolean {
  const all = unquoted(pieces.map((p) => p.text).join(""));
  if (/pipefail|errexit|(^|[\s;&|(])set\s+-[a-zA-Z]*e/.test(all) || keywords.test(all) || all.includes(";;")) return false; // (with set -e, a failing pipeline would stop it)
  let piped = false;
  for (let k = 0; k < pieces.length; k++) {
    const p = pieces[k];
    if (!p.op) {
      if (unquoted(p.text).includes("|")) return false;
      continue;
    }
    if ((p.op === "&&" || p.op === "||") && piped) return false; // (it would decide what runs next)
    if (p.op !== "|" && p.op !== "|&") continue;
    piped = true;
    const next = pieces[k + 1]?.text.trim().split(/\s+/)[0];
    if (next !== "tail" && next !== "tee" && next !== "cat") return false;
  }
  return piped;
}

export function fixShell(command: string): ShellFix {
  const pieces = split(command);
  if (!pieces) return { command, notes: [] };
  const notes: string[] = [];
  detachLists(pieces, notes);
  const pf = pipefail(pieces);
  if (!notes.length && !pf) return { command, notes };
  const text = pieces.map((p) => p.text).join("");
  return { command: pf ? "set -o pipefail; " + text.replace(/^\s+/, "") : text, notes };
}

// checkSyntax: bash reads the command without running it (bash -n).
export async function checkSyntax(command: string): Promise<boolean> {
  const { spawnSync } = await import("node:child_process");
  const r = spawnSync("bash", ["-n", "-c", command], { timeout: 2000, stdio: "ignore" });
  return r.status === 0;
}
