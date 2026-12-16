// Every chat container needs a scratch it can write: /tmp and $TMPDIR come from the image
// and may not be writable by the chat's user (2026-12-16: an agent could stage no file to
// repair memory with — /tmp/opencode and $TMPDIR were both permission-denied). /work/.scratch
// is the chat's own workspace: it goes with the workspace, the workspace's cleanliness check
// passes over it (done.go), and it counts at no weight in the storage budget — so it takes
// over when the image's tmp doesn't, and TMPDIR points there for the agent harness
// (opencode, its shell tools) and every child they start.
import fs from "node:fs";
import path from "node:path";

export function ensureScratch(workDir = "/work", env: NodeJS.ProcessEnv = process.env): void {
  const scratch = path.join(workDir, ".scratch");
  try {
    fs.mkdirSync(scratch, { recursive: true });
  } catch {
    // (not ours to make: the checks below still find a tmp that works, or leave TMPDIR)
  }
  const writable = (d: string) => {
    try {
      const f = path.join(d, `.sb-tmp-${process.pid}`);
      fs.writeFileSync(f, "");
      fs.unlinkSync(f);
      return true;
    } catch {
      return false;
    }
  };
  // (OpenCode writes under <tmp>/opencode — and the image ships one root-owned even when the
  // tmp itself is writable — so that folder, not the tmp, is what must be writable)
  const usable = (d: string) => {
    try {
      fs.mkdirSync(path.join(d, "opencode"), { recursive: true });
    } catch {}
    return writable(path.join(d, "opencode"));
  };
  const cur = env.TMPDIR && env.TMPDIR.trim() !== "" ? env.TMPDIR : ""; // (an empty TMPDIR is as good as unset)
  if (usable(cur || "/tmp")) {
    if (cur === "") env.TMPDIR = "/tmp"; // (children never inherit an empty TMPDIR)
    return;
  }
  const alt = path.join(scratch, "tmp");
  try {
    fs.mkdirSync(alt, { recursive: true });
  } catch {}
  if (usable(alt)) {
    env.TMPDIR = alt;
    return;
  }
  process.stderr.write(`runner: neither TMPDIR (${cur || "/tmp"}) nor ${alt} offers a writable opencode folder: no scratch fallback\n`);
}
