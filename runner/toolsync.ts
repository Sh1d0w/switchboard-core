// The chat's tool list can change mid-session: a tool comes with a skill the agent loads
// (internal/core/skilltools.go). OpenCode reads an MCP server's tools at connect and again on
// notifications/tools/list_changed (when the server declares tools.listChanged), so the MCP
// server (mcp.ts) announces a change and waits for OpenCode to list them again before it goes
// on: after a skill call before answering it (the tool is there from the next step), and when
// the runner asks before a prompt (toolsSock: a /name skill, a clear).
import fs from "node:fs";
import net from "node:net";
import os from "node:os";
import path from "node:path";
import { listenUnix } from "./listeners.ts";

export const RELIST_WAIT_MS = 3000;
const SETTLE_MS = 200; // (OpenCode debounces a change 100 ms, then reloads its registry)

// (one per runner, like its flush socket: outbox.ts; resolved on call)
export function toolsSock(): string {
  return process.env.SB_RUNNER_TOOLS || path.join(os.tmpdir(), "sb-runner-tools.sock");
}

export class ToolSync {
  private served: string | null = null; // the last list OpenCode got (null: none yet)
  private waiters: (() => void)[] = [];
  private syncing: Promise<void> = Promise.resolve();
  private fetch: () => Promise<unknown[] | null>; // (null: couldn't be read)
  private notify: () => void;
  private waitMs: number;

  constructor(fetch: () => Promise<unknown[] | null>, notify: () => void, waitMs = RELIST_WAIT_MS) {
    this.fetch = fetch;
    this.notify = notify;
    this.waitMs = waitMs;
  }

  // list answers tools/list.
  async list(): Promise<unknown[]> {
    const tools = (await this.fetch()) ?? [];
    this.served = JSON.stringify(tools);
    const w = this.waiters;
    this.waiters = [];
    for (const f of w) f();
    return tools;
  }

  // sync announces a changed list and waits (at most waitMs) for OpenCode to read it; it never fails.
  sync(): Promise<void> {
    this.syncing = this.syncing
      .then(async () => {
        if (this.served === null) return; // (OpenCode hasn't listed yet: it gets the list as it is)
        const tools = await this.fetch().catch(() => null);
        const want = JSON.stringify(tools);
        if (tools === null || want === this.served) return;
        const relisted = new Promise<boolean>((r) => {
          const timer = setTimeout(() => r(false), this.waitMs);
          this.waiters.push(() => {
            clearTimeout(timer);
            r(true);
          });
        });
        this.notify();
        if (await relisted) await new Promise((r) => setTimeout(r, SETTLE_MS));
        else this.served = want; // (an OpenCode that doesn't relist isn't waited for again for the same list)
      })
      .catch(() => {});
    return this.syncing;
  }

  // serve answers the runner's syncTools on a local socket: a connection is a request, closed once synced.
  serve(sock = toolsSock()): net.Server {
    try {
      fs.rmSync(sock, { force: true });
    } catch {}
    const srv = net.createServer((c) => {
      c.on("error", () => {});
      void this.sync().then(() => c.end("ok\n"));
    });
    srv.on("error", () => {}); // (no socket: prompts go without the sync, skill calls still sync)
    listenUnix(srv, sock);
    return srv;
  }
}

// syncTools asks the MCP server to bring OpenCode's tool list up to date, at most waitMs; it
// never fails (no MCP server listening yet: there's nothing to bring up to date).
export function syncTools(sock = toolsSock(), waitMs = RELIST_WAIT_MS + 1000): Promise<boolean> {
  return new Promise((resolve) => {
    let done = false;
    let got = "";
    const finish = (ok: boolean) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      c.destroy();
      resolve(ok);
    };
    const timer = setTimeout(() => finish(false), waitMs);
    const c = net.connect(sock);
    c.on("data", (d) => (got += d.toString()));
    c.on("end", () => finish(got.startsWith("ok")));
    c.on("error", () => finish(false));
  });
}
