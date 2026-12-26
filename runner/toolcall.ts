// How a shell command ended, from what OpenCode (2.x) reports of its shell tool, which ACP
// passes on as the update's rawOutput: {metadata: {status, truncated, exit}} (the model reads
// "Exit code: N" itself). A command its timeout stopped has timed_out (set by the agent's
// plugin, which runs it under coreutils' timeout: opencode-plugin/index.ts); one stopped
// otherwise (the user's Stop) fails with {metadata: {shellID}, error} and no exit.

// shellResult: what the runner adds to a finished shell tool call for Switchboard (the report's
// header and its gate read it). Nothing when OpenCode said nothing of the exit.
// stopped: no exit, and not the timeout (the server takes such a run as showing nothing, like
// a timeout).
export function shellResult(rawOutput: any): { exit?: number | null; timed_out?: boolean; stopped?: boolean } {
  const meta = rawOutput?.metadata;
  if (!meta || typeof meta !== "object") return {};
  if (meta.timed_out === true) return { exit: null, timed_out: true };
  if (typeof meta.exit === "number") return { exit: meta.exit };
  return meta.shellID && rawOutput?.error ? { exit: null, stopped: true } : {};
}

// recordOutput: a tool's output as the record keeps it, at most about n characters: its start
// and its end, where a failure's error, a test run's totals and a tool's own "truncated" note
// are, with "\n…(N more chars)…\n" between (internal/core/advisor.go recordCut reads that mark:
// change both together). The agent got the output whole. Switchboard's note at the end (the
// agent's plugin appends it: opencode-plugin) is kept apart, so it never takes the end's place,
// and kept whole up to 2000 characters, its opening always (withoutNote finds it by that).
export function recordOutput(s: string, n: number): string {
  // OpenCode's truncation marker is the evidence a result was cut: kept whole at the end, whatever
  // the clipping does. OpenCode cuts the middle out, the marker there (middleCut); before 2.6.4
  // generic tools ended with a short [showing …; full output saved to …] (a long lookalike is output).
  const marker = /(?:\n|^)(\[showing [^\n]{1,300}\])$/.exec(s);
  let oc = "";
  if (marker && /full output (?:saved to|could not be saved)/.test(marker[1])) {
    oc = marker[1];
    s = s.slice(0, marker.index);
  }
  const at = s.lastIndexOf("\n\n<switchboard-note key=");
  let [body, note] = at < 0 ? [s, ""] : [s.slice(0, at), s.slice(at)];
  // (the match nearest the middle: a lookalike line in the output is likelier near its ends)
  let mid: RegExpExecArray | null = null;
  if (!oc && body.length > n) {
    for (const m of body.matchAll(middleCut)) {
      if (!mid || Math.abs(m.index - body.length / 2) < Math.abs(mid.index - body.length / 2)) mid = m;
    }
  }
  if (mid) {
    oc = mid[1];
    const head = body.slice(0, mid.index), tail = body.slice(mid.index + mid[0].length);
    body = head && tail ? head + "\n\n" + tail : head + tail;
  }
  return clipEnds(body, n) + (note.length > 2000 ? cutAt(note, 2000, -1) + "\n…" : note) + (oc ? "\n" + oc : "");
}

// OpenCode joins head, marker and tail with blank lines, leaving out an empty head or tail.
const middleCut = /(?:^|\n\n)(\[[^\n[\]]{1,120} cut(?: \([^\n)]{1,40}\))?; full output (?:saved to|could not be saved)[^\n]{0,300}\])(?:\n\n|$)/g;

function clipEnds(s: string, n: number): string {
  if (s.length <= n) return s;
  const head = cutAt(s, Math.floor((n * 3) / 4), -1);
  const tail = s.slice(cutAt(s, s.length - (n - head.length), 1).length);
  return head + `\n…(${s.length - head.length - tail.length} more chars)…\n` + tail;
}

// cutAt: s up to i, never between the two halves of a surrogate pair (dir -1: one before, 1: one after).
function cutAt(s: string, i: number, dir: -1 | 1): string {
  if (i > 0 && i < s.length && (s.charCodeAt(i) & 0xfc00) === 0xdc00) i += dir;
  return s.slice(0, i);
}
