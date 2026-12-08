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
