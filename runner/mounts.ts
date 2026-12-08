// OpenCode's configuration, and the read-only stand-ins over every other place it would read
// configuration from, are mounted by Switchboard from the chat's cfg dir (/sb/cfg; see
// internal/core/shadow.go). Before each start of OpenCode, the runner checks that each of
// those paths is still that very mount: the same file or directory (device and inode) as the
// one in /sb/cfg it was mounted from. One the agent made in its place (say, by moving a
// parent directory away) is refused, so a planted config never takes effect.
import fs from "node:fs";
import path from "node:path";

type Mount = { path: string; src: string };

// checkConfigMounts says why OpenCode must not start (null: all is as mounted).
export function checkConfigMounts(cfg = "/sb/cfg"): string | null {
  let mounts: Mount[];
  try {
    mounts = JSON.parse(fs.readFileSync(path.join(cfg, "mounts.json"), "utf8"));
    if (!Array.isArray(mounts) || mounts.length === 0) throw new Error("empty");
  } catch (e: any) {
    return `Switchboard's list of the agent's config mounts can't be read (${e?.message ?? e})`;
  }
  for (const m of mounts) {
    let got: fs.Stats, want: fs.Stats;
    try {
      want = fs.statSync(path.join(cfg, m.src));
    } catch (e: any) {
      return `the config Switchboard mounted at ${m.path} is missing (${e?.message ?? e})`;
    }
    try {
      got = fs.lstatSync(m.path);
    } catch {
      return `${m.path} is gone: something in the container removed or moved the agent's read-only config`;
    }
    if (got.dev !== want.dev || got.ino !== want.ino) {
      return `${m.path} isn't the read-only config Switchboard mounted there: something in the container put another in its place`;
    }
  }
  return null;
}
