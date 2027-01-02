// The Grok bridge's process (grokbridge.ts), run by the chat's runner while its agent's config is
// on the Grok plan.
import { spawn, type ChildProcess } from "node:child_process";
import fs from "node:fs";
import path from "node:path";

const PROVIDER = "Grok plan"; // the provider's name in the config then (internal/core/agentcfg.go)

let proc: ChildProcess | null = null;
let wanted = false;

export function onGrokPlan(configDir: string): boolean {
  try {
    return JSON.parse(fs.readFileSync(path.join(configDir, "opencode.json"), "utf8")).provider?.sb?.name === PROVIDER;
  } catch {
    return false;
  }
}

// grokBridge starts the bridge when the config needs it, and ends it when it no longer does.
export function grokBridge(configDir: string, gateway: string): void {
  wanted = onGrokPlan(configDir);
  if (!wanted) {
    proc?.stdin?.end();
    proc = null;
  } else if (!proc) start(gateway);
}

function start(gateway: string): void {
  // (little of the chat's environment: no proxy, so the gateway is all it reaches, and none of
  // the project's variables)
  const { PATH, LANG, TMPDIR, SB_GUEST, SB_GROK_SDK } = process.env;
  const env = Object.fromEntries(Object.entries({ PATH, LANG, TMPDIR, SB_GUEST, SB_GROK_SDK, SB_GROK_GATEWAY: gateway }).filter(([, v]) => v));
  const p = spawn(process.execPath, [new URL("./grokbridge.ts", import.meta.url).pathname], {
    cwd: process.env.SB_WORK_DIR || "/work", env: env as NodeJS.ProcessEnv, stdio: ["pipe", "ignore", "inherit"],
  });
  proc = p;
  p.stdin!.on("error", () => {});
  p.on("error", () => {});
  p.on("close", () => {
    if (proc !== p) return;
    proc = null;
    setTimeout(() => wanted && !proc && start(gateway), 1000).unref();
  });
}

// grokIdle: the turn is over, so the bridge lets go of a tool call nobody will answer.
export function grokIdle(): void {
  proc?.stdin?.write("idle\n");
}
